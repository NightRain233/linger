package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/netguard"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const (
	directLocalInvokeDisableEnv = "LINGER_DISABLE_DIRECT_LOCAL_INVOKE"
	directPiModelsReadBudget    = 512 << 10
	directPiSettingsReadBudget  = 256 << 10
	directPiMaxResponseBytes    = 4 << 20
	directPiMaxSSELineBytes     = modelInvokeMaxJSONOutputBytes
)

var (
	directLocalClientsOnce       sync.Once
	directLocalPrivateClient     *http.Client
	directPiKnownThinkingEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
)

func initDirectLocalHTTPClients() {
	directLocalClientsOnce.Do(func() {
		// Enforce requirePrivate=true at dial time for both HTTP and HTTPS
		// private hosts so DNS rebinding on .local or single-label hosts can
		// never leak Authorization headers to a public IP.
		directLocalPrivateClient = newDirectLocalHTTPClient(true, true)
	})
}

func newDirectLocalHTTPClient(private, requirePrivate bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	if private {
		transport.Proxy = nil
		transport.ForceAttemptHTTP2 = false
	}
	transport.DialContext = netguard.DialContext(requirePrivate, 10*time.Second)
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type directPiModelsFile struct {
	Providers map[string]directPiProviderEntry `json:"providers"`
}

type directPiProviderEntry struct {
	BaseURL        string                         `json:"baseUrl"`
	API            string                         `json:"api"`
	APIKey         string                         `json:"apiKey"`
	AuthHeader     *bool                          `json:"authHeader,omitempty"`
	Headers        map[string]string              `json:"headers,omitempty"`
	Models         []directPiModelEntry           `json:"models"`
	ModelOverrides map[string]directPiModelConfig `json:"modelOverrides,omitempty"`
}

type directPiModelConfig struct {
	Headers     map[string]string `json:"headers,omitempty"`
	MaxTokens   int               `json:"maxTokens,omitempty"`
	Temperature *float64          `json:"temperature,omitempty"`
}

type directPiModelEntry struct {
	ID               string                     `json:"id"`
	Reasoning        bool                       `json:"reasoning"`
	ThinkingLevelMap map[string]json.RawMessage `json:"thinkingLevelMap,omitempty"`
	ContextWindow    int                        `json:"contextWindow"`
	MaxTokens        int                        `json:"maxTokens"`
	Temperature      *float64                   `json:"temperature,omitempty"`
	Headers          map[string]string          `json:"headers,omitempty"`
	Compat           *directPiModelCompat       `json:"compat,omitempty"`
}

type directPiModelCompat struct {
	SupportsDeveloperRole   *bool  `json:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool  `json:"supportsReasoningEffort,omitempty"`
	ThinkingFormat          string `json:"thinkingFormat,omitempty"`
}

type directPiSettingsFile struct {
	DefaultProvider      string            `json:"defaultProvider"`
	DefaultModel         string            `json:"defaultModel"`
	DefaultThinkingLevel string            `json:"defaultThinkingLevel"`
	ModelThinkingLevels  map[string]string `json:"modelThinkingLevels"`
}

type directPiTarget struct {
	QualifiedModel string
	ProviderID     string
	ModelID        string
	EndpointURL    string
	APIKey         string
	Headers        map[string]string
	Model          directPiModelEntry
	DefaultEffort  string
	Private        bool
	PlainHTTP      bool
}

func directLocalInvokeDisabled(request ModelInvokeRequest, installed ModelInvokeRuntime) bool {
	check := func(val string) bool {
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "1", "true", "yes":
			return true
		default:
			return false
		}
	}
	if val, ok := request.Environment["LINGER_DISABLE_DIRECT_LOCAL_INVOKE"]; ok {
		return check(val)
	}
	if val, ok := installed.Environment["LINGER_DISABLE_DIRECT_LOCAL_INVOKE"]; ok {
		return check(val)
	}
	return check(os.Getenv("LINGER_DISABLE_DIRECT_LOCAL_INVOKE"))
}

func unescapePiConfigLiteral(raw string) (string, bool) {
	return unescapePiLiteral(raw, false)
}

func unescapePiLiteral(raw string, allowEmpty bool) (string, bool) {
	if raw == "" {
		return "", allowEmpty
	}
	if strings.HasPrefix(raw, "!") {
		return "", false
	}
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '$' {
			out.WriteByte(raw[i])
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		next := raw[i+1]
		switch {
		case next == '$':
			out.WriteByte('$')
			i++
		case next == '!' && i == 0:
			out.WriteByte('!')
			i++
		default:
			// Unescaped $VAR interpolation must stay on Pi's config resolver.
			return "", false
		}
	}
	result := out.String()
	if !allowEmpty && strings.TrimSpace(result) == "" {
		return "", false
	}
	return result, true
}

func resolveDirectPiTarget(request ModelInvokeRequest, installed ModelInvokeRuntime) (directPiTarget, bool) {
	baseEnv := maps.Clone(installed.Environment)
	if len(request.Environment) > 0 {
		if baseEnv == nil {
			baseEnv = make(map[string]string, len(request.Environment))
		}
		for key, value := range request.Environment {
			baseEnv[key] = value
		}
	}
	sourceEnv, err := localworkspace.PiSourceEnvironment(baseEnv)
	if err != nil {
		return directPiTarget{}, false
	}
	agentDir := strings.TrimSpace(sourceEnv["PI_CODING_AGENT_DIR"])
	if agentDir == "" {
		return directPiTarget{}, false
	}

	var settings directPiSettingsFile
	if rawSettings, err := readDirectBoundedFile(filepath.Join(agentDir, "settings.json"), directPiSettingsReadBudget); err == nil {
		_ = json.Unmarshal(rawSettings, &settings)
	}

	requestedModel := strings.TrimSpace(request.Model)
	var providerID, modelID string
	if requestedModel != "" && requestedModel != "default" {
		if !native.IsManagedPiModel(requestedModel) {
			return directPiTarget{}, false
		}
		var ok bool
		providerID, modelID, ok = strings.Cut(requestedModel, "/")
		if !ok {
			return directPiTarget{}, false
		}
		providerID = strings.TrimSpace(providerID)
		modelID = strings.TrimSpace(modelID)
	} else {
		providerID = strings.TrimSpace(settings.DefaultProvider)
		modelID = strings.TrimSpace(settings.DefaultModel)
		if !native.IsManagedPiProvider(providerID) || modelID == "" {
			return directPiTarget{}, false
		}
	}

	rawModels, err := readDirectBoundedFile(filepath.Join(agentDir, "models.json"), directPiModelsReadBudget)
	if err != nil {
		return directPiTarget{}, false
	}
	var modelsDoc directPiModelsFile
	if json.Unmarshal(rawModels, &modelsDoc) != nil {
		return directPiTarget{}, false
	}
	providerEntry, ok := modelsDoc.Providers[providerID]
	if !ok {
		return directPiTarget{}, false
	}
	if !strings.EqualFold(strings.TrimSpace(providerEntry.API), "openai-completions") {
		return directPiTarget{}, false
	}
	if providerEntry.AuthHeader != nil && !*providerEntry.AuthHeader {
		return directPiTarget{}, false
	}
	apiKey, ok := unescapePiConfigLiteral(providerEntry.APIKey)
	if !ok {
		return directPiTarget{}, false
	}
	baseURL := strings.TrimRight(strings.TrimSpace(providerEntry.BaseURL), "/")
	parsedURL, err := url.Parse(baseURL)
	if err != nil ||
		(parsedURL.Scheme != "http" && parsedURL.Scheme != "https") ||
		parsedURL.Hostname() == "" ||
		parsedURL.User != nil ||
		parsedURL.RawQuery != "" ||
		parsedURL.Fragment != "" {
		return directPiTarget{}, false
	}
	// Restrict the direct HTTP fast-path strictly to loopback and private-LAN
	// endpoints; public endpoints stay on Pi so redirects, vendor headers, and
	// cloud compat rules remain handled by Pi's provider adapter.
	private, err := netguard.ClassifyHost(parsedURL.Hostname())
	plainHTTP := strings.EqualFold(parsedURL.Scheme, "http")
	if err != nil || !private {
		return directPiTarget{}, false
	}

	var matchedModel *directPiModelEntry
	for i := range providerEntry.Models {
		if strings.TrimSpace(providerEntry.Models[i].ID) == modelID {
			copied := providerEntry.Models[i]
			matchedModel = &copied
			break
		}
	}
	if matchedModel == nil {
		return directPiTarget{}, false
	}

	headers := make(map[string]string)
	if !mergeSafeDirectHeaders(headers, providerEntry.Headers) ||
		!mergeSafeDirectHeaders(headers, matchedModel.Headers) {
		return directPiTarget{}, false
	}
	if override, hasOverride := providerEntry.ModelOverrides[modelID]; hasOverride {
		if !mergeSafeDirectHeaders(headers, override.Headers) {
			return directPiTarget{}, false
		}
		if override.MaxTokens > 0 {
			matchedModel.MaxTokens = override.MaxTokens
		}
		if override.Temperature != nil {
			matchedModel.Temperature = override.Temperature
		}
	}

	qualifiedModel := providerID + "/" + modelID
	defaultEffort := ""
	if lvl, ok := settings.ModelThinkingLevels[qualifiedModel]; ok && strings.TrimSpace(lvl) != "" {
		defaultEffort = strings.TrimSpace(lvl)
	} else if settings.DefaultProvider == providerID && settings.DefaultModel == modelID && strings.TrimSpace(settings.DefaultThinkingLevel) != "" {
		defaultEffort = strings.TrimSpace(settings.DefaultThinkingLevel)
	}

	return directPiTarget{
		QualifiedModel: qualifiedModel,
		ProviderID:     providerID,
		ModelID:        modelID,
		EndpointURL:    baseURL + "/chat/completions",
		APIKey:         apiKey,
		Headers:        headers,
		Model:          *matchedModel,
		DefaultEffort:  defaultEffort,
		Private:        private,
		PlainHTTP:      plainHTTP,
	}, true
}

func mergeSafeDirectHeaders(dst, src map[string]string) bool {
	for k, v := range src {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.ContainsAny(key, "\r\n") {
			return false
		}
		unescaped, ok := unescapePiLiteral(v, true)
		if !ok || strings.ContainsAny(unescaped, "\r\n") {
			return false
		}
		if isReservedDirectHeader(key) {
			continue
		}
		if strings.EqualFold(key, "Connection") && strings.EqualFold(strings.TrimSpace(unescaped), "close") {
			continue
		}
		dst[key] = unescaped
	}
	return true
}

func isReservedDirectHeader(key string) bool {
	switch strings.ToLower(key) {
	case "authorization", "content-type", "host", "accept", "transfer-encoding", "content-length":
		return true
	default:
		return false
	}
}

func readDirectBoundedFile(path string, maxBytes int64) ([]byte, error) {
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
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

// tryDirectLocalPiInvoke executes tool-free managed Pi text and structured
// invocations directly against the configured OpenAI-compatible Chat
// Completions endpoint over a pooled keep-alive HTTP/1.1 client, bypassing Pi
// subprocess startup. Returns (result, false) to fall back to Pi whenever the
// request or endpoint configuration is outside the direct fast-path.
func (m ModelInvoker) tryDirectLocalPiInvoke(
	ctx context.Context,
	request ModelInvokeRequest,
	installed ModelInvokeRuntime,
) (ModelInvokeResult, bool) {
	if request.RuntimeType != "pi" {
		return ModelInvokeResult{}, false
	}
	if request.Mode != ModelInvokeText && request.Mode != ModelInvokeStructured {
		return ModelInvokeResult{}, false
	}
	if len(request.WorkspaceFiles) > 0 {
		return ModelInvokeResult{}, false
	}
	if directLocalInvokeDisabled(request, installed) {
		return ModelInvokeResult{}, false
	}
	target, ok := resolveDirectPiTarget(request, installed)
	if !ok {
		return ModelInvokeResult{}, false
	}

	payload, err := buildDirectPiChatRequest(request, target)
	if err != nil {
		if errors.Is(err, native.ErrPiUnsupportedEffort) {
			return ModelInvokeResult{
				Outcome: ModelInvokeFailed,
				Model:   target.QualifiedModel,
				Reason:  "Pi background reasoning effort is unsupported",
			}, true
		}
		return ModelInvokeResult{}, false
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Reason:  "Could not encode model request",
		}, true
	}

	invokeCtx, cancel := context.WithTimeout(ctx, modelInvokeTimeout(request.Timeout))
	defer cancel()

	httpReq, err := http.NewRequestWithContext(invokeCtx, http.MethodPost, target.EndpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Reason:  "Could not construct model request",
		}, true
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+target.APIKey)
	if request.StreamDeltas || request.OnDelta != nil {
		httpReq.Header.Set("Accept", "text/event-stream, application/json")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	for k, v := range target.Headers {
		httpReq.Header.Set(k, v)
	}

	client := m.directHTTPClient(target)
	resp, err := client.Do(httpReq)
	if err != nil {
		return classifyDirectPiTransportError(ctx, invokeCtx, err, target.QualifiedModel), true
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, modelInvokeMaxDiagnosticBytes))
		return classifyDirectPiHTTPError(resp.StatusCode, string(errBody), target.QualifiedModel), true
	}

	contentType := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if strings.Contains(contentType, "text/event-stream") {
		return readDirectPiSSEStream(ctx, invokeCtx, resp.Body, request, target), true
	}
	return readDirectPiJSONResponse(ctx, invokeCtx, resp.Body, request, target), true
}

func (m ModelInvoker) directHTTPClient(_ directPiTarget) *http.Client {
	if m.DirectHTTPClient != nil {
		return m.DirectHTTPClient
	}
	initDirectLocalHTTPClients()
	return directLocalPrivateClient
}

func buildDirectPiChatRequest(request ModelInvokeRequest, target directPiTarget) (map[string]any, error) {
	streaming := request.StreamDeltas || request.OnDelta != nil
	messages := make([]map[string]any, 0, 2)
	if strings.TrimSpace(request.Instructions) != "" {
		systemRole := "system"
		if target.Model.Compat != nil &&
			target.Model.Compat.SupportsDeveloperRole != nil &&
			*target.Model.Compat.SupportsDeveloperRole {
			systemRole = "developer"
		}
		messages = append(messages, map[string]any{
			"role":    systemRole,
			"content": request.Instructions,
		})
	}
	userPrompt := request.Input
	if request.Mode == ModelInvokeStructured && !request.PiNativeJSONSchema {
		userPrompt = structuredModelInvokeInput(request)
	}
	messages = append(messages, map[string]any{
		"role":    "user",
		"content": userPrompt,
	})

	payload := map[string]any{
		"model":    target.ModelID,
		"messages": messages,
		"stream":   streaming,
	}
	if streaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if target.Model.MaxTokens > 0 {
		payload["max_tokens"] = target.Model.MaxTokens
	}
	if target.Model.Temperature != nil {
		payload["temperature"] = *target.Model.Temperature
	}
	if request.Mode == ModelInvokeStructured && request.PiNativeJSONSchema && len(bytes.TrimSpace(request.OutputSchema)) > 0 {
		payload["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "structured_output",
				"strict": true,
				"schema": json.RawMessage(bytes.TrimSpace(request.OutputSchema)),
			},
		}
	}
	if err := applyDirectPiReasoning(payload, request.ReasoningEffort, target); err != nil {
		return nil, err
	}
	return payload, nil
}

func applyDirectPiReasoning(payload map[string]any, requestedEffort string, target directPiTarget) error {
	normalizedRequested, err := normalizeDirectRequestedEffort(requestedEffort)
	if err != nil {
		return err
	}
	if !target.Model.Reasoning {
		return nil
	}
	effective := normalizedRequested
	if effective == "" && target.DefaultEffort != "" {
		if def, defErr := normalizeDirectRequestedEffort(target.DefaultEffort); defErr == nil {
			effective = def
		}
	}
	if effective == "" {
		return nil
	}

	allowed := directPiAllowedEfforts(target.Model.ThinkingLevelMap)
	if len(allowed) > 0 {
		effective = native.NormalizeReasoningEffort(effective, allowed, "")
	}
	piKey := effective
	if piKey == "none" {
		piKey = "off"
	}

	compat := target.Model.Compat
	if compat != nil && compat.ThinkingFormat == "qwen-chat-template" {
		payload["chat_template_kwargs"] = map[string]any{
			"enable_thinking": piKey != "off",
		}
		if compat.SupportsReasoningEffort != nil && !*compat.SupportsReasoningEffort {
			return nil
		}
	}
	if compat != nil && compat.SupportsReasoningEffort != nil && !*compat.SupportsReasoningEffort {
		return nil
	}

	if len(target.Model.ThinkingLevelMap) > 0 {
		raw, present := target.Model.ThinkingLevelMap[piKey]
		if present {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				return nil
			}
			var wireVal string
			if json.Unmarshal(trimmed, &wireVal) == nil && strings.TrimSpace(wireVal) != "" {
				payload["reasoning_effort"] = wireVal
			}
			return nil
		}
		if piKey == "off" {
			return nil
		}
	}
	if piKey != "off" {
		payload["reasoning_effort"] = piKey
	}
	return nil
}

func normalizeDirectRequestedEffort(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "":
		return "", nil
	case "none", "off":
		return "none", nil
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return trimmed, nil
	default:
		return "", native.ErrPiUnsupportedEffort
	}
}

func directPiAllowedEfforts(levelMap map[string]json.RawMessage) []string {
	if len(levelMap) == 0 {
		return slices.Clone(directPiKnownThinkingEfforts)
	}
	allowed := make([]string, 0, len(directPiKnownThinkingEfforts))
	for _, effort := range directPiKnownThinkingEfforts {
		key := effort
		if key == "none" {
			key = "off"
		}
		raw, present := levelMap[key]
		if !present {
			if key == "off" || (key != "xhigh" && key != "max") {
				allowed = append(allowed, effort)
			}
			continue
		}
		if !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			allowed = append(allowed, effort)
		}
	}
	return allowed
}

type directOpenAIUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *directOpenAIUsage) toModelInvokeUsage() *ModelInvokeUsage {
	if u == nil {
		return nil
	}
	input := max(u.PromptTokens, 0)
	output := max(u.CompletionTokens, 0)
	var cached, reasoning int64
	if u.PromptTokensDetails != nil {
		cached = min(max(u.PromptTokensDetails.CachedTokens, 0), input)
	}
	if u.CompletionTokensDetails != nil {
		reasoning = min(max(u.CompletionTokensDetails.ReasoningTokens, 0), output)
	}
	return &ModelInvokeUsage{
		InputTokens:       input,
		CachedInputTokens: cached,
		OutputTokens:      output,
		ReasoningTokens:   reasoning,
	}
}

type directOpenAIChatResponse struct {
	Choices []struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *directOpenAIUsage `json:"usage"`
}

type directOpenAIChatChunk struct {
	Choices []struct {
		Delta struct {
			Content json.RawMessage `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *directOpenAIUsage `json:"usage"`
}

func extractDirectOpenAIText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var plain string
	if json.Unmarshal(trimmed, &plain) == nil {
		return plain
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" || p.Type == "output_text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

func readDirectPiJSONResponse(
	ctx, invokeCtx context.Context,
	body io.Reader,
	request ModelInvokeRequest,
	target directPiTarget,
) ModelInvokeResult {
	raw, err := io.ReadAll(io.LimitReader(body, directPiMaxResponseBytes+1))
	if err != nil {
		return classifyDirectPiTransportError(ctx, invokeCtx, err, target.QualifiedModel)
	}
	if len(raw) > directPiMaxResponseBytes {
		return ModelInvokeResult{
			Outcome: ModelInvokeOutputLimited,
			Model:   target.QualifiedModel,
			Reason:  "Pi background reply exceeds 1 MiB",
		}
	}
	var parsed directOpenAIChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Reason:  "Pi background call did not complete",
		}
	}
	usage := parsed.Usage.toModelInvokeUsage()
	if len(parsed.Choices) == 0 {
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Usage:   nonZeroModelInvokeUsage(usage),
			Reason:  "Pi background call did not complete",
		}
	}
	choice := parsed.Choices[0]
	text := extractDirectOpenAIText(choice.Message.Content)
	if request.MaxOutputChars > 0 && utf8.RuneCountInString(text) > request.MaxOutputChars {
		return ModelInvokeResult{
			Outcome: ModelInvokeOutputLimited,
			Model:   target.QualifiedModel,
			Usage:   nonZeroModelInvokeUsage(usage),
			Reason:  "Pi background reply exceeded the character limit",
		}
	}
	if len(text) > ModelInvokeMaxTextBytes {
		return ModelInvokeResult{
			Outcome: ModelInvokeOutputLimited,
			Model:   target.QualifiedModel,
			Usage:   nonZeroModelInvokeUsage(usage),
			Reason:  "Pi background reply exceeds 1 MiB",
		}
	}
	if request.OnDelta != nil && text != "" {
		request.OnDelta(text)
	}
	return finalizeDirectPiOutcome(text, choice.FinishReason, usage, target)
}

func readDirectPiSSEStream(
	ctx, invokeCtx context.Context,
	body io.Reader,
	request ModelInvokeRequest,
	target directPiTarget,
) ModelInvokeResult {
	reader := bufio.NewReaderSize(body, 64<<10)
	var (
		textBuilder  strings.Builder
		runeCount    int
		finishReason string
		usage        *ModelInvokeUsage
	)
	for {
		line, err := readDirectSSELine(reader, directPiMaxSSELineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			if errors.Is(err, errDirectSSELineTooLong) {
				return ModelInvokeResult{
					Outcome: ModelInvokeOutputLimited,
					Model:   target.QualifiedModel,
					Usage:   nonZeroModelInvokeUsage(usage),
					Reason:  "Pi background reply exceeds 1 MiB",
				}
			}
			return classifyDirectPiTransportError(ctx, invokeCtx, err, target.QualifiedModel)
		}
		trimmed := strings.TrimSpace(string(line))
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if data == "[DONE]" {
				break
			}
			if data != "" {
				var chunk directOpenAIChatChunk
				if json.Unmarshal([]byte(data), &chunk) == nil {
					if chunk.Usage != nil {
						usage = chunk.Usage.toModelInvokeUsage()
					}
					if len(chunk.Choices) > 0 {
						choice := chunk.Choices[0]
						if choice.FinishReason != nil && *choice.FinishReason != "" {
							finishReason = *choice.FinishReason
						}
						if delta := extractDirectOpenAIText(choice.Delta.Content); delta != "" {
							if textBuilder.Len()+len(delta) > ModelInvokeMaxTextBytes {
								return ModelInvokeResult{
									Outcome: ModelInvokeOutputLimited,
									Model:   target.QualifiedModel,
									Usage:   nonZeroModelInvokeUsage(usage),
									Reason:  "Pi background reply exceeds 1 MiB",
								}
							}
							if request.MaxOutputChars > 0 {
								deltaRunes := utf8.RuneCountInString(delta)
								if runeCount+deltaRunes > request.MaxOutputChars {
									return ModelInvokeResult{
										Outcome: ModelInvokeOutputLimited,
										Model:   target.QualifiedModel,
										Usage:   nonZeroModelInvokeUsage(usage),
										Reason:  "Pi background reply exceeded the character limit",
									}
								}
								runeCount += deltaRunes
							}
							textBuilder.WriteString(delta)
							if request.OnDelta != nil {
								request.OnDelta(delta)
							}
						}
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return finalizeDirectPiOutcome(textBuilder.String(), finishReason, usage, target)
}

var errDirectSSELineTooLong = errors.New("SSE line exceeds limit")

func readDirectSSELine(reader *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > maxBytes {
			return nil, errDirectSSELineTooLong
		}
		line = append(line, fragment...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

func finalizeDirectPiOutcome(text, finishReason string, usage *ModelInvokeUsage, target directPiTarget) ModelInvokeResult {
	if strings.EqualFold(strings.TrimSpace(finishReason), "length") {
		if isDirectPiContextOverflow(usage, target.Model.ContextWindow, target.Model.MaxTokens) {
			return ModelInvokeResult{
				Outcome: ModelInvokeContextTooLong,
				Model:   target.QualifiedModel,
				Usage:   nonZeroModelInvokeUsage(usage),
				Reason:  "Model invocation prompt exceeds the model context window",
			}
		}
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Usage:   nonZeroModelInvokeUsage(usage),
			Reason:  "Pi background call did not complete",
		}
	}
	if strings.TrimSpace(text) == "" {
		return ModelInvokeResult{
			Outcome: ModelInvokeFailed,
			Model:   target.QualifiedModel,
			Usage:   nonZeroModelInvokeUsage(usage),
			Reason:  "Pi background call did not complete",
		}
	}
	return ModelInvokeResult{
		Outcome: ModelInvokeCompleted,
		Text:    text,
		Model:   target.QualifiedModel,
		Usage:   usage,
	}
}

func isDirectPiContextOverflow(usage *ModelInvokeUsage, contextWindow, maxTokens int) bool {
	if usage == nil || contextWindow <= 0 {
		return false
	}
	total := usage.InputTokens + usage.OutputTokens
	if usage.OutputTokens == 0 && usage.InputTokens >= int64(contextWindow)*9/10 {
		return true
	}
	if total >= int64(contextWindow) {
		if maxTokens <= 0 || usage.OutputTokens < int64(maxTokens) {
			return true
		}
	}
	return false
}

func classifyDirectPiTransportError(ctx, invokeCtx context.Context, err error, model string) ModelInvokeResult {
	if ctx.Err() != nil {
		return ModelInvokeResult{
			Outcome: ModelInvokeCanceled,
			Model:   model,
			Reason:  "Model invocation was canceled",
		}
	}
	if errors.Is(invokeCtx.Err(), context.DeadlineExceeded) {
		return ModelInvokeResult{
			Outcome: ModelInvokeTimedOut,
			Model:   model,
			Reason:  "Model invocation timed out",
		}
	}
	_ = err
	return ModelInvokeResult{
		Outcome: ModelInvokeRuntimeUnavailable,
		Model:   model,
		Reason:  "Pi background model service is unavailable",
	}
}

func classifyDirectPiHTTPError(statusCode int, body, model string) ModelInvokeResult {
	synthetic := strconv.Itoa(statusCode) + ": " + body
	if apiErr, ok := native.ParseStructuredAPIError(synthetic); ok {
		classifiedCode, apiDiag := native.ClassifyStructuredAPIError(apiErr)
		if classifiedCode == "" {
			classifiedCode = diagnosticFailureCode(apiDiag)
		}
		switch classifiedCode {
		case "context_too_long":
			return ModelInvokeResult{Outcome: ModelInvokeContextTooLong, Model: model, Reason: "Model invocation prompt exceeds the model context window"}
		case "model_unavailable":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeIncompatible, Model: model, Reason: "Pi background model is not available"}
		case "authentication_required":
			return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Model: model, Reason: "Pi background authentication is required"}
		case "model_service_error":
			return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Model: model, Reason: "Pi background model service is unavailable"}
		case "rate_limited":
			return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Model: model, Reason: "Pi background model request was rate limited"}
		}
	}
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return ModelInvokeResult{Outcome: ModelInvokeAuthRequired, Model: model, Reason: "Pi background authentication is required"}
	case statusCode == http.StatusTooManyRequests:
		return ModelInvokeResult{Outcome: ModelInvokeRateLimited, Model: model, Reason: "Pi background model request was rate limited"}
	case statusCode >= 500:
		return ModelInvokeResult{Outcome: ModelInvokeRuntimeUnavailable, Model: model, Reason: "Pi background model service is unavailable"}
	default:
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Model: model, Reason: "Pi background call did not complete"}
	}
}
