package localmodels

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	modelSourceSchema = "localmodels.model-source/v1"

	// Leave headroom inside the Runner Gateway's 180s apply budget so the
	// Computer returns a structured MODEL_SOURCE_TIMEOUT before the gateway aborts.
	defaultModelSourceTimeout = 165 * time.Second
	// Leave headroom inside the Runner Gateway's 45s status/probe budget so the
	// Computer returns a structured timeout before the gateway aborts.
	defaultModelSourceStatusTimeout = 40 * time.Second
	defaultByokTestTimeout          = 40 * time.Second
	// Reserve 15s inside Apply's 165s budget for synchronous post-apply Runtime
	// discovery while capping discovery at 30s when apply finishes earlier.
	defaultOnAppliedReserve = 15 * time.Second
	defaultOnAppliedMax     = 30 * time.Second
)

// ModelSourceError carries a structured error code and message from model
// source operations without exposing local file paths or credentials.
type ModelSourceError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *ModelSourceError) Error() string { return e.Message }

// ModelSourceApply describes one model-source switch requested by the Computer owner.
type ModelSourceApply struct {
	Mode         string
	Runtime      string
	LocalModelID string
	Byok         *wire.ByokConfigInput
	// RuntimePaths carries optional caller-observed runtime executable paths
	// (e.g. setup descriptors) to merge and persist atomically into
	// model-source.json without a secondary TypeScript writer.
	RuntimePaths map[string]string
}

// OverlayState is the active model-source profile persisted in
// <state_dir>/model-source.json.
type OverlayState struct {
	Mode         string
	Runtime      string
	RuntimeModel string
	// ModelLabel names the model the source serves, as the person entered it.
	ModelLabel   string
	GatewayURL   string
	Environment  map[string]string
	RuntimePaths map[string]string
	// NeedsCleanup is true when the persisted file still carries legacy
	// CODEX_HOME/CLAUDE_CONFIG_DIR overrides, a stale non-pi runtime, a stale
	// local gateway_url, or an older profile directory path.
	NeedsCleanup bool
}

type storedModelSourceFile struct {
	Schema       string            `json:"schema"`
	Mode         string            `json:"mode"`
	Runtime      string            `json:"runtime"`
	RuntimeModel string            `json:"runtime_model"`
	ModelLabel   string            `json:"model_label,omitempty"`
	GatewayURL   *string           `json:"gateway_url"`
	Environment  map[string]string `json:"environment"`
	RuntimePaths map[string]string `json:"runtime_paths,omitempty"`
}

// stripManagedOverlayEnvKeys lists profile environment variables that older
// Bifrost/localmodels releases wrote; OverlayEnvironment always strips stale
// managed paths for all three from base while only ever setting
// PI_CODING_AGENT_DIR.
var stripManagedOverlayEnvKeys = []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"}

var managedProfileHomes = []string{"pi-home", "byok-home", "gateway-home"}

// ReadOverlay reads the persisted model-source.json from stateDir, returning
// nil when absent or invalid so callers preserve existing behavior. Only
// PI_CODING_AGENT_DIR is loaded into Environment; legacy CODEX_HOME and
// CLAUDE_CONFIG_DIR entries are ignored and flagged via NeedsCleanup.
func ReadOverlay(stateDir string) *OverlayState {
	if stateDir == "" {
		return nil
	}
	path := filepath.Join(stateDir, "model-source.json")
	cacheGen := overlayFileCache.snapshotGen()
	info, statErr := os.Lstat(path)
	if statErr != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	if info.Mode().IsRegular() {
		if cached, ok := overlayFileCache.get(path, info); ok {
			return cloneOverlayState(cached)
		}
	} else {
		overlayFileCache.invalidate(path)
	}
	overlayFileCache.loads.Add(1)
	raw, err := readBounded(path, 64*1024)
	if err != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	var doc storedModelSourceFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	if doc.Schema != modelSourceSchema ||
		!slices.Contains([]string{"local", "subscription", "byok"}, doc.Mode) ||
		!slices.Contains(managedRuntimeNames, doc.Runtime) {
		overlayFileCache.invalidate(path)
		return nil
	}
	env := make(map[string]string)
	if value := strings.TrimSpace(doc.Environment["PI_CODING_AGENT_DIR"]); value != "" && filepath.IsAbs(value) {
		env["PI_CODING_AGENT_DIR"] = filepath.Clean(value)
	}
	paths := make(map[string]string)
	for _, rt := range []string{"claude", "codex", "pi", "antigravity"} {
		if value := strings.TrimSpace(doc.RuntimePaths[rt]); value != "" && filepath.IsAbs(value) {
			paths[rt] = filepath.Clean(value)
		}
	}
	gatewayURL := ""
	if doc.GatewayURL != nil {
		gatewayURL = strings.TrimSpace(*doc.GatewayURL)
	}
	runtimeName := doc.Runtime
	needsCleanup := strings.TrimSpace(doc.Environment["CODEX_HOME"]) != "" ||
		strings.TrimSpace(doc.Environment["CLAUDE_CONFIG_DIR"]) != ""
	if doc.Mode == "subscription" && runtimeName == "pi" {
		// Pi is Linger-managed for local models and BYOK only; migrate legacy
		// subscription+pi state on disk to claude cleanly on upgrade.
		runtimeName = "claude"
		needsCleanup = true
	}
	if doc.Mode == "local" || doc.Mode == "byok" {
		if runtimeName != "pi" || env["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
			needsCleanup = true
		}
		if doc.Mode == "local" && gatewayURL != "" {
			needsCleanup = true
		}
	}
	overlay := &OverlayState{
		Mode:         doc.Mode,
		Runtime:      runtimeName,
		RuntimeModel: strings.TrimSpace(doc.RuntimeModel),
		ModelLabel:   strings.TrimSpace(doc.ModelLabel),
		GatewayURL:   gatewayURL,
		Environment:  env,
		RuntimePaths: paths,
		NeedsCleanup: needsCleanup,
	}
	if info.Mode().IsRegular() {
		if postInfo, postErr := os.Lstat(path); postErr == nil && postInfo.Mode().IsRegular() && sameStatInfo(info, postInfo) {
			overlayFileCache.setIfGen(path, postInfo, cloneOverlayState(overlay), cacheGen)
		}
	}
	return overlay
}

func pathWithin(prefix, candidate string) bool {
	cleanPrefix := filepath.Clean(prefix)
	cleanCandidate := filepath.Clean(candidate)
	if runtime.GOOS == "windows" {
		cleanPrefix = strings.ToLower(cleanPrefix)
		cleanCandidate = strings.ToLower(cleanCandidate)
	}
	return cleanCandidate == cleanPrefix || strings.HasPrefix(cleanCandidate, cleanPrefix+string(filepath.Separator))
}

func hasManagedProfileSuffix(cleaned string, homes ...string) bool {
	matchHome := func(part string) bool {
		if runtime.GOOS == "windows" {
			return slices.ContainsFunc(homes, func(home string) bool { return strings.EqualFold(part, home) })
		}
		return slices.Contains(homes, part)
	}
	matchSegment := func(part, want string) bool {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(part, want)
		}
		return part == want
	}
	parts := strings.Split(filepath.ToSlash(cleaned), "/")
	for i := range parts {
		if !matchSegment(parts[i], "localmodels") && !matchSegment(parts[i], "model-source") {
			continue
		}
		if i+1 < len(parts) && matchHome(parts[i+1]) {
			return true
		}
		if i+2 < len(parts) && (matchSegment(parts[i+1], "tools") || matchSegment(parts[i+1], "state")) && matchHome(parts[i+2]) {
			return true
		}
	}
	return false
}

func isManagedProfilePath(stateDir, candidate string, homes ...string) bool {
	if candidate == "" {
		return false
	}
	cleaned := filepath.Clean(candidate)
	if stateDir != "" {
		for _, root := range []string{stateDir, ToolsDirectory(stateDir)} {
			if root == "" {
				continue
			}
			for _, sub := range homes {
				if pathWithin(filepath.Join(root, sub), cleaned) {
					return true
				}
			}
		}
	}
	return hasManagedProfileSuffix(cleaned, homes...)
}

func staticManagedPiRoots(stateDir string) []string {
	trimmedState := strings.TrimSpace(stateDir)
	if trimmedState == "" || !filepath.IsAbs(trimmedState) {
		return []string{}
	}
	return normalizeManagedPiRoots(trimmedState, ToolsDirectory(trimmedState))
}

func normalizeManagedPiRoots(dirs ...string) []string {
	roots := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" || !filepath.IsAbs(trimmed) {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		if !slices.Contains(roots, cleaned) {
			roots = append(roots, cleaned)
		}
	}
	return roots
}

// ManagedPiRoots returns the verified managed root directories whose Pi agent
// profiles belong to stateDir.
func ManagedPiRoots(_ map[string]string, stateDir string) []string {
	return staticManagedPiRoots(stateDir)
}

// ManagedPiRootCache caches verified Linger-managed Pi profile roots so Run
// startup sync reads an in-memory snapshot without scanning legacy gateway files.
type ManagedPiRootCache struct {
	stateDir string
	mu       sync.RWMutex
	roots    []string
}

// NewManagedPiRootCache returns a cache initialized with the deterministic
// managed Pi roots for stateDir.
func NewManagedPiRootCache(stateDir string) *ManagedPiRootCache {
	return &ManagedPiRootCache{
		stateDir: stateDir,
		roots:    staticManagedPiRoots(stateDir),
	}
}

// Refresh recomputes the verified managed Pi roots for stateDir, stores a
// cloned snapshot in the cache, and returns a cloned copy.
func (c *ManagedPiRootCache) Refresh(baseEnv map[string]string) []string {
	if c == nil {
		return nil
	}
	roots := ManagedPiRoots(baseEnv, c.stateDir)
	c.mu.Lock()
	c.roots = slices.Clone(roots)
	c.mu.Unlock()
	return slices.Clone(roots)
}

// Set stores a normalized copy of roots in the cache, falling back to the
// deterministic static roots for stateDir when no valid absolute root is given.
func (c *ManagedPiRootCache) Set(roots []string) {
	if c == nil {
		return
	}
	normalized := normalizeManagedPiRoots(roots...)
	if len(normalized) == 0 {
		normalized = staticManagedPiRoots(c.stateDir)
	}
	c.mu.Lock()
	c.roots = normalized
	c.mu.Unlock()
}

// Roots returns a cloned copy of the cached managed Pi roots without reading
// disk.
func (c *ManagedPiRootCache) Roots() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.roots)
}

// GatewayRuntime reports whether a Runtime with this effective environment
// runs on a Daemon-managed local-model or BYOK profile rather than its vendor
// subscription. Only Pi uses a Daemon-managed profile; external subscription
// Runtimes (Codex, Claude, Antigravity) always use their native home directories.
func GatewayRuntime(environment map[string]string, stateDir, runtimeType string) bool {
	if stateDir == "" || runtimeType != "pi" {
		return false
	}
	return isManagedProfilePath(stateDir, localworkspace.EnvLookup(environment, "PI_CODING_AGENT_DIR"), managedProfileHomes...)
}

// OverlayEnvironment computes the effective Runtime discovery/execution
// environment by applying stateDir/model-source.json over base without
// restarting the Daemon. It always pins PI_CODING_AGENT_DIR to Linger's managed
// pi-home profile (never reading ~/.pi/agent or an inherited user
// PI_CODING_AGENT_DIR) and always strips legacy managed
// CODEX_HOME/CLAUDE_CONFIG_DIR paths inherited from base so subscription
// Runtimes stay unaffected.
func OverlayEnvironment(base map[string]string, stateDir string) map[string]string {
	result := maps.Clone(base)
	if result == nil {
		result = make(map[string]string)
	}
	for key, value := range result {
		if !slices.ContainsFunc(stripManagedOverlayEnvKeys, func(allowed string) bool { return strings.EqualFold(key, allowed) }) {
			continue
		}
		if strings.EqualFold(key, "CODEX_HOME") || strings.EqualFold(key, "CLAUDE_CONFIG_DIR") {
			if isManagedProfilePath(stateDir, value, managedProfileHomes...) {
				delete(result, key)
			}
			continue
		}
		if strings.EqualFold(key, "PI_CODING_AGENT_DIR") && stateDir != "" {
			delete(result, key)
		}
	}
	if piDir := ManagedPiDir(stateDir); piDir != "" {
		result["PI_CODING_AGENT_DIR"] = piDir
	}
	return result
}

var managedRuntimeNames = []string{"claude", "codex", "pi", "antigravity"}

// RuntimePathLayers separates explicit configured Runtime paths (checked
// before user PATH) from harness-managed fallback paths (checked after
// user PATH and before bundled runtimes).
type RuntimePathLayers struct {
	Configured map[string]string
	Managed    map[string]string
}

// OverlayRuntimePaths supplements configured Runtime executable paths with
// managed Runtimes recorded in model-source.json, under <home>/runtime/harness/bin,
// or under <home>/runtime/harness/tools/<runtime>/<version>.
func OverlayRuntimePaths(configured map[string]string, stateDir string) map[string]string {
	layers := ResolveRuntimePathsWithBundled(configured, stateDir, "")
	result := layers.Configured
	for rt, exe := range layers.Managed {
		if !isExecutableFile(result[rt]) {
			result[rt] = exe
		}
	}
	return result
}

// ResolveRuntimePathsWithBundled separates explicit configured Runtime paths
// from harness-managed paths for all supported Runtimes (claude, codex, pi,
// antigravity). Harness-managed installs stay in Managed (checked after user
// PATH and before BundledPaths) so user-installed compatible CLIs on PATH
// automatically win while missing or incompatible PATH binaries fall back to
// Linger's managed copy. Harness-managed Pi installs are included only when
// their version directory is strictly newer than a valid bundledPiVersion.
// Any bundled Pi paths passed via bundledPiPaths (such as the app-bundled
// computer-tools Pi executable) are also stripped from Configured so they fall
// through cleanly to BundledPaths.
func ResolveRuntimePathsWithBundled(configured map[string]string, stateDir, bundledPiVersion string, bundledPiPaths ...string) RuntimePathLayers {
	configuredOut := maps.Clone(configured)
	if configuredOut == nil {
		configuredOut = make(map[string]string)
	}
	managedOut := make(map[string]string)
	harness := HarnessRoot(stateDir)
	var bundledPiRoot string
	if stateDir != "" && filepath.IsAbs(stateDir) {
		bundledPiRoot = filepath.Join(filepath.Dir(filepath.Dir(filepath.Clean(stateDir))), "bundled-pi")
	}
	bundledPiValid := bundledPiVersion != "" && parseVersionName(bundledPiVersion).isVersion
	isBundledPiPath := func(exe string) bool {
		if !bundledPiValid || exe == "" {
			return false
		}
		if bundledPiRoot != "" && pathWithin(bundledPiRoot, exe) {
			return true
		}
		for _, candidate := range bundledPiPaths {
			if candidate != "" && pathWithin(candidate, exe) {
				return true
			}
		}
		return false
	}

	for _, rt := range managedRuntimeNames {
		exe := configuredOut[rt]
		if exe == "" {
			continue
		}
		if harness != "" && pathWithin(harness, exe) {
			delete(configuredOut, rt)
			if rt == "pi" && isSupersededHarnessPiPath(exe, harness, bundledPiVersion) {
				continue
			}
			if isExecutableFile(exe) {
				managedOut[rt] = exe
			}
		} else if rt == "pi" && isBundledPiPath(exe) {
			delete(configuredOut, rt)
		}
	}

	if overlay := ReadOverlay(stateDir); overlay != nil {
		for rt, exe := range overlay.RuntimePaths {
			if rt == "pi" {
				if harness != "" && pathWithin(harness, exe) {
					if !isSupersededHarnessPiPath(exe, harness, bundledPiVersion) && !isExecutableFile(managedOut["pi"]) && isExecutableFile(exe) {
						managedOut["pi"] = exe
					}
				}
				continue
			}
			if harness != "" && pathWithin(harness, exe) {
				if !isExecutableFile(managedOut[rt]) && isExecutableFile(exe) {
					managedOut[rt] = exe
				}
				continue
			}
			if !isExecutableFile(configuredOut[rt]) && isExecutableFile(exe) {
				configuredOut[rt] = exe
			}
		}
	}

	if harness != "" {
		// Always prefer the active/newest discovered harness binary over any
		// stale harness-owned path previously recorded in computer.json or
		// model-source.json so in-place managed upgrades take effect even when
		// older version directories remain executable on disk.
		for rt, exe := range discoverHarnessRuntimePaths(harness, bundledPiVersion) {
			managedOut[rt] = exe
		}
	}

	return RuntimePathLayers{Configured: configuredOut, Managed: managedOut}
}

// ResolveHarnessPaths scans harnessRoot for installed managed Runtimes
// (claude, codex, pi, antigravity) and returns any executable found per
// Runtime, filtering out harness-managed Pi versions that are not strictly
// newer than bundledPiVersion.
func ResolveHarnessPaths(harnessRoot, bundledPiVersion string) map[string]string {
	if strings.TrimSpace(harnessRoot) == "" {
		return nil
	}
	return discoverHarnessRuntimePaths(filepath.Clean(harnessRoot), bundledPiVersion)
}

// FilterManagedPiPath drops a harness-managed Pi executable when a valid
// bundledPiVersion is at least as new as that harness version, returning exe
// unchanged otherwise.
func FilterManagedPiPath(exe, stateDir, bundledPiVersion string) string {
	if exe == "" || isSupersededHarnessPiPath(exe, HarnessRoot(stateDir), bundledPiVersion) {
		return ""
	}
	return exe
}

func isSupersededHarnessPiPath(exe, harness, bundledPiVersion string) bool {
	if exe == "" || harness == "" || bundledPiVersion == "" || !parseVersionName(bundledPiVersion).isVersion {
		return false
	}
	if !pathWithin(harness, exe) {
		return false
	}
	toolsPiDir := filepath.Join(harness, "tools", "pi")
	if !pathWithin(toolsPiDir, exe) {
		return true
	}
	rel, err := filepath.Rel(toolsPiDir, filepath.Clean(exe))
	if err != nil {
		return true
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return true
	}
	version := parts[0]
	return !parseVersionName(version).isVersion || compareVersionNames(version, bundledPiVersion) <= 0
}

func executableNames(name string) []string {
	if runtime.GOOS != "windows" || filepath.Ext(name) != "" {
		return []string{name}
	}
	return []string{name + ".exe", name + ".com", name + ".cmd", name + ".bat", name + ".ps1"}
}

func isExecutableFile(candidate string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		// Windows Store / MSIX App Execution Aliases report ModeIrregular.
		return !info.IsDir() && (info.Mode().IsRegular() || info.Mode()&os.ModeIrregular != 0)
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func runtimeBinaryName(rt string) string {
	if rt == "antigravity" {
		return "agy"
	}
	return rt
}

func harnessExecutableInDir(dir, rt string) string {
	primary := runtimeBinaryName(rt)
	for _, name := range executableNames(primary) {
		candidate := filepath.Join(dir, name)
		if isExecutableFile(candidate) {
			return candidate
		}
	}
	if primary != rt {
		for _, name := range executableNames(rt) {
			candidate := filepath.Join(dir, name)
			if isExecutableFile(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func harnessVersionExecutable(versionDir, rt string) string {
	if exe := harnessExecutableInDir(versionDir, rt); exe != "" {
		return exe
	}
	if exe := harnessExecutableInDir(filepath.Join(versionDir, "bin"), rt); exe != "" {
		return exe
	}
	if rt == "codex" {
		// localmodels harness unpacks @openai/codex platform tarballs under
		// package/vendor/<target-triple>/bin/codex(.exe).
		vendorDir := filepath.Join(versionDir, "package", "vendor")
		entries, err := os.ReadDir(vendorDir)
		if err == nil {
			for _, entry := range entries {
				if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				if exe := harnessExecutableInDir(filepath.Join(vendorDir, entry.Name(), "bin"), rt); exe != "" {
					return exe
				}
			}
		}
	}
	return ""
}

func harnessToolsExecutable(harness, rt string) (string, string) {
	toolsRTDir := filepath.Join(harness, "tools", rt)
	entries, err := os.ReadDir(toolsRTDir)
	if err != nil {
		return "", ""
	}
	bestVersion := ""
	bestExecutable := ""
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		versionDir := filepath.Join(toolsRTDir, name)
		info, err := os.Stat(versionDir)
		if err != nil || !info.IsDir() {
			continue
		}
		candidate := harnessVersionExecutable(versionDir, rt)
		if candidate == "" {
			continue
		}
		if bestExecutable == "" || compareVersionNames(name, bestVersion) > 0 {
			bestVersion = name
			bestExecutable = candidate
		}
	}
	return bestVersion, bestExecutable
}

func discoverHarnessRuntimePaths(harness, bundledPiVersion string) map[string]string {
	paths := make(map[string]string)
	if harness == "" {
		return paths
	}
	bundledPiValid := bundledPiVersion != "" && parseVersionName(bundledPiVersion).isVersion
	binDir := filepath.Join(harness, "bin")
	for _, rt := range managedRuntimeNames {
		if rt == "pi" && bundledPiValid {
			if bestVer, exe := harnessToolsExecutable(harness, rt); exe != "" &&
				parseVersionName(bestVer).isVersion && compareVersionNames(bestVer, bundledPiVersion) > 0 {
				paths[rt] = exe
			}
			continue
		}
		if exe := harnessExecutableInDir(binDir, rt); exe != "" {
			paths[rt] = exe
			continue
		}
		if _, exe := harnessToolsExecutable(harness, rt); exe != "" {
			paths[rt] = exe
		}
	}
	return paths
}

func isASCIIAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func trimLeadingZeros(s string) string {
	trimmed := strings.TrimLeft(s, "0")
	if trimmed == "" {
		return "0"
	}
	return trimmed
}

func compareNumericTokens(a, b string) int {
	a, b = trimLeadingZeros(a), trimLeadingZeros(b)
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return strings.Compare(a, b)
}

type parsedVersion struct {
	isVersion bool
	core      []string
	hasPre    bool
	pre       []string
}

func parseVersionName(raw string) parsedVersion {
	s := raw
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) >= 2 && (s[0] == 'v' || s[0] == 'V') && s[1] >= '0' && s[1] <= '9' {
		s = s[1:]
	}
	coreStr, preStr, hasPre := strings.Cut(s, "-")
	if hasPre && preStr == "" {
		return parsedVersion{}
	}
	parts := strings.Split(coreStr, ".")
	if len(parts) == 0 {
		return parsedVersion{}
	}
	for _, part := range parts {
		if !isASCIIAllDigits(part) {
			return parsedVersion{}
		}
	}
	var pre []string
	if hasPre {
		pre = strings.Split(preStr, ".")
	}
	return parsedVersion{isVersion: true, core: parts, hasPre: hasPre, pre: pre}
}

func splitNaturalChunks(s string) []string {
	var chunks []string
	for i := 0; i < len(s); {
		digit := s[i] >= '0' && s[i] <= '9'
		j := i + 1
		for j < len(s) && (s[j] >= '0' && s[j] <= '9') == digit {
			j++
		}
		chunks = append(chunks, s[i:j])
		i = j
	}
	return chunks
}

func compareNaturalNames(a, b string) int {
	ca, cb := splitNaturalChunks(a), splitNaturalChunks(b)
	for i := range min(len(ca), len(cb)) {
		da, db := isASCIIAllDigits(ca[i]), isASCIIAllDigits(cb[i])
		var c int
		if da && db {
			c = compareNumericTokens(ca[i], cb[i])
		} else {
			c = strings.Compare(ca[i], cb[i])
		}
		if c != 0 {
			return c
		}
	}
	if len(ca) != len(cb) {
		return cmp.Compare(len(ca), len(cb))
	}
	return strings.Compare(a, b)
}

func compareVersionNames(a, b string) int {
	va, vb := parseVersionName(a), parseVersionName(b)
	if va.isVersion != vb.isVersion {
		if va.isVersion {
			return 1
		}
		return -1
	}
	if !va.isVersion {
		return compareNaturalNames(a, b)
	}
	for i := range max(len(va.core), len(vb.core)) {
		segA, segB := "0", "0"
		if i < len(va.core) {
			segA = va.core[i]
		}
		if i < len(vb.core) {
			segB = vb.core[i]
		}
		if c := compareNumericTokens(segA, segB); c != 0 {
			return c
		}
	}
	if va.hasPre != vb.hasPre {
		if !va.hasPre {
			return 1
		}
		return -1
	}
	if va.hasPre {
		for i := range min(len(va.pre), len(vb.pre)) {
			pa, pb := va.pre[i], vb.pre[i]
			da, db := isASCIIAllDigits(pa), isASCIIAllDigits(pb)
			var c int
			switch {
			case da && db:
				c = compareNumericTokens(pa, pb)
			case da != db:
				if da {
					c = -1
				} else {
					c = 1
				}
			default:
				c = strings.Compare(pa, pb)
			}
			if c != 0 {
				return c
			}
		}
		if len(va.pre) != len(vb.pre) {
			return cmp.Compare(len(va.pre), len(vb.pre))
		}
	}
	if len(va.core) != len(vb.core) {
		return cmp.Compare(len(va.core), len(vb.core))
	}
	return strings.Compare(a, b)
}

// ModelSourceOptions configures a ModelSource controller.
type ModelSourceOptions struct {
	// StateDirectory holds model-source.json, byok.json, and pi-home.
	// When empty, falls back to Tool.StateDirectory.
	StateDirectory string
	Tool           *Tool
	ToolHandle     *ToolHandle
	Library        *Library
	Environment    map[string]string
	JobDirectory   string
	HTTPClient     *http.Client
	// OneShot disables long-lived in-process path proxy servers for CLI runs
	// that exit right after updating state files on disk.
	OneShot       bool
	StatusTimeout time.Duration
	TestTimeout   time.Duration
	ApplyTimeout  time.Duration
	// OnApplied runs synchronously after Apply mutates model-source.json or
	// local models so Runtime discovery and library snapshots update before
	// Apply returns to the caller. It returns each Runtime's model catalog as
	// that discovery found it, nil when discovery failed.
	OnApplied func(context.Context) map[string][]RuntimeModelOption
	// LibrarySnapshot returns the latest local-models library snapshot so Apply
	// can verify that an explicit local-model switch resolves to the requested
	// model's pi_model instead of silently keeping another loaded model.
	LibrarySnapshot func() *wire.LocalModelsSnapshot
	// WarmupPrefix runs one-shot background static-prefix KV warm-ups for
	// loopback PolyStrata BYOK endpoints on Pi.
	WarmupPrefix func(ctx context.Context, target PrefixWarmupTarget) (bool, error)
	// OnPrefixWarmupInvalidated runs whenever a BYOK prefix warm-up state is
	// cleared or canceled (empty piModel invalidates all models). Callbacks must
	// be non-blocking and must not re-enter ModelSource.
	OnPrefixWarmupInvalidated func(piModel string)
}

// RuntimeModelOption is one model a Runtime offers, as Runtime discovery
// reports it.
type RuntimeModelOption struct {
	ID                     string
	AllowedReasoningEffort []string
	DefaultReasoningEffort string
	IsDefault              bool
}

// ModelSource inspects, probes, and switches the Computer's active model source
// (subscription runtimes, direct-Pi BYOK, or direct-Pi local models) without
// Bifrost or Python for subscription and BYOK flows.
type ModelSource struct {
	stateDir                  string
	toolHandle                *ToolHandle
	library                   *Library
	librarySnapshot           func() *wire.LocalModelsSnapshot
	environment               map[string]string
	jobDirectory              string
	httpClient                *http.Client
	oneShot                   bool
	statusTimeout             time.Duration
	testTimeout               time.Duration
	applyTimeout              time.Duration
	onApplied                 func(context.Context) map[string][]RuntimeModelOption
	warmupPrefix              func(context.Context, PrefixWarmupTarget) (bool, error)
	onPrefixWarmupInvalidated func(piModel string)
	byokWarmupMu              sync.Mutex
	byokWarmupClosed          bool
	byokWarmupActive          *activePrefixWarmup
	byokWarmedFP              *prefixWarmupFingerprint
	prefixWarmupRetryBackoffs []time.Duration
	mu                        sync.Mutex
	closed                    bool
	bgCtx                     context.Context
	bgCancel                  context.CancelFunc
	bgWG                      sync.WaitGroup
	byokGeneration            uint64
	byokThinkingProbedKey     string
	byokThinkingInFlight      map[string]chan struct{}
	byokNativeSchemaProbedKey string
	byokNativeSchemaInFlight  map[string]chan struct{}
	byokBackfillActive        map[string]uint64
	byokBackfillCooldown      map[string]byokBackfillBackoff
	now                       func() time.Time
	settingsSyncMu            sync.RWMutex
	settingsSyncMissed        atomic.Bool
	byokProxy                 *byokPathProxy
	// waiting, when set, runs once a Run has noted when it started waiting
	// for mu, so a test can release the lock after every Run waits on it.
	waiting func()
}

// NewModelSource constructs a ModelSource controller.
func NewModelSource(options ModelSourceOptions) *ModelSource {
	handle := options.ToolHandle
	if handle == nil {
		if options.Tool != nil {
			handle = NewToolHandle(options.Tool)
		} else if options.Library != nil && options.Library.ToolHandle() != nil {
			handle = options.Library.ToolHandle()
		} else {
			handle = NewToolHandle(nil)
		}
	}
	stateDir := strings.TrimSpace(options.StateDirectory)
	if stateDir == "" {
		if cur := handle.Current(); cur != nil {
			stateDir = strings.TrimSpace(cur.StateDirectory)
		}
	}
	statusTimeout := options.StatusTimeout
	if statusTimeout <= 0 {
		statusTimeout = defaultModelSourceStatusTimeout
	}
	testTimeout := options.TestTimeout
	if testTimeout <= 0 {
		testTimeout = defaultByokTestTimeout
	}
	applyTimeout := options.ApplyTimeout
	if applyTimeout <= 0 {
		applyTimeout = defaultModelSourceTimeout
	}
	librarySnapshot := options.LibrarySnapshot
	if librarySnapshot == nil && options.Library != nil {
		librarySnapshot = options.Library.Snapshot
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &ModelSource{
		stateDir:                  stateDir,
		toolHandle:                handle,
		library:                   options.Library,
		librarySnapshot:           librarySnapshot,
		environment:               maps.Clone(options.Environment),
		jobDirectory:              options.JobDirectory,
		httpClient:                options.HTTPClient,
		oneShot:                   options.OneShot,
		statusTimeout:             statusTimeout,
		testTimeout:               testTimeout,
		applyTimeout:              applyTimeout,
		onApplied:                 options.OnApplied,
		warmupPrefix:              options.WarmupPrefix,
		onPrefixWarmupInvalidated: options.OnPrefixWarmupInvalidated,
		bgCtx:                     bgCtx,
		bgCancel:                  bgCancel,
	}
}

func (m *ModelSource) currentTool() *Tool {
	if m == nil {
		return nil
	}
	return m.toolHandle.Current()
}

// Close shuts down any in-process custom-path BYOK proxy server and cancels
// background BYOK metadata backfill and prefix warm-up goroutines.
func (m *ModelSource) Close() {
	m.byokWarmupMu.Lock()
	m.byokWarmupClosed = true
	m.cancelByokPrefixWarmupLocked()
	m.byokWarmupMu.Unlock()

	m.mu.Lock()
	m.closed = true
	m.resetByokProbeStateLocked()
	cancel := m.bgCancel
	proxy := m.byokProxy
	m.byokProxy = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.bgWG.Wait()
	proxy.Close()
}

func (m *ModelSource) resetByokProbeStateLocked() {
	m.byokGeneration++
	m.byokThinkingProbedKey = ""
	m.byokNativeSchemaProbedKey = ""
	clear(m.byokThinkingInFlight)
	clear(m.byokNativeSchemaInFlight)
	clear(m.byokBackfillActive)
	clear(m.byokBackfillCooldown)
	invalidateModelSourceFileCaches(m.stateDir)
}

// Status reads the Computer's current model source and redacted BYOK summary
// directly from disk without spawning Python.
func (m *ModelSource) Status(_ context.Context) (wire.ModelSourceStatus, error) {
	if m.stateDir == "" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "Model source state directory is not configured on this Computer.",
		}
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil {
		slog.Warn("model_source.byok_credentials_invalid", "error", err)
		creds = nil
	}
	summary := ByokSummaryFrom(creds)
	if overlay := ReadOverlay(m.stateDir); overlay != nil {
		return wire.ModelSourceStatus{
			Mode:         overlay.Mode,
			Runtime:      overlay.Runtime,
			RuntimeModel: overlay.RuntimeModel,
			GatewayURL:   overlay.GatewayURL,
			Byok:         summary,
		}, nil
	}
	if m.library != nil {
		if snap := m.library.Snapshot(); snap != nil && snap.Available {
			for _, row := range snap.Models {
				if row.State == "loaded" && row.PiModel != "" {
					return wire.ModelSourceStatus{
						Mode:         "local",
						Runtime:      "pi",
						RuntimeModel: row.PiModel,
						Byok:         summary,
					}, nil
				}
			}
		}
	}
	return wire.ModelSourceStatus{
		Mode:    "subscription",
		Runtime: "claude",
		Byok:    summary,
	}, nil
}

// TestByok sends one request to the BYOK endpoint's address in its wire
// format, without persisting credentials or mutating the active model source.
func (m *ModelSource) TestByok(ctx context.Context, input wire.ByokConfigInput) (wire.ByokTestResult, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, &input, true, true)
	if err != nil {
		return wire.ByokTestResult{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, m.testTimeout)
	defer cancel()
	// Skip capability probes (/props and openai-chat response_format) because
	// TestByok discards them and must not incur extra billed chat requests.
	creds, err := probeByokUpstream(runCtx, m.httpClient, endpoint, false)
	if err != nil {
		return wire.ByokTestResult{}, err
	}
	return wire.ByokTestResult{
		Ok:            true,
		Protocol:      creds.Protocol,
		URL:           endpoint.RequestURL(),
		ModelID:       creds.ModelID,
		ContextWindow: creds.ContextWindow,
	}, nil
}

// ListByokModels lists the models a BYOK endpoint serves without persisting
// credentials.
func (m *ModelSource) ListByokModels(ctx context.Context, input wire.ByokConfigInput) (wire.ByokModelList, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, &input, true, false)
	if err != nil {
		return wire.ByokModelList{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, m.testTimeout)
	defer cancel()
	return ListByokModels(runCtx, m.httpClient, endpoint)
}

// WithPiSettingsSync runs fn under a shared read lock that coordinates managed
// Pi settings.json writes with source apply. If source apply holds the
// exclusive write lock, WithPiSettingsSync skips fn without blocking.
func (m *ModelSource) WithPiSettingsSync(fn func()) {
	if fn == nil {
		return
	}
	if m == nil {
		fn()
		return
	}
	if !m.settingsSyncMu.TryRLock() {
		m.settingsSyncMissed.Store(true)
		return
	}
	defer m.settingsSyncMu.RUnlock()
	fn()
}

// ManagedPiDirFor returns this ModelSource's managed Pi profile directory when
// piModel names a configured BYOK model (`localmodels-byok/*`) on this
// Computer, independent of whether the localmodels library kit is installed.
func (m *ModelSource) ManagedPiDirFor(piModel string) string {
	if m == nil || m.stateDir == "" || !IsByokRuntimeModel(piModel) {
		return ""
	}
	if creds, err := LoadByokCredentials(m.stateDir); err == nil && creds != nil {
		return ManagedPiDir(m.stateDir)
	}
	return ""
}

// SupportsByokNativeJSONSchema reports whether the saved BYOK credentials for
// piModel (or the active BYOK model when piModel is empty) target an
// openai-chat endpoint verified to enforce response_format json_schema. When
// streaming is true, only endpoints verified to stream incremental SSE deltas
// under response_format ("supported_streaming") qualify, so buffered servers
// do not stall streaming voice turns until EOS.
func (m *ModelSource) SupportsByokNativeJSONSchema(piModel string, streaming bool) bool {
	if m == nil || m.stateDir == "" {
		return false
	}
	trimmed := strings.TrimSpace(piModel)
	if trimmed != "" && !IsByokRuntimeModel(trimmed) {
		return false
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil {
		return false
	}
	if creds.Protocol != "openai-chat" {
		return false
	}
	if streaming {
		if creds.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
			return false
		}
	} else {
		if creds.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming &&
			creds.NativeJSONSchema != piNativeJSONSchemaSupportedBuffered &&
			creds.NativeJSONSchema != piNativeJSONSchemaLegacySupported {
			return false
		}
	}
	if trimmed == "" || trimmed == byokPiProviderID || strings.HasSuffix(trimmed, "/"+byokPiProviderID) {
		return true
	}
	return trimmed == byokPiProviderID+"/"+creds.ModelID
}

// ByokEngineForModel returns the detected serving engine (for example
// "polystrata") recorded on saved BYOK credentials when piModel matches the
// configured BYOK model or is empty while BYOK is active.
func (m *ModelSource) ByokEngineForModel(piModel string) string {
	if m == nil || m.stateDir == "" {
		return ""
	}
	trimmed := strings.TrimSpace(piModel)
	if trimmed != "" && !IsByokRuntimeModel(trimmed) {
		return ""
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil {
		return ""
	}
	if trimmed != "" && trimmed != byokPiProviderID && !strings.HasSuffix(trimmed, "/"+byokPiProviderID) && trimmed != byokPiProviderID+"/"+creds.ModelID {
		return ""
	}
	return normalizeByokEngine(creds.Engine)
}

func (m *ModelSource) byokThinkingControl(piModel string) string {
	if m == nil || m.stateDir == "" {
		return ""
	}
	trimmed := strings.TrimSpace(piModel)
	if trimmed != "" && !IsByokRuntimeModel(trimmed) {
		return ""
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil || creds.Protocol != "openai-chat" {
		return ""
	}
	if trimmed != "" && trimmed != byokPiProviderID && !strings.HasSuffix(trimmed, "/"+byokPiProviderID) && trimmed != byokPiProviderID+"/"+creds.ModelID {
		return ""
	}
	return normalizePiThinkingControl(creds.ThinkingControl)
}

// SupportsByokReasoningEffortControl reports whether the saved BYOK credentials
// for piModel (or the active BYOK model when piModel is empty) target an
// openai-chat endpoint verified to support graduated top-level reasoning_effort
// levels ("none", "low", "medium", "high") rather than binary chat-template
// toggles or untyped endpoints.
func (m *ModelSource) SupportsByokReasoningEffortControl(piModel string) bool {
	return m.byokThinkingControl(piModel) == piThinkingControlReasoningEffortNone
}

// SupportsByokThinkingDisable reports whether the saved BYOK credentials for
// piModel (or the active BYOK model when piModel is empty) target a probed
// llama.cpp-compatible openai-chat endpoint whose thinking mode can be disabled
// explicitly via reasoning_effort="none" or Qwen chat-template kwargs.
func (m *ModelSource) SupportsByokThinkingDisable(piModel string) bool {
	switch m.byokThinkingControl(piModel) {
	case piThinkingControlReasoningEffortNone, piThinkingControlQwenChatTemplate:
		return true
	default:
		return false
	}
}

func (m *ModelSource) withSettingsSyncWriteLocked(fn func() (wire.ModelSourceStatus, error)) (wire.ModelSourceStatus, error) {
	m.settingsSyncMu.Lock()
	defer func() {
		if m.settingsSyncMissed.Swap(false) && m.library != nil {
			_, _, _ = SyncLocalPiProfile(m.stateDir, m.library.Specs(), "")
		}
		m.settingsSyncMu.Unlock()
	}()
	return fn()
}

// Apply switches the Computer's active model source and runs synchronous
// Runtime discovery when OnApplied is configured.
func (m *ModelSource) Apply(ctx context.Context, apply ModelSourceApply) (wire.ModelSourceStatus, error) {
	if m.stateDir == "" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "Model source state directory is not configured on this Computer.",
		}
	}
	if !isSupportedModelSourceMode(apply.Mode) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Unsupported model source mode.",
		}
	}
	if apply.Runtime != "" && !slices.Contains(managedRuntimeNames, apply.Runtime) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Unsupported AI runtime.",
		}
	}
	if apply.Mode == "subscription" && apply.Runtime == "pi" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Pi is only available for local models and BYOK.",
		}
	}
	if apply.LocalModelID != "" && !ValidModelID(apply.LocalModelID) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_UNKNOWN",
			Message: "Invalid local model identifier.",
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	previousPaths := m.readExecutableRuntimePaths()
	persistedPaths := mergePersistedRuntimePaths(m.stateDir, previousPaths, apply.RuntimePaths)

	applyDeadline := time.Now().Add(m.applyTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(applyDeadline) {
		applyDeadline = ctxDeadline
	}
	workDeadline := applyDeadline
	if m.onApplied != nil && time.Until(applyDeadline) > 2*defaultOnAppliedReserve {
		workDeadline = applyDeadline.Add(-defaultOnAppliedReserve)
	}
	runCtx, cancel := context.WithDeadline(ctx, workDeadline)
	defer cancel()
	status, err := func() (wire.ModelSourceStatus, error) {
		switch apply.Mode {
		case "subscription":
			return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
				return m.applySubscriptionLocked(runCtx, apply.Runtime, persistedPaths)
			})
		case "byok":
			return m.applyByokLocked(runCtx, apply.Byok, persistedPaths)
		case "local":
			return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
				return m.applyLocalLocked(runCtx, apply.LocalModelID, persistedPaths)
			})
		default:
			return wire.ModelSourceStatus{}, &ModelSourceError{
				Code:    "MODEL_SOURCE_INVALID",
				Message: "Unsupported model source mode.",
			}
		}
	}()
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	if apply.Mode == "byok" {
		m.resetAndReconcileByokPrefixWarmup()
	} else {
		m.cancelByokPrefixWarmup()
	}

	var catalogs map[string][]RuntimeModelOption
	if m.onApplied != nil {
		if remaining := time.Until(applyDeadline); remaining > 0 {
			// model-source.json is already updated on disk; run Runtime
			// discovery within the remaining Apply budget without inheriting cancel.
			refreshBudget := min(m.statusTimeout, defaultOnAppliedMax, remaining)
			refreshCtx, refreshCancel := context.WithTimeout(context.WithoutCancel(ctx), refreshBudget)
			catalogs = m.onApplied(refreshCtx)
			refreshCancel()
		}
	}
	explicitLocalTarget := apply.Mode == "local" && apply.LocalModelID != ""
	returnedModel := strings.TrimSpace(status.RuntimeModel)
	expectedPiModel, snapshotMismatch := m.verifyLocalModelTarget(apply.LocalModelID, returnedModel)
	resolvedModel, resolvedEffort := agentRuntimeModel(status.Mode, status.Runtime, returnedModel, catalogs[status.Runtime], explicitLocalTarget)
	if explicitLocalTarget {
		if status.Mode != "local" || !isLocalRuntimeModel(returnedModel) || snapshotMismatch ||
			resolvedModel == "" || resolvedModel != returnedModel ||
			(expectedPiModel != "" && !sameLocalPiModel(resolvedModel, expectedPiModel)) {
			slog.Warn("model_source.target_mismatch",
				"mode", apply.Mode,
				"runtime", status.Runtime,
				"requested_model", redact.Text(apply.LocalModelID),
				"expected_runtime_model", redact.Text(expectedPiModel),
				"returned_runtime_model", redact.Text(returnedModel),
				"resolved_runtime_model", redact.Text(resolvedModel),
			)
			return wire.ModelSourceStatus{}, &ModelSourceError{
				Code:      "MODEL_SOURCE_FAILED",
				Message:   "The Computer could not switch to the requested local model.",
				Retryable: true,
			}
		}
	}
	status.RuntimeModel, status.ReasoningEffort = resolvedModel, resolvedEffort
	return status, nil
}

// verifyLocalModelTarget checks the runtime_model returned by `apply`
// against the refreshed library snapshot for an explicit local model ID. It
// returns the requested model's expected pi_model (when known) and whether the
// returned runtime_model contradicts the library state.
func (m *ModelSource) verifyLocalModelTarget(requestedID, returnedModel string) (string, bool) {
	if requestedID == "" || m.librarySnapshot == nil {
		return "", false
	}
	snapshot := m.librarySnapshot()
	if snapshot == nil || !snapshot.Available {
		return "", false
	}
	var expectedPiModel string
	foundRequested := false
	otherClaimsReturned := false
	for _, row := range snapshot.Models {
		piModel := strings.TrimSpace(row.PiModel)
		if row.ID == requestedID {
			foundRequested = true
			expectedPiModel = piModel
			continue
		}
		if returnedModel != "" && piModel != "" && sameLocalPiModel(piModel, returnedModel) {
			otherClaimsReturned = true
		}
	}
	if foundRequested {
		if expectedPiModel == "" || !sameLocalPiModel(returnedModel, expectedPiModel) {
			return expectedPiModel, true
		}
		return expectedPiModel, false
	}
	return "", otherClaimsReturned
}

func (m *ModelSource) stopByokProxyLocked() {
	if m.byokProxy != nil {
		m.byokProxy.Close()
		m.byokProxy = nil
	}
}

func (m *ModelSource) unloadLocalModelsLocked(ctx context.Context) {
	if m.library != nil {
		m.library.UnloadAllLoaded(ctx)
		return
	}
	tool := m.currentTool()
	if tool == nil || !tool.installed() {
		return
	}
	stdout, exitCode, err := m.runToolOnce(ctx, Action{Name: ActionRefresh})
	if err != nil || exitCode != 0 {
		return
	}
	snapshot, _, err := mapStatusWithSpecs(stdout, time.Now())
	if err != nil {
		return
	}
	for _, row := range snapshot.Models {
		if row.State == "loaded" {
			_, _, _ = m.runToolOnce(ctx, Action{Name: ActionUnload, Model: row.ID})
		}
	}
	_, _, _ = SyncLocalPiProfile(m.stateDir, nil, "")
}

func (m *ModelSource) applySubscriptionLocked(ctx context.Context, runtimeName string, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	m.stopByokProxyLocked()
	_ = RemoveProxyByokPiProvider(m.stateDir)
	targetRuntime := runtimeName
	if targetRuntime == "" {
		if overlay := ReadOverlay(m.stateDir); overlay != nil && overlay.Runtime != "" && overlay.Runtime != "pi" {
			targetRuntime = overlay.Runtime
		} else {
			targetRuntime = "claude"
		}
	}
	m.unloadLocalModelsLocked(ctx)
	// Apply holds settingsSyncMu.Lock(), so Library.Refresh inside
	// unloadLocalModelsLocked skips its TryRLock sync and marks
	// settingsSyncMissed; clear the flag before reading Specs() so we avoid a
	// redundant write on unlock while still draining any subsequent refresh.
	m.settingsSyncMissed.Store(false)
	var remainingSpecs []DirectPiModelSpec
	if m.library != nil {
		remainingSpecs = m.library.Specs()
	}
	_, _, _ = syncLocalPiProfileWithMode(m.stateDir, remainingSpecs, "", false)
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "subscription",
		Runtime:      targetRuntime,
		RuntimeModel: "",
		GatewayURL:   nil,
		Environment:  map[string]string{},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	creds, _ := LoadByokCredentials(m.stateDir)
	return wire.ModelSourceStatus{
		Mode:    "subscription",
		Runtime: targetRuntime,
		Byok:    ByokSummaryFrom(creds),
	}, nil
}

func (m *ModelSource) applyByokLocked(ctx context.Context, input *wire.ByokConfigInput, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, input, false, true)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	// Run the remote network probe before locking settingsSyncMu so concurrent
	// local-model library loads/unloads are not blocked from syncing models.json.
	creds, err := ProbeByokUpstream(ctx, m.httpClient, endpoint)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		m.resetByokProbeStateLocked()
		if err := SaveByokCredentials(m.stateDir, creds); err != nil {
			return wire.ModelSourceStatus{}, err
		}
		return m.materializeByokLocked(creds, previousPaths)
	})
}

func (m *ModelSource) ensureByokTargetLocked(creds ByokCredentials) (piBaseURL, piAPI string, gatewayURL *string, err error) {
	piBaseURL, piAPI, direct := DirectPiByokTarget(creds)
	if direct {
		m.stopByokProxyLocked()
		return piBaseURL, piAPI, nil, nil
	}
	if !m.oneShot {
		if m.byokProxy == nil || !m.byokProxy.Matches(creds) {
			m.stopByokProxyLocked()
			var transport http.RoundTripper
			if m.httpClient != nil {
				transport = m.httpClient.Transport
			}
			proxy, startErr := startByokPathProxy(creds, transport)
			if startErr != nil {
				return "", "", nil, startErr
			}
			m.byokProxy = proxy
		}
		gw := m.byokProxy.GatewayURL()
		return m.byokProxy.PiBaseURL(creds.Protocol), piAPI, &gw, nil
	}
	// One-shot CLI runs exit right after saving state; the resident Daemon
	// binds its loopback path proxy on startup from saved byok.json.
	return creds.BaseURL + creds.Path, piAPI, nil, nil
}

func (m *ModelSource) materializeByokLocked(creds ByokCredentials, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	piBaseURL, piAPI, gatewayURL, err := m.ensureByokTargetLocked(creds)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	piDir, runtimeModel, err := WriteByokPiProfile(m.stateDir, creds, piBaseURL, piAPI)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: runtimeModel,
		ModelLabel:   creds.ModelID,
		GatewayURL:   gatewayURL,
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	status := wire.ModelSourceStatus{
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: runtimeModel,
		Byok:         ByokSummaryFrom(&creds),
	}
	if gatewayURL != nil {
		status.GatewayURL = *gatewayURL
	}
	return status, nil
}

func (m *ModelSource) applyLocalLocked(ctx context.Context, localModelID string, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	tool := m.currentTool()
	if tool == nil || !tool.installed() {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "The localmodels tool is not installed on this Computer.",
		}
	}

	var snapshot wire.LocalModelsSnapshot
	var specs []DirectPiModelSpec
	preferredPiModel := ""
	if m.library != nil {
		if localModelID != "" {
			if err := m.library.EnsureLoadedByID(ctx, localModelID); err != nil {
				return wire.ModelSourceStatus{}, mapLocalLoadError(err)
			}
		}
		var fastOK bool
		specs, preferredPiModel, fastOK = m.library.FastLoadedSpecsForApply(ctx, localModelID)
		if !fastOK {
			snapshot = m.library.Refresh(ctx)
			if !snapshot.Available {
				return wire.ModelSourceStatus{}, unavailableSnapshotError(snapshot)
			}
			// Clear any missed-sync marker set by our own Refresh above before
			// snapshotting Specs() so unlock does not rewrite models.json twice.
			m.settingsSyncMissed.Store(false)
			specs = m.library.Specs()
		} else {
			m.settingsSyncMissed.Store(false)
		}
	} else {
		var readErr error
		snapshot, specs, readErr = m.readOneShotLocalStatusLocked(ctx)
		if readErr != nil {
			return wire.ModelSourceStatus{}, readErr
		}
		if localModelID != "" && !snapshotHasLoadedModel(snapshot, localModelID) {
			if err := m.loadLocalModelOneShotLocked(ctx, localModelID); err != nil {
				return wire.ModelSourceStatus{}, err
			}
			snapshot, specs, readErr = m.readOneShotLocalStatusLocked(ctx)
			if readErr != nil {
				return wire.ModelSourceStatus{}, readErr
			}
		}
	}

	if localModelID != "" && preferredPiModel == "" {
		for _, row := range snapshot.Models {
			if row.ID == localModelID && row.PiModel != "" {
				preferredPiModel = row.PiModel
				break
			}
		}
	}
	creds, _ := LoadByokCredentials(m.stateDir)
	if creds != nil {
		if piBaseURL, piAPI, _, targetErr := m.ensureByokTargetLocked(*creds); targetErr == nil {
			_, _, _ = SyncByokProviderOnly(m.stateDir, *creds, piBaseURL, piAPI)
		}
	}
	piDir, activePiModel, err := syncLocalPiProfileWithMode(m.stateDir, specs, preferredPiModel, false)
	if err != nil {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Could not update the local Pi model configuration.",
			Retryable: true,
		}
	}
	if activePiModel == "" && preferredPiModel != "" {
		activePiModel = preferredPiModel
	}
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "local",
		Runtime:      "pi",
		RuntimeModel: activePiModel,
		GatewayURL:   nil,
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	return wire.ModelSourceStatus{
		Mode:         "local",
		Runtime:      "pi",
		RuntimeModel: activePiModel,
		Byok:         ByokSummaryFrom(creds),
	}, nil
}

func snapshotHasLoadedModel(snapshot wire.LocalModelsSnapshot, modelID string) bool {
	for _, row := range snapshot.Models {
		if row.ID == modelID && row.State == "loaded" && row.Endpoint != nil && row.Endpoint.BaseURL != "" {
			return true
		}
	}
	return false
}

func (m *ModelSource) readOneShotLocalStatusLocked(ctx context.Context) (wire.LocalModelsSnapshot, []DirectPiModelSpec, error) {
	stdout, exitCode, err := m.runToolOnce(ctx, Action{Name: ActionRefresh})
	if err != nil || exitCode != 0 {
		return wire.LocalModelsSnapshot{}, nil, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Could not read local model library status on this Computer.",
			Retryable: true,
		}
	}
	snapshot, parsedSpecs, err := mapStatusWithSpecs(stdout, time.Now())
	if err != nil {
		return wire.LocalModelsSnapshot{}, nil, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Local model library status did not match its contract.",
			Retryable: true,
		}
	}
	return snapshot, specsFromSnapshot(m.stateDir, snapshot, parsedSpecs), nil
}

func (m *ModelSource) loadLocalModelOneShotLocked(ctx context.Context, modelID string) error {
	stdout, exitCode, err := m.runToolOnce(ctx, Action{Name: ActionLoad, Model: modelID})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &ModelSourceError{Code: "MODEL_SOURCE_TIMEOUT", Message: "Timed out loading the local model.", Retryable: true}
		}
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
	}
	doc := lastJSONDocument(stdout)
	if event, ok := parseEvent(doc); ok && event.Event == "error" {
		refusal := event.refusal()
		return &ModelSourceError{
			Code:      refusal.Code,
			Message:   sanitizeModelSourceMessage(refusal.Detail, "Could not load the local model on this Computer.", ""),
			Retryable: refusal.Code == "NETWORK_UNAVAILABLE" || refusal.Code == "ENGINE_START_FAILED",
		}
	}
	if exitCode != 0 {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
	}
	return nil
}

func (m *ModelSource) runToolOnce(ctx context.Context, action Action) ([]byte, int, error) {
	tool := m.currentTool()
	if tool == nil {
		return nil, -1, errors.New("localmodels tool is not configured")
	}
	dir := m.jobDirectory
	if dir == "" {
		dir = os.TempDir()
	}
	var limit int64 = maxEventLine
	if action.Name == ActionRefresh {
		limit = maxStatusOutputBytes
	}
	stdout, _, exitCode, err := tool.runBuffered(ctx, m.environment, dir, "model-source", limit, tool.arguments(action), nil)
	return stdout, exitCode, err
}

func mapLocalLoadError(err error) error {
	var loadErr *LocalModelLoadError
	if errors.As(err, &loadErr) {
		return &ModelSourceError{
			Code:      loadErr.Code,
			Message:   loadErr.Error(),
			Retryable: loadErr.Code == CodeLoadTimeout,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ModelSourceError{Code: "MODEL_SOURCE_TIMEOUT", Message: "Timed out loading the local model.", Retryable: true}
	}
	return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
}

func unavailableSnapshotError(snapshot wire.LocalModelsSnapshot) error {
	code := CodeToolFailed
	detail := "Could not read local models on this Computer."
	if snapshot.Reason != nil {
		if snapshot.Reason.Code != "" {
			code = snapshot.Reason.Code
		}
		if snapshot.Reason.Detail != "" {
			detail = snapshot.Reason.Detail
		}
	}
	return &ModelSourceError{Code: code, Message: detail, Retryable: code == CodeToolFailed}
}

// IsByokRuntimeModel reports whether id names a Daemon-managed BYOK model.
func IsByokRuntimeModel(id string) bool {
	return id == "localmodels-byok" ||
		strings.HasSuffix(id, "/localmodels-byok") ||
		strings.HasPrefix(id, "localmodels-byok/")
}

// IsLocalRuntimeModel reports whether id names a Daemon-managed local model.
func IsLocalRuntimeModel(id string) bool {
	return !IsByokRuntimeModel(id) &&
		(strings.HasPrefix(id, localPiProviderPrefix) ||
			strings.HasPrefix(id, "localmodels/") ||
			strings.HasPrefix(id, "localmodels-library/"))
}

func isByokRuntimeModel(id string) bool  { return IsByokRuntimeModel(id) }
func isLocalRuntimeModel(id string) bool { return IsLocalRuntimeModel(id) }

// agentRuntimeModel picks the model the Computer's Agents run after a switch:
// the target model when the Runtime's catalog offers it, else a mode-compatible
// default or catalog entry. In local mode only localmodels-lib-*, localmodels/,
// and localmodels-library/ models are eligible; if none exist, an empty model ID
// is returned so TeamHub refuses rather than routing Agents to a cloud model.
// When explicitLocalTarget is true, local mode refuses to fall back to another
// local model if the requested target is missing from a discovered catalog. In
// subscription mode stale localmodels-byok entries are excluded. A non-local
// Runtime without a catalog runs the target model, or its host default under
// the id Agent Service and TeamHub use for it. The effort is the model's
// default, else its first allowed one, because a model that offers efforts
// needs one.
func agentRuntimeModel(mode, runtime, target string, catalog []RuntimeModelOption, explicitLocalTarget bool) (string, string) {
	if mode == "local" {
		if !isLocalRuntimeModel(target) {
			target = ""
		}
		if explicitLocalTarget {
			if target == "" {
				return "", ""
			}
			if catalog == nil {
				return target, ""
			}
			index := slices.IndexFunc(catalog, func(model RuntimeModelOption) bool {
				return isLocalRuntimeModel(model.ID) && model.ID == target
			})
			if index < 0 {
				return "", ""
			}
			model := catalog[index]
			return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
		}
		localCandidates := make([]RuntimeModelOption, 0, len(catalog))
		for _, model := range catalog {
			if isLocalRuntimeModel(model.ID) {
				localCandidates = append(localCandidates, model)
			}
		}
		if len(localCandidates) == 0 {
			if target != "" {
				return target, ""
			}
			return "", ""
		}
		index := slices.IndexFunc(localCandidates, func(model RuntimeModelOption) bool { return target != "" && model.ID == target })
		if index < 0 {
			index = slices.IndexFunc(localCandidates, func(model RuntimeModelOption) bool { return model.IsDefault })
		}
		if index < 0 {
			index = 0
		}
		model := localCandidates[index]
		return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
	}
	avoidByok := mode == "subscription"
	if avoidByok && isByokRuntimeModel(target) {
		target = ""
	}
	candidates := catalog
	if avoidByok && len(catalog) > 0 {
		filtered := make([]RuntimeModelOption, 0, len(catalog))
		for _, model := range catalog {
			if !isByokRuntimeModel(model.ID) {
				filtered = append(filtered, model)
			}
		}
		candidates = filtered
	}
	if len(candidates) == 0 {
		if target != "" {
			return target, ""
		}
		return runtime + "-default", ""
	}
	index := slices.IndexFunc(candidates, func(model RuntimeModelOption) bool { return target != "" && model.ID == target })
	if index < 0 {
		index = max(0, slices.IndexFunc(candidates, func(model RuntimeModelOption) bool { return model.IsDefault }))
	}
	model := candidates[index]
	if mode == "byok" && isByokRuntimeModel(model.ID) &&
		strings.TrimSpace(model.DefaultReasoningEffort) == "" &&
		slices.Contains(model.AllowedReasoningEffort, "none") {
		return model.ID, "none"
	}
	return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
}

func (m *ModelSource) readExecutableRuntimePaths() map[string]string {
	if m.stateDir == "" {
		return nil
	}
	overlay := ReadOverlay(m.stateDir)
	if overlay == nil || len(overlay.RuntimePaths) == 0 {
		return nil
	}
	paths := make(map[string]string, len(overlay.RuntimePaths))
	for rt, exe := range overlay.RuntimePaths {
		if slices.Contains(managedRuntimeNames, rt) && isExecutableFile(exe) {
			paths[rt] = exe
		}
	}
	return paths
}

func mergePersistedRuntimePaths(stateDir string, previous, incoming map[string]string) map[string]string {
	harnessRoot := HarnessRoot(stateDir)
	shouldPersist := func(rt, raw string) string {
		if rt == "pi" {
			// Pi is always discovered from Linger's bundled or harness .runtime
			// paths; never persist external Pi paths into model-source.json.
			return ""
		}
		trimmed := strings.TrimSpace(raw)
		if !isExecutableFile(trimmed) {
			return ""
		}
		cleaned := filepath.Clean(trimmed)
		if harnessRoot != "" && pathWithin(harnessRoot, cleaned) {
			return ""
		}
		return cleaned
	}

	merged := make(map[string]string, len(managedRuntimeNames))
	for _, rt := range managedRuntimeNames {
		if rawIncoming, present := incoming[rt]; present && isExecutableFile(strings.TrimSpace(rawIncoming)) {
			if chosen := shouldPersist(rt, rawIncoming); chosen != "" {
				merged[rt] = chosen
			}
			continue
		}
		if chosen := shouldPersist(rt, previous[rt]); chosen != "" {
			merged[rt] = chosen
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// lastJSONDocument extracts the final JSON object from stdout, tolerating
// preceding JSONL progress events, pretty-printed multi-line JSON objects, and
// non-JSON prefix lines emitted before the terminal document.
func lastJSONDocument(stdout []byte) []byte {
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return nil
	}
	var last []byte
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if err == nil {
			candidate := bytes.TrimSpace(raw)
			if len(candidate) > 0 && candidate[0] == '{' {
				last = candidate
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return last
		}
		offset := int(dec.InputOffset())
		if offset >= len(trimmed) {
			return last
		}
		next := bytes.IndexByte(trimmed[offset:], '{')
		if next < 0 {
			return last
		}
		if next == 0 {
			offset++
			if offset >= len(trimmed) {
				return last
			}
			next = bytes.IndexByte(trimmed[offset:], '{')
			if next < 0 {
				return last
			}
		}
		trimmed = trimmed[offset+next:]
		dec = json.NewDecoder(bytes.NewReader(trimmed))
	}
}

const (
	maxModelSourceMessageRunes = 500
	// Match TeamHub's safeComputerMessage byte limit so multi-byte upstream
	// errors are trimmed on a rune boundary instead of discarded wholesale.
	maxModelSourceMessageBytes = 1024
)

var modelSourceURLQueryPattern = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s?#"'\)\]}]+)\?[^\s"'<>)\]}]*`)

// sanitizeModelSourceMessage removes the submitted BYOK secret, URL query
// strings, and recognizable credentials before an error message is logged or
// leaves the Computer.
func sanitizeModelSourceMessage(raw, fallback, secret string) string {
	scrubbed := strings.TrimSpace(raw)
	if scrubbed == "" {
		return fallback
	}
	scrubbed = redactSecret(scrubbed, secret)
	scrubbed = modelSourceURLQueryPattern.ReplaceAllString(scrubbed, "${1}?[REDACTED]")
	scrubbed = redact.Text(scrubbed)
	cleaned := strings.Join(strings.Fields(scrubbed), " ")
	if cleaned == "" {
		return fallback
	}
	clipped := strings.TrimSpace(clipUTF8Bytes(clip(cleaned, maxModelSourceMessageRunes), maxModelSourceMessageBytes))
	if clipped == "" {
		return fallback
	}
	return clipped
}

func clipUTF8Bytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := 0
	for i := range text {
		if i > limit {
			break
		}
		cut = i
	}
	return text[:cut]
}

func redactSecret(text, secret string) string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" || text == "" {
		return text
	}
	if secret != trimmed {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return strings.ReplaceAll(text, trimmed, "[REDACTED]")
}
