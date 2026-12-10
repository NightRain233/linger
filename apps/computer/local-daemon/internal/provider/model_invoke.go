package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

// Model invocation bounds. A reply travels back in one Runner Gateway frame
// of at most 4 MiB, so the reply text and the base64 workspace tree together
// stay below it.
const (
	ModelInvokeMaxTextBytes       = native.ModelSessionMaxBuffer
	ModelInvokeMaxWorkspaceBytes  = 2 << 20
	ModelInvokeMaxWorkspaceFiles  = 256
	ModelInvokeMaxTimeout         = 4 * time.Hour
	modelInvokeMaxJSONOutputBytes = 3 << 20
	modelInvokeMaxDiagnosticBytes = 64 << 10
	modelInvokeMaxEventLineBytes  = 64 << 10
)

// Model invocation modes.
const (
	ModelInvokeStructured = "structured"
	ModelInvokeText       = "text"
	ModelInvokeWorkspace  = "workspace"
)

// Model invocation outcomes reported in executed model_invoke.
const (
	ModelInvokeCompleted           = "completed"
	ModelInvokeTimedOut            = "timed_out"
	ModelInvokeOutputLimited       = "output_limited"
	ModelInvokeCanceled            = "canceled"
	ModelInvokeUnavailable         = "unavailable"
	ModelInvokeRuntimeUnavailable  = "runtime_unavailable"
	ModelInvokeAuthRequired        = "auth_required"
	ModelInvokeRuntimeIncompatible = "runtime_incompatible"
	ModelInvokeContextTooLong      = "context_too_long"
	ModelInvokeUnsupported         = "unsupported"
	ModelInvokeRateLimited         = "rate_limited"
	ModelInvokeFailed              = "failed"
)

// codexInvokeDisabledFeatures turns off every Codex tool family a one-shot
// call must not reach: shell and code execution, goals, browsers, computer
// use, connected apps, plugins, hooks, image tools, Skill search and
// sleeping. Each name is passed as a features.<name>=false config override
// rather than --disable so older Codex releases ignore features they do not
// define instead of refusing to start. native.CodexSubAgentConfig turns off
// sub-agents.
var codexInvokeDisabledFeatures = []string{
	"shell_tool", "unified_exec", "code_mode_host", "goals",
	"browser_use", "browser_use_external", "browser_use_full_cdp_access",
	"computer_use", "in_app_browser", "apps", "plugins", "hooks",
	"image_generation", "view_image", "tool_suggest", "skill_search", "sleep_tool",
}

// codexInvokeNoSkillList keeps Codex from listing every discovered Skill in
// the prompt, which costs about 4K input tokens per call. A model call has no
// tool that can open a SKILL.md, and a call that follows a Skill carries its
// text in the instructions. Older Codex releases ignore the unknown key.
const codexInvokeNoSkillList = "skills.include_instructions=false"

// codexWorkspaceKeptFeatures stay on in workspace mode. In Codex 0.166
// apply_patch is reached only through the code-mode host, whose JavaScript has
// no filesystem, process or network access. Shell and unified exec stay off:
// workspace-write bounds writes but not reads, so a shell could read any file
// the user can. Codex therefore cannot read files at all in workspace mode,
// and the Daemon inlines the input files into the prompt instead.
var codexWorkspaceKeptFeatures = map[string]bool{"code_mode_host": true}

// codexWorkspaceSandboxConfig removes /tmp and $TMPDIR from the writable roots
// workspace-write adds by default, so apply_patch writes only the working
// directory.
var codexWorkspaceSandboxConfig = []string{
	"sandbox_workspace_write.exclude_slash_tmp=true",
	"sandbox_workspace_write.exclude_tmpdir_env_var=true",
}

// codexInvokeSandboxConfig keeps Codex's Windows sandbox unelevated. The
// elevated default installs itself through codex-windows-sandbox-setup.exe,
// which raises a UAC prompt in front of the owner on a model call they never
// started. Model calls have no shell, so the unelevated sandbox loses nothing.
func codexInvokeSandboxConfig(goos string) []string {
	if goos != "windows" {
		return nil
	}
	return []string{"--config", `windows.sandbox="unelevated"`}
}

// claudeWorkspaceTools are the only Claude tools in workspace mode; --restricted
// confines them to the working directory.
const claudeWorkspaceTools = "Read,Write,Edit,Glob,Grep"

// ModelInvokeRuntime is an installed Runtime a model call runs.
type ModelInvokeRuntime struct {
	ExecutablePath string
	Environment    map[string]string
	Version        string
	// DefaultModel is the model the Runtime's own catalog marks as its
	// default for the signed-in account; empty when it marks none.
	DefaultModel string
	// Models lists the Runtime's discovered models and their supported
	// reasoning efforts so Codex and Claude invocations clamp requested efforts
	// against the effective model.
	Models []RuntimeModel
}

// ModelInvokeFile is one workspace file, relative to the working directory.
type ModelInvokeFile struct {
	Path    string `json:"path"`
	Content []byte `json:"content_base64"`
}

// ModelInvokeRequest is one decoded execute model_invoke command.
type ModelInvokeRequest struct {
	RuntimeType     string
	Model           string
	Mode            string
	ReasoningEffort string
	Instructions    string
	Input           string
	OutputSchema    json.RawMessage
	WorkspaceFiles  []ModelInvokeFile
	Timeout         time.Duration
	// SessionKey names the session a structured call belongs to; calls of one
	// session share a resident Codex or Antigravity session.
	SessionKey string
	// ExpectedSessionInstanceID requires the resident session for SessionKey to
	// match this live instance ID; otherwise Invoke fails fast with
	// SessionMismatch=true instead of spawning an empty process.
	ExpectedSessionInstanceID string
	// MaxOutputChars caps the reply a session call may stream; zero is no cap.
	MaxOutputChars int
	// PiNativeJSONSchema enables native response_format json_schema injection via
	// a minimal Pi extension when targeting a managed local llama.cpp model or a
	// probed openai-chat BYOK endpoint that enforces it.
	PiNativeJSONSchema bool
	// LocalEngine names the structured local serving engine ("polystrata" or
	// "llama.cpp") resolved from the local model catalog for telemetry.
	LocalEngine string
	// Environment carries per-call overrides (for example PI_CODING_AGENT_DIR
	// injected after waking a standby local model).
	Environment map[string]string
	// StreamDeltas reports that the caller explicitly opted into incremental
	// streaming deltas (for example interactive Voice Live turns).
	StreamDeltas bool
	// OnDelta, when non-nil, receives streamed reply text chunks as the
	// underlying Runtime emits them.
	OnDelta func(string)
}

// ModelInvokeUsage is the token usage a Runtime reported for one invocation.
// InputTokens is always total input tokens including CachedInputTokens and
// CacheWriteInputTokens across every Runtime; OutputTokens includes
// ReasoningTokens when present.
type ModelInvokeUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens,omitempty"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningTokens       int64 `json:"reasoning_tokens,omitempty"`
}

func modelInvokeUsageFromMap(counts map[string]native.TokenCount) *ModelInvokeUsage {
	var total *ModelInvokeUsage
	for _, count := range counts {
		if total == nil {
			total = &ModelInvokeUsage{}
		}
		output := max(count.Output, 0)
		total.InputTokens += max(count.Input, 0) + max(count.CacheRead, 0) + max(count.CacheWrite, 0)
		total.CachedInputTokens += max(count.CacheRead, 0)
		total.CacheWriteInputTokens += max(count.CacheWrite, 0)
		total.OutputTokens += output
		total.ReasoningTokens += min(max(count.Reasoning, 0), output)
	}
	return total
}

func nonZeroModelInvokeUsage(usage *ModelInvokeUsage) *ModelInvokeUsage {
	if usage == nil || *usage == (ModelInvokeUsage{}) {
		return nil
	}
	return usage
}

func attachNativeModelInvokeOutcome(result ModelInvokeResult, model string, counts map[string]native.TokenCount) ModelInvokeResult {
	if result.Model == "" {
		result.Model = model
	}
	if result.Usage == nil {
		mapped := modelInvokeUsageFromMap(counts)
		if result.Outcome != ModelInvokeCompleted {
			mapped = nonZeroModelInvokeUsage(mapped)
		}
		result.Usage = mapped
	}
	return result
}

// ModelInvokeResult is what executed model_invoke carries back.
type ModelInvokeResult struct {
	Outcome        string
	Text           string
	WorkspaceFiles []ModelInvokeFile
	Model          string
	RuntimeVersion string
	Usage          *ModelInvokeUsage
	Reason         string
	// StatefulSession reports that the Runtime executed this call inside a
	// resident stateful session for the requested SessionKey and retained it
	// for follow-up turns.
	StatefulSession bool
	// SessionInstanceID identifies the live retained resident session instance
	// when StatefulSession is true.
	SessionInstanceID string
	// SessionMismatch reports that ExpectedSessionInstanceID did not match an
	// active resident session so the caller must re-seed with full history.
	SessionMismatch bool
}

// ModelInvoker runs one-shot model calls on the installed Runtime
// in a fresh temporary directory. It never injects the Linger CLI credential
// and never loads the user's instructions, MCP servers, hooks or Skills.
type ModelInvoker struct {
	// TempBase holds the per-call temporary directories; empty uses the OS
	// temporary directory.
	TempBase string
	// StableWorkDir is the empty working directory shared by non-workspace
	// model calls so runtime prompts keep a stable working-directory prefix;
	// empty uses a fresh directory per call.
	StableWorkDir string
	// ClaudeConfigRoot is the Claude configuration root model calls share. It
	// outlives each call so a refreshed OAuth login is kept; empty uses a
	// temporary root per call.
	ClaudeConfigRoot string
	// PiMCPExtension is the installed Pi MCP extension path whose sibling
	// computer-tools/node_modules supplies jiti when Pi loads an --extension.
	PiMCPExtension string
	// Lookup resolves an installed Runtime by type.
	Lookup func(ctx context.Context, runtimeType string) (ModelInvokeRuntime, bool, error)
	// Run executes the prepared command; nil runs it as an owned process group.
	Run func(ctx context.Context, command *exec.Cmd) error
	// CodexSessions answers structured or text Codex calls that name a session;
	// nil runs every call on its own.
	CodexSessions *CodexSessions
	// ClaudeSessions answers structured or text Claude calls that name a
	// session; nil runs every call on its own.
	ClaudeSessions *ClaudeSessions
	// AntigravitySessions answers structured or text Antigravity calls that name
	// a session; nil runs every call on its own.
	AntigravitySessions *AntigravitySessions
	// PiSessions answers structured or text Pi calls that name a session; nil
	// runs every call on its own.
	PiSessions *PiSessions
	// RuntimeHomeRoot holds the Context homes whose models cache a call's
	// Codex home reuses; empty reuses only the source and session homes.
	RuntimeHomeRoot string
	// DirectHTTPClient optionally overrides the pooled keep-alive client used
	// by the direct local/BYOK Pi HTTP fast-path (for tests).
	DirectHTTPClient *http.Client
}

// CodexSessions is the resident Codex process of session calls, with its own
// Codex home and working directory under Root.
type CodexSessions struct {
	Root string
	native.CodexModelSessions
	// prepare serializes rewriting the shared Codex home.
	prepare sync.Mutex
}

// AntigravitySessions holds resident headless Antigravity processes for
// structured session calls, with isolated per-session directories under Root.
type AntigravitySessions struct {
	Root string
	native.AntigravityModelSessions
}

// Home is the session calls' Codex home.
func (s *CodexSessions) Home() string { return filepath.Join(s.Root, "codex-home") }

// codexModelsCache is the peers a call's Codex home seeds its models cache
// from, besides the source home.
func (m ModelInvoker) codexModelsCache() localworkspace.CodexModelsCachePeers {
	var peers localworkspace.CodexModelsCachePeers
	if m.RuntimeHomeRoot != "" {
		peers.Roots = []string{localworkspace.CodexRuntimeHomesDir(m.RuntimeHomeRoot)}
	}
	if m.CodexSessions != nil && m.CodexSessions.Root != "" {
		peers.Homes = []string{m.CodexSessions.Home()}
	}
	return peers
}

// Close stops resident model session processes.
func (m ModelInvoker) Close() {
	if m.CodexSessions != nil {
		m.CodexSessions.Close()
	}
	if m.ClaudeSessions != nil {
		m.ClaudeSessions.Close()
	}
	if m.AntigravitySessions != nil {
		m.AntigravitySessions.Close()
	}
	if m.PiSessions != nil {
		m.PiSessions.Close()
	}
}

// modelInvocation is one prepared CLI command.
type modelInvocation struct {
	args        []string
	environment map[string]string
	stdout      io.Writer
	hasStdin    bool
	stdin       string
	model       string
	release     func()
	// reply reads the final reply after a clean exit.
	reply func() (ModelInvokeResult, error)
	// failure names the last error the CLI reported in its own output.
	failure func() string
	// diagnostics returns structured failure metadata the CLI emitted.
	diagnostics func() (string, native.RuntimeFailureDiagnostics)
	// usage and reportedModel preserve partial invocation metadata when a call
	// fails or hits a limit after reaching the provider.
	usage         func() *ModelInvokeUsage
	reportedModel func() string
}

// Invoke runs one model call and always returns a result; failures are
// classified into outcomes instead of returned as errors.
func (m ModelInvoker) Invoke(ctx context.Context, request ModelInvokeRequest) ModelInvokeResult {
	if !native.Supports(request.RuntimeType) {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: "Runtime does not support model invocation"}
	}
	if m.Lookup == nil {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: "Runtime is not installed"}
	}
	installed, ok, err := m.Lookup(ctx, request.RuntimeType)
	if err != nil || !ok || installed.ExecutablePath == "" {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: "Runtime is not installed"}
	}
	result := m.invoke(ctx, request, installed)
	result.RuntimeVersion = installed.Version
	return result
}

func (m ModelInvoker) invoke(ctx context.Context, request ModelInvokeRequest, installed ModelInvokeRuntime) ModelInvokeResult {
	if result, ok := m.sessionInvoke(ctx, request, installed); ok {
		return result
	}
	if request.ExpectedSessionInstanceID != "" {
		return ModelInvokeResult{
			Outcome:         ModelInvokeFailed,
			Reason:          "Resident model session is no longer active",
			SessionMismatch: true,
		}
	}
	if result, handled := m.tryDirectLocalPiInvoke(ctx, request, installed); handled {
		return result
	}
	root, retainTemp, cleanup, err := m.prepareTemp()
	if err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "Prepare model invocation directory: " + err.Error()}
	}
	defer cleanup()
	scratch := filepath.Join(root, "tmp")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "Prepare model invocation directory: " + err.Error()}
	}
	work, err := m.prepareWorkDir(root, request.Mode)
	if err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "Prepare model invocation directory: " + err.Error()}
	}
	if request.RuntimeType == "pi" {
		return invokePiModel(ctx, request, installed, m.PiMCPExtension, work, scratch, retainTemp)
	}
	if request.RuntimeType == "antigravity" {
		return invokeAntigravityModel(ctx, request, installed, work, scratch, retainTemp)
	}
	if request.Mode == ModelInvokeWorkspace {
		if err := writeModelInvokeFiles(work, request.WorkspaceFiles); err != nil {
			return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: err.Error()}
		}
	}
	environment := modelInvokeEnvironment(installed.Environment, scratch)
	var invocation modelInvocation
	if request.RuntimeType == "codex" {
		invocation, err = codexModelInvocation(request, environment, root, work, installed, m.codexModelsCache())
	} else {
		invocation, err = claudeModelInvocation(request, environment, root, m.ClaudeConfigRoot, m.TempBase, installed)
	}
	if err != nil {
		var unavailable modelInvokeUnavailableError
		if errors.As(err, &unavailable) {
			return ModelInvokeResult{Outcome: unavailable.outcome, Reason: unavailable.reason}
		}
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: err.Error()}
	}
	if invocation.release != nil {
		defer invocation.release()
	}
	invokeCtx, cancel := context.WithTimeout(ctx, modelInvokeTimeout(request.Timeout))
	defer cancel()
	command := exec.CommandContext(invokeCtx, installed.ExecutablePath, invocation.args...)
	command.Dir = work
	command.Env = environmentList(invocation.environment)
	prompt := modelInvokePrompt(request.Instructions, request.Input)
	if invocation.hasStdin {
		prompt = invocation.stdin
	} else if request.RuntimeType == "codex" && request.Mode == ModelInvokeWorkspace {
		prompt += codexWorkspaceFilesPrompt(request.WorkspaceFiles)
	}
	command.Stdin = strings.NewReader(prompt)
	command.Stdout = invocation.stdout
	stderr := &boundedProbeBuffer{limit: modelInvokeMaxDiagnosticBytes}
	command.Stderr = stderr
	run := m.Run
	if run == nil {
		run = func(ctx context.Context, command *exec.Cmd) error { return process.Run(ctx, command, time.Second) }
	}
	attachFailureDetails := func(result ModelInvokeResult) ModelInvokeResult {
		if result.Model == "" {
			if invocation.reportedModel != nil {
				result.Model = invocation.reportedModel()
			}
			if result.Model == "" {
				result.Model = invocation.model
			}
		}
		if result.Usage == nil && invocation.usage != nil {
			result.Usage = nonZeroModelInvokeUsage(invocation.usage())
		}
		return result
	}
	runErr := run(invokeCtx, command)
	if runErr != nil || invokeCtx.Err() != nil {
		failureCode, diag := invocationDiagnostics(invocation)
		return attachFailureDetails(classifyModelInvokeFailureWithDiagnostics(ctx, invokeCtx, request.RuntimeType, runErr, stderr.String(), invocation.failure(), failureCode, diag))
	}
	result, err := invocation.reply()
	if err != nil {
		reported := invocation.failure()
		if reported == "" {
			reported = err.Error()
		}
		failureCode, diag := invocationDiagnostics(invocation)
		return attachFailureDetails(classifyModelInvokeFailureWithDiagnostics(ctx, invokeCtx, request.RuntimeType, err, stderr.String(), reported, failureCode, diag))
	}
	if request.Mode == ModelInvokeWorkspace {
		files, err := readModelInvokeFiles(work)
		if err != nil {
			return attachFailureDetails(ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: err.Error(), Model: result.Model, Usage: result.Usage})
		}
		result.WorkspaceFiles = files
	}
	if result.Model == "" {
		result.Model = invocation.model
	}
	result.Outcome = ModelInvokeCompleted
	return result
}

// ModelInvokeTimeout clamps timeout to the valid invocation timeout bounds.
func ModelInvokeTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 10 * time.Minute
	}
	if timeout > ModelInvokeMaxTimeout {
		return ModelInvokeMaxTimeout
	}
	return timeout
}

func modelInvokeTimeout(timeout time.Duration) time.Duration {
	return ModelInvokeTimeout(timeout)
}

// wantsPersistentNodeSession reports whether a Claude, Pi, or Antigravity
// model_invoke call should enter the long-lived resident session process pool.
// Unlike Codex's single shared app-server, each resident Claude, Pi, or
// Antigravity session keeps a dedicated subprocess alive, so one-turn-per-session
// background callers (such as memory-agent steps that pass a fresh SessionKey
// without streaming or multi-turn session pinning) stay on one-shot execution.
func wantsPersistentNodeSession(request ModelInvokeRequest) bool {
	return request.StreamDeltas || request.OnDelta != nil || request.ExpectedSessionInstanceID != ""
}

// sessionInvoke answers a structured or text call that names a session in
// that session's resident process. It reports false when the call runs on its
// own instead: it names no session, uses another Runtime or mode, or its
// session is answering another call.
func (m ModelInvoker) sessionInvoke(ctx context.Context, request ModelInvokeRequest, installed ModelInvokeRuntime) (ModelInvokeResult, bool) {
	if request.RuntimeType == "antigravity" {
		return m.antigravitySessionInvoke(ctx, request, installed)
	}
	if request.RuntimeType == "claude" {
		return m.claudeSessionInvoke(ctx, request, installed)
	}
	if request.RuntimeType == "pi" {
		return m.piSessionInvoke(ctx, request, installed)
	}
	sessions := m.CodexSessions
	if sessions == nil || sessions.Root == "" || request.SessionKey == "" || request.RuntimeType != "codex" ||
		(request.Mode != ModelInvokeStructured && request.Mode != ModelInvokeText) || request.Instructions == "" {
		return ModelInvokeResult{}, false
	}
	home, work, scratch := sessions.Home(), filepath.Join(sessions.Root, "work"), filepath.Join(sessions.Root, "tmp")
	for _, directory := range []string{work, scratch} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "Prepare model session directory: " + err.Error()}, true
		}
	}
	environment := modelInvokeEnvironment(installed.Environment, scratch)
	sourceHome, err := localworkspace.CodexSourceHome(environment)
	if err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: err.Error()}, true
	}
	sessions.prepare.Lock()
	prepared, err := localworkspace.PrepareCodexInvokeHome(home, sourceHome, installed.Version, m.codexModelsCache())
	sessions.prepare.Unlock()
	if err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "Prepare Codex home: " + err.Error()}, true
	}
	if prepared.AuthenticationMissing {
		return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Reason: "Codex is not signed in"}, true
	}
	environment["CODEX_HOME"] = home
	args := []string{"--config", `web_search="disabled"`, "--config", codexInvokeNoSkillList}
	named := codexInvokeModel(request.Model, prepared.Model, installed.DefaultModel)
	if named != "" {
		args = append(args, "--config", fmt.Sprintf("model=%q", named))
	}
	effectiveModel := cmp.Or(named, prepared.Model)
	effort := clampModelInvokeEffort("codex", installed.Models, effectiveModel, request.ReasoningEffort)
	args = append(args, codexInvokeSandboxConfig(runtime.GOOS)...)
	for _, feature := range codexInvokeDisabledFeatures {
		args = append(args, "--config", "features."+feature+"=false")
	}
	invokeCtx, cancel := context.WithTimeout(ctx, modelInvokeTimeout(request.Timeout))
	defer cancel()
	answer, err := sessions.Run(invokeCtx, native.CodexModelRuntime{
		Executable: installed.ExecutablePath, Version: installed.Version, Model: effectiveModel,
		Environment: environment, Dir: work, Args: args,
	}, native.CodexModelCall{
		Session: request.SessionKey, ExpectedSessionInstanceID: request.ExpectedSessionInstanceID,
		Instructions: request.Instructions, Input: request.Input,
		OutputSchema: request.OutputSchema, Effort: effort, MaxOutputChars: request.MaxOutputChars,
		OnDelta: request.OnDelta,
	})
	model := cmp.Or(answer.Model, named, prepared.Model)
	answerOut := max(answer.Output, 0)
	answerUsage := &ModelInvokeUsage{
		InputTokens:           max(answer.Input, 0),
		CachedInputTokens:     max(answer.CachedInput, 0),
		CacheWriteInputTokens: max(answer.CacheWrite, 0),
		OutputTokens:          answerOut,
		ReasoningTokens:       min(max(answer.Reasoning, 0), answerOut),
	}
	switch {
	case errors.Is(err, native.ErrModelSessionMismatch):
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed, Reason: "Resident model session is no longer active", SessionMismatch: true,
		}, true
	case errors.Is(err, native.ErrCodexModelSessionBusy):
		return ModelInvokeResult{}, false
	case errors.Is(err, native.ErrCodexModelOutputLimit):
		return ModelInvokeResult{
			Outcome: ModelInvokeOutputLimited, Reason: "Model reply exceeded its output limit", Text: answer.Text,
			Model: model, Usage: nonZeroModelInvokeUsage(answerUsage),
		}, true
	case err != nil:
		var diag native.RuntimeFailureDiagnostics
		var sessionErr *native.CodexModelFailureError
		if errors.As(err, &sessionErr) {
			diag = sessionErr.Diagnostics
		}
		result := classifyModelInvokeFailureWithDiagnostics(ctx, invokeCtx, "codex", err, "", err.Error(), "", diag)
		if result.Outcome == ModelInvokeTimedOut || result.Outcome == ModelInvokeCanceled {
			result.Text = answer.Text
		}
		result.Model = model
		result.Usage = nonZeroModelInvokeUsage(answerUsage)
		return result, true
	case len(answer.Text) > ModelInvokeMaxTextBytes:
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed, Reason: "Runtime reply exceeds 1 MiB",
			Model: model, Usage: nonZeroModelInvokeUsage(answerUsage),
		}, true
	}
	return ModelInvokeResult{
		Outcome: ModelInvokeCompleted, Text: answer.Text, Model: model, Usage: answerUsage,
		StatefulSession: answer.SessionRetained, SessionInstanceID: answer.SessionInstanceID,
	}, true
}

func (m ModelInvoker) prepareTemp() (string, func() (func() error, error), func(), error) {
	temp, err := localworkspace.PreparePrivateTemp(m.TempBase, "linger-model-invoke-")
	if err != nil {
		return "", nil, nil, err
	}
	return temp.Path, temp.Retain, func() { _ = temp.Close() }, nil
}

// prepareWorkDir returns the working directory for one invocation. Workspace
// calls and callers without StableWorkDir or TempBase get a per-call directory
// under root; non-workspace calls reuse StableWorkDir (or <TempBase>/model-invoke-work)
// and require it to stay empty so Runtimes that include cwd in their prompt
// keep a stable prefix without leaking unexpected workspace files.
func (m ModelInvoker) prepareWorkDir(root, mode string) (string, error) {
	fallback := ""
	if m.TempBase != "" {
		fallback = filepath.Join(m.TempBase, "model-invoke-work")
	}
	if mode == ModelInvokeWorkspace || (m.StableWorkDir == "" && fallback == "") {
		isolated := filepath.Join(root, "work")
		if err := os.Mkdir(isolated, 0o700); err != nil {
			return "", err
		}
		return isolated, nil
	}
	return m.prepareSharedWorkDir(fallback)
}

func (m ModelInvoker) prepareSharedWorkDir(fallback string) (string, error) {
	work := cmp.Or(m.StableWorkDir, fallback)
	if err := privatefs.EnsureDir(work); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(work)
	if err != nil {
		return "", err
	}
	if len(entries) > 0 {
		return "", fmt.Errorf("shared model invocation working directory %s is not empty", work)
	}
	return work, nil
}

type modelInvokeUnavailableError struct{ outcome, reason string }

func (e modelInvokeUnavailableError) Error() string { return e.reason }

// modelInvokeEnvironment copies the Runtime environment, points temporary
// files at the call's own directory and drops anything that could carry a
// Linger or TeamHub credential.
func modelInvokeEnvironment(source map[string]string, scratch string) map[string]string {
	environment := make(map[string]string, len(source)+3)
	for key, value := range source {
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "LINGER_") ||
			strings.HasPrefix(upper, "TEAMHUB_") || strings.HasPrefix(upper, "RUNNER_GATEWAY_") {
			continue
		}
		environment[key] = value
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		environment[key] = scratch
	}
	return environment
}

// modelInvokePrompt is written to the CLI's stdin: argv is size-limited and
// visible to every local process.
func modelInvokePrompt(instructions, input string) string {
	if instructions == "" {
		return input
	}
	return instructions + "\n\n<input>\n" + input + "\n</input>\n"
}

// codexWorkspaceFilesPrompt inlines the workspace input files, because Codex
// has no tool that reads them in workspace mode. A file that is not UTF-8 text
// is named but not shown.
func codexWorkspaceFilesPrompt(files []ModelInvokeFile) string {
	var prompt strings.Builder
	prompt.WriteString("\n<workspace_files>\nThe working directory already holds these files. You cannot read files, so their full contents are given here. Create, change or delete files only with apply_patch, using paths relative to the working directory.\n")
	for _, file := range files {
		if !utf8.Valid(file.Content) {
			fmt.Fprintf(&prompt, "<workspace_file path=%q bytes=\"%d\" binary=\"true\"/>\n", file.Path, len(file.Content))
			continue
		}
		fmt.Fprintf(&prompt, "<workspace_file path=%q>\n%s\n</workspace_file>\n", file.Path, file.Content)
	}
	prompt.WriteString("</workspace_files>\n")
	return prompt.String()
}

func codexModelInvocation(request ModelInvokeRequest, environment map[string]string, root, work string, installed ModelInvokeRuntime, modelsCache localworkspace.CodexModelsCachePeers) (modelInvocation, error) {
	sourceHome, err := localworkspace.CodexSourceHome(environment)
	if err != nil {
		return modelInvocation{}, modelInvokeUnavailableError{ModelInvokeRuntimeUnavailable, err.Error()}
	}
	home := filepath.Join(root, "codex-home")
	prepared, err := localworkspace.PrepareCodexInvokeHome(home, sourceHome, installed.Version, modelsCache)
	if err != nil {
		return modelInvocation{}, fmt.Errorf("prepare Codex home: %w", err)
	}
	if prepared.AuthenticationMissing {
		return modelInvocation{}, modelInvokeUnavailableError{ModelInvokeAuthRequired, "Codex is not signed in"}
	}
	named := codexInvokeModel(request.Model, prepared.Model, installed.DefaultModel)
	effectiveModel := cmp.Or(named, prepared.Model)
	effort := clampModelInvokeEffort("codex", installed.Models, effectiveModel, request.ReasoningEffort)
	environment["CODEX_HOME"] = home
	schemaPath := ""
	if request.Mode == ModelInvokeStructured {
		schemaPath = filepath.Join(root, "schema.json")
		if err := os.WriteFile(schemaPath, request.OutputSchema, 0o600); err != nil {
			return modelInvocation{}, fmt.Errorf("write output schema: %w", err)
		}
	}
	lastPath := filepath.Join(root, "last.txt")
	events := &codexInvokeEvents{}
	return modelInvocation{
		args:        codexModelInvokeArgs(request.Mode, effort, named, work, schemaPath, lastPath),
		environment: environment,
		stdout:      events,
		model:       effectiveModel,
		reply: func() (ModelInvokeResult, error) {
			text, err := readModelInvokeReply(lastPath)
			if err != nil {
				return ModelInvokeResult{}, err
			}
			return ModelInvokeResult{Text: text, Usage: events.usage()}, nil
		},
		failure:     events.failure,
		diagnostics: events.diagnostics,
		usage:       events.usage,
	}, nil
}

// codexInvokeModel is the model a Codex call names explicitly on the command
// line. An explicit request model always wins so background calls follow the
// Agent's configured model and override config.toml. When a legacy caller
// names none, a model configured in config.toml still decides; otherwise the
// Runtime catalog's default for the signed-in account is used.
func codexInvokeModel(requested, configured, catalogDefault string) string {
	if model := strings.TrimSpace(requested); model != "" {
		return model
	}
	if configured != "" {
		return ""
	}
	return catalogDefault
}

// clampModelInvokeEffort clamps requested against the effective model's
// advertised reasoning efforts, falling back to the catalog's default model
// when no model ID is given.
func clampModelInvokeEffort(runtimeType string, models []RuntimeModel, modelID, requested string) string {
	requested = strings.TrimSpace(requested)
	if requested == "" || len(models) == 0 {
		return requested
	}
	selected, ok := catalogModelForEffort(models, strings.TrimSpace(modelID))
	if !ok || len(selected.AllowedReasoningEffort) == 0 {
		return requested
	}
	allowed := make([]string, 0, len(selected.AllowedReasoningEffort))
	for _, raw := range selected.AllowedReasoningEffort {
		if trimmed := strings.TrimSpace(raw); ValidRuntimeReasoningEffort(trimmed) {
			allowed = append(allowed, trimmed)
		}
	}
	if len(allowed) == 0 {
		return requested
	}
	normalized := native.NormalizeReasoningEffort(requested, allowed, selected.DefaultReasoningEffort)
	if normalized != requested {
		slog.Info("runner.model.invoke.effort_normalized", "runtime_type", runtimeType,
			"model", selected.ID, "requested", requested, "normalized", normalized)
	}
	return normalized
}

func catalogModelForEffort(models []RuntimeModel, modelID string) (RuntimeModel, bool) {
	if modelID != "" {
		for _, model := range models {
			if model.ID == modelID {
				return model, true
			}
		}
		return RuntimeModel{}, false
	}
	for _, model := range models {
		if model.IsDefault {
			return model, true
		}
	}
	if len(models) == 1 {
		return models[0], true
	}
	return RuntimeModel{}, false
}

// codexModelInvokeArgs builds the codex exec argv; an empty model leaves the
// choice to config.toml. The prompt is read from stdin, so no positional
// argument follows the options.
func codexModelInvokeArgs(mode, effort, model, work, schemaPath, lastPath string) []string {
	sandbox := "read-only"
	if mode == ModelInvokeWorkspace {
		sandbox = "workspace-write"
	}
	args := []string{
		"exec", "--skip-git-repo-check", "--ephemeral", "--sandbox", sandbox, "--ignore-rules",
		"--color", "never", "-C", work,
	}
	if effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}
	args = append(args, "-c", `web_search="disabled"`, "-c", codexInvokeNoSkillList)
	if model != "" {
		args = append(args, "-m", model)
	}
	args = append(args, codexInvokeSandboxConfig(runtime.GOOS)...)
	if mode == ModelInvokeWorkspace {
		for _, setting := range codexWorkspaceSandboxConfig {
			args = append(args, "-c", setting)
		}
	}
	for _, feature := range codexInvokeDisabledFeatures {
		if mode == ModelInvokeWorkspace && codexWorkspaceKeptFeatures[feature] {
			continue
		}
		args = append(args, "-c", "features."+feature+"=false")
	}
	args = append(args, native.CodexSubAgentConfig()...)
	if schemaPath != "" {
		args = append(args, "--output-schema", schemaPath)
	}
	return append(args, "--json", "-o", lastPath)
}

// codexInvokeEvents reads codex exec --json events as they stream, keeping
// only the reported usage and the last error. Oversized lines, such as a long
// agent message, are skipped.
type codexInvokeEvents struct {
	mu              sync.Mutex
	line            []byte
	skipping        bool
	lastUsage       *ModelInvokeUsage
	lastError       string
	lastDiagnostics native.RuntimeFailureDiagnostics
}

func (e *codexInvokeEvents) Write(value []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for remaining := value; len(remaining) > 0; {
		end := bytes.IndexByte(remaining, '\n')
		chunk := remaining
		if end >= 0 {
			chunk = remaining[:end]
		}
		if !e.skipping {
			if len(e.line)+len(chunk) > modelInvokeMaxEventLineBytes {
				e.line, e.skipping = e.line[:0], true
			} else {
				e.line = append(e.line, chunk...)
			}
		}
		if end < 0 {
			break
		}
		if !e.skipping {
			e.observe(e.line)
		}
		e.line, e.skipping = e.line[:0], false
		remaining = remaining[end+1:]
	}
	return len(value), nil
}

func (e *codexInvokeEvents) observe(line []byte) {
	var event struct {
		Type  string `json:"type"`
		Usage *struct {
			InputTokens           int64 `json:"input_tokens"`
			CachedInputTokens     int64 `json:"cached_input_tokens"`
			CacheWriteTokens      int64 `json:"cache_write_tokens"`
			CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
			OutputTokens          int64 `json:"output_tokens"`
			ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
			ReasoningTokens       int64 `json:"reasoning_tokens"`
		} `json:"usage"`
		Message        string          `json:"message"`
		CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
		Error          *struct {
			Message        string          `json:"message"`
			CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &event) != nil {
		return
	}
	switch event.Type {
	case "turn.completed":
		if event.Usage != nil {
			out := max(event.Usage.OutputTokens, 0)
			e.lastUsage = &ModelInvokeUsage{
				InputTokens:           max(event.Usage.InputTokens, 0),
				CachedInputTokens:     max(event.Usage.CachedInputTokens, 0),
				CacheWriteInputTokens: max(event.Usage.CacheWriteInputTokens, event.Usage.CacheWriteTokens, 0),
				OutputTokens:          out,
				ReasoningTokens:       min(max(event.Usage.ReasoningOutputTokens, event.Usage.ReasoningTokens, 0), out),
			}
		}
	case "error":
		e.lastError = event.Message
		if diag := native.CodexErrorDiagnostics(event.CodexErrorInfo); diag.Code != "" || diag.StatusCode != nil {
			e.lastDiagnostics = diag
		}
	case "turn.failed":
		if event.Error != nil {
			e.lastError = event.Error.Message
			if diag := native.CodexErrorDiagnostics(event.Error.CodexErrorInfo); diag.Code != "" || diag.StatusCode != nil {
				e.lastDiagnostics = diag
			}
		}
	}
}

func (e *codexInvokeEvents) usage() *ModelInvokeUsage {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastUsage
}

func (e *codexInvokeEvents) failure() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastError
}

func (e *codexInvokeEvents) diagnostics() (string, native.RuntimeFailureDiagnostics) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return "", e.lastDiagnostics
}

func claudeModelInvocation(request ModelInvokeRequest, environment map[string]string, root, configRoot, tempBase string, installed ModelInvokeRuntime) (modelInvocation, error) {
	var prepared map[string]string
	var release func()
	var err error
	if configRoot == "" {
		prepared, release, err = localworkspace.ClaudeProbeEnvironment(environment, tempBase)
	} else {
		prepared, err = localworkspace.ClaudeModelInvokeEnvironment(configRoot, environment)
	}
	if err != nil {
		return modelInvocation{}, fmt.Errorf("prepare Claude credentials: %w", err)
	}
	prepared = native.ClaudeEnvironment(prepared)
	systemPromptFile := ""
	if request.Mode != ModelInvokeWorkspace && request.Instructions != "" {
		systemPromptFile = filepath.Join(root, "system-prompt.md")
		if err := privatefs.WriteFile(systemPromptFile, []byte(request.Instructions), true); err != nil {
			if release != nil {
				release()
			}
			return modelInvocation{}, fmt.Errorf("write Claude system prompt: %w", err)
		}
	}
	streaming := request.OnDelta != nil && (request.Mode == ModelInvokeStructured || request.Mode == ModelInvokeText)
	var (
		stdout    io.Writer
		reported  native.ClaudeStreamResult
		parseOnce sync.Once
		parseErr  error
	)
	if streaming {
		streamEvents := newClaudeInvokeStreamEvents(request.Mode, request.OnDelta)
		stdout = streamEvents
		parse := func() error {
			parseOnce.Do(func() {
				out, err := streamEvents.result()
				if err != nil {
					parseErr = err
					return
				}
				reported = out
			})
			return parseErr
		}
		return claudePreparedInvocation(request, prepared, release, installed, stdout, &reported, parse, true, systemPromptFile), nil
	}
	buffered := &boundedProbeBuffer{limit: modelInvokeMaxJSONOutputBytes}
	stdout = buffered
	parse := func() error {
		parseOnce.Do(func() {
			if buffered.overflow {
				parseErr = errors.New("Runtime reply exceeds the model invocation limit")
				return
			}
			if json.Unmarshal([]byte(buffered.String()), &reported) != nil {
				parseErr = errors.New("Runtime reply is not valid JSON output")
			}
		})
		return parseErr
	}
	return claudePreparedInvocation(request, prepared, release, installed, stdout, &reported, parse, false, systemPromptFile), nil
}

func claudePreparedInvocation(
	request ModelInvokeRequest,
	prepared map[string]string,
	release func(),
	installed ModelInvokeRuntime,
	stdout io.Writer,
	reported *native.ClaudeStreamResult,
	parse func() error,
	streaming bool,
	systemPromptFile string,
) modelInvocation {
	requestedModel := strings.TrimSpace(request.Model)
	effort := claudeModelInvokeEffort(installed, requestedModel, request.ReasoningEffort)
	inv := modelInvocation{
		args:        claudeModelInvokeArgsWithStreaming(request.Mode, effort, requestedModel, request.OutputSchema, streaming, systemPromptFile),
		environment: prepared,
		stdout:      stdout,
		model:       requestedModel,
		release:     release,
		reply: func() (ModelInvokeResult, error) {
			if err := parse(); err != nil {
				return ModelInvokeResult{}, err
			}
			if reported.IsError {
				return ModelInvokeResult{}, errors.New(reported.Result)
			}
			text := reported.Result
			if request.Mode == ModelInvokeStructured && len(reported.StructuredOutput) != 0 && string(reported.StructuredOutput) != "null" {
				text = string(reported.StructuredOutput)
			}
			if len(text) > ModelInvokeMaxTextBytes {
				return ModelInvokeResult{}, errors.New("Runtime reply exceeds 1 MiB")
			}
			if strings.TrimSpace(text) == "" && request.Mode != ModelInvokeWorkspace {
				return ModelInvokeResult{}, errors.New("Runtime exited without a reply")
			}
			return ModelInvokeResult{Text: text, Model: reported.SingleModel(), Usage: claudeStreamResultUsage(*reported)}, nil
		},
		failure: func() string {
			if parse() == nil && reported.IsError {
				return reported.Result
			}
			return ""
		},
		diagnostics: func() (string, native.RuntimeFailureDiagnostics) {
			if parse() != nil {
				return "", native.RuntimeFailureDiagnostics{}
			}
			var diag native.RuntimeFailureDiagnostics
			if reported.APIErrorStatus != 0 {
				status := int(reported.APIErrorStatus)
				diag.StatusCode = &status
			}
			if strings.TrimSpace(reported.TerminalReason) == "prompt_too_long" {
				return "context_too_long", diag
			}
			return "", diag
		},
		usage: func() *ModelInvokeUsage {
			if parse() == nil {
				return claudeStreamResultUsage(*reported)
			}
			return nil
		},
		reportedModel: func() string {
			if parse() == nil {
				return reported.SingleModel()
			}
			return ""
		},
	}
	if systemPromptFile != "" {
		inv.hasStdin = true
		inv.stdin = request.Input
	}
	return inv
}

// claudeModelInvokeArgs builds the claude -p argv for non-streaming calls
// (all background tasks). --safe-mode turns off CLAUDE.md, Skills, hooks, MCP
// servers and plugins while sign-in still works; the prompt is read from stdin.
func claudeModelInvokeArgs(mode, effort, model string, schema json.RawMessage) []string {
	return claudeModelInvokeArgsWithStreaming(mode, effort, model, schema, false, "")
}

func claudeModelInvokeArgsWithStreaming(mode, effort, model string, schema json.RawMessage, streaming bool, systemPromptFile string) []string {
	var args []string
	if streaming {
		args = []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
	} else {
		args = []string{"-p", "--output-format", "json"}
	}
	if systemPromptFile != "" {
		args = append(args, "--system-prompt-file", systemPromptFile)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if mode == ModelInvokeStructured {
		args = append(args, "--json-schema", string(schema))
	}
	if mode == ModelInvokeWorkspace {
		args = append(args, "--tools", claudeWorkspaceTools, "--restricted", "--permission-mode", "acceptEdits")
	} else {
		args = append(args, "--tools", "", "--permission-mode", "dontAsk")
	}
	args = append(args, "--safe-mode", "--strict-mcp-config", "--no-session-persistence",
		"--disable-slash-commands")
	switch effort {
	case "":
	case "none":
		args = append(args, "--thinking", "disabled")
	default:
		args = append(args, "--effort", effort)
	}
	return args
}

// claudeInvokeStreamEvents adapts the shared native.ClaudeStreamParser to an
// io.Writer for one-shot `claude -p --output-format stream-json --verbose
// --include-partial-messages` calls, forwarding incremental reply chunks to
// onDelta while capturing the final `result` frame.
type claudeInvokeStreamEvents struct {
	onDelta func(string)

	mu        sync.Mutex
	line      []byte
	skipping  bool
	overflow  bool
	hasResult bool
	reported  native.ClaudeStreamResult
	parser    *native.ClaudeStreamParser
}

func newClaudeInvokeStreamEvents(mode string, onDelta func(string)) *claudeInvokeStreamEvents {
	return &claudeInvokeStreamEvents{
		onDelta: onDelta,
		parser:  native.NewClaudeStreamParser(mode == ModelInvokeStructured),
	}
}

func (e *claudeInvokeStreamEvents) Write(value []byte) (int, error) {
	var deltas []string
	e.mu.Lock()
	for remaining := value; len(remaining) > 0; {
		end := bytes.IndexByte(remaining, '\n')
		chunk := remaining
		if end >= 0 {
			chunk = remaining[:end]
		}
		if !e.skipping {
			if len(e.line)+len(chunk) > modelInvokeMaxJSONOutputBytes {
				e.line, e.skipping, e.overflow = e.line[:0], true, true
			} else {
				e.line = append(e.line, chunk...)
			}
		}
		if end < 0 {
			break
		}
		if !e.skipping {
			if delta := e.observeLocked(e.line); delta != "" {
				deltas = append(deltas, delta)
			}
		}
		e.line, e.skipping = e.line[:0], false
		remaining = remaining[end+1:]
	}
	e.mu.Unlock()
	if e.onDelta != nil {
		for _, delta := range deltas {
			e.onDelta(delta)
		}
	}
	return len(value), nil
}

func (e *claudeInvokeStreamEvents) result() (native.ClaudeStreamResult, error) {
	var trailingDelta string
	e.mu.Lock()
	if !e.skipping && len(bytes.TrimSpace(e.line)) > 0 {
		trailingDelta = e.observeLocked(e.line)
		e.line = e.line[:0]
	}
	overflow := e.overflow
	hasResult := e.hasResult
	reported := e.reported
	e.mu.Unlock()
	if trailingDelta != "" && e.onDelta != nil {
		e.onDelta(trailingDelta)
	}
	if overflow {
		return native.ClaudeStreamResult{}, errors.New("Runtime reply exceeds the model invocation limit")
	}
	if !hasResult {
		return native.ClaudeStreamResult{}, errors.New("Runtime reply is not valid JSON output")
	}
	return reported, nil
}

func (e *claudeInvokeStreamEvents) observeLocked(line []byte) string {
	delta, res := e.parser.ObserveLine(line)
	if res != nil {
		e.reported = *res
		e.hasResult = true
	}
	return delta
}

func claudeStreamResultUsage(o native.ClaudeStreamResult) *ModelInvokeUsage {
	input, cached, cacheWrite, output, reasoning, ok := o.UsageTotals()
	if !ok {
		return nil
	}
	return &ModelInvokeUsage{
		InputTokens:           input,
		CachedInputTokens:     cached,
		CacheWriteInputTokens: cacheWrite,
		OutputTokens:          output,
		ReasoningTokens:       reasoning,
	}
}

func readModelInvokeReply(path string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Runtime exited without a reply")
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, ModelInvokeMaxTextBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > ModelInvokeMaxTextBytes {
		return "", errors.New("Runtime reply exceeds 1 MiB")
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", errors.New("Runtime exited without a reply")
	}
	return string(data), nil
}

func writeModelInvokeFiles(work string, files []ModelInvokeFile) error {
	if len(files) > ModelInvokeMaxWorkspaceFiles {
		return errors.New("Model invocation workspace has too many files")
	}
	for _, file := range files {
		relative := filepath.FromSlash(file.Path)
		if file.Path == "" || !filepath.IsLocal(relative) {
			return fmt.Errorf("Model invocation workspace path %q is not relative", file.Path)
		}
		if modelInvokeReservedPath(file.Path) {
			return fmt.Errorf("Model invocation workspace path %q is reserved for Runtime configuration", file.Path)
		}
		target := filepath.Join(work, relative)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, file.Content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// modelInvokeReservedPath reports a path the Runtime CLI would load as
// instructions or configuration: AGENTS.md, AGENTS.override.md and CLAUDE.md
// at the root, and .codex or .claude at any depth. Matching ignores case
// because macOS and Windows file systems do.
func modelInvokeReservedPath(path string) bool {
	segments := strings.Split(strings.ToLower(filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))), "/")
	if len(segments) == 1 && (segments[0] == "agents.md" || segments[0] == "agents.override.md" || segments[0] == "claude.md") {
		return true
	}
	for _, segment := range segments {
		if segment == ".codex" || segment == ".claude" {
			return true
		}
	}
	return false
}

// readModelInvokeFiles returns the working directory's regular files. Links
// are skipped so a reply never carries a file from outside the directory.
func readModelInvokeFiles(work string) ([]ModelInvokeFile, error) {
	var files []ModelInvokeFile
	total := 0
	err := filepath.WalkDir(work, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if len(files) == ModelInvokeMaxWorkspaceFiles {
			return errors.New("Model invocation workspace output has too many files")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += int(info.Size())
		if total > ModelInvokeMaxWorkspaceBytes {
			return errors.New("Model invocation workspace output exceeds 2 MiB")
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(work, path)
		if err != nil {
			return err
		}
		files = append(files, ModelInvokeFile{Path: filepath.ToSlash(relative), Content: content})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

var modelInvokeIncompatibleMarkers = []string{
	"unexpected argument", "unknown option", "unrecognized option", "unknown feature flag", "invalid value for",
}

var modelInvokeAuthMarkers = []string{
	"not logged in", "/login", "codex login", "unauthorized", "authentication required",
	"invalid api key", "invalid_api_key", "please sign in",
}

var posixNetworkErrnoPattern = regexp.MustCompile(`\b(?:ECONNREFUSED|ECONNRESET|EHOSTUNREACH|ENETUNREACH|ENOTFOUND)\b`)

func invocationDiagnostics(invocation modelInvocation) (string, native.RuntimeFailureDiagnostics) {
	if invocation.diagnostics == nil {
		return "", native.RuntimeFailureDiagnostics{}
	}
	return invocation.diagnostics()
}

// classifyModelInvokeFailure maps a failed run to an outcome. The caller's
// cancellation wins over the call's own deadline, which wins over the CLI's
// message.
func classifyModelInvokeFailure(ctx, invokeCtx context.Context, err error, stderr, reported string) ModelInvokeResult {
	return classifyModelInvokeFailureWithDiagnostics(ctx, invokeCtx, "", err, stderr, reported, "", native.RuntimeFailureDiagnostics{})
}

func classifyModelInvokeFailureWithDiagnostics(
	ctx, invokeCtx context.Context,
	runtimeType string,
	err error,
	stderr, reported, failureCode string,
	diagnostics native.RuntimeFailureDiagnostics,
) ModelInvokeResult {
	if ctx.Err() != nil {
		return ModelInvokeResult{Outcome: ModelInvokeCanceled, Reason: "Model invocation was canceled"}
	}
	if errors.Is(invokeCtx.Err(), context.DeadlineExceeded) {
		return ModelInvokeResult{Outcome: ModelInvokeTimedOut, Reason: "Model invocation timed out"}
	}
	reason := reported
	if reason == "" {
		if err == nil {
			err = errors.New("Runtime failed")
		}
		reason = liveFailureMessage(stderr, err)
	}
	reason = truncateRunes(redact.Text(strings.TrimSpace(reason)), 300)

	if failureCode != "" || diagnostics.Code != "" || diagnostics.StatusCode != nil {
		classified := ClassifyExecutionFailure(runtimeType, "", "failed", failureCode, diagnostics)
		switch classified.Code {
		case "context_too_long":
			return ModelInvokeResult{Outcome: ModelInvokeContextTooLong, Reason: "Model invocation prompt exceeds the model context window"}
		case "authentication_required":
			return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Reason: reason}
		case "model_unavailable":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeIncompatible, Reason: reason}
		case "model_service_error", "network_error":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: reason}
		case "rate_limited":
			return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Reason: reason}
		}
	}

	apiSource := reported
	if apiSource == "" {
		apiSource = stderr
	}
	if apiErr, ok := native.ParseStructuredAPIError(apiSource); ok {
		classifiedCode, apiDiag := native.ClassifyStructuredAPIError(apiErr)
		if classifiedCode == "" {
			classifiedCode = diagnosticFailureCode(apiDiag)
		}
		switch classifiedCode {
		case "model_unavailable":
			unavailable := "The model is not available to this account"
			if apiErr.Message != "" {
				unavailable += ": " + apiErr.Message
			}
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeIncompatible, Reason: truncateRunes(redact.Text(unavailable), 300)}
		case "context_too_long":
			return ModelInvokeResult{Outcome: ModelInvokeContextTooLong, Reason: "Model invocation prompt exceeds the model context window"}
		case "authentication_required":
			return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Reason: reason}
		case "model_service_error":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: reason}
		case "rate_limited":
			return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Reason: reason}
		}
	}

	evidence := strings.ToLower(stderr + "\n" + reported)
	for _, marker := range modelInvokeIncompatibleMarkers {
		if strings.Contains(evidence, marker) {
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeIncompatible, Reason: reason}
		}
	}
	for _, marker := range modelInvokeAuthMarkers {
		if strings.Contains(evidence, marker) {
			return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Reason: reason}
		}
	}
	if posixNetworkErrnoPattern.MatchString(stderr + "\n" + reported) {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: reason}
	}
	return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: reason}
}

const structuredSchemaInstructionLead = "Return ONLY a single valid JSON data object matching the JSON Schema below. Populate actual field values; never return the schema definition itself (no \"type\", \"properties\", \"required\", or \"additionalProperties\" schema wrapper) and do not wrap in markdown fences:\n"

func structuredModelInvokeInstructions(instructions string, schema json.RawMessage) string {
	trimmedSchema := strings.TrimSpace(string(schema))
	if trimmedSchema == "" {
		return instructions
	}
	if strings.TrimSpace(instructions) == "" {
		return structuredSchemaInstructionLead + trimmedSchema
	}
	return instructions + "\n\n## Required JSON Output Schema\n" + structuredSchemaInstructionLead + trimmedSchema
}

func structuredModelInvokeInput(request ModelInvokeRequest) string {
	if request.Mode == ModelInvokeStructured {
		return request.Input + "\n\n" + structuredSchemaInstructionLead + string(request.OutputSchema)
	}
	return request.Input
}

// classifyNativeModelInvokeFailure maps native RPC background model-call
// failures shared by Pi and Antigravity into structured outcomes. When
// forwardSanitizedError is false, raw provider error text is never echoed back
// to the caller.
func classifyNativeModelInvokeFailure(runtimeName string, err error, answer native.Outcome, forwardSanitizedError bool) ModelInvokeResult {
	if err != nil {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: runtimeName + " background runtime failed to start"}
	}
	if answer.FailureCode == "rate_limited" || diagnosticFailureCode(answer.Diagnostics) == "rate_limited" {
		return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Reason: runtimeName + " background model request was rate limited"}
	}
	if apiErr, ok := native.ParseStructuredAPIError(answer.Error); ok {
		classifiedCode, apiDiag := native.ClassifyStructuredAPIError(apiErr)
		if classifiedCode == "" {
			classifiedCode = diagnosticFailureCode(apiDiag)
		}
		switch classifiedCode {
		case "context_too_long":
			return ModelInvokeResult{Outcome: ModelInvokeContextTooLong, Reason: "Model invocation prompt exceeds the model context window"}
		case "model_unavailable":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeIncompatible, Reason: runtimeName + " background model is not available"}
		case "authentication_required":
			return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Reason: runtimeName + " background authentication is required"}
		case "model_service_error":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: runtimeName + " background model service is unavailable"}
		case "rate_limited":
			return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Reason: runtimeName + " background model request was rate limited"}
		}
	}
	if posixNetworkErrnoPattern.MatchString(answer.Error) {
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Reason: runtimeName + " background model service is unavailable"}
	}
	if forwardSanitizedError {
		if sanitized := truncateRunes(redact.Text(strings.TrimSpace(answer.Error)), 300); sanitized != "" {
			return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: sanitized}
		}
	}
	return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: runtimeName + " background call did not complete"}
}
