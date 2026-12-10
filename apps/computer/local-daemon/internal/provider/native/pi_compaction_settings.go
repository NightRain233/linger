package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// piDefaultKeepRecentTokens matches Pi's built-in compaction.keepRecentTokens
	// ceiling for <=60K context windows.
	piDefaultKeepRecentTokens = 20000
	// piLargeMaxCompactionKeepRecentTokens caps dynamic keepRecentTokens for
	// large (>60K) context windows.
	piLargeMaxCompactionKeepRecentTokens = 65536
	// piLargeKeepRecentMinContext is the context window threshold above which
	// keepRecentTokens scales up dynamically to min(contextWindow/3, 65536).
	piLargeKeepRecentMinContext = 60000
	// piMinCompactionReserveTokens prevents overly aggressive compaction at small context windows.
	piMinCompactionReserveTokens = 6144
	// piMaxCompactionReserveTokens is the baseline compaction.reserveTokens floor
	// for large context windows when maxTokens is smaller or unknown.
	piMaxCompactionReserveTokens = 16384
	// piMinCompactionKeepRecentTokens preserves recent conversational turns at small windows.
	piMinCompactionKeepRecentTokens = 1024
	// piMaxSafeJSInt is Number.MAX_SAFE_INTEGER in JavaScript.
	piMaxSafeJSInt = 9007199254740991
	// piSettingsLockRetries and piSettingsLockRetryGap bound lock contention (~500ms)
	// against Pi's FileSettingsStorage proper-lockfile directory lock (<settingsPath>.lock).
	piSettingsLockRetries  = 25
	piSettingsLockRetryGap = 20 * time.Millisecond
	// piSettingsLockStaleAge matches proper-lockfile's 10s stale directory lock threshold.
	piSettingsLockStaleAge = 10 * time.Second
)

// ErrUnmanagedPiAgentDir reports a refusal to write outside Linger-managed Pi
// agent directories (pi-home/.pi/agent and legacy gateway-home/byok-home).
var ErrUnmanagedPiAgentDir = errors.New("Pi agent directory is not Linger-managed")

var piSettingsSyncMu sync.Mutex

func piAutoCompactionMaxTokens(contextWindow int) int {
	if contextWindow <= 0 {
		return 0
	}
	capTokens := 32768
	if contextWindow >= 196608 {
		capTokens = 65536
	}
	tokens := max(contextWindow/4, 8192)
	if tokens > capTokens {
		tokens = capTokens
	}
	if half := contextWindow / 2; tokens > half {
		tokens = max(half, 1)
	}
	return tokens
}

// PiCompactionThresholds computes dynamic Pi compaction.reserveTokens and
// compaction.keepRecentTokens thresholds for a model context window size,
// inferring default auto maxTokens for that context window.
func PiCompactionThresholds(contextWindow int) (reserveTokens, keepRecentTokens int) {
	return PiCompactionThresholdsWithMaxTokens(contextWindow, piAutoCompactionMaxTokens(contextWindow))
}

// PiCompactionThresholdsWithMaxTokens computes dynamic Pi compaction
// reserveTokens and keepRecentTokens for a model context window and output
// maxTokens cap. reserveTokens scales to max(16384, maxTokens) capped cleanly
// at contextWindow/4 (while preserving small-window floors); keepRecentTokens
// stays compact (<=20000) for <=60K contexts and scales to
// min(contextWindow/3, 65536) for larger contexts.
func PiCompactionThresholdsWithMaxTokens(contextWindow, maxTokens int) (reserveTokens, keepRecentTokens int) {
	if contextWindow <= 0 {
		return 0, 0
	}
	quarter := contextWindow / 4
	reserveCap := max(piMaxCompactionReserveTokens, maxTokens)
	if quarter >= piMaxCompactionReserveTokens {
		reserveCap = min(reserveCap, quarter)
	} else {
		reserveCap = piMaxCompactionReserveTokens
	}
	reserveTokens = min(max(quarter, piMinCompactionReserveTokens), reserveCap)
	if half := contextWindow / 2; reserveTokens > half {
		reserveTokens = half
	}
	keepCap := min(contextWindow/3, piLargeMaxCompactionKeepRecentTokens)
	if contextWindow <= piLargeKeepRecentMinContext {
		keepRecentTokens = min(max(contextWindow/8, piMinCompactionKeepRecentTokens), min(keepCap, piDefaultKeepRecentTokens))
	} else {
		keepRecentTokens = max(keepCap, piMinCompactionKeepRecentTokens)
	}
	if maxKeep := max(0, contextWindow-reserveTokens) / 2; keepRecentTokens > maxKeep {
		keepRecentTokens = maxKeep
	}
	return reserveTokens, keepRecentTokens
}

func piReadModelMaxTokens(agentDir string) map[string]int {
	file, err := os.Open(filepath.Join(agentDir, "models.json"))
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, piModelsConfigReadBudget+1))
	if err != nil || len(raw) > piModelsConfigReadBudget {
		return nil
	}
	var doc struct {
		Providers map[string]struct {
			Models []struct {
				ID        string `json:"id"`
				MaxTokens int    `json:"maxTokens"`
			} `json:"models"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	result := make(map[string]int)
	for providerID, entry := range doc.Providers {
		p := strings.TrimSpace(providerID)
		if p == "" {
			continue
		}
		for _, m := range entry.Models {
			id := strings.TrimSpace(m.ID)
			if id != "" && m.MaxTokens > 0 {
				result[p+"/"+id] = m.MaxTokens
			}
		}
	}
	return result
}

func piCompactionThresholdsForModel(contextWindow int, maxTokensByModel map[string]int, modelID string) (int, int) {
	if maxTokens, ok := maxTokensByModel[modelID]; ok && maxTokens > 0 {
		return PiCompactionThresholdsWithMaxTokens(contextWindow, maxTokens)
	}
	return PiCompactionThresholds(contextWindow)
}

type piCompactionOverride struct {
	reserveTokens    *int
	keepRecentTokens *int
}

type piCompactionSettings struct {
	enabled          *bool
	reserveTokens    *int
	keepRecentTokens *int
	modelOverrides   map[string]piCompactionOverride
}

// piEnvValue reads name from a KEY=VALUE slice, preferring an exact key match
// and falling back to a case-insensitive match for Windows environments.
func piEnvValue(env []string, name string) string {
	var fallback string
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if key == name {
			return value
		}
		if strings.EqualFold(key, name) {
			fallback = value
		}
	}
	return fallback
}

// piAgentDirFromEnv resolves Pi's managed configuration directory from
// PI_CODING_AGENT_DIR without falling back to the user's personal ~/.pi/agent.
func piAgentDirFromEnv(env []string) string {
	dir := strings.TrimSpace(piEnvValue(env, "PI_CODING_AGENT_DIR"))
	if dir == "" {
		return ""
	}
	home := piEnvValue(env, "HOME")
	if home == "" {
		home = piEnvValue(env, "USERPROFILE")
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if dir == "~" {
		return home
	}
	if strings.HasPrefix(dir, "~/") || strings.HasPrefix(dir, `~\`) {
		if home != "" {
			return filepath.Join(home, dir[2:])
		}
		return dir
	}
	return dir
}

// IsManagedPiAgentDir reports whether agentDir points strictly to a
// Linger-managed Pi agent directory (<managed-root>/(pi-home|gateway-home|byok-home)/.pi/agent)
// rather than a user's personal ~/.pi/agent directory.
func IsManagedPiAgentDir(agentDir string, stateDirs ...string) bool {
	trimmed := strings.TrimSpace(agentDir)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return false
	}
	allowedRoots := piManagedAllowedRoots(stateDirs)
	if len(allowedRoots) == 0 {
		return false
	}
	clean := filepath.Clean(trimmed)
	if !piHasManagedAgentLayout(clean, allowedRoots) {
		return false
	}
	canonical, err := piCanonicalPath(clean)
	if err != nil {
		return false
	}
	return piHasManagedAgentLayout(canonical, allowedRoots)
}

func piPathKey(path string) string {
	clean := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func piPathSegmentEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func piManagedAllowedRoots(stateDirs []string) map[string]struct{} {
	roots := make(map[string]struct{}, len(stateDirs)*4)
	addRoot := func(dir string) {
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		clean := filepath.Clean(dir)
		roots[piPathKey(clean)] = struct{}{}
		if canonical, err := piCanonicalPath(clean); err == nil {
			roots[piPathKey(canonical)] = struct{}{}
		}
	}
	for _, stateDir := range stateDirs {
		trimmed := strings.TrimSpace(stateDir)
		if trimmed == "" || !filepath.IsAbs(trimmed) {
			continue
		}
		cleanState := filepath.Clean(trimmed)
		addRoot(cleanState)
		if piPathSegmentEqual(filepath.Base(cleanState), "state") {
			addRoot(filepath.Join(filepath.Dir(cleanState), "tools"))
		}
	}
	return roots
}

func piHasManagedAgentLayout(dir string, allowedRoots map[string]struct{}) bool {
	if dir == "" || !filepath.IsAbs(dir) || len(allowedRoots) == 0 {
		return false
	}
	if !piPathSegmentEqual(filepath.Base(dir), "agent") {
		return false
	}
	piDir := filepath.Dir(dir)
	if !piPathSegmentEqual(filepath.Base(piDir), ".pi") {
		return false
	}
	profileDir := filepath.Dir(piDir)
	profileBase := filepath.Base(profileDir)
	if !piPathSegmentEqual(profileBase, "pi-home") &&
		!piPathSegmentEqual(profileBase, "gateway-home") &&
		!piPathSegmentEqual(profileBase, "byok-home") {
		return false
	}
	parentDir := filepath.Dir(profileDir)
	_, ok := allowedRoots[piPathKey(parentDir)]
	return ok
}

func piCanonicalPath(path string) (string, error) {
	clean := filepath.Clean(path)
	if canonical, err := filepath.EvalSymlinks(clean); err == nil {
		return canonical, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var suffix []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if canonical, err := filepath.EvalSymlinks(cur); err == nil {
			parts := []string{canonical}
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Join(parts...), nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
}

// SyncPiCompactionModelOverride ensures a single "<provider>/<modelId>" entry
// under compaction.modelOverrides in a Linger-managed <agentDir>/settings.json
// matches PiCompactionThresholds(contextWindow).
func SyncPiCompactionModelOverride(agentDir, modelID string, contextWindow int, stateDirs ...string) error {
	trimmed := strings.TrimSpace(modelID)
	if !piValidOverrideModelKey(trimmed) || contextWindow <= 0 {
		return nil
	}
	return SyncPiCompactionModelOverrides(agentDir, map[string]int{trimmed: contextWindow}, stateDirs...)
}

// SyncPiCompactionModelOverrides atomically merges compaction.modelOverrides
// entries computed by PiCompactionThresholds into a Linger-managed
// <agentDir>/settings.json, preserving all existing settings and file mode 0600.
// It refuses to write to personal ~/.pi/agent or any non-managed directory.
func SyncPiCompactionModelOverrides(agentDir string, modelContextWindows map[string]int, stateDirs ...string) error {
	if !IsManagedPiAgentDir(agentDir, stateDirs...) {
		return fmt.Errorf("%w: %s", ErrUnmanagedPiAgentDir, agentDir)
	}
	updates := make(map[string]int)
	for modelID, contextWindow := range modelContextWindows {
		trimmed := strings.TrimSpace(modelID)
		if !piValidOverrideModelKey(trimmed) || contextWindow <= 0 {
			continue
		}
		updates[trimmed] = contextWindow
	}
	if len(updates) == 0 {
		return nil
	}

	cleanAgentDir := filepath.Clean(agentDir)
	settingsPath := filepath.Join(cleanAgentDir, "settings.json")
	maxTokensByModel := piReadModelMaxTokens(cleanAgentDir)
	if piSettingsOverridesUpToDate(settingsPath, updates, maxTokensByModel) {
		return nil
	}

	piSettingsSyncMu.Lock()
	defer piSettingsSyncMu.Unlock()

	if err := os.MkdirAll(cleanAgentDir, 0o700); err != nil {
		return err
	}
	if !IsManagedPiAgentDir(agentDir, stateDirs...) {
		return fmt.Errorf("%w: %s", ErrUnmanagedPiAgentDir, agentDir)
	}

	unlock, err := acquirePiSettingsLock(settingsPath)
	if err != nil {
		return err
	}
	defer unlock()

	info, err := os.Lstat(settingsPath)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: settings.json is a symlink", ErrUnmanagedPiAgentDir)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	root, err := piReadSettingsMapForMerge(settingsPath)
	if err != nil {
		return err
	}
	compaction, err := piEnsureNestedObject(root, "compaction")
	if err != nil {
		return err
	}
	overrides, err := piEnsureNestedObject(compaction, "modelOverrides")
	if err != nil {
		return err
	}

	changed := false
	keys := make([]string, 0, len(updates))
	for modelID := range updates {
		keys = append(keys, modelID)
	}
	sort.Strings(keys)
	for _, modelID := range keys {
		reserveTokens, keepRecentTokens := piCompactionThresholdsForModel(updates[modelID], maxTokensByModel, modelID)
		entry, err := piEnsureNestedObject(overrides, modelID)
		if err != nil {
			return err
		}
		if !piJSONIntEquals(entry["reserveTokens"], reserveTokens) {
			entry["reserveTokens"] = reserveTokens
			changed = true
		}
		if !piJSONIntEquals(entry["keepRecentTokens"], keepRecentTokens) {
			entry["keepRecentTokens"] = keepRecentTokens
			changed = true
		}
	}

	needsModeFix := info == nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600)
	if !changed && !needsModeFix {
		return nil
	}

	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return piWritePrivate(settingsPath, encoded)
}

func piSettingsOverridesUpToDate(settingsPath string, updates map[string]int, maxTokensByModel map[string]int) bool {
	info, err := os.Lstat(settingsPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return false
	}
	root, err := piReadSettingsMapForMerge(settingsPath)
	if err != nil {
		return false
	}
	compaction, ok := root["compaction"].(map[string]any)
	if !ok {
		return false
	}
	overrides, ok := compaction["modelOverrides"].(map[string]any)
	if !ok {
		return false
	}
	for modelID, contextWindow := range updates {
		reserveTokens, keepRecentTokens := piCompactionThresholdsForModel(contextWindow, maxTokensByModel, modelID)
		entry, ok := overrides[modelID].(map[string]any)
		if !ok {
			return false
		}
		if !piJSONIntEquals(entry["reserveTokens"], reserveTokens) || !piJSONIntEquals(entry["keepRecentTokens"], keepRecentTokens) {
			return false
		}
	}
	return true
}

// acquirePiSettingsLock coordinates settings.json writes with Pi's
// proper-lockfile directory lock (<settingsPath>.lock).
func acquirePiSettingsLock(settingsPath string) (func(), error) {
	lockPath := settingsPath + ".lock"
	staleCleanups := 0
	for attempt := 0; ; {
		err := os.Mkdir(lockPath, 0o700)
		if err == nil {
			return func() {
				_ = os.Remove(lockPath)
			}, nil
		}
		if !errors.Is(err, fs.ErrExist) && !os.IsExist(err) {
			return nil, err
		}
		if info, statErr := os.Lstat(lockPath); statErr == nil && info.IsDir() && time.Since(info.ModTime()) > piSettingsLockStaleAge {
			if removeErr := os.Remove(lockPath); (removeErr == nil || errors.Is(removeErr, fs.ErrNotExist)) && staleCleanups < piSettingsLockRetries {
				staleCleanups++
				continue
			}
		}
		if attempt >= piSettingsLockRetries {
			return nil, fmt.Errorf("acquire Pi settings lock %s: %w", lockPath, err)
		}
		attempt++
		time.Sleep(piSettingsLockRetryGap)
	}
}

func piValidOverrideModelKey(modelID string) bool {
	provider, id, ok := strings.Cut(modelID, "/")
	return ok && strings.TrimSpace(provider) != "" && strings.TrimSpace(id) != ""
}

func piReadSettingsMapForMerge(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("parse Pi settings.json: %w", err)
	}
	if root == nil {
		return nil, errors.New("parse Pi settings.json: root must be a JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse Pi settings.json: trailing content")
	}
	return root, nil
}

func piEnsureNestedObject(parent map[string]any, key string) (map[string]any, error) {
	existing, ok := parent[key]
	if !ok || existing == nil {
		nested := map[string]any{}
		parent[key] = nested
		return nested, nil
	}
	nested, ok := existing.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Pi settings.json field %q must be a JSON object", key)
	}
	return nested, nil
}

func piJSONIntEquals(value any, want int) bool {
	switch typed := value.(type) {
	case int:
		return typed == want
	case int64:
		return typed == int64(want)
	case json.Number:
		raw, err := json.Marshal(typed)
		if err != nil {
			return false
		}
		got, ok := piParseNonNegativeInt(raw)
		return ok && got == want
	case float64:
		return math.Trunc(typed) == typed && typed >= 0 && int(typed) == want
	default:
		return false
	}
}

// piLoadCompactionSettings snapshots Pi's global compaction settings from
// <agentDir>/settings.json once at process launch, matching Pi's startup load.
// Managed Pi always starts with --no-approve (PiRPCResourceArgs), so Pi runs
// with projectTrusted=false and ignores project <cwd>/.pi/settings.json.
func piLoadCompactionSettings(agentDir string) piCompactionSettings {
	if agentDir == "" {
		return piCompactionSettings{}
	}
	return piReadCompactionSettings(filepath.Join(agentDir, "settings.json"))
}

type piEffectiveCompactionThresholds struct {
	enabled          bool
	reserveTokens    int
	keepRecentTokens int
}

// piResolveCompactionThresholds computes Pi's effective compaction thresholds
// for modelID using Pi's SettingsManager precedence:
// modelOverrides[modelID] -> compaction -> defaults (enabled: true,
// reserveTokens: 16384, keepRecentTokens: 20000).
func piResolveCompactionThresholds(settings piCompactionSettings, modelID string) piEffectiveCompactionThresholds {
	resolved := piEffectiveCompactionThresholds{
		enabled:          true,
		reserveTokens:    piMaxCompactionReserveTokens,
		keepRecentTokens: piDefaultKeepRecentTokens,
	}
	if settings.enabled != nil {
		resolved.enabled = *settings.enabled
	}
	if settings.reserveTokens != nil {
		resolved.reserveTokens = *settings.reserveTokens
	}
	if settings.keepRecentTokens != nil {
		resolved.keepRecentTokens = *settings.keepRecentTokens
	}
	if modelID != "" {
		if override, ok := settings.modelOverrides[modelID]; ok {
			if override.reserveTokens != nil {
				resolved.reserveTokens = *override.reserveTokens
			}
			if override.keepRecentTokens != nil {
				resolved.keepRecentTokens = *override.keepRecentTokens
			}
		}
	}
	return resolved
}

// piResolveKeepRecentTokens computes Pi's effective compaction.keepRecentTokens
// from snapshotted startup settings, applying modelOverrides[modelID] ->
// compaction.keepRecentTokens -> default 20000.
func piResolveKeepRecentTokens(settings piCompactionSettings, modelID string) int {
	return piResolveCompactionThresholds(settings, modelID).keepRecentTokens
}

func piReadCompactionSettings(path string) piCompactionSettings {
	data, err := os.ReadFile(path)
	if err != nil {
		return piCompactionSettings{}
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return piCompactionSettings{}
	}
	rawCompaction, ok := root["compaction"]
	if !ok {
		return piCompactionSettings{}
	}
	var compaction map[string]json.RawMessage
	if err := json.Unmarshal(rawCompaction, &compaction); err != nil || compaction == nil {
		return piCompactionSettings{}
	}
	var result piCompactionSettings
	if rawEnabled, ok := compaction["enabled"]; ok {
		var enabled bool
		if err := json.Unmarshal(rawEnabled, &enabled); err == nil {
			result.enabled = &enabled
		}
	}
	if rawReserve, ok := compaction["reserveTokens"]; ok {
		if value, valid := piParseNonNegativeInt(rawReserve); valid {
			result.reserveTokens = &value
		}
	}
	if rawKeep, ok := compaction["keepRecentTokens"]; ok {
		if value, valid := piParseNonNegativeInt(rawKeep); valid {
			result.keepRecentTokens = &value
		}
	}
	if rawOverrides, ok := compaction["modelOverrides"]; ok {
		var overrides map[string]json.RawMessage
		if err := json.Unmarshal(rawOverrides, &overrides); err == nil && overrides != nil {
			result.modelOverrides = make(map[string]piCompactionOverride, len(overrides))
			for modelKey, rawEntry := range overrides {
				var entry map[string]json.RawMessage
				if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
					continue
				}
				var parsed piCompactionOverride
				if rawReserve, ok := entry["reserveTokens"]; ok {
					if value, valid := piParseNonNegativeInt(rawReserve); valid {
						parsed.reserveTokens = &value
					}
				}
				if rawKeep, ok := entry["keepRecentTokens"]; ok {
					if value, valid := piParseNonNegativeInt(rawKeep); valid {
						parsed.keepRecentTokens = &value
					}
				}
				if parsed.reserveTokens != nil || parsed.keepRecentTokens != nil {
					result.modelOverrides[modelKey] = parsed
				}
			}
		}
	}
	return result
}

func piParseNonNegativeInt(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	switch trimmed[0] {
	case '"', '{', '[', 'n', 't', 'f':
		return 0, false
	}
	var value float64
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return 0, false
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || math.Trunc(value) != value || value > piMaxSafeJSInt || value > float64(math.MaxInt) {
		return 0, false
	}
	return int(value), true
}
