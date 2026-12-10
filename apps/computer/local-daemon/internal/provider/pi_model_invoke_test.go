package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func TestModelInvokerPi(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture launches the POSIX pnpm Pi shim")
	}
	const structuredReply, textReply = `{"answer":"local"}`, "Local model reply."
	pi, err := filepath.Abs("../../../node_modules/.bin/pi")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pi); err != nil {
		t.Skip("install Computer's pinned Pi with pnpm install to run the local endpoint fixture")
	}
	root := t.TempDir()
	payloads := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var payload json.RawMessage
		if req.URL.Path != "/v1/chat/completions" || json.NewDecoder(req.Body).Decode(&payload) != nil {
			t.Error("unexpected Pi model request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case payloads <- string(payload):
		default:
			t.Error("unexpected additional local model request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		reply := textReply
		if strings.Contains(string(payload), "matching the JSON Schema below") || strings.Contains(string(payload), `"response_format"`) {
			reply = structuredReply
		}
		if _, err := fmt.Fprintf(w, `data: {"id":"test","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}

data: {"id":"test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`, reply); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("models.json", fmt.Sprintf(`{"providers":{"localmodels-byok":{"baseUrl":%q,"api":"openai-completions","apiKey":"fixture","models":[{"id":"fixture"},{"id":"fixture-alt"}]}}}`, server.URL+"/v1"))
	write("settings.json", `{"defaultProvider":"localmodels-byok","defaultModel":"fixture"}`)
	stableWorkDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	invoker := ModelInvoker{
		TempBase:      root,
		StableWorkDir: stableWorkDir,
		Lookup: func(_ context.Context, runtime string) (ModelInvokeRuntime, bool, error) {
			return ModelInvokeRuntime{
				ExecutablePath: pi,
				Environment: map[string]string{
					"HOME":                              root,
					"PI_CODING_AGENT_DIR":               root,
					"PATH":                              os.Getenv("PATH"),
					"LINGER_DISABLE_DIRECT_LOCAL_INVOKE": "1",
				},
			}, runtime == "pi", nil
		},
	}
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	wantSystem := "Fixture instructions.\n\n<cwd>\n" + stableWorkDir + "\n</cwd>"
	for _, mode := range []string{ModelInvokeStructured, ModelInvokeText} {
		t.Run(mode, func(t *testing.T) {
			request := ModelInvokeRequest{RuntimeType: "pi", Mode: mode, ReasoningEffort: "low", Instructions: "Fixture instructions.", Input: "Fixture source.", Timeout: 15 * time.Second}
			want := textReply
			wantUser := "Fixture source."
			if mode == ModelInvokeStructured {
				want = structuredReply
				request.OutputSchema = schema
				wantUser = structuredModelInvokeInput(request)
			}
			result := invoker.Invoke(t.Context(), request)
			if result.Outcome != ModelInvokeCompleted || result.Text != want || result.Model != "localmodels-byok/fixture" {
				t.Fatalf("Pi invocation = %+v", result)
			}
			payload := <-payloads
			captured := decodePiCapturedRequest(t, payload)
			if strings.Contains(payload, `"tools":[{`) || captured.ResponseFormat != nil {
				t.Fatalf("unexpected tools or response_format in default Pi request: %s", payload)
			}
			if len(captured.Messages) != 2 ||
				piCapturedMessageText(t, captured.Messages[0].Content) != wantSystem ||
				piCapturedMessageText(t, captured.Messages[1].Content) != wantUser {
				t.Fatalf("unexpected messages in Pi request (wantSystem=%q): %s", wantSystem, payload)
			}
		})
	}
	t.Run("structured native json_schema for llama.cpp", func(t *testing.T) {
		request := ModelInvokeRequest{
			RuntimeType:        "pi",
			Mode:               ModelInvokeStructured,
			ReasoningEffort:    "low",
			Instructions:       "Fixture instructions.",
			Input:              "Fixture source.",
			OutputSchema:       schema,
			PiNativeJSONSchema: true,
			Timeout:            15 * time.Second,
		}
		result := invoker.Invoke(t.Context(), request)
		if result.Outcome != ModelInvokeCompleted || result.Text != structuredReply || result.Model != "localmodels-byok/fixture" {
			t.Fatalf("Pi native json_schema invocation = %+v", result)
		}
		payload := <-payloads
		captured := decodePiCapturedRequest(t, payload)
		if !captured.Stream || captured.Model != "fixture" || strings.Contains(payload, `"tools":[{`) {
			t.Fatalf("extension merge altered baseline request fields: %s", payload)
		}
		if len(captured.Messages) != 2 ||
			piCapturedMessageText(t, captured.Messages[0].Content) != wantSystem ||
			piCapturedMessageText(t, captured.Messages[1].Content) != "Fixture source." {
			t.Fatalf("native json_schema call mutated static system or user prompt (wantSystem=%q): %s", wantSystem, payload)
		}
		if captured.ResponseFormat == nil ||
			captured.ResponseFormat.Type != "json_schema" ||
			captured.ResponseFormat.JSONSchema == nil ||
			captured.ResponseFormat.JSONSchema.Name != "structured_output" ||
			!captured.ResponseFormat.JSONSchema.Strict ||
			string(captured.ResponseFormat.JSONSchema.Schema) != string(schema) {
			t.Fatalf("unexpected response_format in native json_schema request: %s", payload)
		}
	})
	t.Run("explicit model overrides Pi default", func(t *testing.T) {
		request := ModelInvokeRequest{
			RuntimeType: "pi", Model: "localmodels-byok/fixture-alt", Mode: ModelInvokeText,
			ReasoningEffort: "low", Instructions: "Fixture instructions.", Input: "Fixture source.", Timeout: 15 * time.Second,
		}
		result := invoker.Invoke(t.Context(), request)
		if result.Outcome != ModelInvokeCompleted || result.Text != textReply || result.Model != "localmodels-byok/fixture-alt" {
			t.Fatalf("Pi explicit model invocation = %+v", result)
		}
		payload := <-payloads
		if !strings.Contains(payload, `"model":"fixture-alt"`) {
			t.Fatalf("unexpected request payload for explicit model: %s", payload)
		}
	})
	t.Run("non-managed external model is rejected without calling upstream", func(t *testing.T) {
		request := ModelInvokeRequest{
			RuntimeType: "pi", Model: "anthropic/claude-sonnet-4", Mode: ModelInvokeText,
			ReasoningEffort: "low", Instructions: "Fixture instructions.", Input: "Must not be sent.", Timeout: 15 * time.Second,
		}
		result := invoker.Invoke(t.Context(), request)
		if result.Outcome != ModelInvokeRuntimeUnavailable {
			t.Fatalf("Pi non-managed model invocation = %+v, want %q", result, ModelInvokeRuntimeUnavailable)
		}
		select {
		case <-payloads:
			t.Fatal("sent a prompt for a rejected external model")
		default:
		}
	})
	t.Run("file tools are not enabled", func(t *testing.T) {
		result := invoker.Invoke(t.Context(), ModelInvokeRequest{RuntimeType: "pi", Mode: ModelInvokeWorkspace, Input: "Must not be sent.", Timeout: 15 * time.Second})
		if result.Outcome != ModelInvokeUnsupported || !strings.Contains(result.Reason, "file tools") {
			t.Fatalf("Pi invocation = %+v", result)
		}
		select {
		case <-payloads:
			t.Fatal("sent a prompt for a workspace call")
		default:
		}
	})
}

type piCapturedMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type piCapturedChatRequest struct {
	Model          string              `json:"model"`
	Stream         bool                `json:"stream"`
	Messages       []piCapturedMessage `json:"messages"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name   string          `json:"name"`
			Strict bool            `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

func decodePiCapturedRequest(t *testing.T, payload string) piCapturedChatRequest {
	t.Helper()
	var parsed piCapturedChatRequest
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		t.Fatalf("decode Pi request payload: %v: %s", err, payload)
	}
	return parsed
}

func piCapturedMessageText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var plain string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return plain
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatalf("decode Pi message content %s: %v", raw, err)
	}
	var b strings.Builder
	for _, part := range parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

func TestClassifyPiModelInvokeFailureSanitizesAndDistinguishesCauses(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		failureCode string
		answerError string
		wantOutcome string
		wantReason  string
	}{
		{
			name:        "llama-server 65K context overflow",
			answerError: `POST http://127.0.0.1:18100/v1/chat/completions Bearer sk-secret: {"error":{"type":"exceed_context_size_error","message":"request (70000 tokens) exceeds the available context size (65536 tokens)"}}`,
			wantOutcome: ModelInvokeContextTooLong,
			wantReason:  "Model invocation prompt exceeds the model context window",
		},
		{
			name:        "llama-server top-level numeric code context overflow",
			answerError: `POST http://127.0.0.1:18100/v1/chat/completions: 400 {"type":"exceed_context_size_error","code":400,"message":"too long"}`,
			wantOutcome: ModelInvokeContextTooLong,
			wantReason:  "Model invocation prompt exceeds the model context window",
		},
		{
			name:        "llama-server top-level type-only context overflow",
			answerError: `POST http://127.0.0.1:18100/v1/chat/completions: {"type":"exceed_context_size_error"}`,
			wantOutcome: ModelInvokeContextTooLong,
			wantReason:  "Model invocation prompt exceeds the model context window",
		},
		{
			name:        "Pi stopReason=length context overflow failure code",
			failureCode: "context_too_long",
			answerError: "Pi assistant response truncated by token limit (stopReason=length) https://secret.example/v1",
			wantOutcome: ModelInvokeContextTooLong,
			wantReason:  "Model invocation prompt exceeds the model context window",
		},
		{
			name:        "Pi stopReason=length output cap without context overflow stays failed",
			failureCode: "",
			answerError: "Pi assistant response truncated by token limit (stopReason=length) https://secret.example/v1",
			wantOutcome: ModelInvokeFailed,
			wantReason:  "Pi background call did not complete",
		},
		{
			name:        "structured JSON model_not_found routes through shared native classification",
			failureCode: "model_unavailable",
			answerError: `POST https://secret.example/v1/chat/completions: {"error":{"code":"model_not_found","message":"model missing"}}`,
			wantOutcome: ModelInvokeRuntimeIncompatible,
			wantReason:  "Pi background model is not available",
		},
		{
			name:        "status-only 401 maps through diagnosticFailureCode",
			answerError: "401: unauthorized on https://secret.example/v1",
			wantOutcome: ModelInvokeAuthRequired,
			wantReason:  "Pi background authentication is required",
		},
		{
			name:        "status-only 401 no body maps through diagnosticFailureCode",
			answerError: "401 status code (no body)",
			wantOutcome: ModelInvokeAuthRequired,
			wantReason:  "Pi background authentication is required",
		},
		{
			name:        "status-only 503 maps through diagnosticFailureCode",
			answerError: "503: service unavailable on https://secret.example/v1",
			wantOutcome: ModelInvokeRuntimeUnavailable,
			wantReason:  "Pi background model service is unavailable",
		},
		{
			name:        "status-only 400 stays failed",
			answerError: "400: bad request on https://secret.example/v1",
			wantOutcome: ModelInvokeFailed,
			wantReason:  "Pi background call did not complete",
		},
		{
			name:        "local server POSIX ECONNREFUSED",
			answerError: "fetch failed: connect ECONNREFUSED 127.0.0.1:18100",
			wantOutcome: ModelInvokeRuntimeUnavailable,
			wantReason:  "Pi background model service is unavailable",
		},
		{
			name:        "structured JSON invalid_api_key",
			answerError: `POST https://secret.example/v1/chat/completions: {"error":{"code":"invalid_api_key","message":"bad key sk-secret"}}`,
			wantOutcome: ModelInvokeAuthRequired,
			wantReason:  "Pi background authentication is required",
		},
		{
			name:        "structured JSON model_not_loaded",
			answerError: `POST http://127.0.0.1:18100/v1/chat/completions: {"error":{"code":"model_not_loaded","message":"loading"}}`,
			wantOutcome: ModelInvokeRuntimeUnavailable,
			wantReason:  "Pi background model service is unavailable",
		},
		{
			name:        "typed unsupported effort sentinel",
			err:         fmt.Errorf("%w: %q", native.ErrPiUnsupportedEffort, "ultra"),
			wantOutcome: ModelInvokeFailed,
			wantReason:  "Pi background reasoning effort is unsupported",
		},
		{
			name:        "pi process launch failure",
			err:         errors.New("Pi could not be started: executable file not found"),
			wantOutcome: ModelInvokeRuntimeUnavailable,
			wantReason:  "Pi background runtime failed to start",
		},
		{
			name:        "structured JSON rate_limit_exceeded returns rate_limited",
			answerError: `POST https://secret.example/v1/chat/completions: {"error":{"code":"rate_limit_exceeded","message":"too many requests"}}`,
			wantOutcome: ModelInvokeRateLimited,
			wantReason:  "Pi background model request was rate limited",
		},
		{
			name:        "status-only 429 maps through diagnosticFailureCode to rate_limited",
			answerError: "429: too many requests on https://secret.example/v1",
			wantOutcome: ModelInvokeRateLimited,
			wantReason:  "Pi background model request was rate limited",
		},
		{
			name:        "structured failureCode rate_limited without raw JSON returns rate_limited",
			failureCode: "rate_limited",
			answerError: "upstream rejected request",
			wantOutcome: ModelInvokeRateLimited,
			wantReason:  "Pi background model request was rate limited",
		},
		{
			name:        "generic per-request model failure stays sanitized",
			answerError: "400 Bad Request: schema mismatch on https://secret.example/v1",
			wantOutcome: ModelInvokeFailed,
			wantReason:  "Pi background call did not complete",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPiModelInvokeFailure(tc.err, native.Outcome{Status: "failed", FailureCode: tc.failureCode, Error: tc.answerError})
			if got.Outcome != tc.wantOutcome || got.Reason != tc.wantReason {
				t.Fatalf("got = %+v; want outcome=%q reason=%q", got, tc.wantOutcome, tc.wantReason)
			}
			if strings.Contains(got.Reason, "127.0.0.1") || strings.Contains(got.Reason, "sk-secret") || strings.Contains(got.Reason, "secret.example") {
				t.Fatalf("reason leaked sensitive details: %q", got.Reason)
			}
		})
	}
}

func TestModelInvokerPiLengthTruncationClassification(t *testing.T) {
	fakeBin := buildAntigravityFakeBinary(t)
	home := t.TempDir()
	for _, tc := range []struct {
		name            string
		input           string
		contextWindow   string
		maxTokens       string
		wantOutcome     string
		wantFailureCode string
		wantPublicCode  string
	}{
		{
			name:            "low_usage_large_window_returns_failed",
			input:           "length-max-tokens",
			contextWindow:   "200000",
			wantOutcome:     ModelInvokeFailed,
			wantFailureCode: "",
			wantPublicCode:  "execution_failed",
		},
		{
			name:            "near_window_with_max_tokens_4096_returns_failed",
			input:           "length-near-window",
			contextWindow:   "16384",
			maxTokens:       "4096",
			wantOutcome:     ModelInvokeFailed,
			wantFailureCode: "",
			wantPublicCode:  "execution_failed",
		},
		{
			name:            "near_window_with_unknown_max_tokens_returns_failed",
			input:           "length-near-window",
			contextWindow:   "16384",
			wantOutcome:     ModelInvokeFailed,
			wantFailureCode: "",
			wantPublicCode:  "execution_failed",
		},
		{
			name:            "exact_window_hitting_max_tokens_4096_returns_failed",
			input:           "length-output-cap-at-window",
			contextWindow:   "16384",
			maxTokens:       "4096",
			wantOutcome:     ModelInvokeFailed,
			wantFailureCode: "",
			wantPublicCode:  "execution_failed",
		},
		{
			name:            "exact_window_below_max_tokens_8192_returns_context_too_long",
			input:           "length-window-below-max",
			contextWindow:   "16384",
			maxTokens:       "8192",
			wantOutcome:     ModelInvokeContextTooLong,
			wantFailureCode: "context_too_long",
			wantPublicCode:  "context_too_long",
		},
		{
			name:            "zero_output_near_full_window_returns_context_too_long",
			input:           "length-zero-output-overflow",
			contextWindow:   "16384",
			wantOutcome:     ModelInvokeContextTooLong,
			wantFailureCode: "context_too_long",
			wantPublicCode:  "context_too_long",
		},
		{
			name:            "usage_at_context_ceiling_returns_context_too_long",
			input:           "length-overflow",
			contextWindow:   "16384",
			wantOutcome:     ModelInvokeContextTooLong,
			wantFailureCode: "context_too_long",
			wantPublicCode:  "context_too_long",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"HOME":                   home,
				"PI_CODING_AGENT_DIR":    home,
				"NATIVE_PI_FAKE":         "invoke-clamp",
				"PI_FAKE_CONTEXT_WINDOW": tc.contextWindow,
			}
			if tc.maxTokens != "" {
				env["PI_FAKE_MAX_TOKENS"] = tc.maxTokens
			}
			outcome, _, err := native.InvokePiModel(t.Context(), native.Profile{
				Program: fakeBin,
				Env:     env,
			}, t.TempDir(), t.TempDir(), "", "", tc.input, "low")
			if err != nil || outcome.Status != "failed" || outcome.FailureCode != tc.wantFailureCode {
				t.Fatalf("InvokePiModel(%s) = %+v, err=%v, want failureCode=%q", tc.input, outcome, err, tc.wantFailureCode)
			}
			classified := ClassifyExecutionFailure("pi", "", outcome.Status, outcome.FailureCode, outcome.Diagnostics)
			if classified.Code != tc.wantPublicCode {
				t.Fatalf("ClassifyExecutionFailure(%s) = %+v, want code=%q", tc.input, classified, tc.wantPublicCode)
			}

			invoker := ModelInvoker{
				TempBase: t.TempDir(),
				Lookup: func(_ context.Context, runtimeType string) (ModelInvokeRuntime, bool, error) {
					return ModelInvokeRuntime{
						ExecutablePath: fakeBin,
						Environment:    env,
					}, runtimeType == "pi", nil
				},
			}
			got := invoker.Invoke(t.Context(), ModelInvokeRequest{
				RuntimeType:     "pi",
				Mode:            ModelInvokeText,
				ReasoningEffort: "low",
				Input:           tc.input,
				Timeout:         15 * time.Second,
			})
			if got.Outcome != tc.wantOutcome {
				t.Fatalf("Invoke(%s) = %+v, want outcome=%q", tc.input, got, tc.wantOutcome)
			}
			if tc.input == "length-overflow" {
				if got.Model != "localmodels/Spark-X2.6-4B-Q8_0" || got.Usage == nil || got.Usage.InputTokens != 16000 || got.Usage.OutputTokens != 400 {
					t.Fatalf("Invoke(%s) lost model/usage: %+v (usage=%+v)", tc.input, got, got.Usage)
				}
			}
		})
	}
}

func TestPiModelInvokeUsageSumsCacheAndReasoning(t *testing.T) {
	got := modelInvokeUsageFromMap(map[string]native.TokenCount{
		"local-fixture/model": {
			Input:      200,
			CacheRead:  800,
			CacheWrite: 150,
			Output:     90,
			Reasoning:  30,
		},
	})
	want := ModelInvokeUsage{
		InputTokens:           1150,
		CachedInputTokens:     800,
		CacheWriteInputTokens: 150,
		OutputTokens:          90,
		ReasoningTokens:       30,
	}
	if got == nil || *got != want {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}
