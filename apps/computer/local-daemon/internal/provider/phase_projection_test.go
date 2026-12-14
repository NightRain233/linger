package provider

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func TestReasoningPartDeadlinesAndCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p eventProjection
		delta := func(id string, index int, body string) []any {
			return p.project(native.Event{Kind: native.EventReasoning, ID: id, SummaryIndex: &index, Body: body})
		}
		delta("second", 1, "Bearer fixture-token")
		delta("first", 2, "Checking")
		delta("first", 1, "Reading")
		time.Sleep(reasoningFlushDelay / 2)
		delta("second", 1, " now")
		delta("first", 2, " files")
		delta("first", 1, " input")
		if got := p.flushReasoningUntil(time.Now()); len(got) != 0 {
			t.Fatal(got)
		}
		time.Sleep(reasoningFlushDelay / 2)
		got := p.flushReasoningUntil(time.Now())
		if len(got) != 3 {
			t.Fatal(got)
		}
		for i, title := range []string{"Reading input", "Checking files", "Bearer [REDACTED] now"} {
			if got[i].(map[string]any)["title"] != title {
				t.Fatal(got)
			}
		}
		delta("first", 2, "private tail")
		if got := p.project(native.Event{Kind: native.EventReasoning, ID: "first", Complete: true, Summary: []string{"Final heading\nprivate body", "Reading input", "Checking files"}}); len(got) != 1 || got[0].(map[string]any)["title"] != "Final heading" {
			t.Fatal(got)
		}
		delta("third", 0, "Last fragment")
		if got := p.project(native.Event{Kind: native.EventReasoning, ID: "third", Complete: true}); len(got) != 1 || got[0].(map[string]any)["title"] != "Last fragment" {
			t.Fatal(got)
		}
		p.project(native.Event{Kind: native.EventReasoning, ID: "second", Complete: true})
		if len(p.parts) != 0 || !p.nextReasoningDeadline().IsZero() {
			t.Fatal("completed parts retained")
		}
		time.Sleep(reasoningFlushDelay)
		if got := p.flushReasoningUntil(time.Now()); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

func TestCompletedReasoningReleasesTheUnindexedPart(t *testing.T) {
	var p eventProjection
	for _, e := range []native.Event{
		{Kind: native.EventReasoning, Body: "First title", Complete: true},
		{Kind: native.EventReasoning, Body: "Second title\nprivate body"},
	} {
		got := p.project(e)
		title, _, _ := strings.Cut(e.Body, "\n")
		if len(got) != 1 || got[0].(map[string]any)["title"] != title {
			t.Fatal(got)
		}
	}
}

func TestCompositionHandoffAndAbandonment(t *testing.T) {
	p := eventProjection{requireRunStarted: true}
	block := native.Event{Kind: native.EventToolCallStart, CompositionKey: "block0"}
	if got := p.project(block); len(got) != 0 {
		t.Fatal(got)
	}
	p.project(native.Event{Kind: native.EventStatus, TurnID: "turn"})
	phase := func(event native.Event, title string) string {
		t.Helper()
		got := p.project(event)
		m := got[len(got)-1].(map[string]any)
		id := m["activity_id"].(string)
		if m["type"] != "activity.started" || m["kind"] != "tool" || m["title"] != title || !strings.HasPrefix(id, "phase-") {
			t.Fatal(got)
		}
		return id
	}
	first := phase(block, "compose_tool")
	parallel := phase(native.Event{Kind: native.EventToolCallStart, CompositionKey: "block1", InvocationID: "parallel", ActivityKind: native.ActivitySearch}, "compose_search")
	block.InvocationID, block.ActivityKind = "command", native.ActivityCommand
	got := p.project(block)
	if len(got) != 2 || got[0].(map[string]any)["activity_id"] != first || got[0].(map[string]any)["outcome"] != "succeeded" || got[1].(map[string]any)["title"] != "compose_command" {
		t.Fatal(got)
	}
	command := got[1].(map[string]any)["activity_id"]
	if len(p.project(block)) != 0 {
		t.Fatal("duplicate phase")
	}
	got = p.project(native.Event{Kind: native.EventToolCall, InvocationID: "command", CompositionKey: "block1", ToolName: "bash", ActivityKind: native.ActivityCommand})
	if len(got) != 3 || got[0].(map[string]any)["activity_id"] != command || got[1].(map[string]any)["type"] != "tool.called" || got[2].(map[string]any)["activity_id"] == command {
		t.Fatal(got)
	}
	if got = p.project(native.Event{Kind: native.EventToolCallAbandoned, CompositionKey: "block1", Status: "failed"}); len(got) != 1 || got[0].(map[string]any)["activity_id"] != parallel || got[0].(map[string]any)["outcome"] != "failed" {
		t.Fatal(got)
	}
	if len(p.project(native.Event{Kind: native.EventToolCallStart, InvocationID: "quiet", ActivityKind: native.ActivityNone})) != 0 || len(p.compositions) != 0 {
		t.Fatal("quiet composition published")
	}
}

func TestUnexecutedCompositionAtRunEnd(t *testing.T) {
	for status, outcome := range map[string]string{
		"completed": "canceled", "aborted": "canceled", "cancelled": "canceled", "timeout": "failed", "failed": "failed",
	} {
		var p eventProjection
		start := p.project(native.Event{Kind: native.EventToolCallStart, CompositionKey: "pending"})
		got := p.finishPendingActivities(status)
		if len(got) != 1 || got[0].(map[string]any)["outcome"] != outcome || got[0].(map[string]any)["activity_id"] != start[0].(map[string]any)["activity_id"] {
			t.Fatalf("%s: %v", status, got)
		}
	}
}

func TestPrestartRuntimeStages(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		p := eventProjection{requireRunStarted: true, supportsPrestartRuntimeStages: enabled}
		for _, tc := range []struct {
			kind  native.EventKind
			stage string
		}{{native.EventCompaction, "compacting_context"}, {native.EventRetry, "retrying_model"}} {
			e := native.Event{Kind: tc.kind, Diagnostics: &native.RuntimeFailureDiagnostics{Code: "rateLimitExceeded"}}
			got := p.project(e)
			if enabled && (len(got) != 1 || got[0].(map[string]any)["stage"] != tc.stage) || !enabled && len(got) != 0 {
				t.Fatal(got)
			}
			if got = p.project(e); len(got) != 0 {
				t.Fatal(got)
			}
		}
		if got := p.project(native.Event{Kind: native.EventToolCallStart, CompositionKey: "early"}); len(got) != 0 {
			t.Fatal(got)
		}
		got := p.project(native.Event{Kind: native.EventStatus, TurnID: "turn"})
		if len(got) != 2 || got[0].(map[string]any)["type"] != "run.started" {
			t.Fatal(got)
		}
		meta := got[1].(map[string]any)["content"].([]map[string]any)[0]["content"].(string)
		var details map[string]any
		if json.Unmarshal([]byte(meta), &details) != nil || details["attempt"] != float64(2) || details["retry_reason"] != "rate_limited" {
			t.Fatal(meta)
		}
		if got = p.project(native.Event{Kind: native.EventText, Body: "ok"}); len(got) != 2 || got[0].(map[string]any)["outcome"] != "succeeded" {
			t.Fatal(got)
		}
	}
}

func TestRespondingDeadlineAndPhaseHandoffs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := eventProjection{operationID: "run", respondingDelay: 20 * time.Millisecond}
		start := func(kind native.EventKind, title string) string {
			t.Helper()
			got := p.project(native.Event{Kind: kind})
			if len(got) != 1 {
				t.Fatal(got)
			}
			event := got[0].(map[string]any)
			if event["title"] != title || event["type"] != "activity.started" {
				t.Fatal(event)
			}
			id := event["activity_id"].(string)
			if !strings.HasPrefix(id, "phase-") {
				t.Fatal(id)
			}
			return id
		}
		wait := start(native.EventAwaitingModel, "awaiting_model")
		if got := p.project(native.Event{Kind: native.EventAwaitingModel}); len(got) != 0 {
			t.Fatal(got)
		}
		got := p.project(native.Event{Kind: native.EventResponding})
		if len(got) != 1 || got[0].(map[string]any)["activity_id"] != wait {
			t.Fatal(got)
		}
		time.Sleep(p.respondingDelay / 2)
		p.project(native.Event{Kind: native.EventToolCallStart, CompositionKey: "short"})
		time.Sleep(p.respondingDelay)
		if got := p.flushUntil(time.Now()); len(got) != 0 {
			t.Fatal("short reply flashed", got)
		}
		p.project(native.Event{Kind: native.EventToolCallAbandoned, CompositionKey: "short", Status: "canceled"})
		for i := range 4 {
			got := p.project(native.Event{Kind: native.EventText, StreamingText: true, Body: "chunk"})
			if len(got) != 1 || got[0].(map[string]any)["type"] != "message.delta" {
				t.Fatal(i, got)
			}
			time.Sleep(p.respondingDelay / 4)
		}
		got = p.flushUntil(time.Now())
		if len(got) != 1 || got[0].(map[string]any)["title"] != "responding" || !p.nextDeadline().IsZero() {
			t.Fatal(got)
		}
		responding := got[0].(map[string]any)["activity_id"]
		if got := p.project(native.Event{Kind: native.EventResponding}); len(got) != 0 || !p.nextDeadline().IsZero() {
			t.Fatal(got)
		}
		review := native.Event{Kind: native.EventReview, Title: "permission_review", ID: "permission-a"}
		got = p.project(review)
		if len(got) != 2 || got[0].(map[string]any)["activity_id"] != responding || got[0].(map[string]any)["outcome"] != "succeeded" || got[1].(map[string]any)["kind"] != "review" {
			t.Fatal(got)
		}
		id := got[1].(map[string]any)["activity_id"]
		if got := p.project(review); len(got) != 0 {
			t.Fatal(got)
		}
		p.project(native.Event{Kind: native.EventReview, Title: "stop_review", ID: "stop-b"})
		review.Status = "declined"
		got = p.project(review)
		if len(got) != 1 || got[0].(map[string]any)["outcome"] != "declined" || got[0].(map[string]any)["activity_id"] != id {
			t.Fatal(got)
		}
		start(native.EventCompaction, "context_compaction")
		got = p.finishPendingActivities("failed")
		if len(got) != 2 || got[0].(map[string]any)["outcome"] != "failed" || got[1].(map[string]any)["outcome"] != "canceled" {
			t.Fatal(got)
		}
		if got = p.finishPendingActivities("failed"); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

func TestDeclinedPiToolRetainsNativeError(t *testing.T) {
	var p eventProjection
	p.project(native.Event{Kind: native.EventToolCall, InvocationID: "call", ToolName: "bash"})
	got := p.project(native.Event{Kind: native.EventToolOutput, InvocationID: "call", Status: "declined", IsError: true})
	if len(got) != 2 || got[0].(map[string]any)["is_error"] != true || got[1].(map[string]any)["outcome"] != "declined" {
		t.Fatal(got)
	}
}

func TestRecoveryCompletesBeforeNativeHandoff(t *testing.T) {
	for _, kind := range []native.EventKind{native.EventCompaction, native.EventRetry} {
		p := eventProjection{requireRunStarted: true, supportsPrestartRuntimeStages: true}
		p.project(native.Event{Kind: kind})
		got := p.project(native.Event{Kind: kind, Status: "succeeded"})
		if len(got) != 1 || got[0].(map[string]any)["status"] != "working" {
			t.Fatal(got)
		}
		if got = p.project(native.Event{Kind: native.EventStatus, TurnID: "turn"}); len(got) != 1 {
			t.Fatal(got)
		}
	}
}

func TestRecoveryCompletesWithTerminalFailureBeforeNativeHandoff(t *testing.T) {
	for _, kind := range []native.EventKind{native.EventCompaction, native.EventRetry} {
		p := eventProjection{requireRunStarted: true, supportsPrestartRuntimeStages: true}
		p.project(native.Event{Kind: kind})
		if got := p.project(native.Event{Kind: kind, Status: "failed"}); len(got) != 0 || p.pendingCompaction || p.pendingRetry != nil || p.prestartStage == "" {
			t.Fatal(got, p.prestartStage)
		}
	}
}

// TestUnsuccessfulStartupCompactionAtNativeHandoff checks the verdict with both negotiated stage modes.
func TestUnsuccessfulStartupCompactionAtNativeHandoff(t *testing.T) {
	for _, outcome := range []string{"failed", "canceled"} {
		for _, stages := range []bool{false, true} {
			p := eventProjection{requireRunStarted: true, supportsPrestartRuntimeStages: stages}
			p.project(native.Event{Kind: native.EventCompaction})
			if got := p.project(native.Event{Kind: native.EventCompaction, Status: outcome}); len(got) != 0 {
				t.Fatalf("unexpected pre-start event: %v", got)
			}
			got := p.project(native.Event{Kind: native.EventStatus, TurnID: "turn"})
			if len(got) != 3 || got[0].(map[string]any)["type"] != "run.started" {
				t.Fatal(got)
			}
			start, finish := got[1].(map[string]any), got[2].(map[string]any)
			if start["type"] != "activity.started" || start["title"] != "context_compaction" || finish["type"] != "activity.finished" || finish["outcome"] != outcome || finish["activity_id"] != start["activity_id"] {
				t.Fatal(got)
			}
		}
	}
}

// TestFailedModelResponseKeepsRetryOpen checks that only the retry verdict settles a failed attempt.
func TestFailedModelResponseKeepsRetryOpen(t *testing.T) {
	var p eventProjection
	start := p.project(native.Event{Kind: native.EventRetry})
	id := start[0].(map[string]any)["activity_id"]
	got := p.project(native.Event{Kind: native.EventModelResponse, IsError: true, Response: &native.ModelResponse{Usage: native.TokenCount{Output: 2}}})
	if len(got) != 1 || got[0].(map[string]any)["type"] != "model.responded" || got[0].(map[string]any)["usage"].(map[string]any)["output"] != int64(2) {
		t.Fatal(got)
	}
	got = p.project(native.Event{Kind: native.EventRetry, Status: "failed"})
	if len(got) != 1 || got[0].(map[string]any)["activity_id"] != id || got[0].(map[string]any)["outcome"] != "failed" {
		t.Fatal(got)
	}
}

// TestModelResponseSettlesPhaseWithUsage checks the outcome of both visible response phases.
func TestModelResponseSettlesPhaseWithUsage(t *testing.T) {
	for _, kind := range []native.EventKind{native.EventAwaitingModel, native.EventResponding} {
		for _, tc := range []struct {
			status  string
			isError bool
			outcome string
		}{
			{"canceled", true, "canceled"},
			{"failed", false, "failed"},
			{"", true, "failed"},
			{"", false, "succeeded"},
		} {
			var p eventProjection
			start := p.project(native.Event{Kind: kind})
			if kind == native.EventResponding {
				start = p.flushUntil(p.nextDeadline())
			}
			got := p.project(native.Event{Kind: native.EventModelResponse, Status: tc.status, IsError: tc.isError,
				Response: &native.ModelResponse{Usage: native.TokenCount{Output: 2}}})
			if len(start) != 1 || len(got) != 2 {
				t.Fatal(start, got)
			}
			finish, usage := got[0].(map[string]any), got[1].(map[string]any)
			if finish["type"] != "activity.finished" || finish["activity_id"] != start[0].(map[string]any)["activity_id"] ||
				finish["outcome"] != tc.outcome || usage["type"] != "model.responded" || usage["usage"].(map[string]any)["output"] != int64(2) {
				t.Fatalf("%s with %+v: %v", kind, tc, got)
			}
		}
	}
}

// TestInterruptedResponsePhaseUsesRunOutcome checks response settlement and deadline cleanup at teardown.
func TestInterruptedResponsePhaseUsesRunOutcome(t *testing.T) {
	for _, tc := range []struct {
		kind    native.EventKind
		outcome string
	}{
		{native.EventAwaitingModel, "canceled"},
		{native.EventResponding, "failed"},
	} {
		var p eventProjection
		start := p.project(native.Event{Kind: tc.kind})
		if tc.kind == native.EventResponding {
			start = p.flushUntil(p.nextDeadline())
		}
		got := p.finishPendingActivities(tc.outcome)
		if len(start) != 1 || len(got) != 1 || got[0].(map[string]any)["activity_id"] != start[0].(map[string]any)["activity_id"] ||
			got[0].(map[string]any)["outcome"] != tc.outcome || !p.nextDeadline().IsZero() {
			t.Fatal(start, got)
		}
	}
	var p eventProjection
	p.project(native.Event{Kind: native.EventResponding})
	deadline := p.nextDeadline()
	p.finishPendingActivities("canceled")
	if got := p.flushUntil(deadline); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestCompositionProgressProjection(t *testing.T) {
	p := eventProjection{operationID: "op-1"}

	start := p.project(native.Event{
		Kind:           native.EventToolCallStart,
		CompositionKey: "0:index:0",
		ToolName:       "write",
		ActivityKind:   native.ActivityFileChange,
	})
	if len(start) != 1 {
		t.Fatalf("start = %+v", start)
	}
	phaseID := start[0].(map[string]any)["activity_id"].(string)

	// Streaming progress projects onto the open composition's activity_id.
	got := p.project(native.Event{
		Kind:           native.EventToolProgress,
		CompositionKey: "0:index:0",
		Body:           "Writing app.go · 1.2 KB",
	})
	if len(got) != 1 {
		t.Fatalf("progress = %+v", got)
	}
	upd := got[0].(map[string]any)
	if upd["type"] != "activity.updated" || upd["activity_id"] != phaseID || upd["detail"] != "Writing app.go · 1.2 KB" {
		t.Fatalf("unexpected progress event: %+v", upd)
	}

	// Empty body and unknown composition key are ignored.
	if got := p.project(native.Event{Kind: native.EventToolProgress, CompositionKey: "0:index:0", Body: "   "}); len(got) != 0 {
		t.Fatalf("blank body emitted %+v", got)
	}
	if got := p.project(native.Event{Kind: native.EventToolProgress, CompositionKey: "missing", Body: "Preparing tool · 300 B"}); len(got) != 0 {
		t.Fatalf("unknown composition emitted %+v", got)
	}

	// Defense-in-depth: composition progress details are redacted before leaving projection.
	secretGot := p.project(native.Event{
		Kind:           native.EventToolProgress,
		CompositionKey: "0:index:0",
		Body:           "Writing sk-proj-1234567890abcdefghijklmno.json token=supersecret123 · 1.2 KB",
	})
	if len(secretGot) != 1 {
		t.Fatalf("secret progress = %+v", secretGot)
	}
	secretDetail := secretGot[0].(map[string]any)["detail"].(string)
	if strings.Contains(secretDetail, "sk-proj-1234567890abcdefghijklmno") || strings.Contains(secretDetail, "supersecret123") {
		t.Fatalf("secret leaked in projected composition detail: %q", secretDetail)
	}

	// Starting tool execution closes the composition and opens the execution activity.
	called := p.project(native.Event{
		Kind:           native.EventToolCall,
		CompositionKey: "0:index:0",
		InvocationID:   "call-1",
		ToolName:       "write",
		ActivityKind:   native.ActivityFileChange,
	})
	if len(called) != 3 || called[0].(map[string]any)["activity_id"] != phaseID || called[0].(map[string]any)["type"] != "activity.finished" {
		t.Fatalf("called = %+v", called)
	}
	execActivityID := called[2].(map[string]any)["activity_id"].(string)
	if execActivityID == phaseID {
		t.Fatalf("execution activity reused phase id %q", phaseID)
	}

	// Once composition finished, composition-only progress stops emitting.
	if got := p.project(native.Event{Kind: native.EventToolProgress, CompositionKey: "0:index:0", Body: "Writing app.go · 2.0 KB"}); len(got) != 0 {
		t.Fatalf("post-finish composition progress emitted %+v", got)
	}

	// Execution progress still targets the active tool's activity_id.
	execProgress := p.project(native.Event{Kind: native.EventToolProgress, InvocationID: "call-1", Body: "Applying patch"})
	if len(execProgress) != 1 {
		t.Fatalf("exec progress = %+v", execProgress)
	}
	execUpd := execProgress[0].(map[string]any)
	if execUpd["type"] != "activity.updated" || execUpd["activity_id"] != execActivityID || execUpd["detail"] != "Applying patch" {
		t.Fatalf("unexpected exec progress: %+v", execUpd)
	}
}
