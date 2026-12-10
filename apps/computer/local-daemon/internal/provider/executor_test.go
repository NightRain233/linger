package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

type fakeBackend struct {
	session   *native.Run
	onExecute func(native.RunSpec)
}

func TestPrepareMCPPreservesContextCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan native.Outcome, 1)
	messages := make(chan native.Event)
	close(messages)
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}, onExecute: func(native.RunSpec) {
			cancel()
			results <- native.Outcome{Status: "failed", Error: "MCP query canceled"}
			close(results)
		}}, nil
	}}
	_, err := executor.PrepareMCP(ctx, OperationSpec{Provider: "codex", ExecutablePath: "/bin/codex", WorkingDirectory: t.TempDir()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("prepare lost context cancellation: %v", err)
	}
}

func (f fakeBackend) Start(_ context.Context, _ string, options native.RunSpec) (*native.Run, error) {
	if f.onExecute != nil {
		f.onExecute(options)
	}
	return f.session, nil
}

func TestExecutorMapsProviderEventsAndResult(t *testing.T) {
	messages := make(chan native.Event, 1)
	results := make(chan native.Outcome, 1)
	messages <- native.Event{Kind: native.EventText, Body: "hello"}
	close(messages)
	results <- native.Outcome{Status: "completed", Output: "done", SessionID: "thread-1"}
	close(results)

	var events []protocol.Event
	executor := Executor{
		NewBackend: func(string, native.Profile) (native.Runtime, error) {
			return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
		},
	}
	execution, err := executor.Start(context.Background(), OperationSpec{
		Provider:         "codex",
		ExecutablePath:   "/bin/codex",
		WorkingDirectory: "/tmp",
		Prompt:           "hello",
		Timeout:          10 * time.Second,
	}, func(_ context.Context, event protocol.Event) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "completed" || result.Output != "done" || result.SessionID != "thread-1" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(events) != 1 || events[0].Type != protocol.EventOperationEvent {
		t.Fatalf("unexpected events: %+v", events)
	}
	var normalized map[string]any
	if err := json.Unmarshal(events[0].Payload, &normalized); err != nil {
		t.Fatal(err)
	}
	if normalized["type"] != "message.delta" || normalized["delta"] != "hello" {
		t.Fatalf("provider event was not normalized for Runner Gateway: %+v", normalized)
	}
}

func TestExecutorPreservesCleanupFailureAfterEventWriteFailure(t *testing.T) {
	messages := make(chan native.Event, 1)
	messages <- native.Event{Kind: native.EventText, Body: "partial"}
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- native.Outcome{Status: "failed", ExitUnconfirmed: true}
	close(results)
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	execution, err := executor.Start(t.Context(), OperationSpec{
		OperationKind: "run.start", Provider: "codex", ExecutablePath: "/bin/codex",
		WorkingDirectory: t.TempDir(), TaskID: "cleanup-event-failure",
	}, func(context.Context, protocol.Event) error {
		return errors.New("event ledger unavailable")
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "failed" || !result.CleanupUnconfirmed || !strings.Contains(result.Error, "event ledger unavailable") {
		t.Fatalf("event failure lost cleanup evidence: %+v", result)
	}
}

func TestExecutorPreservesConfirmedCleanupWhenFinalRetryCloseEmitFails(t *testing.T) {
	messages := make(chan native.Event, 2)
	messages <- native.Event{Kind: native.EventStatus, Status: "running", TurnID: "native-turn"}
	messages <- native.Event{Kind: native.EventRetry, Diagnostics: &native.RuntimeFailureDiagnostics{Code: "responseStreamDisconnected"}}
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- native.Outcome{
		Status:        "aborted",
		Error:         "execution cancelled",
		ExitConfirmed: true,
	}
	close(results)
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	emitted := 0
	execution, err := executor.Start(t.Context(), OperationSpec{
		OperationKind: "run.start", Provider: "codex", ExecutablePath: "/bin/codex",
		WorkingDirectory: t.TempDir(), TaskID: "retry-final-close-emit-fails",
	}, func(_ context.Context, event protocol.Event) error {
		emitted++
		var payload map[string]any
		_ = json.Unmarshal(event.Payload, &payload)
		if payload["type"] == "activity.finished" {
			return errors.New("event ledger full")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "aborted" || !result.CleanupConfirmed || result.CleanupUnconfirmed {
		t.Fatalf("final retry close emit failure lost confirmed cleanup: %+v (emitted=%d)", result, emitted)
	}
}

func TestExecutorPreservesConfirmedCleanupAfterMidRunEventWriteFailure(t *testing.T) {
	baseTime := time.UnixMilli(10_000)
	status429 := 429
	messages := make(chan native.Event, 3)
	messages <- native.Event{Kind: native.EventStatus, Status: "running", TurnID: "native-turn"}
	messages <- native.Event{Kind: native.EventRetry, Diagnostics: &native.RuntimeFailureDiagnostics{Code: "responseStreamDisconnected"}, ObservedAt: baseTime}
	messages <- native.Event{Kind: native.EventRetry, Diagnostics: &native.RuntimeFailureDiagnostics{Code: "rateLimitExceeded", StatusCode: &status429}, ObservedAt: baseTime.Add(2 * time.Second)}
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- native.Outcome{Status: "aborted", ExitConfirmed: true}
	close(results)
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	execution, err := executor.Start(t.Context(), OperationSpec{
		OperationKind: "run.start", Provider: "codex", ExecutablePath: "/bin/codex",
		WorkingDirectory: t.TempDir(), TaskID: "mid-run-event-failure-confirmed",
	}, func(_ context.Context, event protocol.Event) error {
		var payload map[string]any
		_ = json.Unmarshal(event.Payload, &payload)
		if payload["type"] == "activity.finished" {
			return errors.New("event ledger full")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "failed" || !result.CleanupConfirmed || result.CleanupUnconfirmed {
		t.Fatalf("mid-run event failure lost confirmed cleanup: %+v", result)
	}
}

func TestExecutorSynthesizesResultOnlyRunOutput(t *testing.T) {
	messages := make(chan native.Event, 1)
	messages <- native.Event{Kind: native.EventStatus, Status: "running", TurnID: "native-turn"}
	results := make(chan native.Outcome, 1)
	close(messages)
	results <- native.Outcome{Status: "completed", Output: "final only", SessionID: "session-1"}
	close(results)

	var events []protocol.Event
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	execution, err := executor.Start(context.Background(), OperationSpec{
		OperationKind: "run.start", Provider: "claude", ExecutablePath: "/bin/claude",
		WorkingDirectory: "/tmp", TaskID: "run-result-only",
	}, func(_ context.Context, event protocol.Event) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "completed" || result.Output != "final only" || result.SessionID != "session-1" {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(events) != 2 {
		t.Fatalf("events=%+v, want native start and final output", events)
	}
	var started, delta map[string]any
	if err := json.Unmarshal(events[0].Payload, &started); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(events[1].Payload, &delta); err != nil {
		t.Fatal(err)
	}
	if started["type"] != "run.started" || started["turn_id"] != "native-turn" || delta["type"] != "message.delta" || delta["delta"] != "final only" || delta["message_id"] == "" {
		t.Fatalf("unexpected normalized events: started=%+v delta=%+v", started, delta)
	}
}

func TestExecutorClosesStreamWithEmptyFinalAnswer(t *testing.T) {
	messages := make(chan native.Event, 1)
	messages <- native.Event{Kind: native.EventText, ID: "commentary", Body: "Draft saved."}
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- native.Outcome{Status: "completed", Output: "", SessionID: "thread-1"}
	close(results)

	var events []protocol.Event
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	execution, err := executor.Start(t.Context(), OperationSpec{
		OperationKind: "run.start", Provider: "codex", ExecutablePath: "/bin/codex",
		WorkingDirectory: t.TempDir(), TaskID: "run-empty-final",
	}, func(_ context.Context, event protocol.Event) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if result := <-execution.Result; result.Status != "completed" || result.Output != "" {
		t.Fatalf("unexpected result: %+v", result)
	}
	var deltas []map[string]any
	for _, event := range events {
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["type"] == "message.delta" {
			deltas = append(deltas, payload)
		}
	}
	if len(deltas) != 2 || deltas[0]["message_id"] != "commentary" {
		t.Fatalf("deltas=%+v, want the commentary then a closing message", deltas)
	}
	if closing := deltas[1]; closing["message_id"] == "commentary" || closing["delta"] != "" {
		t.Fatalf("closing message=%+v, want an empty reply in its own message", closing)
	}
}

func TestNormalizeMessagePreservesProviderMessageIdentity(t *testing.T) {
	first := normalizeMessage(native.Event{
		Kind: native.EventText, ID: "message-progress", Body: "working",
	}, "operation-1").(map[string]any)
	final := normalizeMessage(native.Event{
		Kind: native.EventText, ID: "message-final", Body: "done",
	}, "operation-1").(map[string]any)

	if first["message_id"] != "message-progress" || final["message_id"] != "message-final" {
		t.Fatalf("provider message identity was not preserved: first=%+v final=%+v", first, final)
	}
}

func TestExecutorRequiresLingerEventEmitter(t *testing.T) {
	_, err := (Executor{}).Start(context.Background(), OperationSpec{
		Provider:       "codex",
		ExecutablePath: "/bin/codex",
	}, nil)
	if err == nil || err.Error() != "provider executor requires an event emitter" {
		t.Fatal("expected missing emitter error")
	}
}

func TestExecutorOwnsOperationTempDirectoryUntilProviderCleanup(t *testing.T) {
	base := filepath.Join(t.TempDir(), "operation-tmp")
	messages := make(chan native.Event)
	close(messages)
	results := make(chan native.Outcome, 1)
	configured := make(chan string, 1)
	executor := Executor{
		TempBase: base,
		NewBackend: func(_ string, config native.Profile) (native.Runtime, error) {
			temp := config.Env["TMPDIR"]
			if temp == "" || config.Env["TMP"] != temp || config.Env["TEMP"] != temp {
				return nil, errors.New("Operation temp environment is inconsistent")
			}
			configured <- temp
			return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
		},
	}
	execution, err := executor.Start(context.Background(), OperationSpec{
		Provider: "codex", ExecutablePath: "/bin/codex", WorkingDirectory: "/tmp",
		Environment: map[string]string{"PATH": "/bin"}, OperationKind: "run.start",
	}, func(context.Context, protocol.Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	temp := <-configured
	if relative, err := filepath.Rel(base, temp); err != nil || relative == "." || filepath.IsAbs(relative) || relative == ".." {
		t.Fatalf("Operation temp path = %q relative=%q err=%v", temp, relative, err)
	}
	if info, err := os.Stat(temp); err != nil || !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o700) {
		t.Fatalf("Operation temp directory info = %+v err=%v", info, err)
	}
	if runtime.GOOS == "windows" {
		if err := privatefs.CheckPath(temp, "directory", true); err != nil {
			t.Fatalf("Operation temp directory ACL: %v", err)
		}
	}
	results <- native.Outcome{Status: "completed", Output: "done"}
	close(results)
	if result := <-execution.Result; result.Status != "completed" {
		t.Fatalf("Provider result = %+v", result)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("Operation temp survived Provider cleanup: %v", err)
	}
}

func TestExecutorPreservesFailureDiagnostics(t *testing.T) {
	diagnostics := native.RuntimeFailureDiagnostics{Code: "httpConnectionFailed", StatusCode: new(429), ExitCode: new(3), Signal: "SIGSEGV"}
	messages := make(chan native.Event)
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- native.Outcome{Status: "failed", Error: "failed", Diagnostics: diagnostics}
	close(results)
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
	}}
	execution, err := executor.Start(t.Context(), OperationSpec{Provider: "codex", ExecutablePath: "/bin/codex", WorkingDirectory: t.TempDir(), Prompt: "prompt"}, func(context.Context, protocol.Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	encoded, _ := json.Marshal(result.Diagnostics)
	want, _ := json.Marshal(diagnostics)
	if string(encoded) != string(want) {
		t.Fatalf("diagnostics=%s want=%s", encoded, want)
	}
}

type sequenceBackend struct {
	runs  []*native.Run
	specs *[]native.RunSpec
}

func (b sequenceBackend) Start(_ context.Context, _ string, options native.RunSpec) (*native.Run, error) {
	*b.specs = append(*b.specs, options)
	if len(*b.specs) > len(b.runs) {
		return nil, errors.New("unexpected native start")
	}
	return b.runs[len(*b.specs)-1], nil
}

func finishedRun(outcome native.Outcome, events ...native.Event) *native.Run {
	messages := make(chan native.Event, len(events))
	for _, event := range events {
		messages <- event
	}
	close(messages)
	results := make(chan native.Outcome, 1)
	results <- outcome
	close(results)
	return &native.Run{Events: messages, Outcome: results}
}

func TestExecutorReturnsSessionNotFoundWithoutSilentFallback(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "pi", "antigravity"} {
		t.Run(provider, func(t *testing.T) {
			var specs []native.RunSpec
			executor := Executor{
				RuntimeHomeRoot: t.TempDir(),
				NewBackend: func(string, native.Profile) (native.Runtime, error) {
					return sequenceBackend{specs: &specs, runs: []*native.Run{
						finishedRun(native.Outcome{Status: "failed", FailureCode: "session_not_found", Error: "session history could not be restored"}),
					}}, nil
				},
			}
			home := t.TempDir()
			execution, err := executor.Start(t.Context(), OperationSpec{
				OperationKind: "run.start", Provider: provider, ExecutablePath: "/bin/" + provider,
				WorkingDirectory: t.TempDir(), TaskID: "missing-" + provider, ResumeSessionID: "legacy-session",
				Environment: map[string]string{"HOME": home, "PI_CODING_AGENT_DIR": filepath.Join(home, "pi-agent")},
				TenantID:    "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1", ScopeID: "scope-1",
			}, func(context.Context, protocol.Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			result := <-execution.Result
			if result.Status != "failed" || result.FailureCode != "session_not_found" {
				t.Fatalf("result=%+v, want failed session_not_found", result)
			}
			if len(specs) != 1 || specs[0].ResumeID != "legacy-session" || !specs[0].ResumeRequired {
				t.Fatalf("native starts=%+v, want single strict resume", specs)
			}
		})
	}
}

func TestRunStartedOffersYieldOnlyWithNativeSession(t *testing.T) {
	for _, tc := range []struct {
		run     bool
		session string
		want    bool
	}{{true, "native-session", true}, {true, "", false}, {false, "native-session", false}} {
		projection := eventProjection{canYield: tc.run}
		events := projection.project(native.Event{Kind: native.EventStatus, TurnID: "turn", SessionID: tc.session})
		start := events[0].(map[string]any)
		session, _ := start["session"].(map[string]any)
		if (session["canYield"] == true) != tc.want {
			t.Fatalf("run=%v session=%q: %+v", tc.run, tc.session, start)
		}
	}
}

type failingStartBackend struct{ err error }

func (b failingStartBackend) Start(context.Context, string, native.RunSpec) (*native.Run, error) {
	return nil, b.err
}

func TestExecutorPrepareProviderAntigravityAndNotEligiblePropagation(t *testing.T) {
	t.Run("not_eligible", func(t *testing.T) {
		executor := Executor{
			NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return failingStartBackend{err: fmt.Errorf("%w: missing capabilities", native.ErrProviderPrepareNotEligible)}, nil
			},
		}
		result, err := executor.PrepareProvider(t.Context(), OperationSpec{
			Provider: "antigravity", ExecutablePath: "/bin/agy", WorkingDirectory: t.TempDir(),
		})
		if !errors.Is(err, native.ErrProviderPrepareNotEligible) {
			t.Fatalf("err=%v, want ErrProviderPrepareNotEligible", err)
		}
		if result.FailureCode != "not_eligible" {
			t.Fatalf("result=%+v, want FailureCode=not_eligible", result)
		}
	})

	t.Run("model authentication required", func(t *testing.T) {
		// The Pi pre-flight has no provider response to classify, so the
		// code must come from the sentinel or the Run reads as execution_failed.
		home := t.TempDir()
		executor := Executor{
			RuntimeHomeRoot: t.TempDir(),
			NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return failingStartBackend{err: fmt.Errorf("%w: Pi model %q has no credentials on this Computer: configure a local model or BYOK provider in Settings > Models", native.ErrPiModelAuthenticationRequired, "localmodels-byok/demo")}, nil
			},
		}
		execution, err := executor.Start(t.Context(), OperationSpec{
			OperationKind: "run.start", Provider: "pi", ExecutablePath: "/bin/pi",
			WorkingDirectory: t.TempDir(), TaskID: "model-auth-required",
			Environment: map[string]string{"HOME": home, "PI_CODING_AGENT_DIR": filepath.Join(home, "pi-agent")},
			TenantID:    "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1", ScopeID: "scope-1",
		}, func(context.Context, protocol.Event) error { return nil })
		if err != nil {
			t.Fatalf("executor.Start err=%v", err)
		}
		result := <-execution.Result
		if result.Status != "failed" || result.FailureCode != "authentication_required" {
			t.Fatalf("result=%+v, want failed authentication_required", result)
		}
		if !strings.Contains(result.Error, "localmodels-byok/demo") || !strings.Contains(result.Error, "no credentials") {
			t.Fatalf("result.Error=%q, want the model id and the missing-credential hint", result.Error)
		}
		// The recovery hint must reach the client: the daemon only publishes
		// PublicDetail, so Error alone would strand it in the Daemon log.
		if !strings.Contains(result.PublicDetail, "Settings > Models") {
			t.Fatalf("result.PublicDetail=%q, want the recovery hint", result.PublicDetail)
		}
	})

	t.Run("completed", func(t *testing.T) {
		var specs []native.RunSpec
		executor := Executor{
			NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return sequenceBackend{specs: &specs, runs: []*native.Run{
					finishedRun(native.Outcome{Status: "completed", Parked: true}),
				}}, nil
			},
		}
		result, err := executor.PrepareProvider(t.Context(), OperationSpec{
			Provider: "antigravity", ExecutablePath: "/bin/agy", WorkingDirectory: t.TempDir(),
		})
		if err != nil || !result.PreparedParked {
			t.Fatalf("result=%+v err=%v, want parked completion", result, err)
		}
		if len(specs) != 1 || !specs[0].PrepareOnly || specs[0].WarmMCP {
			t.Fatalf("specs=%+v, want single provider prepare", specs)
		}
	})
}

func TestExecutorFlushesStalledSingleLineReasoning(t *testing.T) {
	messages := make(chan native.Event)
	results := make(chan native.Outcome, 1)
	published := make(chan map[string]any, 16)
	executor := Executor{
		RuntimeHomeRoot: t.TempDir(),
		NewBackend: func(string, native.Profile) (native.Runtime, error) {
			return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
		},
	}
	home := t.TempDir()
	execution, err := executor.Start(t.Context(), OperationSpec{
		OperationKind: "run.start", Provider: "pi", ExecutablePath: "/bin/pi",
		WorkingDirectory: t.TempDir(), TaskID: "stalled-reasoning",
		Environment: map[string]string{"HOME": home, "PI_CODING_AGENT_DIR": filepath.Join(home, "pi-agent")},
		TenantID:    "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1", ScopeID: "scope-1",
	}, func(_ context.Context, event protocol.Event) error {
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return err
		}
		published <- payload
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	nextPublished := func(label string) map[string]any {
		t.Helper()
		select {
		case event := <-published:
			return event
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
			return nil
		}
	}

	messages <- native.Event{Kind: native.EventReasoning, Body: "The user wants a pelican"}
	first := nextPublished("untitled thinking status")
	if first["type"] != "status.changed" || first["status"] != "thinking" || first["title"] != nil {
		t.Fatalf("first event = %+v, want untitled thinking", first)
	}

	flushed := nextPublished("thinking title deadline")
	if flushed["type"] != "status.changed" || flushed["status"] != "thinking" || flushed["title"] != "The user wants a pelican" {
		t.Fatalf("flushed event = %+v, want single-line thinking title", flushed)
	}

	messages <- native.Event{
		Kind:         native.EventToolCall,
		InvocationID: "call-1",
		ToolName:     "bash",
		ActivityKind: native.ActivityCommand,
		Input:        map[string]any{"command": "ls"},
	}
	working := nextPublished("working status")
	called := nextPublished("tool.called")
	started := nextPublished("activity.started")
	if working["type"] != "status.changed" || working["status"] != "working" ||
		called["type"] != "tool.called" || started["type"] != "activity.started" {
		t.Fatalf("tool sequence = [%+v %+v %+v]", working, called, started)
	}

	close(messages)
	results <- native.Outcome{Status: "completed", Output: ""}
	close(results)
	if result := <-execution.Result; result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if len(published) != 0 {
		t.Fatalf("unexpected trailing events: %d", len(published))
	}
}

func TestExecutorReasoningDeadlineWhileStreaming(t *testing.T) {
	for _, keyed := range []bool{false, true} {
		t.Run(fmt.Sprintf("keyed=%t", keyed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := make(chan native.Event)
				results := make(chan native.Outcome, 1)
				published := make(chan map[string]any, 16)
				executor := Executor{
					RuntimeHomeRoot: t.TempDir(),
					NewBackend: func(string, native.Profile) (native.Runtime, error) {
						return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
					},
				}
				home := t.TempDir()
				execution, err := executor.Start(t.Context(), OperationSpec{
					OperationKind: "run.start", Provider: "pi", ExecutablePath: "/bin/pi",
					WorkingDirectory: t.TempDir(), TaskID: "streaming-reasoning",
					Environment: map[string]string{"HOME": home, "PI_CODING_AGENT_DIR": filepath.Join(home, "pi-agent")},
					TenantID:    "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1", ScopeID: "scope-1",
				}, func(_ context.Context, event protocol.Event) error {
					var payload map[string]any
					if err := json.Unmarshal(event.Payload, &payload); err != nil {
						return err
					}
					published <- payload
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}

				fragment := native.Event{Kind: native.EventReasoning, Body: "Checking"}
				if keyed {
					index := 1
					fragment.ID = "summary"
					fragment.SummaryIndex = &index
				}
				messages <- fragment
				first := <-published
				if first["status"] != "thinking" || first["title"] != nil {
					t.Fatalf("first = %v", first)
				}
				fragment.Body = "."
				for range 5 {
					time.Sleep(reasoningFlushDelay / 6)
					messages <- fragment
					synctest.Wait()
					if len(published) != 0 {
						t.Fatal("early title")
					}
				}
				time.Sleep(reasoningFlushDelay / 6)
				synctest.Wait()
				select {
				case status := <-published:
					if status["title"] != "Checking....." {
						t.Fatalf("title = %v", status)
					}
				default:
					t.Fatal("continuous deltas postponed the deadline")
				}
				messages <- fragment
				close(messages)
				results <- native.Outcome{Status: "completed"}
				if result := <-execution.Result; result.Status != "completed" || len(published) != 0 {
					t.Fatalf("result=%+v, repeated titles=%d", result, len(published))
				}
			})
		})
	}
}

func TestExecutorPiSyncsManagedCompactionBeforeDigestAndLeavesPersonalUntouched(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "localmodels", "state")
	managedAgentDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi", "agent")
	if err := os.MkdirAll(managedAgentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managedAgentDir, "settings.json"), []byte(`{"defaultModel":"qwen"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var capturedProfiles []native.Profile
	executor := Executor{
		RuntimeHomeRoot: t.TempDir(),
		ManagedPiRoots:  func() []string { return []string{stateDir} },
		NewBackend: func(_ string, profile native.Profile) (native.Runtime, error) {
			capturedProfiles = append(capturedProfiles, profile)
			messages := make(chan native.Event)
			results := make(chan native.Outcome, 1)
			close(messages)
			results <- native.Outcome{Status: "completed"}
			close(results)
			return fakeBackend{session: &native.Run{Events: messages, Outcome: results}}, nil
		},
	}

	specFor := func(env map[string]string, contextWindow int) OperationSpec {
		return OperationSpec{
			OperationKind: "run.start", Provider: "pi", ExecutablePath: "/bin/pi",
			Model: "local-llama/qwen", ContextWindow: contextWindow,
			WorkingDirectory: t.TempDir(), TaskID: fmt.Sprintf("task-%d", len(capturedProfiles)+1),
			Environment: env,
			TenantID:    "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1", ScopeID: "scope-1",
		}
	}
	runWithEnv := func(env map[string]string, contextWindow int, syncFirst bool) native.Profile {
		spec := specFor(env, contextWindow)
		if syncFirst {
			executor.SyncPiCompactionSettings(spec)
		}
		execution, err := executor.Start(t.Context(), spec, func(context.Context, protocol.Event) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if result := <-execution.Result; result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		return capturedProfiles[len(capturedProfiles)-1]
	}

	env := map[string]string{"HOME": root, "PI_CODING_AGENT_DIR": managedAgentDir}
	// Start alone stays read-only and does not mutate settings.json.
	_ = runWithEnv(env, 16384, false)
	rawBeforeSync, err := os.ReadFile(filepath.Join(managedAgentDir, "settings.json"))
	if err != nil || string(rawBeforeSync) != `{"defaultModel":"qwen"}` {
		t.Fatalf("Start unexpectedly modified settings.json: %q (%v)", rawBeforeSync, err)
	}

	first := runWithEnv(env, 16384, true)
	second := runWithEnv(env, 16384, true)
	if first.PiConfigDigest != second.PiConfigDigest {
		t.Fatalf("PiConfigDigest changed across identical turns: %s vs %s", first.PiConfigDigest, second.PiConfigDigest)
	}
	rawManaged, err := os.ReadFile(filepath.Join(managedAgentDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawManaged, &doc); err != nil {
		t.Fatal(err)
	}
	override := doc["compaction"].(map[string]any)["modelOverrides"].(map[string]any)["local-llama/qwen"].(map[string]any)
	if override["reserveTokens"] != float64(6144) || override["keepRecentTokens"] != float64(2048) {
		t.Fatalf("managed override = %+v, want (6144, 2048)", override)
	}

	// Custom ManagedPiRoots overrides allow verified legacy directories while
	// still refusing unverified directories outside those roots.
	legacyRoot := filepath.Join(root, "legacy-share", "tools")
	legacyAgentDir := filepath.Join(legacyRoot, "gateway-home", ".pi", "agent")
	if err := os.MkdirAll(legacyAgentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyAgentDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unverifiedDir := filepath.Join(root, "other", "localmodels", "tools", "gateway-home", ".pi", "agent")
	if err := os.MkdirAll(unverifiedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unverifiedDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyExecutor := Executor{
		ManagedPiRoots: func() []string {
			return []string{stateDir, legacyRoot}
		},
	}
	legacyExecutor.SyncPiCompactionSettings(specFor(map[string]string{"PI_CODING_AGENT_DIR": legacyAgentDir}, 32768))
	rawLegacy, err := os.ReadFile(filepath.Join(legacyAgentDir, "settings.json"))
	if err != nil || !strings.Contains(string(rawLegacy), "8192") {
		t.Fatalf("expected verified legacy root to sync, got %q (%v)", rawLegacy, err)
	}
	legacyExecutor.SyncPiCompactionSettings(specFor(map[string]string{"PI_CODING_AGENT_DIR": unverifiedDir}, 32768))
	rawUnverified, err := os.ReadFile(filepath.Join(unverifiedDir, "settings.json"))
	if err != nil || string(rawUnverified) != `{}` {
		t.Fatalf("unverified directory modified: %q (%v)", rawUnverified, err)
	}

	// A personal ~/.pi/agent directory is never modified, and Pi never falls back
	// to HOME when PI_CODING_AGENT_DIR is omitted.
	personalDir := filepath.Join(root, "user-home", ".pi", "agent")
	if err := os.MkdirAll(personalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const personalOriginal = `{"defaultModel":"claude-sonnet"}`
	if err := os.WriteFile(filepath.Join(personalDir, "settings.json"), []byte(personalOriginal), 0o600); err != nil {
		t.Fatal(err)
	}
	executor.SyncPiCompactionSettings(specFor(map[string]string{"HOME": filepath.Join(root, "user-home")}, 16384))
	if _, err := executor.Start(t.Context(), specFor(map[string]string{"HOME": filepath.Join(root, "user-home")}, 16384), func(context.Context, protocol.Event) error { return nil }); err == nil {
		t.Fatal("Start succeeded without PI_CODING_AGENT_DIR; expected managed profile requirement error")
	}
	_ = runWithEnv(map[string]string{"HOME": filepath.Join(root, "user-home"), "PI_CODING_AGENT_DIR": personalDir}, 16384, true)
	rawPersonal, err := os.ReadFile(filepath.Join(personalDir, "settings.json"))
	if err != nil || string(rawPersonal) != personalOriginal {
		t.Fatalf("personal settings.json changed to %q (%v)", rawPersonal, err)
	}

	// SyncPiCompactionSettings delegates writes through WithPiSettingsSync so a
	// skipped callback writes nothing and an invoked callback updates overrides.
	allowSync := false
	syncCalls := 0
	guardedExecutor := Executor{
		ManagedPiRoots: func() []string { return []string{stateDir} },
		WithPiSettingsSync: func(fn func()) {
			syncCalls++
			if allowSync {
				fn()
			}
		},
	}
	guardedExecutor.SyncPiCompactionSettings(specFor(env, 65536))
	if syncCalls != 1 {
		t.Fatalf("WithPiSettingsSync calls = %d, want 1", syncCalls)
	}
	rawGuarded, err := os.ReadFile(filepath.Join(managedAgentDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawGuarded, &doc); err != nil {
		t.Fatal(err)
	}
	override = doc["compaction"].(map[string]any)["modelOverrides"].(map[string]any)["local-llama/qwen"].(map[string]any)
	if override["reserveTokens"] != float64(6144) || override["keepRecentTokens"] != float64(2048) {
		t.Fatalf("blocked sync mutated override to %+v, want (6144, 2048)", override)
	}
	allowSync = true
	guardedExecutor.SyncPiCompactionSettings(specFor(env, 65536))
	if syncCalls != 2 {
		t.Fatalf("WithPiSettingsSync calls = %d, want 2", syncCalls)
	}
	rawUnblocked, err := os.ReadFile(filepath.Join(managedAgentDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawUnblocked, &doc); err != nil {
		t.Fatal(err)
	}
	override = doc["compaction"].(map[string]any)["modelOverrides"].(map[string]any)["local-llama/qwen"].(map[string]any)
	if override["reserveTokens"] != float64(16384) || override["keepRecentTokens"] != float64(21845) {
		t.Fatalf("unblocked sync override = %+v, want (16384, 21845)", override)
	}
}

func TestExecutorRespondingAndRemoteReviewBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		messages := make(chan native.Event)
		results := make(chan native.Outcome, 1)
		published := make(chan map[string]any, 16)
		specs := make(chan native.RunSpec, 1)
		executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
			return fakeBackend{session: &native.Run{Events: messages, Outcome: results}, onExecute: func(spec native.RunSpec) { specs <- spec }}, nil
		}}
		execution, err := executor.Start(t.Context(), OperationSpec{Provider: "claude", ExecutablePath: "/bin/claude", WorkingDirectory: t.TempDir(), TaskID: "reviewed", OperationKind: "run.start", PermissionReview: true, StopHook: true}, func(_ context.Context, e protocol.Event) error {
			var payload map[string]any
			if err := json.Unmarshal(e.Payload, &payload); err != nil {
				return err
			}
			published <- payload
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := <-specs
		messages <- native.Event{Kind: native.EventStatus, TurnID: "turn"}
		<-published
		messages <- native.Event{Kind: native.EventResponding}
		synctest.Wait()
		time.Sleep(respondingDelay)
		start := <-published
		if start["title"] != "responding" {
			t.Fatal(start)
		}
		for _, title := range []string{"permission_review", "stop_review"} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if title == "stop_review" {
					spec.StopHook(t.Context(), native.StopHookRequest{})
					return
				}
				spec.PermissionReviewer.Review(t.Context(), permission.Request{Action: permission.Action{Tool: "Bash", Command: "git push"}})
			}()
			synctest.Wait()
			var phaseID, requestID string
			closedTyping := false
			for len(published) > 0 {
				e := <-published
				switch e["type"] {
				case "human_interaction.requested":
					requestID = e["request"].(map[string]any)["request_id"].(string)
				case "activity.started":
					if e["title"] != title || e["kind"] != "review" {
						t.Fatal(e)
					}
					phaseID = e["activity_id"].(string)
				case "activity.finished":
					closedTyping = e["activity_id"] == start["activity_id"] && e["outcome"] == "succeeded"
				default:
					t.Fatal(e)
				}
			}
			if phaseID == "" || requestID == "" || (title == "permission_review" && !closedTyping) {
				t.Fatal(title, phaseID, requestID)
			}
			answer, outcome := `{"action":"allow"}`, "succeeded"
			if title == "permission_review" {
				answer, outcome = `{"decision":"deny"}`, "declined"
			}
			if err := execution.Respond(t.Context(), requestID, json.RawMessage(answer)); err != nil {
				t.Fatal(err)
			}
			<-done
			finish := <-published
			if finish["type"] != "activity.finished" || finish["activity_id"] != phaseID || finish["outcome"] != outcome {
				t.Fatal(finish)
			}
		}
		close(messages)
		results <- native.Outcome{Status: "completed"}
		if result := <-execution.Result; result.Status != "completed" || len(published) != 0 {
			t.Fatal(result, len(published))
		}
	})
}

func TestExecutorSuppressesFinishesAfterUndeliveredStart(t *testing.T) {
	turn := native.Event{Kind: native.EventStatus, TurnID: "turn"}
	compaction := native.Event{Kind: native.EventCompaction}
	for _, tc := range []struct {
		name   string
		events []native.Event
	}{
		{"pending at teardown", []native.Event{turn, compaction}},
		{"paired prestart outcome", []native.Event{compaction, {Kind: native.EventCompaction, Status: "failed"}, turn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return fakeBackend{session: finishedRun(native.Outcome{Status: "aborted"}, tc.events...)}, nil
			}}
			starts, finishes := 0, 0
			execution, err := executor.Start(t.Context(), OperationSpec{Provider: "claude", ExecutablePath: "/bin/claude", WorkingDirectory: t.TempDir(), TaskID: "compaction", OperationKind: "run.start"}, func(_ context.Context, event protocol.Event) error {
				var payload map[string]any
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					return err
				}
				switch payload["type"] {
				case "activity.started":
					starts++
					return errors.New("event ledger full")
				case "activity.finished":
					finishes++
					return errors.New("unexpected finish")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if result := <-execution.Result; result.Status != "failed" || starts != 1 || finishes != 0 {
				t.Fatalf("result = %+v, start attempts = %d, finish attempts = %d", result, starts, finishes)
			}
		})
	}
}

func TestExecutorRetriesUndeliveredPhaseFinishOnTeardown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	executor := Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
		return fakeBackend{session: finishedRun(native.Outcome{Status: "aborted"},
			native.Event{Kind: native.EventStatus, TurnID: "turn"},
			native.Event{Kind: native.EventCompaction},
			native.Event{Kind: native.EventCompaction, Status: "succeeded"},
		)}, nil
	}}
	var phaseID string
	var attempts, delivered int
	execution, err := executor.Start(ctx, OperationSpec{Provider: "claude", ExecutablePath: "/bin/claude", WorkingDirectory: t.TempDir(), TaskID: "cleanup", OperationKind: "run.start"}, func(emitCtx context.Context, event protocol.Event) error {
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return err
		}
		switch payload["type"] {
		case "activity.started":
			phaseID = payload["activity_id"].(string)
			cancel()
		case "activity.finished":
			if payload["activity_id"] != phaseID || payload["outcome"] != "succeeded" {
				t.Errorf("unexpected finish: %v", payload)
			}
			attempts++
			if err := emitCtx.Err(); err != nil {
				return err
			}
			delivered++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := <-execution.Result
	if result.Status != "failed" || phaseID == "" || attempts != 2 || delivered != 1 {
		t.Fatalf("result = %+v, phase = %q, finish attempts = %d, delivered = %d", result, phaseID, attempts, delivered)
	}
}
