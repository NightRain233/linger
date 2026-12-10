package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"slices"
	"sort"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/assignment"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func (d *Daemon) runConnection(ctx context.Context, deviceIdentity transport.Identity) (err error) {
	hello, helloRev, err := d.connectionHello(ctx, deviceIdentity)
	if err != nil {
		return err
	}
	stream, err := d.controlPlane.Connect(ctx, hello)
	if err != nil {
		return fmt.Errorf("connect Linger control plane: %w", err)
	}
	// The dispatch shutdown below closes the stream before this runs, which
	// releases a background delivery holding connectionMu on a socket write.
	defer d.clearDiagnosticsStream(stream)
	connectionCtx, cancelConnection := context.WithCancel(ctx)
	defer d.cancelPreparedOperations("")
	defer d.cancelProviderPrepares(providerPrepareAll, "connection_lost")
	defer d.cancelSessionCompacts(sessionCompactAll, "connection_lost")
	defer d.cancelModelInvokes("connection_lost")
	defer d.cancelAllTtsStreams()
	defer cancelConnection()
	dispatch := newCommandDispatcher(connectionCtx, stream, d.contextDispatchLimit)
	d.dispatcher.Store(dispatch)
	defer func() {
		// Shutdown closes the stream first: a background delivery may hold
		// connectionMu while it waits on that stream. Workers end before the
		// connection cleanup above, so no queued command of this connection can
		// run or send after the connection returns.
		dispatchErr := dispatch.shutdown()
		d.dispatcher.CompareAndSwap(dispatch, nil)
		if dispatchErr != nil {
			err = dispatchErr
		}
	}()
	if err := stream.Send(ctx, protocol.Event{
		Type:            protocol.EventDaemonHello,
		ProtocolVersion: d.protocolVersion,
		SentAt:          time.Now().UTC(),
		Payload: mustJSON(struct {
			DaemonID string `json:"daemon_id"`
		}{deviceIdentity.DaemonID}),
	}); err != nil {
		return fmt.Errorf("send daemon hello: %w", err)
	}
	for {
		command, err := stream.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if err := d.handleConnectionCommand(ctx, connectionCtx, stream, dispatch, command, helloRev); err != nil {
			return err
		}
	}
}

// connectionHello builds the signed hello that opens a Gateway connection from
// the retained Registrations, Assignments and active Operations.
func (d *Daemon) connectionHello(ctx context.Context, deviceIdentity transport.Identity) (hello transport.Hello, helloRev uint64, err error) {
	knownRegistrations, err := d.registrations.List(ctx)
	if err != nil {
		return transport.Hello{}, 0, fmt.Errorf("load Local Runtime Registrations: %w", err)
	}
	assignedRunners, err := d.assignments.List(ctx)
	if err != nil {
		return transport.Hello{}, 0, fmt.Errorf("load Agent Runtime Assignments: %w", err)
	}
	if assignedRunners == nil {
		assignedRunners = []assignment.Record{}
	}
	agentRunners, err := json.Marshal(filterLegacyAgentRunnerEfforts(assignedRunners))
	if err != nil {
		return transport.Hello{}, 0, fmt.Errorf("encode Agent Runner snapshots: %w", err)
	}
	activeOperations, err := d.ledger.Active(ctx)
	if err != nil {
		return transport.Hello{}, 0, fmt.Errorf("load active Operation snapshots: %w", err)
	}
	nonce, err := connectionNonce()
	if err != nil {
		return transport.Hello{}, 0, err
	}
	runtimes, runtimeDiagnostics, runtimeObservations, snapshotRev := d.runtimeInventoryWithRevision()
	// runner.hello is sent before runner.welcome reveals service_features, so
	// welcome-gated fields (non-legacy reasoning efforts, available_version,
	// and explicit model concurrency) are stripped here and published right
	// after welcome when supported.
	helloDiagnostics, _ := filterGatewayDiagnosticsJSON(runtimeDiagnostics, false, false, false)
	registrations := d.enabledRegistrationObservations(mergeRegistrationObservations(runtimeObservations, registrationObservations(knownRegistrations)))
	helloRev = d.advanceDiagnosticsRevisionAbove(registrations, snapshotRev)
	hello = transport.Hello{
		ProtocolVersion:    d.protocolVersion,
		RunnerID:           d.computerID,
		ConnectionNonce:    nonce,
		Identity:           deviceIdentity,
		SentAt:             time.Now().UTC(),
		DisplayName:        d.displayName,
		Runtimes:           runtimes,
		RuntimeDiagnostics: helloDiagnostics,
		WorkspaceGrants:    append(json.RawMessage(nil), d.workspaceGrants...),
		Capabilities:       d.capabilities(),
		Registrations:      registrations,
		AgentRunners:       agentRunners,
		ActiveOperations:   activeOperations,
	}
	hello.Signature, err = deviceIdentity.Sign(transport.IdentityProofPayload(hello))
	if err != nil {
		return transport.Hello{}, 0, err
	}
	return hello, helloRev, nil
}

// handleConnectionCommand applies one Gateway command on the live connection.
// An error ends the connection.
func (d *Daemon) handleConnectionCommand(ctx, connectionCtx context.Context, stream transport.Stream, dispatch *commandDispatcher, command protocol.Command, helloRev uint64) error {
	switch command.Type {
	case protocol.CommandRegistrationSnapshot:
		if err := dispatch.awaitAll(); err != nil {
			return err
		}
		if err := d.applyRegistrationSnapshot(ctx, stream, command); err != nil {
			return err
		}
	case protocol.CommandRunnerWelcome:
		if err := d.acceptRunnerWelcome(ctx, connectionCtx, stream, command, helloRev); err != nil {
			return err
		}
	case protocol.CommandRunnerReconciled:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch || command.RunnerID != d.computerID {
			return errors.New("Reconciliation receipt uses a stale connection epoch")
		}
		d.gatewayStateMu.Lock()
		d.reconciled = true
		d.gatewayStateMu.Unlock()
	case protocol.CommandOperationPrepare:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Operation preparation uses a stale connection epoch")
		}
		if err := dispatch.route(command, func() error {
			return d.handleOperationPrepare(connectionCtx, stream, command)
		}); err != nil {
			return err
		}
	case protocol.CommandProviderPrepare:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Provider preparation uses a stale connection epoch")
		}
		if err := dispatch.route(command, func() error {
			return d.handleProviderPrepare(connectionCtx, stream, command)
		}); err != nil {
			return err
		}
	case protocol.CommandSessionCompact:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Session compaction uses a stale connection epoch")
		}
		if err := dispatch.route(command, func() error {
			return d.handleSessionCompact(connectionCtx, stream, command)
		}); err != nil {
			return err
		}
	case protocol.CommandComputerToolCall:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Computer tool connection authority is stale")
		}
		// A synthetic dispatch key serializes one Live session without occupying
		// an AlterEgo's Context or starting a Runtime.
		command.ExecutionContextKey = "live-tools:" + command.AgentID
		dispatch.submit(command, func() error { return d.handleComputerTool(connectionCtx, stream, command) })
	case protocol.CommandModelInvoke:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Model invocation uses a stale connection epoch")
		}
		// It has no Context, so it bypasses the Context dispatch queues; the
		// handler only admits and starts the call.
		if err := d.handleModelInvoke(connectionCtx, stream, command); err != nil {
			return err
		}
	case protocol.CommandModelInvokeCancel:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Model invocation cancel uses a stale connection epoch")
		}
		if err := d.cancelModelInvoke(command); err != nil {
			return err
		}
	case protocol.CommandOperationStart:
		if !d.welcomeSeen {
			return errors.New("operation uses a stale connection epoch")
		}
		slog.Info("runner.operation.start", "phase", "received", "operation_id", command.OperationID,
			"received_at_unix_ms", time.Now().UnixMilli())
		if err := dispatch.route(command, func() error {
			return d.handleOperationStart(ctx, stream, command)
		}); err != nil {
			return err
		}
	case protocol.CommandOperationInput:
		if !d.welcomeSeen {
			return errors.New("Operation input arrived before Runner Gateway welcome")
		}
		if !dispatch.followOperation(command, func() error { return d.handleOperationInput(ctx, stream, command) }) {
			if err := d.handleOperationInput(ctx, stream, command); err != nil {
				return err
			}
		}
	case protocol.CommandAgentRunnerEnsure, protocol.CommandAgentRunnerRemove:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Agent Runner command uses a stale connection epoch")
		}
		if err := dispatch.awaitAgent(command.TenantID, command.AgentID); err != nil {
			return err
		}
		if err := d.handleAgentRunnerCommand(ctx, stream, command); err != nil {
			return err
		}
	case protocol.CommandAgentCLICredentialPut:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Agent CLI credential command uses a stale connection epoch")
		}
		if err := dispatch.awaitAgent(command.TenantID, command.AgentID); err != nil {
			return err
		}
		if err := d.handleAgentCLICredentialPut(ctx, stream, command); err != nil {
			return err
		}
	case protocol.CommandDebugInspect:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Debug inspection uses a stale connection epoch")
		}
		if err := dispatch.route(command, func() error {
			return d.handleDebugInspect(dispatch.ctx, stream, command)
		}); err != nil {
			return err
		}
	case protocol.CommandCapabilitySkillsScan:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local Skill command uses a stale connection epoch")
		}
		if err := d.handleLocalSkillCommand(ctx, stream, command); err != nil {
			return err
		}
	case protocol.CommandCapabilityBrowserConnect:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Browser connection command uses a stale connection epoch")
		}
		// Verifying a token can take most of a minute. Operation
		// commands, including cancellation, must not wait behind it.
		go func() {
			if err := d.handleBrowserCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("browser connection outcome was not sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityComputerPermission:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Computer permission command uses a stale connection epoch")
		}
		// Starting CuaDriver or waiting on the Desktop app takes seconds;
		// Operation commands must not wait behind it.
		go func() {
			if err := d.handleComputerPermissionCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("computer permission outcome was not sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalModels:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local models command uses a stale connection epoch")
		}
		// Downloads and loads wait for the tool's first answer; Operation
		// commands must not wait behind them.
		go func() {
			if err := d.handleLocalModelsCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_models.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalModelsKit:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local models kit command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleLocalModelsKitCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_models_kit.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalSpeechAction:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local speech action command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleLocalSpeechActionCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_speech.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalAsrTranscribe:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local ASR transcribe command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleLocalAsrTranscribeCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_asr.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalTtsAction:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local TTS action command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleLocalTtsActionCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_tts.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalTtsSynthesize:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local TTS synthesize command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleLocalTtsSynthesizeCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("local_tts.synthesize_outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityLocalTtsStream:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local TTS stream command uses a stale connection epoch")
		}
		d.startLocalTtsStreamCommand(connectionCtx, stream, command)
	case protocol.CommandLocalTtsStreamCancel:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Local TTS stream cancel uses a stale connection epoch")
		}
		if err := d.handleLocalTtsStreamCancel(command); err != nil {
			return err
		}
	case protocol.CommandCapabilityModelSource:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Model source command uses a stale connection epoch")
		}
		// Probing endpoints or mounting Bifrost can take seconds; Operation
		// commands must not wait behind them.
		go func() {
			if err := d.handleModelSourceCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("model_source.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityDownloadSource:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Download source command uses a stale connection epoch")
		}
		go func() {
			if err := d.handleDownloadSourceCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("download_source.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandCapabilityRuntimeSetup:
		if !d.welcomeSeen || command.ConnectionEpoch != d.connectionEpoch {
			return errors.New("Runtime setup command uses a stale connection epoch")
		}
		// Starting an installer or waiting for an OAuth URL takes seconds;
		// Operation commands must not wait behind it.
		go func() {
			if err := d.handleRuntimeSetupCommand(connectionCtx, stream, command); err != nil {
				slog.Warn("runtime_setup.outcome_not_sent", "error", err)
			}
		}()
	case protocol.CommandOperationCancel:
		if !dispatch.followOperation(command, func() error { return d.handleOperationCancel(command) }) {
			if err := d.handleOperationCancel(command); err != nil {
				return err
			}
		}
	case protocol.CommandOperationAck:
		if err := d.ledger.Acknowledge(ctx, operationIdentity(command), command.ThroughSequence); err != nil {
			return err
		}
	default:
		slog.Warn("runner.gateway.unknown_command")
		return errors.New("Unknown Runner Gateway command type")
	}
	return nil
}

// acceptRunnerWelcome activates the connection once the Gateway welcomes it.
func (d *Daemon) acceptRunnerWelcome(ctx, connectionCtx context.Context, stream transport.Stream, command protocol.Command, helloRev uint64) error {
	if command.ConnectionEpoch == 0 {
		return errors.New("Runner Gateway welcome omitted connection epoch")
	}
	d.connectionEpoch = command.ConnectionEpoch
	d.recordWelcomedEpoch(command.ConnectionEpoch)
	d.welcomeSeen = true
	d.welcomedAt = time.Now()
	if d.selfUpdate != nil {
		d.selfUpdate.WelcomeAccepted(ctx, command.TargetRelease)
	}
	if p, ok := d.localTools.(localToolPrewarmer); ok {
		// Once per process, off the command path. ctx, not connectionCtx,
		// so a reconnect neither cancels nor repeats the discovery.
		d.prewarmOnce.Do(func() { go p.Prewarm(ctx) })
	}
	d.setGatewayState("connected")
	d.byokEndpoint.Store(slices.Contains(command.ServiceFeatures, serviceFeatureByokEndpoint))
	d.byokConcurrency.Store(slices.Contains(command.ServiceFeatures, serviceFeatureByokConcurrency))
	d.directPiModelSource.Store(slices.Contains(command.ServiceFeatures, serviceFeatureDirectPiModelSource))
	d.antigravityModelSource.Store(slices.Contains(command.ServiceFeatures, serviceFeatureAntigravityModelSource))
	d.localModelsDiagnostics.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsDiagnostics))
	d.localModelsEngine.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsEngine))
	d.localModelsConcurrencyProbe.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsConcurrencyProbe))
	d.localModelsExternalHolders.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsExternalHolders))
	d.localModelsStorage.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsStorage))
	d.localModelsAdmissionV2.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsAdmissionV2))
	d.localModelsCatalogV2.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsCatalogV2))
	d.localModelsBestForTier.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsBestForTier))
	d.localModelsDownloadSource.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsDownloadSource))
	d.localModelsForwardCompat.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsForwardCompat))
	d.localModelsEngineUpgrade.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsEngineUpgrade))
	d.localSpeechForwardCompat.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalSpeechForwardCompat))
	d.prestartRuntimeStages.Store(slices.Contains(command.ServiceFeatures, serviceFeaturePrestartRuntimeStages))
	d.localModelLoadingStatus.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelLoadingStatus))
	d.modelInvokeOutcomes.Store(slices.Contains(command.ServiceFeatures, serviceFeatureModelInvokeOutcomes))
	d.localModelUnavailable.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelUnavailable))
	d.modelGatewayUnavailable.Store(slices.Contains(command.ServiceFeatures, serviceFeatureModelGatewayUnavailable))
	d.byokAuthenticationFailed.Store(slices.Contains(command.ServiceFeatures, serviceFeatureByokAuthenticationFailed))
	d.runtimeFailureDetail.Store(slices.Contains(command.ServiceFeatures, serviceFeatureRuntimeFailureDetail))
	d.operationBackgroundWait.Store(slices.Contains(command.ServiceFeatures, serviceFeatureOperationBackgroundWait))
	d.dynamicReasoningEfforts.Store(slices.Contains(command.ServiceFeatures, serviceFeatureDynamicReasoningEfforts))
	d.windowsGitBashFeature.Store(slices.Contains(command.ServiceFeatures, serviceFeatureWindowsGitBash))
	d.runtimeAvailableVersion.Store(slices.Contains(command.ServiceFeatures, serviceFeatureRuntimeAvailableVersion))
	d.antigravityHistory.Store(slices.Contains(command.ServiceFeatures, serviceFeatureAntigravityHistory))
	d.antigravityUsageProvider.Store(slices.Contains(command.ServiceFeatures, serviceFeatureAntigravityUsageProvider))
	d.piUsageProvider.Store(slices.Contains(command.ServiceFeatures, serviceFeaturePiUsageProvider))
	d.modelInvokeUsageDetails.Store(slices.Contains(command.ServiceFeatures, serviceFeatureModelInvokeUsageDetails))
	d.modelInvokeDelta.Store(slices.Contains(command.ServiceFeatures, serviceFeatureModelInvokeDelta))
	d.sessionCompactUsage.Store(slices.Contains(command.ServiceFeatures, serviceFeatureSessionCompactUsage))
	d.browserPairing.Store(slices.Contains(command.ServiceFeatures, serviceFeatureBrowserPairing))
	localModels := slices.Contains(command.ServiceFeatures, serviceFeatureLocalModels)
	localModelsKit := slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsKitUpdate)
	d.localModelsKitCurrentEngines.Store(slices.Contains(command.ServiceFeatures, serviceFeatureLocalModelsKitCurrentEngines))
	localVoiceAsr := slices.Contains(command.ServiceFeatures, serviceFeatureLocalVoiceAsr)
	localVoiceTts := slices.Contains(command.ServiceFeatures, serviceFeatureLocalVoiceTts)
	if err := d.activateStreamAndReplay(ctx, stream, command.ReconcileOperationIDs, localModels, helloRev); err != nil {
		return err
	}
	// Publish contentURL only after welcome service_features and post-welcome
	// diagnostics have been recorded and sent, so background prefix warm-up
	// never observes a new contentURL with stale feature flags.
	contentURL := command.ContextContentURL
	d.contentURL.Store(&contentURL)
	d.setLocalModelsKitStream(stream, localModelsKit)
	d.setLocalSpeechStream(stream, localVoiceAsr)
	d.setLocalTtsStream(stream, localVoiceTts)
	go d.heartbeatLoop(connectionCtx, stream, command.HeartbeatIntervalMs)
	d.publishCurrentLocalModelsKit()
	d.bootstrapLocalCapabilities(connectionCtx, localModels, localVoiceAsr, localVoiceTts)
	if reconciler, ok := d.modelSource.(byokPrefixWarmupReconciler); ok {
		reconciler.ReconcileByokPrefixWarmup()
	}
	return nil
}

func (d *Daemon) GatewayState() string {
	d.gatewayStateMu.RLock()
	defer d.gatewayStateMu.RUnlock()
	return d.gatewayState
}

func (d *Daemon) setGatewayState(state string) {
	d.gatewayStateMu.Lock()
	d.gatewayState = state
	if state != "connected" {
		d.reconciled = false
	}
	d.gatewayStateMu.Unlock()
}

func (d *Daemon) recordWelcomedEpoch(epoch uint64) {
	d.gatewayStateMu.Lock()
	d.welcomedEpochs[epoch] = true
	d.gatewayStateMu.Unlock()
}

func (d *Daemon) welcomedEpoch(epoch uint64) bool {
	d.gatewayStateMu.RLock()
	defer d.gatewayStateMu.RUnlock()
	return d.welcomedEpochs[epoch]
}

func (d *Daemon) Reconciled() bool {
	d.gatewayStateMu.RLock()
	defer d.gatewayStateMu.RUnlock()
	return d.reconciled && d.gatewayState == "connected"
}

func (d *Daemon) UpdateRuntimeInventory(ctx context.Context, runtimes []string, diagnostics json.RawMessage, observations []transport.RegistrationObservation) error {
	if err := validateRuntimeInventoryScope(d.enabledRuntimes, runtimes, diagnostics, observations); err != nil {
		return err
	}
	d.inventoryMu.Lock()
	previousDiagnostics := append(json.RawMessage(nil), d.runtimeDiagnostics...)
	d.runtimes = append([]string(nil), runtimes...)
	d.runtimeDiagnostics = append(json.RawMessage(nil), diagnostics...)
	if observations != nil {
		d.runtimeObservations = append([]transport.RegistrationObservation(nil), observations...)
	}
	d.diagnosticsRevision = nextRevisionAbove(saturatingIncrement(d.diagnosticsRevision), d.runtimeObservations)
	revision := d.diagnosticsRevision
	payload := append(json.RawMessage(nil), d.runtimeDiagnostics...)
	d.inventoryMu.Unlock()

	if antigravityInventoryChanged(previousDiagnostics, diagnostics) {
		d.InvalidateAntigravityResidents("credentials_changed")
	}

	d.connectionMu.Lock()
	defer d.connectionMu.Unlock()
	if d.diagnosticsStream == nil || revision <= d.sentDiagnosticsRevision {
		return nil
	}
	payload, _ = filterGatewayDiagnosticsJSON(payload, d.dynamicReasoningEfforts.Load(), d.runtimeAvailableVersion.Load(), d.byokConcurrency.Load())
	if err := d.diagnosticsStream.Send(ctx, protocol.Event{
		Type: protocol.EventRuntimeDiagnostics, ProtocolVersion: d.protocolVersion,
		RunnerID: d.computerID, Revision: revision, SentAt: time.Now().UTC(),
		WindowsGitBash: d.WindowsGitBashReport(),
		Payload:        payload,
	}); err != nil {
		return err
	}
	d.sentDiagnosticsRevision = max(d.sentDiagnosticsRevision, revision)
	return nil
}

// InvalidateAntigravityResidents cancels in-flight Antigravity provider
// prepares and session compactions, and stops parked Antigravity residents
// for reason.
func (d *Daemon) InvalidateAntigravityResidents(reason string) {
	d.cancelProviderPrepares(providerPrepareForRuntime("antigravity"), reason)
	d.cancelSessionCompacts(sessionCompactForRuntime("antigravity"), reason)
	if err := native.StopParkedAntigravityResidentsForCredentials(); err != nil {
		slog.Warn("runner.resident.stop_failed", "provider", "antigravity", "reason", reason, "error", err)
	}
}

type runtimeDiagnosticSummary struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Version string `json:"version"`
}

func runtimeDiagnosticFor(raw json.RawMessage, runtimeType string) (runtimeDiagnosticSummary, bool) {
	if len(raw) == 0 {
		return runtimeDiagnosticSummary{}, false
	}
	var diagnostics []runtimeDiagnosticSummary
	if json.Unmarshal(raw, &diagnostics) != nil {
		return runtimeDiagnosticSummary{}, false
	}
	for _, diagnostic := range diagnostics {
		if diagnostic.Type == runtimeType {
			return diagnostic, true
		}
	}
	return runtimeDiagnosticSummary{}, false
}

func antigravityInventoryChanged(previous, next json.RawMessage) bool {
	prev, prevOK := runtimeDiagnosticFor(previous, "antigravity")
	curr, currOK := runtimeDiagnosticFor(next, "antigravity")
	if !prevOK && !currOK {
		return false
	}
	if prev.Status != curr.Status {
		return true
	}
	return prev.Status == "ready" && prev.Version != curr.Version
}

func (d *Daemon) runtimeInventoryWithRevision() ([]string, json.RawMessage, []transport.RegistrationObservation, uint64) {
	d.inventoryMu.RLock()
	defer d.inventoryMu.RUnlock()
	return append([]string(nil), d.runtimes...),
		append(json.RawMessage(nil), d.runtimeDiagnostics...),
		append([]transport.RegistrationObservation(nil), d.runtimeObservations...),
		d.diagnosticsRevision
}

func nextRevisionAbove(minimum uint64, observations []transport.RegistrationObservation) uint64 {
	next := max(minimum, 1)
	for _, observation := range observations {
		if observation.Revision >= next {
			next = saturatingIncrement(observation.Revision)
		}
	}
	return next
}

func saturatingIncrement(revision uint64) uint64 {
	if revision == math.MaxUint64 {
		return math.MaxUint64
	}
	return revision + 1
}

func (d *Daemon) advanceDiagnosticsRevisionAbove(observations []transport.RegistrationObservation, snapshotRevision uint64) uint64 {
	if len(observations) == 0 {
		return snapshotRevision
	}
	d.inventoryMu.Lock()
	defer d.inventoryMu.Unlock()
	previous := d.diagnosticsRevision
	d.diagnosticsRevision = nextRevisionAbove(d.diagnosticsRevision, observations)
	if previous == snapshotRevision {
		return d.diagnosticsRevision
	}
	return snapshotRevision
}

func (d *Daemon) clearDiagnosticsStream(stream transport.Stream) {
	d.connectionMu.Lock()
	if d.diagnosticsStream == stream {
		d.diagnosticsStream = nil
		d.sentDiagnosticsRevision = 0
		d.modelInvokeOutcomes.Store(false)
		d.modelGatewayUnavailable.Store(false)
		d.byokAuthenticationFailed.Store(false)
		d.runtimeFailureDetail.Store(false)
		d.operationBackgroundWait.Store(false)
		d.dynamicReasoningEfforts.Store(false)
		d.windowsGitBashFeature.Store(false)
		d.byokConcurrency.Store(false)
		d.antigravityModelSource.Store(false)
		d.runtimeAvailableVersion.Store(false)
		d.antigravityHistory.Store(false)
		d.antigravityUsageProvider.Store(false)
		d.piUsageProvider.Store(false)
		d.modelInvokeUsageDetails.Store(false)
		d.modelInvokeDelta.Store(false)
		d.sessionCompactUsage.Store(false)
		d.prestartRuntimeStages.Store(false)
		d.localModelLoadingStatus.Store(false)
		d.browserPairing.Store(false)
	}
	if d.localModelsStream == stream {
		d.localModelsStream = nil
		d.localModelsDiagnostics.Store(false)
		d.localModelsEngine.Store(false)
		d.localModelsConcurrencyProbe.Store(false)
		d.localModelsExternalHolders.Store(false)
		d.localModelsStorage.Store(false)
		d.localModelsAdmissionV2.Store(false)
		d.localModelsCatalogV2.Store(false)
		d.localModelsBestForTier.Store(false)
		d.localModelsDownloadSource.Store(false)
		d.localModelsForwardCompat.Store(false)
		d.localModelsEngineUpgrade.Store(false)
		d.localModelUnavailable.Store(false)
	}
	if d.localModelsKitStream == stream {
		d.localModelsKitStream = nil
		d.localModelsKitUpdate.Store(false)
	}
	if d.localSpeechStream == stream {
		d.localSpeechStream = nil
		d.localSpeechForwardCompat.Store(false)
	}
	if d.localTtsStream == stream {
		d.localTtsStream = nil
	}
	d.connectionMu.Unlock()
}

// capabilities lists the host features this Computer has; everything else is
// part of protocol 2 itself.
func (d *Daemon) capabilities() []string {
	// Every platform answers computer_permission: a non-macOS Computer
	// reports that it has no permissions to grant.
	capabilities := []string{wire.CapabilityComputerPermissions}
	if d.browserConnections != nil {
		capabilities = append(capabilities, wire.CapabilityBrowserConnection)
	}
	return capabilities
}

func (d *Daemon) handleLocalSkillCommand(ctx context.Context, stream transport.Stream, command protocol.Command) error {
	if d.localSkills == nil {
		return errors.New("Local Skill catalog is unavailable")
	}
	outcome, err := d.localSkills.Handle(ctx, command.Payload)
	if err != nil {
		return err
	}
	var header struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(outcome, &header); err != nil || header.Outcome == "" {
		return errors.New("Local Skill catalog returned an invalid outcome")
	}
	route := protocol.EventCapabilitySkillsScanned
	if header.Outcome == wire.OutcomeFailed {
		route = protocol.EventCapabilitySkillsFailed
	}
	return stream.Send(ctx, protocol.Event{
		Type: route, ProtocolVersion: command.ProtocolVersion,
		CommandID: command.CommandID, RunnerID: command.RunnerID,
		TenantID: command.TenantID, OwnerActorID: command.OwnerActorID,
		ConnectionEpoch: command.ConnectionEpoch, SentAt: time.Now().UTC(), Payload: outcome,
	})
}

func mergeRegistrationObservations(discovered, retained []transport.RegistrationObservation) []transport.RegistrationObservation {
	values := make(map[string]transport.RegistrationObservation, len(discovered)+len(retained))
	for _, observation := range retained {
		key := observation.TenantID + "\x00" + observation.OwnerActorID + "\x00" + observation.ProviderType
		values[key] = observation
	}
	for _, observation := range discovered {
		key := observation.TenantID + "\x00" + observation.OwnerActorID + "\x00" + observation.ProviderType
		if retainedObservation, ok := values[key]; ok {
			// Server snapshots and local probes have independent counters. Use
			// the current probe's state, advancing past the retained high-water
			// mark instead of replaying a stale unavailable/offline observation.
			if observation.Revision <= retainedObservation.Revision {
				observation.Revision = retainedObservation.Revision + 1
			}
		}
		values[key] = observation
	}
	result := make([]transport.RegistrationObservation, 0, len(values))
	for _, observation := range values {
		result = append(result, observation)
	}
	sort.Slice(result, func(i, j int) bool {
		left := result[i].TenantID + "\x00" + result[i].OwnerActorID + "\x00" + result[i].ProviderType
		right := result[j].TenantID + "\x00" + result[j].OwnerActorID + "\x00" + result[j].ProviderType
		return left < right
	})
	return result
}

// Losing a Gateway session that lasted this long restarts backoff at the
// shortest delay; quicker rejections keep backing off.
const stableGatewayConnection = time.Minute

// A restarting Agent Service is back within seconds; escalating backoff from
// refused dials would delay the first user message after the deploy.
const gatewayRestartRedialWindow = 2 * time.Minute

func defaultRetryDelay(override func(int) time.Duration) func(int) time.Duration {
	if override != nil {
		return override
	}
	return func(attempt int) time.Duration {
		if attempt < 0 {
			attempt = 0
		}
		if attempt > 5 {
			attempt = 5
		}
		ceiling := time.Second * time.Duration(1<<attempt)
		// Jitter keeps Computers that lose a shared link from redialing in lockstep.
		return ceiling/2 + mathrand.N(ceiling/2+1) //nolint:gosec // reconnect jitter is not security sensitive
	}
}

// The ledger keeps the original payload so a later compatible peer can replay it.
func (d *Daemon) negotiatedPrestartStatus(event protocol.Event) protocol.Event {
	if d.prestartRuntimeStages.Load() || event.Type != protocol.EventOperationEvent || !bytes.Contains(event.Payload, []byte(`"stage"`)) {
		return event
	}
	var status struct{ Type, Status, Stage string }
	if json.Unmarshal(event.Payload, &status) == nil && status.Type == "status.changed" && status.Status == "queued" &&
		(status.Stage == "retrying_model" || status.Stage == "compacting_context") {
		event.Payload = json.RawMessage(`{"type":"status.changed","status":"working"}`)
	}
	return event
}

func (d *Daemon) replayRetainedEvents(ctx context.Context, stream transport.Stream, operationIDs []string) error {
	events, err := d.ledger.Replay(ctx, operationIDs)
	if err != nil {
		return err
	}
	usageFeatures := d.usageProviderFeatures()
	allowByokAuthFailed := d.byokAuthenticationFailed.Load()
	for _, event := range events {
		event, err = transport.BoundToolOutput(event)
		if err != nil {
			return err
		}
		event = downgradeUnsupportedUsageProviders(event, usageFeatures)
		event = downgradeUnsupportedFailureCode(event, allowByokAuthFailed)
		event = d.negotiatedPrestartStatus(event)
		if err := stream.Send(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

// setLocalSpeechStream updates the live stream used to publish runner.local_speech snapshots.
func (d *Daemon) setLocalSpeechStream(stream transport.Stream, enabled bool) {
	d.connectionMu.Lock()
	if enabled {
		d.localSpeechStream = stream
	} else {
		d.localSpeechStream = nil
	}
	d.connectionMu.Unlock()
}

// setLocalTtsStream updates the live stream used to publish runner.local_tts snapshots.
func (d *Daemon) setLocalTtsStream(stream transport.Stream, enabled bool) {
	d.connectionMu.Lock()
	if enabled {
		d.localTtsStream = stream
	} else {
		d.localTtsStream = nil
	}
	d.connectionMu.Unlock()
}

// activateStreamAndReplay makes stream the live connection; localModels says
// whether its Agent Service accepts runner.local_models. It publishes the
// latest runtime diagnostics when inventory advanced after runner.hello, when
// the Agent Service advertises dynamic_reasoning_efforts / byok_concurrency
// and runner.hello stripped those fields, or when a Windows Computer reports
// negotiated windows_git_bash availability.
func (d *Daemon) activateStreamAndReplay(ctx context.Context, stream transport.Stream, operationIDs []string, localModels bool, helloRev uint64) error {
	d.connectionMu.Lock()
	defer d.connectionMu.Unlock()
	d.diagnosticsStream = stream
	d.sentDiagnosticsRevision = helloRev
	d.operationStream = stream
	d.localModelsStream = nil
	if localModels {
		d.localModelsStream = stream
	}
	if err := d.replayRetainedEvents(ctx, stream, operationIDs); err != nil {
		return err
	}
	allowDynamicEfforts := d.dynamicReasoningEfforts.Load()
	allowAvailableVersion := d.runtimeAvailableVersion.Load()
	reportWindowsGitBash := d.WindowsGitBashReport()
	allowByokConcurrency := d.byokConcurrency.Load()
	// Lock order is strictly connectionMu -> inventoryMu; never invert.
	d.inventoryMu.Lock()
	latestRev := d.diagnosticsRevision
	latestDiag := append(json.RawMessage(nil), d.runtimeDiagnostics...)
	helloFiltered, _ := filterGatewayDiagnosticsJSON(d.runtimeDiagnostics, false, false, false)
	postWelcomeDiag, _ := filterGatewayDiagnosticsJSON(d.runtimeDiagnostics, allowDynamicEfforts, allowAvailableVersion, allowByokConcurrency)
	unlockedByWelcome := !bytes.Equal(helloFiltered, postWelcomeDiag)
	needPublish := len(latestDiag) > 0 &&
		((helloRev != 0 && latestRev > d.sentDiagnosticsRevision) ||
			unlockedByWelcome ||
			reportWindowsGitBash != nil)
	if needPublish && latestRev <= d.sentDiagnosticsRevision {
		d.diagnosticsRevision = nextRevisionAbove(saturatingIncrement(d.diagnosticsRevision), d.runtimeObservations)
		latestRev = d.diagnosticsRevision
	}
	d.inventoryMu.Unlock()
	if needPublish {
		latestDiag = postWelcomeDiag
		if err := stream.Send(ctx, protocol.Event{
			Type: protocol.EventRuntimeDiagnostics, ProtocolVersion: d.protocolVersion,
			RunnerID: d.computerID, Revision: latestRev, SentAt: time.Now().UTC(),
			WindowsGitBash: reportWindowsGitBash,
			Payload:        latestDiag,
		}); err != nil {
			return err
		}
		d.sentDiagnosticsRevision = max(d.sentDiagnosticsRevision, latestRev)
	}
	return nil
}

// filterLegacyAgentRunnerEfforts returns a copy of records with any non-legacy
// runtime.reasoning_effort removed so runner.hello remains valid for older
// Agent Services enforcing the 7-value enum schema.
func filterLegacyAgentRunnerEfforts(records []assignment.Record) []assignment.Record {
	if len(records) == 0 {
		return records
	}
	result := make([]assignment.Record, len(records))
	for i, record := range records {
		result[i] = record
		if len(record.Runtime) == 0 {
			continue
		}
		var runtimeFields map[string]json.RawMessage
		if json.Unmarshal(record.Runtime, &runtimeFields) != nil {
			continue
		}
		rawEffort, ok := runtimeFields["reasoning_effort"]
		if !ok {
			continue
		}
		var effort string
		if json.Unmarshal(rawEffort, &effort) != nil || provider.LegacyRuntimeReasoningEffort(effort) {
			continue
		}
		delete(runtimeFields, "reasoning_effort")
		if encoded, err := json.Marshal(runtimeFields); err == nil {
			result[i].Runtime = encoded
		}
	}
	return result
}

func filterGatewayDiagnosticsJSON(raw json.RawMessage, allowDynamicEfforts, allowAvailableVersion, allowByokConcurrency bool) (json.RawMessage, bool) {
	if len(raw) == 0 || (allowDynamicEfforts && allowAvailableVersion && allowByokConcurrency) {
		return raw, false
	}
	var diagnostics []provider.RuntimeDiagnostic
	if json.Unmarshal(raw, &diagnostics) != nil {
		return raw, false
	}
	changed := false
	if !allowDynamicEfforts {
		var effortChanged bool
		diagnostics, effortChanged = provider.FilterLegacyReasoningEfforts(diagnostics)
		changed = changed || effortChanged
	}
	if !allowAvailableVersion {
		var versionChanged bool
		diagnostics, versionChanged = provider.StripAvailableVersions(diagnostics)
		changed = changed || versionChanged
	}
	if !allowByokConcurrency {
		var concurrencyChanged bool
		diagnostics, concurrencyChanged = provider.StripRuntimeModelConcurrency(diagnostics)
		changed = changed || concurrencyChanged
	}
	if !changed {
		return raw, false
	}
	encoded, err := json.Marshal(diagnostics)
	if err != nil {
		return raw, false
	}
	return encoded, true
}

// deliverRecordedOperationEvent reports how long the delivery waited for the
// connection lock separately from the stream send, for event timing logs.
func (d *Daemon) deliverRecordedOperationEvent(ctx context.Context, event protocol.Event) (connectionLockWait, send time.Duration) {
	lockStartedAt := time.Now()
	d.connectionMu.Lock()
	defer d.connectionMu.Unlock()
	connectionLockWait = time.Since(lockStartedAt)
	if d.operationStream == nil {
		return connectionLockWait, 0
	}
	event = downgradeUnsupportedUsageProviders(event, d.usageProviderFeatures())
	event = downgradeUnsupportedFailureCode(event, d.byokAuthenticationFailed.Load())
	event = d.negotiatedPrestartStatus(event)
	sendStartedAt := time.Now()
	_ = d.operationStream.Send(ctx, event)
	return connectionLockWait, time.Since(sendStartedAt)
}

func (d *Daemon) heartbeatLoop(ctx context.Context, stream transport.Stream, intervalMs int64) {
	if intervalMs < 1000 {
		return
	}
	ticker := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_ = stream.Send(ctx, protocol.Event{
				Type: protocol.EventRunnerHeartbeat, ProtocolVersion: d.protocolVersion,
				RunnerID: d.computerID, SentAt: now.UTC(), Payload: mustJSON(struct {
					ActiveOperationIDs []string `json:"active_operation_ids"`
				}{d.activeOperationIDs()}),
			})
		}
	}
}

func connectionNonce() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("generate connection nonce: %w", err)
	}
	return "nonce-" + hex.EncodeToString(value), nil
}

func (d *Daemon) applyRegistrationSnapshot(ctx context.Context, stream transport.Stream, command protocol.Command) error {
	d.admissionMu.Lock()
	defer d.admissionMu.Unlock()
	var snapshot []transport.RuntimeRegistration
	if err := json.Unmarshal(command.Payload, &snapshot); err != nil {
		return d.finishFailure(ctx, stream, command, operationCodeExecutionFailed, fmt.Sprintf("invalid registration snapshot: %v", err))
	}
	for _, item := range snapshot {
		if !d.runtimeEnabled(item.Observation.ProviderType) {
			return d.finishFailure(ctx, stream, command, operationCodeRuntimeNotEnabled, "Runtime is not enabled on this Computer")
		}
	}
	d.authorityRevision++
	var maxRevision uint64
	for _, item := range snapshot {
		observation := registration.Observation{
			RegistrationID: item.RegistrationID,
			Key: registration.Key{
				DaemonID: d.daemonID, TenantID: item.Observation.TenantID,
				OwnerActorID: item.Observation.OwnerActorID, ProviderType: item.Observation.ProviderType,
			},
			Status: registration.Status(item.Observation.Status), Revision: item.Observation.Revision,
			Capabilities: append([]string{}, item.Observation.Capabilities...),
		}
		applied, err := d.registrations.Apply(ctx, observation)
		if err != nil {
			return d.finishFailure(ctx, stream, command, operationCodeExecutionFailed, err.Error())
		}
		maxRevision = max(maxRevision, item.Observation.Revision, applied.Revision)
	}
	if maxRevision > 0 {
		d.inventoryMu.Lock()
		if maxRevision >= d.diagnosticsRevision {
			d.diagnosticsRevision = saturatingIncrement(maxRevision)
		}
		d.inventoryMu.Unlock()
	}
	payload := mustJSON(struct {
		Count int `json:"count"`
	}{len(snapshot)})
	return stream.Send(ctx, protocol.Event{
		Type:            protocol.EventRuntimeObserved,
		CommandID:       command.CommandID,
		ProtocolVersion: d.protocolVersion,
		ConnectionEpoch: command.ConnectionEpoch,
		SentAt:          time.Now().UTC(),
		Payload:         payload,
	})
}

func registrationObservations(items []registration.Observation) []transport.RegistrationObservation {
	result := make([]transport.RegistrationObservation, 0, len(items))
	for _, item := range items {
		result = append(result, transport.RegistrationObservation{
			TenantID:           item.Key.TenantID,
			OwnerActorID:       item.Key.OwnerActorID,
			ProviderType:       item.Key.ProviderType,
			Status:             string(item.Status),
			Revision:           item.Revision,
			Capabilities:       append([]string{}, item.Capabilities...),
			RuntimeDiagnostics: json.RawMessage(`{}`),
		})
	}
	return result
}
