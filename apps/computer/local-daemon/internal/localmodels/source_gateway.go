package localmodels

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// gatewayHealthTimeout bounds loopback health checks against local inference
// servers.
const gatewayHealthTimeout = 2 * time.Second

// byokBackfillTimeout bounds one asynchronous legacy BYOK metadata backfill
// sequence (/props thinking control + streaming json_schema probe) off the
// active turn critical path.
const byokBackfillTimeout = byokLlamaPropsTimeout + byokNativeSchemaProbeTimeout + 2*time.Second

const (
	// byokBackfillInitialBackoff and byokBackfillMaxBackoff bound per-endpoint
	// exponential cooldown after transient BYOK backfill probe failures so
	// slow or failing endpoints are not re-probed on every user turn.
	byokBackfillInitialBackoff = 30 * time.Second
	byokBackfillMaxBackoff     = 15 * time.Minute
)

type byokBackfillBackoff struct {
	failures  int
	nextRetry time.Time
}

func (m *ModelSource) currentTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func byokBackfillBackoffDelay(failures int) time.Duration {
	if failures <= 1 {
		return byokBackfillInitialBackoff
	}
	shift := min(failures-1, 5)
	delay := byokBackfillInitialBackoff << shift
	if delay > byokBackfillMaxBackoff {
		return byokBackfillMaxBackoff
	}
	return delay
}

// GatewayMode names the managed model source mode runtimeType reaches its
// model through, "local" or "byok", read from the saved source; it is empty
// when runtimeType reaches its vendor subscription directly. Only Pi uses a
// Daemon-managed source.
func (m *ModelSource) GatewayMode(runtimeType string) string {
	if m.stateDir == "" || runtimeType != "pi" {
		return ""
	}
	overlay := ReadOverlay(m.stateDir)
	if overlay == nil || (overlay.Mode != "local" && overlay.Mode != "byok") ||
		!GatewayRuntime(overlay.Environment, m.stateDir, runtimeType) {
		return ""
	}
	return overlay.Mode
}

// ReconcileOnStartup scrubs legacy Bifrost-era CODEX_HOME/CLAUDE_CONFIG_DIR
// overrides and stale gateway URLs from model-source.json for both BYOK and
// local modes, migrates Pi into the unified pi-home profile, and binds the
// in-process path proxy when saved BYOK credentials use a non-standard custom
// path. Returns true when model-source.json changed.
func (m *ModelSource) ReconcileOnStartup(ctx context.Context) bool {
	if m.stateDir == "" || m.oneShot {
		return false
	}
	before := ReadOverlay(m.stateDir)
	if err := m.EnsureGateway(ctx, "pi"); err != nil {
		slog.Warn("model_source.startup_reconcile_failed", "error", err)
	}
	if before != nil && before.Mode == "subscription" && before.NeedsCleanup {
		m.mu.Lock()
		current := ReadOverlay(m.stateDir)
		if current != nil && current.Mode == "subscription" && current.NeedsCleanup {
			previousPaths := m.readExecutableRuntimePaths()
			if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
				Schema:       modelSourceSchema,
				Mode:         "subscription",
				Runtime:      current.Runtime,
				RuntimeModel: "",
				GatewayURL:   nil,
				Environment:  map[string]string{},
				RuntimePaths: previousPaths,
			}); err != nil {
				slog.Warn("model_source.startup_subscription_cleanup_failed", "error", err)
			}
		}
		m.mu.Unlock()
	}
	if before != nil && before.Mode == "local" && (before.NeedsCleanup || NormalizeLocalPiModel(before.RuntimeModel) != before.RuntimeModel) {
		m.mu.Lock()
		current := ReadOverlay(m.stateDir)
		if current != nil && current.Mode == "local" {
			normalizedModel := NormalizeLocalPiModel(current.RuntimeModel)
			if current.NeedsCleanup || normalizedModel != current.RuntimeModel {
				previousPaths := m.readExecutableRuntimePaths()
				if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
					Schema:       modelSourceSchema,
					Mode:         "local",
					Runtime:      "pi",
					RuntimeModel: normalizedModel,
					GatewayURL:   nil,
					Environment:  map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(m.stateDir)},
					RuntimePaths: previousPaths,
				}); err != nil {
					slog.Warn("model_source.startup_local_cleanup_failed", "error", err)
				}
			}
		}
		m.mu.Unlock()
	}
	after := ReadOverlay(m.stateDir)
	if before == nil || after == nil {
		return before != after
	}
	return before.NeedsCleanup != after.NeedsCleanup ||
		before.Runtime != after.Runtime ||
		before.RuntimeModel != after.RuntimeModel ||
		before.GatewayURL != after.GatewayURL ||
		before.Environment["PI_CODING_AGENT_DIR"] != after.Environment["PI_CODING_AGENT_DIR"]
}

func shouldRefreshByokMetadataOnStartup(creds ByokCredentials) bool {
	_, private, err := ValidateByokURL(creds.BaseURL)
	if err != nil || !private {
		return false
	}
	return true
}

// StartStartupByokMetadataRefresh launches a non-blocking, bounded GET /models,
// /v1/status, and /props re-probe on daemon startup when the active model
// source is a private/local BYOK endpoint so existing installations pick up
// supported_efforts, max_model_len, serving slot count changes (for example
// PolyStrata --parallel updates), engine identity, and structured-output
// capabilities automatically without re-saving BYOK settings. When metadata
// changes, it persists byok.json + models.json, calls onUpdated, and
// reconciles BYOK prefix warm-up.
func (m *ModelSource) StartStartupByokMetadataRefresh(ctx context.Context, onUpdated func()) {
	if m == nil || m.stateDir == "" || m.oneShot {
		return
	}
	overlay := ReadOverlay(m.stateDir)
	if overlay == nil || overlay.Mode != "byok" {
		return
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil || !shouldRefreshByokMetadataOnStartup(*creds) {
		return
	}
	m.mu.Lock()
	if m.closed || m.bgCtx == nil || m.bgCtx.Err() != nil {
		m.mu.Unlock()
		return
	}
	expectedGen := m.byokGeneration
	bgCtx := m.bgCtx
	m.bgWG.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.bgWG.Done()
		runCtx, cancel := context.WithTimeout(bgCtx, byokStartupMetadataTimeout)
		defer cancel()
		if ctx != nil {
			stopWatch := context.AfterFunc(ctx, cancel)
			defer stopWatch()
		}
		if m.refreshByokMetadataWithGen(runCtx, expectedGen) {
			if onUpdated != nil {
				onUpdated()
			}
			m.ReconcileByokPrefixWarmup()
		}
	}()
}

// RefreshByokMetadata performs a read-only GET /models lookup for saved BYOK
// credentials and atomically persists newly discovered supported_efforts and
// non-explicit context_window updates into byok.json and Pi's models.json.
// Returns true when persisted metadata changed.
func (m *ModelSource) RefreshByokMetadata(ctx context.Context) bool {
	if m == nil || m.stateDir == "" || m.oneShot {
		return false
	}
	m.mu.Lock()
	expectedGen := m.byokGeneration
	m.mu.Unlock()
	return m.refreshByokMetadataWithGen(ctx, expectedGen)
}

func (m *ModelSource) refreshByokMetadataWithGen(ctx context.Context, expectedGen uint64) bool {
	if m == nil || m.stateDir == "" || m.oneShot {
		return false
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil {
		return false
	}
	baseURL, private, err := ValidateByokURL(creds.BaseURL)
	if err != nil {
		return false
	}
	endpoint := ByokEndpoint{
		BaseURL:               baseURL,
		Path:                  creds.Path,
		Endpoint:              creds.Endpoint,
		Protocol:              creds.Protocol,
		APIKey:                creds.APIKey,
		ModelID:               creds.ModelID,
		ContextWindow:         creds.ContextWindow,
		ExplicitContextWindow: creds.ExplicitContextWindow,
		SupportedEfforts:      slices.Clone(creds.SupportedEfforts),
		Concurrency:           creds.Concurrency,
		Private:               private,
	}
	probeCtx, cancel := context.WithTimeout(ctx, byokStartupMetadataTimeout)
	defer cancel()

	var foundWindow uint64
	var foundEfforts []string
	if _, listed, listErr := fetchByokListedModels(probeCtx, m.httpClient, endpoint); listErr == nil {
		foundWindow, foundEfforts = byokListedModelMetadata(listed, creds.ModelID)
	}

	var foundSlots uint64
	foundEngine := ""
	foundNativeJSONSchema := ""
	foundThinkingControl := ""
	foundThinkingFromStatus := false
	if private {
		wantSlots := creds.Concurrency < minByokConcurrency
		if statusInfo, ok := fetchPolyStrataStatus(probeCtx, m.httpClient, endpoint.BaseURL+endpoint.Path, endpoint.APIKey, private); ok {
			if statusInfo.Engine != "" {
				foundEngine = statusInfo.Engine
			}
			if wantSlots && statusInfo.ServingSlots > 0 {
				foundSlots = statusInfo.ServingSlots
			}
			if creds.Protocol == "openai-chat" {
				if detected := statusInfo.nativeJSONSchemaSupport(); detected != "" {
					foundNativeJSONSchema = detected
				}
				if statusInfo.ThinkingControl != "" {
					foundThinkingControl = statusInfo.ThinkingControl
					foundThinkingFromStatus = true
				}
			}
		}
		wantLlamaThinking := creds.Protocol == "openai-chat" && creds.ThinkingControl == "" && foundThinkingControl == ""
		if (wantSlots && foundSlots == 0) || wantLlamaThinking {
			if doc, definitiveNonLlama := fetchLlamaPropsDoc(probeCtx, m.httpClient, endpoint.BaseURL+endpoint.Path, endpoint.APIKey, private); doc != nil {
				if wantSlots && foundSlots == 0 {
					foundSlots = extractLlamaPropsSlots(doc, maxByokConcurrency)
				}
				if wantLlamaThinking {
					if detected := classifyLlamaPropsThinkingControl(doc); detected != "" {
						foundThinkingControl = detected
					} else {
						foundThinkingControl = piThinkingControlNone
					}
				}
			} else if wantLlamaThinking && definitiveNonLlama {
				foundThinkingControl = piThinkingControlNone
			}
		}
	}

	if len(foundEfforts) == 0 &&
		(creds.ExplicitContextWindow || foundWindow == 0) &&
		foundSlots == 0 &&
		foundEngine == "" &&
		foundNativeJSONSchema == "" &&
		foundThinkingControl == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || m.closed || m.byokGeneration != expectedGen {
		return false
	}
	current, err := LoadByokCredentials(m.stateDir)
	if err != nil || current == nil {
		return false
	}
	// Abort if Apply switched BYOK to a different endpoint or model while the
	// background metadata probes were in flight.
	if current.Protocol != creds.Protocol ||
		current.BaseURL != creds.BaseURL ||
		current.Path != creds.Path ||
		current.Endpoint != creds.Endpoint ||
		current.ModelID != creds.ModelID {
		return false
	}
	updated := *current
	changed := false
	if len(foundEfforts) > 0 && !slices.Equal(updated.SupportedEfforts, foundEfforts) {
		updated.SupportedEfforts = slices.Clone(foundEfforts)
		changed = true
	}
	if !updated.ExplicitContextWindow && foundWindow > 0 && updated.ContextWindow != foundWindow {
		updated.ContextWindow = foundWindow
		changed = true
	}
	if updated.Concurrency < minByokConcurrency && foundSlots > 0 && updated.ProbedSlots != foundSlots {
		updated.ProbedSlots = foundSlots
		changed = true
	}
	if foundEngine != "" && updated.Engine != foundEngine {
		updated.Engine = foundEngine
		changed = true
	}
	if foundThinkingControl != "" && updated.ThinkingControl != foundThinkingControl &&
		(foundThinkingFromStatus || updated.ThinkingControl == "") {
		updated.ThinkingControl = foundThinkingControl
		changed = true
	}
	if foundNativeJSONSchema != "" &&
		(updated.NativeJSONSchema != foundNativeJSONSchema ||
			updated.NativeJSONSchemaProbeVersion != byokNativeJSONSchemaProbeVersion) {
		updated.NativeJSONSchema = foundNativeJSONSchema
		updated.NativeJSONSchemaProbeVersion = byokNativeJSONSchemaProbeVersion
		changed = true
	}
	if !changed {
		return false
	}
	_, err = m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		if saveErr := SaveByokCredentials(m.stateDir, updated); saveErr != nil {
			return wire.ModelSourceStatus{}, saveErr
		}
		overlay := ReadOverlay(m.stateDir)
		if overlay != nil && overlay.Mode == "byok" {
			return m.materializeByokLocked(updated, m.readExecutableRuntimePaths())
		}
		resolvedBaseURL, resolvedAPI, _, targetErr := m.ensureByokTargetLocked(updated)
		if targetErr != nil {
			return wire.ModelSourceStatus{}, targetErr
		}
		if _, _, syncErr := SyncByokProviderOnly(m.stateDir, updated, resolvedBaseURL, resolvedAPI); syncErr != nil {
			return wire.ModelSourceStatus{}, syncErr
		}
		return wire.ModelSourceStatus{}, nil
	})
	if err != nil {
		slog.Warn("model_source.byok_metadata_refresh_failed", "error", err)
		return false
	}
	slog.Info("model_source.byok_metadata_refreshed",
		"model_id", updated.ModelID,
		"context_window", updated.ContextWindow,
		"supported_efforts", updated.SupportedEfforts,
		"probed_slots", updated.ProbedSlots,
		"engine", updated.Engine,
		"native_json_schema", updated.NativeJSONSchema,
	)
	return true
}

// EnsureGateway ensures the saved BYOK provider is materialized inside Pi's
// unified managed profile and, when a custom non-standard endpoint path
// requires the in-process loopback path-rewriting proxy, ensures that proxy is
// running. It operates only on Pi and never affects external subscription
// Runtimes (Codex, Claude, Antigravity).
func (m *ModelSource) EnsureGateway(ctx context.Context, runtimeType string) error {
	return m.EnsureGatewayForModel(ctx, runtimeType, "")
}

// EnsureGatewayForModel behaves like EnsureGateway and additionally ensures an
// explicitly requested `localmodels-byok/*` model is materialized (with any
// custom-path loopback proxy running) even when the Computer's primary source
// mode is `subscription`, without changing `settings.json`'s default provider.
func (m *ModelSource) EnsureGatewayForModel(ctx context.Context, runtimeType, model string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.stateDir == "" || m.oneShot || runtimeType != "pi" {
		return nil
	}
	explicitByok := IsByokRuntimeModel(model)
	overlay := ReadOverlay(m.stateDir)
	if overlay != nil && overlay.Mode == "subscription" && !explicitByok {
		return nil
	}
	isByokMode := overlay != nil && overlay.Mode == "byok"
	// Snapshot byokGeneration before loading credentials so a concurrent Apply
	// cannot cause a stale pre-Apply snapshot to inherit the newer generation.
	m.mu.Lock()
	expectedByokGen := m.byokGeneration
	m.mu.Unlock()
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil {
		if !isByokMode && !explicitByok {
			slog.Warn("local_models.byok_secondary_sync_failed", "error", err)
			return nil
		}
		return err
	}
	if creds == nil {
		return nil
	}
	// Schedule legacy BYOK metadata backfill asynchronously so the active user
	// message -> provider_ready path never blocks on remote probe round trips.
	if m.needsByokThinkingBackfill(*creds) || m.needsByokNativeJSONSchemaBackfill(*creds) {
		m.scheduleByokBackfill(*creds, expectedByokGen)
	}
	piBaseURL, piAPI, direct := DirectPiByokTarget(*creds)
	expectedModel := byokPiProviderID + "/" + creds.ModelID
	piDir := ManagedPiDir(m.stateDir)
	if isByokMode {
		if !overlay.NeedsCleanup && direct && overlay.Runtime == "pi" && overlay.GatewayURL == "" &&
			overlay.RuntimeModel == expectedModel && overlay.Environment["PI_CODING_AGENT_DIR"] == piDir &&
			managedPiMatchesByok(m.stateDir, *creds, piBaseURL, piAPI) {
			return nil
		}
	} else if direct && managedPiMatchesByok(m.stateDir, *creds, piBaseURL, piAPI) {
		return nil
	}

	if m.waiting != nil {
		m.waiting()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	overlay = ReadOverlay(m.stateDir)
	if overlay != nil && overlay.Mode == "subscription" && !explicitByok {
		return nil
	}
	isByokMode = overlay != nil && overlay.Mode == "byok"
	creds, err = LoadByokCredentials(m.stateDir)
	if err != nil {
		if !isByokMode && !explicitByok {
			slog.Warn("local_models.byok_secondary_sync_failed", "error", err)
			return nil
		}
		return err
	}
	if creds == nil {
		return nil
	}
	piBaseURL, piAPI, direct = DirectPiByokTarget(*creds)
	expectedModel = byokPiProviderID + "/" + creds.ModelID
	if isByokMode {
		if !overlay.NeedsCleanup && direct && overlay.Runtime == "pi" && overlay.GatewayURL == "" &&
			overlay.RuntimeModel == expectedModel && overlay.Environment["PI_CODING_AGENT_DIR"] == piDir &&
			managedPiMatchesByok(m.stateDir, *creds, piBaseURL, piAPI) {
			return nil
		}
		if !overlay.NeedsCleanup && !direct && m.byokProxy != nil && m.byokProxy.Matches(*creds) &&
			overlay.Runtime == "pi" && overlay.GatewayURL == m.byokProxy.GatewayURL() &&
			overlay.RuntimeModel == expectedModel && overlay.Environment["PI_CODING_AGENT_DIR"] == piDir &&
			managedPiMatchesByok(m.stateDir, *creds, m.byokProxy.PiBaseURL(creds.Protocol), piAPI) {
			return nil
		}
		previousPaths := m.readExecutableRuntimePaths()
		_, err = m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
			return m.materializeByokLocked(*creds, previousPaths)
		})
		return err
	}

	// Local, subscription (explicit BYOK model), or uninitialized mode: keep the
	// saved BYOK provider and any custom-path loopback proxy materialized inside
	// Pi's unified models.json without overwriting model-source.json or
	// settings.json's default. Only fail the call when it explicitly targeted BYOK.
	if direct && managedPiMatchesByok(m.stateDir, *creds, piBaseURL, piAPI) {
		return nil
	}
	if !direct && m.byokProxy != nil && m.byokProxy.Matches(*creds) &&
		managedPiMatchesByok(m.stateDir, *creds, m.byokProxy.PiBaseURL(creds.Protocol), piAPI) {
		return nil
	}
	resolvedBaseURL, resolvedAPI, _, err := m.ensureByokTargetLocked(*creds)
	if err != nil {
		if explicitByok {
			return err
		}
		slog.Warn("local_models.byok_secondary_sync_failed", "error", err)
		return nil
	}
	if _, err = m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		_, _, syncErr := SyncByokProviderOnly(m.stateDir, *creds, resolvedBaseURL, resolvedAPI)
		return wire.ModelSourceStatus{}, syncErr
	}); err != nil {
		if explicitByok {
			return err
		}
		slog.Warn("local_models.byok_secondary_sync_failed", "error", err)
	}
	return nil
}

func (m *ModelSource) scheduleByokBackfill(snapshot ByokCredentials, expectedGen uint64) {
	endpointKey := byokNativeSchemaProbeKey(snapshot)
	m.mu.Lock()
	if m.closed || m.byokGeneration != expectedGen {
		m.mu.Unlock()
		return
	}
	if backoff, ok := m.byokBackfillCooldown[endpointKey]; ok && m.currentTime().Before(backoff.nextRetry) {
		m.mu.Unlock()
		return
	}
	if m.bgCtx == nil {
		m.bgCtx, m.bgCancel = context.WithCancel(context.Background())
	}
	if m.byokBackfillActive == nil {
		m.byokBackfillActive = make(map[string]uint64)
	}
	gen := expectedGen
	if activeGen, active := m.byokBackfillActive[endpointKey]; active && activeGen == gen {
		m.mu.Unlock()
		return
	}
	m.byokBackfillActive[endpointKey] = gen
	bgCtx := m.bgCtx
	m.bgWG.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.bgWG.Done()
		runCtx, cancel := context.WithTimeout(bgCtx, byokBackfillTimeout)
		transientFailure := m.runByokBackfill(runCtx, snapshot, gen)
		cancel()

		m.mu.Lock()
		if activeGen, ok := m.byokBackfillActive[endpointKey]; ok && activeGen == gen {
			delete(m.byokBackfillActive, endpointKey)
		}
		if m.byokGeneration == gen && !m.closed {
			if transientFailure {
				if m.byokBackfillCooldown == nil {
					m.byokBackfillCooldown = make(map[string]byokBackfillBackoff)
				}
				failures := m.byokBackfillCooldown[endpointKey].failures + 1
				m.byokBackfillCooldown[endpointKey] = byokBackfillBackoff{
					failures:  failures,
					nextRetry: m.currentTime().Add(byokBackfillBackoffDelay(failures)),
				}
			} else {
				delete(m.byokBackfillCooldown, endpointKey)
			}
		}
		m.mu.Unlock()
	}()
}

// waitByokBackfill blocks until all scheduled asynchronous BYOK backfill
// goroutines finish. Used by tests to synchronize without polling sleeps.
func (m *ModelSource) waitByokBackfill() {
	m.bgWG.Wait()
}

func (m *ModelSource) runByokBackfill(ctx context.Context, snapshot ByokCredentials, expectedGen uint64) bool {
	transientFailure := false
	if m.needsByokThinkingBackfill(snapshot) {
		updated, failed := m.backfillByokThinkingControlWithGen(ctx, snapshot, expectedGen)
		if failed {
			transientFailure = true
		}
		if updated {
			if reloaded, loadErr := LoadByokCredentials(m.stateDir); loadErr == nil && reloaded != nil {
				snapshot = *reloaded
				m.syncByokProfileAfterBackfill(snapshot, expectedGen)
			}
		}
	}
	if m.needsByokNativeJSONSchemaBackfill(snapshot) {
		if _, failed := m.backfillByokNativeJSONSchemaWithGen(ctx, snapshot, expectedGen); failed {
			transientFailure = true
		}
	}
	return transientFailure
}

func (m *ModelSource) syncByokProfileAfterBackfill(snapshot ByokCredentials, expectedGen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.byokGeneration != expectedGen {
		return
	}
	current, err := LoadByokCredentials(m.stateDir)
	if err != nil || current == nil || byokThinkingProbeKey(*current) != byokThinkingProbeKey(snapshot) {
		return
	}
	overlay := ReadOverlay(m.stateDir)
	if overlay != nil && overlay.Mode == "byok" {
		previousPaths := m.readExecutableRuntimePaths()
		if _, err := m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
			return m.materializeByokLocked(*current, previousPaths)
		}); err != nil {
			slog.Warn("local_models.byok_backfill_sync_failed", "error", err)
		}
		return
	}
	if overlay != nil && overlay.Mode == "subscription" {
		if _, ok := readManagedPiModels(ManagedPiDir(m.stateDir))[byokPiProviderID]; !ok {
			return
		}
	}
	resolvedBaseURL, resolvedAPI, _, err := m.ensureByokTargetLocked(*current)
	if err != nil {
		slog.Warn("local_models.byok_backfill_sync_failed", "error", err)
		return
	}
	if _, err := m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		_, _, syncErr := SyncByokProviderOnly(m.stateDir, *current, resolvedBaseURL, resolvedAPI)
		return wire.ModelSourceStatus{}, syncErr
	}); err != nil {
		slog.Warn("local_models.byok_backfill_sync_failed", "error", err)
	}
}

func byokThinkingProbeKey(creds ByokCredentials) string {
	return creds.BaseURL + creds.Path + "|" + creds.ModelID
}

func (m *ModelSource) needsByokThinkingBackfill(creds ByokCredentials) bool {
	if creds.Protocol != "openai-chat" || creds.ThinkingControl != "" {
		return false
	}
	_, private, err := ValidateByokURL(creds.BaseURL)
	if err != nil || !private {
		return false
	}
	m.mu.Lock()
	alreadyProbed := m.byokThinkingProbedKey == byokThinkingProbeKey(creds)
	m.mu.Unlock()
	return !alreadyProbed
}

// backfillByokThinkingControl performs a singleflight-coordinated one-time-per-
// endpoint /props probe for legacy private BYOK credentials saved before
// thinking_control existed, persisting a definitive result to byok.json so
// future runs stay off-network while leaving transient empty failures uncached.
func (m *ModelSource) backfillByokThinkingControl(ctx context.Context, snapshot ByokCredentials) (updated, transientFailure bool) {
	m.mu.Lock()
	gen := m.byokGeneration
	m.mu.Unlock()
	return m.backfillByokThinkingControlWithGen(ctx, snapshot, gen)
}

func (m *ModelSource) backfillByokThinkingControlWithGen(ctx context.Context, snapshot ByokCredentials, expectedGen uint64) (updated, transientFailure bool) {
	probeKey := byokThinkingProbeKey(snapshot)
	_, private, urlErr := ValidateByokURL(snapshot.BaseURL)
	if urlErr != nil || !private {
		return false, false
	}

	m.mu.Lock()
	if m.closed || m.byokGeneration != expectedGen || m.byokThinkingProbedKey == probeKey {
		m.mu.Unlock()
		return false, false
	}
	if waitCh, inFlight := m.byokThinkingInFlight[probeKey]; inFlight {
		m.mu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
		}
		return false, false
	}
	if m.byokThinkingInFlight == nil {
		m.byokThinkingInFlight = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	m.byokThinkingInFlight[probeKey] = done
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.byokThinkingInFlight[probeKey] == done {
			delete(m.byokThinkingInFlight, probeKey)
		}
		m.mu.Unlock()
		close(done)
	}()

	var detected string
	if statusInfo, ok := fetchPolyStrataStatus(ctx, m.httpClient, snapshot.BaseURL+snapshot.Path, snapshot.APIKey, private); ok && statusInfo.ThinkingControl != "" {
		detected = statusInfo.ThinkingControl
	}
	if detected == "" {
		detected = probeLlamaThinkingControl(ctx, m.httpClient, snapshot.BaseURL+snapshot.Path, snapshot.APIKey, private)
	}
	if detected == "" {
		m.mu.Lock()
		if m.byokGeneration == expectedGen && m.byokThinkingProbedKey == probeKey {
			m.byokThinkingProbedKey = ""
		}
		m.mu.Unlock()
		return false, true
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.byokGeneration != expectedGen {
		return false, false
	}
	current, err := LoadByokCredentials(m.stateDir)
	if err != nil || current == nil || byokThinkingProbeKey(*current) != probeKey {
		return false, false
	}
	m.byokThinkingProbedKey = probeKey
	if current.ThinkingControl != "" {
		return false, false
	}
	current.ThinkingControl = detected
	if err := SaveByokCredentials(m.stateDir, *current); err != nil {
		slog.Warn("local_models.byok_thinking_control_save_failed", "error", err)
		return false, false
	}
	return true, false
}

func byokNativeSchemaProbeKey(creds ByokCredentials) string {
	return creds.RequestURL() + "|" + creds.ModelID
}

func (m *ModelSource) needsByokNativeJSONSchemaBackfill(creds ByokCredentials) bool {
	if creds.Protocol != "openai-chat" || !needsByokNativeJSONSchemaReprobe(creds) {
		return false
	}
	_, private, err := ValidateByokURL(creds.BaseURL)
	if err != nil || !private {
		return false
	}
	m.mu.Lock()
	alreadyProbed := m.byokNativeSchemaProbedKey == byokNativeSchemaProbeKey(creds)
	m.mu.Unlock()
	return !alreadyProbed
}

// backfillByokNativeJSONSchema performs a singleflight-coordinated one-time-
// per-endpoint structured output probe for legacy private BYOK credentials
// saved before native_json_schema existed, persisting a definitive result to
// byok.json while leaving transient empty failures uncached.
func (m *ModelSource) backfillByokNativeJSONSchema(ctx context.Context, snapshot ByokCredentials) (updated, transientFailure bool) {
	m.mu.Lock()
	gen := m.byokGeneration
	m.mu.Unlock()
	return m.backfillByokNativeJSONSchemaWithGen(ctx, snapshot, gen)
}

func (m *ModelSource) backfillByokNativeJSONSchemaWithGen(ctx context.Context, snapshot ByokCredentials, expectedGen uint64) (updated, transientFailure bool) {
	probeKey := byokNativeSchemaProbeKey(snapshot)
	_, private, urlErr := ValidateByokURL(snapshot.BaseURL)
	if urlErr != nil || !private {
		return false, false
	}

	m.mu.Lock()
	if m.closed || m.byokGeneration != expectedGen || m.byokNativeSchemaProbedKey == probeKey {
		m.mu.Unlock()
		return false, false
	}
	if waitCh, inFlight := m.byokNativeSchemaInFlight[probeKey]; inFlight {
		m.mu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
		}
		return false, false
	}
	if m.byokNativeSchemaInFlight == nil {
		m.byokNativeSchemaInFlight = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	m.byokNativeSchemaInFlight[probeKey] = done
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.byokNativeSchemaInFlight[probeKey] == done {
			delete(m.byokNativeSchemaInFlight, probeKey)
		}
		m.mu.Unlock()
		close(done)
	}()

	endpoint := ByokEndpoint{
		BaseURL:       snapshot.BaseURL,
		Path:          snapshot.Path,
		Endpoint:      snapshot.Endpoint,
		Protocol:      snapshot.Protocol,
		APIKey:        snapshot.APIKey,
		ModelID:       snapshot.ModelID,
		ContextWindow: snapshot.ContextWindow,
		Private:       private,
	}
	var detected string
	var statusEngine string
	var statusSlots uint64
	if statusInfo, ok := fetchPolyStrataStatus(ctx, m.httpClient, endpoint.BaseURL+endpoint.Path, endpoint.APIKey, private); ok {
		statusEngine = statusInfo.Engine
		statusSlots = statusInfo.ServingSlots
		if detectedStatus := statusInfo.nativeJSONSchemaSupport(); detectedStatus != "" {
			detected = detectedStatus
		}
	}
	if detected == "" {
		detected = probeByokNativeJSONSchema(ctx, m.httpClient, endpoint, snapshot.ThinkingControl)
	}
	if detected == "" {
		m.mu.Lock()
		if m.byokGeneration == expectedGen && m.byokNativeSchemaProbedKey == probeKey {
			m.byokNativeSchemaProbedKey = ""
		}
		m.mu.Unlock()
		return false, true
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.byokGeneration != expectedGen {
		return false, false
	}
	current, err := LoadByokCredentials(m.stateDir)
	if err != nil || current == nil || byokNativeSchemaProbeKey(*current) != probeKey {
		return false, false
	}
	m.byokNativeSchemaProbedKey = probeKey
	if !needsByokNativeJSONSchemaReprobe(*current) {
		return false, false
	}
	current.NativeJSONSchema = detected
	current.NativeJSONSchemaProbeVersion = byokNativeJSONSchemaProbeVersion
	if statusEngine != "" && current.Engine == "" {
		current.Engine = statusEngine
	}
	if current.Concurrency < minByokConcurrency && statusSlots > 0 && current.ProbedSlots == 0 {
		current.ProbedSlots = statusSlots
	}
	if err := SaveByokCredentials(m.stateDir, *current); err != nil {
		slog.Warn("local_models.byok_native_json_schema_save_failed", "error", err)
		return false, false
	}
	return true, false
}

func gatewayAnswers(ctx context.Context, healthURL string) bool {
	requestCtx, cancel := context.WithTimeout(ctx, gatewayHealthTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false
	}
	client := http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusOK
}
