package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

const (
	defaultPrefixWarmupTimeout = 2 * time.Minute
	defaultPrefixFetchTimeout  = 15 * time.Second
	maxStaticPrefixBundleBytes = 4 << 20
)

var defaultPrefixFetchClient = &http.Client{
	Timeout: defaultPrefixFetchTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type staticPrefixVariants struct {
	Full    string `json:"full"`
	Compact string `json:"compact"`
	Minimal string `json:"minimal,omitempty"`
}

type staticPrefixBundle struct {
	Version                      int    `json:"version"`
	Marker                       string `json:"marker"`
	MinimalMaxContextTokens      int    `json:"minimal_max_context_tokens,omitempty"`
	LocalMinimalMaxContextTokens int    `json:"local_minimal_max_context_tokens,omitempty"`
	CompactMaxContextTokens      int    `json:"compact_max_context_tokens"`
	Prefixes                     struct {
		Meta     staticPrefixVariants `json:"meta"`
		AlterEgo staticPrefixVariants `json:"alter_ego"`
	} `json:"prefixes"`
}

// PrefixWarmupRunner fetches deployment-level static system-prompt prefixes
// from Agent Service and pre-fills them into loaded PolyStrata models via Pi.
type PrefixWarmupRunner struct {
	ContentURL           func() string
	PiInstallation       func() (lingercontext.ProviderInstallation, bool)
	ManagedMCPExtension  string
	ServiceCommand       []string
	ToolGuide            string
	HostEnvironmentGuide string
	TeamHubCLI           bool
	WindowsGitBashPath   string
	WindowsGitBashReport func() *bool
	ContextViewsDir      string
	DisableMicroPrefix   bool
	PinnedSkills         *native.PinnedMinimalSkillsCache
	TempBase             string
	HTTPClient           *http.Client
	Timeout              time.Duration
	WarmupMCPServers     func(ctx context.Context) (json.RawMessage, func(), error)
	RunWarmup            func(ctx context.Context, profile native.Profile, dir, instructionsFile, model string, pin native.StrataPinSpec, mcpConfig json.RawMessage) error
	RunWarmupWithEffort  func(ctx context.Context, profile native.Profile, dir, instructionsFile, model, effort string, pin native.StrataPinSpec, mcpConfig json.RawMessage) error
	RunWarmupWithResult  func(ctx context.Context, profile native.Profile, opts native.PiPrefixWarmupOptions, instructionsFile, model, effort string, pin native.StrataPinSpec, mcpConfig json.RawMessage) (int, error)
}

// RoomPrefixWarmupRequest describes one Layer-2 ephemeral Room system prompt
// warm-up executed against a local PolyStrata engine.
type RoomPrefixWarmupRequest struct {
	Model        string
	Effort       string
	Engine       string
	WorkingDir   string
	SkillsDir    string
	SystemPrompt string
}

func (r *PrefixWarmupRunner) resolveActiveGitBash() (activeGitBashPath string, queryGitBash *bool) {
	activeGitBashPath = strings.TrimSpace(r.WindowsGitBashPath)
	if r.WindowsGitBashReport != nil {
		report := r.WindowsGitBashReport()
		if report == nil || !*report {
			activeGitBashPath = ""
		}
		if report != nil {
			enabled := *report && activeGitBashPath != ""
			queryGitBash = &enabled
		}
	} else if activeGitBashPath != "" {
		enabled := true
		queryGitBash = &enabled
	}
	return activeGitBashPath, queryGitBash
}

// Warmup fetches the deployment's static prefix bundle and runs one-shot
// prefill-only Pi warm-ups for both Meta and AlterEgo contexts. It returns
// (false, nil) when prerequisites like ContentURL or Pi are not ready yet.
func (r *PrefixWarmupRunner) Warmup(ctx context.Context, target localmodels.PrefixWarmupTarget) (bool, error) {
	if strings.TrimSpace(target.PiModel) == "" {
		return true, nil
	}
	gen := r.PinnedSkills.Begin(target.PiModel)
	if strings.TrimSpace(r.ManagedMCPExtension) == "" {
		return true, nil
	}
	if r.ContentURL == nil || r.PiInstallation == nil {
		return false, nil
	}
	contentURL := strings.TrimRight(strings.TrimSpace(r.ContentURL()), "/")
	if contentURL == "" {
		return false, nil
	}
	install, ok := r.PiInstallation()
	if !ok || strings.TrimSpace(install.ExecutablePath) == "" {
		return false, nil
	}

	activeGitBashPath, queryGitBash := r.resolveActiveGitBash()
	bundle, supported, err := r.staticPrefixes(ctx, contentURL, queryGitBash)
	if err != nil {
		return false, err
	}
	if !supported {
		return true, nil
	}

	minimalThreshold := bundle.MinimalMaxContextTokens
	if bundle.LocalMinimalMaxContextTokens > 0 && native.IsManagedPiModel(target.PiModel) {
		minimalThreshold = bundle.LocalMinimalMaxContextTokens
	}
	useMinimal := minimalThreshold > 0 && target.ContextTokens > 0 &&
		target.ContextTokens <= uint64(minimalThreshold) &&
		strings.TrimSpace(bundle.Prefixes.Meta.Minimal) != "" &&
		(target.MetaOnly || strings.TrimSpace(bundle.Prefixes.AlterEgo.Minimal) != "")
	useCompact := target.ContextTokens > 0 && target.ContextTokens <= uint64(bundle.CompactMaxContextTokens)
	metaPrefix := bundle.Prefixes.Meta.Full
	alterEgoPrefix := bundle.Prefixes.AlterEgo.Full
	if useMinimal {
		metaPrefix = bundle.Prefixes.Meta.Minimal
		alterEgoPrefix = bundle.Prefixes.AlterEgo.Minimal
	} else if useCompact {
		metaPrefix = bundle.Prefixes.Meta.Compact
		alterEgoPrefix = bundle.Prefixes.AlterEgo.Compact
	}

	guides := lingercontext.PiDaemonStaticGuides(r.ServiceCommand, r.ToolGuide, r.HostEnvironmentGuide, true, true, r.TeamHubCLI, activeGitBashPath != "")
	contextWindow := 0
	if target.ContextTokens <= uint64(math.MaxInt) {
		contextWindow = int(target.ContextTokens)
	}
	useMinimalSkills := useMinimal && native.UsesMinimalSkillIndexForModel(target.PiModel, "", contextWindow, r.DisableMicroPrefix)
	var pinnedSkills []native.PiSkillEntry
	if useMinimalSkills && strings.TrimSpace(r.ContextViewsDir) != "" {
		pinnedSkills = native.DiscoverCommonMinimalSkills(r.ContextViewsDir)
	}
	skillBlock := native.FormatPiMinimalSkillIndex(pinnedSkills)
	if r.TempBase != "" {
		if err := os.MkdirAll(r.TempBase, 0o700); err != nil {
			return false, fmt.Errorf("create prefix warm-up temp root: %w", err)
		}
	}
	workDir, err := os.MkdirTemp(r.TempBase, "prefix-warmup-*")
	if err != nil {
		return false, fmt.Errorf("create prefix warm-up directory: %w", err)
	}
	defer os.RemoveAll(workDir)

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultPrefixWarmupTimeout
	}
	if target.Timeout > 0 && (r.Timeout <= 0 || target.Timeout < timeout) {
		timeout = target.Timeout
	}
	warmupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var mcpConfig json.RawMessage
	if r.WarmupMCPServers != nil {
		var closeMCP func()
		mcpConfig, closeMCP, err = r.WarmupMCPServers(warmupCtx)
		if err != nil {
			return false, err
		}
		if closeMCP != nil {
			defer closeMCP()
		}
	}

	profile := native.Profile{
		Program:             install.ExecutablePath,
		Env:                 install.Environment,
		Logger:              slog.Default(),
		ManagedMCPExtension: r.ManagedMCPExtension,
		WindowsGitBashPath:  activeGitBashPath,
		LocalEngine:         target.Engine,
	}
	runWithEffort := r.RunWarmupWithEffort
	if runWithEffort == nil {
		if r.RunWarmup != nil {
			legacyRun := r.RunWarmup
			runWithEffort = func(ctx context.Context, profile native.Profile, dir, instructionsFile, model, _ string, pin native.StrataPinSpec, mcpConfig json.RawMessage) error {
				return legacyRun(ctx, profile, dir, instructionsFile, model, pin, mcpConfig)
			}
		} else {
			runWithEffort = native.WarmupPiPrefixWithEffort
		}
	}

	entries := []struct {
		pinName string
		prefix  string
	}{
		{pinName: "linger-meta", prefix: metaPrefix},
		{pinName: "linger-alter-ego", prefix: alterEgoPrefix},
	}
	if target.MetaOnly {
		entries = entries[:1]
	}
	for _, entry := range entries {
		assembled := lingercontext.AssembleWarmupSystemPromptWithSkills(entry.prefix, guides, skillBlock)
		if assembled == "" {
			continue
		}
		instructionsPath := filepath.Join(workDir, entry.pinName+".md")
		if err := os.WriteFile(instructionsPath, []byte(assembled), 0o600); err != nil {
			return false, fmt.Errorf("write prefix warm-up instructions: %w", err)
		}
		pin := native.StrataPinSpec{
			Name:        entry.pinName,
			PrefillOnly: true,
			Resident:    "ram",
			Anchor:      bundle.Marker,
		}
		if err := runWithEffort(warmupCtx, profile, workDir, instructionsPath, target.PiModel, target.Effort, pin, mcpConfig); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := warmupCtx.Err(); err != nil {
		return false, err
	}
	r.PinnedSkills.Commit(target.PiModel, gen, pinnedSkills)
	return true, nil
}

// WarmupEphemeralSystemPrompt runs one best-effort, prefill-only Pi warm-up
// with resident="cache" (and no anchor) so PolyStrata pre-fills the full
// Room system prompt and tool declarations into its evictable LRU cache.
// It returns the number of prompt tokens warmed (0 when PolyStrata skipped
// the warm-up because the engine was busy or preempted).
func (r *PrefixWarmupRunner) WarmupEphemeralSystemPrompt(ctx context.Context, req RoomPrefixWarmupRequest) (int, error) {
	if r == nil {
		return 0, errors.New("prefix warm-up runner is nil")
	}
	if strings.TrimSpace(r.ManagedMCPExtension) == "" {
		return 0, errors.New("ephemeral prefix warm-up requires managed Pi MCP extension")
	}
	if strings.TrimSpace(req.Model) == "" {
		return 0, errors.New("ephemeral prefix warm-up requires a model")
	}
	if strings.TrimSpace(req.SystemPrompt) == "" {
		return 0, errors.New("ephemeral prefix warm-up requires a system prompt")
	}
	workingDir := strings.TrimSpace(req.WorkingDir)
	if workingDir == "" {
		return 0, errors.New("ephemeral prefix warm-up requires a Room working directory")
	}
	if info, err := os.Stat(workingDir); err != nil || !info.IsDir() {
		return 0, errors.New("ephemeral prefix warm-up working directory is unavailable")
	}
	if r.PiInstallation == nil {
		return 0, errors.New("ephemeral prefix warm-up requires a Pi installation lookup")
	}
	install, ok := r.PiInstallation()
	if !ok || strings.TrimSpace(install.ExecutablePath) == "" {
		return 0, errors.New("Pi installation is not ready for ephemeral prefix warm-up")
	}

	activeGitBashPath, _ := r.resolveActiveGitBash()
	if r.TempBase != "" {
		if err := os.MkdirAll(r.TempBase, 0o700); err != nil {
			return 0, fmt.Errorf("create room prefix warm-up temp root: %w", err)
		}
	}
	scratchDir, err := os.MkdirTemp(r.TempBase, "prefix-room-warm-*")
	if err != nil {
		return 0, fmt.Errorf("create room prefix warm-up directory: %w", err)
	}
	defer os.RemoveAll(scratchDir)

	instructionsPath := filepath.Join(scratchDir, "linger-room-warm.md")
	if err := os.WriteFile(instructionsPath, []byte(req.SystemPrompt), 0o600); err != nil {
		return 0, fmt.Errorf("write room prefix warm-up instructions: %w", err)
	}

	var mcpConfig json.RawMessage
	if r.WarmupMCPServers != nil {
		var closeMCP func()
		mcpConfig, closeMCP, err = r.WarmupMCPServers(ctx)
		if err != nil {
			return 0, err
		}
		if closeMCP != nil {
			defer closeMCP()
		}
	}

	profile := native.Profile{
		Program:             install.ExecutablePath,
		Env:                 install.Environment,
		Logger:              slog.Default(),
		ManagedMCPExtension: r.ManagedMCPExtension,
		WindowsGitBashPath:  activeGitBashPath,
		LocalEngine:         req.Engine,
	}
	pin := native.StrataPinSpec{
		Name:        "linger-room-warm",
		PrefillOnly: true,
		Resident:    "cache",
	}
	runWithResult := r.RunWarmupWithResult
	if runWithResult == nil {
		runWithResult = native.WarmupPiPrefixWithResult
	}
	opts := native.PiPrefixWarmupOptions{
		ScratchDir: scratchDir,
		WorkDir:    workingDir,
		SkillsDir:  strings.TrimSpace(req.SkillsDir),
	}
	return runWithResult(ctx, profile, opts, instructionsPath, req.Model, req.Effort, pin, mcpConfig)
}

// applyPinnedMinimalSkills embeds a model's warmed minimal <skills> block
// inside the static prefix of a Pi OperationSpec (at SkillsInsertBytes when
// HasSkillsInsertOffset is set, or at StaticPrefixBytes otherwise) when the
// live context window uses the minimal skill index and every pinned (Name,
// Hint) entry matches the Run's workspace byte for byte. Any extra workspace
// skills are appended at the tail in <additional-skills>.
func (d *Daemon) applyPinnedMinimalSkills(spec *provider.OperationSpec) {
	if d == nil || d.pinnedMinimalSkills == nil || spec == nil || spec.Provider != "pi" || spec.SkillsIndexed {
		return
	}
	if spec.StaticPrefixBytes <= 0 || spec.StaticPrefixBytes > len(spec.SystemPrompt) {
		return
	}
	if !native.UsesMinimalSkillIndexForModel(spec.Model, spec.DefaultModel, spec.ContextWindow, d.executor.DisableMicroPrefix) {
		return
	}
	effectiveModel := strings.TrimSpace(spec.Model)
	if effectiveModel == "" || effectiveModel == "pi-default" {
		effectiveModel = strings.TrimSpace(spec.DefaultModel)
	}
	pinned := d.pinnedMinimalSkills.Get(effectiveModel)
	prefixBlock, extraBlock, matched := native.SplitPinnedPiMinimalSkills(spec.WorkingDirectory, pinned)
	if !matched {
		return
	}
	insertAt := spec.StaticPrefixBytes
	if spec.HasSkillsInsertOffset && spec.SkillsInsertBytes >= 0 && spec.SkillsInsertBytes <= spec.StaticPrefixBytes {
		insertAt = spec.SkillsInsertBytes
	}
	before := spec.SystemPrompt[:insertAt]
	afterStatic := spec.SystemPrompt[insertAt:spec.StaticPrefixBytes]
	tail := spec.SystemPrompt[spec.StaticPrefixBytes:]
	if insertAt > 0 && afterStatic != "" && !strings.HasPrefix(afterStatic, "\n\n") {
		return
	}
	if tail != "" && !strings.HasPrefix(tail, "\n\n") {
		return
	}
	oldStaticLen := spec.StaticPrefixBytes
	var newStatic string
	var newSkillsInsert int
	if insertAt == 0 {
		if afterStatic != "" {
			newStatic = prefixBlock + "\n\n" + afterStatic
		} else {
			newStatic = prefixBlock
		}
		newSkillsInsert = len(prefixBlock)
	} else {
		inserted := "\n\n" + prefixBlock
		newStatic = before + inserted + afterStatic
		newSkillsInsert = insertAt + len(inserted)
	}
	rest := strings.TrimPrefix(tail, "\n\n")
	parts := make([]string, 0, 3)
	parts = append(parts, newStatic)
	if strings.TrimSpace(rest) != "" {
		parts = append(parts, rest)
	}
	if strings.TrimSpace(extraBlock) != "" {
		parts = append(parts, extraBlock)
	}
	spec.SystemPrompt = strings.Join(parts, "\n\n")
	spec.StaticPrefixBytes += len(newStatic) - oldStaticLen
	spec.SkillsInsertBytes = newSkillsInsert
	spec.HasSkillsInsertOffset = true
	spec.SkillsIndexed = true
}

func (r *PrefixWarmupRunner) httpClient() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return defaultPrefixFetchClient
}

func (r *PrefixWarmupRunner) staticPrefixes(ctx context.Context, contentURL string, windowsGitBash *bool) (staticPrefixBundle, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultPrefixFetchTimeout)
	defer cancel()
	query := url.Values{}
	query.Set("shared_prefix_slot", "1")
	if windowsGitBash != nil {
		if *windowsGitBash {
			query.Set("windows_git_bash", "1")
		} else {
			query.Set("windows_git_bash", "0")
		}
	}
	endpoint := contentURL + "/static-prefixes/v1?" + query.Encode()
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return staticPrefixBundle{}, false, err
	}
	request.Header.Set("Cache-Control", "no-store")
	response, err := r.httpClient().Do(request)
	if err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("fetch static prefixes: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotFound {
		return staticPrefixBundle{}, false, nil
	}
	if response.StatusCode != http.StatusOK {
		return staticPrefixBundle{}, false, fmt.Errorf("fetch static prefixes: unexpected HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxStaticPrefixBundleBytes+1))
	if err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("read static prefixes: %w", err)
	}
	if len(body) > maxStaticPrefixBundleBytes {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes exceeded %d bytes", maxStaticPrefixBundleBytes)
	}
	var bundle staticPrefixBundle
	if err := json.Unmarshal(body, &bundle); err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("decode static prefixes: %w", err)
	}
	if bundle.Version != 1 {
		return staticPrefixBundle{}, false, fmt.Errorf("unsupported static prefixes version %d", bundle.Version)
	}
	if bundle.CompactMaxContextTokens <= 0 {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes compact_max_context_tokens must be positive, got %d", bundle.CompactMaxContextTokens)
	}
	if strings.TrimSpace(bundle.Marker) == "" {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes marker is empty")
	}
	return bundle, true, nil
}
