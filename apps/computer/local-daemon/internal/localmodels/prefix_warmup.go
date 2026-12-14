package localmodels

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	byokPrefixWarmupTimeout = 90 * time.Second
	byokStrataHealthTimeout = 2 * time.Second
	maxByokHealthBytes      = 64 << 10
)

// PrefixWarmupTarget identifies a loaded local model or loopback BYOK endpoint
// eligible for static system-prompt prefix warm-up and KV pinning.
type PrefixWarmupTarget struct {
	ModelID         string
	PiModel         string
	Engine          string
	EngineLabel     string
	Pool            string
	ContextTokens   uint64
	EndpointBaseURL string
	// Effort optionally pins Pi's --thinking level (for example "none" ->
	// --thinking off) so warmed prefixes match real Pi runs regardless of
	// settings.json defaults.
	Effort string
	// MetaOnly warms only the linger-meta static prefix (skipping
	// linger-alter-ego) for lightweight loopback BYOK warm-ups.
	MetaOnly bool
	// Timeout optionally bounds this warm-up tighter than the runner default.
	Timeout time.Duration
}

type prefixWarmupFingerprint struct {
	ModelID         string
	PiModel         string
	Engine          string
	EngineLabel     string
	Pool            string
	ContextTokens   uint64
	EndpointBaseURL string
	Effort          string
	MetaOnly        bool
	ToolVersion     string
}

type activePrefixWarmup struct {
	fp     prefixWarmupFingerprint
	cancel context.CancelFunc
}

func isPolyStrataEngine(engine string) bool {
	return engine == "polystrata" || engine == "strata"
}

// isLoopbackByokBaseURL reports whether raw is a direct HTTP(S) URL whose host
// is strictly a loopback address (localhost, 127.0.0.0/8, or ::1). Non-loopback
// LAN/public hosts, userinfo, query strings, and fragments are always rejected
// so BYOK prefix warm-up never touches remote paid endpoints.
func isLoopbackByokBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	host := strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isPrivateByokBaseURL reports whether raw is a direct HTTP(S) URL targeting
// loopback or a private network host. Public hosts, userinfo, query strings,
// and fragments are rejected so BYOK prefix warm-up never touches remote paid
// endpoints.
func isPrivateByokBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	_, private, err := ValidateByokURL(trimmed)
	return err == nil && private
}

func byokWarmupEffort(supported []string, contextWindow uint64) string {
	sanitized := sanitizeByokEfforts(supported)
	if len(sanitized) == 1 && sanitized[0] == "none" {
		return ""
	}
	return ByokDefaultReasoningEffort(sanitized, contextWindow)
}

type loopbackStrataHealth int

const (
	loopbackStrataNotReady loopbackStrataHealth = iota
	loopbackStrataReady
	loopbackNotStrata
)

// probePrivateStrataHealth verifies that a loopback or private LAN BYOK
// baseURL is a loaded PolyStrata/Strata server (GET <baseURL>/health returning
// {"service":"strata"}) before sending strata_pin prefill-only warm-up
// requests. Public URLs are unconditionally refused without making any network
// call.
func probePrivateStrataHealth(ctx context.Context, client *http.Client, baseURL, apiKey string) loopbackStrataHealth {
	if !isPrivateByokBaseURL(baseURL) {
		return loopbackNotStrata
	}
	probeCtx, cancel := context.WithTimeout(ctx, byokStrataHealthTimeout)
	defer cancel()
	healthURL := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/health"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return loopbackNotStrata
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", byokUserAgent)
	if trimmedKey := strings.TrimSpace(apiKey); trimmedKey != "" {
		req.Header.Set("Authorization", "Bearer "+trimmedKey)
	}
	// Private-only probe carrying Authorization: always enforce connect-time
	// private IP validation even over HTTPS to prevent DNS rebinding leaks.
	httpClient := byokHTTPClient(client, true, true)
	if client == nil {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return loopbackStrataNotReady
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return loopbackNotStrata
	}
	if resp.StatusCode != http.StatusOK {
		return loopbackStrataNotReady
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxByokHealthBytes+1))
	if err != nil || len(raw) > maxByokHealthBytes {
		return loopbackNotStrata
	}
	var doc struct {
		Service string `json:"service"`
		Loaded  *bool  `json:"loaded"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return loopbackNotStrata
	}
	if !isPolyStrataEngine(strings.ToLower(strings.TrimSpace(doc.Service))) {
		return loopbackNotStrata
	}
	if doc.Loaded != nil && !*doc.Loaded {
		return loopbackStrataNotReady
	}
	return loopbackStrataReady
}

func prefixWarmupFingerprintFor(toolVersion string, target PrefixWarmupTarget) prefixWarmupFingerprint {
	return prefixWarmupFingerprint{
		ModelID:         target.ModelID,
		PiModel:         target.PiModel,
		Engine:          target.Engine,
		EngineLabel:     target.EngineLabel,
		Pool:            target.Pool,
		ContextTokens:   target.ContextTokens,
		EndpointBaseURL: target.EndpointBaseURL,
		Effort:          target.Effort,
		MetaOnly:        target.MetaOnly,
		ToolVersion:     toolVersion,
	}
}

// reconcilePrefixWarmups schedules one-shot background prefix warm-ups for
// loaded PolyStrata models without delaying availability or changing model.State.
func (l *Library) reconcilePrefixWarmups(snapshot *wire.LocalModelsSnapshot) {
	if l.warmupPrefix == nil || !snapshot.Available {
		return
	}
	type pendingWarmup struct {
		target PrefixWarmupTarget
		fp     prefixWarmupFingerprint
	}
	desired := make(map[string]pendingWarmup)
	for i := range snapshot.Models {
		model := &snapshot.Models[i]
		if model.State != "loaded" || !isPolyStrataEngine(model.Engine) || model.PiModel == "" {
			continue
		}
		endpointURL := ""
		if model.Endpoint != nil {
			endpointURL = model.Endpoint.BaseURL
		}
		target := PrefixWarmupTarget{
			ModelID:         model.ID,
			PiModel:         model.PiModel,
			Engine:          model.Engine,
			EngineLabel:     model.EngineLabel,
			Pool:            model.Pool,
			ContextTokens:   effectiveContextTokens(*model),
			EndpointBaseURL: endpointURL,
		}
		desired[model.ID] = pendingWarmup{
			target: target,
			fp:     prefixWarmupFingerprintFor(snapshot.ToolVersion, target),
		}
	}

	l.mu.Lock()
	var invalidated []string
	recordInvalidated := func(piModel string) {
		if piModel != "" && !slices.Contains(invalidated, piModel) {
			invalidated = append(invalidated, piModel)
		}
	}
	for id, fp := range l.prefixWarmed {
		if want, ok := desired[id]; !ok || want.fp != fp {
			delete(l.prefixWarmed, id)
			recordInvalidated(fp.PiModel)
		}
	}
	for id, active := range l.prefixWarmups {
		if want, ok := desired[id]; !ok || active.fp != want.fp {
			active.cancel()
			delete(l.prefixWarmups, id)
			recordInvalidated(active.fp.PiModel)
		}
	}
	for _, piModel := range invalidated {
		l.notifyPrefixWarmupInvalidated(piModel)
	}
	if l.closed || l.ctx.Err() != nil {
		l.mu.Unlock()
		return
	}
	for _, pending := range desired {
		id := pending.target.ModelID
		if warmedFP, ok := l.prefixWarmed[id]; ok && warmedFP == pending.fp {
			continue
		}
		if _, running := l.prefixWarmups[id]; running {
			continue
		}
		l.wg.Add(1)
		warmupCtx, warmupCancel := context.WithCancel(l.ctx)
		active := &activePrefixWarmup{fp: pending.fp, cancel: warmupCancel}
		l.prefixWarmups[id] = active
		go l.runPrefixWarmup(warmupCtx, active, pending.target, pending.fp)
	}
	l.mu.Unlock()
}

func (l *Library) runPrefixWarmup(
	ctx context.Context,
	active *activePrefixWarmup,
	target PrefixWarmupTarget,
	fp prefixWarmupFingerprint,
) {
	defer l.wg.Done()
	defer active.cancel()

	done, err := l.warmupPrefix(ctx, target)

	l.mu.Lock()
	current := l.prefixWarmups[target.ModelID]
	if current == active {
		delete(l.prefixWarmups, target.ModelID)
		if ctx.Err() == nil && !l.closed && (done || err != nil) {
			l.prefixWarmed[target.ModelID] = fp
		}
	}
	l.mu.Unlock()

	if ctx.Err() != nil {
		return
	}
	if err != nil {
		slog.Warn("local_models.prefix_warmup_failed", "model", target.ModelID, "pi_model", target.PiModel, "error", err)
		return
	}
	if done {
		slog.Info("local_models.prefix_warmed", "model", target.ModelID, "pi_model", target.PiModel)
	}
}

func (l *Library) notifyPrefixWarmupInvalidated(piModel string) {
	if l != nil && l.onPrefixWarmupInvalidated != nil {
		l.onPrefixWarmupInvalidated(piModel)
	}
}

func (l *Library) cancelPrefixWarmup(modelID string) {
	if modelID == "" {
		return
	}
	l.mu.Lock()
	l.cancelPrefixWarmupLocked(modelID)
	l.mu.Unlock()
}

func (l *Library) cancelPrefixWarmupLocked(modelID string) {
	if modelID == "" {
		return
	}
	var piModels []string
	if fp, ok := l.prefixWarmed[modelID]; ok {
		if fp.PiModel != "" {
			piModels = append(piModels, fp.PiModel)
		}
		delete(l.prefixWarmed, modelID)
	}
	if active, ok := l.prefixWarmups[modelID]; ok {
		if active.fp.PiModel != "" && !slices.Contains(piModels, active.fp.PiModel) {
			piModels = append(piModels, active.fp.PiModel)
		}
		active.cancel()
		delete(l.prefixWarmups, modelID)
	}
	if len(piModels) == 0 && l.current != nil {
		for i := range l.current.Models {
			if l.current.Models[i].ID == modelID && l.current.Models[i].PiModel != "" {
				piModels = append(piModels, l.current.Models[i].PiModel)
				break
			}
		}
	}
	for _, piModel := range piModels {
		l.notifyPrefixWarmupInvalidated(piModel)
	}
}

func (l *Library) cancelAllPrefixWarmups() {
	l.mu.Lock()
	l.cancelAllPrefixWarmupsLocked()
	l.mu.Unlock()
}

func (l *Library) cancelAllPrefixWarmupsLocked() {
	for id, active := range l.prefixWarmups {
		active.cancel()
		delete(l.prefixWarmups, id)
	}
	clear(l.prefixWarmed)
	l.notifyPrefixWarmupInvalidated("")
}

func (m *ModelSource) notifyPrefixWarmupInvalidated(piModel string) {
	if m != nil && m.onPrefixWarmupInvalidated != nil {
		m.onPrefixWarmupInvalidated(piModel)
	}
}

func (m *ModelSource) cancelByokPrefixWarmupLocked() {
	var invalidated []string
	recordInvalidated := func(piModel string) {
		if piModel != "" && !slices.Contains(invalidated, piModel) {
			invalidated = append(invalidated, piModel)
		}
	}
	if m.byokWarmupActive != nil {
		recordInvalidated(m.byokWarmupActive.fp.PiModel)
		m.byokWarmupActive.cancel()
		m.byokWarmupActive = nil
	}
	if m.byokWarmedFP != nil {
		recordInvalidated(m.byokWarmedFP.PiModel)
		m.byokWarmedFP = nil
	}
	for _, piModel := range invalidated {
		m.notifyPrefixWarmupInvalidated(piModel)
	}
}

// ReconcileByokPrefixWarmup schedules a non-blocking, single-flight,
// cancellable prefix warm-up when the Computer's active model source is a
// loopback PolyStrata BYOK openai-chat endpoint on Pi. Remote and non-loopback
// URLs are never probed or warmed.
func (m *ModelSource) ReconcileByokPrefixWarmup() {
	m.reconcileByokPrefixWarmup(false)
}

func (m *ModelSource) resetAndReconcileByokPrefixWarmup() {
	m.reconcileByokPrefixWarmup(true)
}

func (m *ModelSource) cancelByokPrefixWarmup() {
	if m == nil {
		return
	}
	m.byokWarmupMu.Lock()
	m.cancelByokPrefixWarmupLocked()
	m.byokWarmupMu.Unlock()
}

func (m *ModelSource) reconcileByokPrefixWarmup(forceReset bool) {
	if m == nil || m.warmupPrefix == nil || m.stateDir == "" || m.oneShot {
		return
	}
	overlay := ReadOverlay(m.stateDir)
	if overlay == nil || overlay.Mode != "byok" || overlay.Runtime != "pi" {
		m.cancelByokPrefixWarmup()
		return
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil || creds == nil {
		m.cancelByokPrefixWarmup()
		return
	}
	// Restrict BYOK prefix warm-up to loopback endpoints or private LAN
	// endpoints explicitly identified as PolyStrata, always checked against the
	// real upstream BaseURL (never an in-process proxy).
	if creds.Protocol != "openai-chat" {
		m.cancelByokPrefixWarmup()
		return
	}
	loopback := isLoopbackByokBaseURL(creds.BaseURL)
	privatePolyStrata := isPolyStrataEngine(creds.Engine) && isPrivateByokBaseURL(creds.BaseURL)
	if !loopback && !privatePolyStrata {
		m.cancelByokPrefixWarmup()
		return
	}
	target := PrefixWarmupTarget{
		ModelID:         byokPiProviderID + ":" + creds.ModelID,
		PiModel:         byokPiProviderID + "/" + creds.ModelID,
		Engine:          "polystrata",
		ContextTokens:   creds.ContextWindow,
		EndpointBaseURL: creds.BaseURL,
		Effort:          byokWarmupEffort(creds.SupportedEfforts, creds.ContextWindow),
		// Warm both linger-meta and linger-alter-ego only when effective
		// concurrency is >= 2; single-slot endpoints keep MetaOnly=true so the
		// two prefixes do not evict each other's sole KV slot on 16 GiB Macs.
		MetaOnly: creds.EffectiveConcurrency() < 2,
		Timeout:  byokPrefixWarmupTimeout,
	}
	fp := prefixWarmupFingerprintFor("byok", target)

	m.byokWarmupMu.Lock()
	if m.byokWarmupClosed || m.bgCtx == nil || m.bgCtx.Err() != nil {
		m.byokWarmupMu.Unlock()
		return
	}
	if forceReset {
		m.cancelByokPrefixWarmupLocked()
	}
	if m.byokWarmedFP != nil && *m.byokWarmedFP == fp {
		m.byokWarmupMu.Unlock()
		return
	}
	if m.byokWarmedFP != nil {
		oldPiModel := m.byokWarmedFP.PiModel
		m.byokWarmedFP = nil
		if oldPiModel != "" {
			m.notifyPrefixWarmupInvalidated(oldPiModel)
		}
	}
	if m.byokWarmupActive != nil {
		if m.byokWarmupActive.fp == fp {
			m.byokWarmupMu.Unlock()
			return
		}
		oldPiModel := m.byokWarmupActive.fp.PiModel
		m.byokWarmupActive.cancel()
		m.byokWarmupActive = nil
		if oldPiModel != "" {
			m.notifyPrefixWarmupInvalidated(oldPiModel)
		}
	}
	m.bgWG.Add(1)
	warmupCtx, warmupCancel := context.WithCancel(m.bgCtx)
	active := &activePrefixWarmup{fp: fp, cancel: warmupCancel}
	m.byokWarmupActive = active
	m.byokWarmupMu.Unlock()

	go m.runByokPrefixWarmup(warmupCtx, active, target, creds.APIKey, fp)
}

func (m *ModelSource) runByokPrefixWarmup(
	ctx context.Context,
	active *activePrefixWarmup,
	target PrefixWarmupTarget,
	apiKey string,
	fp prefixWarmupFingerprint,
) {
	defer m.bgWG.Done()
	defer active.cancel()

	health := probePrivateStrataHealth(ctx, m.httpClient, target.EndpointBaseURL, apiKey)
	if ctx.Err() != nil {
		m.clearActiveByokWarmup(active, fp, false)
		return
	}
	switch health {
	case loopbackNotStrata:
		m.clearActiveByokWarmup(active, fp, true)
		return
	case loopbackStrataNotReady:
		m.clearActiveByokWarmup(active, fp, false)
		return
	}

	done, err := m.warmupPrefix(ctx, target)
	markDone := ctx.Err() == nil && (done || err != nil)
	m.clearActiveByokWarmup(active, fp, markDone)

	if ctx.Err() != nil {
		return
	}
	if err != nil {
		slog.Warn("local_models.byok_prefix_warmup_failed", "pi_model", target.PiModel, "error", err)
		return
	}
	if done {
		slog.Info("local_models.byok_prefix_warmed", "pi_model", target.PiModel, "context_tokens", target.ContextTokens, "effort", target.Effort)
	}
}

func (m *ModelSource) clearActiveByokWarmup(active *activePrefixWarmup, fp prefixWarmupFingerprint, markDone bool) {
	m.byokWarmupMu.Lock()
	if m.byokWarmupActive == active {
		m.byokWarmupActive = nil
		if markDone && !m.byokWarmupClosed {
			fpCopy := fp
			m.byokWarmedFP = &fpCopy
		}
	}
	m.byokWarmupMu.Unlock()
}
