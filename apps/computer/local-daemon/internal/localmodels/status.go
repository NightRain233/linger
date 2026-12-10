package localmodels

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	statusSchema                 = "localmodels.library-status/v1"
	eventSchema                  = "localmodels.library-event/v1"
	upgradeEventSchema           = "localmodels.library-upgrade-event/v1"
	maxLocalModelsPools          = 65
	maxLocalModelsSnapshotModels = 1024
)

// Unavailable reason codes of a LocalModelsSnapshot, and the refusal codes
// the Daemon adds to the tool's own.
const (
	CodeToolNotInstalled         = "TOOL_NOT_INSTALLED"
	CodeToolFailed               = "TOOL_FAILED"
	CodeModelSourceUnsupported   = "MODEL_SOURCE_UNSUPPORTED"
	CodeEngineUpgradeUnsupported = "ENGINE_UPGRADE_UNSUPPORTED"
	CodeModelBusy                = "MODEL_BUSY"
)

// errorCodes is the tool's closed error set (LocalModelErrorCode), plus
// UNKNOWN_ERROR for forward-compatible degradation of newer tool codes.
var errorCodes = []string{
	"MODEL_UNKNOWN", "INVALID_STATE", "JOB_RUNNING", "MEMORY_INSUFFICIENT", "DISK_INSUFFICIENT",
	"PLATFORM_UNSUPPORTED", "GPU_UNSUPPORTED", "DRIVER_UPDATE_REQUIRED", "RUNTIME_DEPENDENCY_MISSING",
	"LOAD_NO_ROOM", "DOWNLOAD_FAILED", "CHECKSUM_MISMATCH", "NETWORK_UNAVAILABLE",
	"ENGINE_START_FAILED", "HEALTH_CHECK_FAILED", "OUT_OF_MEMORY", "MODEL_FILES_MISSING",
	"GATEWAY_REGISTRATION_FAILED", "CANCELLED", "UNKNOWN_ERROR",
}

var (
	modelStates        = []string{"absent", "downloading", "idle", "loading", "loaded", "failed"}
	families           = []string{"qwen", "gemma", "llama", "openai", "deepseek", "mistral", "phi", "glm", "kimi", "claude", "grok", "other"}
	architectures      = []string{"dense", "moe"}
	capabilities       = []string{"vision", "tool_use", "reasoning", "coding", "multilingual"}
	engines            = []string{"llama.cpp", "polystrata", "strata", "mlx"}
	kvCacheQuants      = []string{"f16", "q8_0", "q4_0"}
	degradationReasons = []string{"reduced_slots", "reduced_context", "above_soft_budget", "oom_retry", "forced_overcommit"}
	pressureLevels     = []string{"soft", "high"}
	availabilityCodes  = []string{
		"MEMORY_INSUFFICIENT", "DISK_INSUFFICIENT", "PLATFORM_UNSUPPORTED",
		"GPU_UNSUPPORTED", "DRIVER_UPDATE_REQUIRED", "RUNTIME_DEPENDENCY_MISSING", "UNAVAILABLE",
	}
	memoryKinds      = []string{"vram", "ram", "unified"}
	gpuVendors       = []string{"amd", "intel", "none", "unknown"}
	debugModes       = []string{"tiny", "simulate"}
	debugSources     = []string{"env", "state_config", "user_config"}
	storageFileRoles = []string{"weights", "mmproj", "other"}
)

var (
	modelIDPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,159}$`)
	sourceURLPattern     = regexp.MustCompile(`^https://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+$`)
	blockedReasonPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// ValidModelID reports whether id is a LocalModelId the tool may be given as
// an argument.
func ValidModelID(id string) bool { return modelIDPattern.MatchString(id) }

// unavailable is the snapshot of a Computer whose library cannot be read.
func unavailable(code, detail string, now time.Time) wire.LocalModelsSnapshot {
	return wire.LocalModelsSnapshot{
		Available:  false,
		Reason:     &wire.LocalModelsUnavailableReason{Code: code, Detail: clip(detail, 4000)},
		ObservedAt: now.UTC().Format(time.RFC3339Nano),
		Pools:      []wire.LocalModelPool{}, Models: []wire.LocalModel{},
	}
}

// libraryModel decodes one localmodels.library-status/v1 model row while
// keeping storage and the presentation metadata raw so negative or malformed
// payloads sanitize leniently instead of failing the whole snapshot decode.
// These fields sit at depth 0, so they shadow the embedded wire fields.
type libraryModel struct {
	wire.LocalModel
	CompatState              json.RawMessage `json:"compat_state"`
	Storage                  json.RawMessage `json:"storage"`
	FitsNow                  json.RawMessage `json:"fits_now"`
	GroupID                  json.RawMessage `json:"group_id"`
	DisplayName              json.RawMessage `json:"display_name"`
	SuitabilityRank          json.RawMessage `json:"suitability_rank"`
	BestForHost              json.RawMessage `json:"best_for_host"`
	BestForTier              json.RawMessage `json:"best_for_tier"`
	QuantMethod              json.RawMessage `json:"quant_method"`
	BitsPerWeight            json.RawMessage `json:"bits_per_weight"`
	QuantFidelity            json.RawMessage `json:"quant_fidelity"`
	EngineDisplayName        json.RawMessage `json:"engine_display_name"`
	OffloadMode              json.RawMessage `json:"offload_mode"`
	RecommendationReasons    json.RawMessage `json:"recommendation_reasons"`
	BaselineComparison       json.RawMessage `json:"baseline_comparison"`
	QualityScore             json.RawMessage `json:"quality_score"`
	EstimatedTokensPerSecond json.RawMessage `json:"estimated_tokens_per_second"`
	InstalledEngine          json.RawMessage `json:"installed_engine"`
	TargetEngine             json.RawMessage `json:"target_engine"`
	EngineUpdate             json.RawMessage `json:"engine_update"`
}

type libraryPool struct {
	ID              string                      `json:"id"`
	TotalBytes      uint64                      `json:"total_bytes"`
	UsedBytes       uint64                      `json:"used_bytes"`
	Holders         []wire.LocalModelPoolHolder `json:"holders"`
	ExternalHolders []json.RawMessage           `json:"external_holders"`
}

// libraryStatus is localmodels.library-status/v1. Its host and model entries
// already use the wire field names; pools gain kind and gpu_index here.
type libraryStatus struct {
	Schema      string                     `json:"schema"`
	ToolVersion string                     `json:"tool_version"`
	ObservedAt  string                     `json:"observed_at"`
	Host        *wire.LocalModelHost       `json:"host"`
	Pools       []json.RawMessage          `json:"pools"`
	Models      []json.RawMessage          `json:"models"`
	Debug       *wire.LocalModelsDebugInfo `json:"debug,omitempty"`
}

// mapStatus turns one library-status/v1 document into the wire snapshot.
func mapStatus(encoded []byte, now time.Time) (wire.LocalModelsSnapshot, error) {
	snapshot, _, err := mapStatusWithSpecs(encoded, now)
	return snapshot, err
}

// mapStatusWithSpecs turns one library-status/v1 document into the wire
// snapshot plus internal direct-mode Pi specs emitted on loaded models.
// Structural and security invariants still reject an invalid document, while
// extensible display/diagnostic enums degrade forward-compatibly so a newer
// localmodels catalog or diagnostic release never bricks the entire library.
func mapStatusWithSpecs(encoded []byte, now time.Time) (wire.LocalModelsSnapshot, []DirectPiModelSpec, error) {
	var status libraryStatus
	if err := json.Unmarshal(encoded, &status); err != nil {
		return wire.LocalModelsSnapshot{}, nil, fmt.Errorf("decode library status: %w", err)
	}
	if status.Schema != statusSchema {
		return wire.LocalModelsSnapshot{}, nil, fmt.Errorf("library status schema is %q", status.Schema)
	}
	if status.Host == nil {
		return wire.LocalModelsSnapshot{}, nil, errors.New("library status has no host")
	}
	host := *status.Host
	// The tool reports the machine's own architecture name; the wire knows two.
	switch host.Arch {
	case "amd64":
		host.Arch = "x86_64"
	case "aarch64":
		host.Arch = "arm64"
	}
	if !slices.Contains([]string{"linux", "darwin", "windows"}, host.Platform) || (host.Arch != "x86_64" && host.Arch != "arm64") {
		return wire.LocalModelsSnapshot{}, nil, fmt.Errorf("library status host %s/%s is outside the contract", status.Host.Platform, status.Host.Arch)
	}
	host.OsLabel, host.EngineLabel = clip(host.OsLabel, 200), clip(host.EngineLabel, 200)
	host.ModelsDir = clip(strings.TrimSpace(host.ModelsDir), 4096)
	if host.Gpus == nil {
		host.Gpus = []wire.LocalModelGpu{}
	}
	observedAt := now.UTC().Format(time.RFC3339Nano)
	if parsed, err := time.Parse(time.RFC3339Nano, status.ObservedAt); err == nil {
		observedAt = parsed.UTC().Format(time.RFC3339Nano)
	}
	snapshot := wire.LocalModelsSnapshot{
		Available: true, ObservedAt: observedAt, ToolVersion: clip(status.ToolVersion, 64), Host: &host,
		Pools: make([]wire.LocalModelPool, 0, len(status.Pools)), Models: make([]wire.LocalModel, 0, len(status.Models)),
		Debug: sanitizeDebugInfo(status.Debug),
	}
	seenPools := make(map[string]struct{}, len(status.Pools))
	for _, rawPool := range status.Pools {
		if len(snapshot.Pools) >= maxLocalModelsPools {
			slog.Warn("local_models.pool_skipped_incompatible", "pool_id", extractRawID(rawPool), "reason", "pool count exceeds contract limit")
			break
		}
		var pool libraryPool
		if err := json.Unmarshal(rawPool, &pool); err != nil {
			slog.Warn("local_models.pool_skipped_incompatible", "pool_id", extractRawID(rawPool), "reason", err.Error())
			continue
		}
		kind, index, err := poolKind(pool.ID)
		if err != nil {
			slog.Warn("local_models.pool_skipped_incompatible", "pool_id", clip(strings.TrimSpace(pool.ID), 160), "reason", err.Error())
			continue
		}
		if _, dup := seenPools[pool.ID]; dup {
			slog.Warn("local_models.pool_skipped_incompatible", "pool_id", pool.ID, "reason", "duplicate pool id")
			continue
		}
		seenPools[pool.ID] = struct{}{}
		holders := pool.Holders
		if holders == nil {
			holders = []wire.LocalModelPoolHolder{}
		}
		for i := range holders {
			if holders[i].Kind != "model" && holders[i].Kind != "component" {
				holders[i].Kind = "component"
			}
		}
		// Only these closeable apps count as other apps in the Web; the rest
		// of used_bytes may be the engine's own memory beyond its holder.
		// A reported list, even [], stays non-nil so it encodes as [] ("none
		// found"); an omitted field stays nil and is not encoded.
		var externalHolders []wire.LocalModelPoolExternalHolder
		if pool.ExternalHolders != nil {
			externalHolders = make([]wire.LocalModelPoolExternalHolder, 0)
		}
		for _, raw := range pool.ExternalHolders {
			if len(externalHolders) >= 256 {
				break
			}
			if holder, ok := externalHolder(raw); ok {
				externalHolders = append(externalHolders, holder)
			}
		}
		snapshot.Pools = append(snapshot.Pools, wire.LocalModelPool{
			ID: pool.ID, Kind: kind, GpuIndex: index, TotalBytes: pool.TotalBytes, UsedBytes: pool.UsedBytes,
			Holders: holders, ExternalHolders: externalHolders,
		})
	}
	var specs []DirectPiModelSpec
	seenModels := make(map[string]struct{}, len(status.Models))
	for _, rawModel := range status.Models {
		if len(snapshot.Models) >= maxLocalModelsSnapshotModels {
			slog.Warn("local_models.row_skipped_incompatible", "model_id", extractRawID(rawModel), "reason", "model count exceeds contract limit")
			break
		}
		var entry libraryModel
		if err := json.Unmarshal(rawModel, &entry); err != nil {
			slog.Warn("local_models.row_skipped_incompatible", "model_id", extractRawID(rawModel), "reason", err.Error())
			continue
		}
		model := entry.LocalModel
		model.State = strings.TrimSpace(model.State)
		if !slices.Contains(modelStates, model.State) {
			if compat := rawString(entry.CompatState); slices.Contains(modelStates, compat) {
				model.State = compat
			}
		}
		model.Storage = sanitizeStorage(entry.Storage, model.State)
		model.EngineUpdate = sanitizeEngineUpdate(entry.InstalledEngine, entry.TargetEngine, entry.EngineUpdate, model.State)
		applyCatalogMeta(&model, entry)
		sanitizeModel(&model)
		if err := checkModel(model); err != nil {
			slog.Warn("local_models.row_skipped_incompatible", "model_id", clip(strings.TrimSpace(model.ID), 160), "reason", err.Error())
			continue
		}
		if _, dup := seenModels[model.ID]; dup {
			slog.Warn("local_models.row_skipped_incompatible", "model_id", model.ID, "reason", "duplicate model id")
			continue
		}
		seenModels[model.ID] = struct{}{}
		model.Description = clip(model.Description, 2000)
		// Only a loaded model answers at an endpoint; Agents reach it through
		// Pi by pi_model.
		if model.State != "loaded" {
			model.Endpoint = nil
		} else {
			var extra struct {
				PiSpec *DirectPiModelSpec `json:"pi_spec"`
			}
			if json.Unmarshal(rawModel, &extra) == nil && extra.PiSpec != nil {
				spec := *extra.PiSpec
				if strings.TrimSpace(spec.Engine) == "" {
					spec.Engine = model.Engine
				}
				specs = append(specs, spec)
			}
		}
		// concurrency_probing is owned by the Daemon's post-load probe and
		// never comes from localmodels directly.
		model.ConcurrencyProbing = nil
		if model.Error != nil {
			model.Error.Detail = clip(model.Error.Detail, 4000)
		}
		snapshot.Models = append(snapshot.Models, model)
	}
	if len(status.Models) > 0 && len(snapshot.Models) == 0 {
		return wire.LocalModelsSnapshot{}, nil, fmt.Errorf("library status dropped all %d model rows during mapping", len(status.Models))
	}
	return snapshot, specs, nil
}

func sanitizeStorage(raw json.RawMessage, state string) *wire.LocalModelStorage {
	if state == "absent" || len(raw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var parsed struct {
		Dir          string  `json:"dir"`
		PrimaryPath  string  `json:"primary_path"`
		DedicatedDir bool    `json:"dedicated_dir"`
		DiskBytes    float64 `json:"disk_bytes"`
		FilesPresent bool    `json:"files_present"`
		Files        []struct {
			Path      string  `json:"path"`
			Role      string  `json:"role"`
			SizeBytes float64 `json:"size_bytes"`
			Present   bool    `json:"present"`
			Shared    bool    `json:"shared"`
		} `json:"files"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil
	}
	dir := clip(strings.TrimSpace(parsed.Dir), 4096)
	primaryPath := clip(strings.TrimSpace(parsed.PrimaryPath), 4096)
	if dir == "" || primaryPath == "" || len(parsed.Files) == 0 {
		return nil
	}
	files := make([]wire.LocalModelStorageFile, 0, min(len(parsed.Files), 256))
	for _, entry := range parsed.Files {
		if len(files) >= 256 {
			break
		}
		filePath := clip(strings.TrimSpace(entry.Path), 4096)
		if filePath == "" {
			continue
		}
		role := strings.TrimSpace(entry.Role)
		if !slices.Contains(storageFileRoles, role) {
			role = "other"
		}
		files = append(files, wire.LocalModelStorageFile{
			Path:      filePath,
			Role:      role,
			SizeBytes: bytesValue(entry.SizeBytes),
			Present:   entry.Present,
			Shared:    entry.Shared,
		})
	}
	if len(files) == 0 {
		return nil
	}
	return &wire.LocalModelStorage{
		Dir:          dir,
		PrimaryPath:  primaryPath,
		DedicatedDir: parsed.DedicatedDir,
		DiskBytes:    bytesValue(parsed.DiskBytes),
		FilesPresent: parsed.FilesPresent,
		Files:        files,
	}
}

func sanitizeDebugInfo(raw *wire.LocalModelsDebugInfo) *wire.LocalModelsDebugInfo {
	if raw == nil || !slices.Contains(debugModes, raw.Mode) || !slices.Contains(debugSources, raw.Source) {
		return nil
	}
	info := &wire.LocalModelsDebugInfo{Mode: raw.Mode, Source: raw.Source}
	if raw.Source != "env" {
		if path := clip(strings.TrimSpace(raw.ConfigPath), 4096); path != "" {
			info.ConfigPath = path
		}
	}
	return info
}

func sanitizeReason(reason *wire.LocalModelAvailabilityReason) *wire.LocalModelAvailabilityReason {
	if reason == nil {
		return nil
	}
	if !slices.Contains(availabilityCodes, reason.Code) {
		return &wire.LocalModelAvailabilityReason{Code: "UNAVAILABLE"}
	}
	cleaned := &wire.LocalModelAvailabilityReason{
		Code:          reason.Code,
		NeedBytes:     reason.NeedBytes,
		HaveBytes:     reason.HaveBytes,
		RequiredCuda:  clip(strings.TrimSpace(reason.RequiredCuda), 32),
		DetectedCuda:  clip(strings.TrimSpace(reason.DetectedCuda), 32),
		DriverVersion: clip(strings.TrimSpace(reason.DriverVersion), 64),
		RequiredGlibc: clip(strings.TrimSpace(reason.RequiredGlibc), 32),
		DetectedGlibc: clip(strings.TrimSpace(reason.DetectedGlibc), 32),
	}
	if slices.Contains(memoryKinds, reason.MemoryKind) {
		cleaned.MemoryKind = reason.MemoryKind
	}
	if slices.Contains(gpuVendors, reason.GpuVendor) {
		cleaned.GpuVendor = reason.GpuVendor
	}
	if len(reason.MissingLibraries) > 0 {
		libs := make([]string, 0, min(len(reason.MissingLibraries), 16))
		for _, lib := range reason.MissingLibraries {
			trimmed := clip(strings.TrimSpace(lib), 64)
			if trimmed == "" || slices.Contains(libs, trimmed) {
				continue
			}
			libs = append(libs, trimmed)
			if len(libs) == 16 {
				break
			}
		}
		if len(libs) > 0 {
			cleaned.MissingLibraries = libs
		}
	}
	return cleaned
}

func sanitizeModel(model *wire.LocalModel) {
	model.Name = clip(strings.TrimSpace(model.Name), 200)
	if model.Name == "" {
		if model.DisplayName != "" {
			model.Name = clip(model.DisplayName, 200)
		} else if ValidModelID(model.ID) {
			model.Name = model.ID
		}
	}
	model.Quant = clip(strings.TrimSpace(model.Quant), 64)
	if model.Quant == "" {
		model.Quant = "unknown"
	}
	model.ContextTokens = min(model.ContextTokens, maxWireInteger)
	model.DownloadBytes = min(model.DownloadBytes, maxWireInteger)
	model.MemoryBytes = min(model.MemoryBytes, maxWireInteger)
	model.HostRamBytes = clampCounter(model.HostRamBytes)
	model.Publisher = clip(strings.TrimSpace(model.Publisher), 120)
	model.Parameters = clip(strings.TrimSpace(model.Parameters), 32)
	model.ActiveParameters = clip(strings.TrimSpace(model.ActiveParameters), 32)
	model.License = clip(strings.TrimSpace(model.License), 120)
	model.SourceURL = strings.TrimSpace(model.SourceURL)
	rawEngine := strings.TrimSpace(model.Engine)
	if normalized := normalizeEngineName(rawEngine); isPolyStrataEngine(normalized) {
		rawEngine = normalized
	}
	model.EngineLabel = clip(strings.TrimSpace(model.EngineLabel), 120)
	if rawEngine != "" && slices.Contains(engines, rawEngine) {
		model.Engine = rawEngine
	} else {
		if model.EngineLabel == "" {
			if safe := sanitizeSafeASCIIEngine(rawEngine); safe != "" {
				model.EngineLabel = safe
			}
		}
		model.Engine = ""
	}
	if model.Concurrency != nil && (*model.Concurrency < 1 || *model.Concurrency > maxLocalModelConcurrency) {
		model.Concurrency = nil
	}
	if model.Family != "" && !slices.Contains(families, model.Family) {
		model.Family = "other"
	}
	if model.Architecture != "" && !slices.Contains(architectures, model.Architecture) {
		model.Architecture = ""
	}
	if len(model.Capabilities) > 0 {
		filtered := make([]string, 0, len(model.Capabilities))
		for _, capability := range model.Capabilities {
			if slices.Contains(capabilities, capability) && !slices.Contains(filtered, capability) {
				filtered = append(filtered, capability)
			}
		}
		if len(filtered) > 0 {
			model.Capabilities = filtered
		} else {
			model.Capabilities = nil
		}
	} else {
		model.Capabilities = nil
	}
	model.Availability.Reason = sanitizeReason(model.Availability.Reason)
	if model.Availability.Downloadable &&
		(model.Availability.Reason == nil ||
			model.Fit != "none" ||
			model.Availability.Reason.Code != "MEMORY_INSUFFICIENT") {
		model.Availability.Reason = nil
	}
	if model.Download != nil {
		if model.Download.Step != "download" && model.Download.Step != "verify" {
			model.Download.Step = "download"
		}
		model.Download.Source = clip(strings.TrimSpace(model.Download.Source), 200)
	}
	if model.Error != nil {
		if !slices.Contains(errorCodes, model.Error.Code) {
			model.Error.Code = "UNKNOWN_ERROR"
			model.Error.Cause, model.Error.Path = "", ""
		} else if model.Error.Cause != "" && !slices.Contains(errorCauses, model.Error.Cause) {
			model.Error.Cause, model.Error.Path = "", ""
		}
		if model.Error.Pool != "" {
			if _, _, err := poolKind(model.Error.Pool); err != nil {
				model.Error.Pool = ""
			}
		}
		model.Error.NeedBytes = clampCounter(model.Error.NeedBytes)
		model.Error.FreeBytes = clampCounter(model.Error.FreeBytes)
		model.Error.ShortfallBytes = clampCounter(model.Error.ShortfallBytes)
	}
	if model.Note != nil && model.Note.Code != "NO_ROOM_TO_LOAD" {
		model.Note = nil
	}
	model.MinimumMemoryBytes = clampCounter(model.MinimumMemoryBytes)
	if model.State != "loaded" {
		model.Degraded = nil
		model.RequestedPosture = nil
		model.EffectivePosture = nil
		model.DegradationReason = ""
		model.MemoryPressureWarning = nil
		model.OomRetries = nil
		model.Forced = nil
	} else {
		if model.Degraded != nil && !*model.Degraded {
			model.Degraded = nil
		}
		model.RequestedPosture = sanitizePosture(model.RequestedPosture)
		model.EffectivePosture = sanitizePosture(model.EffectivePosture)
		model.DegradationReason = strings.TrimSpace(model.DegradationReason)
		if model.DegradationReason != "" && !slices.Contains(degradationReasons, model.DegradationReason) {
			model.DegradationReason = ""
		}
		model.MemoryPressureWarning = sanitizePressureWarning(model.MemoryPressureWarning)
		if model.OomRetries != nil && (*model.OomRetries == 0 || *model.OomRetries > 64) {
			model.OomRetries = nil
		}
		if model.Forced != nil && !*model.Forced {
			model.Forced = nil
		}
	}
}

func sanitizePosture(raw *wire.LocalModelPosture) *wire.LocalModelPosture {
	if raw == nil || raw.ContextTokens < 1 || raw.Slots < 1 || raw.Slots > 64 {
		return nil
	}
	cleaned := &wire.LocalModelPosture{
		ContextTokens: min(raw.ContextTokens, maxWireInteger),
		Slots:         raw.Slots,
	}
	quant := strings.TrimSpace(raw.KvCacheQuant)
	if quant != "" && slices.Contains(kvCacheQuants, quant) {
		cleaned.KvCacheQuant = quant
	}
	return cleaned
}

func sanitizePressureWarning(raw *wire.LocalModelPressureWarning) *wire.LocalModelPressureWarning {
	if raw == nil {
		return nil
	}
	level := strings.TrimSpace(raw.Level)
	if !slices.Contains(pressureLevels, level) {
		return nil
	}
	cleaned := &wire.LocalModelPressureWarning{
		Level:       level,
		FreeBytes:   clampCounter(raw.FreeBytes),
		BudgetBytes: clampCounter(raw.BudgetBytes),
	}
	if raw.Pool != "" {
		if _, _, err := poolKind(raw.Pool); err == nil {
			cleaned.Pool = raw.Pool
		}
	}
	return cleaned
}

func clampCounter(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	clamped := min(*value, maxWireInteger)
	return &clamped
}

// poolKind splits a pool id so no reader parses "gpu:1".
func poolKind(id string) (string, *uint64, error) {
	switch {
	case id == "system" || id == "unified":
		return id, nil, nil
	case strings.HasPrefix(id, "gpu:"):
		index, err := strconv.ParseUint(strings.TrimPrefix(id, "gpu:"), 10, 16)
		if err == nil && index < 1000 && strconv.FormatUint(index, 10) == strings.TrimPrefix(id, "gpu:") {
			return "gpu", &index, nil
		}
	}
	return "", nil, fmt.Errorf("pool id %q is outside the contract", id)
}

func checkModel(model wire.LocalModel) error {
	invalid := func(field, value string) error {
		return fmt.Errorf("model %s %s %q is outside the contract", model.ID, field, value)
	}
	if !ValidModelID(model.ID) {
		return invalid("id", model.ID)
	}
	if strings.TrimSpace(model.Name) == "" || utf8.RuneCountInString(model.Name) > 200 {
		return invalid("name", model.Name)
	}
	if strings.TrimSpace(model.Quant) == "" || utf8.RuneCountInString(model.Quant) > 64 {
		return invalid("quant", model.Quant)
	}
	if !slices.Contains([]string{"gpu", "unified", "system", "none"}, model.Fit) {
		return invalid("fit", model.Fit)
	}
	if !slices.Contains(modelStates, model.State) {
		return invalid("state", model.State)
	}
	// A model that fits nowhere has no pool.
	if _, _, err := poolKind(model.Pool); err != nil && (model.Pool != "" || model.Fit != "none") {
		return invalid("pool", model.Pool)
	}
	// An Agent stores pi_model as its runtime_model, so it is never cut.
	if len(model.PiModel) > 200 {
		return invalid("pi_model", model.PiModel)
	}
	if model.TokensPerSecond != nil && (math.IsNaN(*model.TokensPerSecond) || math.IsInf(*model.TokensPerSecond, 0) || *model.TokensPerSecond < 0) {
		return errors.New("model tokens_per_second is outside the contract")
	}
	if model.SourceURL != "" && (len(model.SourceURL) > 2048 || !sourceURLPattern.MatchString(model.SourceURL)) {
		return invalid("source_url", model.SourceURL)
	}
	if model.PromptTokensPerSecond != nil && (math.IsNaN(*model.PromptTokensPerSecond) || math.IsInf(*model.PromptTokensPerSecond, 0) || *model.PromptTokensPerSecond < 0) {
		return errors.New("model prompt_tokens_per_second is outside the contract")
	}
	return nil
}

// libraryEvent is one localmodels.library-event/v1 line, or the one document
// a JSON command prints. Counters are read as numbers and clamped, since the
// reader only displays them.
type libraryEvent struct {
	Schema         string          `json:"schema"`
	Event          string          `json:"event"`
	Model          json.RawMessage `json:"model"`
	Phase          string          `json:"phase"`
	Done           float64         `json:"done"`
	Total          float64         `json:"total"`
	BytesPerSecond float64         `json:"bytes_per_second"`
	Source         string          `json:"source"`
	OK             bool            `json:"ok"`
	Code           string          `json:"code"`
	Detail         string          `json:"detail"`
	Pool           string          `json:"pool"`
	NeedBytes      *float64        `json:"need_bytes"`
	FreeBytes      *float64        `json:"free_bytes"`
	HaveBytes      *float64        `json:"have_bytes"`
	ShortfallBytes *float64        `json:"shortfall_bytes"`
	CanForce       *bool           `json:"can_force"`
	Cause          string          `json:"cause"`
	Path           string          `json:"path"`
}

func parseEvent(line []byte) (libraryEvent, bool) {
	var event libraryEvent
	if err := json.Unmarshal(line, &event); err != nil || event.Schema != eventSchema {
		return libraryEvent{}, false
	}
	switch event.Event {
	case "progress", "result", "error":
		return event, true
	}
	return libraryEvent{}, false
}

// modelID is the progress line's model, which is the id string.
func (e libraryEvent) modelID() string {
	var id string
	if json.Unmarshal(e.Model, &id) == nil {
		return id
	}
	return ""
}

// refusal turns the tool's error into the wire refusal. Unknown future codes
// degrade to UNKNOWN_ERROR instead of breaking the whole action path.
func (e libraryEvent) refusal() *wire.LocalModelActionRefusal {
	code := e.Code
	if !slices.Contains(errorCodes, code) {
		code = "UNKNOWN_ERROR"
	}
	refusal := &wire.LocalModelActionRefusal{Code: code, Detail: clip(e.Detail, 4000)}
	if _, _, err := poolKind(e.Pool); err == nil {
		refusal.Pool = e.Pool
	}
	refusal.NeedBytes = counter(e.NeedBytes)
	refusal.FreeBytes = counter(e.FreeBytes)
	if refusal.FreeBytes == nil {
		// Download refusals name what the disk or memory has as have_bytes.
		refusal.FreeBytes = counter(e.HaveBytes)
	}
	refusal.ShortfallBytes = counter(e.ShortfallBytes)
	if e.CanForce != nil {
		canForce := *e.CanForce
		refusal.CanForce = &canForce
	}
	return refusal
}

func counter(value *float64) *uint64 {
	if value == nil {
		return nil
	}
	result := bytesValue(*value)
	return &result
}

// maxWireInteger is the contract's NonNegativeInteger maximum.
const maxWireInteger = 1<<53 - 1

// externalHolder decodes one external_holders entry leniently: the list comes
// from per-process OS GPU counters and is display-only, so a malformed entry is
// dropped instead of failing the library or reaching the strict wire contract.
func externalHolder(raw json.RawMessage) (wire.LocalModelPoolExternalHolder, bool) {
	var holder struct {
		Name  string      `json:"name"`
		Bytes json.Number `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &holder); err != nil {
		return wire.LocalModelPoolExternalHolder{}, false
	}
	name := clip(strings.TrimSpace(holder.Name), 200)
	bytes, err := strconv.ParseUint(holder.Bytes.String(), 10, 64)
	if name == "" || err != nil {
		return wire.LocalModelPoolExternalHolder{}, false
	}
	return wire.LocalModelPoolExternalHolder{Name: name, Bytes: min(bytes, maxWireInteger)}, true
}

func bytesValue(value float64) uint64 {
	if math.IsNaN(value) || value <= 0 {
		return 0
	}
	if value >= maxWireInteger {
		return maxWireInteger
	}
	return uint64(value)
}

func signedCounter(value *float64) *int64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	v := *value
	switch {
	case v > maxWireInteger:
		v = maxWireInteger
	case v < -maxWireInteger:
		v = -maxWireInteger
	}
	result := int64(v)
	return &result
}

func sanitizeEngineUpdate(installedRaw, targetRaw, updateRaw json.RawMessage, state string) *wire.LocalModelEngineUpdate {
	if state == "absent" || len(updateRaw) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(updateRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return nil
	}
	type engineDescriptor struct {
		Version string `json:"version"`
		Tag     string `json:"tag"`
		Label   string `json:"label"`
	}
	var installed, target engineDescriptor
	if len(installedRaw) > 0 {
		_ = json.Unmarshal(installedRaw, &installed)
	}
	if len(targetRaw) > 0 {
		_ = json.Unmarshal(targetRaw, &target)
	}
	var parsed struct {
		Available        bool     `json:"available"`
		Upgradeable      bool     `json:"upgradeable"`
		InstalledVersion string   `json:"installed_version"`
		TargetVersion    string   `json:"target_version"`
		InstalledLabel   string   `json:"installed_label"`
		TargetLabel      string   `json:"target_label"`
		BlockedReason    string   `json:"blocked_reason"`
		DownloadBytes    *float64 `json:"download_bytes"`
		DiskDeltaBytes   *float64 `json:"disk_delta_bytes"`
		ReusesWeights    *bool    `json:"reuses_weights"`
		RequiresRestart  *bool    `json:"requires_restart"`
		ReleaseNotes     string   `json:"release_notes"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil
	}
	firstNonEmpty := func(values ...string) string {
		for _, v := range values {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
		return ""
	}
	update := &wire.LocalModelEngineUpdate{
		Available:        parsed.Available,
		Upgradeable:      parsed.Upgradeable && parsed.Available,
		InstalledVersion: clip(firstNonEmpty(parsed.InstalledVersion, installed.Version, installed.Tag), 120),
		TargetVersion:    clip(firstNonEmpty(parsed.TargetVersion, target.Version, target.Tag), 120),
		InstalledLabel:   clip(firstNonEmpty(parsed.InstalledLabel, installed.Label), 160),
		TargetLabel:      clip(firstNonEmpty(parsed.TargetLabel, target.Label), 160),
		DownloadBytes:    counter(parsed.DownloadBytes),
		DiskDeltaBytes:   signedCounter(parsed.DiskDeltaBytes),
		ReusesWeights:    parsed.ReusesWeights,
		RequiresRestart:  parsed.RequiresRestart,
		ReleaseNotes:     clip(strings.TrimSpace(parsed.ReleaseNotes), 500),
	}
	if reason := strings.ToLower(strings.TrimSpace(parsed.BlockedReason)); reason != "" && blockedReasonPattern.MatchString(reason) {
		update.BlockedReason = reason
	}
	return update
}

// upgradeEvent is one localmodels.library-upgrade-event/v1 NDJSON line emitted
// by `localmodels library upgrade --jsonl`, or a fallback library-event/v1 error.
type upgradeEvent struct {
	Schema         string   `json:"schema"`
	Event          string   `json:"event"`
	ModelID        string   `json:"model_id"`
	EngineTag      string   `json:"engine_tag"`
	Step           string   `json:"step"`
	Done           *float64 `json:"done"`
	Total          *float64 `json:"total"`
	BytesPerSecond *float64 `json:"bytes_per_second"`
	DoneBytes      *float64 `json:"done_bytes"`
	TotalBytes     *float64 `json:"total_bytes"`
	DownloadBytes  *float64 `json:"download_bytes"`
	SpeedBps       *float64 `json:"speed_bps"`
	Source         string   `json:"source"`
	OK             *bool    `json:"ok"`
	WasLoaded      *bool    `json:"was_loaded"`
	RolledBack     bool     `json:"rolled_back"`
	RollbackOK     *bool    `json:"rollback_ok"`
	Code           string   `json:"code"`
	ErrorCode      string   `json:"error_code"`
	Error          string   `json:"error"`
	Detail         string   `json:"detail"`
	Reason         string   `json:"reason"`
	RollbackError  string   `json:"rollback_error"`
	Upgraded       []string `json:"upgraded"`
	Failed         []string `json:"failed"`
	Skipped        []string `json:"skipped"`
	RolledBackIDs  []string `json:"-"`
}

func parseUpgradeEvent(line []byte) (upgradeEvent, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return upgradeEvent{}, false
	}
	var raw struct {
		upgradeEvent
		RawRolledBack json.RawMessage `json:"rolled_back"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return upgradeEvent{}, false
	}
	event := raw.upgradeEvent
	if len(raw.RawRolledBack) > 0 {
		var flag bool
		if json.Unmarshal(raw.RawRolledBack, &flag) == nil {
			event.RolledBack = flag
		} else {
			var ids []string
			if json.Unmarshal(raw.RawRolledBack, &ids) == nil {
				event.RolledBackIDs = ids
				event.RolledBack = len(ids) > 0
			}
		}
	}
	if event.Schema == eventSchema {
		if event.Event == "error" {
			return event, true
		}
		return upgradeEvent{}, false
	}
	if event.Schema != upgradeEventSchema {
		return upgradeEvent{}, false
	}
	switch event.Event {
	case "plan", "stage_start", "stage_progress", "stage_done",
		"model_swap_start", "model_step", "model_rollback_start",
		"model_done", "result", "error":
		return event, true
	}
	return upgradeEvent{}, false
}

func (e upgradeEvent) doneValue() uint64 {
	if e.Done != nil {
		return bytesValue(*e.Done)
	}
	if e.DoneBytes != nil {
		return bytesValue(*e.DoneBytes)
	}
	return 0
}

func (e upgradeEvent) totalValue() uint64 {
	if e.Total != nil {
		return bytesValue(*e.Total)
	}
	if e.TotalBytes != nil {
		return bytesValue(*e.TotalBytes)
	}
	if e.DownloadBytes != nil {
		return bytesValue(*e.DownloadBytes)
	}
	return 0
}

func (e upgradeEvent) speedValue() *uint64 {
	if e.BytesPerSecond != nil {
		v := bytesValue(*e.BytesPerSecond)
		return &v
	}
	if e.SpeedBps != nil {
		v := bytesValue(*e.SpeedBps)
		return &v
	}
	return nil
}

func (e upgradeEvent) effectiveCode() string {
	if code := strings.TrimSpace(e.ErrorCode); code != "" {
		return code
	}
	return strings.TrimSpace(e.Code)
}

func (e upgradeEvent) effectiveDetail() string {
	for _, candidate := range []string{e.Detail, e.Error, e.Reason, e.RollbackError} {
		if text := strings.TrimSpace(candidate); text != "" {
			return clip(text, 4000)
		}
	}
	return ""
}

func (e upgradeEvent) refusal() *wire.LocalModelActionRefusal {
	code := e.effectiveCode()
	switch code {
	case "BUSY", CodeModelBusy:
		return &wire.LocalModelActionRefusal{Code: CodeModelBusy, Detail: e.effectiveDetail()}
	case CodeEngineUpgradeUnsupported:
		return &wire.LocalModelActionRefusal{Code: CodeEngineUpgradeUnsupported, Detail: e.effectiveDetail()}
	default:
		if !slices.Contains(errorCodes, code) {
			code = "UNKNOWN_ERROR"
		}
		return &wire.LocalModelActionRefusal{Code: code, Detail: e.effectiveDetail()}
	}
}

func (e upgradeEvent) modelError() *wire.LocalModelError {
	code := e.effectiveCode()
	if !slices.Contains(errorCodes, code) {
		code = "UNKNOWN_ERROR"
	}
	return &wire.LocalModelError{
		Code:   code,
		Detail: e.effectiveDetail(),
	}
}

// errorCauses is the tool's closed set of error causes; a GATEWAY_REGISTRATION_FAILED
// line carries one with the path it names.
var errorCauses = []string{"GATEWAY_HOME_NOT_PRIVATE"}

// cause is the error line's structured fields as the wire carries them on a
// model's error, or nil when the line carries none the contract knows.
func (e libraryEvent) cause() *wire.LocalModelError {
	code := strings.TrimSpace(e.Code)
	if code == "" {
		return nil
	}
	knownCode := slices.Contains(errorCodes, code)
	if !knownCode {
		code = "UNKNOWN_ERROR"
	}
	result := &wire.LocalModelError{Code: code}
	hasFields := false
	if knownCode && slices.Contains(errorCauses, e.Cause) && e.Path != "" {
		result.Cause, result.Path = e.Cause, clip(e.Path, 4096)
		hasFields = true
	}
	if _, _, err := poolKind(e.Pool); err == nil {
		result.Pool = e.Pool
		hasFields = true
	}
	if need := counter(e.NeedBytes); need != nil {
		result.NeedBytes = need
		hasFields = true
	}
	if free := counter(e.FreeBytes); free != nil {
		result.FreeBytes = free
		hasFields = true
	}
	if shortfall := counter(e.ShortfallBytes); shortfall != nil {
		result.ShortfallBytes = shortfall
		hasFields = true
	}
	if e.CanForce != nil {
		canForce := *e.CanForce
		result.CanForce = &canForce
		hasFields = true
	}
	if !hasFields {
		return nil
	}
	return result
}

// sanitizeSafeASCIIEngine accepts a bounded printable ASCII engine token (1..64 bytes).
func sanitizeSafeASCIIEngine(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 64 {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] > 0x7e {
			return ""
		}
	}
	return trimmed
}

func extractRawID(raw json.RawMessage) string {
	var doc struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return clip(strings.TrimSpace(doc.ID), 160)
}

// clip bounds display text to the schema's length in characters.
func clip(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

// clipTail bounds diagnostic tail text to the trailing limit runes so the most
// recent lines (such as a final exception type and message) are preserved.
func clipTail(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[len(runes)-limit:])
}
