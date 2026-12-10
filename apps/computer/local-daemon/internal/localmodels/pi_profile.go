package localmodels

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	byokPiProviderID       = "localmodels-byok"
	localPiProviderPrefix  = "localmodels-lib-"
	legacyLocalPiPrefix    = "localmodels-library/"
	defaultDirectAPIKey    = "localmodels-direct"
	defaultLocalContext            = uint64(65536)
	minByokReasoningDefaultContext = uint64(65536)
	defaultPiMaxTokens             = uint64(8192)
	unknownCtxPiMaxTokens          = uint64(16384)
	maxAutoPiMaxTokens             = uint64(32768)
	largeCtxPiMaxTokens            = uint64(65536)
	largeCtxPiMaxTokensMin         = uint64(196608)
	legacyMinPiMaxTokens           = uint64(4096)
	maxPiModelsFileBytes   = 512 * 1024
	maxLocalAPIKeyBytes    = 64 << 10
	piFileLockRetries      = 40
	piFileLockRetryGap     = 25 * time.Millisecond
	piFileLockStaleAge     = 30 * time.Second
	windowsRenameRetryWait = 25 * time.Millisecond
)

// NormalizeLocalPiModel strips the legacy Bifrost "localmodels-library/" prefix
// so Agents created before direct-Pi routing match localmodels-lib-<slug>/<served>.
func NormalizeLocalPiModel(piModel string) string {
	trimmed := strings.TrimSpace(piModel)
	if rest, ok := strings.CutPrefix(trimmed, legacyLocalPiPrefix); ok && strings.HasPrefix(rest, localPiProviderPrefix) {
		return rest
	}
	return trimmed
}

func sameLocalPiModel(a, b string) bool {
	na := NormalizeLocalPiModel(a)
	nb := NormalizeLocalPiModel(b)
	return na != "" && na == nb
}

var (
	piThinkingLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	// piProfileMu serializes read-modify-write updates to the unified managed
	// Pi models.json and settings.json shared by local models and BYOK.
	piProfileMu sync.Mutex
)

// DirectPiModelSpec carries the local inference server metadata localmodels
// emits so the Daemon can maintain pi-home/.pi/agent/models.json without
// Bifrost or localmodels mutating Pi profiles.
type DirectPiModelSpec struct {
	Provider        string   `json:"provider"`
	Model           string   `json:"model"`
	PiModel         string   `json:"pi_model"`
	Name            string   `json:"name"`
	API             string   `json:"api"`
	BaseURL         string   `json:"base_url"`
	ContextTokens   uint64   `json:"context_tokens"`
	Vision          bool     `json:"vision"`
	Efforts         []string `json:"efforts"`
	DefaultEffort   string   `json:"default_effort"`
	APIKeyFile      string   `json:"api_key_file"`
	ThinkingControl string   `json:"thinking_control,omitempty"`
	Engine          string   `json:"engine,omitempty"`
}

// ManagedPiDir returns the unified isolated Pi agent configuration directory
// that holds both loaded local model providers and the saved BYOK provider.
func ManagedPiDir(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(stateDir), "pi-home", ".pi", "agent")
}

// escapePiConfigLiteral prevents Pi's config-value resolver from executing a
// leading "!" as a shell command or interpolating "$VAR" environment references.
func escapePiConfigLiteral(raw string) string {
	escaped := strings.ReplaceAll(raw, "$", "$$")
	if strings.HasPrefix(escaped, "!") {
		escaped = "$" + escaped
	}
	return escaped
}

type piModelsFile struct {
	Providers map[string]piProviderEntry `json:"providers"`
}

type piProviderEntry struct {
	BaseURL string            `json:"baseUrl"`
	API     string            `json:"api"`
	APIKey  string            `json:"apiKey"`
	Headers map[string]string `json:"headers,omitempty"`
	Models  []piModelEntry    `json:"models"`
}

type piModelEntry struct {
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Reasoning        bool               `json:"reasoning"`
	ThinkingLevelMap map[string]*string `json:"thinkingLevelMap,omitempty"`
	Input            []string           `json:"input"`
	ContextWindow    uint64             `json:"contextWindow"`
	MaxTokens        uint64             `json:"maxTokens"`
	Cost             piModelCost        `json:"cost"`
	Compat           *piModelCompat     `json:"compat,omitempty"`
}

type piModelCompat struct {
	SupportsDeveloperRole   *bool  `json:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool  `json:"supportsReasoningEffort,omitempty"`
	ThinkingFormat          string `json:"thinkingFormat,omitempty"`
}

// piModelCompatForEndpointWithThinking returns Pi's model-level compat override
// for an endpoint. Pi's openai-completions adapter defaults
// supportsDeveloperRole to true for unrecognized hosts, causing third-party
// OpenAI-compatible providers and local inference servers to reject reasoning
// models with HTTP 400 when Pi sends role "developer". Official OpenAI and
// OpenRouter keep Pi's built-in detection; non-openai-completions APIs omit
// compat. When thinkingControl indicates a llama.cpp enable_thinking template,
// compat also enables Pi's qwen-chat-template thinkingFormat so --thinking off
// disables thinking via chat_template_kwargs.
func piModelCompatForEndpointWithThinking(piAPI, baseURL, thinkingControl string) *piModelCompat {
	if piAPI != "openai-completions" {
		return nil
	}
	var compat piModelCompat
	hasOverride := false
	if !piHostUsesBuiltinDeveloperRoleCompat(baseURL) {
		supportsDeveloperRole := false
		compat.SupportsDeveloperRole = &supportsDeveloperRole
		hasOverride = true
	}
	if normalizePiThinkingControl(thinkingControl) == piThinkingControlQwenChatTemplate {
		supportsReasoningEffort := false
		compat.SupportsReasoningEffort = &supportsReasoningEffort
		compat.ThinkingFormat = "qwen-chat-template"
		hasOverride = true
	}
	if !hasOverride {
		return nil
	}
	return &compat
}

func piHostUsesBuiltinDeveloperRoleCompat(rawBaseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil {
		return false
	}
	host := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
	return host == "api.openai.com" || host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

func sameOptionalBool(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func samePiModelCompat(a, b *piModelCompat) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameOptionalBool(a.SupportsDeveloperRole, b.SupportsDeveloperRole) &&
		sameOptionalBool(a.SupportsReasoningEffort, b.SupportsReasoningEffort) &&
		a.ThinkingFormat == b.ThinkingFormat
}

type piModelCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

type piSettingsFile struct {
	DefaultProvider      string            `json:"defaultProvider,omitempty"`
	DefaultModel         string            `json:"defaultModel,omitempty"`
	DefaultThinkingLevel string            `json:"defaultThinkingLevel,omitempty"`
	ModelThinkingLevels  map[string]string `json:"modelThinkingLevels,omitempty"`
}

var preferredDefaultReasoningEfforts = []string{"medium", "low", "high"}

func normalizedLocalEfforts(efforts []string) []string {
	normalized := make([]string, 0, len(efforts))
	for _, raw := range efforts {
		effort := strings.ToLower(strings.TrimSpace(raw))
		if effort == "off" {
			effort = "none"
		}
		if effort == "" || slices.Contains(normalized, effort) {
			continue
		}
		normalized = append(normalized, effort)
	}
	return normalized
}

// ResolveLocalDefaultEffort picks a supported default reasoning effort from
// allowed, preferring an allowed explicit preferred value, then medium -> low
// -> high -> first non-none level -> first allowed level.
func ResolveLocalDefaultEffort(allowed []string, preferred string) string {
	normalized := normalizedLocalEfforts(allowed)
	if len(normalized) == 0 {
		return ""
	}
	pref := strings.ToLower(strings.TrimSpace(preferred))
	if pref == "off" {
		pref = "none"
	}
	if pref != "" && slices.Contains(normalized, pref) {
		return pref
	}
	for _, candidate := range preferredDefaultReasoningEfforts {
		if slices.Contains(normalized, candidate) {
			return candidate
		}
	}
	for _, effort := range normalized {
		if effort != "none" {
			return effort
		}
	}
	return normalized[0]
}

// piDefaultThinkingLevel resolves Pi's settings.json thinking level token
// ("off", "minimal", "low", "medium", "high", "xhigh", "max") for a local
// model spec. Empty efforts mean a non-reasoning model and return "".
// "off" is returned only when efforts explicitly declares "none" (or "off").
func piDefaultThinkingLevel(efforts []string, preferred string) string {
	resolved := ResolveLocalDefaultEffort(efforts, preferred)
	if resolved == "none" {
		return "off"
	}
	return resolved
}

// ResolveLocalSpecThinkingLevel resolves a Run or model-call reasoning effort
// against a loaded local model's DirectPiModelSpec. Models without declared
// efforts leave the level empty; omitted efforts select the model's default
// effort, declared levels are preserved, and unsupported levels (including
// "off"/"none" when omitted from spec.Efforts) clamp via NormalizeReasoningEffort.
func ResolveLocalSpecThinkingLevel(spec DirectPiModelSpec, requested string) string {
	allowed := normalizedLocalEfforts(spec.Efforts)
	if len(allowed) == 0 {
		return ""
	}
	trimmed := strings.ToLower(strings.TrimSpace(requested))
	if trimmed == "off" {
		trimmed = "none"
	}
	defaultEffort := ResolveLocalDefaultEffort(allowed, spec.DefaultEffort)
	if trimmed == "" {
		return defaultEffort
	}
	if slices.Contains(allowed, trimmed) {
		return trimmed
	}
	return native.NormalizeReasoningEffort(trimmed, allowed, defaultEffort)
}

// SpecSupportsThinkingDisable reports whether a managed local Pi model allows
// "off" in its effort list and exposes an explicit llama.cpp thinking-off path
// ("reasoning_effort": "none" or Qwen chat-template enable_thinking=false) so
// native response_format json_schema calls can disable thinking cleanly without
// forcing Pi to clamp "off" back up to "low".
func SpecSupportsThinkingDisable(spec DirectPiModelSpec) bool {
	if !specAllowsThinkingLevel(spec.Efforts, "off") {
		return false
	}
	switch normalizePiThinkingControl(spec.ThinkingControl) {
	case piThinkingControlQwenChatTemplate, piThinkingControlReasoningEffortNone:
		return true
	default:
		return false
	}
}

// ByokDefaultReasoningEffort chooses the default reasoning effort for a BYOK
// model. Models that advertise multi-level reasoning efforts and have at least
// a 64K context window default to "low" (or the lowest non-none level when
// "low" is absent) so agent turns get reasoning without unnecessary overhead;
// unprobed endpoints and <64K constrained models stay on "none".
func ByokDefaultReasoningEffort(supported []string, contextWindow uint64) string {
	sanitized := sanitizeByokEfforts(supported)
	if len(sanitized) == 0 {
		return "none"
	}
	if len(sanitized) == 1 {
		return sanitized[0]
	}
	effectiveCtx := contextWindow
	if effectiveCtx == 0 {
		effectiveCtx = defaultByokContextWindow
	}
	hasNonNone := false
	for _, effort := range sanitized {
		if effort != "none" {
			hasNonNone = true
			break
		}
	}
	if !hasNonNone {
		return "none"
	}
	if effectiveCtx < minByokReasoningDefaultContext && slices.Contains(sanitized, "none") {
		return "none"
	}
	for _, preferred := range []string{"low", "medium", "high", "xhigh", "minimal", "max"} {
		if slices.Contains(sanitized, preferred) {
			return preferred
		}
	}
	return sanitized[0]
}

func byokPiDefaultThinkingLevel(creds ByokCredentials) string {
	resolved := ByokDefaultReasoningEffort(creds.SupportedEfforts, creds.ContextWindow)
	if resolved == "" || resolved == "none" {
		return "off"
	}
	return resolved
}

func autoPiMaxTokensCap(contextWindow uint64) uint64 {
	if contextWindow >= largeCtxPiMaxTokensMin {
		return largeCtxPiMaxTokens
	}
	return maxAutoPiMaxTokens
}

func piMaxTokens(contextWindow uint64) uint64 {
	if contextWindow == 0 {
		return unknownCtxPiMaxTokens
	}
	tokens := max(contextWindow/4, defaultPiMaxTokens)
	if capTokens := autoPiMaxTokensCap(contextWindow); tokens > capTokens {
		tokens = capTokens
	}
	if half := contextWindow / 2; tokens > half {
		tokens = max(half, 1)
	}
	return tokens
}

func legacyAutoPiMaxTokens(contextWindow uint64) uint64 {
	if contextWindow == 0 {
		return unknownCtxPiMaxTokens
	}
	quarter := contextWindow / 4
	if quarter < legacyMinPiMaxTokens {
		return legacyMinPiMaxTokens
	}
	if quarter > maxAutoPiMaxTokens {
		return maxAutoPiMaxTokens
	}
	return quarter
}

func byokPiMaxTokens(contextWindow uint64) uint64 {
	if contextWindow == 0 {
		return unknownCtxPiMaxTokens
	}
	tokens := max(contextWindow/4, legacyMinPiMaxTokens)
	if capTokens := autoPiMaxTokensCap(contextWindow); tokens > capTokens {
		tokens = capTokens
	}
	if half := max(contextWindow/2, 1); tokens > half {
		tokens = half
	}
	return tokens
}

func legacyByokPiMaxTokens(contextWindow uint64) uint64 {
	tokens := legacyAutoPiMaxTokens(contextWindow)
	if contextWindow > 0 {
		if half := max(contextWindow/2, 1); tokens > half {
			tokens = half
		}
	}
	return tokens
}

func isLegacyOrAutoLocalPiMaxTokens(contextWindow, maxTokens uint64) bool {
	if maxTokens == 0 {
		return true
	}
	if maxTokens == legacyMinPiMaxTokens && (contextWindow == 0 || contextWindow <= 32768) {
		return true
	}
	return maxTokens == legacyAutoPiMaxTokens(contextWindow) || maxTokens == piMaxTokens(contextWindow)
}

func clampManualPiMaxTokens(contextWindow, manual uint64) uint64 {
	if contextWindow == 0 {
		return manual
	}
	if limit := max(contextWindow/2, 1); manual > limit {
		return limit
	}
	return manual
}

func resolveManagedPiMaxTokens(contextWindow uint64, existing *piModelEntry) uint64 {
	if existing != nil && existing.MaxTokens > 0 && !isLegacyOrAutoLocalPiMaxTokens(existing.ContextWindow, existing.MaxTokens) {
		return clampManualPiMaxTokens(contextWindow, existing.MaxTokens)
	}
	return piMaxTokens(contextWindow)
}

func resolveByokPiMaxTokens(contextWindow uint64, existing *piModelEntry) uint64 {
	if existing != nil && existing.MaxTokens > 0 &&
		existing.MaxTokens != byokPiMaxTokens(existing.ContextWindow) &&
		existing.MaxTokens != legacyByokPiMaxTokens(existing.ContextWindow) {
		return clampManualPiMaxTokens(contextWindow, existing.MaxTokens)
	}
	return byokPiMaxTokens(contextWindow)
}

func findExistingPiModel(entry piProviderEntry, modelID string) *piModelEntry {
	for i := range entry.Models {
		if entry.Models[i].ID == modelID {
			return &entry.Models[i]
		}
	}
	return nil
}

func isManagedLocalPiProvider(id string) bool {
	return strings.HasPrefix(id, localPiProviderPrefix) || id == "localmodels" || id == "localmodels-library"
}

// piThinkingLevelMapForControl builds Pi's thinkingLevelMap for a model. When
// allowImplicitOff is true (BYOK), omitting "none" from efforts leaves "off"
// unmapped so Pi can omit reasoning_effort when thinking is off. When
// allowImplicitOff is false (managed local models), non-empty efforts that
// omit "none" map "off": null so Pi, catalog discovery, and live clamping
// disallow "off"/"none" instead of omitting reasoning_effort and silently
// falling back to the local engine's default effort.
func piThinkingLevelMapForControl(efforts []string, thinkingControl string, allowImplicitOff bool) map[string]*string {
	normalized := make([]string, 0, len(efforts))
	hasNone := false
	for _, raw := range efforts {
		effort := strings.ToLower(strings.TrimSpace(raw))
		if effort == "" {
			continue
		}
		if effort == "none" || effort == "off" {
			hasNone = true
			continue
		}
		normalized = append(normalized, effort)
	}
	result := make(map[string]*string, len(piThinkingLevels)+1)
	control := normalizePiThinkingControl(thinkingControl)
	if control != piThinkingControlQwenChatTemplate && (hasNone || (allowImplicitOff && control == piThinkingControlReasoningEffortNone)) {
		// Emit an explicit wire value for Pi's "off" level so models whose
		// templates treat an omitted reasoning_effort as higher effort receive
		// top-level reasoning_effort="none" instead of omitting the field.
		noneValue := "none"
		result["off"] = &noneValue
	} else if !allowImplicitOff && len(normalized) > 0 && !hasNone {
		result["off"] = nil
	}
	for _, level := range piThinkingLevels {
		if slices.Contains(normalized, level) {
			value := level
			result[level] = &value
		} else {
			result[level] = nil
		}
	}
	return result
}

func thinkingLevelMapsEqual(a, b map[string]*string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, av := range a {
		bv, ok := b[key]
		if !ok {
			return false
		}
		if (av == nil) != (bv == nil) {
			return false
		}
		if av != nil && *av != *bv {
			return false
		}
	}
	return true
}

func inferExistingPiThinkingControl(entry piProviderEntry, baseURL, api, modelID string) string {
	if entry.BaseURL != baseURL || entry.API != api {
		return ""
	}
	for _, model := range entry.Models {
		if model.ID != modelID {
			continue
		}
		if model.Compat != nil && model.Compat.ThinkingFormat == "qwen-chat-template" {
			return piThinkingControlQwenChatTemplate
		}
		if off, ok := model.ThinkingLevelMap["off"]; ok && off != nil && *off == "none" {
			return piThinkingControlReasoningEffortNone
		}
	}
	return ""
}

// acquirePiFileLock coordinates cross-process writes to models.json and
// settings.json using the same directory lock convention (<path>.lock) used by
// Pi's SettingsManager (proper-lockfile) and pi_compaction_settings.go.
func acquirePiFileLock(targetPath string) (func(), error) {
	lockPath := targetPath + ".lock"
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
		if info, statErr := os.Lstat(lockPath); statErr == nil && info.IsDir() && time.Since(info.ModTime()) > piFileLockStaleAge {
			if removeErr := os.Remove(lockPath); (removeErr == nil || errors.Is(removeErr, fs.ErrNotExist)) && staleCleanups < piFileLockRetries {
				staleCleanups++
				continue
			}
		}
		if attempt >= piFileLockRetries {
			return nil, fmt.Errorf("acquire Pi file lock %s: %w", lockPath, err)
		}
		attempt++
		time.Sleep(piFileLockRetryGap)
	}
}

// writePrivateJSON atomically publishes owner-only JSON via privatefs (0600 on
// POSIX, protected owner-only DACL on Windows, with fsync). Existing files
// owned by the current user with looser permissions (such as settings.json
// written by Pi with 0644 or inherited Windows ACLs) are tightened before
// replacement, and transient Windows rename sharing violations are retried.
func writePrivateJSON(path string, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return writePrivateRawBytes(path, encoded)
}

func readManagedPiModels(piDir string) map[string]piProviderEntry {
	if piDir == "" {
		return nil
	}
	path := filepath.Join(piDir, "models.json")
	cacheGen := managedPiModelsCache.snapshotGen()
	info, statErr := os.Lstat(path)
	if statErr != nil {
		managedPiModelsCache.invalidate(path)
		return nil
	}
	if info.Mode().IsRegular() {
		if cached, ok := managedPiModelsCache.get(path, info); ok {
			return clonePiProviders(cached)
		}
	} else {
		managedPiModelsCache.invalidate(path)
	}
	managedPiModelsCache.loads.Add(1)
	raw, err := readBounded(path, maxPiModelsFileBytes)
	if err != nil {
		managedPiModelsCache.invalidate(path)
		return nil
	}
	var doc piModelsFile
	if json.Unmarshal(raw, &doc) != nil {
		managedPiModelsCache.invalidate(path)
		return nil
	}
	if info.Mode().IsRegular() {
		if postInfo, postErr := os.Lstat(path); postErr == nil && postInfo.Mode().IsRegular() && sameStatInfo(info, postInfo) {
			managedPiModelsCache.setIfGen(path, postInfo, clonePiProviders(doc.Providers), cacheGen)
		}
	}
	return doc.Providers
}

type strictPiModelsDoc struct {
	rawFields      map[string]json.RawMessage
	rawProviders   map[string]json.RawMessage
	typedProviders map[string]piProviderEntry
}

func decodeJSONUseNumber(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func readStrictBounded(path string, maxBytes int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", filepath.Base(path), maxBytes)
	}
	return data, nil
}

// readStrictPiModelsDoc loads and validates models.json while keeping untouched
// top-level fields and non-managed providers as exact json.RawMessage bytes so
// 64-bit integers and custom fields are never altered. Only os.ErrNotExist
// returns an empty document; size limit, I/O, or JSON errors fail closed.
func readStrictPiModelsDoc(modelsPath string) (*strictPiModelsDoc, error) {
	out := &strictPiModelsDoc{
		rawFields:      make(map[string]json.RawMessage),
		rawProviders:   make(map[string]json.RawMessage),
		typedProviders: make(map[string]piProviderEntry),
	}
	raw, err := readStrictBounded(modelsPath, maxPiModelsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := decodeJSONUseNumber(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("models.json root must be a JSON object")
	}
	out.rawFields = fields
	if rawProvBytes, hasProv := fields["providers"]; hasProv && string(bytes.TrimSpace(rawProvBytes)) != "null" {
		var provMap map[string]json.RawMessage
		if err := decodeJSONUseNumber(rawProvBytes, &provMap); err != nil || provMap == nil {
			return nil, errors.New("models.json providers must be a JSON object")
		}
		for id, entryRaw := range provMap {
			// Validate every provider value is valid JSON syntax (catching truncated files).
			var syntaxCheck any
			if err := decodeJSONUseNumber(entryRaw, &syntaxCheck); err != nil {
				return nil, fmt.Errorf("invalid JSON in provider %q: %w", id, err)
			}
			out.rawProviders[id] = entryRaw
			if isManagedLocalPiProvider(id) || id == byokPiProviderID {
				var typed piProviderEntry
				if err := json.Unmarshal(entryRaw, &typed); err != nil {
					return nil, fmt.Errorf("invalid managed Pi provider %q: %w", id, err)
				}
				out.typedProviders[id] = typed
			}
		}
	}
	return out, nil
}

func normalizeProviderBaseURLForMatch(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// mergeProviderEntryIntoRaw updates managed provider/model fields inside an
// existing raw JSON provider object using UseNumber() so exact integers and
// unknown keys such as Pi's modelOverrides survive untouched, while clearing
// endpoint-scoped headers whenever baseUrl changes.
func mergeProviderEntryIntoRaw(existingRaw json.RawMessage, entry piProviderEntry) (json.RawMessage, error) {
	encodedEntry, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	var entryMap map[string]any
	if err := decodeJSONUseNumber(encodedEntry, &entryMap); err != nil {
		return nil, err
	}
	if len(existingRaw) == 0 {
		return encodedEntry, nil
	}
	var baseMap map[string]any
	if decodeJSONUseNumber(existingRaw, &baseMap) != nil || baseMap == nil {
		// Malformed existing entry falls back to freshly encoded provider entry.
		return encodedEntry, nil //nolint:nilerr
	}
	prevBase, _ := baseMap["baseUrl"].(string)
	sameEndpoint := normalizeProviderBaseURLForMatch(prevBase) == normalizeProviderBaseURLForMatch(entry.BaseURL)
	out := maps.Clone(baseMap)
	for _, key := range []string{"baseUrl", "api", "apiKey"} {
		out[key] = entryMap[key]
	}
	if !sameEndpoint {
		delete(out, "headers")
		delete(out, "authHeader")
		if ovMap, ok := out["modelOverrides"].(map[string]any); ok {
			clonedOverrides := maps.Clone(ovMap)
			for modelID, rawOv := range clonedOverrides {
				if entryOv, ok := rawOv.(map[string]any); ok {
					if _, hasHdr := entryOv["headers"]; hasHdr {
						clonedOv := maps.Clone(entryOv)
						delete(clonedOv, "headers")
						clonedOverrides[modelID] = clonedOv
					}
				}
			}
			out["modelOverrides"] = clonedOverrides
		}
	}
	if entryHeaders, ok := entryMap["headers"].(map[string]any); ok {
		mergedHeaders := make(map[string]any, len(entryHeaders))
		if sameEndpoint {
			if prevHeaders, ok := baseMap["headers"].(map[string]any); ok {
				maps.Copy(mergedHeaders, prevHeaders)
			}
		}
		maps.Copy(mergedHeaders, entryHeaders)
		out["headers"] = mergedHeaders
	} else if sameEndpoint {
		// Remove stale Connection: close written by older managed profiles while
		// preserving any user-supplied headers on the same endpoint.
		if prevHeaders, ok := out["headers"].(map[string]any); ok {
			cleanedHeaders := maps.Clone(prevHeaders)
			stripped := false
			for key, rawVal := range cleanedHeaders {
				if strings.EqualFold(key, "Connection") {
					if strVal, ok := rawVal.(string); ok && strings.EqualFold(strings.TrimSpace(strVal), "close") {
						delete(cleanedHeaders, key)
						stripped = true
					}
				}
			}
			if stripped {
				if len(cleanedHeaders) == 0 {
					delete(out, "headers")
				} else {
					out["headers"] = cleanedHeaders
				}
			}
		}
	}
	existingModelsByID := make(map[string]map[string]any)
	if rawModels, ok := baseMap["models"].([]any); ok {
		for _, item := range rawModels {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["id"].(string); ok && id != "" {
					existingModelsByID[id] = m
				}
			}
		}
	}
	if nextModels, ok := entryMap["models"].([]any); ok {
		mergedModels := make([]any, 0, len(nextModels))
		for _, item := range nextModels {
			m, ok := item.(map[string]any)
			if !ok {
				mergedModels = append(mergedModels, item)
				continue
			}
			id, _ := m["id"].(string)
			modelOut := make(map[string]any, len(m))
			if prevModel, hasPrev := existingModelsByID[id]; hasPrev {
				maps.Copy(modelOut, prevModel)
				if !sameEndpoint {
					delete(modelOut, "headers")
					delete(modelOut, "baseUrl")
				}
			}
			for k, v := range m {
				if k == "compat" {
					if compatMap, ok := v.(map[string]any); ok {
						mergedCompat := make(map[string]any, len(compatMap))
						if prevCompat, ok := modelOut["compat"].(map[string]any); ok {
							maps.Copy(mergedCompat, prevCompat)
							delete(mergedCompat, "supportsDeveloperRole")
							delete(mergedCompat, "supportsReasoningEffort")
							delete(mergedCompat, "thinkingFormat")
						}
						maps.Copy(mergedCompat, compatMap)
						modelOut["compat"] = mergedCompat
						continue
					}
				}
				modelOut[k] = v
			}
			if _, hasCompat := m["compat"]; !hasCompat {
				delete(modelOut, "compat")
			}
			if _, hasMap := m["thinkingLevelMap"]; !hasMap {
				delete(modelOut, "thinkingLevelMap")
			}
			mergedModels = append(mergedModels, modelOut)
		}
		out["models"] = mergedModels
	}
	return json.Marshal(out)
}

func upgradeManagedLocalProviderRaw(existingRaw json.RawMessage, typed piProviderEntry) (json.RawMessage, piProviderEntry, error) {
	if len(typed.Models) == 0 {
		return existingRaw, typed, nil
	}
	changed := false
	models := make([]piModelEntry, len(typed.Models))
	copy(models, typed.Models)
	for i := range models {
		nextMax := resolveManagedPiMaxTokens(models[i].ContextWindow, &models[i])
		if nextMax != models[i].MaxTokens {
			models[i].MaxTokens = nextMax
			changed = true
		}
	}
	if !changed && len(existingRaw) > 0 {
		return existingRaw, typed, nil
	}
	typed.Models = models
	merged, err := mergeProviderEntryIntoRaw(existingRaw, typed)
	return merged, typed, err
}

func writePrivateRawBytes(path string, encoded []byte) error {
	if err := privatefs.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := privatefs.ProtectFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var writeErr error
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 8
	}
	for i := 0; i < attempts; i++ {
		writeErr = privatefs.WriteFile(path, encoded, false)
		if writeErr == nil {
			return nil
		}
		if i+1 < attempts {
			time.Sleep(windowsRenameRetryWait * time.Duration(i+1))
		}
	}
	return writeErr
}

// writeStrictPiModelsDoc serializes models.json while guaranteeing the written
// file never exceeds maxPiModelsFileBytes (falling back from indented to compact
// JSON when indentation alone crosses maxPiModelsFileBytes, and failing closed
// before touching disk if compact JSON also exceeds maxPiModelsFileBytes).
func writeStrictPiModelsDoc(modelsPath string, doc *strictPiModelsDoc) error {
	provBytes, err := json.Marshal(doc.rawProviders)
	if err != nil {
		return err
	}
	nextFields := maps.Clone(doc.rawFields)
	nextFields["providers"] = provBytes
	encoded, err := json.MarshalIndent(nextFields, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if int64(len(encoded)) > maxPiModelsFileBytes {
		compact, err := json.Marshal(nextFields)
		if err != nil {
			return err
		}
		compact = append(compact, '\n')
		if int64(len(compact)) > maxPiModelsFileBytes {
			return fmt.Errorf("models.json exceeds maximum size (%d bytes)", maxPiModelsFileBytes)
		}
		encoded = compact
	}
	err = writePrivateRawBytes(modelsPath, encoded)
	managedPiModelsCache.invalidate(modelsPath)
	return err
}
func readManagedPiSettings(piDir string) piSettingsFile {
	if piDir == "" {
		return piSettingsFile{}
	}
	raw, err := readBounded(filepath.Join(piDir, "settings.json"), 256*1024)
	if err != nil {
		return piSettingsFile{}
	}
	var doc piSettingsFile
	if json.Unmarshal(raw, &doc) != nil {
		return piSettingsFile{}
	}
	return doc
}

// writeManagedPiSettings updates only default model selection fields in
// settings.json so unrelated settings (such as dynamic compaction
// modelOverrides) are preserved across profile syncs.
func writeManagedPiSettings(piDir string, next piSettingsFile) error {
	settingsPath := filepath.Join(piDir, "settings.json")
	unlock, err := acquirePiFileLock(settingsPath)
	if err != nil {
		return err
	}
	defer unlock()
	doc := make(map[string]any)
	if raw, err := readBounded(settingsPath, 256*1024); err == nil {
		var existing map[string]any
		if decodeJSONUseNumber(raw, &existing) == nil && existing != nil {
			doc = existing
		}
	}
	if next.DefaultProvider != "" {
		doc["defaultProvider"] = next.DefaultProvider
	} else {
		delete(doc, "defaultProvider")
	}
	if next.DefaultModel != "" {
		doc["defaultModel"] = next.DefaultModel
	} else {
		delete(doc, "defaultModel")
	}
	if next.DefaultThinkingLevel != "" {
		doc["defaultThinkingLevel"] = next.DefaultThinkingLevel
	} else {
		delete(doc, "defaultThinkingLevel")
	}
	if next.ModelThinkingLevels != nil {
		merged := make(map[string]string, len(next.ModelThinkingLevels))
		if rawLevels, ok := doc["modelThinkingLevels"].(map[string]any); ok {
			for key, rawVal := range rawLevels {
				if strings.HasPrefix(key, localPiProviderPrefix) {
					continue
				}
				if strVal, ok := rawVal.(string); ok && strings.TrimSpace(strVal) != "" {
					merged[key] = strVal
				}
			}
		}
		for key, level := range next.ModelThinkingLevels {
			if strings.TrimSpace(level) != "" {
				merged[key] = level
			}
		}
		if len(merged) > 0 {
			doc["modelThinkingLevels"] = merged
		} else {
			delete(doc, "modelThinkingLevels")
		}
	}
	return writePrivateJSON(settingsPath, doc)
}

func providerHasModel(providers map[string]piProviderEntry, providerID, modelID string) bool {
	if providerID == "" || modelID == "" {
		return false
	}
	entry, ok := providers[providerID]
	if !ok {
		return false
	}
	return slices.ContainsFunc(entry.Models, func(model piModelEntry) bool { return model.ID == modelID })
}

func buildByokProviderEntry(creds ByokCredentials, piBaseURL, piAPI string) piProviderEntry {
	key := creds.APIKey
	if key == "" {
		key = defaultDirectAPIKey
	}
	contextWindow := creds.ContextWindow
	if contextWindow == 0 {
		contextWindow = defaultByokContextWindow
	}
	supported := sanitizeByokEfforts(creds.SupportedEfforts)
	thinkingControl := ""
	if piAPI == "openai-completions" {
		thinkingControl = normalizePiThinkingControl(creds.ThinkingControl)
	}
	reasoning := true
	var thinkingMap map[string]*string
	switch {
	case len(supported) == 0:
		thinkingMap = piThinkingLevelMapForControl([]string{"low", "medium", "high"}, thinkingControl, true)
	case len(supported) == 1 && supported[0] == "none":
		reasoning = false
	default:
		thinkingMap = piThinkingLevelMapForControl(supported, thinkingControl, true)
	}
	return piProviderEntry{
		BaseURL: piBaseURL,
		API:     piAPI,
		APIKey:  escapePiConfigLiteral(key),
		Models: []piModelEntry{
			{
				ID:               creds.ModelID,
				Name:             creds.ModelID,
				Reasoning:        reasoning,
				ThinkingLevelMap: thinkingMap,
				Input:            []string{"text", "image"},
				ContextWindow:    contextWindow,
				MaxTokens:        byokPiMaxTokens(contextWindow),
				Compat:           piModelCompatForEndpointWithThinking(piAPI, piBaseURL, thinkingControl),
			},
		},
	}
}

// WriteByokPiProfile updates the BYOK provider inside the unified managed Pi
// profile (<stateDir>/pi-home/.pi/agent/models.json) while preserving all
// currently loaded local model providers, and sets the BYOK model as Pi's
// default in settings.json.
func WriteByokPiProfile(stateDir string, creds ByokCredentials, piBaseURL, piAPI string) (piDir, runtimeModel string, err error) {
	return writeByokPiProfile(stateDir, creds, piBaseURL, piAPI, true)
}

// SyncByokProviderOnly updates the BYOK provider inside the unified managed Pi
// profile while preserving loaded local model providers and any valid existing
// default in settings.json.
func SyncByokProviderOnly(stateDir string, creds ByokCredentials, piBaseURL, piAPI string) (piDir, runtimeModel string, err error) {
	return writeByokPiProfile(stateDir, creds, piBaseURL, piAPI, false)
}

func writeByokPiProfile(stateDir string, creds ByokCredentials, piBaseURL, piAPI string, setDefault bool) (piDir, runtimeModel string, err error) {
	piDir = ManagedPiDir(stateDir)
	if piDir == "" {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Model source state directory is not configured."}
	}
	piProfileMu.Lock()
	defer piProfileMu.Unlock()

	if err := privatefs.EnsureDir(piDir); err != nil {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not prepare the managed Pi profile directory."}
	}
	modelsPath := filepath.Join(piDir, "models.json")
	unlockModels, err := acquirePiFileLock(modelsPath)
	if err != nil {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not lock the managed Pi models configuration."}
	}
	defer unlockModels()
	doc, err := readStrictPiModelsDoc(modelsPath)
	if err != nil {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not read the managed Pi models configuration."}
	}
	providers := make(map[string]piProviderEntry)
	for id, entry := range doc.typedProviders {
		if strings.HasPrefix(id, localPiProviderPrefix) {
			mergedRaw, upgradedEntry, upErr := upgradeManagedLocalProviderRaw(doc.rawProviders[id], entry)
			if upErr != nil {
				return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not update the managed Pi models configuration."}
			}
			doc.rawProviders[id] = mergedRaw
			providers[id] = upgradedEntry
		} else if isManagedLocalPiProvider(id) {
			delete(doc.rawProviders, id)
		}
	}
	byokEntry := buildByokProviderEntry(creds, piBaseURL, piAPI)
	if existingByok, ok := doc.typedProviders[byokPiProviderID]; ok && len(byokEntry.Models) == 1 {
		existingModel := findExistingPiModel(existingByok, creds.ModelID)
		byokEntry.Models[0].MaxTokens = resolveByokPiMaxTokens(byokEntry.Models[0].ContextWindow, existingModel)
	}
	mergedByokRaw, err := mergeProviderEntryIntoRaw(doc.rawProviders[byokPiProviderID], byokEntry)
	if err != nil {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not encode the managed Pi models configuration."}
	}
	doc.rawProviders[byokPiProviderID] = mergedByokRaw
	providers[byokPiProviderID] = byokEntry

	if err := writeStrictPiModelsDoc(modelsPath, doc); err != nil {
		return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not write the managed Pi models configuration."}
	}
	if setDefault {
		settingsDoc := piSettingsFile{
			DefaultProvider:      byokPiProviderID,
			DefaultModel:         creds.ModelID,
			DefaultThinkingLevel: byokPiDefaultThinkingLevel(creds),
		}
		if err := writeManagedPiSettings(piDir, settingsDoc); err != nil {
			return "", "", &ModelSourceError{Code: CodeToolFailed, Message: "Could not write the managed Pi settings."}
		}
	}
	return piDir, byokPiProviderID + "/" + creds.ModelID, nil
}

func localPiProviderHeaders(goos, engine string) map[string]string {
	if goos == "windows" && !isPolyStrataEngine(strings.ToLower(strings.TrimSpace(engine))) {
		// Local Windows llama-server closes idle keep-alive sockets after ~5s;
		// Connection: close prevents stale-socket resets on Windows.
		return map[string]string{"Connection": "close"}
	}
	return nil
}

func readLocalAPIKey(path string) string {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" || !filepath.IsAbs(trimmedPath) {
		return defaultDirectAPIKey
	}
	info, err := os.Lstat(trimmedPath)
	if err != nil || !info.Mode().IsRegular() {
		return defaultDirectAPIKey
	}
	raw, err := readBounded(trimmedPath, maxLocalAPIKeyBytes)
	if err != nil {
		return defaultDirectAPIKey
	}
	if key := strings.TrimSpace(string(raw)); key != "" {
		return key
	}
	return defaultDirectAPIKey
}

// SyncLocalPiProfile atomically synchronizes the local model providers inside
// <stateDir>/pi-home/.pi/agent/models.json while preserving any configured BYOK
// provider so local models and BYOK coexist inside Pi. Each local model gets
// its own provider entry so variants sharing a served model name never collide
// and can use independent loopback ports, keys, and protocols.
func SyncLocalPiProfile(stateDir string, specs []DirectPiModelSpec, preferredPiModel string) (piDir, defaultPiModel string, err error) {
	overlay := ReadOverlay(stateDir)
	allowByokDefault := overlay != nil && overlay.Mode == "byok"
	return syncLocalPiProfileWithMode(stateDir, specs, preferredPiModel, allowByokDefault)
}

func syncLocalPiProfileWithMode(stateDir string, specs []DirectPiModelSpec, preferredPiModel string, allowByokDefault bool) (piDir, defaultPiModel string, err error) {
	return syncLocalPiProfileInternal(stateDir, specs, preferredPiModel, allowByokDefault, true)
}

func upsertLocalPiModelSpecs(stateDir string, specs []DirectPiModelSpec, preferredPiModel string) (piDir, defaultPiModel string, err error) {
	overlay := ReadOverlay(stateDir)
	allowByokDefault := overlay != nil && overlay.Mode == "byok"
	return syncLocalPiProfileInternal(stateDir, specs, preferredPiModel, allowByokDefault, false)
}

func syncLocalPiProfileInternal(stateDir string, specs []DirectPiModelSpec, preferredPiModel string, allowByokDefault bool, replaceAllLocalProviders bool) (piDir, defaultPiModel string, err error) {
	piDir = ManagedPiDir(stateDir)
	if piDir == "" {
		return "", "", nil
	}
	piProfileMu.Lock()
	defer piProfileMu.Unlock()

	if err := privatefs.EnsureDir(piDir); err != nil {
		return "", "", err
	}
	modelsPath := filepath.Join(piDir, "models.json")
	unlockModels, err := acquirePiFileLock(modelsPath)
	if err != nil {
		return "", "", err
	}
	defer unlockModels()

	sortedSpecs := make([]DirectPiModelSpec, 0, len(specs))
	for _, spec := range specs {
		if spec.Provider == "" || spec.Model == "" {
			continue
		}
		if _, ok := parseLoopbackHTTPURL(spec.BaseURL, true); !ok {
			continue
		}
		if spec.PiModel == "" {
			spec.PiModel = spec.Provider + "/" + spec.Model
		}
		sortedSpecs = append(sortedSpecs, spec)
	}
	sort.Slice(sortedSpecs, func(i, j int) bool { return sortedSpecs[i].PiModel < sortedSpecs[j].PiModel })

	doc, err := readStrictPiModelsDoc(modelsPath)
	if err != nil {
		return "", "", err
	}
	existingProviders := doc.typedProviders
	providers := make(map[string]piProviderEntry, len(sortedSpecs)+len(existingProviders)+1)
	if existingByok, ok := existingProviders[byokPiProviderID]; ok && len(existingByok.Models) > 0 {
		// Preserve existing BYOK provider raw JSON untouched during local model sync.
		providers[byokPiProviderID] = existingByok
	} else if creds, credErr := LoadByokCredentials(stateDir); credErr == nil && creds != nil {
		if directBase, directAPI, direct := DirectPiByokTarget(*creds); direct {
			byokEntry := buildByokProviderEntry(*creds, directBase, directAPI)
			mergedByok, encErr := mergeProviderEntryIntoRaw(doc.rawProviders[byokPiProviderID], byokEntry)
			if encErr != nil {
				return "", "", encErr
			}
			doc.rawProviders[byokPiProviderID] = mergedByok
			providers[byokPiProviderID] = byokEntry
		}
	}

	prevRawProviders := maps.Clone(doc.rawProviders)
	if replaceAllLocalProviders {
		for id := range doc.rawProviders {
			if isManagedLocalPiProvider(id) {
				delete(doc.rawProviders, id)
			}
		}
	} else {
		for id, entry := range existingProviders {
			if strings.HasPrefix(id, localPiProviderPrefix) {
				mergedRaw, upgradedEntry, upErr := upgradeManagedLocalProviderRaw(doc.rawProviders[id], entry)
				if upErr != nil {
					return "", "", upErr
				}
				doc.rawProviders[id] = mergedRaw
				providers[id] = upgradedEntry
			}
		}
	}

	var selected *DirectPiModelSpec
	for i := range sortedSpecs {
		spec := sortedSpecs[i]
		api := strings.TrimSpace(spec.API)
		if api == "" {
			api = "openai-completions"
		}
		contextWindow := spec.ContextTokens
		if contextWindow == 0 {
			contextWindow = defaultLocalContext
		}
		input := []string{"text"}
		if spec.Vision {
			input = []string{"text", "image"}
		}
		displayName := strings.TrimSpace(spec.Name)
		if displayName == "" {
			displayName = spec.Model
		}
		baseURL := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
		thinkingControl := ""
		if api == "openai-completions" && len(spec.Efforts) > 0 {
			thinkingControl = normalizePiThinkingControl(spec.ThinkingControl)
			if thinkingControl == "" {
				if existing, ok := existingProviders[spec.Provider]; ok {
					thinkingControl = inferExistingPiThinkingControl(existing, baseURL, api, spec.Model)
				}
			}
		}
		entry := piProviderEntry{
			BaseURL: baseURL,
			API:     api,
			APIKey:  escapePiConfigLiteral(readLocalAPIKey(spec.APIKeyFile)),
			Headers: localPiProviderHeaders(runtime.GOOS, spec.Engine),
			Models: []piModelEntry{
				{
					ID:               spec.Model,
					Name:             displayName,
					Reasoning:        len(normalizedLocalEfforts(spec.Efforts)) > 0,
					ThinkingLevelMap: piThinkingLevelMapForControl(spec.Efforts, thinkingControl, false),
					Input:            input,
					ContextWindow:    contextWindow,
					MaxTokens:        resolveManagedPiMaxTokens(contextWindow, findExistingPiModel(existingProviders[spec.Provider], spec.Model)),
					Compat:           piModelCompatForEndpointWithThinking(api, baseURL, thinkingControl),
				},
			},
		}
		mergedRaw, encErr := mergeProviderEntryIntoRaw(prevRawProviders[spec.Provider], entry)
		if encErr != nil {
			return "", "", encErr
		}
		doc.rawProviders[spec.Provider] = mergedRaw
		providers[spec.Provider] = entry
		if selected == nil || (preferredPiModel != "" && spec.PiModel == preferredPiModel) {
			copied := spec
			selected = &copied
		}
	}

	if err := writeStrictPiModelsDoc(modelsPath, doc); err != nil {
		return "", "", err
	}

	existingSettings := readManagedPiSettings(piDir)
	localLevels := make(map[string]string, len(sortedSpecs)+len(existingSettings.ModelThinkingLevels))
	if !replaceAllLocalProviders {
		for key, lvl := range existingSettings.ModelThinkingLevels {
			if prefix, modelID, ok := strings.Cut(key, "/"); ok && providerHasModel(providers, prefix, modelID) {
				localLevels[key] = lvl
			}
		}
	}
	specByKey := make(map[string]DirectPiModelSpec, len(sortedSpecs))
	for _, spec := range sortedSpecs {
		key := spec.Provider + "/" + spec.Model
		specByKey[key] = spec
		if level := piDefaultThinkingLevel(spec.Efforts, spec.DefaultEffort); level != "" {
			localLevels[key] = level
		} else {
			delete(localLevels, key)
		}
	}
	keepExistingDefault := preferredPiModel == "" &&
		providerHasModel(providers, existingSettings.DefaultProvider, existingSettings.DefaultModel) &&
		(allowByokDefault || existingSettings.DefaultProvider != byokPiProviderID)
	var settingsDoc piSettingsFile
	switch {
	case preferredPiModel != "" && selected != nil && selected.PiModel == preferredPiModel:
		defaultPiModel = selected.PiModel
		settingsDoc = piSettingsFile{
			DefaultProvider:      selected.Provider,
			DefaultModel:         selected.Model,
			DefaultThinkingLevel: piDefaultThinkingLevel(selected.Efforts, selected.DefaultEffort),
			ModelThinkingLevels:  localLevels,
		}
	case keepExistingDefault:
		settingsDoc = existingSettings
		settingsDoc.ModelThinkingLevels = localLevels
		defaultPiModel = existingSettings.DefaultProvider + "/" + existingSettings.DefaultModel
		if keptSpec, ok := specByKey[defaultPiModel]; ok {
			existingLevel := strings.ToLower(strings.TrimSpace(existingSettings.DefaultThinkingLevel))
			if existingLevel == "" || !specAllowsThinkingLevel(keptSpec.Efforts, existingLevel) {
				settingsDoc.DefaultThinkingLevel = piDefaultThinkingLevel(keptSpec.Efforts, keptSpec.DefaultEffort)
			} else {
				settingsDoc.DefaultThinkingLevel = existingLevel
			}
		} else if existingSettings.DefaultProvider == byokPiProviderID && strings.TrimSpace(settingsDoc.DefaultThinkingLevel) == "" {
			defaultLevel := "off"
			if creds, credErr := LoadByokCredentials(stateDir); credErr == nil && creds != nil {
				defaultLevel = byokPiDefaultThinkingLevel(*creds)
			}
			settingsDoc.DefaultThinkingLevel = defaultLevel
		}
	case selected != nil:
		defaultPiModel = selected.PiModel
		settingsDoc = piSettingsFile{
			DefaultProvider:      selected.Provider,
			DefaultModel:         selected.Model,
			DefaultThinkingLevel: piDefaultThinkingLevel(selected.Efforts, selected.DefaultEffort),
			ModelThinkingLevels:  localLevels,
		}
	case allowByokDefault && len(providers[byokPiProviderID].Models) > 0:
		byokModel := providers[byokPiProviderID].Models[0].ID
		defaultLevel := "off"
		if creds, credErr := LoadByokCredentials(stateDir); credErr == nil && creds != nil {
			defaultLevel = byokPiDefaultThinkingLevel(*creds)
		}
		settingsDoc = piSettingsFile{
			DefaultProvider:      byokPiProviderID,
			DefaultModel:         byokModel,
			DefaultThinkingLevel: defaultLevel,
			ModelThinkingLevels:  localLevels,
		}
	default:
		if existingSettings.DefaultProvider != "" &&
			!strings.HasPrefix(existingSettings.DefaultProvider, localPiProviderPrefix) &&
			existingSettings.DefaultProvider != byokPiProviderID {
			return piDir, defaultPiModel, nil
		}
		settingsDoc = piSettingsFile{ModelThinkingLevels: localLevels}
	}
	if err := writeManagedPiSettings(piDir, settingsDoc); err != nil {
		return "", "", err
	}
	return piDir, defaultPiModel, nil
}

// specAllowsThinkingLevel reports whether level is a valid Pi settings.json
// thinking-level token permitted by efforts. Pi represents product effort
// "none" as "off" in settings.json, so "none" is never a valid settings token
// and "off" is allowed only when efforts explicitly declares "none" (or "off").
func specAllowsThinkingLevel(efforts []string, level string) bool {
	if len(efforts) == 0 {
		return false
	}
	normalized := strings.ToLower(strings.TrimSpace(level))
	if normalized == "" || normalized == "none" {
		return false
	}
	for _, raw := range efforts {
		effort := strings.ToLower(strings.TrimSpace(raw))
		if normalized == "off" && (effort == "none" || effort == "off") {
			return true
		}
		if effort == normalized {
			return true
		}
	}
	return false
}

// RemoveProxyByokPiProvider removes a loopback-proxy-backed localmodels-byok
// entry from pi-home/.pi/agent/models.json once the in-process BYOK proxy has
// stopped so Pi is never directed at a closed loopback port. Direct upstream
// BYOK entries are left intact.
func RemoveProxyByokPiProvider(stateDir string) error {
	piDir := ManagedPiDir(stateDir)
	if piDir == "" {
		return nil
	}
	piProfileMu.Lock()
	defer piProfileMu.Unlock()
	modelsPath := filepath.Join(piDir, "models.json")
	if _, err := os.Stat(modelsPath); err != nil {
		return nil
	}
	unlockModels, err := acquirePiFileLock(modelsPath)
	if err != nil {
		return err
	}
	defer unlockModels()
	doc, err := readStrictPiModelsDoc(modelsPath)
	if err != nil {
		return err
	}
	entry, ok := doc.typedProviders[byokPiProviderID]
	if !ok {
		return nil
	}
	creds, credErr := LoadByokCredentials(stateDir)
	if credErr == nil && creds != nil {
		if _, _, direct := DirectPiByokTarget(*creds); direct {
			return nil
		}
	}
	if _, loopback := parseLoopbackHTTPURL(entry.BaseURL, true); !loopback {
		return nil
	}
	delete(doc.rawProviders, byokPiProviderID)
	if err := writeStrictPiModelsDoc(modelsPath, doc); err != nil {
		return err
	}
	existingSettings := readManagedPiSettings(piDir)
	if existingSettings.DefaultProvider == byokPiProviderID {
		if err := writeManagedPiSettings(piDir, piSettingsFile{}); err != nil {
			return err
		}
	}
	return nil
}

func managedPiMatchesByok(stateDir string, creds ByokCredentials, piBaseURL, piAPI string) bool {
	piDir := ManagedPiDir(stateDir)
	providers := readManagedPiModels(piDir)
	entry, ok := providers[byokPiProviderID]
	if !ok {
		return false
	}
	expected := buildByokProviderEntry(creds, piBaseURL, piAPI)
	if entry.BaseURL != expected.BaseURL || entry.API != expected.API || entry.APIKey != expected.APIKey {
		return false
	}
	if len(entry.Models) != 1 || len(expected.Models) != 1 {
		return false
	}
	expectedMaxTokens := resolveByokPiMaxTokens(expected.Models[0].ContextWindow, &entry.Models[0])
	return entry.Models[0].ID == expected.Models[0].ID &&
		entry.Models[0].Reasoning == expected.Models[0].Reasoning &&
		entry.Models[0].ContextWindow == expected.Models[0].ContextWindow &&
		entry.Models[0].MaxTokens == expectedMaxTokens &&
		samePiModelCompat(entry.Models[0].Compat, expected.Models[0].Compat) &&
		thinkingLevelMapsEqual(entry.Models[0].ThinkingLevelMap, expected.Models[0].ThinkingLevelMap)
}

// specsFromSnapshot extracts DirectPiModelSpecs from parsed status specs or
// falls back to synthesizing specs from loaded snapshot rows when a fixture or
// older tool omitted pi_spec.
func specsFromSnapshot(stateDir string, snapshot wire.LocalModelsSnapshot, parsed []DirectPiModelSpec) []DirectPiModelSpec {
	if len(parsed) > 0 {
		return parsed
	}
	var specs []DirectPiModelSpec
	for _, row := range snapshot.Models {
		if row.State != "loaded" || row.Endpoint == nil || row.Endpoint.BaseURL == "" {
			continue
		}
		normalizedPiModel := NormalizeLocalPiModel(row.PiModel)
		providerID, servedModel, ok := strings.Cut(normalizedPiModel, "/")
		if !ok || providerID == "" || servedModel == "" {
			continue
		}
		var keyFile string
		if stateDir != "" {
			keyFile = lookupDeployAPIKeyFile(stateDir, row.ID, row.Endpoint.BaseURL)
		}
		specs = append(specs, DirectPiModelSpec{
			Provider:      providerID,
			Model:         servedModel,
			PiModel:       normalizedPiModel,
			Name:          row.Name,
			API:           "openai-completions",
			BaseURL:       row.Endpoint.BaseURL,
			ContextTokens: row.ContextTokens,
			Vision:        slices.Contains(row.Capabilities, "vision"),
			Efforts:       []string{"low", "medium", "high"},
			DefaultEffort: "medium",
			APIKeyFile:    keyFile,
			Engine:        row.Engine,
		})
	}
	return specs
}

func lookupDeployAPIKeyFile(toolStateDir, modelID, baseURL string) string {
	modelsDir := filepath.Join(toolStateDir, "library", "models")
	entries, err := os.ReadDir(modelsDir)
	if err != nil {
		return ""
	}
	sanitizedTarget := sanitizeModelFilename(modelID)
	normalizedTargetURL := normalizeEndpointURL(baseURL)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := readBounded(filepath.Join(modelsDir, entry.Name()), maxDeployRecordBytes)
		if err != nil {
			continue
		}
		var rec deployRecord
		if json.Unmarshal(raw, &rec) != nil || rec.Plan == nil || rec.Plan.Service == nil {
			continue
		}
		fileBase := strings.TrimSuffix(entry.Name(), ".json")
		matches := rec.ID == modelID ||
			fileBase == sanitizedTarget ||
			(normalizedTargetURL != "" && rec.Plan.Endpoint != nil && normalizeEndpointURL(rec.Plan.Endpoint.BaseURL) == normalizedTargetURL)
		if matches && strings.TrimSpace(rec.Plan.Service.DeployDir) != "" {
			return filepath.Join(strings.TrimSpace(rec.Plan.Service.DeployDir), "api-key")
		}
	}
	return ""
}

// WriteModelSourceState atomically writes <stateDir>/model-source.json with
// owner-only permissions.
func WriteModelSourceState(stateDir string, doc storedModelSourceFile) error {
	if stateDir == "" {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Model source state directory is not configured."}
	}
	doc.Schema = modelSourceSchema
	if doc.Environment == nil {
		doc.Environment = map[string]string{}
	}
	path := filepath.Join(stateDir, "model-source.json")
	err := writePrivateJSON(path, doc)
	overlayFileCache.invalidate(path)
	if err != nil {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not persist model-source state on this Computer."}
	}
	return nil
}
