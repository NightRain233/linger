package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func newTestPiTurn(t *testing.T) *piTurn {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return newPiTurn(ctx, cancel, &piProcess{sessionID: "pi-test-session"}, false, releaseFence{}, nil)
}

func piDrainEmitted(turn *piTurn) []Event {
	var out []Event
	for {
		select {
		case event := <-turn.events:
			out = append(out, event)
		default:
			return out
		}
	}
}

func piAssistantUpdateFrame(t *testing.T, update map[string]any) piEventFrame {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":                  "message_update",
		"assistantMessageEvent": update,
	})
	if err != nil {
		t.Fatal(err)
	}
	var frame piEventFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

func piMessageEndFrame(t *testing.T, role string) piEventFrame {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":       role,
			"model":      "fixture/model",
			"stopReason": "stop",
			"content":    []any{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var frame piEventFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestPiEventsThinkingOrdersAndBoundaries(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("anthropic_order", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		if events := piDrainEmitted(turn); len(events) != 1 || events[0].Kind != EventReasoning || events[0].Body != "" || events[0].ObservedAt != now {
			t.Fatalf("thinking start = %+v", events)
		}
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Checking"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": " files"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Checking files"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_start", "id": "call-1", "toolName": "bash"}), now)

		events := piDrainEmitted(turn)
		if len(events) != 4 {
			t.Fatalf("events = %+v, want 4", events)
		}
		if events[0].Kind != EventReasoning || events[0].Body != "Checking" || events[0].Complete ||
			events[1].Kind != EventReasoning || events[1].Body != " files" || events[1].Complete ||
			events[2].Kind != EventReasoning || events[2].Body != "" || !events[2].Complete ||
			events[3].Kind != EventToolCallStart || events[3].ToolName != "bash" || events[3].ActivityKind != ActivityCommand || events[3].InvocationID != piInvocationID("call-1") {
			t.Fatalf("unexpected anthropic sequence: %+v", events)
		}
	})

	t.Run("openai_completions_late_thinking_end", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		if events := piDrainEmitted(turn); len(events) != 1 || events[0].Kind != EventReasoning || events[0].Body != "" || events[0].ObservedAt != now {
			t.Fatalf("thinking start = %+v", events)
		}
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Creating SVG"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_start", "id": "call-2", "toolName": "write"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_delta", "delta": "{}"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Creating SVG"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_end"}), now)

		events := piDrainEmitted(turn)
		if len(events) != 3 {
			t.Fatalf("events = %+v, want 3 (late thinking_end suppressed)", events)
		}
		if events[0].Kind != EventReasoning || events[0].Body != "Creating SVG" || events[0].Complete ||
			events[1].Kind != EventReasoning || events[1].Body != "" || !events[1].Complete ||
			events[2].Kind != EventToolCallStart || events[2].ToolName != "write" || events[2].ActivityKind != ActivityFileChange {
			t.Fatalf("unexpected openai completions sequence: %+v", events)
		}
	})

	t.Run("non_streaming_thinking_end_with_content", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Full single line"}), now)

		events := piDrainEmitted(turn)
		if len(events) != 1 || events[0].Kind != EventReasoning || events[0].Body != "Full single line" || !events[0].Complete {
			t.Fatalf("events = %+v, want single complete reasoning event with body", events)
		}
	})

	t.Run("two_consecutive_thinking_blocks", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Block one"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Block one"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Block two"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Block two"}), now)

		events := piDrainEmitted(turn)
		if len(events) != 6 ||
			!events[2].Complete || events[2].Body != "" ||
			events[4].Body != "Block two" ||
			!events[5].Complete || events[5].Body != "" {
			t.Fatalf("events = %+v, want two complete thinking blocks", events)
		}
	})

	t.Run("text_start_and_message_end_flush_once", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Before text"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "text_start"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_end", "content": "Before text"}), now)

		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_start"}), now)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "thinking_delta", "delta": "Before message end"}), now)
		turn.apply(piMessageEndFrame(t, "assistant"), now)

		events := piDrainEmitted(turn)
		var completeCount int
		for _, event := range events {
			if event.Kind == EventReasoning && event.Complete {
				completeCount++
			}
		}
		if completeCount != 2 {
			t.Fatalf("complete reasoning count = %d, events = %+v", completeCount, events)
		}
	})
}

func piAssistantEndFrame(t *testing.T, stopReason, errorMessage string, content []any, outputTokens int) piEventFrame {
	t.Helper()
	return piAssistantEndFrameWithUsage(t, stopReason, errorMessage, content, 100, outputTokens, 0, 0)
}

func piAssistantEndFrameWithUsage(t *testing.T, stopReason, errorMessage string, content []any, inputTokens, outputTokens, cacheRead, cacheWrite int) piEventFrame {
	t.Helper()
	if content == nil {
		content = []any{}
	}
	raw, err := json.Marshal(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":         "assistant",
			"model":        "fixture/model",
			"stopReason":   stopReason,
			"errorMessage": errorMessage,
			"content":      content,
			"usage": map[string]any{
				"input":      inputTokens,
				"output":     outputTokens,
				"cacheRead":  cacheRead,
				"cacheWrite": cacheWrite,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var frame piEventFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

func piCompactionEndFrame(t *testing.T, eventType string, result any, aborted, willRetry bool, reason, errorMessage string) piEventFrame {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":         eventType,
		"result":       result,
		"aborted":      aborted,
		"reason":       reason,
		"willRetry":    willRetry,
		"errorMessage": errorMessage,
	})
	if err != nil {
		t.Fatal(err)
	}
	var frame piEventFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}

func TestPiEventsCompactionAndFailureClassification(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("compaction_end_and_auto_compaction_end_increment_count", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piCompactionEndFrame(t, "compaction_end", map[string]any{"summary": "s1"}, false, false, "threshold", ""), now)
		turn.apply(piCompactionEndFrame(t, "auto_compaction_end", map[string]any{"summary": "s2"}, false, true, "overflow", ""), now)
		turn.apply(piCompactionEndFrame(t, "compaction_end", map[string]any{"summary": "ignored"}, true, false, "threshold", ""), now)
		turn.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "threshold", ""), now)
		if turn.compactions != 2 || turn.failure != "" || turn.failureCode != "" {
			t.Fatalf("compactions=%d failure=%q failureCode=%q", turn.compactions, turn.failure, turn.failureCode)
		}
	})

	t.Run("compaction_end_overflow_upgrades_generic_error_and_preserves_detail", func(t *testing.T) {
		turn := newTestPiTurn(t)
		anthropicErr := `400 {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`
		turn.apply(piAssistantEndFrame(t, "error", anthropicErr, nil, 0), now)
		if turn.failure != anthropicErr || turn.failureCode != "" {
			t.Fatalf("after message_end: failure=%q code=%q", turn.failure, turn.failureCode)
		}
		turn.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", "compaction summary failed"), now)
		if turn.failure != anthropicErr || turn.failureCode != "context_too_long" || turn.diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("after compaction_end: failure=%q code=%q diag=%+v", turn.failure, turn.failureCode, turn.diagnostics)
		}
	})

	t.Run("compaction_end_overflow_without_prior_failure_uses_event_error_or_fallback", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piCompactionEndFrame(t, "auto_compaction_end", nil, false, false, "overflow", "  compaction model failed  "), now)
		if turn.failure != "compaction model failed" || turn.failureCode != "context_too_long" || turn.diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("with errorMessage: failure=%q code=%q diag=%+v", turn.failure, turn.failureCode, turn.diagnostics)
		}

		turnFallback := newTestPiTurn(t)
		turnFallback.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", ""), now)
		if turnFallback.failure != "Pi context overflow compaction failed" || turnFallback.failureCode != "context_too_long" {
			t.Fatalf("fallback: failure=%q code=%q", turnFallback.failure, turnFallback.failureCode)
		}

		turnWillRetry := newTestPiTurn(t)
		turnWillRetry.apply(piCompactionEndFrame(t, "compaction_end", nil, false, true, "overflow", "ignored while retrying"), now)
		if turnWillRetry.failure != "" || turnWillRetry.failureCode != "" {
			t.Fatalf("willRetry=true unexpectedly failed: failure=%q code=%q", turnWillRetry.failure, turnWillRetry.failureCode)
		}
	})

	t.Run("compaction_end_overflow_preserves_clean_assistant_reply", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrame(t, "stop", "", []any{map[string]any{"type": "text", "text": "completed answer"}}, 12), now)
		turn.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", "compaction summary failed"), now)
		if turn.failure != "" || turn.failureCode != "" || !turn.diagnostics.empty() || turn.output != "completed answer" {
			t.Fatalf("clean reply overwritten by compaction_end: output=%q failure=%q code=%q diag=%+v", turn.output, turn.failure, turn.failureCode, turn.diagnostics)
		}

		// Even when post-turn compaction reports a structured overflow error, a
		// clean completed reply stays completed.
		turnStructured := newTestPiTurn(t)
		turnStructured.apply(piAssistantEndFrame(t, "stop", "", []any{map[string]any{"type": "text", "text": "completed answer"}}, 12), now)
		turnStructured.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", `{"error":{"code":"context_length_exceeded","message":"too long"}}`), now)
		if turnStructured.failure != "" || turnStructured.failureCode != "" || !turnStructured.diagnostics.empty() || turnStructured.output != "completed answer" {
			t.Fatalf("clean reply overwritten by structured compaction_end: output=%q failure=%q code=%q diag=%+v", turnStructured.output, turnStructured.failure, turnStructured.failureCode, turnStructured.diagnostics)
		}
	})

	t.Run("compaction_end_overflow_does_not_override_aborted_turn", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrame(t, "aborted", "Request was aborted", nil, 0), now)
		turn.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", "compaction failed"), now)
		if !turn.aborted || turn.failure != "Request was aborted" || turn.failureCode != "" || !turn.diagnostics.empty() {
			t.Fatalf("aborted turn overwritten by compaction_end: aborted=%v failure=%q code=%q diag=%+v", turn.aborted, turn.failure, turn.failureCode, turn.diagnostics)
		}
	})

	t.Run("compaction_end_overflow_keeps_non_overflow_length_truncation_unless_structured", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.contextWindow = 200000
		turn.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		if !turn.lengthTruncated || turn.failureCode != "" {
			t.Fatalf("before compaction_end: lengthTruncated=%v code=%q", turn.lengthTruncated, turn.failureCode)
		}
		// Unstructured compaction_end after output-cap length keeps statusFailed with empty failureCode.
		turn.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", "request exceeds context prose only"), now)
		if turn.failureCode != "" || !turn.diagnostics.empty() ||
			turn.failure != "Pi assistant response truncated by token limit (stopReason=length)" {
			t.Fatalf("after unstructured compaction_end: failure=%q code=%q diag=%+v", turn.failure, turn.failureCode, turn.diagnostics)
		}

		// Structured context_too_long inside compaction_end.errorMessage still promotes.
		turnStructured := newTestPiTurn(t)
		turnStructured.contextWindow = 200000
		turnStructured.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		turnStructured.apply(piCompactionEndFrame(t, "compaction_end", nil, false, false, "overflow", `400 {"type":"exceed_context_size_error"}`), now)
		if turnStructured.failureCode != "context_too_long" || turnStructured.diagnostics.Code != "contextWindowExceeded" ||
			turnStructured.failure != "Pi assistant response truncated by token limit (stopReason=length)" {
			t.Fatalf("after structured compaction_end: failure=%q code=%q diag=%+v", turnStructured.failure, turnStructured.failureCode, turnStructured.diagnostics)
		}
	})

	t.Run("message_end_stop_reason_error_classifies_structured_api_errors", func(t *testing.T) {
		cases := []struct {
			name     string
			errMsg   string
			wantCode string
			wantDiag string
		}{
			{
				name:     "llama string code",
				errMsg:   `400: {"type":"exceed_context_size_error","code":"400","message":"exceeds context"}`,
				wantCode: "context_too_long",
				wantDiag: "contextWindowExceeded",
			},
			{
				name:     "llama numeric code",
				errMsg:   `400: {"type":"exceed_context_size_error","code":400,"message":"exceeds context"}`,
				wantCode: "context_too_long",
				wantDiag: "contextWindowExceeded",
			},
			{
				name:     "llama type only",
				errMsg:   `{"type":"exceed_context_size_error"}`,
				wantCode: "context_too_long",
				wantDiag: "contextWindowExceeded",
			},
			{
				name:     "openai nested context_length_exceeded",
				errMsg:   `{"error":{"code":"context_length_exceeded","message":"too long"}}`,
				wantCode: "context_too_long",
				wantDiag: "contextWindowExceeded",
			},
			{
				name:     "authentication_required",
				errMsg:   `{"error":{"code":"invalid_api_key","message":"bad key"}}`,
				wantCode: "authentication_required",
			},
			{
				name:     "rate_limited",
				errMsg:   `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`,
				wantCode: "rate_limited",
			},
			{
				name:     "model_unavailable",
				errMsg:   `{"error":{"code":"model_not_found","message":"missing"}}`,
				wantCode: "model_unavailable",
			},
			{
				name:     "model_service_error",
				errMsg:   `{"error":{"type":"overloaded_error","message":"busy"}}`,
				wantCode: "model_service_error",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				turn := newTestPiTurn(t)
				turn.apply(piAssistantEndFrame(t, "error", tc.errMsg, nil, 0), now)
				if turn.failure != tc.errMsg || turn.failureCode != tc.wantCode || turn.diagnostics.Code != tc.wantDiag {
					t.Fatalf("got failure=%q code=%q diag=%+v, want code=%q diag=%q", turn.failure, turn.failureCode, turn.diagnostics, tc.wantCode, tc.wantDiag)
				}
			})
		}
	})

	t.Run("stop_reason_length_distinguishes_output_cap_from_context_overflow", func(t *testing.T) {
		// Unknown context window without structured overflow evidence fails without context_too_long.
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrame(t, "length", "", []any{map[string]any{"type": "thinking", "thinking": "partial"}}, 16), now)
		if !turn.lengthTruncated || turn.failureCode != "" || !turn.diagnostics.empty() ||
			turn.failure != "Pi assistant response truncated by token limit (stopReason=length)" {
			t.Fatalf("unknown window length turn = truncated=%v failure=%q code=%q diag=%+v", turn.lengthTruncated, turn.failure, turn.failureCode, turn.diagnostics)
		}

		// Clearing on next clean assistant message_end also resets lengthTruncated.
		turn.apply(piMessageEndFrame(t, "assistant"), now)
		if turn.lengthTruncated || turn.failure != "" || turn.failureCode != "" || !turn.diagnostics.empty() {
			t.Fatalf("did not clear failure state on clean assistant message_end: truncated=%v failure=%q code=%q diag=%+v", turn.lengthTruncated, turn.failure, turn.failureCode, turn.diagnostics)
		}

		// Large context window with low usage (max_tokens output cap) keeps failureCode empty.
		turnOutputCap := newTestPiTurn(t)
		turnOutputCap.contextWindow = 200000
		turnOutputCap.apply(piAssistantEndFrameWithUsage(t, "length", "max_tokens", nil, 1000, 4096, 0, 0), now)
		if !turnOutputCap.lengthTruncated || turnOutputCap.failureCode != "" || !turnOutputCap.diagnostics.empty() ||
			turnOutputCap.failure != "Pi assistant response truncated by token limit (stopReason=length): max_tokens" {
			t.Fatalf("output cap length turn = truncated=%v failure=%q code=%q diag=%+v", turnOutputCap.lengthTruncated, turnOutputCap.failure, turnOutputCap.failureCode, turnOutputCap.diagnostics)
		}

		// Context ceiling vs output-cap checks (using contextWindow and maxTokens).
		for _, tc := range []struct {
			name                          string
			contextWindow, maxTokens      int
			input, output, cacheR, cacheW int
			errMsg                        string
			wantCode, wantDiag            string
		}{
			{
				name:          "usage_exceeds_window",
				contextWindow: 16384,
				input:         16000,
				output:        400,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "near_window_with_output_cap_max_tokens_4096",
				contextWindow: 16384,
				maxTokens:     4096,
				input:         12200,
				output:        4096,
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "near_window_with_unknown_max_tokens",
				contextWindow: 16384,
				maxTokens:     0,
				input:         12200,
				output:        4096,
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "exact_window_hitting_max_tokens_output_cap",
				contextWindow: 16384,
				maxTokens:     4096,
				input:         12288,
				output:        4096,
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "exact_window_below_max_tokens_output_cap",
				contextWindow: 16384,
				maxTokens:     8192,
				input:         12000,
				output:        4384,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "exact_window_with_cache_tokens",
				contextWindow: 16384,
				maxTokens:     8192,
				input:         10000,
				output:        384,
				cacheR:        5000,
				cacheW:        1000,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "zero_output_near_full_window_is_overflow",
				contextWindow: 16384,
				input:         16300,
				output:        0,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "zero_output_below_99_percent_window_is_not_overflow",
				contextWindow: 16384,
				input:         16000,
				output:        0,
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "structured_overflow_error_with_unknown_window",
				contextWindow: 0,
				input:         10,
				output:        10,
				errMsg:        `{"error":{"code":"context_length_exceeded","message":"too long"}}`,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caseTurn := newTestPiTurn(t)
				caseTurn.contextWindow = tc.contextWindow
				caseTurn.maxTokens = tc.maxTokens
				caseTurn.apply(piAssistantEndFrameWithUsage(t, "length", tc.errMsg, nil, tc.input, tc.output, tc.cacheR, tc.cacheW), now)
				if !caseTurn.lengthTruncated || caseTurn.failureCode != tc.wantCode || caseTurn.diagnostics.Code != tc.wantDiag {
					t.Fatalf("truncated=%v code=%q diag=%+v, want code=%q diag=%q", caseTurn.lengthTruncated, caseTurn.failureCode, caseTurn.diagnostics, tc.wantCode, tc.wantDiag)
				}
			})
		}

		// Provider request telemetry detects context-clamped caps below modelMaxTokens
		// and resets per assistant message without leaking.
		turnClamped := newTestPiTurn(t)
		turnClamped.observeProviderRequest(`{"requestMaxTokens":1,"modelMaxTokens":8192,"contextWindow":16384}`)
		turnClamped.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 13000, 1, 0, 0), now)
		if !turnClamped.lengthTruncated || turnClamped.failureCode != "context_too_long" || turnClamped.diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("clamped length turn = truncated=%v code=%q diag=%+v", turnClamped.lengthTruncated, turnClamped.failureCode, turnClamped.diagnostics)
		}

		// After message_end consumed requestMaxTokens=1, a subsequent assistant length
		// stop without a new telemetry update must not inherit the stale clamped cap.
		turnClamped.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		if !turnClamped.lengthTruncated || turnClamped.failureCode != "" || !turnClamped.diagnostics.empty() {
			t.Fatalf("stale requestMaxTokens leaked to next assistant message: code=%q diag=%+v", turnClamped.failureCode, turnClamped.diagnostics)
		}

		turnUnclamped := newTestPiTurn(t)
		turnUnclamped.observeProviderRequest(`{"requestMaxTokens":4096,"modelMaxTokens":4096,"contextWindow":16384}`)
		turnUnclamped.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		if !turnUnclamped.lengthTruncated || turnUnclamped.failureCode != "" || !turnUnclamped.diagnostics.empty() {
			t.Fatalf("unclamped length turn = truncated=%v code=%q diag=%+v", turnUnclamped.lengthTruncated, turnUnclamped.failureCode, turnUnclamped.diagnostics)
		}

		warmupTurn := newTestPiTurn(t)
		warmupTurn.oneShot = true
		warmupTurn.prefillOnly = true
		warmupTurn.apply(piAssistantEndFrame(t, "length", "", nil, 0), now)
		if warmupTurn.lengthTruncated || warmupTurn.failure != "" || warmupTurn.failureCode != "" {
			t.Fatalf("prefillOnly warmup failed on stopReason=length: truncated=%v failure=%q code=%q", warmupTurn.lengthTruncated, warmupTurn.failure, warmupTurn.failureCode)
		}
	})

	t.Run("reset_for_continuation_clears_failure_state", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.contextWindow = 16384
		turn.observeProviderRequest(`{"requestMaxTokens":1,"modelMaxTokens":8192,"contextWindow":16384}`)
		turn.apply(piAssistantEndFrameWithUsage(t, "length", "max tokens", nil, 16000, 400, 0, 0), now)
		turn.observeProviderRequest(`{"requestMaxTokens":2}`)
		turn.resetForContinuation()
		if turn.lengthTruncated || turn.requestMaxTokens != 0 || turn.failure != "" || turn.failureCode != "" || !turn.diagnostics.empty() || turn.sawAssistant {
			t.Fatalf("resetForContinuation left stale state: %+v", turn.piTurnState)
		}
	})

	t.Run("unstructured_note_failure_clears_stale_context_too_long_state", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.contextWindow = 16384
		turn.apply(piAssistantEndFrameWithUsage(t, "length", "max tokens", nil, 16000, 400, 0, 0), now)
		if !turn.lengthTruncated || turn.failureCode != "context_too_long" || turn.diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("precondition before noteFailure: truncated=%v code=%q diag=%+v", turn.lengthTruncated, turn.failureCode, turn.diagnostics)
		}

		var retryEnd piEventFrame
		if err := json.Unmarshal([]byte(`{"type":"auto_retry_end","success":false,"finalError":"stream broken"}`), &retryEnd); err != nil {
			t.Fatal(err)
		}
		turn.apply(retryEnd, now)
		outcome := turn.outcomeFor(now, statusFailed, turn.failure)
		if turn.lengthTruncated || turn.failure != "stream broken" || turn.failureCode != "" || !turn.diagnostics.empty() ||
			outcome.FailureCode != "" || !outcome.Diagnostics.empty() {
			t.Fatalf("stale context_too_long leaked after auto_retry_end: state=%+v outcome=%+v", turn.piTurnState, outcome)
		}

		turnStream := newTestPiTurn(t)
		turnStream.contextWindow = 16384
		turnStream.apply(piAssistantEndFrameWithUsage(t, "length", "max tokens", nil, 16000, 400, 0, 0), now)
		turnStream.noteFailure("Pi event stream could not be read: EOF")
		streamOutcome := turnStream.outcomeFor(now, statusFailed, turnStream.failure)
		if turnStream.lengthTruncated || turnStream.failure != "Pi event stream could not be read: EOF" || turnStream.failureCode != "" ||
			!turnStream.diagnostics.empty() || streamOutcome.FailureCode != "" || !streamOutcome.Diagnostics.empty() {
			t.Fatalf("stale context_too_long leaked after noteFailure: state=%+v outcome=%+v", turnStream.piTurnState, streamOutcome)
		}
	})
}

func TestPiMessageDiagnosticsExtractionAndTurnPropagation(t *testing.T) {
	status := func(code int) *int { return &code }
	parseMessage := func(t *testing.T, payload map[string]any) piWireMessage {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var message piWireMessage
		if err := json.Unmarshal(raw, &message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	assertDiag := func(t *testing.T, got, want RuntimeFailureDiagnostics) {
		t.Helper()
		if got.Code != want.Code || got.Signal != want.Signal {
			t.Fatalf("diagnostics = %+v, want %+v", got, want)
		}
		if (got.StatusCode == nil) != (want.StatusCode == nil) || (got.StatusCode != nil && *got.StatusCode != *want.StatusCode) {
			t.Fatalf("diagnostics statusCode = %v, want %v (full=%+v)", got.StatusCode, want.StatusCode, got)
		}
		if (got.ExitCode == nil) != (want.ExitCode == nil) || (got.ExitCode != nil && *got.ExitCode != *want.ExitCode) {
			t.Fatalf("diagnostics exitCode = %v, want %v (full=%+v)", got.ExitCode, want.ExitCode, got)
		}
	}

	t.Run("extracts_structured_status_and_codes_ignoring_prose", func(t *testing.T) {
		cases := []struct {
			name    string
			payload map[string]any
			want    StructuredAPIError
			wantOK  bool
		}{
			{
				name: "http_429_from_details_status",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "provider_error",
							"error":   map[string]any{"code": "RESOURCE_EXHAUSTED", "message": "HTTP 401 unauthorized"},
							"details": map[string]any{"status": 429},
						},
					},
				},
				want:   StructuredAPIError{Code: "RESOURCE_EXHAUSTED", StatusCode: status(429)},
				wantOK: true,
			},
			{
				name: "http_503_from_httpStatusCode_and_details_code",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "provider_error",
							"details": map[string]any{"httpStatusCode": 503, "code": "UNAVAILABLE"},
						},
					},
				},
				want:   StructuredAPIError{Code: "UNAVAILABLE", StatusCode: status(503)},
				wantOK: true,
			},
			{
				name: "http_401_from_numeric_error_code_without_leaking_entry_type",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":  "unauthorized",
							"error": map[string]any{"code": 401},
						},
					},
				},
				want:   StructuredAPIError{StatusCode: status(401)},
				wantOK: true,
			},
			{
				name: "http_401_from_snake_http_status_code_without_leaking_entry_type",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "provider_error",
							"details": map[string]any{"http_status_code": 401},
						},
					},
				},
				want:   StructuredAPIError{StatusCode: status(401)},
				wantOK: true,
			},
			{
				name: "bedrock_response_failure_extracts_details_errorCode",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "bedrock_response_failure",
							"details": map[string]any{"status": 429, "errorCode": "ThrottlingException"},
						},
					},
				},
				want:   StructuredAPIError{Code: "ThrottlingException", StatusCode: status(429)},
				wantOK: true,
			},
			{
				name: "recovered_transport_fallback_is_ignored",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "provider_transport_failure",
							"error":   map[string]any{"code": "ECONNRESET"},
							"details": map[string]any{"fallbackTransport": "sse"},
						},
					},
				},
				wantOK: false,
			},
			{
				name: "transport_error_code_without_status",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":  "provider_transport_failure",
							"error": map[string]any{"code": "ECONNRESET"},
						},
					},
				},
				want:   StructuredAPIError{Code: "ECONNRESET"},
				wantOK: true,
			},
			{
				name: "transport_type_fallback_when_error_code_missing",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{"type": "provider_transport_failure"},
					},
				},
				want:   StructuredAPIError{Code: "provider_transport_failure"},
				wantOK: true,
			},
			{
				name: "non_error_diagnostics_are_ignored_and_do_not_leak_or_overwrite",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{"type": "pi_messages_rewrite", "details": map[string]any{"rewritten": true}},
						map[string]any{
							"type":    "provider_error",
							"error":   map[string]any{"code": "RESOURCE_EXHAUSTED"},
							"details": map[string]any{"status": 429},
						},
						map[string]any{"type": "anthropic_thread_fallback"},
						map[string]any{"type": "anthropic_strict_tools_fallback"},
						map[string]any{"type": "bedrock_strict_tools_fallback"},
					},
				},
				want:   StructuredAPIError{Code: "RESOURCE_EXHAUSTED", StatusCode: status(429)},
				wantOK: true,
			},
			{
				name: "only_non_error_diagnostics_produce_empty_diagnostics",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{"type": "pi_messages_rewrite"},
						map[string]any{"type": "anthropic_thread_fallback"},
						map[string]any{"type": "bedrock_strict_tools_fallback"},
					},
				},
				wantOK: false,
			},
			{
				name: "two_failure_entries_keep_last_coherent_entry_without_mixing",
				payload: map[string]any{
					"diagnostics": []any{
						map[string]any{
							"type":    "provider_error",
							"error":   map[string]any{"code": "UNAVAILABLE"},
							"details": map[string]any{"statusCode": 503},
						},
						map[string]any{
							"type":  "provider_transport_failure",
							"error": map[string]any{"code": "ECONNRESET"},
						},
					},
				},
				want:   StructuredAPIError{Code: "ECONNRESET"},
				wantOK: true,
			},
			{
				name: "ignores_malformed_and_prose_fields",
				payload: map[string]any{
					"errorMessage": "HTTP 429 RESOURCE_EXHAUSTED",
					"diagnostics": []any{
						map[string]any{
							"type":  "not a valid code",
							"error": map[string]any{"code": "too many requests", "message": "HTTP 503 UNAVAILABLE"},
							"details": map[string]any{
								"status":           "429",
								"statusCode":       429.5,
								"httpStatusCode":   200,
								"http_status_code": 600,
								"code":             "bad code with spaces",
							},
						},
					},
				},
				wantOK: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				msg := parseMessage(t, tc.payload)
				got, ok := piStructuredErrorFromDiagnostics(msg.Diagnostics)
				if ok != tc.wantOK || got.Code != tc.want.Code ||
					(got.StatusCode == nil) != (tc.want.StatusCode == nil) ||
					(got.StatusCode != nil && *got.StatusCode != *tc.want.StatusCode) {
					t.Fatalf("piStructuredErrorFromDiagnostics = (%+v, %v), want (%+v, %v)", got, ok, tc.want, tc.wantOK)
				}
			})
		}
	})

	t.Run("combines_error_message_and_diagnostics_through_unified_classifier", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		cases := []struct {
			name            string
			errorMessage    string
			diagnostics     []any
			wantFailureCode string
			wantDiag        RuntimeFailureDiagnostics
		}{
			{
				name:            "structured_error_message_with_empty_diagnostics",
				errorMessage:    `400 {"error":{"code":"context_length_exceeded"}}`,
				wantFailureCode: "context_too_long",
				wantDiag:        RuntimeFailureDiagnostics{Code: "contextWindowExceeded", StatusCode: status(400)},
			},
			{
				name:         "prose_error_message_with_fatal_transport_diagnostic",
				errorMessage: "Connection error.",
				diagnostics: []any{
					map[string]any{
						"type":  "provider_transport_failure",
						"error": map[string]any{"code": "ECONNRESET"},
					},
				},
				wantFailureCode: "network_error",
				wantDiag:        RuntimeFailureDiagnostics{Code: "ECONNRESET"},
			},
			{
				name:         "error_message_wins_over_recovered_transport_fallback",
				errorMessage: `401 {"error":{"code":"invalid_api_key"}}`,
				diagnostics: []any{
					map[string]any{
						"type":    "provider_transport_failure",
						"error":   map[string]any{"code": "ECONNRESET"},
						"details": map[string]any{"fallbackTransport": "sse"},
					},
				},
				wantFailureCode: "authentication_required",
				wantDiag:        RuntimeFailureDiagnostics{StatusCode: status(401)},
			},
			{
				name:         "bedrock_throttling_preserves_http_429",
				errorMessage: "ThrottlingException",
				diagnostics: []any{
					map[string]any{
						"type":    "bedrock_response_failure",
						"details": map[string]any{"status": 429, "errorCode": "ThrottlingException"},
					},
				},
				wantFailureCode: "",
				wantDiag:        RuntimeFailureDiagnostics{StatusCode: status(429)},
			},
			{
				name:         "error_message_classification_fills_missing_status_from_diagnostics",
				errorMessage: `{"error":{"code":"invalid_api_key"}}`,
				diagnostics: []any{
					map[string]any{
						"type":    "provider_error",
						"details": map[string]any{"status": 401},
					},
				},
				wantFailureCode: "authentication_required",
				wantDiag:        RuntimeFailureDiagnostics{StatusCode: status(401)},
			},
			{
				name:         "http_status_from_error_message_prevents_network_error_on_transport_diagnostic",
				errorMessage: "503: upstream busy",
				diagnostics: []any{
					map[string]any{
						"type":  "provider_transport_failure",
						"error": map[string]any{"code": "ECONNRESET"},
					},
				},
				wantFailureCode: "",
				wantDiag:        RuntimeFailureDiagnostics{StatusCode: status(503)},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				turn := newTestPiTurn(t)
				msg := parseMessage(t, map[string]any{
					"role":         "assistant",
					"model":        "fixture/model",
					"stopReason":   "error",
					"errorMessage": tc.errorMessage,
					"diagnostics":  tc.diagnostics,
				})
				turn.applyMessageEnd(msg, now)
				if turn.failureCode != tc.wantFailureCode {
					t.Fatalf("failureCode = %q, want %q (diag=%+v)", turn.failureCode, tc.wantFailureCode, turn.diagnostics)
				}
				assertDiag(t, turn.diagnostics, tc.wantDiag)
			})
		}
	})

	t.Run("turn_stores_resets_and_copies_only_on_failure", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		turn := newTestPiTurn(t)

		errMsg := parseMessage(t, map[string]any{
			"role":         "assistant",
			"model":        "fixture/model",
			"stopReason":   "error",
			"errorMessage": "rate limit hit",
			"diagnostics": []any{
				map[string]any{
					"type":    "provider_error",
					"error":   map[string]any{"code": "RESOURCE_EXHAUSTED"},
					"details": map[string]any{"status": 429},
				},
			},
		})
		turn.applyMessageEnd(errMsg, now)

		failedOutcome := turn.outcomeFor(now, statusFailed, "rate limit hit")
		if failedOutcome.FailureCode != "rate_limited" {
			t.Fatalf("failureCode = %q, want rate_limited", failedOutcome.FailureCode)
		}
		assertDiag(t, failedOutcome.Diagnostics, RuntimeFailureDiagnostics{StatusCode: status(429)})

		// Non-failed outcomes must never carry failure code or diagnostics.
		completed := turn.outcomeFor(now, statusCompleted, "")
		if completed.FailureCode != "" {
			t.Fatalf("completed failureCode = %q, want empty", completed.FailureCode)
		}
		assertDiag(t, completed.Diagnostics, RuntimeFailureDiagnostics{})

		aborted := turn.outcomeFor(now, statusAborted, "aborted")
		if aborted.FailureCode != "" {
			t.Fatalf("aborted failureCode = %q, want empty", aborted.FailureCode)
		}
		assertDiag(t, aborted.Diagnostics, RuntimeFailureDiagnostics{})

		// Continuation reset clears stored failure state.
		turn.resetForContinuation()
		afterReset := turn.outcomeFor(now, statusFailed, "later")
		if afterReset.FailureCode != "" {
			t.Fatalf("after reset failureCode = %q, want empty", afterReset.FailureCode)
		}
		assertDiag(t, afterReset.Diagnostics, RuntimeFailureDiagnostics{})

		// A later successful assistant message resets prior error diagnostics.
		turn.applyMessageEnd(errMsg, now)
		okMsg := parseMessage(t, map[string]any{
			"role":       "assistant",
			"model":      "fixture/model",
			"stopReason": "stop",
		})
		turn.applyMessageEnd(okMsg, now)
		afterOK := turn.outcomeFor(now, statusFailed, "later")
		if afterOK.FailureCode != "" {
			t.Fatalf("after ok failureCode = %q, want empty", afterOK.FailureCode)
		}
		assertDiag(t, afterOK.Diagnostics, RuntimeFailureDiagnostics{})
	})
}

func TestPiCompactionFailureStatusHandoff(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("answerDialog_dispatches_compaction_failure_status_for_threshold_abort", func(t *testing.T) {
		proc := &piProcess{sessionID: "pi-compact-guard-session"}
		turn := newTestPiTurn(t)
		turn.proc = proc
		if err := proc.bind(turn); err != nil {
			t.Fatal(err)
		}
		defer proc.unbind(turn)

		frame, err := json.Marshal(map[string]any{
			"type":       "extension_ui_request",
			"id":         "status-compact-1",
			"method":     "setStatus",
			"statusKey":  piCompactionFailureStatusKey,
			"statusText": `{"code":"context_too_long","status":"unexecutable","reason":"threshold","abortRequested":true,"detail":"Compaction input (70000 estimated tokens) cannot fit within context window (65536)"}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		proc.answerDialog(frame)

		turn.apply(piAssistantEndFrame(t, "aborted", "Request was aborted", nil, 0), now)
		if !turn.aborted {
			t.Fatalf("turn.aborted = false after aborted message_end; want true for cancellation grace")
		}
		turn.markSettled(true)

		status, failure := turn.settledStatus(false)
		if status != statusFailed || failure != "Compaction input (70000 estimated tokens) cannot fit within context window (65536)" {
			t.Fatalf("settledStatus(false) = (%q, %q), want statusFailed with compaction detail", status, failure)
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "context_too_long" || outcome.Diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want context_too_long / contextWindowExceeded", outcome.FailureCode, outcome.Diagnostics)
		}
	})

	t.Run("caller_cancellation_still_wins_over_compaction_failure", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"threshold","abortRequested":true,"detail":"Compaction input too large"}`)
		turn.apply(piAssistantEndFrame(t, "aborted", "", nil, 0), now)
		turn.markSettled(true)

		status, failure := turn.settledStatus(true)
		if status != piStatusCancelled || failure != "operation cancelled" {
			t.Fatalf("settledStatus(true) = (%q, %q), want piStatusCancelled", status, failure)
		}
	})

	t.Run("post_run_overflow_guarded_compaction_upgrades_preceding_error", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrame(t, "error", `400 {"type":"invalid_request_error","message":"request exceeds context"}`, nil, 0), now)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"overflow","abortRequested":false,"detail":"Compaction input too large"}`)

		var compactEnd piEventFrame
		if err := json.Unmarshal([]byte(`{"type":"compaction_end","reason":"overflow","aborted":true,"willRetry":false}`), &compactEnd); err != nil {
			t.Fatal(err)
		}
		turn.apply(compactEnd, now)
		turn.markSettled(false)

		status, failure := turn.settledStatus(false)
		if status != statusFailed {
			t.Fatalf("settledStatus(false) = %q (%q), want statusFailed", status, failure)
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "context_too_long" || outcome.Diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want context_too_long / contextWindowExceeded", outcome.FailureCode, outcome.Diagnostics)
		}
		if outcome.Diagnostics.StatusCode == nil || *outcome.Diagnostics.StatusCode != 400 {
			t.Fatalf("statusCode = %v, want preserved 400", outcome.Diagnostics.StatusCode)
		}
	})

	t.Run("clean_completed_reply_ignores_post_run_compaction_failure", func(t *testing.T) {
		sessionDir := t.TempDir()
		contextDir := t.TempDir()
		header, err := json.Marshal(map[string]string{
			"type": "session",
			"id":   "pi-test-session",
			"cwd":  contextDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		sessionPath := filepath.Join(sessionDir, "2026-12-01T00-00-00-000Z_pi-test-session.jsonl")
		if err := os.WriteFile(sessionPath, append(header, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		turn := newTestPiTurn(t)
		turn.proc = &piProcess{
			sessionID:  "pi-test-session",
			sessionDir: sessionDir,
			contextDir: contextDir,
		}
		turn.apply(piEventFrame{Type: "agent_start"}, now)
		turn.apply(piAssistantEndFrame(t, "stop", "", []any{map[string]any{"type": "text", "text": "completed answer"}}, 12), now)
		turn.apply(piEventFrame{Type: "agent_end"}, now)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"overflow","detail":"Compaction input too large"}`)
		turn.markSettled(false)

		status, failure := turn.settledStatus(false)
		if status != statusCompleted || failure != "" {
			t.Fatalf("settledStatus(false) = (%q, %q), want statusCompleted", status, failure)
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "" || !outcome.Diagnostics.empty() {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want empty", outcome.FailureCode, outcome.Diagnostics)
		}
	})

	t.Run("mid_run_threshold_compaction_failure_fails_turn_after_tool_turn", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piEventFrame{Type: "agent_start"}, now)
		turn.apply(piAssistantEndFrame(t, "toolUse", "", []any{map[string]any{"type": "toolCall", "id": "call-1", "name": "bash"}}, 10), now)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"threshold","abortRequested":true,"detail":"Mid-run compaction input too large"}`)
		turn.apply(piAssistantEndFrame(t, "aborted", "Request was aborted", nil, 0), now)
		turn.apply(piEventFrame{Type: "agent_end"}, now)
		turn.markSettled(true)

		status, failure := turn.settledStatus(false)
		if status != statusFailed || failure != "Mid-run compaction input too large" {
			t.Fatalf("settledStatus(false) = (%q, %q), want statusFailed with compaction detail", status, failure)
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "context_too_long" || outcome.Diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want context_too_long / contextWindowExceeded", outcome.FailureCode, outcome.Diagnostics)
		}
	})

	t.Run("non_overflow_length_truncation_only_promotes_unexecutable_compaction", func(t *testing.T) {
		turnFailed := newTestPiTurn(t)
		turnFailed.contextWindow = 200000
		turnFailed.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		turnFailed.observeCompactionFailure(`{"code":"context_too_long","status":"failed","reason":"overflow","detail":"503 Service Unavailable"}`)
		turnFailed.markSettled(false)

		status, failure := turnFailed.settledStatus(false)
		wantFailure := "Pi assistant response truncated by token limit (stopReason=length)"
		if status != statusFailed || failure != wantFailure {
			t.Fatalf("transient failure settledStatus = (%q, %q), want (%q, %q)", status, failure, statusFailed, wantFailure)
		}
		outcomeFailed := turnFailed.outcomeFor(now, status, failure)
		if outcomeFailed.FailureCode != "" || !outcomeFailed.Diagnostics.empty() {
			t.Fatalf("transient failure outcome = FailureCode=%q Diagnostics=%+v, want empty", outcomeFailed.FailureCode, outcomeFailed.Diagnostics)
		}

		turnUnexec := newTestPiTurn(t)
		turnUnexec.contextWindow = 200000
		turnUnexec.apply(piAssistantEndFrameWithUsage(t, "length", "", nil, 1000, 4096, 0, 0), now)
		turnUnexec.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"overflow","detail":"Compaction input too large"}`)
		turnUnexec.markSettled(false)

		statusUnexec, failureUnexec := turnUnexec.settledStatus(false)
		if statusUnexec != statusFailed || failureUnexec != wantFailure {
			t.Fatalf("unexecutable settledStatus = (%q, %q), want (%q, %q)", statusUnexec, failureUnexec, statusFailed, wantFailure)
		}
		outcomeUnexec := turnUnexec.outcomeFor(now, statusUnexec, failureUnexec)
		if outcomeUnexec.FailureCode != "context_too_long" || outcomeUnexec.Diagnostics.Code != "contextWindowExceeded" {
			t.Fatalf("unexecutable outcome = FailureCode=%q Diagnostics=%+v, want context_too_long / contextWindowExceeded", outcomeUnexec.FailureCode, outcomeUnexec.Diagnostics)
		}
	})

	t.Run("aborted_turn_ignores_compaction_failure", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrame(t, "aborted", "Request was aborted", nil, 0), now)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"overflow","abortRequested":false,"detail":"Compaction input too large"}`)
		turn.markSettled(true)

		status, failure := turn.settledStatus(false)
		if status != statusAborted || failure != "Request was aborted" {
			t.Fatalf("settledStatus(false) = (%q, %q), want (statusAborted, %q)", status, failure, "Request was aborted")
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "" || !outcome.Diagnostics.empty() {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want empty", outcome.FailureCode, outcome.Diagnostics)
		}
	})

	t.Run("overflow_without_abort_requested_does_not_override_independent_abort", func(t *testing.T) {
		turn := newTestPiTurn(t)
		turn.observeCompactionFailure(`{"code":"context_too_long","status":"unexecutable","reason":"overflow","abortRequested":false,"detail":"Prior compaction input too large"}`)
		turn.apply(piAssistantEndFrame(t, "aborted", "Request was aborted", nil, 0), now)
		turn.markSettled(true)

		status, failure := turn.settledStatus(false)
		if status != statusAborted || failure != "Request was aborted" {
			t.Fatalf("settledStatus(false) = (%q, %q), want (statusAborted, %q)", status, failure, "Request was aborted")
		}
		outcome := turn.outcomeFor(now, status, failure)
		if outcome.FailureCode != "" || !outcome.Diagnostics.empty() {
			t.Fatalf("outcome = FailureCode=%q Diagnostics=%+v, want empty", outcome.FailureCode, outcome.Diagnostics)
		}
	})
}

func TestPiTurnCapturesAndClampsReasoningTokens(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	turn := newTestPiTurn(t)

	for _, usage := range []map[string]any{
		{"input": 100, "output": 50, "cacheRead": 20, "cacheWrite": 10, "reasoning": 18},
		// Reasoning above Output clamps to Output; negative clamps to 0.
		{"input": 40, "output": 30, "cacheRead": 0, "cacheWrite": 0, "reasoning": 99},
		{"input": 10, "output": 10, "cacheRead": 0, "cacheWrite": 0, "reasoning": -5},
	} {
		raw, err := json.Marshal(map[string]any{
			"role":       "assistant",
			"model":      "openai/gpt-5",
			"stopReason": "stop",
			"usage":      usage,
		})
		if err != nil {
			t.Fatal(err)
		}
		var msg piWireMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		turn.applyMessageEnd(msg, now)
	}

	outcome := turn.outcomeFor(now, statusCompleted, "")
	wantTotal := TokenCount{Input: 150, Output: 90, CacheRead: 20, CacheWrite: 10, Reasoning: 48}
	if outcome.Usage["openai/gpt-5"] != wantTotal {
		t.Fatalf("total usage = %+v, want %+v", outcome.Usage["openai/gpt-5"], wantTotal)
	}
	wantLast := TokenCount{Input: 10, Output: 10, Reasoning: 0}
	if outcome.LastUsage["openai/gpt-5"] != wantLast {
		t.Fatalf("last usage = %+v, want %+v", outcome.LastUsage["openai/gpt-5"], wantLast)
	}
}

func TestPiTurnQualifiesModelKeysConsistently(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		wantKey  string
	}{
		{name: "separate provider and id", provider: "openai", model: "gpt-5", wantKey: "openai/gpt-5"},
		{name: "already prefixed avoids double prefix", provider: "openai", model: "openai/gpt-5", wantKey: "openai/gpt-5"},
		{name: "nested slash preserves router prefix", provider: "openrouter", model: "anthropic/claude-sonnet", wantKey: "openrouter/anthropic/claude-sonnet"},
		{name: "missing provider avoids bare slash", provider: "", model: "gpt-5", wantKey: "gpt-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := newTestPiTurn(t)
			raw, err := json.Marshal(map[string]any{
				"role":       "assistant",
				"provider":   tc.provider,
				"model":      tc.model,
				"stopReason": "stop",
				"usage":      map[string]any{"input": 10, "output": 5, "cacheRead": 2, "cacheWrite": 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			var msg piWireMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatal(err)
			}
			turn.applyMessageEnd(msg, now)
			outcome := turn.outcomeFor(now, statusCompleted, "")
			want := TokenCount{Input: 10, Output: 5, CacheRead: 2, CacheWrite: 1}
			if outcome.Usage[tc.wantKey] != want || outcome.LastUsage[tc.wantKey] != want {
				t.Fatalf("usage=%+v last=%+v, want key %q", outcome.Usage, outcome.LastUsage, tc.wantKey)
			}
		})
	}
}

func TestPiEventsFailedMessageClearsOutputAndSuppressesBufferedTail(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name       string
		stopReason string
		errMsg     string
	}{
		{name: "error", stopReason: "error", errMsg: "Incomplete response returned, reason: max_output_tokens"},
		{name: "aborted", stopReason: "aborted", errMsg: "Request was aborted"},
		{name: "length", stopReason: "length", errMsg: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := newTestPiTurn(t)
			turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "text_delta", "delta": "<|message_model"}), now)
			turn.apply(piAssistantEndFrame(t, tc.stopReason, tc.errMsg, []any{
				map[string]any{"type": "text", "text": "truncated partial output"},
			}, 16384), now)

			if turn.output != "" {
				t.Fatalf("output = %q, want empty on failed stopReason %q", turn.output, tc.stopReason)
			}
			if turn.failure == "" {
				t.Fatalf("failure is empty for stopReason %q", tc.stopReason)
			}
			if turn.usage["fixture/model"].Output != 16384 {
				t.Fatalf("usage = %+v, want output 16384", turn.usage)
			}
			for _, event := range piDrainEmitted(turn) {
				if event.Kind == EventText {
					t.Fatalf("unexpected buffered text emitted on failed message_end: %+v", event)
				}
			}
		})
	}
}

func TestPiEventsToolSearchIsQuietActivity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	turn := newTestPiTurn(t)
	turn.apply(piEventFrame{
		Type:       "tool_execution_start",
		ToolCallID: "search-1",
		ToolName:   "tool_search",
		Args:       json.RawMessage(`{"query":"browser"}`),
	}, now)
	turn.apply(piEventFrame{
		Type:       "tool_execution_end",
		ToolCallID: "search-1",
		ToolName:   "tool_search",
		Result:     json.RawMessage(`{"content":[{"type":"text","text":"Loaded mcp__browser__navigate"}],"details":{"loaded":["mcp__browser__navigate"]}}`),
	}, now)
	events := piDrainEmitted(turn)
	if len(events) != 2 || events[0].Kind != EventToolCall || events[0].ActivityKind != ActivityNone {
		t.Fatalf("tool_search events = %+v, want quiet call and result", events)
	}
	if !turn.deferredToolsLoaded {
		t.Fatal("tool_search completion must keep setting deferredToolsLoaded")
	}
}

func TestPiEventsPermissionDenialNormalizesToolOutputToDeclined(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	turn := newTestPiTurn(t)
	turn.apply(piEventFrame{Type: "tool_execution_start", ToolCallID: "call-denied-legacy", ToolName: "bash"}, now)
	turn.recordDeniedCall("", "bash")
	turn.recordDeniedCall("call-denied-id", "bash")
	piDrainEmitted(turn)

	turn.apply(piEventFrame{
		Type:       "tool_execution_end",
		ToolCallID: "call-denied-id",
		ToolName:   "bash",
		IsError:    true,
		Result:     json.RawMessage(`{"content":[{"type":"text","text":"not approved by reviewer"}]}`),
	}, now)
	turn.apply(piEventFrame{
		Type:       "tool_execution_end",
		ToolCallID: "call-denied-legacy",
		ToolName:   "bash",
		IsError:    true,
		Result:     json.RawMessage(`{"content":[{"type":"text","text":"blocked by policy"}]}`),
	}, now)
	turn.apply(piEventFrame{
		Type:       "tool_execution_end",
		ToolCallID: "call-real-error",
		ToolName:   "bash",
		IsError:    true,
		Result:     json.RawMessage(`{"content":[{"type":"text","text":"exit status 1"}]}`),
	}, now)

	events := piDrainEmitted(turn)
	if len(events) != 3 {
		t.Fatalf("events = %+v, want 3", events)
	}
	if events[0].Status != "declined" || events[1].Status != "declined" || events[2].Status != "failed" {
		t.Fatalf("statuses = [%q, %q, %q], want [declined, declined, failed]", events[0].Status, events[1].Status, events[2].Status)
	}
}

func TestPiPromptDispositionWatchdog(t *testing.T) {
	// The process-wide timing worker must outlive each simulated clock.
	FlushTimings()
	const startup, ceiling = 3 * time.Second, 30 * time.Second
	for _, tc := range []struct {
		name, start, end string
		wait             time.Duration
		want             error
	}{
		{"slow healthy compaction", "compaction_start", "compaction_end", 4 * startup, nil},
		{"steady compaction", "auto_compaction_start", "auto_compaction_end", 2 * startup, nil},
		{"no acknowledgement", "", "", startup, context.DeadlineExceeded},
		{"compaction ceiling", "auto_compaction_start", "", ceiling, context.DeadlineExceeded},
		{"no acknowledgement after compaction", "compaction_start", "compaction_end", 2 * startup, context.DeadlineExceeded},
		{"cancel while compacting", "compaction_start", "", 2 * startup, context.Canceled},
		{"exit while compacting", "compaction_start", "", 2 * startup, errPiRPCClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				turn := newTestPiTurn(t)
				proc := turn.proc
				stdin, err := os.CreateTemp(t.TempDir(), "prompt")
				if err != nil {
					t.Fatal(err)
				}
				defer stdin.Close()
				proc.stdin, proc.closed, proc.pending = stdin, make(chan struct{}), make(map[string]chan piReply)
				result := make(chan error, 1)
				go func() { result <- turn.sendPromptWithBudgets("once", startup, ceiling) }()
				synctest.Wait()
				checkPending := func() {
					t.Helper()
					select {
					case err := <-result:
						t.Fatalf("watchdog ended early: %v", err)
					default:
					}
				}
				checkPending()
				if tc.start != "" {
					turn.apply(piEventFrame{Type: tc.start}, time.Now())
				}
				time.Sleep(tc.wait - time.Millisecond)
				synctest.Wait()
				checkPending()
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if tc.end != "" {
					checkPending()
					turn.apply(piEventFrame{Type: tc.end}, time.Now())
					time.Sleep(startup - time.Millisecond)
					synctest.Wait()
					checkPending()
				}
				written, err := os.ReadFile(stdin.Name())
				if err != nil {
					t.Fatal(err)
				}
				var prompt struct{ ID, Type, Message string }
				if err := json.Unmarshal(written, &prompt); err != nil || prompt.Type != "prompt" || prompt.Message != "once" || prompt.ID == "" {
					t.Fatalf("expected one prompt write: %q, %v", written, err)
				}
				switch {
				case tc.want == nil:
					proc.route([]byte(`{"type":"response","command":"prompt","success":true,"id":"` + prompt.ID + `","data":{"disposition":"started"}}`))
				case errors.Is(tc.want, context.Canceled):
					checkPending()
					turn.cancel()
				case errors.Is(tc.want, errPiRPCClosed):
					checkPending()
					close(proc.closed)
				case errors.Is(tc.want, context.DeadlineExceeded):
					if tc.end != "" {
						time.Sleep(time.Millisecond)
					}
				}
				synctest.Wait()
				select {
				case err := <-result:
					if !errors.Is(err, tc.want) {
						t.Fatalf("prompt error = %v, want %v", err, tc.want)
					}
				default:
					t.Fatal("prompt waiter missed its deadline or reply")
				}
				written, err = os.ReadFile(stdin.Name())
				if err != nil || strings.Count(string(written), "\n") != 1 {
					t.Fatal("the prompt was resubmitted")
				}
			})
		})
	}
}

func TestPiToolCompositionAndExecution(t *testing.T) {
	turn := newTestPiTurn(t)
	now := time.Now()
	start := func() {
		turn.apply(piEventFrame{Type: "message_start", Message: json.RawMessage(`{"role":"assistant"}`)}, now)
	}
	update := func(v map[string]any) { turn.apply(piAssistantUpdateFrame(t, v), now) }
	start()
	update(map[string]any{"type": "toolcall_start", "contentIndex": 0})
	update(map[string]any{"type": "toolcall_start", "contentIndex": 1, "partial": map[string]any{"content": []any{map[string]string{}, map[string]string{"type": "toolCall", "name": "read", "id": "r"}}}})
	update(map[string]any{"type": "toolcall_delta", "contentIndex": 0, "delta": `{"id":"invalid","name":"read"}`})
	update(map[string]any{"type": "toolcall_delta", "contentIndex": 0, "toolName": "bash", "id": "early-b"})
	update(map[string]any{"type": "toolcall_delta", "contentIndex": 0, "toolName": "bash"})
	update(map[string]any{"type": "toolcall_end", "contentIndex": 0, "toolCall": map[string]string{"id": "b", "name": "bash"}})
	events := piDrainEmitted(turn)
	if len(events) != 4 {
		t.Fatal(events)
	}
	first, second := events[0].CompositionKey, events[1].CompositionKey
	if first == "" || first == second || events[0].InvocationID != "" || events[1].ToolName != "read" || events[2].ToolName != "bash" || events[3].CompositionKey != first || events[3].InvocationID != piInvocationID("b") {
		t.Fatal(events)
	}
	turn.apply(piEventFrame{Type: "message_end", Message: json.RawMessage(`{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","name":"bash","id":"b"},{"type":"toolCall","name":"read","id":"r"}]}`)}, now)
	if got := piDrainEmitted(turn); len(got) != 1 || got[0].Kind != EventModelResponse {
		t.Fatal(got)
	}
	for _, id := range []string{"r", "nested", "early-b"} {
		turn.apply(piEventFrame{Type: "tool_execution_start", ToolCallID: id, ToolName: "bash"}, now)
	}
	events = piDrainEmitted(turn)
	if len(events) != 3 || events[0].CompositionKey != second || events[1].CompositionKey != "" || events[2].CompositionKey != first {
		t.Fatal(events)
	}
	start()
	update(map[string]any{"type": "toolcall_start", "contentIndex": 0})
	events = piDrainEmitted(turn)
	if len(events) != 1 || events[0].CompositionKey == first {
		t.Fatal(events)
	}
	turn.apply(piEventFrame{Type: "message_end", Message: json.RawMessage(`{"role":"assistant","stopReason":"length"}`)}, now)
	turn.apply(piEventFrame{Type: "tool_execution_start", ToolCallID: "truncated", ToolName: "read"}, now)
	turn.apply(piEventFrame{Type: "tool_execution_end", ToolCallID: "truncated", ToolName: "read", IsError: true}, now)
	events = piDrainEmitted(turn)
	if len(events) != 4 || events[0].Kind != EventToolCallAbandoned || events[0].Status != "failed" || events[2].Kind != EventToolCall || events[3].Status != "failed" {
		t.Fatal(events)
	}
}

func TestPiMessageEndBindsUniqueAnonymousComposition(t *testing.T) {
	now := time.Now()
	end := piEventFrame{Type: "message_end", Message: json.RawMessage(`{"role":"assistant","stopReason":"toolUse","content":[{"type":"text"},{"type":"toolCall","name":"read","id":"r"}]}`)}
	for _, tc := range []struct {
		name       string
		startNames []string
		wantBound  bool
	}{
		{"anonymous", []string{""}, true},
		{"name mismatch", []string{"bash"}, false},
		{"ambiguous", []string{"", "read"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := newTestPiTurn(t)
			for _, name := range tc.startNames {
				turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_start", "toolName": name}), now)
			}
			starts := piDrainEmitted(turn)
			if len(starts) != len(tc.startNames) {
				t.Fatal(starts)
			}
			turn.apply(end, now)
			events := piDrainEmitted(turn)
			if len(events) != len(starts)+1 || events[len(starts)].Kind != EventModelResponse {
				t.Fatal(events)
			}
			wantKey := ""
			for i, start := range starts {
				if start.Kind != EventToolCallStart || start.CompositionKey == "" || events[i].CompositionKey != start.CompositionKey {
					t.Fatal(start, events[i])
				}
				if tc.wantBound {
					wantKey = start.CompositionKey
					if events[i].Kind != EventToolCallStart || events[i].InvocationID != piInvocationID("r") || len(turn.compositions) != 1 || turn.compositions[0].index == nil || *turn.compositions[0].index != 1 {
						t.Fatal(events[i], turn.compositions)
					}
				} else if events[i].Kind != EventToolCallAbandoned || events[i].Status != "canceled" {
					t.Fatal(events[i])
				}
			}
			turn.apply(piEventFrame{Type: "tool_execution_start", ToolCallID: "r", ToolName: "read"}, now)
			if got := piDrainEmitted(turn); len(got) != 1 || got[0].Kind != EventToolCall || got[0].CompositionKey != wantKey {
				t.Fatal(got)
			}
		})
	}
}

func TestPiCompositionAbandonment(t *testing.T) {
	for _, tc := range []struct {
		label   string
		frame   piEventFrame
		outcome string
	}{
		{"error", piEventFrame{Type: "message_end", Message: json.RawMessage(`{"role":"assistant","stopReason":"error"}`)}, "failed"},
		{"aborted", piEventFrame{Type: "message_end", Message: json.RawMessage(`{"role":"assistant","stopReason":"aborted"}`)}, "canceled"},
		{"no calls", piMessageEndFrame(t, "assistant"), "canceled"},
		{"retry", piEventFrame{Type: "auto_retry_start"}, "canceled"},
		{"settled", piEventFrame{Type: "agent_settled"}, "canceled"},
		{"replaced", piEventFrame{Type: "message_start", Message: json.RawMessage(`{"role":"assistant"}`)}, "canceled"},
		{"continuation", piEventFrame{}, "canceled"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			turn := newTestPiTurn(t)
			turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "toolcall_start", "contentIndex": 0}), time.Now())
			if tc.frame.Type == "" {
				turn.resetForContinuation()
			} else {
				turn.apply(tc.frame, time.Now())
			}
			events := piDrainEmitted(turn)
			if len(events) < 2 || events[1].Kind != EventToolCallAbandoned || events[1].Status != tc.outcome || events[1].CompositionKey != events[0].CompositionKey || len(turn.compositions) != 0 {
				t.Fatal(events)
			}
		})
	}
}

// TestPiToolProgressUsesOnlyPublicLabels checks output privacy and per-execution throttling.
func TestPiToolProgressUsesOnlyPublicLabels(t *testing.T) {
	turn := newTestPiTurn(t)
	now := time.Now()
	var update piEventFrame
	if err := json.Unmarshal([]byte(`{"type":"tool_execution_update","partialResult":{"content":[{"type":"text","text":"private command stdout"}]},"update":"private update","delta":"private delta"}`), &update); err != nil {
		t.Fatal(err)
	}
	apply := func(id string, at time.Time) {
		update.ToolCallID = id
		turn.apply(update, at)
	}
	tools := []struct{ name, label string }{
		{"bash", "Receiving output"}, {"edit", "Applying patch"}, {"read", "Running tool"}, {"tool_search", ""},
	}
	for _, tool := range tools {
		turn.apply(piEventFrame{Type: "tool_execution_start", ToolName: tool.name, ToolCallID: tool.name}, now)
	}
	piDrainEmitted(turn)
	for _, elapsed := range []time.Duration{0, 4 * time.Second, 5 * time.Second} {
		for _, tool := range tools {
			apply(tool.name, now.Add(elapsed))
			got := piDrainEmitted(turn)
			if elapsed == 4*time.Second || tool.label == "" {
				if len(got) != 0 {
					t.Fatalf("%s at %s: %v", tool.name, elapsed, got)
				}
				continue
			}
			if len(got) != 1 || got[0].Kind != EventToolProgress || got[0].InvocationID != piInvocationID(tool.name) || got[0].Body != tool.label {
				t.Fatalf("%s at %s: %v", tool.name, elapsed, got)
			}
		}
	}
	turn.apply(piEventFrame{Type: "tool_execution_end", ToolCallID: "bash"}, now)
	piDrainEmitted(turn)
	for _, id := range []string{"bash", "unknown", ""} {
		apply(id, now.Add(10*time.Second))
	}
	if got := piDrainEmitted(turn); len(got) != 0 {
		t.Fatal(got)
	}
}

// TestPiModelTimingAcrossToolExecution checks the input and output boundaries of the next request.
func TestPiModelTimingAcrossToolExecution(t *testing.T) {
	turn := newTestPiTurn(t)
	start := time.Now()
	turn.apply(piAssistantEndFrameWithUsage(t, "toolUse", "", nil, 10, 2, 0, 0), start)
	turn.apply(piEventFrame{Type: "tool_execution_start", ToolName: "bash", ToolCallID: "cmd"}, start)
	progressAt := start.Add(time.Second)
	turn.apply(piEventFrame{Type: "tool_execution_update", ToolCallID: "cmd"}, progressAt)
	got := piDrainEmitted(turn)
	if len(got) != 3 || got[0].Kind != EventModelResponse || got[1].Kind != EventToolCall ||
		got[2].Kind != EventToolProgress || !got[2].ObservedAt.Equal(progressAt) {
		t.Fatal(got)
	}
	readyAt, firstAt := start.Add(2*time.Second), start.Add(3*time.Second)
	turn.apply(piEventFrame{Type: "tool_execution_end", ToolCallID: "cmd"}, readyAt)
	turn.apply(piAssistantUpdateFrame(t, map[string]any{"type": "text_delta", "delta": "reply"}), firstAt)
	turn.apply(piMessageEndFrame(t, "assistant"), start.Add(4*time.Second))
	got = piDrainEmitted(turn)
	if len(got) != 3 || got[0].Kind != EventToolOutput || got[1].Kind != EventText || got[2].Kind != EventModelResponse {
		t.Fatal(got)
	}
	response := got[2].Response
	if response == nil || !response.StartedAt.Equal(readyAt) || !response.FirstItemAt.Equal(firstAt) {
		t.Fatalf("response = %+v, want start %v and first item %v", response, readyAt, firstAt)
	}
}

// TestPiModelResponseStopOutcome checks the outcome and usage reported for each assistant stop.
func TestPiModelResponseStopOutcome(t *testing.T) {
	for reason, status := range map[string]string{"stop": "", "error": "failed", "aborted": "canceled"} {
		turn := newTestPiTurn(t)
		turn.apply(piAssistantEndFrameWithUsage(t, reason, "", nil, 10, 2, 0, 0), time.Now())
		got := piDrainEmitted(turn)
		if len(got) != 1 || got[0].Kind != EventModelResponse || got[0].Status != status || got[0].IsError != (status != "") ||
			got[0].Response == nil || got[0].Response.Usage != (TokenCount{Input: 10, Output: 2}) {
			t.Fatalf("%s: %v", reason, got)
		}
	}
}

// TestPiFailedRetryReportsModelUsage checks that a failed retry still contributes usage.
func TestPiFailedRetryReportsModelUsage(t *testing.T) {
	turn := newTestPiTurn(t)
	now := time.Now()
	turn.apply(piEventFrame{Type: "auto_retry_start"}, now)
	turn.apply(piAssistantEndFrameWithUsage(t, "error", "stream interrupted", nil, 10, 2, 0, 0), now)
	turn.apply(piEventFrame{Type: "auto_retry_end", Success: false}, now)
	got := piDrainEmitted(turn)
	if len(got) != 3 || got[0].Kind != EventRetry || got[1].Kind != EventModelResponse || !got[1].IsError ||
		got[1].Response == nil || got[1].Response.Usage != (TokenCount{Input: 10, Output: 2}) ||
		got[2].Kind != EventRetry || got[2].Status != "failed" {
		t.Fatal(got)
	}
}

func TestPiSteerAndRecoveryThroughSettlement(t *testing.T) {
	turn := newTestPiTurn(t)
	turn.proc.turn = turn
	now := time.Now()
	turn.apply(piEventFrame{Type: "agent_start"}, now)
	turn.observeProviderRequest("{}")
	turn.apply(piEventFrame{Type: "agent_end"}, now)
	if !turn.admitted() {
		t.Fatal("steer refused before settlement")
	}
	turn.apply(piEventFrame{Type: "auto_retry_start", ErrorMessage: `{"error":{"code":"rate_limit_error"},"status":429}`}, now)
	turn.apply(piEventFrame{Type: "auto_retry_end", Success: true}, now)
	turn.apply(piEventFrame{Type: "compaction_start"}, now)
	for _, kind := range []string{"summarization_retry_scheduled", "summarization_retry_attempt_start", "summarization_retry_finished"} {
		turn.apply(piEventFrame{Type: kind}, now)
	}
	turn.apply(piEventFrame{Type: "compaction_end", Result: json.RawMessage("{}")}, now)
	turn.apply(piEventFrame{Type: "agent_settled"}, now)
	got := piDrainEmitted(turn)
	if turn.admitted() || turn.compactions != 1 || len(got) != 6 || got[1].Kind != EventAwaitingModel || got[2].Kind != EventRetry || got[2].Diagnostics.Code != "rateLimitExceeded" || *got[2].Diagnostics.StatusCode != 429 || got[3].Status != "succeeded" || got[4].Kind != EventCompaction || got[4].Status != "" || got[5].Status != "succeeded" {
		t.Fatal(got)
	}
}

func TestPiAmbiguousDenialLeavesBothExecutionsFailed(t *testing.T) {
	turn := newTestPiTurn(t)
	for _, id := range []string{"a", "b"} {
		turn.apply(piEventFrame{Type: "tool_execution_start", ToolName: "bash", ToolCallID: id}, time.Now())
	}
	turn.recordDeniedCall("", "bash")
	for _, id := range []string{"a", "b"} {
		turn.apply(piEventFrame{Type: "tool_execution_end", ToolName: "bash", ToolCallID: id, IsError: true, Result: json.RawMessage(`"same error"`)}, time.Now())
	}
	got := piDrainEmitted(turn)
	if len(got) != 4 || got[2].Status != "failed" || got[3].Status != "failed" {
		t.Fatal(got)
	}
}

func TestPiToolCompositionStreamingProgress(t *testing.T) {
	t.Run("throttles at 3s and formats bytes then KB for write", func(t *testing.T) {
		turn := newTestPiTurn(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		turn.apply(piEventFrame{Type: "message_start", Message: json.RawMessage(`{"role":"assistant"}`)}, base)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 0, "toolName": "write", "id": "call-w1",
		}), base)
		starts := piDrainEmitted(turn)
		if len(starts) != 1 || starts[0].Kind != EventToolCallStart {
			t.Fatalf("starts = %+v", starts)
		}
		compKey := starts[0].CompositionKey

		// Under 3s threshold: suppressed even though bytes >= 256.
		chunk1 := `{"path":"src/docs/report.md","content":"` + strings.Repeat("a", 260)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": chunk1,
		}), base.Add(2900*time.Millisecond))
		if got := piDrainEmitted(turn); len(got) != 0 {
			t.Fatalf("before 3s got %+v, want none", got)
		}

		// At 3s: emits first progress with safe basename and byte count.
		chunk2 := strings.Repeat("b", 100)
		total1 := len(chunk1) + len(chunk2)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": chunk2,
		}), base.Add(3*time.Second))
		got := piDrainEmitted(turn)
		wantDetail1 := fmt.Sprintf("Writing report.md · %d B", total1)
		if len(got) != 1 || got[0].Kind != EventToolProgress || got[0].CompositionKey != compKey ||
			got[0].InvocationID != piInvocationID("call-w1") || got[0].Body != wantDetail1 {
			t.Fatalf("at 3s got %+v, want %q", got, wantDetail1)
		}
		if strings.Contains(got[0].Body, "src/docs") {
			t.Fatalf("progress leaked parent directory: %q", got[0].Body)
		}

		// Within 3s of previous progress: suppressed.
		chunk3 := strings.Repeat("c", 200)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": chunk3,
		}), base.Add(5500*time.Millisecond))
		if got := piDrainEmitted(turn); len(got) != 0 {
			t.Fatalf("at 5.5s got %+v, want none", got)
		}

		// At 6s with >= 1024 total bytes: emits KB formatting.
		chunk4 := strings.Repeat("d", 900)
		total2 := total1 + len(chunk3) + len(chunk4)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": chunk4,
		}), base.Add(6*time.Second))
		got = piDrainEmitted(turn)
		wantDetail2 := fmt.Sprintf("Writing report.md · %.1f KB", float64(total2)/1024.0)
		if len(got) != 1 || got[0].Kind != EventToolProgress || got[0].Body != wantDetail2 {
			t.Fatalf("at 6s got %+v, want %q", got, wantDetail2)
		}

		// Empty delta at 10s with no new bytes: suppressed.
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": "",
		}), base.Add(10*time.Second))
		if got := piDrainEmitted(turn); len(got) != 0 {
			t.Fatalf("empty delta at 10s got %+v, want none", got)
		}
	})

	t.Run("requires at least 256 arg bytes", func(t *testing.T) {
		turn := newTestPiTurn(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 0, "toolName": "read",
		}), base)
		piDrainEmitted(turn)

		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": strings.Repeat("x", 255),
		}), base.Add(5*time.Second))
		if got := piDrainEmitted(turn); len(got) != 0 {
			t.Fatalf("at 255 bytes got %+v, want none", got)
		}

		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": "y",
		}), base.Add(5*time.Second))
		got := piDrainEmitted(turn)
		if len(got) != 1 || got[0].Kind != EventToolProgress || got[0].Body != "Preparing file read · 256 B" {
			t.Fatalf("at 256 bytes got %+v", got)
		}
	})

	t.Run("edit uses Editing verb and safely extracts file_path basename", func(t *testing.T) {
		turn := newTestPiTurn(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 0, "toolName": "edit",
		}), base)
		piDrainEmitted(turn)

		// Fake "path" inside oldText must be ignored; real top-level "file_path" wins.
		payload := `{"oldText":"ignore \"path\":\"decoy.txt\"","file_path" : "C:\\Users\\alice\\repo\\app.go","newText":"` + strings.Repeat("z", 220)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": payload,
		}), base.Add(3*time.Second))
		got := piDrainEmitted(turn)
		want := fmt.Sprintf("Editing app.go · %d B", len(payload))
		if len(got) != 1 || got[0].Body != want {
			t.Fatalf("edit progress = %+v, want %q", got, want)
		}
	})

	t.Run("rejects dotfiles full paths control chars and truncates long basenames", func(t *testing.T) {
		longName := strings.Repeat("a", 80) + ".go"
		cases := []struct {
			name     string
			pathJSON string
			wantPref string
			forbid   string
		}{
			{"dotfile .env", `"/Users/alice/app/.env"`, "Preparing file edit · ", ".env"},
			{"dotfile .ssh", `"/Users/alice/.ssh"`, "Preparing file edit · ", ".ssh"},
			{"dot segments", `".."`, "Preparing file edit · ", ".."},
			{"root slash", `"/"`, "Preparing file edit · ", "/"},
			{"control char", `"src/bad\nname.go"`, "Preparing file edit · ", "name.go"},
			{"whitespace only", `"src/   "`, "Preparing file edit · ", "   "},
			{"secret sk-proj in basename", `"export_sk-proj-1234567890abcdefghijklmno.json"`, "Preparing file edit · ", "sk-proj"},
			{"bare sk-proj basename", `"out/sk-proj-1234567890abcdefghijklmno.json"`, "Preparing file edit · ", "sk-proj"},
			{"secret token assignment in basename", `"out/token=supersecret123.txt"`, "Preparing file edit · ", "supersecret123"},
			{"secret in parent directory", `"/tmp/api_key=supersecret123/notes.md"`, "Preparing file edit · ", "notes.md"},
			{"benign underscore auth filename allowed", `"src/basic_auth.go"`, "Writing basic_auth.go · ", "src/"},
			{"benign underscore token filename allowed", `"src/token_store.go"`, "Writing token_store.go · ", "src/"},
			{"truncated long basename", `"deep/dir/` + longName + `"`, "Writing " + strings.Repeat("a", piCompositionBasenameMaxRunes) + " · ", "deep/dir"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				turn := newTestPiTurn(t)
				base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
				turn.apply(piAssistantUpdateFrame(t, map[string]any{
					"type": "toolcall_start", "contentIndex": 0, "toolName": "write",
				}), base)
				piDrainEmitted(turn)

				payload := `{"path":` + tc.pathJSON + `,"content":"` + strings.Repeat("x", 260)
				turn.apply(piAssistantUpdateFrame(t, map[string]any{
					"type": "toolcall_delta", "contentIndex": 0, "delta": payload,
				}), base.Add(3*time.Second))
				got := piDrainEmitted(turn)
				if len(got) != 1 || got[0].Kind != EventToolProgress {
					t.Fatalf("got %+v, want 1 progress event", got)
				}
				if !strings.HasPrefix(got[0].Body, tc.wantPref) {
					t.Fatalf("body = %q, want prefix %q", got[0].Body, tc.wantPref)
				}
				if strings.Contains(got[0].Body, tc.forbid) {
					t.Fatalf("body %q leaked forbidden substring %q", got[0].Body, tc.forbid)
				}
				if len([]rune(got[0].Body)) > 200 {
					t.Fatalf("body exceeded 200 runes: %q", got[0].Body)
				}
			})
		}
	})

	t.Run("bash never leaks command text and ActivityNone is suppressed", func(t *testing.T) {
		turn := newTestPiTurn(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 0, "toolName": "bash",
		}), base)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 1, "toolName": "tool_search",
		}), base)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 2, "toolName": "grep",
		}), base)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 3, "toolName": "custom_tool",
		}), base)
		piDrainEmitted(turn)

		secretCmd := `{"command":"curl -H 'Authorization: Bearer top-secret-token' https://internal.example/api ` + strings.Repeat("a", 240) + `"}`
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": secretCmd,
		}), base.Add(3*time.Second))
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 1, "delta": strings.Repeat("q", 300),
		}), base.Add(3*time.Second))
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 2, "delta": strings.Repeat("g", 300),
		}), base.Add(3*time.Second))
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 3, "delta": strings.Repeat("t", 300),
		}), base.Add(3*time.Second))

		got := piDrainEmitted(turn)
		if len(got) != 3 {
			t.Fatalf("got %d progress events (%+v), want 3 (tool_search suppressed)", len(got), got)
		}
		if got[0].Body != fmt.Sprintf("Preparing command · %d B", len(secretCmd)) || strings.Contains(got[0].Body, "secret") || strings.Contains(got[0].Body, "curl") {
			t.Fatalf("bash progress = %q", got[0].Body)
		}
		if got[1].Body != "Preparing search · 300 B" {
			t.Fatalf("grep progress = %q", got[1].Body)
		}
		if got[2].Body != "Preparing tool · 300 B" {
			t.Fatalf("custom tool progress = %q", got[2].Body)
		}
	})

	t.Run("parallel compositions survive slice growth without copy panic", func(t *testing.T) {
		turn := newTestPiTurn(t)
		base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_start", "contentIndex": 0, "toolName": "write",
		}), base)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": `{"path":"src/first.go","content":"` + strings.Repeat("a", 100),
		}), base.Add(time.Second))
		// Appending additional compositions forces t.compositions backing array reallocation.
		for idx := 1; idx <= 8; idx++ {
			turn.apply(piAssistantUpdateFrame(t, map[string]any{
				"type": "toolcall_start", "contentIndex": idx, "toolName": "read",
			}), base.Add(time.Second))
		}
		piDrainEmitted(turn)
		turn.apply(piAssistantUpdateFrame(t, map[string]any{
			"type": "toolcall_delta", "contentIndex": 0, "delta": strings.Repeat("b", 200),
		}), base.Add(4*time.Second))
		got := piDrainEmitted(turn)
		if len(got) != 1 || got[0].Kind != EventToolProgress || !strings.HasPrefix(got[0].Body, "Writing first.go · ") {
			t.Fatalf("got %+v after slice growth", got)
		}
	})
}
