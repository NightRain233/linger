package native

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const (
	claudeModelSessionIdle     = defaultModelSessionIdle
	claudeModelSessionMaxInput = defaultModelSessionMaxInput

	claudeModelSessionMaxLineBytes = 4 << 20
	claudeModelSessionMaxBuffer    = modelSessionMaxBuffer
	claudeModelSessionPartialBytes = modelSessionPartialBytes
	claudeModelSessionBlankRun     = modelSessionBlankRun
	claudeModelSessionStderrLimit  = 64 << 10
	claudeModelSessionExitWait     = 3 * time.Second
	claudeModelSessionTermWait     = 2 * time.Second
	claudeModelSessionGroupWait    = 2 * time.Second
	claudeModelSessionPipeDrain    = 2 * time.Second
)

// ErrClaudeModelSessionBusy reports that the session's resident process is
// answering another call or the session pool is full. The caller runs this
// call on its own.
var ErrClaudeModelSessionBusy = errors.New("Claude model session is busy")

// ErrClaudeModelOutputLimit means the session turn exceeded its call's
// MaxOutputChars or output buffer limit and was stopped; the answer carries
// what it streamed.
var ErrClaudeModelOutputLimit = errors.New("Claude model reply exceeded its output limit")

// ClaudeModelFailureError carries the classified failure metadata reported on
// a failed Claude model session turn.
type ClaudeModelFailureError struct {
	FailureCode string
	Message     string
	Stderr      string
	Diagnostics RuntimeFailureDiagnostics
}

// Error returns the failure message.
func (e *ClaudeModelFailureError) Error() string { return e.Message }

// ClaudeModelRuntime describes the installed Claude runtime for resident model
// sessions.
type ClaudeModelRuntime struct {
	Executable      string
	Version         string
	Model           string
	Environment     map[string]string
	Dir             string
	Root            string
	AuthFingerprint string
	Logger          *slog.Logger
}

// ClaudeModelCall is one turn in a resident Claude model session.
type ClaudeModelCall struct {
	Session                   string
	ExpectedSessionInstanceID string
	Instructions              string
	Input                     string
	OutputSchema              json.RawMessage
	Effort                    string
	MaxOutputChars            int
	// OnDelta, when non-nil, receives streamed reply chunks as Claude emits them.
	OnDelta func(string)
}

// ClaudeModelAnswer is the final message of a Claude session turn and its
// per-turn token usage.
type ClaudeModelAnswer struct {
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

// ClaudeModelSessions manages resident headless `claude -p` processes
// (`--input-format stream-json --output-format stream-json`) for calls that
// share a Session key. The system prompt is passed once via
// `--system-prompt-file` and each turn writes only the new user input on stdin
// so the provider serves the unchanged prompt and conversation prefix from
// cache without per-turn process startup overhead.
type ClaudeModelSessions struct {
	// Idle stops an unused session after this long without a call; zero uses
	// ten minutes.
	Idle time.Duration
	// MaxInputTokens retires a session once a turn's total input reaches it;
	// zero uses 150,000.
	MaxInputTokens int64
	// MaxProcs caps concurrent resident sessions; zero uses 4.
	MaxProcs int

	pool modelSessionPool[*claudeModelSession]
}

type claudeModelSession struct {
	structured bool
	opTemp     *localworkspace.OperationTemp
	proc       *claudeModelProcess
	reader     *bufio.Reader
	model      string
	stopOnce   sync.Once
}

func claudeModelSessionSignature(runtime ClaudeModelRuntime, call ClaudeModelCall) string {
	digest := sha256.New()
	modePart := "text"
	if len(bytes.TrimSpace(call.OutputSchema)) > 0 {
		modePart = "structured"
	}
	parts := []string{
		runtime.Executable,
		runtime.Version,
		runtime.Model,
		runtime.Dir,
		runtime.AuthFingerprint,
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

func (s *ClaudeModelSessions) maxInput() int64 {
	if s.MaxInputTokens > 0 {
		return s.MaxInputTokens
	}
	return claudeModelSessionMaxInput
}

func (s *ClaudeModelSessions) poolConfig() modelSessionPoolConfig[*claudeModelSession] {
	return modelSessionPoolConfig[*claudeModelSession]{
		idle:     s.Idle,
		maxProcs: s.MaxProcs,
		busyErr:  ErrClaudeModelSessionBusy,
		alive: func(sess *claudeModelSession) bool {
			return sess != nil && sess.proc != nil && sess.proc.alive()
		},
		stop: func(sess *claudeModelSession) {
			sess.stop()
		},
	}
}

// Run answers one call on its session's resident Claude process, starting one
// when needed. Any failure, limit breach, or input-size threshold retires the
// process so the next call starts fresh.
func (s *ClaudeModelSessions) Run(
	ctx context.Context,
	runtime ClaudeModelRuntime,
	call ClaudeModelCall,
) (ClaudeModelAnswer, error) {
	sig := claudeModelSessionSignature(runtime, call)
	cfg := s.poolConfig()
	entry, err := s.pool.acquire(
		cfg,
		call.Session,
		call.ExpectedSessionInstanceID,
		sig,
		runtime.Root,
		runtime.Logger,
		func() (*claudeModelSession, error) {
			return startClaudeModelSession(ctx, runtime, call)
		},
	)
	if err != nil {
		return ClaudeModelAnswer{}, err
	}

	sess := entry.session
	answer, totalInput, cancelTriggered, err := sess.runTurn(ctx, call)

	shouldRetire := err != nil ||
		cancelTriggered ||
		strings.TrimSpace(answer.Text) == "" ||
		totalInput >= s.maxInput()
	var stopRetire func(*claudeModelSession)
	if err != nil || cancelTriggered {
		stopRetire = (*claudeModelSession).terminate
	}
	answer.SessionRetained, answer.SessionInstanceID = s.pool.release(cfg, entry, shouldRetire, stopRetire)
	return answer, err
}

// Close terminates every resident Claude model session concurrently and cleans
// up its temporary directories.
func (s *ClaudeModelSessions) Close() {
	s.pool.close((*claudeModelSession).terminate)
}

func claudeModelSessionArgs(model, effort, systemPromptFile string, outputSchema json.RawMessage) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
	}
	if systemPromptFile != "" {
		args = append(args, "--system-prompt-file", systemPromptFile)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if len(bytes.TrimSpace(outputSchema)) > 0 {
		args = append(args, "--json-schema", string(outputSchema))
	}
	args = append(args,
		"--tools", "",
		"--permission-mode", "dontAsk",
		"--safe-mode",
		"--strict-mcp-config",
		"--no-session-persistence",
		"--disable-slash-commands",
	)
	switch strings.TrimSpace(effort) {
	case "":
	case "none":
		args = append(args, "--thinking", "disabled")
	default:
		args = append(args, "--effort", strings.TrimSpace(effort))
	}
	return args
}

func startClaudeModelSession(
	ctx context.Context,
	runtime ClaudeModelRuntime,
	call ClaudeModelCall,
) (*claudeModelSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(runtime.Executable) == "" {
		return nil, errors.New("Claude executable path is empty")
	}
	opTemp, err := localworkspace.PreparePrivateTemp(runtime.Root, "linger-claude-session-")
	if err != nil {
		return nil, err
	}
	systemPromptFile := ""
	if call.Instructions != "" {
		systemPromptFile = filepath.Join(opTemp.Path, "system-prompt.md")
		if err := privatefs.WriteFile(systemPromptFile, []byte(call.Instructions), true); err != nil {
			_ = opTemp.Close()
			return nil, fmt.Errorf("write Claude session system prompt: %w", err)
		}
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
	structured := len(bytes.TrimSpace(call.OutputSchema)) > 0
	args := claudeModelSessionArgs(runtime.Model, call.Effort, systemPromptFile, call.OutputSchema)
	proc, err := startClaudeModelProcess(profileInvocation(runtime.Executable, nil, runtime.Environment), runtime.Dir, logger, args)
	if err != nil {
		_ = releaseResources()
		_ = opTemp.Close()
		return nil, err
	}
	proc.releaseTemp = releaseResources
	proc.res.bind(opTemp.Path, Profile{Program: runtime.Executable, Env: runtime.Environment, Logger: logger})
	return &claudeModelSession{
		structured: structured,
		opTemp:     opTemp,
		proc:       proc,
		reader:     bufio.NewReaderSize(proc.stdout, 64<<10),
		model:      strings.TrimSpace(runtime.Model),
	}, nil
}

func (s *claudeModelSession) stop() {
	s.stopWith(false)
}

func (s *claudeModelSession) terminate() {
	if s == nil {
		return
	}
	// Escalate any already-running graceful stop() immediately so cancel or
	// shutdown never waits out stopTree's stdin-EOF grace behind stopOnce.
	if s.proc != nil {
		s.proc.escalateTerminate()
	}
	s.stopWith(true)
}

func (s *claudeModelSession) stopWith(immediate bool) {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.proc != nil {
			var confirmed bool
			if immediate {
				confirmed = s.proc.terminate()
			} else {
				confirmed = s.proc.stop()
			}
			if confirmed {
				claudeModelResidents.forget(s.proc)
			} else {
				claudeModelResidents.hold(s.proc)
			}
		}
		if s.opTemp != nil {
			_ = s.opTemp.Close()
		}
	})
}

type claudeModelStderrBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *claudeModelStderrBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *claudeModelStderrBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var claudeModelResidents = newResidentTable[*claudeModelProcess]("claude_model")

type claudeModelProcess struct {
	res    residency
	pid    int
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	stderr *claudeModelStderrBuffer
	exited chan struct{}
	cancel context.CancelFunc

	terminateOnce sync.Once
	terminateCh   chan struct{}

	waitMu  sync.Mutex
	waitErr error

	releaseOnce sync.Once
	releaseTemp func() error
}

func startClaudeModelProcess(inv Invocation, dir string, logger *slog.Logger, args []string) (*claudeModelProcess, error) {
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()
		return nil, err
	}
	procCtx, cancel := context.WithCancel(context.Background())
	stderr := &claudeModelStderrBuffer{limit: claudeModelSessionStderrLimit}
	cmd := ownedCommand(procCtx, inv, args...)
	cmd.Dir = dir
	cmd.WaitDelay = claudeModelSessionPipeDrain
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinRead, stdoutWrite, stderr
	startErr := process.Start(cmd)
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()
	if startErr != nil {
		cancel()
		_ = stdinWrite.Close()
		_ = stdoutRead.Close()
		return nil, fmt.Errorf("Claude could not be started: %w", ExplainExecError(startErr))
	}
	if logger != nil {
		logRuntimeLaunch(logger, "claude", "model-session", cmd)
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	p := &claudeModelProcess{
		pid:         pid,
		cmd:         cmd,
		stdin:       stdinWrite,
		stdout:      stdoutRead,
		stderr:      stderr,
		exited:      make(chan struct{}),
		terminateCh: make(chan struct{}),
		cancel:      cancel,
	}
	go func() {
		waitErr := cmd.Wait()
		p.waitMu.Lock()
		p.waitErr = waitErr
		p.waitMu.Unlock()
		close(p.exited)
	}()
	return p, nil
}

func (p *claudeModelProcess) residency() *residency { return &p.res }

func (p *claudeModelProcess) residentAttrs() []any { return []any{"pid", p.pid} }

func (p *claudeModelProcess) alive() bool {
	return !p.res.isStopping() && !p.gone()
}

func (p *claudeModelProcess) gone() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (p *claudeModelProcess) exitError() error {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	return p.waitErr
}

func claudeWaitDone(done <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func claudeWaitDoneOrChannel(done, wake <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-wake:
		select {
		case <-done:
			return true
		default:
			return false
		}
	case <-timer.C:
		return false
	}
}

func (p *claudeModelProcess) escalateTerminate() {
	p.terminateOnce.Do(func() {
		if p.terminateCh != nil {
			close(p.terminateCh)
		}
		go func() { _ = p.stdin.Close() }()
		go func() { _ = p.stdout.Close() }()
		_ = process.Signal(p.cmd, syscall.SIGTERM)
	})
}

func (p *claudeModelProcess) stop() bool {
	return p.res.stop(p.stopTree)
}

func (p *claudeModelProcess) terminate() bool {
	p.escalateTerminate()
	return p.res.stop(p.terminateTree)
}

func (p *claudeModelProcess) stopTree() bool {
	go func() { _ = p.stdin.Close() }()
	if !claudeWaitDoneOrChannel(p.exited, p.terminateCh, claudeModelSessionExitWait) {
		_ = process.Signal(p.cmd, syscall.SIGTERM)
		if !claudeWaitDone(p.exited, claudeModelSessionTermWait) {
			_ = process.Signal(p.cmd, syscall.SIGKILL)
			go func() { _ = p.stdout.Close() }()
			<-p.exited
		}
	}
	if !process.WaitEmpty(p.cmd, 100*time.Millisecond) {
		_ = process.Signal(p.cmd, syscall.SIGKILL)
	}
	confirmed := process.WaitEmpty(p.cmd, claudeModelSessionGroupWait)
	_ = p.stdout.Close()
	if !confirmed {
		return false
	}
	p.release()
	return true
}

// terminateTree ends an active-turn Claude process immediately on cancellation
// or stdout overflow: it closes both stdin and stdout (breaking any full-pipe
// write deadlock) and sends SIGTERM right away instead of waiting on stdin EOF.
func (p *claudeModelProcess) terminateTree() bool {
	p.escalateTerminate()
	if !claudeWaitDone(p.exited, claudeModelSessionTermWait) {
		_ = process.Signal(p.cmd, syscall.SIGKILL)
		<-p.exited
	}
	if !process.WaitEmpty(p.cmd, 100*time.Millisecond) {
		_ = process.Signal(p.cmd, syscall.SIGKILL)
	}
	confirmed := process.WaitEmpty(p.cmd, claudeModelSessionGroupWait)
	_ = p.stdout.Close()
	if !confirmed {
		return false
	}
	p.release()
	return true
}

func (p *claudeModelProcess) release() {
	p.releaseOnce.Do(func() {
		if p.cancel != nil {
			p.cancel()
		}
		process.Release(p.cmd)
		if p.releaseTemp != nil {
			_ = p.releaseTemp()
		}
	})
}

type claudeSessionTurnStream struct {
	streamed    string
	overflowed  bool
	finalResult *ClaudeStreamResult
}

func readClaudeSessionStreamLine(r *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			return nil, true, nil
		}
		buf = append(buf, chunk...)
		if err == nil {
			return bytes.TrimRight(buf, "\r\n"), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimRight(buf, "\r\n"), false, err
	}
}

func readClaudeSessionTurnStream(
	reader *bufio.Reader,
	structured bool,
	maxOutputChars int,
	onDelta func(string),
	onOverflow func(),
) claudeSessionTurnStream {
	var (
		out     claudeSessionTurnStream
		tracker = newOutputLimitTracker(claudeModelSessionMaxBuffer, maxOutputChars, claudeModelSessionBlankRun)
		parser  = NewClaudeStreamParser(structured)
	)
	for {
		line, oversized, readErr := readClaudeSessionStreamLine(reader, claudeModelSessionMaxLineBytes)
		if oversized {
			out.overflowed = true
			onOverflow()
			break
		}
		delta, res := parser.ObserveLine(line)
		if res != nil {
			out.finalResult = res
		}
		if delta != "" {
			if tracker.observe(delta) {
				out.overflowed = true
				onOverflow()
			} else if onDelta != nil {
				onDelta(delta)
			}
		}
		if out.overflowed || out.finalResult != nil || readErr != nil {
			break
		}
	}
	out.streamed = tracker.text()
	return out
}

func (s *claudeModelSession) runTurn(ctx context.Context, call ClaudeModelCall) (answer ClaudeModelAnswer, totalInput int64, cancelTriggered bool, err error) {
	watcher := watchSessionCancel(ctx, s.terminate)
	defer func() {
		if watcher.disarm() {
			cancelTriggered = true
		}
	}()

	wireMessage, err := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": call.Input,
		},
	})
	if err != nil {
		return ClaudeModelAnswer{}, 0, watcher.disarm(), err
	}
	if _, err := s.proc.stdin.Write(append(wireMessage, '\n')); err != nil {
		return ClaudeModelAnswer{}, 0, watcher.disarm(), s.failureError(ctx, "", err)
	}

	turnStream := readClaudeSessionTurnStream(s.reader, s.structured, call.MaxOutputChars, call.OnDelta, s.terminate)
	cancelTriggered = watcher.disarm()

	answer = ClaudeModelAnswer{Model: s.model}
	if turnStream.finalResult != nil {
		if m := turnStream.finalResult.SingleModel(); m != "" {
			s.model = m
			answer.Model = m
		}
		if input, cached, cacheWrite, output, reasoning, ok := turnStream.finalResult.UsageTotals(); ok {
			totalInput = input
			answer.Input = input
			answer.CachedInput = cached
			answer.CacheWrite = cacheWrite
			answer.Output = output
			answer.Reasoning = reasoning
		}
	}

	if ctx.Err() != nil || cancelTriggered {
		answer.Text = truncateBytes(turnStream.streamed, claudeModelSessionPartialBytes)
		cause := context.Cause(ctx)
		if cause == nil {
			cause = context.Canceled
		}
		return answer, totalInput, true, cause
	}
	if turnStream.overflowed {
		answer.Text = truncateBytes(turnStream.streamed, claudeModelSessionPartialBytes)
		return answer, totalInput, false, ErrClaudeModelOutputLimit
	}
	if turnStream.finalResult == nil {
		claudeWaitDone(s.proc.exited, claudeModelSessionExitWait)
		answer.Text = truncateBytes(turnStream.streamed, claudeModelSessionPartialBytes)
		return answer, totalInput, false, s.failureError(ctx, "", s.proc.exitError())
	}
	if turnStream.finalResult.IsError {
		var diag RuntimeFailureDiagnostics
		if turnStream.finalResult.APIErrorStatus != 0 {
			status := int(turnStream.finalResult.APIErrorStatus)
			diag.StatusCode = &status
		}
		failureCode := ""
		if strings.TrimSpace(turnStream.finalResult.TerminalReason) == "prompt_too_long" {
			failureCode = "context_too_long"
		}
		msg := strings.TrimSpace(turnStream.finalResult.Result)
		if msg == "" {
			msg = "Claude session turn failed"
		}
		return answer, totalInput, false, &ClaudeModelFailureError{
			FailureCode: failureCode,
			Message:     msg,
			Stderr:      s.proc.stderr.text(),
			Diagnostics: diag,
		}
	}

	text := turnStream.finalResult.Result
	if s.structured {
		raw := bytes.TrimSpace(turnStream.finalResult.StructuredOutput)
		if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			text = string(raw)
		}
	}
	if len(text) > claudeModelSessionMaxBuffer || (call.MaxOutputChars > 0 && utf8.RuneCountInString(text) > call.MaxOutputChars) {
		answer.Text = truncateBytes(text, claudeModelSessionPartialBytes)
		return answer, totalInput, false, ErrClaudeModelOutputLimit
	}
	if strings.TrimSpace(text) == "" {
		return answer, totalInput, false, &ClaudeModelFailureError{
			Message: "Runtime exited without a reply",
			Stderr:  s.proc.stderr.text(),
		}
	}
	answer.Text = text
	return answer, totalInput, false, nil
}

func (s *claudeModelSession) failureError(ctx context.Context, resultErr string, ioErr error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	stderrText := s.proc.stderr.text()
	msg := strings.TrimSpace(resultErr)
	if msg == "" {
		msg = strings.TrimSpace(stderrText)
	}
	if msg == "" {
		if ioErr != nil {
			msg = "Claude session failed: " + ioErr.Error()
		} else {
			msg = "Claude exited before the turn finished"
		}
	}
	return &ClaudeModelFailureError{
		Message: msg,
		Stderr:  stderrText,
	}
}
