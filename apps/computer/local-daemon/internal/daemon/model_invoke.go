package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// modelInvokeLogReasonLimit keeps a failed call's log line short; the full
// receipt reason still goes to the Agent Service.
const modelInvokeLogReasonLimit = 300

// serviceFeatureModelInvokeOutcomes in runner.welcome's service_features says
// the Agent Service accepts context_too_long and unsupported outcomes on
// executed model_invoke. Older services close the connection on them.
const serviceFeatureModelInvokeOutcomes = "model_invoke_outcomes"

// serviceFeatureModelInvokeDelta in runner.welcome's service_features says the
// Agent Service accepts model_invoke.delta frames streamed during a call.
const serviceFeatureModelInvokeDelta = "model_invoke_delta"

// modelInvokeDeltaMaxChunkBytes bounds one streamed model_invoke.delta payload
// below the contract's 65536-byte limit.
const modelInvokeDeltaMaxChunkBytes = 32 << 10

// ModelInvoker runs one execute model_invoke on a local Runtime.
type ModelInvoker interface {
	Invoke(ctx context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult
	// Close stops the processes it keeps between calls.
	Close()
}

// modelInvoke is the Daemon's record of one in-flight model invocation. It has no
// Context, takes no Operation slot and is never written to the ledger: a lost
// connection or a drain kills its process and nobody replays it.
type modelInvoke struct {
	id       string
	cancel   context.CancelFunc
	canceled bool
	done     chan struct{}
}

type modelInvokeRequest struct {
	InvokeID                  string                     `json:"invoke_id"`
	Model                     string                     `json:"model"`
	Mode                      string                     `json:"mode"`
	ReasoningEffort           string                     `json:"reasoning_effort"`
	Instructions              string                     `json:"instructions"`
	Input                     string                     `json:"input"`
	OutputSchema              json.RawMessage            `json:"output_schema"`
	WorkspaceFiles            []provider.ModelInvokeFile `json:"workspace_files"`
	TimeoutMS                 int64                      `json:"timeout_ms"`
	MaxOutputChars            int                        `json:"max_output_chars"`
	SessionKey                string                     `json:"session_key"`
	ExpectedSessionInstanceID string                     `json:"expected_session_instance_id,omitempty"`
	WakeLocalModel            *bool                      `json:"wake_local_model,omitempty"`
	StreamDeltas              bool                       `json:"stream_deltas,omitempty"`
}

func (r modelInvokeRequest) wakeLocalModel() bool {
	return r.WakeLocalModel == nil || *r.WakeLocalModel
}

// handleModelInvoke admits one model call and runs it off the receive loop.
// The Agent Service's model scheduler decides how many run at once; a call the
// Daemon refuses is answered at once and nothing is queued.
func (d *Daemon) handleModelInvoke(ctx context.Context, stream transport.Stream, command protocol.Command) error {
	var request modelInvokeRequest
	if err := json.Unmarshal(command.Payload, &request); err != nil {
		return fmt.Errorf("decode model invocation: %w", err)
	}
	if request.InvokeID == "" {
		return errors.New("model invocation is incomplete")
	}
	receivedAt := time.Now()
	slog.Info("runner.model.invoke", "phase", "received", "invoke_id", request.InvokeID,
		"agent_id", command.AgentID, "runtime_type", command.RuntimeType, "model", request.Model, "mode", request.Mode)
	d.admissionMu.Lock()
	result := d.modelInvokeBlocked(command, request)
	var entry *modelInvoke
	var invokeCtx context.Context
	if result.Outcome == "" {
		d.modelInvokeMu.Lock()
		if d.modelInvokes[request.InvokeID] != nil {
			result = provider.ModelInvokeResult{Outcome: provider.ModelInvokeFailed, Reason: "Model invocation is already running"}
		} else {
			var cancel context.CancelFunc
			invokeCtx, cancel = context.WithCancel(ctx)
			entry = &modelInvoke{id: request.InvokeID, cancel: cancel, done: make(chan struct{})}
			d.modelInvokes[request.InvokeID] = entry
		}
		d.modelInvokeMu.Unlock()
	}
	d.admissionMu.Unlock()
	if entry == nil {
		return d.sendModelInvoked(ctx, stream, command, request.InvokeID, result, time.Since(receivedAt))
	}
	d.cancelRoomPrefixWarmup()
	d.preparationWG.Add(1)
	go func() {
		defer d.preparationWG.Done()
		d.runModelInvoke(invokeCtx, stream, command, request, entry, receivedAt)
	}()
	return nil
}

// modelInvokeBlocked returns the outcome for a call the Daemon must refuse, or
// an empty result. The caller holds admissionMu.
func (d *Daemon) modelInvokeBlocked(command protocol.Command, request modelInvokeRequest) provider.ModelInvokeResult {
	if d.draining {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnavailable, Reason: "Local Computer Daemon is draining"}
	}
	d.activeMu.Lock()
	stopped := d.locallyStopped[command.AgentID]
	d.activeMu.Unlock()
	if stopped {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnavailable, Reason: "Agent Runner is locally stopped"}
	}
	if d.runtimeCleanupUnconfirmed(command.RuntimeType) {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeRuntimeUnavailable, Reason: cleanupUnconfirmedMessage}
	}
	if d.modelInvoker == nil {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeRuntimeUnavailable, Reason: "Model invocation is unavailable"}
	}
	if request.Model == "" && d.modelInvokeUnready != nil && d.modelInvokeUnready(command.RuntimeType) {
		if !request.wakeLocalModel() {
			return provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnavailable, Reason: "Local model is on standby"}
		}
		// Pi lists the Computer's downloaded local models so a Run or model
		// call that names one can load it, but a legacy call that names no
		// model cannot run when none is loaded.
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeRuntimeUnavailable, Reason: "The Runtime has no loaded model"}
	}
	if reason := invalidModelInvokeRequest(request); reason != "" {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeFailed, Reason: reason}
	}
	return provider.ModelInvokeResult{}
}

// invalidModelInvokeRequest restates the schema's cross-field rules so a call
// the Agent should never send fails instead of running.
func invalidModelInvokeRequest(request modelInvokeRequest) string {
	switch request.ReasoningEffort {
	case "none", "low", "medium", "high":
	default:
		return "Model invocation reasoning effort is invalid"
	}
	switch request.Mode {
	case provider.ModelInvokeStructured:
		var schema map[string]any
		if json.Unmarshal(request.OutputSchema, &schema) != nil || schema == nil {
			return "Structured model invocation requires an output schema"
		}
	case provider.ModelInvokeText:
	case provider.ModelInvokeWorkspace:
	default:
		return "Model invocation mode is invalid"
	}
	if request.Mode != provider.ModelInvokeWorkspace && len(request.WorkspaceFiles) != 0 {
		return "Only workspace model invocations carry files"
	}
	if request.Input == "" {
		return "Model invocation input is empty"
	}
	return ""
}

func (d *Daemon) runModelInvoke(ctx context.Context, stream transport.Stream, command protocol.Command, request modelInvokeRequest, entry *modelInvoke, receivedAt time.Time) {
	slog.Info("runner.model.invoke", "phase", "started", "invoke_id", entry.id)
	var result provider.ModelInvokeResult
	wake := request.wakeLocalModel()
	if !wake {
		// Take the use lease before checking health so an idle sweeper tick
		// cannot start unloading the model between IsLoadedHealthy and Invoke.
		releaseLocalModel := d.acquireLocalModelUse(command.RuntimeType, request.Model)
		if !d.isLocalModelLoadedHealthy(ctx, command.RuntimeType, request.Model) {
			releaseLocalModel()
			result = provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnavailable, Reason: "Local model is on standby"}
		} else if failureCode, err := d.ensureModelGateway(ctx, command.RuntimeType, request.Model, false); err != nil {
			releaseLocalModel()
			result = modelGatewayInvokeFailure(ctx, failureCode, err)
		} else {
			result = d.invokeModelWithLease(ctx, stream, command, request, entry, releaseLocalModel)
		}
	} else if failureCode, err := d.ensureModelGateway(ctx, command.RuntimeType, request.Model, false); err != nil {
		result = modelGatewayInvokeFailure(ctx, failureCode, err)
	} else if failureCode, err := d.ensureLocalModel(ctx, command.RuntimeType, request.Model); err != nil {
		result = localModelInvokeFailure(ctx, failureCode, err)
	} else {
		releaseLocalModel := d.acquireLocalModelUse(command.RuntimeType, request.Model)
		result = d.invokeModelWithLease(ctx, stream, command, request, entry, releaseLocalModel)
	}
	entry.cancel()
	d.modelInvokeMu.Lock()
	if d.modelInvokes[entry.id] == entry {
		delete(d.modelInvokes, entry.id)
		if entry.done != nil {
			close(entry.done)
		}
	}
	d.modelInvokeMu.Unlock()
	if err := d.sendModelInvoked(context.WithoutCancel(ctx), stream, command, entry.id, result, time.Since(receivedAt)); err != nil {
		slog.Debug("runner.model.invoke receipt unavailable", "invoke_id", entry.id)
	}
}

func (d *Daemon) invokeModelWithLease(ctx context.Context, stream transport.Stream, command protocol.Command, request modelInvokeRequest, entry *modelInvoke, releaseLocalModel func()) provider.ModelInvokeResult {
	defer releaseLocalModel()
	piDir, model := d.managedPiDirForModel(command.RuntimeType, request.Model)
	var envOverrides map[string]string
	if piDir != "" {
		envOverrides = map[string]string{"PI_CODING_AGENT_DIR": piDir}
	}
	piNativeJSONSchema := d.piSupportsNativeJSONSchema(command.RuntimeType, model, request.StreamDeltas)
	reasoningEffort := d.resolveModelInvokeThinkingLevel(command.RuntimeType, model, request.Mode, request.ReasoningEffort, request.StreamDeltas, piNativeJSONSchema)
	timeout := time.Duration(request.TimeoutMS) * time.Millisecond
	invokeCtx, cancelInvoke := context.WithTimeout(ctx, provider.ModelInvokeTimeout(timeout))
	var (
		finished     atomic.Bool
		emittedDelta atomic.Bool
		deltaMu      sync.Mutex
		deltaClosed  bool
	)
	defer func() {
		finished.Store(true)
		cancelInvoke()
		// Wait for any in-flight onDelta call that entered before finished was
		// set (unblocked by cancelInvoke) so no model_invoke.delta can race
		// after the terminal executed:model_invoke event.
		deltaMu.Lock()
		deltaClosed = true
		deltaMu.Unlock()
	}()
	var onDelta func(string)
	if request.StreamDeltas && d.modelInvokeDelta.Load() && stream != nil {
		var seq atomic.Int64
		onDelta = func(chunk string) {
			if chunk == "" || finished.Load() || invokeCtx.Err() != nil {
				return
			}
			deltaMu.Lock()
			defer deltaMu.Unlock()
			if deltaClosed || finished.Load() || invokeCtx.Err() != nil {
				return
			}
			for len(chunk) > 0 {
				if finished.Load() || invokeCtx.Err() != nil {
					return
				}
				part := chunk
				if len(part) > modelInvokeDeltaMaxChunkBytes {
					part = sliceUTF8Prefix(chunk, modelInvokeDeltaMaxChunkBytes)
					if part == "" {
						return
					}
				}
				chunk = chunk[len(part):]
				n := seq.Add(1) - 1
				emittedDelta.Store(true)
				if err := d.sendModelInvokeDelta(invokeCtx, stream, command, entry.id, n, part); err != nil {
					return
				}
			}
		}
	}
	invokeReq := provider.ModelInvokeRequest{
		RuntimeType: command.RuntimeType, Model: model, Mode: request.Mode, ReasoningEffort: reasoningEffort,
		Instructions: request.Instructions, Input: request.Input, OutputSchema: request.OutputSchema,
		WorkspaceFiles: request.WorkspaceFiles, Timeout: timeout,
		SessionKey: request.SessionKey, ExpectedSessionInstanceID: request.ExpectedSessionInstanceID, MaxOutputChars: request.MaxOutputChars,
		PiNativeJSONSchema: piNativeJSONSchema,
		LocalEngine:        d.resolveLocalPiEngine(command.RuntimeType, model),
		Environment:        envOverrides,
		StreamDeltas:       request.StreamDeltas,
		OnDelta:            onDelta,
	}
	result := d.networkUnavailableModelInvoke(ctx, entry.id, command.RuntimeType, model, d.modelInvoker.Invoke(ctx, invokeReq))
	if piNativeJSONSchema &&
		request.Mode == provider.ModelInvokeStructured &&
		strings.TrimSpace(request.ExpectedSessionInstanceID) == "" &&
		(!request.StreamDeltas || !emittedDelta.Load()) &&
		result.Outcome == provider.ModelInvokeFailed &&
		!result.SessionMismatch &&
		ctx.Err() == nil &&
		invokeCtx.Err() == nil {
		// Some OpenAI-compatible proxies/servers reject complex or long
		// response_format json_schema calls with HTTP 502 while handling the
		// exact same prompt cleanly under prompt-level schema instructions.
		// Streaming structured calls also fall back while zero deltas have
		// reached the caller; once any delta is emitted, retrying is forbidden
		// to prevent duplicating streamed speech. Delta turns bound to an
		// existing resident session (ExpectedSessionInstanceID != "") skip
		// fallback so the caller re-seeds cleanly, and fallback runs stateless
		// (empty SessionKey) so it never retains a non-native resident Pi
		// session whose signature would mismatch Turn 2.
		fallbackReq := invokeReq
		fallbackReq.PiNativeJSONSchema = false
		fallbackReq.SessionKey = ""
		fallbackReq.ExpectedSessionInstanceID = ""
		fallbackReq.ReasoningEffort = d.resolveModelInvokeThinkingLevel(
			command.RuntimeType,
			model,
			request.Mode,
			request.ReasoningEffort,
			request.StreamDeltas,
			false,
		)
		if deadline, ok := invokeCtx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return result
			}
			fallbackReq.Timeout = remaining
		}
		slog.Warn("runner.model.invoke.native_schema_fallback",
			"invoke_id", entry.id,
			"model", model,
			"stream_deltas", request.StreamDeltas,
			"reason", result.Reason,
		)
		result = d.networkUnavailableModelInvoke(ctx, entry.id, command.RuntimeType, model, d.modelInvoker.Invoke(ctx, fallbackReq))
	}
	return result
}

func sliceUTF8Prefix(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && (text[end]&0xc0) == 0x80 {
		end--
	}
	return text[:end]
}

func (d *Daemon) sendModelInvokeDelta(ctx context.Context, stream transport.Stream, command protocol.Command, invokeID string, seq int64, delta string) error {
	payload := map[string]any{
		"type":       wire.TypeModelInvokeDelta,
		"command_id": command.CommandID,
		"runner_id":  command.RunnerID,
		"invoke_id":  invokeID,
		"seq":        seq,
		"delta":      delta,
	}
	return stream.Send(ctx, protocol.Event{
		Type:            protocol.EventModelInvokeDelta,
		ProtocolVersion: command.ProtocolVersion,
		CommandID:       command.CommandID,
		SentAt:          time.Now().UTC(),
		Payload:         mustJSON(payload),
	})
}

// localModelInvokeFailure answers a Pi model call whose library model could
// not be loaded, matching ensureLocalModel on a Run.
func localModelInvokeFailure(ctx context.Context, _ string, err error) provider.ModelInvokeResult {
	if ctx.Err() != nil {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled, Reason: "Model invocation was canceled"}
	}
	reason := "The local model could not be loaded"
	var loadErr *localmodels.LocalModelLoadError
	if errors.As(err, &loadErr) && loadErr.Code != "" {
		reason += " (" + loadErr.Code + ")"
	}
	return provider.ModelInvokeResult{Outcome: provider.ModelInvokeRuntimeUnavailable, Reason: reason}
}

// modelGatewayInvokeFailure answers a model call whose Runtime's gateway
// could not be mounted. When the tool could not reach the endpoint or the
// network, the call is unavailable, so the caller waits for this Computer as
// it does for a disconnected one; otherwise the Computer is online, its
// Runtime cannot run the call, and the reason names the tool's code.
func modelGatewayInvokeFailure(ctx context.Context, failureCode string, err error) provider.ModelInvokeResult {
	if ctx.Err() != nil {
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled, Reason: "Model invocation was canceled"}
	}
	reason := "The model gateway could not be started"
	var sourceErr *localmodels.ModelSourceError
	if errors.As(err, &sourceErr) {
		reason += " (" + sourceErr.Code + ")"
	}
	switch failureCode {
	case "authentication_required", "byok_authentication_failed":
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeAuthRequired, Reason: reason}
	case "network_error":
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnavailable, Reason: reason}
	}
	return provider.ModelInvokeResult{Outcome: provider.ModelInvokeRuntimeUnavailable, Reason: reason}
}

// cancelModelInvoke cancels one in-flight model call; its canceled receipt
// follows unless it finished first. A call that is not running is already
// answered, so the cancel does nothing.
func (d *Daemon) cancelModelInvoke(command protocol.Command) error {
	var cancel wire.ModelInvokeCancel
	if err := json.Unmarshal(command.Payload, &cancel); err != nil {
		return fmt.Errorf("decode model invocation cancel: %w", err)
	}
	if cancel.InvokeID == "" {
		return errors.New("model invocation cancel is incomplete")
	}
	d.modelInvokeMu.Lock()
	defer d.modelInvokeMu.Unlock()
	entry := d.modelInvokes[cancel.InvokeID]
	if entry == nil {
		slog.Info("runner.model.invoke", "phase", "cancel_ignored", "invoke_id", cancel.InvokeID, "cancellation_source", cancel.Reason)
		return nil
	}
	entry.canceled = true
	entry.cancel()
	slog.Info("runner.model.invoke", "phase", "cancel_requested", "invoke_id", entry.id, "cancellation_source", cancel.Reason)
	return nil
}

// cancelModelInvokes cancels every in-flight model call; each still sends its
// canceled receipt if the connection is open.
func (d *Daemon) cancelModelInvokes(source string) {
	d.modelInvokeMu.Lock()
	defer d.modelInvokeMu.Unlock()
	for _, entry := range d.modelInvokes {
		entry.canceled = true
		entry.cancel()
		slog.Info("runner.model.invoke", "phase", "cancel_requested", "invoke_id", entry.id, "cancellation_source", source)
	}
}

func (d *Daemon) sendModelInvoked(ctx context.Context, stream transport.Stream, command protocol.Command, invokeID string, result provider.ModelInvokeResult, duration time.Duration) error {
	outcome := result.Outcome
	if !d.modelInvokeOutcomes.Load() {
		switch outcome {
		case provider.ModelInvokeContextTooLong:
			outcome = provider.ModelInvokeFailed
		case provider.ModelInvokeUnsupported:
			outcome = provider.ModelInvokeRuntimeUnavailable
		}
	}
	if outcome == provider.ModelInvokeRateLimited && !d.byokConcurrency.Load() {
		outcome = provider.ModelInvokeFailed
	}
	payload := map[string]any{
		"type": wire.TypeExecuted, "kind": wire.KindModelInvoke, "command_id": command.CommandID, "runner_id": command.RunnerID,
		"invoke_id": invokeID, "outcome": outcome, "duration_ms": duration.Milliseconds(),
	}
	// The Gateway closes the connection on a frame its schema rejects, so
	// optional fields are sent only when they fit it.
	// A session call that stopped early carries what it streamed so far.
	if outcome != provider.ModelInvokeCompleted && result.Text != "" {
		payload["text"] = result.Text
	}
	if outcome == provider.ModelInvokeCompleted {
		payload["text"] = result.Text
		if result.WorkspaceFiles != nil {
			payload["workspace_files"] = result.WorkspaceFiles
		}
	}
	if result.Usage != nil {
		payload["usage"] = modelInvokedUsagePayload(result.Usage, d.modelInvokeUsageDetails.Load())
	}
	if result.Model != "" && len(result.Model) <= 200 {
		payload["model"] = result.Model
	}
	if result.RuntimeVersion != "" && len(result.RuntimeVersion) <= 128 {
		payload["runtime_version"] = result.RuntimeVersion
	}
	if d.modelInvokeDelta.Load() {
		if outcome == provider.ModelInvokeCompleted && result.StatefulSession {
			payload["stateful_session"] = true
			if result.SessionInstanceID != "" && len(result.SessionInstanceID) <= 128 {
				payload["session_instance_id"] = result.SessionInstanceID
			}
		}
		if outcome != provider.ModelInvokeCompleted && result.SessionMismatch {
			payload["session_mismatch"] = true
		}
	}
	if reason := receiptReason(redact.Text(result.Reason)); reason != "" && outcome != provider.ModelInvokeCompleted {
		payload["reason"] = reason
	}
	encoded := mustJSON(payload)
	if len(encoded) > transport.MaxFrameBytes {
		// JSON escaping and base64 can push a reply that is within the text
		// and tree bounds past the frame limit, and an oversized frame would
		// close the connection for every other Operation on it.
		slog.Warn("runner.model.invoke", "phase", "reply_oversized", "invoke_id", invokeID, "frame_bytes", len(encoded))
		for _, field := range []string{"text", "workspace_files"} {
			delete(payload, field)
		}
		outcome = provider.ModelInvokeFailed
		payload["outcome"] = outcome
		payload["reason"] = "Model invocation reply exceeds the Runner Gateway frame limit"
		encoded = mustJSON(payload)
	}
	attrs := []any{"phase", outcome, "invoke_id", invokeID, "duration_ms", duration.Milliseconds()}
	// The reason sent above is already redacted, so a diagnostics bundle can
	// show why a call failed without leaking a credential.
	if reason, _ := payload["reason"].(string); reason != "" {
		if runes := []rune(reason); len(runes) > modelInvokeLogReasonLimit {
			reason = string(runes[:modelInvokeLogReasonLimit])
		}
		attrs = append(attrs, "reason", reason)
	}
	slog.Info("runner.model.invoke", attrs...)
	return stream.Send(ctx, protocol.Event{
		Type: protocol.EventModelInvoked, ProtocolVersion: command.ProtocolVersion, CommandID: command.CommandID,
		SentAt: time.Now().UTC(), Payload: encoded,
	})
}

func modelInvokedUsagePayload(usage *provider.ModelInvokeUsage, includeDetails bool) map[string]any {
	outTokens := max(usage.OutputTokens, 0)
	payload := map[string]any{
		"input_tokens":        max(usage.InputTokens, 0),
		"cached_input_tokens": max(usage.CachedInputTokens, 0),
		"output_tokens":       outTokens,
	}
	if !includeDetails {
		return payload
	}
	payload["input_includes_cached"] = true
	if usage.CacheWriteInputTokens > 0 {
		payload["cache_write_input_tokens"] = usage.CacheWriteInputTokens
	}
	if usage.ReasoningTokens > 0 && usage.ReasoningTokens <= outTokens {
		payload["reasoning_tokens"] = usage.ReasoningTokens
	}
	return payload
}
