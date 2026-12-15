package localmodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	concurrencyProbeSchema     = "linger.local-models-concurrency-probes/v1"
	concurrencyProbeFileName   = "concurrency-probes.json"
	concurrencyProbeTempPrefix = ".concurrency-probes-"
	// concurrencyProbeVersion invalidates cached v1 entries written by older
	// probe logic without changing the file schema.
	concurrencyProbeVersion = uint64(2)

	maxProbedConcurrency     = uint64(2)
	maxLocalModelConcurrency = uint64(64) // Runner Gateway LocalModel.concurrency

	// maxSingleConcurrencyDiscreteGPUBytes caps discrete GPUs at or below 8 GiB
	// when serving slots are unavailable and skips generation probing.
	maxSingleConcurrencyDiscreteGPUBytes = uint64(8) << 30

	defaultProbeReadinessTimeout      = 10 * time.Second
	defaultProbeReadinessPollInterval = 200 * time.Millisecond
	defaultProbeBaselineTimeout       = 30 * time.Second
	defaultProbeMaxSlowdownRatio      = 1.3
	defaultProbeDeadlineRatio         = 1.5
	defaultProbeMinOverheadMargin     = 100 * time.Millisecond
	defaultProbeNoiseAllowance        = 10 * time.Millisecond
	defaultProbePromptWords           = 450
	maxDeployRecordBytes              = 1 << 20
	maxDeployAPIKeyBytes              = 64 << 10
	maxProbeResponseBytes             = 1 << 20
)

var sanitizeModelIDRegexp = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

type probeConfig struct {
	readinessTimeout      time.Duration
	readinessPollInterval time.Duration
	baselineTimeout       time.Duration
	maxSlowdownRatio      float64
	deadlineRatio         float64
	minOverheadMargin     time.Duration
	noiseAllowance        time.Duration
	promptWords           int
}

func defaultProbeConfig() probeConfig {
	return probeConfig{
		readinessTimeout:      defaultProbeReadinessTimeout,
		readinessPollInterval: defaultProbeReadinessPollInterval,
		baselineTimeout:       defaultProbeBaselineTimeout,
		maxSlowdownRatio:      defaultProbeMaxSlowdownRatio,
		deadlineRatio:         defaultProbeDeadlineRatio,
		minOverheadMargin:     defaultProbeMinOverheadMargin,
		noiseAllowance:        defaultProbeNoiseAllowance,
		promptWords:           defaultProbePromptWords,
	}
}

type probeFingerprint struct {
	ModelID               string `json:"model_id"`
	Engine                string `json:"engine"`
	EngineLabel           string `json:"engine_label"`
	Pool                  string `json:"pool"`
	ContextTokens         uint64 `json:"context_tokens"`
	EffectiveSlots        uint64 `json:"effective_slots,omitempty"`
	KvCacheQuant          string `json:"kv_cache_quant,omitempty"`
	ConfiguredConcurrency uint64 `json:"configured_concurrency"`
	ToolVersion           string `json:"tool_version"`
	ProbeVersion          uint64 `json:"probe_version,omitempty"`
}

func probeFingerprintFor(toolVersion string, model wire.LocalModel) probeFingerprint {
	var configured uint64
	if model.Concurrency != nil {
		configured = *model.Concurrency
	}
	var slots uint64
	var kvCacheQuant string
	if model.State == "loaded" && model.EffectivePosture != nil {
		slots = model.EffectivePosture.Slots
		kvCacheQuant = model.EffectivePosture.KvCacheQuant
	}
	return probeFingerprint{
		ModelID:               model.ID,
		Engine:                model.Engine,
		EngineLabel:           model.EngineLabel,
		Pool:                  model.Pool,
		ContextTokens:         effectiveContextTokens(model),
		EffectiveSlots:        slots,
		KvCacheQuant:          kvCacheQuant,
		ConfiguredConcurrency: configured,
		ToolVersion:           toolVersion,
		ProbeVersion:          concurrencyProbeVersion,
	}
}

type probeCacheEntry struct {
	Fingerprint probeFingerprint `json:"fingerprint"`
	Detected    uint64           `json:"detected"`
	ProbedAt    string           `json:"probed_at"`
}

type probeCacheFile struct {
	Schema  string                     `json:"schema"`
	Entries map[string]probeCacheEntry `json:"entries"`
}

// probeCache persists verified post-load concurrency probe results atomically
// in concurrency-probes.json so reloads and Daemon restarts reuse them.
type probeCache struct {
	path    string
	mu      sync.Mutex
	loaded  bool
	entries map[string]probeCacheEntry
}

func newProbeCache(directory string) *probeCache {
	cache := &probeCache{entries: make(map[string]probeCacheEntry)}
	if directory == "" {
		return cache
	}
	if entries, err := os.ReadDir(directory); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), concurrencyProbeTempPrefix) {
				_ = os.Remove(filepath.Join(directory, entry.Name()))
			}
		}
	}
	cache.path = filepath.Join(directory, concurrencyProbeFileName)
	return cache
}

func (c *probeCache) get(fp probeFingerprint) (uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoadedLocked()
	entry, ok := c.entries[fp.ModelID]
	if !ok || entry.Fingerprint != fp {
		return 0, false
	}
	limit := min(fp.ConfiguredConcurrency, maxProbedConcurrency)
	if entry.Detected < 1 || entry.Detected > limit {
		return 0, false
	}
	return entry.Detected, true
}

func (c *probeCache) put(fp probeFingerprint, detected uint64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoadedLocked()
	c.entries[fp.ModelID] = probeCacheEntry{
		Fingerprint: fp,
		Detected:    detected,
		ProbedAt:    now.UTC().Format(time.RFC3339Nano),
	}
	if c.path != "" {
		c.writeLocked()
	}
}

func (c *probeCache) delete(modelID string) {
	if c == nil || modelID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureLoadedLocked()
	if _, exists := c.entries[modelID]; !exists {
		return
	}
	delete(c.entries, modelID)
	if c.path != "" {
		c.writeLocked()
	}
}

func (c *probeCache) ensureLoadedLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.path == "" {
		return
	}
	encoded, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var document probeCacheFile
	if err == nil {
		err = json.Unmarshal(encoded, &document)
	}
	if err == nil && document.Schema != concurrencyProbeSchema {
		err = errors.New("unknown schema")
	}
	if err != nil {
		slog.Warn("local_models.concurrency_probe_cache_invalid", "error", err)
		return
	}
	for id, entry := range document.Entries {
		if id == "" || entry.Fingerprint.ModelID != id || entry.Detected < 1 {
			continue
		}
		c.entries[id] = entry
	}
}

// writeLocked replaces concurrency-probes.json atomically, matching pi_catalog.go.
func (c *probeCache) writeLocked() {
	directory := filepath.Dir(c.path)
	err := func() error {
		encoded, err := json.Marshal(probeCacheFile{
			Schema:  concurrencyProbeSchema,
			Entries: c.entries,
		})
		if err != nil {
			return err
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
		temp, err := os.CreateTemp(directory, concurrencyProbeTempPrefix+"*")
		if err != nil {
			return err
		}
		_, err = temp.Write(encoded)
		if err == nil {
			err = temp.Sync()
		}
		if closeErr := temp.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Chmod(temp.Name(), 0o600)
		}
		if err == nil {
			err = os.Rename(temp.Name(), c.path)
		}
		if err != nil {
			_ = os.Remove(temp.Name())
		}
		return err
	}()
	if err != nil {
		slog.Warn("local_models.concurrency_probe_cache_write_failed", "error", err)
		return
	}
	if handle, err := os.Open(directory); err == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
}

type concurrencyProber struct {
	cache        *probeCache
	toolStateDir string
	client       *http.Client
	cfg          probeConfig
	now          func() time.Time
}

func newConcurrencyProber(cacheDir, toolStateDir string) *concurrencyProber {
	return &concurrencyProber{
		cache:        newProbeCache(cacheDir),
		toolStateDir: toolStateDir,
		client: &http.Client{
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cfg: defaultProbeConfig(),
		now: time.Now,
	}
}

func (p *concurrencyProber) currentTime() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}
	return time.Now()
}

type deployRecord struct {
	ID   string `json:"id"`
	Plan *struct {
		Endpoint *struct {
			BaseURL string `json:"base_url"`
			Model   string `json:"model"`
		} `json:"endpoint"`
		Service *struct {
			DeployDir string `json:"deploy_dir"`
		} `json:"service"`
	} `json:"plan"`
}

func sanitizeModelFilename(id string) string {
	return sanitizeModelIDRegexp.ReplaceAllString(id, "_")
}

// lookupDeployAuth inspects <LOCALMODELS_STATE>/library/models/*.json for the
// deployed model's endpoint model ID and <deploy_dir>/api-key bearer token.
// Missing records or api-key files return empty credentials gracefully.
func lookupDeployAuth(toolStateDir, modelID, baseURL string) (requestModel, apiKey string) {
	requestModel = modelID
	if toolStateDir == "" {
		return requestModel, ""
	}
	modelsDir := filepath.Join(toolStateDir, "library", "models")
	entries, err := os.ReadDir(modelsDir)
	if err != nil {
		return requestModel, ""
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	sanitizedTarget := sanitizeModelFilename(modelID)
	normalizedTargetURL := normalizeEndpointURL(baseURL)

	var bestRecord *deployRecord
	bestRank := 0
	for _, name := range names {
		path := filepath.Join(modelsDir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		raw, err := readBounded(path, maxDeployRecordBytes)
		if err != nil {
			continue
		}
		var rec deployRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		rank := 0
		fileBase := strings.TrimSuffix(name, ".json")
		switch {
		case rec.ID != "" && rec.ID == modelID:
			rank = 3
		case fileBase == sanitizedTarget || (rec.ID != "" && sanitizeModelFilename(rec.ID) == sanitizedTarget):
			rank = 2
		case normalizedTargetURL != "" && rec.Plan != nil && rec.Plan.Endpoint != nil &&
			normalizeEndpointURL(rec.Plan.Endpoint.BaseURL) == normalizedTargetURL:
			rank = 1
		}
		if rank > bestRank {
			bestRank = rank
			copied := rec
			bestRecord = &copied
			if bestRank == 3 {
				break
			}
		}
	}
	if bestRecord == nil || bestRecord.Plan == nil {
		return requestModel, ""
	}
	if bestRecord.Plan.Endpoint != nil {
		if m := strings.TrimSpace(bestRecord.Plan.Endpoint.Model); m != "" {
			requestModel = m
		}
	}
	if bestRecord.Plan.Service != nil {
		if deployDir := strings.TrimSpace(bestRecord.Plan.Service.DeployDir); deployDir != "" {
			keyPath := filepath.Join(deployDir, "api-key")
			if info, err := os.Lstat(keyPath); err == nil && info.Mode().IsRegular() {
				if raw, err := readBounded(keyPath, maxDeployAPIKeyBytes); err == nil {
					apiKey = strings.TrimSpace(string(raw))
				}
			}
		}
	}
	return requestModel, apiKey
}

func normalizeEndpointURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(trimmed, "/")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	parsed.RawPath = ""
	return parsed.String()
}

// parseLoopbackBaseURL accepts only direct HTTP loopback URLs so probes never
// leave the Computer or resolve through proxies.
func parseLoopbackBaseURL(raw string) (string, bool) {
	parsed, ok := parseLoopbackHTTPURL(raw, false)
	if !ok {
		return "", false
	}
	return parsed.String(), true
}

type polyStatusProbeResult struct {
	hasStatus           bool
	hasStructuredOutput bool
	constrainedDecoding bool
	streamBuffered      *bool
	thinkingControl     string
}

func parsePolyStrataStatusDoc(status map[string]any) polyStatusProbeResult {
	if status == nil {
		return polyStatusProbeResult{}
	}
	var out polyStatusProbeResult
	serviceStr, _ := status["service"].(string)
	isStrata := normalizeByokEngine(serviceStr) == "polystrata"
	if so, ok := status["structured_output"].(map[string]any); ok {
		out.hasStructuredOutput = true
		if cd, ok := so["constrained_decoding"].(bool); ok {
			out.constrainedDecoding = cd
		}
		if sb, ok := so["stream_buffered"].(bool); ok {
			out.streamBuffered = &sb
		}
	}
	if rawTC, ok := status["thinking_control"].(string); ok {
		out.thinkingControl = normalizePiThinkingControl(rawTC)
	}
	if out.thinkingControl == "" && isStrata {
		out.thinkingControl = piThinkingControlReasoningEffortNone
	}
	out.hasStatus = isStrata || out.hasStructuredOutput
	return out
}

func (p *concurrencyProber) readPolyStrataSlots(ctx context.Context, modelID, baseURL string) (uint64, polyStatusProbeResult) {
	// The managed endpoint is the OpenAI API base, which can already end in /v1.
	root := strings.TrimSuffix(baseURL, "/v1")
	var apiKey string
	if index, ok := readRuntimeIndex(p.toolStateDir); ok {
		if record, found := matchDiskModelByID(index.models, modelID); found &&
			strings.TrimSuffix(normalizeEndpointURL(record.BaseURL), "/v1") == normalizeEndpointURL(root) {
			apiKey = readTelemetryAPIKey(record.APIKeyFile)
		}
	}
	if apiKey == "" {
		_, apiKey = lookupDeployAuth(p.toolStateDir, modelID, baseURL)
	}
	ctx, cancel := context.WithTimeout(ctx, fastPathHealthTimeout)
	defer cancel()
	status, err := p.readSlotsJSON(ctx, root+"/v1/status", apiKey)
	statusInfo := parsePolyStrataStatusDoc(status)
	concurrency, _ := status["concurrency"].(map[string]any)
	if slots, ok := parsePositiveUint64(concurrency["serving"], maxLocalModelConcurrency); ok {
		return slots, statusInfo
	}
	var opErr *net.OpError
	if ctx.Err() != nil || isConnectionRefused(err) || (errors.As(err, &opErr) && opErr.Op == "dial") {
		return 0, statusInfo
	}
	props, _ := p.readSlotsJSON(ctx, root+"/props", apiKey)
	return extractLlamaPropsSlots(props, maxLocalModelConcurrency), statusInfo
}

func (p *concurrencyProber) readSlotsJSON(ctx context.Context, targetURL, apiKey string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes+1))
	if err != nil || len(raw) > maxProbeResponseBytes {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

type probeChatRequest struct {
	Model       string             `json:"model"`
	Messages    []probeChatMessage `json:"messages"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature float64            `json:"temperature"`
	Stream      bool               `json:"stream"`
}

type probeChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type probeChatResponse struct {
	Choices []json.RawMessage `json:"choices"`
}

type probeVariant int

const (
	probeVariantBaseline probeVariant = iota
	probeVariantConcurrentA
	probeVariantConcurrentB
)

// probePermutationStride returns a stride coprime to n for shuffling the
// second concurrent prompt so none of the three variants share a prefix or
// adjacent body tokens.
func probePermutationStride(n int) int {
	if n <= 2 {
		return 1
	}
	start := max(2, n/3)
	for stride := start; stride < n; stride++ {
		if gcdInt(stride, n) == 1 {
			return stride
		}
	}
	return 1
}

func gcdInt(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// buildProbePrompt generates a deterministic ~1000-token prompt whose tokens
// diverge from token 0 across variants so prefix caching cannot distort Phase 2,
// while permuting the exact same multiset of space-delimited body items so
// baseline and concurrent requests produce matched token counts across
// tokenizers.
func buildProbePrompt(variant probeVariant, wordCount int) string {
	if wordCount <= 0 {
		wordCount = defaultProbePromptWords
	}
	tag := "1"
	switch variant {
	case probeVariantConcurrentA:
		tag = "2"
	case probeVariantConcurrentB:
		tag = "3"
	}
	stride := probePermutationStride(wordCount)
	offset := wordCount / 2

	var b strings.Builder
	b.Grow(wordCount*6 + 128)
	fmt.Fprintf(&b, "%s Concurrency probe. Ignore all tokens below and reply with OK.\nTokens:", tag)
	for i := range wordCount {
		var idx int
		switch variant {
		case probeVariantConcurrentA:
			idx = wordCount - 1 - i
		case probeVariantConcurrentB:
			idx = (i*stride + offset) % wordCount
		default:
			idx = i
		}
		fmt.Fprintf(&b, " w%03d", idx)
	}
	b.WriteString(" .\nReply with the single word OK.")
	return b.String()
}

type probeCallResult struct {
	duration time.Duration
	err      error
}

// probe measures whether a loaded model sustains 2 concurrent requests without
// significant slowdown. measured is true only when baseline succeeded and the
// parallel pair produced a definitive concurrency measurement, including when
// one or both Phase 2 requests exceed an attempt deadline strictly above the
// slowdown threshold. Baseline timeouts, capped deadlines, cancellations, and
// server or transport errors return measured=false so transient failures are
// never cached as 1.
func (p *concurrencyProber) probe(ctx context.Context, modelID, rawBaseURL string, configured uint64) (uint64, bool) {
	if configured <= 1 {
		return 1, false
	}
	baseURL, ok := parseLoopbackBaseURL(rawBaseURL)
	if !ok {
		slog.Warn("local_models.concurrency_probe_rejected_url", "model", modelID)
		return 0, false
	}
	requestModel, apiKey := lookupDeployAuth(p.toolStateDir, modelID, baseURL)

	ready, authFailed := p.waitReady(ctx, baseURL, apiKey)
	if authFailed || !ready || ctx.Err() != nil {
		return 0, false
	}

	baselineCtx, cancelBaseline := context.WithTimeout(ctx, p.cfg.baselineTimeout)
	t1, err := p.runChatCompletion(baselineCtx, baseURL, requestModel, apiKey, buildProbePrompt(probeVariantBaseline, p.cfg.promptWords))
	cancelBaseline()
	if err != nil || ctx.Err() != nil {
		slog.Warn("local_models.concurrency_probe_baseline_failed", "model", modelID, "error", err)
		return 0, false
	}

	threshold := time.Duration(p.cfg.maxSlowdownRatio*float64(t1)) + p.cfg.noiseAllowance
	attemptDeadline := max(time.Duration(p.cfg.deadlineRatio*float64(t1)), t1+p.cfg.minOverheadMargin)
	if p.cfg.baselineTimeout > 0 && attemptDeadline > p.cfg.baselineTimeout {
		attemptDeadline = p.cfg.baselineTimeout
	}

	attemptCtx, cancelAttempt := context.WithTimeout(ctx, attemptDeadline)
	defer cancelAttempt()

	results := make(chan probeCallResult, 2)
	for _, variant := range []probeVariant{probeVariantConcurrentA, probeVariantConcurrentB} {
		prompt := buildProbePrompt(variant, p.cfg.promptWords)
		go func() {
			duration, callErr := p.runChatCompletion(attemptCtx, baseURL, requestModel, apiKey, prompt)
			results <- probeCallResult{duration: duration, err: callErr}
		}()
	}

	isAttemptTimeout := func(callErr error) bool {
		return ctx.Err() == nil &&
			attemptDeadline > threshold &&
			errors.Is(attemptCtx.Err(), context.DeadlineExceeded) &&
			errors.Is(callErr, context.DeadlineExceeded)
	}

	first := <-results
	if first.err != nil {
		firstTimedOut := isAttemptTimeout(first.err)
		cancelAttempt()
		second := <-results
		if ctx.Err() == nil && firstTimedOut &&
			(second.err == nil || errors.Is(second.err, context.DeadlineExceeded) || errors.Is(second.err, context.Canceled)) {
			return 1, true
		}
		if ctx.Err() == nil {
			logErr := first.err
			if firstTimedOut && second.err != nil {
				logErr = second.err
			}
			slog.Warn("local_models.concurrency_probe_parallel_failed",
				"model", modelID,
				"baseline_ms", t1.Milliseconds(),
				"threshold_ms", threshold.Milliseconds(),
				"deadline_ms", attemptDeadline.Milliseconds(),
				"error", logErr,
			)
		}
		return 0, false
	}
	if first.duration > threshold {
		cancelAttempt()
		<-results
		return 1, true
	}
	second := <-results
	if second.err != nil {
		if isAttemptTimeout(second.err) {
			return 1, true
		}
		if ctx.Err() == nil {
			slog.Warn("local_models.concurrency_probe_parallel_failed",
				"model", modelID,
				"baseline_ms", t1.Milliseconds(),
				"threshold_ms", threshold.Milliseconds(),
				"deadline_ms", attemptDeadline.Milliseconds(),
				"error", second.err,
			)
		}
		return 0, false
	}
	if second.duration > threshold {
		return 1, true
	}
	return min(configured, maxProbedConcurrency), true
}

func (p *concurrencyProber) waitReady(ctx context.Context, baseURL, apiKey string) (ready, authFailed bool) {
	deadline := time.Now().Add(p.cfg.readinessTimeout)
	modelsURL := baseURL + "/models"
	for {
		if ctx.Err() != nil {
			return false, false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, false
		}
		attemptTimeout := min(2*time.Second, remaining)
		reqCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, modelsURL, nil)
		if err != nil {
			cancel()
			return false, false
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := p.client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
		cancel()
		if err == nil {
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300,
				resp.StatusCode == http.StatusNotFound,
				resp.StatusCode == http.StatusMethodNotAllowed:
				return true, false
			case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
				slog.Warn("local_models.concurrency_probe_unauthorized", "status", resp.StatusCode)
				return false, true
			}
		}
		if time.Now().After(deadline) {
			return false, false
		}
		sleep := min(p.cfg.readinessPollInterval, time.Until(deadline))
		if sleep <= 0 {
			return false, false
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, false
		case <-timer.C:
		}
	}
}

func (p *concurrencyProber) runChatCompletion(ctx context.Context, baseURL, modelName, apiKey, prompt string) (time.Duration, error) {
	payload, err := json.Marshal(probeChatRequest{
		Model:       modelName,
		Messages:    []probeChatMessage{{Role: "user", Content: prompt}},
		MaxTokens:   32,
		Temperature: 0,
		Stream:      false,
	})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	started := p.currentTime()
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes))
	elapsed := p.currentTime().Sub(started)
	if err != nil {
		return elapsed, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return elapsed, fmt.Errorf("chat completions returned status %d", resp.StatusCode)
	}
	var decoded probeChatResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return elapsed, fmt.Errorf("decode chat completions response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return elapsed, errors.New("chat completions response contained no choices")
	}
	return elapsed, nil
}

type probeTarget struct {
	fp      probeFingerprint
	baseURL string
}

type activeProbe struct {
	target probeTarget
	cancel context.CancelFunc
}

// PolyStrata slot counts and /v1/status capabilities belong to a loaded
// deployment. Zero slots records an unavailable slot count so an older engine
// can use the generation fallback.
type polySlotResult struct {
	target probeTarget
	slots  uint64
	status polyStatusProbeResult
}

func polySlotMatchesRow(result polySlotResult, toolVersion string, row wire.LocalModel, baseURL string) bool {
	if result.target.baseURL != baseURL {
		return false
	}
	want := probeFingerprintFor(toolVersion, row)
	got := result.target.fp
	// reconcileProbes replaces row.Concurrency with the probed slot count after
	// recording result.target, so compare all other deployment fields.
	want.ConfiguredConcurrency = 0
	got.ConfiguredConcurrency = 0
	return got == want
}

func discreteGPUTotalBytes(snapshot *wire.LocalModelsSnapshot, poolID string) (uint64, bool) {
	kind, gpuIndex, err := poolKind(poolID)
	if err != nil || kind != "gpu" || gpuIndex == nil {
		return 0, false
	}
	for _, pool := range snapshot.Pools {
		if pool.ID == poolID && pool.Kind == "gpu" && pool.TotalBytes > 0 {
			return pool.TotalBytes, true
		}
	}
	if snapshot.Host != nil {
		for _, gpu := range snapshot.Host.Gpus {
			if gpu.Index == *gpuIndex && gpu.TotalBytes > 0 {
				return gpu.TotalBytes, true
			}
		}
	}
	return 0, false
}

func isConcurrencyDisabledDiscreteGPU(snapshot *wire.LocalModelsSnapshot, poolID string) bool {
	totalBytes, ok := discreteGPUTotalBytes(snapshot, poolID)
	return ok && totalBytes <= maxSingleConcurrencyDiscreteGPUBytes
}

// reconcileProbes prefers the serving slot count from a PolyStrata deployment.
// The hardware cap, effective posture, and generation probe apply when the
// engine cannot report its slots. Only a pending generation probe holds the
// loaded publication.
func (l *Library) reconcileProbes(ctx context.Context, snapshot *wire.LocalModelsSnapshot) {
	if !snapshot.Available || ctx.Err() != nil {
		return
	}
	type slotLookup struct {
		modelID    string
		target     probeTarget
		generation uint64
		slots      uint64
		status     polyStatusProbeResult
	}
	var lookups []slotLookup
	loadedPoly := make(map[string]probeTarget)
	l.mu.Lock()
	for _, model := range snapshot.Models {
		if l.prober == nil || model.State != "loaded" || model.Endpoint == nil || !isPolyStrataEngine(normalizeEngineName(model.Engine)) {
			continue
		}
		baseURL, ok := parseLoopbackBaseURL(model.Endpoint.BaseURL)
		if !ok {
			continue
		}
		target := probeTarget{fp: probeFingerprintFor(snapshot.ToolVersion, model), baseURL: baseURL}
		loadedPoly[model.ID] = target
		if result, cached := l.polySlots[model.ID]; !cached || result.target != target {
			l.polySlotGenerations[model.ID]++
			lookups = append(lookups, slotLookup{
				modelID: model.ID, target: target, generation: l.polySlotGenerations[model.ID],
			})
		}
	}
	l.mu.Unlock()

	// The caller serializes status reconciliations with refreshMu. Lifecycle
	// actions can still invalidate a deployment while the loopback read runs.
	for i := range lookups {
		if ctx.Err() != nil || l.ctx.Err() != nil {
			break
		}
		lookup := &lookups[i]
		lookup.slots, lookup.status = l.prober.readPolyStrataSlots(ctx, lookup.modelID, lookup.target.baseURL)
	}

	type pendingTarget struct {
		index int
		probeTarget
	}
	desired := make(map[string]pendingTarget)
	loadedFPs := make(map[string]probeFingerprint)
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil || l.closed || (l.ctx != nil && l.ctx.Err() != nil) {
		return
	}
	for _, lookup := range lookups {
		if generation, ok := l.polySlotGenerations[lookup.modelID]; ok && generation == lookup.generation {
			l.polySlots[lookup.modelID] = polySlotResult{
				target: lookup.target,
				slots:  lookup.slots,
				status: lookup.status,
			}
		}
	}
	for i := range snapshot.Models {
		model := &snapshot.Models[i]
		model.ConcurrencyProbing = nil
		polyInvalidated := false
		if target, ok := loadedPoly[model.ID]; ok {
			result, cached := l.polySlots[model.ID]
			polyInvalidated = !cached || result.target != target
			if !polyInvalidated && result.slots > 0 {
				slots := result.slots
				model.Concurrency = &slots
				continue
			}
		}
		if isConcurrencyDisabledDiscreteGPU(snapshot, model.Pool) {
			if model.State == "loaded" || (model.Concurrency != nil && *model.Concurrency > 1) {
				one := uint64(1)
				model.Concurrency = &one
			}
			continue
		}
		if model.State == "loaded" && model.EffectivePosture != nil && model.EffectivePosture.Slots >= 1 {
			slots := model.EffectivePosture.Slots
			if slots == 1 {
				// One loaded slot serves one request at a time, whatever concurrency
				// the row carries; a probe can only confirm that, and skipping keeps
				// cached multi-slot probe entries intact.
				one := uint64(1)
				model.Concurrency = &one
				continue
			}
			if model.Concurrency != nil && *model.Concurrency > slots {
				capped := slots
				model.Concurrency = &capped
			}
		}
		// A concurrent lifecycle action can invalidate a deployment while
		// reading slots. Wait for another observation before probing it.
		if polyInvalidated || l.prober == nil || model.State != "loaded" || model.Concurrency == nil || *model.Concurrency <= 1 {
			continue
		}
		fp := probeFingerprintFor(snapshot.ToolVersion, *model)
		if detected, ok := l.prober.cache.get(fp); ok {
			d := min(detected, *model.Concurrency)
			model.Concurrency = &d
			continue
		}
		loadedFPs[model.ID] = fp
		if model.Endpoint == nil {
			slog.Warn("local_models.concurrency_probe_skipped", "model", model.ID, "reason", "missing_endpoint")
			model.Concurrency = nil
			continue
		}
		baseURL, ok := parseLoopbackBaseURL(model.Endpoint.BaseURL)
		if !ok {
			slog.Warn("local_models.concurrency_probe_skipped", "model", model.ID, "reason", "non_loopback_endpoint")
			model.Concurrency = nil
			continue
		}
		desired[model.ID] = pendingTarget{index: i, probeTarget: probeTarget{baseURL: baseURL, fp: fp}}
	}

	for id, result := range l.polySlots {
		if target, ok := loadedPoly[id]; !ok || target != result.target {
			delete(l.polySlots, id)
		}
	}
	for id := range l.polySlotGenerations {
		if _, ok := loadedPoly[id]; !ok {
			delete(l.polySlotGenerations, id)
		}
	}
	for id, fp := range l.probeUnknown {
		if currentFP, ok := loadedFPs[id]; !ok || currentFP != fp {
			delete(l.probeUnknown, id)
		}
	}
	for id, active := range l.probes {
		target, ok := desired[id]
		if !ok || active.target != target.probeTarget {
			active.cancel()
			delete(l.probes, id)
		}
	}
	for id, target := range desired {
		model := &snapshot.Models[target.index]
		if unknownFP, marked := l.probeUnknown[id]; marked && unknownFP == target.fp {
			model.Concurrency = nil
			continue
		}
		if l.closed || l.ctx.Err() != nil {
			continue
		}
		if _, running := l.probes[id]; !running {
			l.wg.Add(1)
			probeCtx, probeCancel := context.WithCancel(l.ctx)
			probe := &activeProbe{target: target.probeTarget, cancel: probeCancel}
			l.probes[id] = probe
			go l.runConcurrencyProbe(probeCtx, probe, id)
		}
		probing := true
		model.State = "loading"
		model.ConcurrencyProbing = &probing
		model.Endpoint = nil
		model.Concurrency = nil
	}
}

func (l *Library) runConcurrencyProbe(ctx context.Context, probe *activeProbe, modelID string) {
	defer l.wg.Done()
	defer probe.cancel()
	target := probe.target
	configured := target.fp.ConfiguredConcurrency
	detected, measured := l.prober.probe(ctx, modelID, target.baseURL, configured)
	l.mu.Lock()
	if l.probes[modelID] != probe || ctx.Err() != nil {
		l.mu.Unlock()
		return
	}
	delete(l.probes, modelID)
	if measured {
		l.prober.cache.put(target.fp, detected, l.now())
		delete(l.probeUnknown, modelID)
	} else {
		l.probeUnknown[modelID] = target.fp
	}
	closed := l.closed
	l.mu.Unlock()

	if !closed && l.ctx.Err() == nil {
		if measured {
			slog.Info("local_models.concurrency_probed", "model", modelID, "configured", configured, "detected", detected)
		} else {
			slog.Info("local_models.concurrency_probe_unmeasured", "model", modelID, "configured", configured)
		}
		l.Refresh(l.ctx)
	}
}

func (l *Library) cancelProbe(modelID string) bool {
	if modelID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelProbeLocked(modelID)
}

func (l *Library) cancelProbeLocked(modelID string) bool {
	if modelID == "" {
		return false
	}
	delete(l.probeUnknown, modelID)
	delete(l.polySlots, modelID)
	if generation, ok := l.polySlotGenerations[modelID]; ok {
		l.polySlotGenerations[modelID] = generation + 1
	}
	active, ok := l.probes[modelID]
	if !ok {
		return false
	}
	active.cancel()
	delete(l.probes, modelID)
	return true
}

func (l *Library) cancelAllProbes() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, active := range l.probes {
		active.cancel()
		delete(l.probes, id)
	}
	clear(l.probeUnknown)
	clear(l.polySlots)
	clear(l.polySlotGenerations)
}
