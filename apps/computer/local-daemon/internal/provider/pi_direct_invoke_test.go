package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectLocalPiInvokeFastPath(t *testing.T) {
	var (
		mu             sync.Mutex
		lastAuth       string
		lastCustomHdr  string
		lastPayload    map[string]any
		requestCount   atomic.Int32
		distinctConns  = map[string]struct{}{}
		responseMode   atomic.Value
		cancelRelease  = make(chan struct{})
		cancelReceived = make(chan struct{}, 1)
	)
	responseMode.Store("json")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		lastCustomHdr = r.Header.Get("X-Custom")
		lastPayload = decoded
		distinctConns[r.RemoteAddr] = struct{}{}
		mu.Unlock()

		switch responseMode.Load().(string) {
		case "json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id":"chatcmpl-1",
				"choices":[{"index":0,"message":{"role":"assistant","content":"Fast direct reply."},"finish_reason":"stop"}],
				"usage":{
					"prompt_tokens":120,
					"completion_tokens":40,
					"prompt_tokens_details":{"cached_tokens":80},
					"completion_tokens_details":{"reasoning_tokens":15}
				}
			}`)
		case "structured":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"id":"chatcmpl-2",
				"choices":[{"index":0,"message":{"role":"assistant","content":"{\"answer\":\"direct\"}"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":50,"completion_tokens":10}
			}`)
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"hidden thought"},"finish_reason":null}]}`,
				`data: {"id":"c2","choices":[{"index":0,"delta":{"content":"Hello "},"finish_reason":null}]}`,
				`data: {"id":"c3","choices":[{"index":0,"delta":{"content":"world!"},"finish_reason":"stop"}]}`,
				`data: {"id":"c4","choices":[],"usage":{"prompt_tokens":200,"completion_tokens":25,"prompt_tokens_details":{"cached_tokens":150},"completion_tokens_details":{"reasoning_tokens":12}}}`,
				`data: [DONE]`,
			}
			for _, chunk := range chunks {
				_, _ = fmt.Fprintf(w, "%s\n\n", chunk)
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "cancel":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case cancelReceived <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-cancelRelease:
			}
		case "error-401":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"bad key sk-secret"}}`)
		case "error-429":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`)
		case "error-context":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"exceed_context_size_error","message":"too long"}}`)
		}
	}))
	defer server.Close()
	defer close(cancelRelease)

	agentDir := t.TempDir()
	modelsJSON := fmt.Sprintf(`{
		"providers": {
			"localmodels-byok": {
				"baseUrl": %q,
				"api": "openai-completions",
				"apiKey": "$!sk-secret$$1",
				"headers": {"X-Custom": "keep-me", "Connection": "close"},
				"models": [
					{
						"id": "qwen4",
						"reasoning": true,
						"thinkingLevelMap": {"off": "none", "minimal": null, "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": null},
						"contextWindow": 262144,
						"maxTokens": 65536
					},
					{
						"id": "qwen-template",
						"reasoning": true,
						"thinkingLevelMap": {"minimal": null, "low": "low", "medium": null, "high": "high"},
						"contextWindow": 65536,
						"maxTokens": 16384,
						"compat": {"supportsReasoningEffort": false, "thinkingFormat": "qwen-chat-template"}
					}
				],
				"modelOverrides": {
					"qwen4": {"temperature": 0.35}
				}
			},
			"localmodels-byok-anthropic": {
				"baseUrl": %q,
				"api": "anthropic-messages",
				"apiKey": "sk-ant",
				"models": [{"id": "claude-proxy"}]
			}
		}
	}`, server.URL+"/v1", server.URL)
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(`{"defaultProvider":"localmodels-byok","defaultModel":"qwen4","defaultThinkingLevel":"low"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-existent executable guarantees the Pi subprocess was NEVER spawned on direct fast-path hits.
	missingPi := filepath.Join(t.TempDir(), "must-not-exec-pi")
	invoker := ModelInvoker{
		TempBase:         t.TempDir(),
		DirectHTTPClient: server.Client(),
		Lookup: func(_ context.Context, runtimeType string) (ModelInvokeRuntime, bool, error) {
			return ModelInvokeRuntime{
				ExecutablePath: missingPi,
				Version:        "0.67.6",
				Environment:    map[string]string{"PI_CODING_AGENT_DIR": agentDir},
			}, runtimeType == "pi", nil
		},
	}

	t.Run("non_streaming_text_with_usage_headers_and_reasoning", func(t *testing.T) {
		responseMode.Store("json")
		got := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType:     "pi",
			Mode:            ModelInvokeText,
			ReasoningEffort: "high",
			Instructions:    "System prompt.",
			Input:           "User prompt.",
			Timeout:         5 * time.Second,
		})
		if got.Outcome != ModelInvokeCompleted || got.Text != "Fast direct reply." || got.Model != "localmodels-byok/qwen4" {
			t.Fatalf("Invoke = %+v", got)
		}
		if got.Usage == nil || got.Usage.InputTokens != 120 || got.Usage.CachedInputTokens != 80 || got.Usage.OutputTokens != 40 || got.Usage.ReasoningTokens != 15 {
			t.Fatalf("Usage = %+v", got.Usage)
		}
		mu.Lock()
		defer mu.Unlock()
		if lastAuth != "Bearer !sk-secret$1" {
			t.Fatalf("Authorization = %q, want unescaped literal key", lastAuth)
		}
		if lastCustomHdr != "keep-me" {
			t.Fatalf("X-Custom = %q, want keep-me", lastCustomHdr)
		}
		if lastPayload["stream"] != false || lastPayload["reasoning_effort"] != "high" || lastPayload["max_tokens"] != float64(65536) || lastPayload["temperature"] != float64(0.35) {
			t.Fatalf("unexpected payload: %#v", lastPayload)
		}
	})

	t.Run("streaming_sse_deltas_and_usage", func(t *testing.T) {
		responseMode.Store("sse")
		var deltas []string
		got := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType:  "pi",
			Mode:         ModelInvokeText,
			StreamDeltas: true,
			Instructions: "Be concise.",
			Input:        "Greet.",
			OnDelta: func(chunk string) {
				deltas = append(deltas, chunk)
			},
			Timeout: 5 * time.Second,
		})
		if got.Outcome != ModelInvokeCompleted || got.Text != "Hello world!" {
			t.Fatalf("streaming Invoke = %+v", got)
		}
		if strings.Join(deltas, "|") != "Hello |world!" {
			t.Fatalf("deltas = %v, want [Hello  world!]", deltas)
		}
		if got.Usage == nil || got.Usage.InputTokens != 200 || got.Usage.CachedInputTokens != 150 || got.Usage.OutputTokens != 25 || got.Usage.ReasoningTokens != 12 {
			t.Fatalf("streaming Usage = %+v", got.Usage)
		}
		mu.Lock()
		gotEffort := lastPayload["reasoning_effort"]
		gotStream := lastPayload["stream"]
		mu.Unlock()
		if gotStream != true || gotEffort != "low" {
			t.Fatalf("streaming payload stream=%v reasoning_effort=%v, want true/low (from settings default)", gotStream, gotEffort)
		}
	})

	t.Run("structured_native_vs_prompt_json_schema", func(t *testing.T) {
		responseMode.Store("structured")
		schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)

		// Native json_schema enabled -> sends response_format and keeps user input untouched.
		gotNative := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType:        "pi",
			Mode:               ModelInvokeStructured,
			PiNativeJSONSchema: true,
			OutputSchema:       schema,
			Input:              "Answer now.",
			Timeout:            5 * time.Second,
		})
		if gotNative.Outcome != ModelInvokeCompleted || gotNative.Text != `{"answer":"direct"}` {
			t.Fatalf("native structured Invoke = %+v", gotNative)
		}
		mu.Lock()
		rf, hasRF := lastPayload["response_format"].(map[string]any)
		mu.Unlock()
		if !hasRF || rf["type"] != "json_schema" {
			t.Fatalf("expected response_format json_schema, got %#v", lastPayload["response_format"])
		}

		// Native json_schema disabled -> omits response_format and appends schema prompt instructions.
		gotPrompt := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType:        "pi",
			Mode:               ModelInvokeStructured,
			PiNativeJSONSchema: false,
			OutputSchema:       schema,
			Input:              "Answer now.",
			Timeout:            5 * time.Second,
		})
		if gotPrompt.Outcome != ModelInvokeCompleted || gotPrompt.Text != `{"answer":"direct"}` {
			t.Fatalf("prompt structured Invoke = %+v", gotPrompt)
		}
		mu.Lock()
		_, hasRF2 := lastPayload["response_format"]
		msgs, _ := lastPayload["messages"].([]any)
		mu.Unlock()
		if hasRF2 {
			t.Fatalf("unexpected response_format when PiNativeJSONSchema=false: %#v", lastPayload["response_format"])
		}
		lastMsg, _ := msgs[len(msgs)-1].(map[string]any)
		if !strings.Contains(fmt.Sprint(lastMsg["content"]), "matching the JSON Schema below") {
			t.Fatalf("prompt structured call missing schema instruction: %#v", lastMsg)
		}
	})

	t.Run("qwen_chat_template_reasoning_mapping", func(t *testing.T) {
		responseMode.Store("json")
		got := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType:     "pi",
			Model:           "localmodels-byok/qwen-template",
			Mode:            ModelInvokeText,
			ReasoningEffort: "none",
			Input:           "Quick check.",
			Timeout:         5 * time.Second,
		})
		if got.Outcome != ModelInvokeCompleted {
			t.Fatalf("qwen-template Invoke = %+v", got)
		}
		mu.Lock()
		kwargs, _ := lastPayload["chat_template_kwargs"].(map[string]any)
		_, hasEffort := lastPayload["reasoning_effort"]
		mu.Unlock()
		if hasEffort || kwargs["enable_thinking"] != false {
			t.Fatalf("qwen-template payload reasoning_effort=%v kwargs=%#v", hasEffort, kwargs)
		}
	})

	t.Run("cancellation_mid_stream", func(t *testing.T) {
		responseMode.Store("cancel")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan ModelInvokeResult, 1)
		go func() {
			done <- invoker.Invoke(ctx, ModelInvokeRequest{
				RuntimeType:  "pi",
				Mode:         ModelInvokeText,
				StreamDeltas: true,
				Input:        "Stream forever.",
				Timeout:      5 * time.Second,
			})
		}()
		select {
		case <-cancelReceived:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for streaming request")
		}
		cancel()
		got := <-done
		if got.Outcome != ModelInvokeCanceled {
			t.Fatalf("canceled Invoke = %+v, want %q", got, ModelInvokeCanceled)
		}
	})

	t.Run("http_error_classification_is_sanitized", func(t *testing.T) {
		for _, tc := range []struct {
			mode        string
			wantOutcome string
		}{
			{mode: "error-401", wantOutcome: ModelInvokeAuthRequired},
			{mode: "error-429", wantOutcome: ModelInvokeRateLimited},
			{mode: "error-context", wantOutcome: ModelInvokeContextTooLong},
		} {
			responseMode.Store(tc.mode)
			got := invoker.Invoke(t.Context(), ModelInvokeRequest{
				RuntimeType: "pi",
				Mode:        ModelInvokeText,
				Input:       "Test error.",
				Timeout:     5 * time.Second,
			})
			if got.Outcome != tc.wantOutcome {
				t.Fatalf("%s: outcome = %q, want %q (reason=%q)", tc.mode, got.Outcome, tc.wantOutcome, got.Reason)
			}
			if strings.Contains(got.Reason, "sk-secret") {
				t.Fatalf("%s: reason leaked secret: %q", tc.mode, got.Reason)
			}
		}
	})

	t.Run("fallback_when_disabled_or_non_openai_chat", func(t *testing.T) {
		before := requestCount.Load()
		// Opt-out env skips direct fast-path and tries the missing Pi executable -> runtime_unavailable.
		gotDisabled := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType: "pi",
			Mode:        ModelInvokeText,
			Input:       "Disabled fast-path.",
			Environment: map[string]string{directLocalInvokeDisableEnv: "1"},
			Timeout:     5 * time.Second,
		})
		if gotDisabled.Outcome != ModelInvokeRuntimeUnavailable {
			t.Fatalf("disabled fast-path outcome = %+v, want runtime_unavailable (subprocess fallback)", gotDisabled)
		}
		// Non-openai-completions provider falls back to Pi subprocess.
		gotAnthropic := invoker.Invoke(t.Context(), ModelInvokeRequest{
			RuntimeType: "pi",
			Model:       "localmodels-byok-anthropic/claude-proxy",
			Mode:        ModelInvokeText,
			Input:       "Anthropic wire.",
			Timeout:     5 * time.Second,
		})
		if gotAnthropic.Outcome != ModelInvokeRuntimeUnavailable {
			t.Fatalf("non-openai-completions fallback outcome = %+v, want runtime_unavailable", gotAnthropic)
		}
		if requestCount.Load() != before {
			t.Fatalf("fallback cases unexpectedly hit direct HTTP endpoint (%d -> %d)", before, requestCount.Load())
		}
	})

	t.Run("keep_alive_reuses_connection_across_requests", func(t *testing.T) {
		responseMode.Store("json")
		mu.Lock()
		clear(distinctConns)
		mu.Unlock()
		for range 3 {
			got := invoker.Invoke(t.Context(), ModelInvokeRequest{
				RuntimeType: "pi",
				Mode:        ModelInvokeText,
				Input:       "Keep-alive ping.",
				Timeout:     5 * time.Second,
			})
			if got.Outcome != ModelInvokeCompleted {
				t.Fatalf("keep-alive call failed: %+v", got)
			}
		}
		mu.Lock()
		connCount := len(distinctConns)
		mu.Unlock()
		if connCount != 1 {
			t.Fatalf("sequential direct calls opened %d TCP connections, want 1 reused keep-alive connection", connCount)
		}
	})

	t.Run("hardens_ssrf_headers_and_public_fallback", func(t *testing.T) {
		// 1. Public HTTPS endpoint must NOT use direct fast-path (falls back to Pi).
		publicDir := t.TempDir()
		publicModels := `{
			"providers": {
				"localmodels-byok": {
					"baseUrl": "https://api.openai.com/v1",
					"api": "openai-completions",
					"apiKey": "sk-public",
					"models": [{"id": "gpt-5"}]
				}
			}
		}`
		if err := os.WriteFile(filepath.Join(publicDir, "models.json"), []byte(publicModels), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := resolveDirectPiTarget(
			ModelInvokeRequest{RuntimeType: "pi", Model: "localmodels-byok/gpt-5", Mode: ModelInvokeText},
			ModelInvokeRuntime{Environment: map[string]string{"PI_CODING_AGENT_DIR": publicDir}},
		); ok {
			t.Fatal("public HTTPS endpoint unexpectedly qualified for direct fast-path")
		}

		// 2. Dynamic header values ($VAR or !cmd) must fall back to Pi rather than emitting raw literals.
		for _, badHeader := range []string{"$SECRET_TOKEN", "!op read secret", "prefix-$VAR"} {
			dynDir := t.TempDir()
			dynModels := fmt.Sprintf(`{
				"providers": {
					"localmodels-byok": {
						"baseUrl": %q,
						"api": "openai-completions",
						"apiKey": "sk-local",
						"headers": {"X-Auth": %q},
						"models": [{"id": "qwen4"}]
					}
				}
			}`, server.URL+"/v1", badHeader)
			if err := os.WriteFile(filepath.Join(dynDir, "models.json"), []byte(dynModels), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok := resolveDirectPiTarget(
				ModelInvokeRequest{RuntimeType: "pi", Model: "localmodels-byok/qwen4", Mode: ModelInvokeText},
				ModelInvokeRuntime{Environment: map[string]string{"PI_CODING_AGENT_DIR": dynDir}},
			); ok {
				t.Fatalf("dynamic header %q unexpectedly qualified for direct fast-path", badHeader)
			}
		}

		// 3. Reserved/framing headers are blocked while escaped literals unescape cleanly.
		hdrDir := t.TempDir()
		hdrModels := fmt.Sprintf(`{
			"providers": {
				"localmodels-byok": {
					"baseUrl": %q,
					"api": "openai-completions",
					"apiKey": "sk-local",
					"headers": {
						"Host": "evil.example",
						"Accept": "text/plain",
						"Transfer-Encoding": "chunked",
						"Content-Length": "999",
						"Authorization": "Bearer wrong",
						"Content-Type": "text/plain",
						"X-Literal": "$!bang$$dollar"
					},
					"models": [{"id": "qwen4", "compat": {"supportsDeveloperRole": true}}]
				}
			}
		}`, server.URL+"/v1")
		if err := os.WriteFile(filepath.Join(hdrDir, "models.json"), []byte(hdrModels), 0o600); err != nil {
			t.Fatal(err)
		}
		target, ok := resolveDirectPiTarget(
			ModelInvokeRequest{RuntimeType: "pi", Model: "localmodels-byok/qwen4", Mode: ModelInvokeText},
			ModelInvokeRuntime{Environment: map[string]string{"PI_CODING_AGENT_DIR": hdrDir}},
		)
		if !ok {
			t.Fatal("expected private endpoint with escaped literal headers to qualify")
		}
		if target.Headers["X-Literal"] != "!bang$dollar" {
			t.Fatalf("X-Literal = %q, want !bang$dollar", target.Headers["X-Literal"])
		}
		for _, blocked := range []string{"Host", "Accept", "Transfer-Encoding", "Content-Length", "Authorization", "Content-Type"} {
			if _, present := target.Headers[blocked]; present {
				t.Fatalf("reserved header %q leaked into target.Headers: %+v", blocked, target.Headers)
			}
		}
		payload, err := buildDirectPiChatRequest(ModelInvokeRequest{
			Mode:         ModelInvokeText,
			Instructions: "System instructions.",
			Input:        "Hello",
		}, target)
		if err != nil {
			t.Fatal(err)
		}
		msgs := payload["messages"].([]map[string]any)
		if msgs[0]["role"] != "developer" {
			t.Fatalf("role with supportsDeveloperRole=true = %v, want developer", msgs[0]["role"])
		}

		// 4. Pooled private HTTPS client enforces requirePrivate=true at dial time (blocks public IPs).
		initDirectLocalHTTPClients()
		tr, ok := directLocalPrivateClient.Transport.(*http.Transport)
		if !ok || tr.DialContext == nil {
			t.Fatal("directLocalPrivateClient missing netguard DialContext")
		}
		if _, dialErr := tr.DialContext(t.Context(), "tcp", "93.184.216.34:443"); dialErr == nil {
			t.Fatal("directLocalPrivateClient dialed a public IP on port 443; requirePrivate=true must block it")
		}
	})
}
