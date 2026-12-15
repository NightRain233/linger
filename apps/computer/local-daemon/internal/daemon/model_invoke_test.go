package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
)

// fakeModelInvoker holds each call until release or cancellation.
type fakeModelInvoker struct {
	mu              sync.Mutex
	started         chan provider.ModelInvokeRequest
	release         chan struct{}
	requests        []provider.ModelInvokeRequest
	results         []provider.ModelInvokeResult
	deltas          []string
	statefulSession bool
}

func newFakeModelInvoker() *fakeModelInvoker {
	return &fakeModelInvoker{started: make(chan provider.ModelInvokeRequest, 8), release: make(chan struct{})}
}

func (f *fakeModelInvoker) Close() {}

func (f *fakeModelInvoker) Invoke(ctx context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
	f.mu.Lock()
	f.requests = append(f.requests, request)
	f.mu.Unlock()
	f.started <- request
	select {
	case <-f.release:
		if request.OnDelta != nil {
			for _, chunk := range f.deltas {
				request.OnDelta(chunk)
			}
		}
		f.mu.Lock()
		var scripted *provider.ModelInvokeResult
		if len(f.results) > 0 {
			next := f.results[0]
			f.results = f.results[1:]
			scripted = &next
		}
		f.mu.Unlock()
		if scripted != nil {
			return *scripted
		}
		return provider.ModelInvokeResult{
			Outcome: provider.ModelInvokeCompleted, Text: `{"answer":"ok"}`, Model: "fixture-model", RuntimeVersion: "0.166.0",
			Usage:           &provider.ModelInvokeUsage{InputTokens: 10, CachedInputTokens: 2, OutputTokens: 3},
			StatefulSession: f.statefulSession,
		}
	case <-ctx.Done():
		return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled, Reason: "Model invocation was canceled"}
	}
}

func (f *fakeModelInvoker) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeModelInvoker) lastRequest() provider.ModelInvokeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func modelInvokeFixture(t *testing.T, invoker ModelInvoker) (*Daemon, *fakeStream) {
	t.Helper()
	stream := &fakeStream{}
	d, err := newTestDaemon(t, Options{
		ComputerID: "computer-1", ControlPlane: fakeControlPlane{stream: stream}, IdentityStore: fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Tests never touch the real network; a failed call finds it reachable
	// unless the test says otherwise.
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)
	return d, stream
}

func modelInvokeCommand(invokeID string, payload map[string]any) protocol.Command {
	body := map[string]any{
		"invoke_id": invokeID, "mode": "structured", "reasoning_effort": "low", "instructions": "Answer.",
		"input": "Question", "output_schema": map[string]any{"type": "object"}, "timeout_ms": 30000,
	}
	for key, value := range payload {
		body[key] = value
	}
	return protocol.Command{
		Type: protocol.CommandModelInvoke, CommandID: "command-" + invokeID, ProtocolVersion: "1.2",
		RunnerID: "computer-1", ConnectionEpoch: 1, TenantID: "tenant-1", OwnerActorID: "owner-1", AgentID: "agent-1",
		RuntimeType: "codex", Payload: mustJSON(body),
	}
}

func waitForModelInvoked(t *testing.T, stream *fakeStream, invokeID string) map[string]any {
	t.Helper()
	watchdog := time.After(5 * time.Second)
	for {
		for _, event := range stream.snapshotEvents() {
			var payload map[string]any
			_ = json.Unmarshal(event.Payload, &payload)
			if event.Type == protocol.EventModelInvoked && payload["invoke_id"] == invokeID {
				return payload
			}
		}
		select {
		case <-watchdog:
			t.Fatalf("no model.invoked for %s", invokeID)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestModelInvokeRunsTheCallAndReportsItsResult(t *testing.T) {
	for _, runtime := range []string{"codex", "pi", "antigravity"} {
		t.Run(runtime, func(t *testing.T) {
			invoker := newFakeModelInvoker()
			d, stream := modelInvokeFixture(t, invoker)
			command := modelInvokeCommand("invoke-1", map[string]any{"session_key": "permission-review:abc"})
			command.RuntimeType = runtime
			if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
				t.Fatal(err)
			}
			request := <-invoker.started
			if request.RuntimeType != runtime || request.Mode != "structured" || request.ReasoningEffort != "low" ||
				request.Instructions != "Answer." || request.Input != "Question" || string(request.OutputSchema) != `{"type":"object"}` ||
				request.Timeout != 30*time.Second || request.SessionKey != "permission-review:abc" {
				t.Fatalf("request = %+v", request)
			}
			close(invoker.release)
			payload := waitForModelInvoked(t, stream, "invoke-1")
			if payload["outcome"] != "completed" || payload["text"] != `{"answer":"ok"}` || payload["model"] != "fixture-model" ||
				payload["runtime_version"] != "0.166.0" || payload["command_id"] != "command-invoke-1" || payload["runner_id"] != "computer-1" ||
				payload["reason"] != nil {
				t.Fatalf("payload = %v", payload)
			}
			usage, _ := payload["usage"].(map[string]any)
			if usage["input_tokens"] != float64(10) || usage["cached_input_tokens"] != float64(2) || usage["output_tokens"] != float64(3) {
				t.Fatalf("usage = %v", usage)
			}
		})
	}
}

func TestModelInvokeRunsEveryCallItReceives(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	// The Agent Service's scheduler bounds concurrency; the Daemon has no cap.
	running := make([]string, 0, 5)
	for index := range 5 {
		id := fmt.Sprintf("invoke-%d", index+1)
		if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand(id, nil)); err != nil {
			t.Fatal(err)
		}
		<-invoker.started
		running = append(running, id)
	}
	close(invoker.release)
	for _, id := range running {
		if payload := waitForModelInvoked(t, stream, id); payload["outcome"] != "completed" {
			t.Fatalf("%s payload = %v", id, payload)
		}
	}
	if invoker.calls() != len(running) {
		t.Fatalf("calls = %d", invoker.calls())
	}
}

func TestActiveModelInvokeCountTracksInFlightCalls(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	if got := d.ActiveModelInvokeCount(); got != 0 {
		t.Fatalf("initial active model invokes = %d", got)
	}
	for _, id := range []string{"invoke-a", "invoke-b"} {
		if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand(id, nil)); err != nil {
			t.Fatal(err)
		}
		<-invoker.started
	}
	if got := d.ActiveModelInvokeCount(); got != 2 {
		t.Fatalf("in-flight active model invokes = %d", got)
	}
	if got := d.ActiveOperationCount(); got != 0 {
		t.Fatalf("model invokes must not count as active operations, got %d", got)
	}
	cancel := protocol.Command{
		Type: protocol.CommandModelInvokeCancel, CommandID: "cancel-invoke-a", RunnerID: "computer-1", ConnectionEpoch: 1,
		Payload: mustJSON(map[string]any{"invoke_id": "invoke-a", "reason": "scheduler_yield"}),
	}
	if err := d.cancelModelInvoke(cancel); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-a"); payload["outcome"] != "canceled" {
		t.Fatalf("payload = %v", payload)
	}
	if got := d.ActiveModelInvokeCount(); got != 1 {
		t.Fatalf("remaining active model invokes = %d", got)
	}
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-b"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
	d.WaitForOperations()
	if got := d.ActiveModelInvokeCount(); got != 0 {
		t.Fatalf("final active model invokes = %d", got)
	}
}

func TestModelInvokeIsCanceledByDisconnectAndDrain(t *testing.T) {
	for name, stop := range map[string]func(*Daemon, context.CancelFunc){
		"connection lost": func(_ *Daemon, cancelConnection context.CancelFunc) { cancelConnection() },
		"connection cleanup": func(d *Daemon, _ context.CancelFunc) {
			d.cancelModelInvokes("connection_lost")
		},
		"drain": func(d *Daemon, _ context.CancelFunc) { d.Drain(); d.WaitForOperations() },
	} {
		t.Run(name, func(t *testing.T) {
			invoker := newFakeModelInvoker()
			d, stream := modelInvokeFixture(t, invoker)
			connectionCtx, cancelConnection := context.WithCancel(context.Background())
			defer cancelConnection()
			if err := d.handleModelInvoke(connectionCtx, stream, modelInvokeCommand("invoke-stop", nil)); err != nil {
				t.Fatal(err)
			}
			<-invoker.started
			stop(d, cancelConnection)
			payload := waitForModelInvoked(t, stream, "invoke-stop")
			if payload["outcome"] != "canceled" || payload["text"] != nil {
				t.Fatalf("payload = %v", payload)
			}
			d.WaitForOperations()
			if len(d.modelInvokes) != 0 {
				t.Fatalf("in-flight calls = %v", d.modelInvokes)
			}
		})
	}
}

func TestModelInvokeCancelStopsOnlyThatCall(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	for _, id := range []string{"invoke-keep", "invoke-yield"} {
		if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand(id, nil)); err != nil {
			t.Fatal(err)
		}
		<-invoker.started
	}
	cancel := func(id string) protocol.Command {
		return protocol.Command{
			Type: protocol.CommandModelInvokeCancel, CommandID: "cancel-" + id, RunnerID: "computer-1", ConnectionEpoch: 1,
			Payload: mustJSON(map[string]any{"invoke_id": id, "reason": "scheduler_yield"}),
		}
	}
	if err := d.cancelModelInvoke(cancel("invoke-yield")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-yield"); payload["outcome"] != "canceled" {
		t.Fatalf("payload = %v", payload)
	}
	// A cancel that arrives after its call was answered does nothing.
	if err := d.cancelModelInvoke(cancel("invoke-yield")); err != nil {
		t.Fatal(err)
	}
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-keep"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
}

func TestModelInvokeRefusesWithoutRunningTheCall(t *testing.T) {
	for name, test := range map[string]struct {
		setup   func(*Daemon)
		payload map[string]any
		outcome string
	}{
		"draining":           {setup: func(d *Daemon) { d.draining = true }, outcome: "unavailable"},
		"locally stopped":    {setup: func(d *Daemon) { d.locallyStopped["agent-1"] = true }, outcome: "unavailable"},
		"structured without": {payload: map[string]any{"output_schema": nil}, outcome: "failed"},
		"unknown effort":     {payload: map[string]any{"reasoning_effort": "xhigh"}, outcome: "failed"},
		"text with files": {payload: map[string]any{
			"mode": "text", "workspace_files": []map[string]any{{"path": "a.md", "content_base64": "YQ=="}},
		}, outcome: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			invoker := newFakeModelInvoker()
			d, stream := modelInvokeFixture(t, invoker)
			if test.setup != nil {
				test.setup(d)
			}
			if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-refused", test.payload)); err != nil {
				t.Fatal(err)
			}
			if payload := waitForModelInvoked(t, stream, "invoke-refused"); payload["outcome"] != test.outcome || payload["reason"] == nil {
				t.Fatalf("payload = %v", payload)
			}
			if invoker.calls() != 0 {
				t.Fatal("a refused call ran")
			}
		})
	}
}

func TestModelInvokeWithoutAnInvokerAnswersRuntimeUnavailable(t *testing.T) {
	d, stream := modelInvokeFixture(t, nil)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-none", nil)); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-none"); payload["outcome"] != "runtime_unavailable" {
		t.Fatalf("payload = %v", payload)
	}
}

func TestModelInvokeCarriesWorkspaceFilesBothWays(t *testing.T) {
	invoker := &workspaceModelInvoker{}
	d, stream := modelInvokeFixture(t, invoker)
	command := modelInvokeCommand("invoke-files", map[string]any{
		"mode": "workspace", "output_schema": nil,
		"workspace_files": []map[string]any{{"path": "raw/a.md", "content_base64": "aGVsbG8="}},
	})
	if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
		t.Fatal(err)
	}
	payload := waitForModelInvoked(t, stream, "invoke-files")
	files, _ := payload["workspace_files"].([]any)
	if payload["outcome"] != "completed" || len(files) != 1 {
		t.Fatalf("payload = %v", payload)
	}
	file, _ := files[0].(map[string]any)
	if file["path"] != "pages/a.json" || file["content_base64"] != "e30=" {
		t.Fatalf("file = %v", file)
	}
	if len(invoker.request.WorkspaceFiles) != 1 || string(invoker.request.WorkspaceFiles[0].Content) != "hello" {
		t.Fatalf("request files = %+v", invoker.request.WorkspaceFiles)
	}
}

type workspaceModelInvoker struct{ request provider.ModelInvokeRequest }

func (w *workspaceModelInvoker) Close() {}

func (w *workspaceModelInvoker) Invoke(_ context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
	w.request = request
	return provider.ModelInvokeResult{
		Outcome: provider.ModelInvokeCompleted, Text: "",
		WorkspaceFiles: []provider.ModelInvokeFile{{Path: "pages/a.json", Content: []byte("{}")}},
	}
}

// A reply within the text and tree bounds can still encode past the frame
// limit; it is reported as failed instead of closing the connection.
func TestModelInvokeDegradesAReplyLargerThanAFrame(t *testing.T) {
	invoker := &oversizedModelInvoker{}
	d, stream := modelInvokeFixture(t, invoker)
	d.modelInvokeUsageDetails.Store(true)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-big", map[string]any{"mode": "text", "output_schema": nil})); err != nil {
		t.Fatal(err)
	}
	payload := waitForModelInvoked(t, stream, "invoke-big")
	if payload["outcome"] != "failed" || payload["text"] != nil || payload["workspace_files"] != nil ||
		!strings.Contains(fmt.Sprint(payload["reason"]), "frame limit") {
		t.Fatalf("payload outcome = %v reason = %v", payload["outcome"], payload["reason"])
	}
	if payload["model"] != "claude-sonnet-4-6" {
		t.Fatalf("model lost on oversized fallback: %v", payload["model"])
	}
	usage, ok := payload["usage"].(map[string]any)
	if !ok || usage["input_tokens"] != float64(500) || usage["cached_input_tokens"] != float64(300) ||
		usage["cache_write_input_tokens"] != float64(50) || usage["output_tokens"] != float64(40) ||
		usage["input_includes_cached"] != true {
		t.Fatalf("usage lost on oversized fallback: %v", payload["usage"])
	}
	for _, event := range stream.snapshotEvents() {
		if len(event.Payload) > transport.MaxFrameBytes {
			t.Fatalf("sent a %d byte frame", len(event.Payload))
		}
	}
}

type oversizedModelInvoker struct{}

func (oversizedModelInvoker) Close() {}

func (oversizedModelInvoker) Invoke(context.Context, provider.ModelInvokeRequest) provider.ModelInvokeResult {
	// Control characters escape to six bytes each in JSON.
	text := strings.Repeat("\x01", provider.ModelInvokeMaxTextBytes)
	files := []provider.ModelInvokeFile{{Path: "pages/a.json", Content: make([]byte, provider.ModelInvokeMaxWorkspaceBytes)}}
	return provider.ModelInvokeResult{
		Outcome: provider.ModelInvokeCompleted,
		Model:   "claude-sonnet-4-6",
		Usage: &provider.ModelInvokeUsage{
			InputTokens:           500,
			CachedInputTokens:     300,
			CacheWriteInputTokens: 50,
			OutputTokens:          40,
			ReasoningTokens:       10,
		},
		Text:           text,
		WorkspaceFiles: files,
	}
}

// stoppedModelInvoker answers every call as a session call that stopped early.
type stoppedModelInvoker struct {
	request chan provider.ModelInvokeRequest
}

func (s stoppedModelInvoker) Close() {}

func (s stoppedModelInvoker) Invoke(_ context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
	s.request <- request
	return provider.ModelInvokeResult{Outcome: provider.ModelInvokeOutputLimited, Reason: "Model reply exceeded its output limit", Text: `{"actions":[{"p`}
}

func TestModelInvokeCarriesTheCapAndWhatAStoppedCallStreamed(t *testing.T) {
	invoker := stoppedModelInvoker{request: make(chan provider.ModelInvokeRequest, 1)}
	d, stream := modelInvokeFixture(t, invoker)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-1", map[string]any{"max_output_chars": 24000})); err != nil {
		t.Fatal(err)
	}
	if request := <-invoker.request; request.MaxOutputChars != 24000 {
		t.Fatalf("request = %+v", request)
	}
	payload := waitForModelInvoked(t, stream, "invoke-1")
	if payload["outcome"] != "output_limited" || payload["text"] != `{"actions":[{"p` || payload["reason"] != "Model reply exceeded its output limit" || payload["usage"] != nil {
		t.Fatalf("payload = %v", payload)
	}
}

// failingModelInvoker answers every call as failed with a fixed reason.
type failingModelInvoker struct{ reason string }

func (f failingModelInvoker) Close() {}

func (f failingModelInvoker) Invoke(context.Context, provider.ModelInvokeRequest) provider.ModelInvokeResult {
	return provider.ModelInvokeResult{Outcome: provider.ModelInvokeFailed, Reason: f.reason}
}

// modelInvokeLogLines records the runner.model.invoke lines with the given phase.
func modelInvokeLogLines(t *testing.T) func(phase string) []map[string]any {
	t.Helper()
	buffer := &bytes.Buffer{}
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(lockedWriter{mu: &mu, w: buffer}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func(phase string) []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		var lines []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "runner.model.invoke" && record["phase"] == phase {
				lines = append(lines, record)
			}
		}
		return lines
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestModelInvokeLogsARedactedTruncatedFailureReason(t *testing.T) {
	secret := "sk-" + strings.Repeat("A", 40)
	for name, test := range map[string]struct {
		reason string
		check  func(t *testing.T, logged string)
	}{
		"readable": {reason: "model_not_found: The model gpt-x does not exist", check: func(t *testing.T, logged string) {
			if logged != "model_not_found: The model gpt-x does not exist" {
				t.Fatalf("reason = %q", logged)
			}
		}},
		"credentials": {reason: "upstream 401 with key " + secret + " and Authorization: Bearer fixture-token", check: func(t *testing.T, logged string) {
			if strings.Contains(logged, secret) || strings.Contains(logged, "fixture-token") || !strings.Contains(logged, "[REDACTED]") {
				t.Fatalf("reason = %q", logged)
			}
		}},
		"long": {reason: strings.Repeat("é", 400), check: func(t *testing.T, logged string) {
			if logged != strings.Repeat("é", 300) {
				t.Fatalf("reason has %d runes", len([]rune(logged)))
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			lines := modelInvokeLogLines(t)
			d, stream := modelInvokeFixture(t, failingModelInvoker{reason: test.reason})
			if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-failed", nil)); err != nil {
				t.Fatal(err)
			}
			waitForModelInvoked(t, stream, "invoke-failed")
			failed := lines("failed")
			if len(failed) != 1 || failed[0]["invoke_id"] != "invoke-failed" {
				t.Fatalf("log lines = %v", failed)
			}
			logged, _ := failed[0]["reason"].(string)
			test.check(t, logged)
		})
	}
}

func TestModelInvokeLogsNoReasonForACompletedCall(t *testing.T) {
	lines := modelInvokeLogLines(t)
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-ok", nil)); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	close(invoker.release)
	waitForModelInvoked(t, stream, "invoke-ok")
	completed := lines("completed")
	if len(completed) != 1 {
		t.Fatalf("log lines = %v", completed)
	}
	if _, ok := completed[0]["reason"]; ok {
		t.Fatalf("completed line has a reason: %v", completed[0])
	}
}

func TestModelInvokePassesEffortThroughForProviderClamping(t *testing.T) {
	tests := []struct {
		name        string
		runtimeType string
		models      []provider.RuntimeModel
		requested   string
	}{
		{
			name:        "codex passes requested effort through for provider clamping",
			runtimeType: "codex",
			models: []provider.RuntimeModel{{
				ID:                     "gpt-5.1-codex",
				Label:                  "GPT-5.1 Codex",
				AllowedReasoningEffort: []string{"low", "medium", "high"},
				DefaultReasoningEffort: "medium",
				IsDefault:              true,
			}},
			requested: "none",
		},
		{
			name:        "claude passes requested effort through for provider clamping",
			runtimeType: "claude",
			models: []provider.RuntimeModel{{
				ID:                     "claude-sonnet",
				Label:                  "Claude Sonnet",
				AllowedReasoningEffort: []string{"low", "medium", "high"},
				IsDefault:              true,
			}},
			requested: "none",
		},
		{
			name:        "antigravity passes requested effort through for live ACP clamping",
			runtimeType: "antigravity",
			models: []provider.RuntimeModel{{
				ID:                     "gemini-pro",
				Label:                  "Gemini Pro",
				AllowedReasoningEffort: []string{"low", "high"},
				DefaultReasoningEffort: "low",
				IsDefault:              true,
			}},
			requested: "none",
		},
		{
			name:        "pi passes requested effort through for live get_state clamping",
			runtimeType: "pi",
			models: []provider.RuntimeModel{{
				ID:                     "localmodels/Spark-X2.6-4B-Q8_0",
				Label:                  "Spark-X2.6-4B-Q8_0",
				AllowedReasoningEffort: []string{"low", "high"},
				DefaultReasoningEffort: "high",
				IsDefault:              true,
			}},
			requested: "medium",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			invoker := newFakeModelInvoker()
			stream := &fakeStream{}
			diagnostics := mustJSON([]provider.RuntimeDiagnostic{{
				Type:   tc.runtimeType,
				Status: "ready",
				Models: tc.models,
			}})
			d, err := newTestDaemon(t, Options{
				ComputerID:         "computer-1",
				ControlPlane:       fakeControlPlane{stream: stream},
				IdentityStore:      fakeStore{},
				OperationResolver:  prepareOperationResolver{workingDirectory: t.TempDir()},
				ModelInvoker:       invoker,
				Runtimes:           []string{tc.runtimeType},
				RuntimeDiagnostics: diagnostics,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(d.WaitForOperations)

			command := modelInvokeCommand("invoke-effort", map[string]any{"reasoning_effort": tc.requested})
			command.RuntimeType = tc.runtimeType
			if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
				t.Fatal(err)
			}
			request := <-invoker.started
			if request.ReasoningEffort != tc.requested {
				t.Fatalf("forwarded ReasoningEffort = %q; want %q", request.ReasoningEffort, tc.requested)
			}
			close(invoker.release)
			if payload := waitForModelInvoked(t, stream, "invoke-effort"); payload["outcome"] != "completed" {
				t.Fatalf("payload = %v", payload)
			}
		})
	}
}

type fixedOutcomeModelInvoker struct {
	result provider.ModelInvokeResult
}

func (f fixedOutcomeModelInvoker) Close() {}

func (f fixedOutcomeModelInvoker) Invoke(context.Context, provider.ModelInvokeRequest) provider.ModelInvokeResult {
	return f.result
}

func TestModelInvokeOutcomesFollowWelcomeServiceFeature(t *testing.T) {
	cases := []struct {
		name            string
		result          provider.ModelInvokeResult
		featureAccepted bool
		byokConcurrency bool
		wantOutcome     string
	}{
		{
			name:            "context_too_long downgrades for legacy service",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeContextTooLong, Reason: "prompt too long"},
			featureAccepted: false,
			wantOutcome:     provider.ModelInvokeFailed,
		},
		{
			name:            "context_too_long passes through when service accepts model_invoke_outcomes",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeContextTooLong, Reason: "prompt too long"},
			featureAccepted: true,
			wantOutcome:     provider.ModelInvokeContextTooLong,
		},
		{
			name:            "unsupported downgrades for legacy service",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnsupported, Reason: "Pi background calls do not run file tools"},
			featureAccepted: false,
			wantOutcome:     provider.ModelInvokeRuntimeUnavailable,
		},
		{
			name:            "unsupported passes through when service accepts model_invoke_outcomes",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeUnsupported, Reason: "Pi background calls do not run file tools"},
			featureAccepted: true,
			wantOutcome:     provider.ModelInvokeUnsupported,
		},
		{
			name:            "rate_limited downgrades to failed without byok_concurrency",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeRateLimited, Reason: "Pi background model request was rate limited"},
			featureAccepted: true,
			byokConcurrency: false,
			wantOutcome:     provider.ModelInvokeFailed,
		},
		{
			name:            "rate_limited passes through when service accepts byok_concurrency",
			result:          provider.ModelInvokeResult{Outcome: provider.ModelInvokeRateLimited, Reason: "Pi background model request was rate limited"},
			featureAccepted: true,
			byokConcurrency: true,
			wantOutcome:     provider.ModelInvokeRateLimited,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, stream := modelInvokeFixture(t, fixedOutcomeModelInvoker{result: tc.result})
			d.modelInvokeOutcomes.Store(tc.featureAccepted)
			d.byokConcurrency.Store(tc.byokConcurrency)
			if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-outcome", nil)); err != nil {
				t.Fatal(err)
			}
			payload := waitForModelInvoked(t, stream, "invoke-outcome")
			if payload["outcome"] != tc.wantOutcome {
				t.Fatalf("outcome = %v; want %q", payload["outcome"], tc.wantOutcome)
			}
		})
	}
}

// Pi may list the Computer's downloaded local models with none loaded; a
// model call, which names no model, is refused instead of starting Pi.
func TestModelInvokeRefusesAPiWithNoLoadedModel(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	d.modelInvokeUnready = func(runtimeType string) bool { return runtimeType == "pi" }
	command := modelInvokeCommand("invoke-pi", nil)
	command.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-pi"); payload["outcome"] != "runtime_unavailable" {
		t.Fatalf("payload = %v", payload)
	}
	if invoker.calls() != 0 {
		t.Fatalf("invoker calls = %d", invoker.calls())
	}
	// Another Runtime is unaffected.
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-codex", nil)); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-codex"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
}

// A Pi model call that names its model loads it on demand through the local
// model library, matching a Pi Run, even when no model was loaded yet.
func TestModelInvokeLoadsNamedPiLocalModelOnDemand(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	library := &fakeLocalModels{}
	d.localModels = library
	d.modelInvokeUnready = func(runtimeType string) bool { return runtimeType == "pi" }

	command := modelInvokeCommand("invoke-pi-named", map[string]any{"model": localRunModel})
	command.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-pi-named"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
	if len(library.ensured) != 1 || library.ensured[0] != localRunModel {
		t.Fatalf("EnsureLoaded calls = %v", library.ensured)
	}
	if got := invoker.lastRequest().Model; got != localRunModel {
		t.Fatalf("invoked model = %q, want %q", got, localRunModel)
	}

	// A load refusal surfaces as runtime_unavailable without starting Pi.
	library.ensureErr = &localmodels.LocalModelLoadError{Code: "LOAD_NO_ROOM", ModelID: "qwen3-4b:Q4_K_M"}
	failedCommand := modelInvokeCommand("invoke-pi-oom", map[string]any{"model": localRunModel})
	failedCommand.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, failedCommand); err != nil {
		t.Fatal(err)
	}
	payload := waitForModelInvoked(t, stream, "invoke-pi-oom")
	if payload["outcome"] != "runtime_unavailable" || !strings.Contains(payload["reason"].(string), "LOAD_NO_ROOM") {
		t.Fatalf("load failure payload = %v", payload)
	}
	if invoker.calls() != 1 {
		t.Fatalf("invoker calls = %d, want 1", invoker.calls())
	}

	// When the library manages a direct-Pi profile directory, model_invoke injects
	// PI_CODING_AGENT_DIR and normalizes legacy localmodels-library/ selectors.
	managedPiDir := t.TempDir()
	library.ensureErr = nil
	library.managedPiDir = managedPiDir
	managedCmd := modelInvokeCommand("invoke-pi-managed-dir", map[string]any{"model": localRunModel})
	managedCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, managedCmd); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	if payload := waitForModelInvoked(t, stream, "invoke-pi-managed-dir"); payload["outcome"] != "completed" {
		t.Fatalf("managed invoke payload = %v", payload)
	}
	req := invoker.lastRequest()
	if got := req.Environment["PI_CODING_AGENT_DIR"]; got != managedPiDir {
		t.Fatalf("model_invoke PI_CODING_AGENT_DIR = %q, want %q", got, managedPiDir)
	}
	if want := "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B-Q4_K_M"; req.Model != want {
		t.Fatalf("model_invoke normalized model = %q, want %q", req.Model, want)
	}
}

// Codex model invocations resolve the effective model (including config.toml)
// inside provider.ModelInvoker before clamping reasoning effort, so an omitted
// request model with a catalog default lacking "none" still preserves "none"
// when config.toml selects a supporting model.
func TestModelInvokeCodexResolvesConfigModelBeforeClampingEffort(t *testing.T) {
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("model = \"gpt-5.4\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	codexModels := []provider.RuntimeModel{
		{
			ID:                     "gpt-5.1-codex",
			Label:                  "GPT-5.1 Codex",
			AllowedReasoningEffort: []string{"low", "medium", "high"},
			DefaultReasoningEffort: "medium",
			IsDefault:              true,
		},
		{
			ID:                     "gpt-5.4",
			Label:                  "GPT-5.4",
			AllowedReasoningEffort: []string{"none", "low", "medium", "high"},
			DefaultReasoningEffort: "medium",
		},
	}

	var mu sync.Mutex
	var observedArgs []string
	invoker := provider.ModelInvoker{
		TempBase: filepath.Join(t.TempDir(), "invoke-tmp"),
		Lookup: func(_ context.Context, runtimeType string) (provider.ModelInvokeRuntime, bool, error) {
			return provider.ModelInvokeRuntime{
				ExecutablePath: "/fixture/codex",
				Version:        "0.166.0",
				DefaultModel:   "gpt-5.1-codex",
				Models:         codexModels,
				Environment:    map[string]string{"HOME": t.TempDir(), "CODEX_HOME": codexHome, "PATH": "/usr/bin"},
			}, runtimeType == "codex", nil
		},
		Run: func(_ context.Context, command *exec.Cmd) error {
			mu.Lock()
			observedArgs = append([]string(nil), command.Args...)
			mu.Unlock()
			outIdx := slices.Index(command.Args, "-o")
			if outIdx < 0 || outIdx+1 >= len(command.Args) {
				return fmt.Errorf("missing -o output path in args %q", command.Args)
			}
			return os.WriteFile(command.Args[outIdx+1], []byte(`{"answer":"ok"}`), 0o600)
		},
	}

	stream := &fakeStream{}
	d, err := newTestDaemon(t, Options{
		ComputerID:         "computer-1",
		ControlPlane:       fakeControlPlane{stream: stream},
		IdentityStore:      fakeStore{},
		OperationResolver:  prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelInvoker:       invoker,
		Runtimes:           []string{"codex"},
		RuntimeDiagnostics: mustJSON([]provider.RuntimeDiagnostic{{Type: "codex", Status: "ready", Models: codexModels}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-codex-config-none", map[string]any{
		"reasoning_effort": "none",
	})); err != nil {
		t.Fatal(err)
	}
	payload := waitForModelInvoked(t, stream, "invoke-codex-config-none")
	if payload["outcome"] != "completed" || payload["model"] != "gpt-5.4" {
		t.Fatalf("config.toml invoke payload = %v; want completed gpt-5.4", payload)
	}
	mu.Lock()
	args := slices.Clone(observedArgs)
	mu.Unlock()
	if !slices.Contains(args, `model_reasoning_effort="none"`) {
		t.Fatalf("args = %q; want model_reasoning_effort=\"none\" for config.toml model", args)
	}

	// Clearing config.toml falls back to catalog default ("gpt-5.1-codex") and clamps "none" to "low".
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-codex-default-clamp", map[string]any{
		"reasoning_effort": "none",
	})); err != nil {
		t.Fatal(err)
	}
	clampedPayload := waitForModelInvoked(t, stream, "invoke-codex-default-clamp")
	if clampedPayload["outcome"] != "completed" || clampedPayload["model"] != "gpt-5.1-codex" {
		t.Fatalf("default invoke payload = %v; want completed gpt-5.1-codex", clampedPayload)
	}
	mu.Lock()
	clampedArgs := slices.Clone(observedArgs)
	mu.Unlock()
	if !slices.Contains(clampedArgs, `model_reasoning_effort="low"`) {
		t.Fatalf("args = %q; want model_reasoning_effort=\"low\" for default model", clampedArgs)
	}
}

func TestModelInvokeAntigravityEffortValidationPassesThrough(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	// Stale diagnostics lacking "none" and "low" must not pre-clamp Antigravity before live ACP clamping runs.
	d.runtimeDiagnostics = mustJSON([]provider.RuntimeDiagnostic{{
		Type: "antigravity", Status: "ready",
		Models: []provider.RuntimeModel{
			{ID: "gemini-pro", IsDefault: true, AllowedReasoningEffort: []string{"high", "xhigh"}, DefaultReasoningEffort: "high"},
			{ID: "gemini-xhigh", AllowedReasoningEffort: []string{"xhigh"}, DefaultReasoningEffort: "xhigh"},
		},
	}})

	cmd := modelInvokeCommand("invoke-agy-none", map[string]any{"reasoning_effort": "none"})
	cmd.RuntimeType = "antigravity"
	if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-agy-none"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
	if got := invoker.lastRequest().ReasoningEffort; got != "none" {
		t.Fatalf("forwarded antigravity effort = %q, want none", got)
	}

	xhighCmd := modelInvokeCommand("invoke-agy-xhigh-model", map[string]any{"model": "gemini-xhigh", "reasoning_effort": "high"})
	xhighCmd.RuntimeType = "antigravity"
	if err := d.handleModelInvoke(context.Background(), stream, xhighCmd); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	if payload := waitForModelInvoked(t, stream, "invoke-agy-xhigh-model"); payload["outcome"] != "completed" {
		t.Fatalf("payload = %v", payload)
	}
	if got := invoker.lastRequest().ReasoningEffort; got != "high" {
		t.Fatalf("forwarded antigravity xhigh effort = %q, want high", got)
	}

	invalid := modelInvokeCommand("invoke-agy-bad-effort", map[string]any{"reasoning_effort": "minimal"})
	invalid.RuntimeType = "antigravity"
	if err := d.handleModelInvoke(context.Background(), stream, invalid); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-agy-bad-effort"); payload["outcome"] != "failed" {
		t.Fatalf("invalid effort payload = %v, want failed", payload)
	}
}

func TestModelInvokeWakeLocalModelFalseSkipsStandbyWithoutWaking(t *testing.T) {
	invoker := newFakeModelInvoker()
	d, stream := modelInvokeFixture(t, invoker)
	library := &fakeLocalModels{
		standby:       map[string]bool{localRunModel: true},
		loadedHealthy: map[string]bool{localRunModel: false},
	}
	d.localModels = library

	command := modelInvokeCommand("invoke-bg-standby", map[string]any{
		"model":            localRunModel,
		"wake_local_model": false,
	})
	command.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, command); err != nil {
		t.Fatal(err)
	}
	payload := waitForModelInvoked(t, stream, "invoke-bg-standby")
	if payload["outcome"] != "unavailable" || payload["reason"] != "Local model is on standby" {
		t.Fatalf("payload = %v, want unavailable standby", payload)
	}
	if len(library.ensured) != 0 {
		t.Fatalf("wake_local_model=false called EnsureLoaded: %v", library.ensured)
	}
	if invoker.calls() != 0 {
		t.Fatalf("invoker calls = %d, want 0", invoker.calls())
	}
	d.WaitForOperations()
	library.mu.Lock()
	standbyActive := library.activeLeases[localRunModel]
	standbyReleases := library.leaseReleases
	library.mu.Unlock()
	if standbyActive != 0 || standbyReleases != 1 {
		t.Fatalf("after standby refusal: active=%d releases=%d, want 0 and 1", standbyActive, standbyReleases)
	}

	// Once loaded and healthy, wake_local_model=false runs and holds a lease without calling EnsureLoaded.
	library.standby[localRunModel] = false
	library.loadedHealthy[localRunModel] = true
	loadedCommand := modelInvokeCommand("invoke-bg-loaded", map[string]any{
		"model":            localRunModel,
		"wake_local_model": false,
	})
	loadedCommand.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, loadedCommand); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	library.mu.Lock()
	activeWhileRunning := library.activeLeases[localRunModel]
	library.mu.Unlock()
	if activeWhileRunning != 1 {
		t.Fatalf("active lease count during invoke = %d, want 1", activeWhileRunning)
	}
	close(invoker.release)
	if payload := waitForModelInvoked(t, stream, "invoke-bg-loaded"); payload["outcome"] != "completed" {
		t.Fatalf("loaded bg payload = %v", payload)
	}
	d.WaitForOperations()
	library.mu.Lock()
	activeAfter := library.activeLeases[localRunModel]
	releases := library.leaseReleases
	library.mu.Unlock()
	if activeAfter != 0 || releases != standbyReleases+1 {
		t.Fatalf("after invoke: active=%d releases=%d, want 0 and %d", activeAfter, releases, standbyReleases+1)
	}
	if len(library.ensured) != 0 {
		t.Fatalf("wake_local_model=false called EnsureLoaded: %v", library.ensured)
	}
}

func TestSendModelInvokedUsageOutcomesAndFeatureGate(t *testing.T) {
	d, stream := modelInvokeFixture(t, newFakeModelInvoker())
	command := modelInvokeCommand("invoke-usage", nil)
	res := provider.ModelInvokeResult{
		Outcome:        provider.ModelInvokeFailed,
		Model:          "claude-sonnet-4-6",
		RuntimeVersion: "2.1.309",
		Reason:         "prompt exceeded limit",
		Usage: &provider.ModelInvokeUsage{
			InputTokens:           350,
			CachedInputTokens:     200,
			CacheWriteInputTokens: 50,
			OutputTokens:          20,
			ReasoningTokens:       8,
		},
	}

	d.modelInvokeUsageDetails.Store(false)
	if err := d.sendModelInvoked(context.Background(), stream, command, "invoke-usage-legacy", res, 12*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	legacy := waitForModelInvoked(t, stream, "invoke-usage-legacy")
	legacyUsage, ok := legacy["usage"].(map[string]any)
	if !ok || legacyUsage["input_tokens"] != float64(350) || legacyUsage["cached_input_tokens"] != float64(200) || legacyUsage["output_tokens"] != float64(20) {
		t.Fatalf("legacy failed usage = %v", legacy["usage"])
	}
	if _, exists := legacyUsage["cache_write_input_tokens"]; exists {
		t.Fatalf("cache_write_input_tokens sent without feature gate: %v", legacyUsage)
	}
	if _, exists := legacyUsage["reasoning_tokens"]; exists {
		t.Fatalf("reasoning_tokens sent without feature gate: %v", legacyUsage)
	}
	if _, exists := legacyUsage["input_includes_cached"]; exists {
		t.Fatalf("input_includes_cached sent without feature gate: %v", legacyUsage)
	}

	d.modelInvokeUsageDetails.Store(true)
	if err := d.sendModelInvoked(context.Background(), stream, command, "invoke-usage-detailed", res, 12*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	detailed := waitForModelInvoked(t, stream, "invoke-usage-detailed")
	detailedUsage, ok := detailed["usage"].(map[string]any)
	if !ok || detailedUsage["cache_write_input_tokens"] != float64(50) || detailedUsage["reasoning_tokens"] != float64(8) ||
		detailedUsage["input_includes_cached"] != true {
		t.Fatalf("detailed failed usage = %v", detailed["usage"])
	}
}

func TestModelInvokeSetsPiNativeJSONSchemaOnlyForLlamaCppModels(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	normalizedLlama := localmodels.NormalizeLocalPiModel(localRunModel)
	library := &fakeLocalModels{
		managedPiDir:     t.TempDir(),
		nativeJSONSchema: map[string]bool{normalizedLlama: true},
		engines: map[string]string{
			normalizedLlama: "llama.cpp",
			"localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M": "polystrata",
		},
	}
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		LocalModels:       library,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	tests := []struct {
		id         string
		runtime    string
		model      string
		want       bool
		wantEngine string
	}{
		{id: "pi-llama-legacy", runtime: "pi", model: localRunModel, want: true, wantEngine: "llama.cpp"},
		{id: "pi-polystrata", runtime: "pi", model: "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M", want: false, wantEngine: "polystrata"},
		{id: "pi-byok", runtime: "pi", model: "localmodels-byok/vendor/model", want: false, wantEngine: ""},
		{id: "codex-with-llama-name", runtime: "codex", model: localRunModel, want: false, wantEngine: ""},
	}
	for _, tc := range tests {
		cmd := modelInvokeCommand(tc.id, map[string]any{"model": tc.model})
		cmd.RuntimeType = tc.runtime
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.PiNativeJSONSchema != tc.want {
			t.Fatalf("%s: PiNativeJSONSchema = %v, want %v (model=%q)", tc.id, got.PiNativeJSONSchema, tc.want, got.Model)
		}
		if got.LocalEngine != tc.wantEngine {
			t.Fatalf("%s: LocalEngine = %q, want %q (model=%q)", tc.id, got.LocalEngine, tc.wantEngine, got.Model)
		}
	}

	runSpec := provider.OperationSpec{
		Provider: "pi",
		Model:    "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M",
	}
	d.applyLocalModelPiProfile(&runSpec)
	if runSpec.LocalEngine != "polystrata" {
		t.Fatalf("applyLocalModelPiProfile LocalEngine = %q, want polystrata", runSpec.LocalEngine)
	}

	// PolyStrata BYOK endpoint attributes LocalEngine="polystrata" on both
	// model_invoke and active Run specs.
	byokStateDir := t.TempDir()
	if err := localmodels.SaveByokCredentials(byokStateDir, localmodels.ByokCredentials{
		Protocol:      "openai-chat",
		BaseURL:       "http://127.0.0.1:8000",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-strata",
		ModelID:       "Qwen4-35B-A3B",
		ContextWindow: 262144,
		Engine:        "polystrata",
		KeySaved:      true,
	}); err != nil {
		t.Fatal(err)
	}
	ms := localmodels.NewModelSource(localmodels.ModelSourceOptions{StateDirectory: byokStateDir})
	d.modelSource = ms
	t.Cleanup(ms.Close)
	if got := d.resolveLocalPiEngine("pi", "localmodels-byok/Qwen4-35B-A3B"); got != "polystrata" {
		t.Fatalf("resolveLocalPiEngine(byok polystrata) = %q, want polystrata", got)
	}
	byokSpec := provider.OperationSpec{Provider: "pi", Model: "localmodels-byok/Qwen4-35B-A3B"}
	d.applyLocalModelPiProfile(&byokSpec)
	if byokSpec.LocalEngine != "polystrata" {
		t.Fatalf("applyLocalModelPiProfile(byok polystrata) LocalEngine = %q, want polystrata", byokSpec.LocalEngine)
	}
}

func TestModelInvokeSetsPiNativeJSONSchemaForProbedByokModels(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	stateDir := t.TempDir()
	saveState := func(nativeSchema string) {
		t.Helper()
		if err := localmodels.SaveByokCredentials(stateDir, localmodels.ByokCredentials{
			Protocol:         "openai-chat",
			BaseURL:          "http://127.0.0.1:18100",
			Path:             "/v1",
			Endpoint:         "/chat/completions",
			APIKey:           "sk-local",
			ModelID:          "inkling-2-mini",
			ContextWindow:    65536,
			NativeJSONSchema: nativeSchema,
			KeySaved:         true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	modelSource := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		StateDirectory: stateDir,
		OneShot:        true,
	})
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelSource:       modelSource,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	for _, tc := range []struct {
		id           string
		nativeSchema string
		model        string
		streamDeltas bool
		want         bool
	}{
		{id: "streaming-non-stream-call", nativeSchema: "supported_streaming", model: "localmodels-byok/inkling-2-mini", streamDeltas: false, want: true},
		{id: "streaming-stream-call", nativeSchema: "supported_streaming", model: "localmodels-byok/inkling-2-mini", streamDeltas: true, want: true},
		{id: "buffered-non-stream-call", nativeSchema: "supported_buffered", model: "localmodels-byok/inkling-2-mini", streamDeltas: false, want: true},
		{id: "buffered-stream-call", nativeSchema: "supported_buffered", model: "localmodels-byok/inkling-2-mini", streamDeltas: true, want: false},
		{id: "legacy-supported-non-stream", nativeSchema: "supported", model: "localmodels-byok/inkling-2-mini", streamDeltas: false, want: true},
		{id: "legacy-supported-stream", nativeSchema: "supported", model: "localmodels-byok/inkling-2-mini", streamDeltas: true, want: false},
		{id: "other-model-rejected", nativeSchema: "supported_streaming", model: "localmodels-byok/other-model", streamDeltas: false, want: false},
		{id: "unsupported-rejected", nativeSchema: "unsupported", model: "localmodels-byok/inkling-2-mini", streamDeltas: false, want: false},
	} {
		saveState(tc.nativeSchema)
		cmd := modelInvokeCommand(tc.id, map[string]any{
			"model":         tc.model,
			"stream_deltas": tc.streamDeltas,
		})
		cmd.RuntimeType = "pi"
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.PiNativeJSONSchema != tc.want {
			t.Fatalf("%s: PiNativeJSONSchema = %v, want %v", tc.id, got.PiNativeJSONSchema, tc.want)
		}
	}
}

func TestModelInvokePromotesByokReasoningEffortForStreamingCalls(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	stateDir := t.TempDir()
	saveState := func(protocol, thinkingControl string) {
		t.Helper()
		if err := localmodels.SaveByokCredentials(stateDir, localmodels.ByokCredentials{
			Protocol:        protocol,
			BaseURL:         "http://127.0.0.1:18100",
			Path:            "/v1",
			Endpoint:        "/chat/completions",
			APIKey:          "sk-local",
			ModelID:         "inkling-2-mini",
			ContextWindow:   65536,
			ThinkingControl: thinkingControl,
			KeySaved:        true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	modelSource := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		StateDirectory: stateDir,
		OneShot:        true,
	})
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelSource:       modelSource,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	for _, tc := range []struct {
		id              string
		runtimeType     string
		protocol        string
		thinkingControl string
		model           string
		requestedEffort string
		streamDeltas    bool
		wantEffort      string
	}{
		{
			id:              "byok-stream-none-promotes-to-low",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "reasoning_effort_none",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "low",
		},
		{
			id:              "byok-non-stream-none-stays-none",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "reasoning_effort_none",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "none",
			streamDeltas:    false,
			wantEffort:      "none",
		},
		{
			id:              "byok-stream-explicit-medium-kept",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "reasoning_effort_none",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "medium",
			streamDeltas:    true,
			wantEffort:      "medium",
		},
		{
			id:              "byok-qwen-template-stays-none",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "qwen_chat_template",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "none",
		},
		{
			id:              "byok-untyped-thinking-stays-none",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "none",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "none",
		},
		{
			id:              "byok-mismatched-model-stays-none",
			runtimeType:     "pi",
			protocol:        "openai-chat",
			thinkingControl: "reasoning_effort_none",
			model:           "localmodels-byok/other-model",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "none",
		},
		{
			id:              "byok-anthropic-protocol-stays-none",
			runtimeType:     "pi",
			protocol:        "anthropic",
			thinkingControl: "reasoning_effort_none",
			model:           "localmodels-byok/inkling-2-mini",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "none",
		},
		{
			id:              "codex-stream-none-stays-none",
			runtimeType:     "codex",
			protocol:        "openai-chat",
			thinkingControl: "reasoning_effort_none",
			model:           "gpt-5.4",
			requestedEffort: "none",
			streamDeltas:    true,
			wantEffort:      "none",
		},
	} {
		saveState(tc.protocol, tc.thinkingControl)
		cmd := modelInvokeCommand(tc.id, map[string]any{
			"model":            tc.model,
			"reasoning_effort": tc.requestedEffort,
			"stream_deltas":    tc.streamDeltas,
		})
		cmd.RuntimeType = tc.runtimeType
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.ReasoningEffort != tc.wantEffort {
			t.Fatalf("%s: ReasoningEffort = %q, want %q", tc.id, got.ReasoningEffort, tc.wantEffort)
		}
	}
}

func TestModelInvokeDisablesThinkingForNativeJSONSchemaLlamaEndpoints(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	stateDir := t.TempDir()
	saveState := func(protocol, thinkingControl, nativeSchema string) {
		t.Helper()
		if err := localmodels.SaveByokCredentials(stateDir, localmodels.ByokCredentials{
			Protocol:         protocol,
			BaseURL:          "http://127.0.0.1:18100",
			Path:             "/v1",
			Endpoint:         "/chat/completions",
			APIKey:           "sk-local",
			ModelID:          "qwen4-35b",
			ContextWindow:    65536,
			ThinkingControl:  thinkingControl,
			NativeJSONSchema: nativeSchema,
			KeySaved:         true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	modelSource := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		StateDirectory: stateDir,
		OneShot:        true,
	})
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelSource:       modelSource,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	for _, tc := range []struct {
		id              string
		mode            string
		thinkingControl string
		nativeSchema    string
		requestedEffort string
		streamDeltas    bool
		wantEffort      string
	}{
		{
			id:              "llama-byok-structured-native-schema-disables-low",
			mode:            "structured",
			thinkingControl: "reasoning_effort_none",
			nativeSchema:    "supported_streaming",
			requestedEffort: "low",
			streamDeltas:    false,
			wantEffort:      "none",
		},
		{
			id:              "llama-byok-structured-buffered-schema-disables-high",
			mode:            "structured",
			thinkingControl: "reasoning_effort_none",
			nativeSchema:    "supported_buffered",
			requestedEffort: "high",
			streamDeltas:    false,
			wantEffort:      "none",
		},
		{
			id:              "qwen-template-byok-structured-native-schema-disables-medium",
			mode:            "structured",
			thinkingControl: "qwen_chat_template",
			nativeSchema:    "supported_streaming",
			requestedEffort: "medium",
			streamDeltas:    false,
			wantEffort:      "none",
		},
		{
			id:              "cloud-byok-non-llama-preserves-medium",
			mode:            "structured",
			thinkingControl: "none",
			nativeSchema:    "supported_streaming",
			requestedEffort: "medium",
			streamDeltas:    false,
			wantEffort:      "medium",
		},
		{
			id:              "llama-byok-without-native-schema-preserves-low",
			mode:            "structured",
			thinkingControl: "reasoning_effort_none",
			nativeSchema:    "unsupported",
			requestedEffort: "low",
			streamDeltas:    false,
			wantEffort:      "low",
		},
		{
			id:              "llama-byok-text-mode-preserves-low",
			mode:            "text",
			thinkingControl: "reasoning_effort_none",
			nativeSchema:    "supported_streaming",
			requestedEffort: "low",
			streamDeltas:    false,
			wantEffort:      "low",
		},
		{
			id:              "llama-byok-streaming-structured-keeps-low",
			mode:            "structured",
			thinkingControl: "reasoning_effort_none",
			nativeSchema:    "supported_streaming",
			requestedEffort: "low",
			streamDeltas:    true,
			wantEffort:      "low",
		},
	} {
		saveState("openai-chat", tc.thinkingControl, tc.nativeSchema)
		payload := map[string]any{
			"model":            "localmodels-byok/qwen4-35b",
			"mode":             tc.mode,
			"reasoning_effort": tc.requestedEffort,
			"stream_deltas":    tc.streamDeltas,
		}
		if tc.mode == "text" {
			payload["output_schema"] = nil
		}
		cmd := modelInvokeCommand(tc.id, payload)
		cmd.RuntimeType = "pi"
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.ReasoningEffort != tc.wantEffort {
			t.Fatalf("%s: ReasoningEffort = %q, want %q", tc.id, got.ReasoningEffort, tc.wantEffort)
		}
	}

	// Managed local llama.cpp specs only disable thinking when their declared
	// Efforts explicitly allow "none"/"off"; specs without "none" or with empty
	// Efforts keep their resolved effort so Pi never clamps "off" back up to "low".
	normalizedLocal := localmodels.NormalizeLocalPiModel(localRunModel)
	library := &fakeLocalModels{
		managedPiDir:     t.TempDir(),
		nativeJSONSchema: map[string]bool{normalizedLocal: true},
		engines:          map[string]string{normalizedLocal: "llama.cpp"},
		piSpecs:          map[string]localmodels.DirectPiModelSpec{},
	}
	localDaemon, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		LocalModels:       library,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	localDaemon.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(localDaemon.WaitForOperations)

	for _, tc := range []struct {
		id              string
		thinkingControl string
		efforts         []string
		requestedEffort string
		wantEffort      string
	}{
		{
			id:              "managed-local-qwen-with-none-disables-medium",
			thinkingControl: "qwen_chat_template",
			efforts:         []string{"none", "low", "medium", "high"},
			requestedEffort: "medium",
			wantEffort:      "none",
		},
		{
			id:              "managed-local-qwen-without-none-preserves-medium",
			thinkingControl: "qwen_chat_template",
			efforts:         []string{"low", "medium", "high"},
			requestedEffort: "medium",
			wantEffort:      "medium",
		},
		{
			id:              "managed-local-reasoning-effort-with-none-disables-high",
			thinkingControl: "reasoning_effort_none",
			efforts:         []string{"none", "low", "medium", "high"},
			requestedEffort: "high",
			wantEffort:      "none",
		},
		{
			id:              "managed-local-reasoning-effort-without-none-preserves-high",
			thinkingControl: "reasoning_effort_none",
			efforts:         []string{"low", "high", "xhigh"},
			requestedEffort: "high",
			wantEffort:      "high",
		},
		{
			id:              "managed-local-empty-efforts-preserves-low",
			thinkingControl: "reasoning_effort_none",
			efforts:         nil,
			requestedEffort: "low",
			wantEffort:      "low",
		},
	} {
		library.mu.Lock()
		library.piSpecs[normalizedLocal] = localmodels.DirectPiModelSpec{
			PiModel:         normalizedLocal,
			Efforts:         tc.efforts,
			ThinkingControl: tc.thinkingControl,
		}
		library.mu.Unlock()
		cmd := modelInvokeCommand(tc.id, map[string]any{
			"model":            localRunModel,
			"mode":             "structured",
			"reasoning_effort": tc.requestedEffort,
			"stream_deltas":    false,
		})
		cmd.RuntimeType = "pi"
		if err := localDaemon.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.ReasoningEffort != tc.wantEffort {
			t.Fatalf("%s: ReasoningEffort = %q, want %q", tc.id, got.ReasoningEffort, tc.wantEffort)
		}
	}
}

func TestModelInvokeFallsBackFromPiNativeJSONSchemaOnFailure(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	stateDir := t.TempDir()
	if err := localmodels.SaveByokCredentials(stateDir, localmodels.ByokCredentials{
		Protocol:         "openai-chat",
		BaseURL:          "http://127.0.0.1:18100",
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		APIKey:           "sk-local",
		ModelID:          "qwen4-35b",
		ContextWindow:    65536,
		ThinkingControl:  "reasoning_effort_none",
		NativeJSONSchema: "supported_streaming",
		KeySaved:         true,
	}); err != nil {
		t.Fatal(err)
	}
	modelSource := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		StateDirectory: stateDir,
		OneShot:        true,
	})
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelSource:       modelSource,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	// Non-streaming structured call: first native json_schema attempt fails
	// (with thinking disabled for grammar enforcement), second attempt falls
	// back to prompt-level schema (PiNativeJSONSchema=false) and restores the
	// requested reasoning effort.
	invoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "Pi background call did not complete"},
		{Outcome: provider.ModelInvokeCompleted, Text: `{"answer":"fallback-ok"}`, Model: "localmodels-byok/qwen4-35b"},
	}
	cmd := modelInvokeCommand("fallback-succeeds", map[string]any{
		"model":            "localmodels-byok/qwen4-35b",
		"mode":             "structured",
		"reasoning_effort": "low",
		"stream_deltas":    false,
	})
	cmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
		t.Fatal(err)
	}
	first := <-invoker.started
	second := <-invoker.started
	receipt := waitForModelInvoked(t, stream, "fallback-succeeds")
	if !first.PiNativeJSONSchema || second.PiNativeJSONSchema {
		t.Fatalf("PiNativeJSONSchema sequence = [%v, %v], want [true, false]", first.PiNativeJSONSchema, second.PiNativeJSONSchema)
	}
	if first.ReasoningEffort != "none" || second.ReasoningEffort != "low" {
		t.Fatalf("ReasoningEffort sequence = [%q, %q], want [\"none\", \"low\"]", first.ReasoningEffort, second.ReasoningEffort)
	}
	if receipt["outcome"] != "completed" || receipt["text"] != `{"answer":"fallback-ok"}` {
		t.Fatalf("unexpected receipt after fallback: %+v", receipt)
	}

	// Turn-1 streaming structured call (SessionKey set, ExpectedSessionInstanceID empty)
	// failing with ZERO deltas emitted falls back stateless (cleared SessionKey)
	// to prompt-level schema (PiNativeJSONSchema=false) and succeeds cleanly.
	d.modelInvokeDelta.Store(true)
	invoker.deltas = nil
	invoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "Pi background call did not complete"},
		{Outcome: provider.ModelInvokeCompleted, Text: `{"answer":"stream-fallback-ok"}`, Model: "localmodels-byok/qwen4-35b", StatefulSession: false},
	}
	streamZeroDeltaCmd := modelInvokeCommand("stream-zero-delta-fallback", map[string]any{
		"model":            "localmodels-byok/qwen4-35b",
		"mode":             "structured",
		"reasoning_effort": "low",
		"stream_deltas":    true,
		"session_key":      "voice-session-turn-1",
	})
	streamZeroDeltaCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, streamZeroDeltaCmd); err != nil {
		t.Fatal(err)
	}
	streamFirst := <-invoker.started
	streamSecond := <-invoker.started
	streamZeroReceipt := waitForModelInvoked(t, stream, "stream-zero-delta-fallback")
	if !streamFirst.PiNativeJSONSchema || streamSecond.PiNativeJSONSchema {
		t.Fatalf("streaming 0-delta PiNativeJSONSchema sequence = [%v, %v], want [true, false]",
			streamFirst.PiNativeJSONSchema, streamSecond.PiNativeJSONSchema)
	}
	if streamFirst.SessionKey != "voice-session-turn-1" || streamSecond.SessionKey != "" || streamSecond.ExpectedSessionInstanceID != "" {
		t.Fatalf("streaming 0-delta fallback session fields = first(%q) second(key=%q, expected=%q), want first(voice-session-turn-1) second(empty)",
			streamFirst.SessionKey, streamSecond.SessionKey, streamSecond.ExpectedSessionInstanceID)
	}
	if stateful, _ := streamZeroReceipt["stateful_session"].(bool); stateful {
		t.Fatalf("streaming 0-delta stateless fallback returned stateful_session=true: %+v", streamZeroReceipt)
	}
	if streamZeroReceipt["outcome"] != "completed" || streamZeroReceipt["text"] != `{"answer":"stream-fallback-ok"}` {
		t.Fatalf("unexpected receipt after streaming 0-delta fallback: %+v", streamZeroReceipt)
	}

	// Turn-2+ delta turn bound to an existing resident session (ExpectedSessionInstanceID != "")
	// NEVER executes native-schema fallback even on 0-delta failure so the caller
	// can re-seed the conversation cleanly.
	callsBeforeDeltaTurn := invoker.calls()
	invoker.deltas = nil
	invoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "native schema error on turn 2"},
		{Outcome: provider.ModelInvokeCompleted, Text: `{"answer":"must-not-run"}`, Model: "localmodels-byok/qwen4-35b"},
	}
	streamDeltaTurnCmd := modelInvokeCommand("stream-delta-turn-no-fallback", map[string]any{
		"model":                        "localmodels-byok/qwen4-35b",
		"mode":                         "structured",
		"reasoning_effort":             "low",
		"stream_deltas":                true,
		"session_key":                  "voice-session-turn-2",
		"expected_session_instance_id": "inst-1",
	})
	streamDeltaTurnCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, streamDeltaTurnCmd); err != nil {
		t.Fatal(err)
	}
	deltaFirst := <-invoker.started
	streamDeltaTurnReceipt := waitForModelInvoked(t, stream, "stream-delta-turn-no-fallback")
	if !deltaFirst.PiNativeJSONSchema || deltaFirst.ExpectedSessionInstanceID != "inst-1" {
		t.Fatalf("delta turn first req = (schema=%v, expected=%q), want (true, inst-1)",
			deltaFirst.PiNativeJSONSchema, deltaFirst.ExpectedSessionInstanceID)
	}
	if streamDeltaTurnReceipt["outcome"] != "failed" {
		t.Fatalf("delta turn outcome = %v, want failed", streamDeltaTurnReceipt["outcome"])
	}
	if gotCalls := invoker.calls() - callsBeforeDeltaTurn; gotCalls != 1 {
		t.Fatalf("delta turn invoker calls = %d, want 1 (no fallback when ExpectedSessionInstanceID is set)", gotCalls)
	}

	// Streaming structured call failing AFTER emitting >=1 delta NEVER falls
	// back, preventing duplicate or corrupted streamed speech.
	callsBeforePartial := invoker.calls()
	invoker.deltas = []string{`{"speech":"Hello`}
	invoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "stream interrupted after partial delta"},
		{Outcome: provider.ModelInvokeCompleted, Text: `{"speech":"must-not-run"}`, Model: "localmodels-byok/qwen4-35b"},
	}
	streamPartialCmd := modelInvokeCommand("stream-partial-delta-no-fallback", map[string]any{
		"model":            "localmodels-byok/qwen4-35b",
		"mode":             "structured",
		"reasoning_effort": "low",
		"stream_deltas":    true,
	})
	streamPartialCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, streamPartialCmd); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	streamPartialReceipt := waitForModelInvoked(t, stream, "stream-partial-delta-no-fallback")
	if streamPartialReceipt["outcome"] != "failed" {
		t.Fatalf("stream partial-delta outcome = %v, want failed", streamPartialReceipt["outcome"])
	}
	if gotCalls := invoker.calls() - callsBeforePartial; gotCalls != 1 {
		t.Fatalf("partial-delta streaming invoker calls = %d, want 1 (no fallback after delta)", gotCalls)
	}
	invoker.deltas = nil
	d.modelInvokeDelta.Store(false)

	// Offline host: networkUnavailableModelInvoke runs before fallback, so the
	// call stops immediately as unavailable without spawning a second Pi process.
	callsBeforeOffline := invoker.calls()
	d.dialNetwork = func(context.Context, string, string) error { return fmt.Errorf("no route to host") }
	invoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "dial tcp: no route to host"},
	}
	offlineCmd := modelInvokeCommand("offline-no-fallback", map[string]any{
		"model":            "localmodels-byok/qwen4-35b",
		"mode":             "structured",
		"reasoning_effort": "low",
		"stream_deltas":    false,
	})
	offlineCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, offlineCmd); err != nil {
		t.Fatal(err)
	}
	<-invoker.started
	offlineReceipt := waitForModelInvoked(t, stream, "offline-no-fallback")
	if offlineReceipt["outcome"] != "unavailable" {
		t.Fatalf("offline outcome = %v, want unavailable", offlineReceipt["outcome"])
	}
	if gotCalls := invoker.calls() - callsBeforeOffline; gotCalls != 1 {
		t.Fatalf("offline invoker calls = %d, want 1 (no offline fallback)", gotCalls)
	}

	// Exhausted timeout budget: when the first attempt finishes after the
	// command deadline, skip the fallback instead of reusing the original timeout.
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	delayedInvoker := newFakeModelInvoker()
	delayedInvoker.results = []provider.ModelInvokeResult{
		{Outcome: provider.ModelInvokeFailed, Reason: "Pi background call did not complete"},
	}
	d.modelInvoker = delayedInvoker
	budgetCmd := modelInvokeCommand("budget-exhausted-no-fallback", map[string]any{
		"model":            "localmodels-byok/qwen4-35b",
		"mode":             "structured",
		"reasoning_effort": "low",
		"stream_deltas":    false,
		"timeout_ms":       25,
	})
	budgetCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(context.Background(), stream, budgetCmd); err != nil {
		t.Fatal(err)
	}
	<-delayedInvoker.started
	time.Sleep(40 * time.Millisecond)
	close(delayedInvoker.release)
	budgetReceipt := waitForModelInvoked(t, stream, "budget-exhausted-no-fallback")
	if budgetReceipt["outcome"] != "failed" {
		t.Fatalf("budget-exhausted outcome = %v, want failed", budgetReceipt["outcome"])
	}
	if gotCalls := delayedInvoker.calls(); gotCalls != 1 {
		t.Fatalf("delayed invoker calls = %d, want 1 (no fallback after budget expired)", gotCalls)
	}
}

func TestModelInvokeStreamsDeltasWhenAdvertised(t *testing.T) {
	invoker := newFakeModelInvoker()
	invoker.deltas = []string{`{"speech":"Hi`, `, friend."}`}
	close(invoker.release)
	stream := &fakeStream{}
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.WaitForOperations)

	// Without welcome feature gate, stream_deltas must emit no model_invoke.delta frames.
	d.modelInvokeDelta.Store(false)
	cmdNoGate := modelInvokeCommand("invoke-delta-off", map[string]any{"stream_deltas": true})
	if err := d.handleModelInvoke(context.Background(), stream, cmdNoGate); err != nil {
		t.Fatal(err)
	}
	waitForModelInvoked(t, stream, "invoke-delta-off")
	for _, ev := range stream.snapshotEvents() {
		if ev.Type == protocol.EventModelInvokeDelta {
			t.Fatalf("unexpected delta emitted without feature gate: %s", string(ev.Payload))
		}
	}

	// With welcome feature gate enabled, deltas stream in order before executed.
	d.modelInvokeDelta.Store(true)
	cmdOn := modelInvokeCommand("invoke-delta-on", map[string]any{"stream_deltas": true})
	if err := d.handleModelInvoke(context.Background(), stream, cmdOn); err != nil {
		t.Fatal(err)
	}
	waitForModelInvoked(t, stream, "invoke-delta-on")
	var gotDeltas []string
	var gotSeqs []float64
	for _, ev := range stream.snapshotEvents() {
		if ev.Type != protocol.EventModelInvokeDelta {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["invoke_id"] != "invoke-delta-on" {
			continue
		}
		gotDeltas = append(gotDeltas, payload["delta"].(string))
		gotSeqs = append(gotSeqs, payload["seq"].(float64))
	}
	if !slices.Equal(gotDeltas, invoker.deltas) || !slices.Equal(gotSeqs, []float64{0, 1}) {
		t.Fatalf("streamed deltas=%v seqs=%v, want deltas=%v seqs=[0 1]", gotDeltas, gotSeqs, invoker.deltas)
	}

	// stateful_session is sent only when both StatefulSession and modelInvokeDelta are true.
	invoker.statefulSession = true
	d.modelInvokeDelta.Store(false)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-stateful-off", nil)); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-stateful-off"); payload["stateful_session"] != nil {
		t.Fatalf("unexpected stateful_session without feature gate: %v", payload)
	}
	d.modelInvokeDelta.Store(true)
	if err := d.handleModelInvoke(context.Background(), stream, modelInvokeCommand("invoke-stateful-on", nil)); err != nil {
		t.Fatal(err)
	}
	if payload := waitForModelInvoked(t, stream, "invoke-stateful-on"); payload["stateful_session"] != true {
		t.Fatalf("expected stateful_session=true with feature gate: %v", payload)
	}
}

type blockingDeltaStream struct {
	mu           sync.Mutex
	events       []protocol.Event
	blockDelta   bool
	deltaEntered chan struct{}
	enterOnce    sync.Once
}

func (s *blockingDeltaStream) Send(ctx context.Context, event protocol.Event) error {
	if s.blockDelta && event.Type == protocol.EventModelInvokeDelta {
		s.enterOnce.Do(func() { close(s.deltaEntered) })
		<-ctx.Done()
		return ctx.Err()
	}
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return nil
}

func (s *blockingDeltaStream) Receive(context.Context) (protocol.Command, error) {
	return protocol.Command{}, context.Canceled
}

func (s *blockingDeltaStream) Close() error { return nil }

func (s *blockingDeltaStream) snapshotEvents() []protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

type callbackModelInvoker struct {
	invoke func(ctx context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult
}

func (f callbackModelInvoker) Invoke(ctx context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
	return f.invoke(ctx, request)
}

func (f callbackModelInvoker) Close() {}

func TestModelInvokeDeltaRespectsTimeoutAndNeverRacesAfterTerminal(t *testing.T) {
	t.Run("onDelta_respects_invoke_timeout", func(t *testing.T) {
		stream := &blockingDeltaStream{
			blockDelta:   true,
			deltaEntered: make(chan struct{}),
		}
		deltaReturned := make(chan time.Duration, 1)
		invoker := callbackModelInvoker{
			invoke: func(_ context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
				if request.OnDelta == nil {
					t.Error("expected OnDelta to be set")
					return provider.ModelInvokeResult{Outcome: provider.ModelInvokeFailed}
				}
				started := time.Now()
				request.OnDelta("blocked-chunk")
				deltaReturned <- time.Since(started)
				return provider.ModelInvokeResult{Outcome: provider.ModelInvokeTimedOut, Reason: "Model invocation timed out"}
			},
		}
		d, err := newTestDaemon(t, Options{
			ComputerID:        "computer-1",
			ControlPlane:      fakeControlPlane{stream: &fakeStream{}},
			IdentityStore:     fakeStore{},
			OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
			ModelInvoker:      invoker,
		})
		if err != nil {
			t.Fatal(err)
		}
		d.dialNetwork = func(context.Context, string, string) error { return nil }
		d.modelInvokeDelta.Store(true)
		t.Cleanup(d.WaitForOperations)

		cmd := modelInvokeCommand("invoke-delta-timeout", map[string]any{
			"stream_deltas": true,
			"timeout_ms":    80,
		})
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stream.deltaEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for onDelta to call stream.Send")
		}
		select {
		case elapsed := <-deltaReturned:
			if elapsed > 2*time.Second {
				t.Fatalf("onDelta took %v to unblock on invoke timeout, want <2s", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("onDelta blocked past invoke timeout (bypassed invokeCtx)")
		}
		d.WaitForOperations()
	})

	t.Run("no_delta_emitted_after_terminal_executed", func(t *testing.T) {
		stream := &blockingDeltaStream{}
		var capturedOnDelta func(string)
		invoker := callbackModelInvoker{
			invoke: func(_ context.Context, request provider.ModelInvokeRequest) provider.ModelInvokeResult {
				capturedOnDelta = request.OnDelta
				request.OnDelta("before-terminal")
				return provider.ModelInvokeResult{
					Outcome: provider.ModelInvokeCompleted,
					Text:    `{"answer":"done"}`,
				}
			},
		}
		d, err := newTestDaemon(t, Options{
			ComputerID:        "computer-1",
			ControlPlane:      fakeControlPlane{stream: &fakeStream{}},
			IdentityStore:     fakeStore{},
			OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
			ModelInvoker:      invoker,
		})
		if err != nil {
			t.Fatal(err)
		}
		d.dialNetwork = func(context.Context, string, string) error { return nil }
		d.modelInvokeDelta.Store(true)
		t.Cleanup(d.WaitForOperations)

		cmd := modelInvokeCommand("invoke-no-late-delta", map[string]any{
			"stream_deltas": true,
			"timeout_ms":    5000,
		})
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		d.WaitForOperations()

		// Simulate late async delta callbacks firing concurrently after terminal completion.
		if capturedOnDelta == nil {
			t.Fatal("expected OnDelta callback to be captured")
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				capturedOnDelta("late-after-terminal")
			}()
		}
		wg.Wait()

		events := stream.snapshotEvents()
		terminalIdx := -1
		deltaCount := 0
		for i, ev := range events {
			if ev.Type == protocol.EventModelInvoked {
				terminalIdx = i
			}
			if ev.Type == protocol.EventModelInvokeDelta {
				deltaCount++
				if terminalIdx >= 0 && i > terminalIdx {
					t.Fatalf("delta emitted at index %d after terminal executed at index %d: %s", i, terminalIdx, string(ev.Payload))
				}
			}
		}
		if terminalIdx < 0 || deltaCount != 1 {
			t.Fatalf("terminalIdx=%d deltaCount=%d, want terminal present and deltaCount=1", terminalIdx, deltaCount)
		}
	})
}

type streamingAwareLocalModels struct {
	*fakeLocalModels
	streamingNativeSchema map[string]bool
}

func (s *streamingAwareLocalModels) SupportsNativeJSONSchema(piModel string, streaming bool) bool {
	if streaming && s.streamingNativeSchema != nil {
		if allow, ok := s.streamingNativeSchema[piModel]; ok {
			return allow
		}
	}
	return s.fakeLocalModels.SupportsNativeJSONSchema(piModel, streaming)
}

func TestModelInvokePolyStrataXGrammarStructuredAndThinkingDisable(t *testing.T) {
	invoker := newFakeModelInvoker()
	close(invoker.release)
	stream := &fakeStream{}
	const polyModel = "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M"
	const polyBufferedModel = "localmodels-lib-gemma-4-buf/Gemma-4-Buf"

	baseLib := &fakeLocalModels{
		managedPiDir: t.TempDir(),
		nativeJSONSchema: map[string]bool{
			polyModel:         true,
			polyBufferedModel: true,
		},
		engines: map[string]string{
			polyModel:         "polystrata",
			polyBufferedModel: "polystrata",
		},
		piSpecs: map[string]localmodels.DirectPiModelSpec{
			polyModel: {
				PiModel:         polyModel,
				Engine:          "polystrata",
				Efforts:         []string{"none", "low", "medium", "high"},
				ThinkingControl: "reasoning_effort_none",
			},
			polyBufferedModel: {
				PiModel:         polyBufferedModel,
				Engine:          "polystrata",
				Efforts:         []string{"low", "medium", "high"},
				ThinkingControl: "reasoning_effort_none",
			},
		},
	}
	library := &streamingAwareLocalModels{
		fakeLocalModels: baseLib,
		streamingNativeSchema: map[string]bool{
			polyModel:         true,
			polyBufferedModel: false,
		},
	}
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{},
		OperationResolver: prepareOperationResolver{workingDirectory: t.TempDir()},
		LocalModels:       library,
		ModelInvoker:      invoker,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.dialNetwork = func(context.Context, string, string) error { return nil }
	t.Cleanup(d.WaitForOperations)

	for _, tc := range []struct {
		id           string
		model        string
		effort       string
		streamDeltas bool
		wantSchema   bool
		wantEffort   string
	}{
		{
			id:           "polystrata-xgrammar-non-streaming-disables-thinking",
			model:        polyModel,
			effort:       "medium",
			streamDeltas: false,
			wantSchema:   true,
			wantEffort:   "none",
		},
		{
			id:           "polystrata-xgrammar-streaming-enables-schema-keeps-effort",
			model:        polyModel,
			effort:       "low",
			streamDeltas: true,
			wantSchema:   true,
			wantEffort:   "low",
		},
		{
			id:           "polystrata-buffered-non-streaming-no-none-effort-keeps-effort",
			model:        polyBufferedModel,
			effort:       "medium",
			streamDeltas: false,
			wantSchema:   true,
			wantEffort:   "medium",
		},
		{
			id:           "polystrata-buffered-streaming-disables-schema",
			model:        polyBufferedModel,
			effort:       "low",
			streamDeltas: true,
			wantSchema:   false,
			wantEffort:   "low",
		},
	} {
		cmd := modelInvokeCommand(tc.id, map[string]any{
			"model":            tc.model,
			"mode":             "structured",
			"reasoning_effort": tc.effort,
			"stream_deltas":    tc.streamDeltas,
		})
		cmd.RuntimeType = "pi"
		if err := d.handleModelInvoke(context.Background(), stream, cmd); err != nil {
			t.Fatal(err)
		}
		got := <-invoker.started
		waitForModelInvoked(t, stream, tc.id)
		if got.PiNativeJSONSchema != tc.wantSchema {
			t.Fatalf("%s: PiNativeJSONSchema = %v, want %v", tc.id, got.PiNativeJSONSchema, tc.wantSchema)
		}
		if got.ReasoningEffort != tc.wantEffort {
			t.Fatalf("%s: ReasoningEffort = %q, want %q", tc.id, got.ReasoningEffort, tc.wantEffort)
		}
		if got.LocalEngine != "polystrata" {
			t.Fatalf("%s: LocalEngine = %q, want polystrata", tc.id, got.LocalEngine)
		}
	}
}
