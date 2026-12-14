package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"runtime"
	"strings"
)

const piStrataPinEnvKey = "LINGER_PI_STRATA_PIN"

// StrataPinSpec describes the PolyStrata `strata_pin` payload attached to a
// one-shot Pi prefix warm-up turn via LINGER_PI_STRATA_PIN. Only fields
// accepted by PolyStrata's strict request validator are serialized.
type StrataPinSpec struct {
	Name        string `json:"name"`
	PrefillOnly bool   `json:"prefill_only"`
	Resident    string `json:"resident,omitempty"`
	Anchor      string `json:"anchor,omitempty"`
}

// PiPrefixWarmupOptions configures one-shot Pi prefix warm-up execution.
type PiPrefixWarmupOptions struct {
	// ScratchDir is a private temporary directory for ephemeral warm-up
	// files such as linger-mcp.json. Required.
	ScratchDir string
	// WorkDir is the Pi process working directory (cmd.Dir) embedded in
	// Pi's <cwd> system prompt block. When empty, defaults to ScratchDir.
	WorkDir string
	// SkillsDir is an optional Room .agents/skills directory passed via
	// --skill when the active context window does not use the inline
	// minimal skill index.
	SkillsDir string
}

// WarmupPiPrefix runs one tool-0-matching Pi RPC turn with prefill-only KV
// pinning enabled through the managed Pi extension, without writing a session
// file on disk. When mcpConfig configures managed MCP servers, Pi loads them
// and exposes mcp__* tools in the warm-up turn's tool declarations.
func WarmupPiPrefix(ctx context.Context, profile Profile, dir, instructionsFile, model string, pin StrataPinSpec, mcpConfig json.RawMessage) error {
	return WarmupPiPrefixWithEffort(ctx, profile, dir, instructionsFile, model, "", pin, mcpConfig)
}

// WarmupPiPrefixWithEffort behaves like WarmupPiPrefix and additionally pins
// Pi's --thinking level when effort is non-empty (for example "none" ->
// --thinking off) so warmed KV prefixes match real Pi turns regardless of
// settings.json defaults.
func WarmupPiPrefixWithEffort(ctx context.Context, profile Profile, dir, instructionsFile, model, effort string, pin StrataPinSpec, mcpConfig json.RawMessage) error {
	_, err := WarmupPiPrefixWithResult(ctx, profile, PiPrefixWarmupOptions{ScratchDir: dir}, instructionsFile, model, effort, pin, mcpConfig)
	return err
}

// WarmupPiPrefixWithResult behaves like WarmupPiPrefixWithEffort and also
// returns the number of prompt tokens warmed (sum of Input and CacheRead
// across reported usage entries). Returning 0 with nil error indicates that
// PolyStrata skipped an ephemeral warm-up because the engine was busy or
// preempted.
func WarmupPiPrefixWithResult(ctx context.Context, profile Profile, opts PiPrefixWarmupOptions, instructionsFile, model, effort string, pin StrataPinSpec, mcpConfig json.RawMessage) (int, error) {
	if err := piCheckExtension(profile.ManagedMCPExtension); err != nil {
		return 0, err
	}
	if strings.TrimSpace(instructionsFile) == "" {
		return 0, errors.New("Pi prefix warm-up requires an instructions file")
	}
	if strings.TrimSpace(model) == "" || model == piDefaultModel {
		return 0, errors.New("Pi prefix warm-up requires a resolved model")
	}
	thinking, err := piThinkingLevel(effort)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(pin.Name) == "" {
		return 0, errors.New("Pi prefix warm-up requires a pin name")
	}
	scratchDir := strings.TrimSpace(opts.ScratchDir)
	if scratchDir == "" {
		return 0, errors.New("Pi prefix warm-up requires a scratch directory")
	}
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = scratchDir
	} else if info, statErr := os.Stat(workDir); statErr != nil || !info.IsDir() {
		return 0, errors.New("Pi prefix warm-up working directory is unavailable")
	}
	pinJSON, err := json.Marshal(pin)
	if err != nil {
		return 0, fmt.Errorf("encode Pi strata_pin payload: %w", err)
	}
	var mcp piMCPWiring
	if len(bytes.TrimSpace(mcpConfig)) > 0 {
		if mcp, err = piPrepareMCP(mcpConfig, profile.ManagedMCPExtension, scratchDir); err != nil {
			return 0, err
		}
		defer mcp.remove()
	}
	program, err := piResolveProgram(profile.Program)
	if err != nil {
		return 0, err
	}
	if profile.Logger == nil {
		profile.Logger = slog.Default()
	}

	env := make(map[string]string, len(profile.Env)+4)
	for key, value := range profile.Env {
		env[key] = value
	}
	env[piStrataPinEnvKey] = string(pinJSON)
	piExtensionNodePath(env, profile.ManagedMCPExtension)
	hasWindowsGitBash := runtime.GOOS == "windows" && strings.TrimSpace(profile.WindowsGitBashPath) != ""
	if hasWindowsGitBash {
		env[piGitBashPathEnvKey] = strings.TrimSpace(profile.WindowsGitBashPath)
	}
	tools := piBaseToolsFor(runtime.GOOS, hasWindowsGitBash)
	if mcp.wired() {
		env[piMCPConfigEnvKey] = mcp.configPath
		tools += ",tool_search,mcp__*"
	}

	args := append([]string{"--mode", "rpc", "--no-session"}, PiRPCResourceArgs(instructionsFile)...)
	args = append(args, "--model", model)
	if thinking != "" {
		args = append(args, "--thinking", thinking)
	}
	if skillsDir := strings.TrimSpace(opts.SkillsDir); skillsDir != "" {
		if info, statErr := os.Stat(skillsDir); statErr == nil && info.IsDir() {
			args = append(args, "--skill", skillsDir)
		}
	}
	args = append(args, "--extension", profile.ManagedMCPExtension, "--tools", tools)

	procCtx, stop := context.WithCancel(context.Background())
	defer stop()
	cmd := ownedCommand(procCtx, profileInvocation(program, nil, env), args...)
	cmd.Dir, cmd.WaitDelay = workDir, piChildPipeDrain
	proc, err := piLaunch(profile, cmd)
	if err != nil {
		return 0, err
	}
	proc.sessionDir, proc.cancel = scratchDir, stop
	proc.strataPinActive = true
	proc.providerEndpoints = piLoadProviderEndpoints(piAgentDirFromEnv(childEnvironment(env)))
	proc.res.bind(scratchDir, profile)
	proc.run()
	defer func() {
		if proc.stop() {
			piResidents.forget(proc)
		} else {
			piResidents.hold(proc)
		}
	}()

	probeCtx, cancelProbe := context.WithTimeout(ctx, piStartupBudget)
	reply, err := proc.call(probeCtx, "get_state", nil, nil)
	if err != nil {
		cancelProbe()
		return 0, fmt.Errorf("Pi prefix warm-up state could not be read: %w", err)
	}
	var state piState
	if len(bytes.TrimSpace(reply.Data)) > 0 && json.Unmarshal(reply.Data, &state) == nil && state.Model.ID != "" {
		err = proc.applyThinkingLevel(probeCtx, state, thinking)
	}
	cancelProbe()
	if err != nil {
		return 0, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	turn := newPiTurn(runCtx, cancel, proc, false, releaseFence{}, profile.Logger)
	turn.operationID = profile.TaskID
	turn.oneShot = true
	turn.strataPinActive = true
	turn.localEngine = normalizePiLocalEngine(profile.LocalEngine)
	turn.requestedThinking = thinking
	// Prefill-only warm-up stops generation right after prefilling the static
	// prefix, so backends may legitimately emit stopReason="length".
	turn.prefillOnly = pin.PrefillOnly
	if err := proc.bind(turn); err != nil {
		return 0, err
	}
	go turn.drive(".")
	for range turn.events {
	}
	outcome := <-turn.outcome
	if outcome.Status != statusCompleted {
		if outcome.Error != "" {
			return 0, fmt.Errorf("Pi prefix warm-up %s: %s", outcome.Status, outcome.Error)
		}
		return 0, fmt.Errorf("Pi prefix warm-up finished with status %s", outcome.Status)
	}
	var promptTokens int64
	for _, count := range outcome.Usage {
		if count.Input > 0 {
			promptTokens = piSaturatingAddInt64(promptTokens, count.Input)
		}
		if count.CacheRead > 0 {
			promptTokens = piSaturatingAddInt64(promptTokens, count.CacheRead)
		}
	}
	return int(min(promptTokens, int64(math.MaxInt))), nil
}
