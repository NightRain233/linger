package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const (
	piModelSessionIdle     = defaultModelSessionIdle
	piModelSessionMaxInput = defaultModelSessionMaxInput

	piModelSessionMaxBuffer    = modelSessionMaxBuffer
	piModelSessionPartialBytes = modelSessionPartialBytes
	piModelSessionBlankRun     = modelSessionBlankRun
	piModelSessionAbortWait    = 300 * time.Millisecond
)

// ErrPiModelSessionBusy reports that the session's resident process is
// answering another call or the session pool is full. The caller runs this
// call on its own.
var ErrPiModelSessionBusy = errors.New("Pi model session is busy")

// ErrPiModelOutputLimit means the session turn exceeded its call's
// MaxOutputChars or output buffer limit and was stopped; the answer carries
// what it streamed.
var ErrPiModelOutputLimit = errors.New("Pi model reply exceeded its output limit")

// PiModelFailureError carries the classified failure metadata reported on a
// failed Pi model session turn.
type PiModelFailureError struct {
	FailureCode string
	Message     string
	Diagnostics RuntimeFailureDiagnostics
}

// Error returns the failure message.
func (e *PiModelFailureError) Error() string { return e.Message }

// PiModelRuntime describes the installed Pi runtime for resident model
// sessions.
type PiModelRuntime struct {
	Executable          string
	Version             string
	Model               string
	Environment         map[string]string
	Dir                 string
	Root                string
	ManagedMCPExtension string
	ConfigDigest        string
	LocalEngine         string
	Logger              *slog.Logger
}

// PiModelCall is one turn in a resident Pi model session.
type PiModelCall struct {
	Session                   string
	ExpectedSessionInstanceID string
	Instructions              string
	Input                     string
	OutputSchema              json.RawMessage
	PiNativeJSONSchema        bool
	Effort                    string
	MaxOutputChars            int
	// OnDelta, when non-nil, receives streamed reply chunks as Pi emits them.
	OnDelta func(string)
}

// PiModelAnswer is the final message of a Pi session turn and its per-turn
// token usage.
type PiModelAnswer struct {
	Text              string
	Model             string
	Input             int64
	CachedInput       int64
	CacheWrite        int64
	Output            int64
	Reasoning         int64
	SessionRetained   bool
	SessionInstanceID string
}

// PiModelSessions manages resident tool-free `pi --mode rpc --no-session --no-tools`
// processes for calls that share a Session key. Instructions and optional
// native JSON schema extensions are loaded once at startup and subsequent turns
// reuse the live RPC process in memory without per-turn Node.js startup or
// handshake overhead.
type PiModelSessions struct {
	// Idle stops an unused session after this long without a call; zero uses
	// ten minutes.
	Idle time.Duration
	// MaxInputTokens retires a session once a turn's total input reaches it;
	// zero uses 150,000 capped at 75% of the model's reported context window.
	MaxInputTokens int64
	// MaxProcs caps concurrent resident sessions; zero uses 4.
	MaxProcs int

	pool modelSessionPool[*piModelSession]
}

type piModelSession struct {
	opTemp        *localworkspace.OperationTemp
	proc          *piProcess
	model         string
	localEngine   string
	contextWindow int
	maxTokens     int
	turns         int
	logger        *slog.Logger
	abortOnce     sync.Once
	stopOnce      sync.Once
}

func piModelSessionSignature(runtime PiModelRuntime, call PiModelCall) string {
	digest := sha256.New()
	modePart := "text"
	if len(bytes.TrimSpace(call.OutputSchema)) > 0 {
		if call.PiNativeJSONSchema {
			modePart = "structured-native"
		} else {
			modePart = "structured"
		}
	}
	envPart := strings.Join(piShapeEnv(childEnvironment(runtime.Environment)), "\x00")
	parts := []string{
		runtime.Executable,
		runtime.Version,
		runtime.Model,
		runtime.Dir,
		runtime.ManagedMCPExtension,
		runtime.ConfigDigest,
		normalizePiLocalEngine(runtime.LocalEngine),
		envPart,
		modePart,
		call.Instructions,
		string(call.OutputSchema),
		strings.TrimSpace(call.Effort),
	}
	for _, part := range parts {
		_, _ = fmt.Fprintf(digest, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func (s *PiModelSessions) maxInputFor(contextWindow int) int64 {
	if s.MaxInputTokens > 0 {
		return s.MaxInputTokens
	}
	limit := piModelSessionMaxInput
	if contextWindow > 0 {
		if windowCap := int64(contextWindow) * 3 / 4; windowCap > 0 && windowCap < limit {
			limit = windowCap
		}
	}
	return limit
}

func (s *PiModelSessions) poolConfig() modelSessionPoolConfig[*piModelSession] {
	return modelSessionPoolConfig[*piModelSession]{
		idle:     s.Idle,
		maxProcs: s.MaxProcs,
		busyErr:  ErrPiModelSessionBusy,
		alive: func(sess *piModelSession) bool {
			return sess != nil && sess.proc != nil && sess.proc.alive()
		},
		stop: func(sess *piModelSession) {
			sess.stop()
		},
	}
}

// Run answers one call on its session's resident Pi process, starting one when
// needed. Any failure, limit breach, empty reply, or input-size threshold
// retires the process so the next call starts fresh.
func (s *PiModelSessions) Run(
	ctx context.Context,
	runtime PiModelRuntime,
	call PiModelCall,
) (PiModelAnswer, error) {
	sig := piModelSessionSignature(runtime, call)
	cfg := s.poolConfig()
	entry, err := s.pool.acquire(
		cfg,
		call.Session,
		call.ExpectedSessionInstanceID,
		sig,
		runtime.Root,
		runtime.Logger,
		func() (*piModelSession, error) {
			return startPiModelSession(ctx, runtime, call)
		},
	)
	if err != nil {
		return PiModelAnswer{}, err
	}

	sess := entry.session
	answer, totalInput, cancelTriggered, err := sess.runTurn(ctx, call)

	shouldRetire := err != nil ||
		cancelTriggered ||
		strings.TrimSpace(answer.Text) == "" ||
		totalInput >= s.maxInputFor(sess.contextWindow)
	var stopRetire func(*piModelSession)
	if err != nil || cancelTriggered {
		stopRetire = (*piModelSession).abortAndStop
	}
	answer.SessionRetained, answer.SessionInstanceID = s.pool.release(cfg, entry, shouldRetire, stopRetire)
	return answer, err
}

// Close stops every resident Pi model session and cleans up its temporary
// directories.
func (s *PiModelSessions) Close() {
	s.pool.close((*piModelSession).stop)
}

func startPiModelSession(
	ctx context.Context,
	runtime PiModelRuntime,
	call PiModelCall,
) (*piModelSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(runtime.Executable) == "" {
		return nil, errors.New("Pi executable path is empty")
	}
	thinking, err := piThinkingLevel(call.Effort)
	if err != nil {
		return nil, err
	}
	if runtime.Model != "" && runtime.Model != piDefaultModel && !IsManagedPiModel(runtime.Model) {
		return nil, ErrPiModelAuthenticationRequired
	}
	opTemp, err := localworkspace.PreparePrivateTemp(runtime.Root, "linger-pi-session-")
	if err != nil {
		return nil, err
	}
	instructionsFile := ""
	if call.Instructions != "" {
		instructionsFile = filepath.Join(opTemp.Path, "instructions.md")
		if err := privatefs.WriteFile(instructionsFile, []byte(call.Instructions), true); err != nil {
			_ = opTemp.Close()
			return nil, fmt.Errorf("write Pi session instructions: %w", err)
		}
	}
	extensionFile := ""
	if call.PiNativeJSONSchema && len(bytes.TrimSpace(call.OutputSchema)) > 0 {
		extensionFile, err = WritePiStructuredOutputExtension(opTemp.Path, call.OutputSchema)
		if err != nil {
			_ = opTemp.Close()
			return nil, fmt.Errorf("write Pi structured output extension: %w", err)
		}
	}
	args := append([]string{"--mode", "rpc", "--no-session", "--no-tools"}, PiRPCResourceArgs(instructionsFile)...)
	if extensionFile != "" {
		args = append(args, "--extension", extensionFile)
	}
	if runtime.Model != "" && runtime.Model != piDefaultModel {
		args = append(args, "--model", runtime.Model)
	}
	if thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	env := runtime.Environment
	if extensionFile != "" && runtime.ManagedMCPExtension != "" {
		env = maps.Clone(runtime.Environment)
		if env == nil {
			env = make(map[string]string, 2)
		}
		piExtensionNodePath(env, runtime.ManagedMCPExtension)
	}
	retainTemp, err := opTemp.Retain()
	if err != nil {
		_ = opTemp.Close()
		return nil, err
	}
	var releaseOnce sync.Once
	releaseResources := func() error {
		var releaseErr error
		releaseOnce.Do(func() {
			releaseErr = retainTemp()
		})
		return releaseErr
	}
	logger := runtime.Logger
	if logger == nil {
		logger = slog.Default()
	}
	profile := Profile{
		Program:             runtime.Executable,
		Env:                 env,
		ManagedMCPExtension: runtime.ManagedMCPExtension,
		Logger:              logger,
	}
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := ownedCommand(procCtx, profileInvocation(runtime.Executable, nil, env), args...)
	cmd.Dir = runtime.Dir
	cmd.WaitDelay = piChildPipeDrain
	proc, err := piLaunch(profile, cmd)
	if err != nil {
		procCancel()
		_ = releaseResources()
		_ = opTemp.Close()
		return nil, err
	}
	proc.sessionDir = opTemp.Path
	proc.cancel = procCancel
	proc.releaseTemp = releaseResources
	proc.providerEndpoints = piLoadProviderEndpoints(piAgentDirFromEnv(childEnvironment(env)))
	proc.strataPinActive = strings.TrimSpace(env[piStrataPinEnvKey]) != ""
	proc.res.bind(opTemp.Path, profile)
	proc.run()

	sess := &piModelSession{
		opTemp:      opTemp,
		proc:        proc,
		model:       strings.TrimSpace(runtime.Model),
		localEngine: normalizePiLocalEngine(runtime.LocalEngine),
		logger:      logger,
	}

	watcher := watchSessionCancel(ctx, sess.stop)
	probeCtx, cancelProbe := context.WithTimeout(ctx, piStartupBudget)
	state, err := proc.call(probeCtx, "get_state", nil, nil)
	var catalog piCatalogState
	if err != nil || json.Unmarshal(state.Data, &catalog) != nil {
		cancelProbe()
		watcher.disarm()
		sess.stop()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, errors.New("Pi background model state could not be read")
	}
	if !IsManagedPiProvider(catalog.Model.Provider) {
		cancelProbe()
		watcher.disarm()
		sess.stop()
		return nil, ErrPiModelAuthenticationRequired
	}
	if clamped, ok := piStateThinkingLevel(catalog, thinking); ok {
		if _, err := proc.call(probeCtx, "set_thinking_level", map[string]any{"level": clamped}, nil); err != nil {
			cancelProbe()
			watcher.disarm()
			sess.stop()
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			return nil, errors.New("Pi background thinking level could not be applied")
		}
	}
	cancelProbe()
	if watcher.disarm() {
		sess.stop()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, context.Canceled
	}
	if reported := piQualifiedModel(catalog.Model.Provider, catalog.Model.ID); reported != "" {
		sess.model = reported
	}
	sess.contextWindow = piModelPositiveInt(catalog.Model.ContextWindow)
	sess.maxTokens = piModelPositiveInt(catalog.Model.MaxTokens)
	return sess, nil
}

func (s *piModelSession) abortAndStop() {
	if s == nil {
		return
	}
	s.abortOnce.Do(func() {
		if s.proc != nil && s.proc.alive() {
			abortCtx, cancel := context.WithTimeout(context.Background(), piModelSessionAbortWait)
			_, _ = s.proc.call(abortCtx, "abort", nil, nil)
			cancel()
		}
	})
	s.stop()
}

func (s *piModelSession) stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.proc != nil {
			confirmed := s.proc.stop()
			if confirmed {
				piResidents.forget(s.proc)
			} else {
				piResidents.hold(s.proc)
			}
		}
		if s.opTemp != nil {
			_ = s.opTemp.Close()
		}
	})
}

type piSessionTurnOutcome struct {
	promptErr error
	settled   bool
}

func (s *piModelSession) runTurn(ctx context.Context, call PiModelCall) (answer PiModelAnswer, totalInput int64, cancelTriggered bool, err error) {
	if s.proc == nil || !s.proc.alive() {
		return PiModelAnswer{Model: s.model}, 0, false, &PiModelFailureError{Message: "Pi session process is no longer running"}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	watcher := watchSessionCancel(ctx, s.abortAndStop)
	defer func() {
		if watcher.disarm() {
			cancelTriggered = true
		}
	}()

	turn := newPiTurn(runCtx, cancel, s.proc, s.turns > 0, releaseFence{}, s.logger)
	turn.strataPinActive = s.proc.strataPinActive
	turn.localEngine = s.localEngine
	turn.oneShot = true
	turn.contextWindow = s.contextWindow
	turn.maxTokens = s.maxTokens
	if err := s.proc.bind(turn); err != nil {
		return PiModelAnswer{Model: s.model}, 0, watcher.disarm(), err
	}

	doneCh := make(chan piSessionTurnOutcome, 1)
	go func() {
		var outcome piSessionTurnOutcome
		if err := turn.sendPrompt(call.Input); err != nil {
			outcome.promptErr = err
		} else {
			settledCh := turn.settledCh()
			select {
			case <-settledCh:
				outcome.settled = true
			case <-s.proc.closed:
				select {
				case <-settledCh:
					outcome.settled = true
				default:
				}
			case <-runCtx.Done():
			}
			if outcome.settled {
				turn.timing("pi.agent_settled")
			}
		}
		turn.mu.Lock()
		turn.stopping = true
		turn.mu.Unlock()
		s.proc.unbind(turn)
		turn.emitMu.Lock()
		turn.eventsClosed = true
		close(turn.events)
		turn.emitMu.Unlock()
		doneCh <- outcome
	}()

	tracker := newOutputLimitTracker(piModelSessionMaxBuffer, call.MaxOutputChars, piModelSessionBlankRun)
	overflowTriggered := false
	for event := range turn.events {
		if event.Kind != EventText || event.Body == "" {
			continue
		}
		if overflowTriggered {
			continue
		}
		delta := event.Body
		if tracker.observe(delta) {
			overflowTriggered = true
			cancel()
			go s.abortAndStop()
		} else if call.OnDelta != nil {
			call.OnDelta(delta)
		}
	}

	outcome := <-doneCh
	cancelTriggered = watcher.disarm()

	turn.mu.Lock()
	output := turn.output
	failure := turn.failure
	failureCode := turn.failureCode
	diagnostics := turn.diagnostics.clone()
	aborted := turn.aborted
	sawAssistant := turn.sawAssistant
	usageMap := maps.Clone(turn.usage)
	turn.mu.Unlock()

	var (
		input, cacheRead, cacheWrite, outputTokens, reasoning int64
		reportedModel                                         string
	)
	for modelKey, count := range usageMap {
		if reportedModel == "" && modelKey != "" {
			reportedModel = modelKey
		}
		out := max(count.Output, 0)
		input += max(count.Input, 0) + max(count.CacheRead, 0) + max(count.CacheWrite, 0)
		cacheRead += max(count.CacheRead, 0)
		cacheWrite += max(count.CacheWrite, 0)
		outputTokens += out
		reasoning += min(max(count.Reasoning, 0), out)
	}
	if reportedModel != "" {
		s.model = reportedModel
	} else {
		reportedModel = s.model
	}

	answer = PiModelAnswer{
		Model:       reportedModel,
		Input:       input,
		CachedInput: cacheRead,
		CacheWrite:  cacheWrite,
		Output:      outputTokens,
		Reasoning:   reasoning,
	}

	if ctx.Err() != nil || cancelTriggered {
		answer.Text = tracker.partial(piModelSessionPartialBytes)
		cause := context.Cause(ctx)
		if cause == nil {
			cause = context.Canceled
		}
		return answer, input, true, cause
	}
	if tracker.overflowed {
		answer.Text = tracker.partial(piModelSessionPartialBytes)
		return answer, input, false, ErrPiModelOutputLimit
	}
	logTurnFailure := func(reason string) {
		if s.logger == nil {
			return
		}
		attrs := []any{
			"reason", reason,
			"settled", outcome.settled,
			"aborted", aborted,
			"saw_assistant", sawAssistant,
			"failure_code", failureCode,
			"has_prompt_err", outcome.promptErr != nil,
		}
		if sanitized := diagnostics.Sanitized(); sanitized != nil {
			if sanitized.Code != "" {
				attrs = append(attrs, "diag_code", sanitized.Code)
			}
			if sanitized.StatusCode != nil {
				attrs = append(attrs, "diag_status", *sanitized.StatusCode)
			}
			if sanitized.ExitCode != nil {
				attrs = append(attrs, "diag_exit", *sanitized.ExitCode)
			}
			if sanitized.Signal != "" {
				attrs = append(attrs, "diag_signal", sanitized.Signal)
			}
		}
		s.logger.Warn("pi.model_session.turn_failed", attrs...)
	}

	if outcome.promptErr != nil {
		logTurnFailure("prompt_error")
		answer.Text = tracker.partial(piModelSessionPartialBytes)
		return answer, input, false, &PiModelFailureError{Message: outcome.promptErr.Error()}
	}
	if !outcome.settled {
		logTurnFailure("unsettled")
		msg := failure
		if msg == "" {
			msg = "Pi exited before agent_settled"
		}
		answer.Text = tracker.partial(piModelSessionPartialBytes)
		return answer, input, false, &PiModelFailureError{
			FailureCode: failureCode,
			Message:     msg,
			Diagnostics: diagnostics,
		}
	}
	if aborted || failure != "" {
		logTurnFailure("aborted_or_failed")
		msg := failure
		if msg == "" {
			msg = "Pi aborted the turn"
		}
		return answer, input, false, &PiModelFailureError{
			FailureCode: failureCode,
			Message:     msg,
			Diagnostics: diagnostics,
		}
	}
	if !sawAssistant {
		logTurnFailure("no_assistant")
		return answer, input, false, &PiModelFailureError{Message: "Pi settled without an assistant result"}
	}
	if len(output) > piModelSessionMaxBuffer || (call.MaxOutputChars > 0 && utf8.RuneCountInString(output) > call.MaxOutputChars) {
		answer.Text = truncateBytes(output, piModelSessionPartialBytes)
		return answer, input, false, ErrPiModelOutputLimit
	}
	s.turns++
	answer.Text = output
	return answer, input, false, nil
}
