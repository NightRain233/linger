package localmodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/netguard"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	byokCredentialsSchema   = "localmodels.byok-credentials/v2"
	byokCredentialsV1Schema = "localmodels.byok-credentials/v1"
	byokCredentialsFileName = "byok.json"

	defaultByokContextWindow    = uint64(131072)
	maxByokContextWindow        = uint64(2147483647)
	minByokConcurrency          = uint64(1)
	maxByokConcurrency          = uint64(64)
	byokPropsProbeTimeout       = 2 * time.Second
	byokStartupMetadataTimeout  = 5 * time.Second
	byokPolyStrataStatusTimeout = 1500 * time.Millisecond
	maxByokURLBytes             = 2048
	maxByokURLPathBytes         = 256
	maxByokAPIKeyBytes          = 4096
	maxByokProbeBytes           = 8 << 20
	maxByokErrorBytes           = 64 << 10
	maxByokListedModels         = 1000
	byokAnthropicAPIVersion     = "2023-06-01"
	byokUserAgent               = "linger-computer-daemon"

	// Pi thinking-control modes detected from llama.cpp-compatible /props
	// chat_template metadata for OpenAI-compatible Chat Completions endpoints.
	piThinkingControlReasoningEffortNone = "reasoning_effort_none"
	piThinkingControlQwenChatTemplate    = "qwen_chat_template"
	piThinkingControlNone                = "none"

	// Probed support for OpenAI Chat Completions response_format: json_schema
	// strict enforcement on BYOK endpoints. Empty means unknown/unprobed.
	// "supported_streaming" proves the server both enforces json_schema and
	// emits incremental SSE delta chunks; "supported_buffered" proves
	// enforcement while buffering output until EOS; legacy "supported" is
	// accepted on read and treated conservatively as buffered.
	piNativeJSONSchemaSupportedStreaming = "supported_streaming"
	piNativeJSONSchemaSupportedBuffered  = "supported_buffered"
	piNativeJSONSchemaLegacySupported    = "supported"
	piNativeJSONSchemaUnsupported        = "unsupported"

	// Incremented when the streaming json_schema classifier relaxes a false
	// "supported_buffered" classification so persisted caches re-probe once.
	byokNativeJSONSchemaProbeVersion = 2

	byokLlamaPropsTimeout        = 1500 * time.Millisecond
	byokNativeSchemaProbeTimeout = 6 * time.Second
	localLlamaPropsTimeout       = 300 * time.Millisecond
)

var (
	byokModelIDPattern = regexp.MustCompile(`^[-a-zA-Z0-9_./:@]{1,256}$`)
	byokURLPathPattern = regexp.MustCompile(`^(?:/[^/?#\s\\]+)*$`)

	byokProtocolEndpoints = map[string]string{
		"openai-chat":      "/chat/completions",
		"openai-responses": "/responses",
		"anthropic":        "/messages",
	}
	byokProtocolReplyFields = map[string]string{
		"openai-chat":      "choices",
		"openai-responses": "output",
		"anthropic":        "content",
	}
	allowedByokEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
)

// ByokCredentials holds validated BYOK endpoint settings persisted in
// <state_dir>/byok.json with owner-only permissions.
type ByokCredentials struct {
	Schema                       string   `json:"schema"`
	Protocol                     string   `json:"protocol"`
	BaseURL                      string   `json:"base_url"`
	Path                         string   `json:"path"`
	Endpoint                     string   `json:"endpoint"`
	APIKey                       string   `json:"api_key"`
	ModelID                      string   `json:"model_id"`
	ContextWindow                uint64   `json:"context_window"`
	ExplicitContextWindow        bool     `json:"explicit_context_window,omitempty"`
	SupportedEfforts             []string `json:"supported_efforts,omitempty"`
	Concurrency                  uint64   `json:"concurrency,omitempty"`
	ProbedSlots                  uint64   `json:"probed_slots,omitempty"`
	Engine                       string   `json:"engine,omitempty"`
	ThinkingControl              string   `json:"thinking_control,omitempty"`
	NativeJSONSchema             string   `json:"native_json_schema,omitempty"`
	NativeJSONSchemaProbeVersion int      `json:"native_json_schema_probe_version,omitempty"`
	KeySaved                     bool     `json:"key_saved"`
}

// EffectiveConcurrency returns the operator-configured BYOK concurrency when
// set, otherwise the statically probed slot count from a private llama.cpp
// /props endpoint, or zero when automatic dynamic scheduling applies.
func (c *ByokCredentials) EffectiveConcurrency() uint64 {
	if c == nil {
		return 0
	}
	if c.Concurrency >= minByokConcurrency {
		return min(c.Concurrency, maxByokConcurrency)
	}
	if c.ProbedSlots >= minByokConcurrency {
		return min(c.ProbedSlots, maxByokConcurrency)
	}
	return 0
}

// ByokEndpoint is a validated BYOK target ready for probing, model listing, or
// writing a Pi provider configuration.
type ByokEndpoint struct {
	BaseURL               string
	Path                  string
	Endpoint              string
	Protocol              string
	APIKey                string
	ModelID               string
	ContextWindow         uint64
	ExplicitContextWindow bool
	SupportedEfforts      []string
	Concurrency           uint64
	Private               bool
}

// RequestURL returns the concrete upstream URL where inference requests go.
func (e ByokEndpoint) RequestURL() string {
	return e.BaseURL + e.Path + e.Endpoint
}

// ModelsURL returns the concrete upstream URL that lists available models.
func (e ByokEndpoint) ModelsURL() string {
	return e.BaseURL + e.Path + "/models"
}

// RequestURL returns the concrete upstream URL where inference requests go.
func (c ByokCredentials) RequestURL() string {
	return c.BaseURL + c.Path + c.Endpoint
}

// ModelsURL returns the concrete upstream URL that lists available models.
func (c ByokCredentials) ModelsURL() string {
	return c.BaseURL + c.Path + "/models"
}

// ValidateByokURL validates an upstream base URL and reports whether its host
// targets loopback or a private network.
func ValidateByokURL(raw string) (cleaned string, private bool, err error) {
	if strings.TrimSpace(raw) == "" || len(raw) > maxByokURLBytes {
		return "", false, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL is required."}
	}
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.Contains(value, "#") {
		return "", false, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL format is invalid."}
	}
	parsed, parseErr := url.Parse(value)
	if parseErr != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" ||
		strings.HasSuffix(parsed.Host, ":") ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", false, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL format is invalid."}
	}
	if _, pathErr := validateByokURLPath(parsed.Path, "Endpoint URL path"); pathErr != nil {
		return "", false, pathErr
	}
	if portText := parsed.Port(); portText != "" {
		port, portErr := strconv.Atoi(portText)
		if portErr != nil || port < 1 || port > 65535 {
			return "", false, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL port is invalid."}
		}
	}
	private, err = classifyByokHost(parsed.Hostname())
	if err != nil {
		return "", false, err
	}
	if parsed.Scheme == "http" && !private {
		return "", false, &ModelSourceError{
			Code:    "BYOK_INVALID_CONFIG",
			Message: "Plain HTTP is allowed only for localhost and private network endpoints.",
		}
	}
	return value, private, nil
}

func mapByokNetguardError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, netguard.ErrEmptyHost):
		return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL requires a hostname."}
	case errors.Is(err, netguard.ErrMetadataHost):
		return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Metadata endpoints are not allowed."}
	case errors.Is(err, netguard.ErrDisallowedIP):
		return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Link-local, multicast, metadata and unspecified addresses are not allowed."}
	case errors.Is(err, netguard.ErrPlainHTTPPublic):
		return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Plain HTTP is allowed only for localhost and private network endpoints."}
	default:
		return err
	}
}

func classifyByokHost(hostname string) (bool, error) {
	private, err := netguard.ClassifyHost(hostname)
	return private, mapByokNetguardError(err)
}

func validateByokURLPath(raw, label string) (string, error) {
	if len(raw) > maxByokURLPathBytes || !byokURLPathPattern.MatchString(raw) {
		return "", &ModelSourceError{
			Code:    "BYOK_INVALID_CONFIG",
			Message: fmt.Sprintf("%s must be empty or a path such as /v1.", label),
		}
	}
	return raw, nil
}

func normalizePiThinkingControl(raw string) string {
	switch strings.TrimSpace(raw) {
	case piThinkingControlReasoningEffortNone:
		return piThinkingControlReasoningEffortNone
	case piThinkingControlQwenChatTemplate:
		return piThinkingControlQwenChatTemplate
	case piThinkingControlNone:
		return piThinkingControlNone
	default:
		return ""
	}
}

func normalizePiNativeJSONSchema(raw string) string {
	switch strings.TrimSpace(raw) {
	case piNativeJSONSchemaSupportedStreaming:
		return piNativeJSONSchemaSupportedStreaming
	case piNativeJSONSchemaSupportedBuffered:
		return piNativeJSONSchemaSupportedBuffered
	case piNativeJSONSchemaLegacySupported:
		return piNativeJSONSchemaLegacySupported
	case piNativeJSONSchemaUnsupported:
		return piNativeJSONSchemaUnsupported
	default:
		return ""
	}
}

func needsByokNativeJSONSchemaReprobe(creds ByokCredentials) bool {
	if creds.NativeJSONSchema == "" || creds.NativeJSONSchema == piNativeJSONSchemaLegacySupported {
		return true
	}
	return creds.NativeJSONSchema == piNativeJSONSchemaSupportedBuffered &&
		creds.NativeJSONSchemaProbeVersion < byokNativeJSONSchemaProbeVersion
}

func normalizeByokEngine(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "polystrata", "strata", "strata-poly":
		return "polystrata"
	case "mlx", "mlx-lm":
		return "mlx"
	case "llama.cpp", "llamacpp", "llama-cpp", "llama":
		return "llama.cpp"
	default:
		return ""
	}
}

func polyStrataStatusURL(rawBaseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	p := strings.TrimRight(parsed.Path, "/")
	p = strings.TrimSuffix(p, "/v1")
	parsed.Path = p + "/v1/status"
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

type polyStrataStatusInfo struct {
	Engine              string
	ServingSlots        uint64
	HasStructuredOutput bool
	ConstrainedDecoding *bool
	StreamBuffered      *bool
	ThinkingControl     string
}

func (s polyStrataStatusInfo) nativeJSONSchemaSupport() string {
	if !s.HasStructuredOutput {
		return ""
	}
	if s.ConstrainedDecoding != nil && !*s.ConstrainedDecoding {
		return piNativeJSONSchemaUnsupported
	}
	if s.ConstrainedDecoding != nil && *s.ConstrainedDecoding {
		if s.StreamBuffered != nil && !*s.StreamBuffered {
			return piNativeJSONSchemaSupportedStreaming
		}
		if s.StreamBuffered != nil && *s.StreamBuffered {
			return piNativeJSONSchemaSupportedBuffered
		}
	}
	if s.StreamBuffered != nil && *s.StreamBuffered {
		return piNativeJSONSchemaUnsupported
	}
	return ""
}

// fetchPolyStrataStatus performs a short, fail-open GET against a private
// endpoint's /v1/status route to discover PolyStrata engine identity, live
// serving concurrency slots, and whether structured_output uses constrained
// decoding or buffers streamed responses. Public endpoints and builtin
// OpenAI/OpenRouter hosts never receive a request.
func fetchPolyStrataStatus(ctx context.Context, client *http.Client, baseURL, apiKey string, private bool) (polyStrataStatusInfo, bool) {
	if !private || piHostUsesBuiltinDeveloperRoleCompat(baseURL) {
		return polyStrataStatusInfo{}, false
	}
	statusURL := polyStrataStatusURL(baseURL)
	if statusURL == "" {
		return polyStrataStatusInfo{}, false
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > byokPolyStrataStatusTimeout {
		probeCtx, cancel = context.WithTimeout(ctx, byokPolyStrataStatusTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, statusURL, nil)
	if err != nil {
		return polyStrataStatusInfo{}, false
	}
	setByokHeaders(req, "openai-chat", apiKey)
	// Private-only probe carrying Authorization: always pin connect-time dial
	// validation to private IPs even over HTTPS to prevent DNS rebinding leaks.
	httpClient := byokHTTPClient(client, true, true)
	if client == nil {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return polyStrataStatusInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return polyStrataStatusInfo{}, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxByokProbeBytes+1))
	if readErr != nil || len(raw) > maxByokProbeBytes {
		return polyStrataStatusInfo{}, false
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return polyStrataStatusInfo{}, false
	}
	var info polyStrataStatusInfo
	if service, ok := doc["service"].(string); ok {
		info.Engine = normalizeByokEngine(service)
	}
	if conc, ok := doc["concurrency"].(map[string]any); ok {
		if slots, valid := parsePositiveUint64(conc["serving"], maxByokConcurrency); valid {
			info.ServingSlots = slots
		}
	}
	if so, ok := doc["structured_output"].(map[string]any); ok {
		info.HasStructuredOutput = true
		if cd, ok := so["constrained_decoding"].(bool); ok {
			info.ConstrainedDecoding = &cd
		}
		if sb, ok := so["stream_buffered"].(bool); ok {
			info.StreamBuffered = &sb
		}
	}
	if rawTC, ok := doc["thinking_control"].(string); ok {
		info.ThinkingControl = normalizePiThinkingControl(rawTC)
	}
	if info.ThinkingControl == "" && info.Engine == "polystrata" {
		info.ThinkingControl = piThinkingControlReasoningEffortNone
	}
	if info.Engine == "" && info.ServingSlots == 0 && !info.HasStructuredOutput && info.ThinkingControl == "" {
		return polyStrataStatusInfo{}, false
	}
	return info, true
}

func llamaPropsURL(rawBaseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	p := strings.TrimRight(parsed.Path, "/")
	p = strings.TrimSuffix(p, "/v1")
	parsed.Path = p + "/props"
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func classifyLlamaPropsThinkingControl(doc map[string]any) string {
	if doc == nil {
		return ""
	}
	template, _ := doc["chat_template"].(string)
	if template == "" {
		return ""
	}
	if strings.Contains(template, "reasoning_effort") {
		return piThinkingControlReasoningEffortNone
	}
	if strings.Contains(template, "enable_thinking") {
		return piThinkingControlQwenChatTemplate
	}
	return ""
}

// fetchLlamaPropsDoc performs a single best-effort GET against a private
// llama.cpp-compatible /props endpoint so callers can extract both static slot
// concurrency and chat-template thinking control from one round trip. Public
// endpoints and builtin OpenAI/OpenRouter hosts return (nil, true) without
// sending any request. Transient failures (transport/timeout errors, HTTP 429,
// HTTP 5xx other than 501, or body read errors) return (nil, false).
func fetchLlamaPropsDoc(ctx context.Context, client *http.Client, baseURL, apiKey string, private bool) (doc map[string]any, definitiveNonLlama bool) {
	if !private || piHostUsesBuiltinDeveloperRoleCompat(baseURL) {
		return nil, true
	}
	propsURL := llamaPropsURL(baseURL)
	if propsURL == "" {
		return nil, false
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > byokLlamaPropsTimeout {
		probeCtx, cancel = context.WithTimeout(ctx, byokLlamaPropsTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, propsURL, nil)
	if err != nil {
		return nil, false
	}
	setByokHeaders(req, "openai-chat", apiKey)
	// Private-only /props probe carrying Authorization: always pin connect-time
	// dial validation to private IPs even over HTTPS to prevent DNS rebinding.
	httpClient := byokHTTPClient(client, true, true)
	if client == nil {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented) {
		return nil, false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, true
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxByokProbeBytes+1))
	if readErr != nil {
		return nil, false
	}
	if len(raw) > maxByokProbeBytes {
		return nil, true
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, true
	}
	return parsed, false
}

func extractLlamaPropsSlots(doc map[string]any, limit uint64) uint64 {
	if doc == nil {
		return 0
	}
	_, hasGenSettings := doc["default_generation_settings"].(map[string]any)
	modelPath, _ := doc["model_path"].(string)
	buildInfo, _ := doc["build_info"].(string)
	if !hasGenSettings && strings.TrimSpace(modelPath) == "" && strings.TrimSpace(buildInfo) == "" {
		return 0
	}
	slots, ok := parsePositiveUint64(doc["total_slots"], limit)
	if !ok {
		return 0
	}
	return slots
}

// probeLlamaThinkingControl performs a best-effort GET against a private
// llama.cpp-compatible /props endpoint to detect how Pi's openai-completions
// adapter should disable thinking when requested. Definitive non-llama HTTP
// responses (2xx without a matching template, 4xx except 429, or 501) return
// piThinkingControlNone; transient failures (transport/timeout errors, HTTP
// 429, HTTP 5xx other than 501, or body read errors) return "" so callers do
// not cache or persist a negative result.
func probeLlamaThinkingControl(ctx context.Context, client *http.Client, baseURL, apiKey string, private bool) string {
	doc, definitiveNonLlama := fetchLlamaPropsDoc(ctx, client, baseURL, apiKey, private)
	if doc == nil {
		if definitiveNonLlama {
			return piThinkingControlNone
		}
		return ""
	}
	if detected := classifyLlamaPropsThinkingControl(doc); detected != "" {
		return detected
	}
	return piThinkingControlNone
}

// probeByokNativeJSONSchema sends one minimal streaming OpenAI Chat
// Completions request asking for plain prose ("Reply with ok.") while
// attaching a strict response_format json_schema (`{"ok": <boolean>}`) to
// prove both that the upstream server genuinely enforces JSON Schema
// constraints and whether it streams SSE deltas under response_format.
// Enforcement over a valid SSE `data:` delta stream (including proxies that
// coalesce short replies like `{"ok":true}` into one delta chunk) returns
// piNativeJSONSchemaSupportedStreaming; enforcement returned as a non-SSE
// JSON body or a non-delta message chunk returns
// piNativeJSONSchemaSupportedBuffered.
// Definitive HTTP rejections (4xx except 429, or 501) or 2xx replies that do
// not conform to the schema return piNativeJSONSchemaUnsupported; transient
// failures (transport/timeout errors, HTTP 429, HTTP 5xx other than 501, or
// body read errors) return "" so callers do not cache or persist a negative
// result.
func probeByokNativeJSONSchema(ctx context.Context, client *http.Client, endpoint ByokEndpoint, thinkingControl string) string {
	if endpoint.Protocol != "openai-chat" || endpoint.ModelID == "" {
		return ""
	}
	reqURL := endpoint.RequestURL()
	if reqURL == "" {
		return ""
	}
	probeCtx := ctx
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > byokNativeSchemaProbeTimeout {
		probeCtx, cancel = context.WithTimeout(ctx, byokNativeSchemaProbeTimeout)
		defer cancel()
	}
	payload := map[string]any{
		"model":    endpoint.ModelID,
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "Reply with ok."}},
		"response_format": map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "structured_output",
				"strict": true,
				"schema": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"ok"},
					"properties": map[string]any{
						"ok": map[string]any{"type": "boolean"},
					},
				},
			},
		},
	}
	switch thinkingControl {
	case piThinkingControlReasoningEffortNone:
		payload["reasoning_effort"] = "none"
	case piThinkingControlQwenChatTemplate:
		payload["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, reqURL, bytes.NewReader(encoded))
	if err != nil {
		return ""
	}
	setByokHeaders(req, "openai-chat", endpoint.APIKey)
	req.Header.Set("Accept", "text/event-stream, application/json")
	plainHTTP := strings.EqualFold(req.URL.Scheme, "http")
	httpClient := byokHTTPClient(client, endpoint.Private, plainHTTP)
	if client == nil {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented) {
		return ""
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return piNativeJSONSchemaUnsupported
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxByokProbeBytes+1))
	if readErr != nil {
		return ""
	}
	if len(raw) > maxByokProbeBytes {
		return piNativeJSONSchemaUnsupported
	}
	return classifyByokNativeJSONSchemaProbeResponse(resp.Header.Get("Content-Type"), raw)
}

func classifyByokNativeJSONSchemaProbeResponse(contentType string, raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return piNativeJSONSchemaUnsupported
	}
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream") ||
		bytes.HasPrefix(trimmed, []byte("data:")) ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte(":"))
	if isSSE {
		content, deltaChunks, messageChunks := parseByokNativeJSONSchemaSSE(trimmed)
		if !contentMatchesByokNativeJSONSchemaProbe(content) {
			return piNativeJSONSchemaUnsupported
		}
		if deltaChunks >= 1 {
			return piNativeJSONSchemaSupportedStreaming
		}
		if messageChunks >= 1 {
			return piNativeJSONSchemaSupportedBuffered
		}
		return piNativeJSONSchemaUnsupported
	}
	var envelope struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(trimmed, &envelope) != nil || len(envelope.Choices) == 0 {
		return piNativeJSONSchemaUnsupported
	}
	content, ok := envelope.Choices[0].Message.Content.(string)
	if !ok || !contentMatchesByokNativeJSONSchemaProbe(content) {
		return piNativeJSONSchemaUnsupported
	}
	return piNativeJSONSchemaSupportedBuffered
}

func parseByokNativeJSONSchemaSSE(raw []byte) (content string, deltaChunks, messageChunks int) {
	var builder strings.Builder
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content any `json:"content"`
				} `json:"delta"`
				Message struct {
					Content any `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) == 0 {
			continue
		}
		if part, ok := chunk.Choices[0].Delta.Content.(string); ok && part != "" {
			builder.WriteString(part)
			deltaChunks++
			continue
		}
		if part, ok := chunk.Choices[0].Message.Content.(string); ok && part != "" {
			builder.WriteString(part)
			messageChunks++
		}
	}
	return builder.String(), deltaChunks, messageChunks
}

func contentMatchesByokNativeJSONSchemaProbe(content string) bool {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return false
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(trimmed), &parsed) != nil || len(parsed) != 1 {
		return false
	}
	_, isBool := parsed["ok"].(bool)
	return isBool
}

func validByokProtocol(protocol string) bool {
	_, ok := byokProtocolEndpoints[protocol]
	return ok
}

func validateByokAPIKey(raw string) error {
	if len(raw) > maxByokAPIKeyBytes {
		return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "API key format is invalid."}
	}
	for i := range len(raw) {
		if raw[i] <= 32 || raw[i] == 127 {
			return &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "API key format is invalid."}
		}
	}
	return nil
}

func sameByokOrigin(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// LoadByokCredentials reads saved BYOK credentials from <stateDir>/byok.json,
// returning (nil, nil) when absent. Legacy v1 files are upgraded to v2 on disk.
func LoadByokCredentials(stateDir string) (*ByokCredentials, error) {
	if stateDir == "" {
		return nil, nil
	}
	path := filepath.Join(stateDir, byokCredentialsFileName)
	cacheGen := byokCredentialsCache.snapshotGen()
	info, statErr := os.Lstat(path)
	if statErr != nil {
		byokCredentialsCache.invalidate(path)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
	} else if info.Mode().IsRegular() {
		// On Windows, os.Lstat does not inspect NTFS ACLs, owner SIDs, or hard
		// links, so always run privatefs validation rather than serving cached
		// BYOK secrets from metadata alone.
		if runtime.GOOS != "windows" {
			if cached, ok := byokCredentialsCache.get(path, info); ok {
				copied := cached
				copied.SupportedEfforts = slices.Clone(cached.SupportedEfforts)
				return &copied, nil
			}
		}
	} else {
		byokCredentialsCache.invalidate(path)
	}
	byokCredentialsCache.loads.Add(1)
	if statErr == nil && info.Mode().IsRegular() {
		// Tighten legacy 0644 or Windows inherited-ACL byok.json files owned by
		// the current user before strict privatefs.ReadFile validation.
		_ = privatefs.ProtectFile(path)
	}
	preReadInfo, preReadErr := os.Lstat(path)
	raw, err := privatefs.ReadFile(path, 64*1024)
	if errors.Is(err, os.ErrNotExist) {
		byokCredentialsCache.invalidate(path)
		return nil, nil
	}
	if err != nil {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials could not be read."}
	}
	var doc struct {
		Schema                       string `json:"schema"`
		Protocol                     string `json:"protocol"`
		BaseURL                      string `json:"base_url"`
		UpstreamURL                  string `json:"upstream_url"`
		Path                         string `json:"path"`
		Endpoint                     string `json:"endpoint"`
		APIKey                       string `json:"api_key"`
		ModelID                      string `json:"model_id"`
		ContextWindow                uint64 `json:"context_window"`
		ExplicitContextWindow        bool   `json:"explicit_context_window"`
		SupportedEfforts             any    `json:"supported_efforts"`
		Concurrency                  uint64 `json:"concurrency"`
		ProbedSlots                  uint64 `json:"probed_slots"`
		Engine                       string `json:"engine"`
		ThinkingControl              string `json:"thinking_control"`
		NativeJSONSchema             string `json:"native_json_schema"`
		NativeJSONSchemaProbeVersion int    `json:"native_json_schema_probe_version"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || !validByokProtocol(doc.Protocol) {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials are invalid."}
	}
	converted := false
	switch doc.Schema {
	case byokCredentialsSchema:
	case byokCredentialsV1Schema:
		converted = true
		doc.Schema = byokCredentialsSchema
		doc.BaseURL, doc.Path = splitByokV1UpstreamURL(doc.UpstreamURL)
		doc.Endpoint = byokProtocolEndpoints[doc.Protocol]
	default:
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials are invalid."}
	}
	baseURL, _, err := ValidateByokURL(doc.BaseURL)
	if err != nil {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials are invalid."}
	}
	urlPath, err := validateByokURLPath(doc.Path, "Path")
	if err != nil {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials are invalid."}
	}
	endpoint, err := validateByokURLPath(doc.Endpoint, "Endpoint")
	if err != nil {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK credentials are invalid."}
	}
	modelID := strings.TrimSpace(doc.ModelID)
	if !byokModelIDPattern.MatchString(modelID) {
		byokCredentialsCache.invalidate(path)
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Saved BYOK model ID is invalid."}
	}
	window := doc.ContextWindow
	if window == 0 || window > maxByokContextWindow {
		window = defaultByokContextWindow
	}
	concurrency := min(doc.Concurrency, maxByokConcurrency)
	probedSlots := min(doc.ProbedSlots, maxByokConcurrency)
	creds := &ByokCredentials{
		Schema:                       byokCredentialsSchema,
		Protocol:                     doc.Protocol,
		BaseURL:                      baseURL,
		Path:                         urlPath,
		Endpoint:                     endpoint,
		APIKey:                       doc.APIKey,
		ModelID:                      modelID,
		ContextWindow:                window,
		ExplicitContextWindow:        doc.ExplicitContextWindow,
		SupportedEfforts:             sanitizeByokEfforts(doc.SupportedEfforts),
		Concurrency:                  concurrency,
		ProbedSlots:                  probedSlots,
		Engine:                       normalizeByokEngine(doc.Engine),
		ThinkingControl:              normalizePiThinkingControl(doc.ThinkingControl),
		NativeJSONSchema:             normalizePiNativeJSONSchema(doc.NativeJSONSchema),
		NativeJSONSchemaProbeVersion: max(0, doc.NativeJSONSchemaProbeVersion),
		KeySaved:                     doc.APIKey != "",
	}
	if converted {
		_ = SaveByokCredentials(stateDir, *creds)
		return creds, nil
	}
	if runtime.GOOS != "windows" && preReadErr == nil && preReadInfo.Mode().IsRegular() {
		if postReadInfo, postErr := os.Lstat(path); postErr == nil && postReadInfo.Mode().IsRegular() && sameStatInfo(preReadInfo, postReadInfo) {
			cached := *creds
			cached.SupportedEfforts = slices.Clone(creds.SupportedEfforts)
			byokCredentialsCache.setIfGen(path, postReadInfo, cached, cacheGen)
		}
	}
	return creds, nil
}

// SaveByokCredentials atomically persists BYOK credentials with owner-only
// permissions in <stateDir>/byok.json.
func SaveByokCredentials(stateDir string, creds ByokCredentials) error {
	if stateDir == "" {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Model source state directory is not configured."}
	}
	creds.Schema = byokCredentialsSchema
	creds.SupportedEfforts = sanitizeByokEfforts(creds.SupportedEfforts)
	creds.Engine = normalizeByokEngine(creds.Engine)
	creds.KeySaved = creds.APIKey != ""
	path := filepath.Join(stateDir, byokCredentialsFileName)
	err := writePrivateJSON(path, creds)
	byokCredentialsCache.invalidate(path)
	if err != nil {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not save BYOK credentials on this Computer."}
	}
	return nil
}

// ByokSummaryFrom returns redacted BYOK metadata safe to expose across RPC and UI boundaries.
func ByokSummaryFrom(creds *ByokCredentials) wire.ByokSummary {
	if creds == nil {
		return wire.ByokSummary{Configured: false, KeySaved: false}
	}
	window := creds.ContextWindow
	summary := wire.ByokSummary{
		Configured:    true,
		Protocol:      creds.Protocol,
		BaseURL:       creds.BaseURL,
		Path:          creds.Path,
		Endpoint:      creds.Endpoint,
		ModelID:       creds.ModelID,
		ContextWindow: &window,
		KeySaved:      creds.KeySaved,
	}
	if creds.Concurrency >= minByokConcurrency && creds.Concurrency <= maxByokConcurrency {
		c := creds.Concurrency
		summary.Concurrency = &c
	}
	return summary
}

// ResolveByokEndpoint validates incoming BYOK input, falling back to saved
// credentials when omitted.
func ResolveByokEndpoint(stateDir string, input *wire.ByokConfigInput, requireInput, requireModel bool) (ByokEndpoint, error) {
	saved, err := LoadByokCredentials(stateDir)
	if err != nil {
		if input == nil || (input.ReuseSavedKey != nil && *input.ReuseSavedKey) {
			return ByokEndpoint{}, err
		}
		// Explicit fresh BYOK input without key reuse must be able to recover
		// and overwrite a corrupt or unreadable legacy byok.json file.
		saved = nil
	}
	if input == nil {
		if requireInput || saved == nil {
			return ByokEndpoint{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "BYOK configuration is required."}
		}
		_, private, urlErr := ValidateByokURL(saved.BaseURL)
		if urlErr != nil {
			return ByokEndpoint{}, urlErr
		}
		return ByokEndpoint{
			BaseURL:               saved.BaseURL,
			Path:                  saved.Path,
			Endpoint:              saved.Endpoint,
			Protocol:              saved.Protocol,
			APIKey:                saved.APIKey,
			ModelID:               saved.ModelID,
			ContextWindow:         saved.ContextWindow,
			ExplicitContextWindow: saved.ExplicitContextWindow,
			SupportedEfforts:      slices.Clone(saved.SupportedEfforts),
			Concurrency:           saved.Concurrency,
			Private:               private,
		}, nil
	}
	baseURL, private, err := ValidateByokURL(input.BaseURL)
	if err != nil {
		return ByokEndpoint{}, err
	}
	if !validByokProtocol(input.Protocol) {
		return ByokEndpoint{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Wire format is invalid."}
	}
	urlPath, err := validateByokURLPath(input.Path, "Path")
	if err != nil {
		return ByokEndpoint{}, err
	}
	endpoint, err := validateByokURLPath(input.Endpoint, "Endpoint")
	if err != nil {
		return ByokEndpoint{}, err
	}
	modelID := strings.TrimSpace(input.ModelID)
	if modelID == "" && requireModel && saved != nil {
		modelID = saved.ModelID
	}
	if (requireModel || modelID != "") && !byokModelIDPattern.MatchString(modelID) {
		return ByokEndpoint{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Model ID is invalid."}
	}
	window := defaultByokContextWindow
	explicitWindow := false
	var supportedEfforts []string
	if saved != nil && sameByokOrigin(saved.BaseURL, baseURL) && saved.ModelID == modelID {
		if saved.ContextWindow > 0 {
			window = saved.ContextWindow
		}
		supportedEfforts = slices.Clone(saved.SupportedEfforts)
	}
	if input.ContextWindow != nil {
		if *input.ContextWindow < 1 || *input.ContextWindow > maxByokContextWindow {
			return ByokEndpoint{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Context window must be a positive integer."}
		}
		window = *input.ContextWindow
		explicitWindow = true
	}
	// Omitting concurrency on an explicit BYOK input resets to automatic
	// concurrency (0) rather than inheriting a previously saved manual limit.
	var concurrency uint64
	if input.Concurrency != nil {
		if *input.Concurrency < minByokConcurrency || *input.Concurrency > maxByokConcurrency {
			return ByokEndpoint{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Concurrency must be an integer between 1 and 64."}
		}
		concurrency = *input.Concurrency
	}
	apiKey, err := resolveByokAPIKey(input.APIKey, input.ReuseSavedKey, saved, baseURL, private)
	if err != nil {
		return ByokEndpoint{}, err
	}
	return ByokEndpoint{
		BaseURL:               baseURL,
		Path:                  urlPath,
		Endpoint:              endpoint,
		Protocol:              input.Protocol,
		APIKey:                apiKey,
		ModelID:               modelID,
		ContextWindow:         window,
		ExplicitContextWindow: explicitWindow,
		SupportedEfforts:      supportedEfforts,
		Concurrency:           concurrency,
		Private:               private,
	}, nil
}

func resolveByokAPIKey(rawKey string, reuseSavedKey *bool, saved *ByokCredentials, baseURL string, private bool) (string, error) {
	if rawKey != "" {
		if err := validateByokAPIKey(rawKey); err != nil {
			return "", err
		}
		return rawKey, nil
	}
	if reuseSavedKey != nil && *reuseSavedKey {
		if saved == nil || !saved.KeySaved || !sameByokOrigin(saved.BaseURL, baseURL) {
			return "", &ModelSourceError{
				Code:    "BYOK_INVALID_CONFIG",
				Message: "Saved API key can only be reused for the same endpoint origin.",
			}
		}
		return saved.APIKey, nil
	}
	if reuseSavedKey == nil && saved != nil && saved.KeySaved && sameByokOrigin(saved.BaseURL, baseURL) {
		return saved.APIKey, nil
	}
	if private {
		return "", nil
	}
	return "", &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "An API key is required for this endpoint."}
}

func validateByokDialAddr(addr netip.Addr, requirePrivate bool) error {
	return mapByokNetguardError(netguard.ValidateDialAddr(addr, requirePrivate))
}

// splitByokV1UpstreamURL separates a v1 upstream_url into an origin base_url
// and path prefix (defaulting empty path to /v1) so an upstream_url that
// already includes /v1 does not double into /v1/v1 on migration.
func splitByokV1UpstreamURL(raw string) (baseURL, urlPath string) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return raw, "/v1"
	}
	baseURL = parsed.Scheme + "://" + parsed.Host
	p := strings.TrimRight(parsed.Path, "/")
	if p == "" {
		return baseURL, "/v1"
	}
	return baseURL, p
}

func filterByokDialAddrs(ips []netip.Addr, requirePrivate bool) ([]netip.Addr, error) {
	allowed, err := netguard.FilterDialAddrs(ips, requirePrivate)
	return allowed, mapByokNetguardError(err)
}

func byokDialContext(requirePrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	dial := netguard.DialContext(requirePrivate, 30*time.Second)
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, mapByokNetguardError(err)
		}
		return conn, nil
	}
}

// byokHTTPClient builds an HTTP client for BYOK probes. When private is true,
// system proxies are bypassed; when requirePrivate is true, connect-time DNS
// validation rejects any resolved public IP (required for plain HTTP and for
// private-only probes that send Authorization headers over HTTPS).
func byokHTTPClient(base *http.Client, private, requirePrivate bool) *http.Client {
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if base != nil {
		client.Transport = base.Transport
		if base.Timeout > 0 {
			client.Timeout = base.Timeout
		}
		return client
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if private {
		transport.Proxy = nil
	}
	transport.DialContext = byokDialContext(requirePrivate)
	client.Transport = transport
	return client
}

func setByokHeaders(req *http.Request, protocol, apiKey string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", byokUserAgent)
	if protocol == "anthropic" {
		req.Header.Set("anthropic-version", byokAnthropicAPIVersion)
		if apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
		return
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func callByokJSON(ctx context.Context, client *http.Client, method, targetURL, protocol, apiKey string, private bool, body any) (map[string]any, error) {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "BYOK request payload is invalid."}
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Endpoint URL format is invalid."}
	}
	setByokHeaders(req, protocol, apiKey)
	plainHTTP := strings.EqualFold(req.URL.Scheme, "http")
	httpClient := byokHTTPClient(client, private, plainHTTP)
	if client == nil {
		defer httpClient.CloseIdleConnections()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		var sourceErr *ModelSourceError
		if errors.As(err, &sourceErr) {
			return nil, sourceErr
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &ModelSourceError{
				Code:      "BYOK_CHECK_TIMEOUT",
				Message:   "Timed out while reaching the BYOK endpoint.",
				Retryable: true,
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &ModelSourceError{
			Code:      "BYOK_UNREACHABLE",
			Message:   sanitizeModelSourceMessage(fmt.Sprintf("Could not reach %s.", targetURL), "Could not reach the BYOK endpoint.", apiKey),
			Retryable: true,
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, byokUpstreamStatusError(targetURL, resp.StatusCode, resp.Body, apiKey)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxByokProbeBytes+1))
	if err != nil || len(raw) > maxByokProbeBytes {
		return nil, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil
	}
	return doc, nil
}

func byokUpstreamStatusError(targetURL string, statusCode int, body io.Reader, apiKey string) *ModelSourceError {
	detail := readByokUpstreamErrorMessage(body)
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		raw := fmt.Sprintf("%s rejected the API key (HTTP %d).", targetURL, statusCode)
		if detail != "" {
			raw = fmt.Sprintf("%s rejected the API key (HTTP %d): %s", targetURL, statusCode, detail)
		}
		return &ModelSourceError{
			Code:    "BYOK_AUTH_FAILED",
			Message: sanitizeModelSourceMessage(raw, "The BYOK endpoint rejected the API key.", apiKey),
		}
	case statusCode == http.StatusNotFound:
		raw := fmt.Sprintf("%s returned HTTP 404: the address or the model was not found.", targetURL)
		if detail != "" {
			raw = fmt.Sprintf("%s returned HTTP 404: %s", targetURL, detail)
		}
		return &ModelSourceError{
			Code:    "BYOK_NOT_FOUND",
			Message: sanitizeModelSourceMessage(raw, "The BYOK endpoint or model was not found.", apiKey),
		}
	default:
		raw := fmt.Sprintf("%s returned HTTP %d.", targetURL, statusCode)
		if detail != "" {
			raw = fmt.Sprintf("%s returned HTTP %d: %s", targetURL, statusCode, detail)
		}
		return &ModelSourceError{
			Code:    "BYOK_UPSTREAM_REJECTED",
			Message: sanitizeModelSourceMessage(raw, "The BYOK endpoint rejected the request.", apiKey),
		}
	}
}

func readByokUpstreamErrorMessage(body io.Reader) string {
	if body == nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxByokErrorBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	switch errField := doc["error"].(type) {
	case map[string]any:
		if msg, ok := errField["message"].(string); ok {
			if trimmed := strings.TrimSpace(msg); trimmed != "" {
				return trimmed
			}
		}
	case string:
		if trimmed := strings.TrimSpace(errField); trimmed != "" {
			return trimmed
		}
	}
	for _, key := range []string{"message", "detail"} {
		if msg, ok := doc[key].(string); ok {
			if trimmed := strings.TrimSpace(msg); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// ProbeByokUpstream sends one small request in the endpoint's wire format,
// inspects the model list (best-effort) for its context window, and probes
// endpoint capabilities (/props and openai-chat json_schema enforcement) for
// persisted BYOK credentials.
func ProbeByokUpstream(ctx context.Context, client *http.Client, endpoint ByokEndpoint) (ByokCredentials, error) {
	return probeByokUpstream(ctx, client, endpoint, true)
}

func probeByokUpstream(ctx context.Context, client *http.Client, endpoint ByokEndpoint, probeCapabilities bool) (ByokCredentials, error) {
	if !validByokProtocol(endpoint.Protocol) {
		return ByokCredentials{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Wire format is invalid."}
	}

	window := endpoint.ContextWindow
	if window == 0 {
		window = defaultByokContextWindow
	}
	var supportedEfforts []string
	modelsListed := false
	listBudget := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if half := remaining / 2; half < listBudget {
			listBudget = half
		}
	}
	if listBudget > 250*time.Millisecond {
		listCtx, cancel := context.WithTimeout(ctx, listBudget)
		_, listed, listErr := fetchByokListedModels(listCtx, client, endpoint)
		cancel()
		if listErr == nil {
			modelsListed = true
			foundWindow, foundEfforts := byokListedModelMetadata(listed, endpoint.ModelID)
			if !endpoint.ExplicitContextWindow && foundWindow > 0 {
				window = foundWindow
			}
			supportedEfforts = foundEfforts
		}
	}

	body := map[string]any{"model": endpoint.ModelID}
	switch endpoint.Protocol {
	case "openai-responses":
		body["input"] = "Reply with OK."
		body["stream"] = false
		if modelsListed && slices.Contains(supportedEfforts, "none") {
			body["reasoning"] = map[string]string{"effort": "none"}
		}
	case "openai-chat":
		// Output token limits are optional on Chat Completions; newer OpenAI
		// models reject max_tokens while older compatible gateways reject
		// max_completion_tokens, so omit both on the minimal probe.
		body["messages"] = []map[string]string{{"role": "user", "content": "Reply with OK."}}
		body["stream"] = false
		if modelsListed && slices.Contains(supportedEfforts, "none") {
			body["reasoning_effort"] = "none"
		}
	case "anthropic":
		// Anthropic Messages requires max_tokens on every request.
		body["messages"] = []map[string]string{{"role": "user", "content": "Reply with OK."}}
		body["max_tokens"] = 16
	default:
		return ByokCredentials{}, &ModelSourceError{Code: "BYOK_INVALID_CONFIG", Message: "Wire format is invalid."}
	}

	reqURL := endpoint.RequestURL()
	doc, err := callByokJSON(ctx, client, http.MethodPost, reqURL, endpoint.Protocol, endpoint.APIKey, endpoint.Private, body)
	if err != nil {
		return ByokCredentials{}, err
	}
	replyField := byokProtocolReplyFields[endpoint.Protocol]
	if doc == nil {
		return ByokCredentials{}, &ModelSourceError{
			Code:    "BYOK_UPSTREAM_REJECTED",
			Message: sanitizeModelSourceMessage(fmt.Sprintf("%s answered in an unexpected format.", reqURL), "The BYOK endpoint answered in an unexpected format.", endpoint.APIKey),
		}
	}
	if _, ok := doc[replyField].([]any); !ok {
		return ByokCredentials{}, &ModelSourceError{
			Code:    "BYOK_UPSTREAM_REJECTED",
			Message: sanitizeModelSourceMessage(fmt.Sprintf("%s answered in an unexpected format.", reqURL), "The BYOK endpoint answered in an unexpected format.", endpoint.APIKey),
		}
	}

	if !modelsListed {
		supportedEfforts = sanitizeByokEfforts(endpoint.SupportedEfforts)
	}

	var probedSlots uint64
	engine := ""
	thinkingControl := ""
	nativeJSONSchema := ""
	if probeCapabilities {
		wantSlots := endpoint.Private && endpoint.Concurrency < minByokConcurrency
		wantThinking := endpoint.Protocol == "openai-chat"
		if endpoint.Private {
			statusBudget := byokPolyStrataStatusTimeout
			if deadline, ok := ctx.Deadline(); ok {
				if remaining := time.Until(deadline); remaining < statusBudget {
					statusBudget = remaining
				}
			}
			if statusBudget >= 200*time.Millisecond {
				statusCtx, cancel := context.WithTimeout(ctx, statusBudget)
				statusInfo, ok := fetchPolyStrataStatus(statusCtx, client, endpoint.BaseURL+endpoint.Path, endpoint.APIKey, endpoint.Private)
				cancel()
				if ok {
					if statusInfo.Engine != "" {
						engine = statusInfo.Engine
					}
					if wantSlots && statusInfo.ServingSlots > 0 {
						probedSlots = statusInfo.ServingSlots
					}
					if endpoint.Protocol == "openai-chat" {
						if detected := statusInfo.nativeJSONSchemaSupport(); detected != "" {
							nativeJSONSchema = detected
						}
					}
					if wantThinking && statusInfo.ThinkingControl != "" {
						thinkingControl = statusInfo.ThinkingControl
					}
				}
			}
		}
		if endpoint.Private && ((wantSlots && probedSlots == 0) || (wantThinking && thinkingControl == "")) {
			propsBudget := byokLlamaPropsTimeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining < propsBudget {
					propsBudget = remaining
				}
			}
			if propsBudget >= 200*time.Millisecond {
				propsCtx, cancel := context.WithTimeout(ctx, propsBudget)
				doc, definitiveNonLlama := fetchLlamaPropsDoc(propsCtx, client, endpoint.BaseURL+endpoint.Path, endpoint.APIKey, endpoint.Private)
				cancel()
				if doc != nil {
					if wantSlots && probedSlots == 0 {
						probedSlots = extractLlamaPropsSlots(doc, maxByokConcurrency)
					}
					if wantThinking && thinkingControl == "" {
						if detected := classifyLlamaPropsThinkingControl(doc); detected != "" {
							thinkingControl = detected
						} else {
							thinkingControl = piThinkingControlNone
						}
					}
				} else if wantThinking && thinkingControl == "" && definitiveNonLlama {
					thinkingControl = piThinkingControlNone
				}
			}
		} else if wantThinking && !endpoint.Private {
			// Never send GET /props with Bearer auth to public third-party endpoints.
			thinkingControl = piThinkingControlNone
		}
		if endpoint.Protocol == "openai-chat" && nativeJSONSchema == "" {
			schemaBudget := byokNativeSchemaProbeTimeout
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining < schemaBudget {
					schemaBudget = remaining
				}
			}
			if schemaBudget > 0 {
				schemaThinking := thinkingControl
				if schemaThinking != piThinkingControlQwenChatTemplate && slices.Contains(supportedEfforts, "none") {
					schemaThinking = piThinkingControlReasoningEffortNone
				}
				schemaCtx, cancel := context.WithTimeout(ctx, schemaBudget)
				nativeJSONSchema = probeByokNativeJSONSchema(schemaCtx, client, endpoint, schemaThinking)
				cancel()
			}
		}
	}

	probeVersion := 0
	if nativeJSONSchema != "" {
		probeVersion = byokNativeJSONSchemaProbeVersion
	}
	return ByokCredentials{
		Schema:                       byokCredentialsSchema,
		Protocol:                     endpoint.Protocol,
		BaseURL:                      endpoint.BaseURL,
		Path:                         endpoint.Path,
		Endpoint:                     endpoint.Endpoint,
		APIKey:                       endpoint.APIKey,
		ModelID:                      endpoint.ModelID,
		ContextWindow:                window,
		ExplicitContextWindow:        endpoint.ExplicitContextWindow,
		SupportedEfforts:             supportedEfforts,
		Concurrency:                  endpoint.Concurrency,
		ProbedSlots:                  probedSlots,
		Engine:                       engine,
		ThinkingControl:              thinkingControl,
		NativeJSONSchema:             nativeJSONSchema,
		NativeJSONSchemaProbeVersion: probeVersion,
		KeySaved:                     endpoint.APIKey != "",
	}, nil
}

type byokListedModel struct {
	Item             wire.ByokModelListModelsItem
	SupportedEfforts []string
}

// ListByokModels queries the endpoint's /models address and returns the sorted
// model list.
func ListByokModels(ctx context.Context, client *http.Client, endpoint ByokEndpoint) (wire.ByokModelList, error) {
	targetURL, listed, err := fetchByokListedModels(ctx, client, endpoint)
	if err != nil {
		return wire.ByokModelList{}, err
	}
	if len(listed) > maxByokListedModels {
		listed = listed[:maxByokListedModels]
	}
	rows := make([]wire.ByokModelListModelsItem, 0, len(listed))
	for _, entry := range listed {
		rows = append(rows, entry.Item)
	}
	return wire.ByokModelList{URL: targetURL, Models: rows}, nil
}

func fetchByokListedModels(ctx context.Context, client *http.Client, endpoint ByokEndpoint) (string, []byokListedModel, error) {
	targetURL := endpoint.ModelsURL()
	doc, err := callByokJSON(ctx, client, http.MethodGet, targetURL, endpoint.Protocol, endpoint.APIKey, endpoint.Private, nil)
	if err != nil {
		return targetURL, nil, err
	}
	listed := extractByokListedModels(doc)
	if len(listed) == 0 {
		return targetURL, nil, &ModelSourceError{
			Code:    "BYOK_UPSTREAM_REJECTED",
			Message: sanitizeModelSourceMessage(fmt.Sprintf("%s listed no models.", targetURL), "The BYOK endpoint listed no models.", endpoint.APIKey),
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Item.ID < listed[j].Item.ID })
	return targetURL, listed, nil
}

func extractByokListedModels(doc map[string]any) []byokListedModel {
	if doc == nil {
		return nil
	}
	rawRows, ok := doc["data"].([]any)
	if !ok {
		return nil
	}
	models := make([]byokListedModel, 0, len(rawRows))
	for _, entry := range rawRows {
		row, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		id, _ := row["id"].(string)
		if id == "" {
			continue
		}
		item := wire.ByokModelListModelsItem{ID: id}
		if name, ok := row["name"].(string); ok && name != "" && name != id {
			item.Name = name
		} else if displayName, ok := row["display_name"].(string); ok && displayName != "" && displayName != id {
			item.Name = displayName
		}
		for _, field := range []string{"context_length", "context_window", "max_input_tokens", "max_model_len"} {
			if value, ok := parsePositiveUint64(row[field], maxByokContextWindow); ok {
				item.ContextWindow = &value
				break
			}
		}
		models = append(models, byokListedModel{
			Item:             item,
			SupportedEfforts: extractByokRowEfforts(row),
		})
	}
	return models
}

func extractByokRowEfforts(row map[string]any) []string {
	for _, field := range []string{"supported_reasoning_efforts", "reasoning_efforts"} {
		if efforts := sanitizeByokEfforts(row[field]); len(efforts) > 0 {
			return efforts
		}
	}
	return nil
}

func appendSanitizedByokEffort(out []string, raw string) []string {
	token := strings.ToLower(strings.TrimSpace(raw))
	if token == "off" {
		token = "none"
	}
	if !slices.Contains(allowedByokEfforts, token) || slices.Contains(out, token) {
		return out
	}
	return append(out, token)
}

func sanitizeByokEfforts(raw any) []string {
	var out []string
	switch items := raw.(type) {
	case []any:
		for _, entry := range items {
			s, ok := entry.(string)
			if !ok {
				continue
			}
			out = appendSanitizedByokEffort(out, s)
			if len(out) >= len(allowedByokEfforts) {
				break
			}
		}
	case []string:
		for _, s := range items {
			out = appendSanitizedByokEffort(out, s)
			if len(out) >= len(allowedByokEfforts) {
				break
			}
		}
	default:
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parsePositiveUint64(raw any, limit uint64) (uint64, bool) {
	switch value := raw.(type) {
	case float64:
		if value < 1 || value > float64(limit) || value != float64(uint64(value)) {
			return 0, false
		}
		return uint64(value), true
	case int:
		if value < 1 || uint64(value) > limit {
			return 0, false
		}
		return uint64(value), true
	case int64:
		if value < 1 || uint64(value) > limit {
			return 0, false
		}
		return uint64(value), true
	case uint64:
		if value < 1 || value > limit {
			return 0, false
		}
		return value, true
	}
	return 0, false
}

func byokListedModelMetadata(rows []byokListedModel, target string) (contextWindow uint64, supportedEfforts []string) {
	_, targetSuffix, hasTargetSlash := strings.Cut(target, "/")
	exactMatched := false
	for _, row := range rows {
		if row.Item.ID != target {
			continue
		}
		exactMatched = true
		if contextWindow == 0 && row.Item.ContextWindow != nil && *row.Item.ContextWindow > 0 {
			contextWindow = *row.Item.ContextWindow
		}
		if len(supportedEfforts) == 0 && len(row.SupportedEfforts) > 0 {
			supportedEfforts = slices.Clone(row.SupportedEfforts)
		}
	}
	if exactMatched {
		return contextWindow, supportedEfforts
	}
	for _, row := range rows {
		_, rowSuffix, hasRowSlash := strings.Cut(row.Item.ID, "/")
		if (hasRowSlash && rowSuffix == target) || (hasTargetSlash && targetSuffix == row.Item.ID) {
			hasWindow := row.Item.ContextWindow != nil && *row.Item.ContextWindow > 0
			hasEfforts := len(row.SupportedEfforts) > 0
			if !hasWindow && !hasEfforts {
				continue
			}
			if hasWindow {
				contextWindow = *row.Item.ContextWindow
			}
			if hasEfforts {
				supportedEfforts = slices.Clone(row.SupportedEfforts)
			}
			return contextWindow, supportedEfforts
		}
	}
	return 0, nil
}

// isSupportedModelSourceMode reports whether mode is one of the valid modes.
func isSupportedModelSourceMode(mode string) bool {
	return slices.Contains([]string{"local", "subscription", "byok"}, mode)
}
