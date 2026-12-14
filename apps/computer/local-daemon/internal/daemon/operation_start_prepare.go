package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/mcpproxy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
)

func (d *Daemon) operationMCPProxies(ctx context.Context, command protocol.Command, spec provider.OperationSpec, prepared *preparedOperation) (*mcpproxy.Set, error) {
	proxies, err := d.claimPreparedOperation(ctx, command, spec, prepared)
	if err != nil || proxies != nil || (spec.MCPRelays == nil && d.localTools == nil) {
		return proxies, err
	}
	return d.openOperationMCP(ctx, spec, mcpproxy.OperationIdentity{
		OperationID: command.OperationID, ExecutionLeaseID: command.ExecutionLeaseID, RuntimeType: spec.Provider,
		BeforeRequest: func(requestCtx context.Context) error {
			for !d.Reconciled() {
				select {
				case <-requestCtx.Done():
					return requestCtx.Err()
				case <-time.After(100 * time.Millisecond):
				}
			}
			return requestCtx.Err()
		},
	})
}

func (d *Daemon) openOperationMCP(ctx context.Context, spec provider.OperationSpec, identity mcpproxy.OperationIdentity) (*mcpproxy.Set, error) {
	proxies, err := d.openMCPProxies(ctx, spec.MCPRelays, identity)
	if err != nil {
		return nil, err
	}
	if d.localTools != nil {
		if err := d.localTools.Bind(ctx, spec, identity, proxies); err != nil {
			return nil, errors.Join(err, proxies.Close())
		}
		if err := d.localTools.BindUI(ctx, spec, identity, proxies); err != nil {
			return nil, errors.Join(err, proxies.Close())
		}
	}
	return proxies, nil
}

// An accepted Operation owns its preparation and Context slot even before the
// provider starts. MCP preparation runs here, off the admission lock, so a slow
// tool catalog cannot delay accepted or other Contexts' admissions.
func (d *Daemon) startAcceptedOperation(ctx context.Context, command protocol.Command, spec provider.OperationSpec, prepared *preparedOperation, acceptedRevision uint64, modelGatewayUnavailable, operationBackgroundWait bool, emit func(context.Context, protocol.Event) error, cancel context.CancelFunc) {
	// A compaction of this Context holds its process. It is canceled now, so
	// its retirement overlaps MCP preparation, and awaited before the start.
	compactions := d.cancelSessionCompacts(sessionCompactForContext(command.ExecutionContextKey), "run_start")
	mcpProxiesStartedAt := time.Now()
	proxies, err := d.operationMCPProxies(ctx, command, spec, prepared)
	mcpProxiesMs := time.Since(mcpProxiesStartedAt).Milliseconds()
	if prepared != nil {
		spec.PrepareNativeResume = prepared.resumeMeasurement()
	}
	var gatewayMs, localModelMs, compactWaitMs, providerJoinMs, startMs int64
	var failureCode string
	var modelLoadFailed bool
	if err == nil {
		// Off the admission lock: a gateway that must be mounted again
		// probes the endpoint first.
		gatewayStartedAt := time.Now()
		failureCode, err = d.ensureModelGateway(ctx, spec.Provider, spec.Model, modelGatewayUnavailable)
		gatewayMs = time.Since(gatewayStartedAt).Milliseconds()
	}
	if err == nil {
		if d.localModelLoadingStatus.Load() && d.willLoadLocalModel(spec.Provider, spec.Model) {
			_ = emit(ctx, protocol.Event{
				Type:    protocol.EventOperationEvent,
				SentAt:  time.Now().UTC(),
				Payload: mustJSON(map[string]any{"type": "status.changed", "status": "queued", "stage": "loading_local_model"}),
			})
		}
		localModelStartedAt := time.Now()
		failureCode, err = d.ensureLocalModel(ctx, spec.Provider, spec.Model)
		modelLoadFailed = err != nil && failureCode != ""
		localModelMs = time.Since(localModelStartedAt).Milliseconds()
		if err == nil {
			releaseLocalModel := d.acquireLocalModelUse(spec.Provider, spec.Model)
			d.activeMu.Lock()
			if active := d.activeOperations[command.OperationID]; active != nil {
				active.releaseLocalModel = releaseLocalModel
			} else {
				releaseLocalModel()
			}
			d.activeMu.Unlock()
		}
	}
	joinProvider := func() {
		joinStartedAt := time.Now()
		d.joinProviderPrepare(ctx, command)
		providerJoinMs += time.Since(joinStartedAt).Milliseconds()
	}
	logTiming := func(outcome string) {
		slog.Info("runner.operation.start_timing", "operation_id", command.OperationID, "kind", command.OperationKind,
			"prepared", prepared != nil, "mcp_proxies_ms", mcpProxiesMs, "model_gateway_ms", gatewayMs, "local_model_ms", localModelMs, "compact_wait_ms", compactWaitMs,
			"provider_join_ms", providerJoinMs, "start_ms", startMs, "outcome", outcome)
	}
	if err == nil {
		waitStartedAt := time.Now()
		waitSessionCompacts(ctx, compactions)
		compactWaitMs = time.Since(waitStartedAt).Milliseconds()
		joinProvider()
		compactionSpec := spec
		d.applyLocalModelPiProfile(&compactionSpec)
		compactionSpec.ContextWindow = d.resolveLocalModelContextWindow(compactionSpec.Provider, compactionSpec.Model, compactionSpec.ContextWindow)
		d.executor.SyncPiCompactionSettings(compactionSpec)
		// Admission authority may have changed while MCP was preparing. Serialize
		// the final check with local stop and Context/Registration publication.
		// A provider prepare admitted meanwhile holds the Codex home claim, so
		// wait for it and recheck under the same lock that Start runs under.
		for {
			d.admissionMu.Lock()
			if ctx.Err() != nil || !d.providerPrepareInFlight(command.ExecutionContextKey) {
				break
			}
			d.admissionMu.Unlock()
			joinProvider()
		}
		if err = ctx.Err(); err == nil && prepared != nil {
			// Only prepared starts were admitted against a local assignment record.
			err = d.validatePendingAssignment(ctx, command)
		}
		// A prepared start rechecks its preparation-time authority. Any other
		// start was resolved at acceptance; it resolves again only when a
		// Registration or Agent Runner command ran since then.
		if err == nil && (prepared != nil || d.authorityRevision != acceptedRevision) {
			currentCommand := command
			var current provider.OperationSpec
			current, err = d.operationResolver.Resolve(ctx, currentCommand, currentCommand.Payload)
			if err == nil {
				// Apply local-model Pi profile normalization symmetrically on both
				// sides so waking a standby local model never trips authority drift
				// regardless of whether async runtime discovery finished first.
				wantSpec := spec
				d.applyLocalModelPiProfile(&wantSpec)
				gotSpec := bindOperationSpec(currentCommand, current)
				d.applyLocalModelPiProfile(&gotSpec)
				want, fingerprintErr := operationPreparationFingerprint(wantSpec)
				got, currentErr := operationPreparationFingerprint(gotSpec)
				err = errors.Join(fingerprintErr, currentErr)
				if err == nil && want != got {
					err = errors.New("Operation authority changed while MCP preparation was pending")
				}
			}
		}
		var execution *provider.Execution
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && d.runtimeCleanupUnconfirmed(command.RuntimeType) {
			err = errors.New(cleanupUnconfirmedMessage)
		}
		if err == nil {
			d.applyLocalModelPiProfile(&spec)
			spec.ContextWindow = d.resolveLocalModelContextWindow(spec.Provider, spec.Model, spec.ContextWindow)
			d.applyPinnedMinimalSkills(&spec)
			spec.MCPConfig = proxies.Config()
			spec.TrustedLocalMCPTools = proxies.LocalToolNames()
			spec.LocalEvidence = proxies.LocalEvidence
			spec.LocalAllowed = proxies.LocalAllowed
			if proxies.HasComputerTargetResolver() {
				spec.ResolveComputerTarget = proxies.ResolveComputerTarget
			}
			spec.RegisterToolReviewer = proxies.RegisterToolReviewer
			spec.SupportsBackgroundWait = operationBackgroundWait
			startedAt := time.Now()
			execution, err = d.executor.Start(ctx, spec, emit)
			startMs = time.Since(startedAt).Milliseconds()
		}
		if err == nil {
			d.activeMu.Lock()
			active := d.activeOperations[command.OperationID]
			active.execution, active.mcpProxies = execution, proxies
			d.activeMu.Unlock()
		}
		d.admissionMu.Unlock()
		if err == nil {
			logTiming("started")
			d.awaitOperation(ctx, command, spec, execution.Result)
			return
		}
	}
	logTiming("failed")
	err = errors.Join(err, proxies.Close())
	d.finishOperation(ctx, command, spec, provider.Result{
		Status: "failed", Error: err.Error(), FailureCode: failureCode, ModelLoadFailed: modelLoadFailed,
		CleanupUnconfirmed: errors.Is(err, provider.ErrPreparationCleanupUnconfirmed) || errors.Is(err, mcpproxy.ErrCleanupUnconfirmed),
	})
}

func (d *Daemon) validatePendingAssignment(ctx context.Context, command protocol.Command) error {
	records, err := d.assignments.List(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.TenantID != command.TenantID || record.AgentID != command.AgentID {
			continue
		}
		if record.State != "ready" || record.RunnerID != command.RunnerID || record.RegistrationID != command.RegistrationID ||
			record.AssignmentRevision != command.AssignmentRevision || record.RunnerRevision != command.RunnerRevision ||
			record.WorkspaceGrantID != command.WorkspaceGrantID {
			return errors.New("Agent Runner assignment changed while MCP preparation was pending")
		}
		return nil
	}
	return errors.New("Agent Runner assignment is unavailable after MCP preparation")
}

// Preparation remains occupied during adoption and cleanup. Count its active
// Operation only once, and do not treat this command's own future as a conflict.
func (d *Daemon) operationOccupancy(identity OperationIdentity) (count int, contextBusy bool) {
	d.activeMu.Lock()
	defer d.activeMu.Unlock()
	d.preparationMu.Lock()
	defer d.preparationMu.Unlock()
	for _, pending := range d.uncleanOperations {
		count++
		contextBusy = contextBusy || operationContextKey(pending) == operationContextKey(identity)
	}
	for _, active := range d.activeOperations {
		if !active.terminalCommitted {
			count++
			contextBusy = contextBusy || operationContextKey(active.identity) == operationContextKey(identity)
		}
	}
	for operationID, prepared := range d.preparedOperations {
		if operationID == identity.OperationID {
			continue
		}
		if active := d.activeOperations[operationID]; active != nil && !active.terminalCommitted {
			continue
		}
		count++
		contextBusy = contextBusy || operationContextKey(prepared.identity) == operationContextKey(identity)
	}
	return count, contextBusy
}
