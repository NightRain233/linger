package native

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
)

type piHarness struct {
	t       *testing.T
	root    string
	dir     string
	runtime Runtime
	env     map[string]string
}

func piNewHarness(t *testing.T, mode string, extra map[string]string) *piHarness {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	h := &piHarness{t: t, root: filepath.Join(base, "sessions"), dir: filepath.Join(base, "context")}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.env = map[string]string{piFakeEnv: mode, piSessionRootKey: h.root}
	for key, value := range extra {
		h.env[key] = value
	}
	h.runtime, err = Open("pi", Profile{Program: program, Env: h.env})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *piHarness) start(ctx context.Context, prompt string, spec RunSpec) *Run {
	h.t.Helper()
	if spec.Dir == "" {
		spec.Dir = h.dir
	}
	run, err := h.runtime.Start(ctx, prompt, spec)
	if err != nil {
		h.t.Fatalf("start: %v", err)
	}
	return run
}

// piCollect drains a run and returns its events and outcome.
func piCollect(t *testing.T, run *Run) ([]Event, Outcome) {
	t.Helper()
	var events []Event
	timeout := time.After(30 * time.Second)
	for {
		select {
		case event, ok := <-run.Events:
			if !ok {
				select {
				case outcome := <-run.Outcome:
					return events, outcome
				case <-timeout:
					t.Fatal("no outcome")
				}
			}
			events = append(events, event)
		case <-timeout:
			t.Fatal("run did not finish")
		}
	}
}

func TestPiSessionLifecycle(t *testing.T) {
	h := piNewHarness(t, "finish", nil)
	if _, err := h.runtime.Start(t.Context(), "", RunSpec{PrepareOnly: true, Dir: h.dir}); err == nil {
		t.Fatal("a blank prepare-only prompt started")
	}
	id, err := piSessionIdentity(RunSpec{})
	if err != nil || len(id) != 26 {
		t.Fatalf("fresh identity = %q, %v", id, err)
	}
	events, first := piCollect(t, h.start(t.Context(), "first", RunSpec{AssignSessionID: id}))
	if first.Status != statusCompleted || first.Output != "done" || !first.ExitConfirmed || first.ExitUnconfirmed || first.SessionID != id {
		t.Fatalf("first = %+v", first)
	}
	if first.Usage["fixture/model"].Output != 3 || first.LastUsage["fixture/model"].Input != 2 || first.CompactionCount == nil || first.TurnID == "" {
		t.Fatalf("usage = %+v", first)
	}
	if len(events) < 2 || events[0].Kind != EventStatus || events[0].TurnID != first.TurnID || events[1].Kind != EventText || events[1].ID == "" || events[1].Body != "done" {
		t.Fatalf("events = %+v", events)
	}
	if _, err := os.Stat(filepath.Join(h.root, id, piLockFileName)); err != nil {
		t.Fatalf("lock file: %v", err)
	}
	_, resumed := piCollect(t, h.start(t.Context(), "again", RunSpec{ResumeID: id}))
	if resumed.Status != statusCompleted || resumed.SessionID != id {
		t.Fatalf("resumed = %+v", resumed)
	}
	other := t.TempDir()
	if _, err := h.runtime.Start(t.Context(), "elsewhere", RunSpec{ResumeID: id, Dir: other}); err == nil {
		t.Fatal("resume from a different Context started")
	}
	if _, err := h.runtime.Start(t.Context(), "escape", RunSpec{ResumeID: "../outside", Dir: h.dir}); err == nil {
		t.Fatal("path-like session identity accepted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.root), "outside")); !os.IsNotExist(err) {
		t.Fatalf("escape touched the filesystem: %v", err)
	}
}

func TestPiSessionIdentityFormat(t *testing.T) {
	for id, want := range map[string]bool{
		"ab": true, "A.b_c-9": true, "a": false, "-ab": false, "ab-": false, "a/b": false,
		"/abs": false, "../outside": false, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false, "a b": false,
	} {
		if got := piValidSessionID(id); got != want {
			t.Errorf("piValidSessionID(%q) = %v", id, got)
		}
	}
}

func TestPiStartPreconditions(t *testing.T) {
	h := piNewHarness(t, "finish", nil)
	cases := map[string]struct {
		prompt string
		spec   RunSpec
	}{
		"blank prompt":             {"  \n", RunSpec{}},
		"computer args":            {"x", RunSpec{ComputerArgs: []string{"--x"}}},
		"agent args":               {"x", RunSpec{AgentArgs: []string{"--x"}}},
		"bad effort":               {"x", RunSpec{Effort: "ultra"}},
		"invalid mcp":              {"x", RunSpec{MCPServers: json.RawMessage(`[1]`)}},
		"missing session":          {"x", RunSpec{ResumeID: "never-created"}},
		"extension absent":         {"x", RunSpec{MCPServers: json.RawMessage(`{"mcpServers":{"computer":{"type":"http","url":"http://127.0.0.1:1/"}}}`)}},
		"review without extension": {"x", RunSpec{PermissionReviewer: &permission.Reviewer{}}},
	}
	for name, tc := range cases {
		tc.spec.Dir = h.dir
		if _, err := h.runtime.Start(t.Context(), tc.prompt, tc.spec); err == nil {
			t.Errorf("%s: start succeeded", name)
		}
	}
	relative, _ := Open("pi", Profile{Env: map[string]string{piSessionRootKey: "sessions"}})
	if _, err := relative.Start(t.Context(), "x", RunSpec{Dir: h.dir}); err == nil || !strings.Contains(err.Error(), "Context session directory") {
		t.Fatalf("relative root: %v", err)
	}
	missing, _ := Open("pi", Profile{Program: filepath.Join(t.TempDir(), "absent-pi"), Env: map[string]string{piSessionRootKey: h.root}})
	if _, err := missing.Start(t.Context(), "x", RunSpec{Dir: h.dir, AssignSessionID: "missing-program"}); err == nil {
		t.Fatal("absent program started")
	}
	// Every failure above released its lock.
	_, outcome := piCollect(t, h.start(t.Context(), "x", RunSpec{AssignSessionID: "missing-program"}))
	if outcome.Status != statusCompleted {
		t.Fatalf("lock leaked: %+v", outcome)
	}
}

func TestPiSessionLockRefusesConcurrentRun(t *testing.T) {
	h := piNewHarness(t, "steer", nil)
	run := h.start(t.Context(), "hold", RunSpec{AssignSessionID: "busy-session"})
	turn := piWaitRunning(t, run).TurnID
	if _, err := h.runtime.Start(t.Context(), "again", RunSpec{AssignSessionID: "busy-session", Dir: h.dir}); !errors.Is(err, errPiSessionInUse) {
		t.Fatalf("second start = %v", err)
	}
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "finish"}); err != nil {
		t.Fatal(err)
	}
	piCollect(t, run)
}

// piWaitRunning reads the single running status and records its TurnID.
func piWaitRunning(t *testing.T, run *Run) Event {
	t.Helper()
	select {
	case event := <-run.Events:
		if event.Kind != EventStatus || event.Status != "running" || event.TurnID == "" {
			t.Fatalf("first event = %+v", event)
		}
		return event
	case <-time.After(20 * time.Second):
		t.Fatal("no running status")
	}
	return Event{}
}

func TestPiRetryWaitsForSettle(t *testing.T) {
	h := piNewHarness(t, "retry", nil)
	events, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
	running := 0
	for _, event := range events {
		if event.Kind == EventStatus {
			running++
			if event.TurnID == "" || event.Status != "running" {
				t.Fatalf("status = %+v", event)
			}
		}
	}
	if running != 1 || outcome.Status != statusCompleted || outcome.Error != "" {
		t.Fatalf("running=%d outcome=%+v", running, outcome)
	}
	if outcome.Usage["fixture/model"].Input != 4 || outcome.LastUsage["fixture/model"].Input != 2 {
		t.Fatalf("usage totals = %+v", outcome)
	}
}

func TestPiSteer(t *testing.T) {
	h := piNewHarness(t, "steer", nil)
	run := h.start(t.Context(), "go", RunSpec{})
	turn := piWaitRunning(t, run).TurnID
	var refused *SteerError
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: "other", Input: "x"}); !errors.As(err, &refused) || refused.Effect != "definitely_not_applied" || refused.ActualTurnID != turn {
		t.Fatalf("mismatched steer = %v", err)
	}
	ack, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "more"})
	if err != nil || ack.TurnID != turn {
		t.Fatalf("steer = %+v, %v", ack, err)
	}
	_, outcome := piCollect(t, run)
	if outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "late"}); !errors.As(err, &refused) || refused.Effect != "definitely_not_applied" || refused.Reason != "no_active_turn" {
		t.Fatalf("late steer = %v", err)
	}
}

// Pi queues a steer whatever the turn does next; only the user message it
// shows proves the steer was applied. A turn that settles without it did not
// apply it, so the caller may run it again.
func TestPiSteerCompletionRace(t *testing.T) {
	for _, mode := range []string{"steer-race", "steer-unconsumed"} {
		t.Run(mode, func(t *testing.T) {
			h := piNewHarness(t, mode, nil)
			run := h.start(t.Context(), "go", RunSpec{})
			turn := piWaitRunning(t, run).TurnID
			var steerErr *SteerError
			if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "more"}); !errors.As(err, &steerErr) || steerErr.Effect != "definitely_not_applied" || steerErr.Reason != "no_active_turn" {
				t.Fatalf("racing steer = %v", err)
			}
			_, outcome := piCollect(t, run)
			if outcome.Status != statusCompleted {
				t.Fatalf("outcome = %+v", outcome)
			}
		})
	}
	h := piNewHarness(t, "steer-race", nil)
	run := h.start(t.Context(), "go", RunSpec{})
	turn := piWaitRunning(t, run).TurnID
	var steerErr *SteerError
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "more"}); !errors.As(err, &steerErr) || steerErr.Effect != "definitely_not_applied" {
		t.Fatalf("racing steer = %v", err)
	}
	_, outcome := piCollect(t, run)
	if outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "late"}); !errors.As(err, &steerErr) || steerErr.Effect != "definitely_not_applied" {
		t.Fatalf("late steer = %v", err)
	}
}

func TestPiModelAbort(t *testing.T) {
	for _, tc := range []struct{ mode, status string }{
		{"model-aborted", statusAborted},
		{"model-aborted-exit", statusAborted},
		{"model-aborted-hold", statusAborted},
		{"abort-during-clear", statusAborted},
		{"abort-rejected", statusAborted},
		{"abort-after-settle", statusAborted},
		{"model-error", statusFailed},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			h := piNewHarness(t, tc.mode, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := h.start(ctx, "go", RunSpec{Budget: 10 * time.Second})
			switch tc.mode {
			case "abort-during-clear", "abort-rejected", "abort-after-settle":
				piWaitRunning(t, run)
				cancel()
			case "model-aborted-hold":
				// Deliver the local cancel after message_end and before agent_settled.
				for event := range run.Events {
					if event.Kind == EventModelResponse {
						cancel()
						break
					}
				}
			}
			_, outcome := piCollect(t, run)
			if outcome.Status != tc.status || outcome.Error != "Request was aborted" || !outcome.ExitConfirmed {
				t.Fatalf("outcome = %+v", outcome)
			}
			// The model's own error words are what the person reads in the failure.
			if tc.mode == "model-error" && outcome.PublicDetail != "Request was aborted" {
				t.Fatalf("public detail = %q", outcome.PublicDetail)
			}
		})
	}
}

func TestPiCrashAfterModelAbort(t *testing.T) {
	h := piNewHarness(t, "model-aborted-crash", nil)
	_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
	if outcome.Status != statusFailed || !outcome.ExitConfirmed || outcome.Diagnostics.ExitCode == nil || *outcome.Diagnostics.ExitCode != 23 {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestPiCompletionRacingAbort(t *testing.T) {
	h := piNewHarness(t, "complete-on-abort", nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := h.start(ctx, "go", RunSpec{})
	piWaitRunning(t, run)
	cancel()
	_, out := piCollect(t, run)
	if out.Status != statusCompleted || out.Output != "done" || !out.ExitConfirmed || out.ExitUnconfirmed {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestPiSlowAbortExitsOnStdinClose(t *testing.T) {
	shortenForTest(t, &piAbortBudget, 200*time.Millisecond)
	commands := filepath.Join(t.TempDir(), "commands")
	h := piNewHarness(t, "slow-abort", map[string]string{piFakeLogEnv: commands})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := h.start(ctx, "go", RunSpec{})
	piWaitRunning(t, run)
	cancel()
	_, out := piCollect(t, run)
	if out.Status != piStatusCancelled || !out.ExitConfirmed || out.Diagnostics.ExitCode != nil {
		t.Fatalf("outcome = %+v", out)
	}
	if log, _ := os.ReadFile(commands); !strings.HasSuffix(string(log), "clear_queue\nabort\n") {
		t.Fatalf("commands = %q", log)
	}
}

func TestPiDelayedAbortSettlement(t *testing.T) {
	shortenForTest(t, &piAbortBudget, 200*time.Millisecond)
	shortenForTest(t, &piExitWait, time.Second)
	for _, tc := range []struct{ mode, status string }{
		{"slow-settle", piStatusCancelled},
		{"slow-settle-compaction-failure", piStatusCancelled},
		{"slow-idle-settle", statusAborted},
		{"missing-settle", statusAborted},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			h := piNewHarness(t, tc.mode, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := h.start(ctx, "go", RunSpec{})
			piWaitRunning(t, run)
			cancel()
			_, out := piCollect(t, run)
			if out.Status != tc.status || !out.ExitConfirmed {
				t.Fatalf("outcome = %+v", out)
			}
		})
	}
}

func TestPiCancelClearsQueueAndReapsChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	commands := filepath.Join(t.TempDir(), "commands")
	h := piNewHarness(t, "cancel", map[string]string{piFakeChildEnv: pidFile, piFakeLogEnv: commands})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := h.start(ctx, "go", RunSpec{})
	piWaitRunning(t, run)
	piWaitFile(t, pidFile)
	cancel()
	_, outcome := piCollect(t, run)
	if outcome.Status != piStatusCancelled || !outcome.ExitConfirmed || outcome.ExitUnconfirmed {
		t.Fatalf("outcome = %+v", outcome)
	}
	if outcome.Diagnostics.ExitCode != nil {
		t.Fatalf("cancelled run carried exit diagnostics: %+v", outcome.Diagnostics)
	}
	if log, _ := os.ReadFile(commands); string(log) != "get_state\nprompt\nclear_queue\nabort\n" {
		t.Fatalf("commands = %q", log)
	}
	data, _ := os.ReadFile(pidFile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if !piProcessGone(pid) {
		t.Fatalf("child %d survived cleanup", pid)
	}
}

func piWaitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && strings.HasSuffix(string(data), "\n") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no file at %s", path)
}

func TestPiPrematureExit(t *testing.T) {
	for _, mode := range []string{"exit-early", "exit-during-clear"} {
		t.Run(mode, func(t *testing.T) {
			h := piNewHarness(t, mode, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := h.start(ctx, "go", RunSpec{})
			if mode == "exit-during-clear" {
				piWaitRunning(t, run)
				cancel()
			}
			_, outcome := piCollect(t, run)
			if outcome.Status != statusFailed || !strings.Contains(outcome.Error, "settled") {
				t.Fatalf("outcome = %+v", outcome)
			}
			if outcome.Diagnostics.ExitCode == nil || *outcome.Diagnostics.ExitCode != 0 {
				t.Fatalf("diagnostics = %+v", outcome.Diagnostics)
			}
		})
	}
}

func TestPiHandledPromptDoesNotWaitForSettle(t *testing.T) {
	h := piNewHarness(t, "handled", nil)
	began := time.Now()
	_, outcome := piCollect(t, h.start(t.Context(), "/command", RunSpec{}))
	if outcome.Status != statusFailed || !strings.Contains(outcome.Error, "did not start") || !outcome.ExitConfirmed {
		t.Fatalf("outcome = %+v", outcome)
	}
	if elapsed := time.Since(began); elapsed > 10*time.Second {
		t.Fatalf("handled prompt waited %s", elapsed)
	}
}

func TestPiRecoverableToolFailure(t *testing.T) {
	h := piNewHarness(t, "tool-failure", nil)
	events, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
	found := false
	for _, event := range events {
		if event.Kind == EventToolOutput && event.ToolName == "bash" && event.Status == "failed" && event.Output == "output of call_bash" {
			found = true
		}
	}
	if !found || outcome.Status != statusCompleted {
		t.Fatalf("events=%+v outcome=%+v", events, outcome)
	}
}

func TestPiAnswersTheManagedExtensionsReview(t *testing.T) {
	extension := filepath.Join(t.TempDir(), "pi-mcp.mjs")
	if err := os.WriteFile(extension, []byte("export default {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		reviewer bool
		want     piVerdict
	}{
		{name: "without review", want: piVerdict{Allow: true}},
		{name: "denied", reviewer: true, want: piVerdict{Message: "not now"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dialogs := filepath.Join(t.TempDir(), "dialogs")
			h := piNewHarness(t, "review", map[string]string{piFakeDialogEnv: dialogs})
			h.runtime, _ = Open("pi", Profile{Program: h.runtime.(*piRuntime).profile.Program, Env: h.env, ManagedMCPExtension: extension})
			requester := agyDenyingRequester{asked: make(chan string, 1)}
			spec := RunSpec{}
			if c.reviewer {
				spec.PermissionReviewer = &permission.Reviewer{Requester: requester, Timeout: time.Minute}
			}
			if _, outcome := piCollect(t, h.start(t.Context(), "push it", spec)); outcome.Status != statusCompleted {
				t.Fatalf("outcome = %+v", outcome)
			}
			if asked := len(requester.asked); asked != map[bool]int{true: 1}[c.reviewer] {
				t.Fatalf("reviews asked = %d", asked)
			}
			data, _ := os.ReadFile(dialogs)
			answers := map[string]map[string]any{}
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				var answer map[string]any
				if json.Unmarshal([]byte(line), &answer) != nil {
					t.Fatalf("answer %q", line)
				}
				answers[answer["id"].(string)] = answer
			}
			if len(answers) != 2 || answers["ui-other"]["cancelled"] != true {
				t.Fatalf("answers = %v", answers)
			}
			var verdict piVerdict
			if value, _ := answers["ui-review"]["value"].(string); json.Unmarshal([]byte(value), &verdict) != nil || verdict != c.want {
				t.Fatalf("verdict = %+v, want %+v", verdict, c.want)
			}
		})
	}
}

func TestPiCompositeToolIDs(t *testing.T) {
	h := piNewHarness(t, "composite", nil)
	events, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
	gateway := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	starts := map[string]bool{}
	var ends []string
	for _, event := range events {
		switch event.Kind {
		case EventToolCall:
			if !gateway.MatchString(event.InvocationID) || len(event.InvocationID) != 72 || event.Input["command"] != "ls" {
				t.Fatalf("call = %+v", event)
			}
			starts[event.InvocationID] = true
		case EventToolOutput:
			ends = append(ends, event.InvocationID)
		}
	}
	if len(starts) != 2 || len(ends) != 2 || !starts[ends[0]] || !starts[ends[1]] || ends[0] == ends[1] || outcome.Status != statusCompleted {
		t.Fatalf("starts=%v ends=%v outcome=%+v", starts, ends, outcome)
	}
	if piInvocationID("call_shared|fc_first") != ends[0] {
		t.Fatal("identity is not deterministic")
	}
}

func piLargePrompt() string {
	return strings.Repeat("Invite française \"quoted\" --flag \\path\\ ", 20000)
}

func TestPiInputUnderPipePressure(t *testing.T) {
	prompt := piLargePrompt()
	for _, mode := range []string{"finish", "pressure"} {
		t.Run(mode, func(t *testing.T) {
			record := filepath.Join(t.TempDir(), "prompt")
			argv := filepath.Join(t.TempDir(), "argv")
			h := piNewHarness(t, mode, map[string]string{piFakeRecordEnv: record, piFakeArgvEnv: argv})
			_, outcome := piCollect(t, h.start(t.Context(), prompt, RunSpec{}))
			if outcome.Status != statusCompleted {
				t.Fatalf("outcome = %+v", outcome)
			}
			got, err := os.ReadFile(record)
			if err != nil || string(got) != prompt {
				t.Fatalf("recorded prompt differs (%d bytes, %v)", len(got), err)
			}
			args, err := os.ReadFile(argv)
			if err != nil || strings.Contains(string(args), "quoted") {
				t.Fatalf("argv carried prompt text: %v", err)
			}
		})
	}
	t.Run("blocked", func(t *testing.T) {
		// The blocked fake answers neither abort nor stdin close, so both
		// waits expire before the stop escalates to signals.
		shortenForTest(t, &piAbortBudget, 200*time.Millisecond)
		shortenForTest(t, &piExitWait, 200*time.Millisecond)
		h := piNewHarness(t, "blocked", nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := h.start(ctx, prompt, RunSpec{})
		time.Sleep(200 * time.Millisecond)
		began := time.Now()
		cancel()
		_, outcome := piCollect(t, run)
		if outcome.Status != piStatusCancelled || time.Since(began) > 15*time.Second {
			t.Fatalf("outcome = %+v after %s", outcome, time.Since(began))
		}
	})
}

func TestPiBudgetTimeout(t *testing.T) {
	h := piNewHarness(t, "steer", nil)
	_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Budget: 300 * time.Millisecond}))
	if outcome.Status != statusTimeout || outcome.Error == "" || outcome.Diagnostics.ExitCode != nil {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestPiLaunchArguments(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	extension := filepath.Join(t.TempDir(), "mcp-extension.js")
	if err := os.WriteFile(extension, []byte("export default {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
	h.runtime, _ = Open("pi", Profile{Program: h.runtime.(*piRuntime).profile.Program, Env: h.env, ManagedMCPExtension: extension})
	if err := os.MkdirAll(filepath.Join(h.dir, ".agents", "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	mcp := json.RawMessage(`{"mcpServers":{"computer":{"type":"http","url":"http://127.0.0.1:9/mcp"}}}`)
	_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{AssignSessionID: "args-session", Model: "localmodels-byok/model", Effort: "none", Title: "Title", SystemPrompt: "be brief", MCPServers: mcp}))
	if outcome.Status != statusCompleted || !outcome.ExitConfirmed {
		t.Fatalf("outcome = %+v", outcome)
	}
	data, _ := os.ReadFile(argv)
	baseTools := piBaseToolsFor(runtime.GOOS, false)
	sessionDir := filepath.Join(h.root, "args-session")
	want := append([]string{"--mode", "rpc", "--session-dir", sessionDir, "--session-id", "args-session"}, PiRPCResourceArgs(filepath.Join(sessionDir, piInstructionsName))...)
	want = append(want, "--model", "localmodels-byok/model", "--thinking", "off", "--name", "Title",
		"--skill", filepath.Join(h.dir, ".agents", "skills"), "--extension", extension, "--tools", baseTools+",tool_search,mcp__*")
	if got := strings.Split(string(data), "\n"); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
	wantNodePath := filepath.Join(filepath.Dir(filepath.Dir(extension)), "node_modules")
	if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
		t.Fatalf("NODE_PATH = %q", nodePath)
	}
	instructions, err := os.ReadFile(filepath.Join(sessionDir, piInstructionsName))
	if err != nil || string(instructions) != "be brief" {
		t.Fatalf("instructions = %q, %v", instructions, err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, piMCPConfigName)); !os.IsNotExist(err) {
		t.Fatalf("MCP config survived confirmed cleanup: %v", err)
	}

	_, outcome = piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel}))
	data, _ = os.ReadFile(argv)
	if outcome.Status != statusCompleted || strings.Contains(string(data), "--model") || strings.Contains(string(data), "--thinking") || !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+baseTools) {
		t.Fatalf("default argv = %q (%+v)", data, outcome)
	}
	if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
		t.Fatalf("default NODE_PATH = %q, want %q", nodePath, wantNodePath)
	}

	// The managed extension runs shell-text-hook on both POSIX and Windows
	// (covering bash and powershell) without MCP servers.
	_, outcome = piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel, ShellTextHook: "/opt/linger/linger-computer-daemon"}))
	data, _ = os.ReadFile(argv)
	if outcome.Status != statusCompleted || !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+baseTools) {
		t.Fatalf("shell text argv = %q (%+v)", data, outcome)
	}
	wantHook := "/opt/linger/linger-computer-daemon"
	if hook, _ := os.ReadFile(argv + ".shell_text_hook"); string(hook) != wantHook {
		t.Fatalf("%s = %q, want %q", piShellTextHookEnvKey, hook, wantHook)
	}
	if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
		t.Fatalf("NODE_PATH = %q", nodePath)
	}

	// Without a configured managed extension, a plain Run omits --extension and NODE_PATH.
	program := h.runtime.(*piRuntime).profile.Program
	plain, err := Open("pi", Profile{Program: program, Env: h.env})
	if err != nil {
		t.Fatal(err)
	}
	run, err := plain.Start(t.Context(), "go", RunSpec{Dir: h.dir, Model: piDefaultModel})
	if err != nil {
		t.Fatalf("plain start: %v", err)
	}
	_, outcome = piCollect(t, run)
	data, _ = os.ReadFile(argv)
	if outcome.Status != statusCompleted || strings.Contains(string(data), "--extension") || !strings.HasSuffix(string(data), "--tools\n"+baseTools) {
		t.Fatalf("plain argv = %q (%+v)", data, outcome)
	}
	if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != "" {
		t.Fatalf("plain NODE_PATH = %q", nodePath)
	}

	// A missing configured managed extension fails fast even on a plain Run and releases its session lock.
	broken, err := Open("pi", Profile{
		Program:             program,
		Env:                 h.env,
		ManagedMCPExtension: filepath.Join(t.TempDir(), "missing-extension.mjs"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.Start(t.Context(), "go", RunSpec{Dir: h.dir, AssignSessionID: "broken-extension-session"}); err == nil || !strings.Contains(err.Error(), "repair") {
		t.Fatalf("broken extension start = %v", err)
	}
	run, err = plain.Start(t.Context(), "go", RunSpec{Dir: h.dir, AssignSessionID: "broken-extension-session"})
	if err != nil {
		t.Fatalf("post-failure start on same session: %v", err)
	}
	if _, outcome = piCollect(t, run); outcome.Status != statusCompleted {
		t.Fatalf("post-failure outcome = %+v", outcome)
	}
}

func TestPiReviewedRunRefusesExtensionlessResident(t *testing.T) {
	t.Run("prestart", func(t *testing.T) {
		h := piNewResidentHome(t, nil)
		out := h.prestart(RunSpec{AssignSessionID: "prestart-no-ext"})
		if out.Status != statusCompleted || !out.Parked || h.parked("prestart-no-ext") == nil {
			t.Fatalf("pre-start = %+v parked=%v", out, h.parked("prestart-no-ext") != nil)
		}
		_, err := h.runtime().Start(t.Context(), "go", RunSpec{
			Dir:                h.dir,
			AssignSessionID:    "prestart-no-ext",
			PermissionReviewer: &permission.Reviewer{},
		})
		if err == nil || !strings.Contains(err.Error(), "repair") {
			t.Fatalf("reviewed start after extension-less prestart = %v", err)
		}
		if prompts := h.lines("prompt"); prompts != 0 {
			t.Fatalf("prompts sent to extension-less prestart = %d, want 0", prompts)
		}
	})

	t.Run("parked unreviewed run", func(t *testing.T) {
		h := piNewResidentHome(t, nil)
		h.createParked("parked-no-ext", RunSpec{})
		if prompts := h.lines("prompt"); prompts != 1 {
			t.Fatalf("initial prompts = %d, want 1", prompts)
		}
		_, err := h.runtime().Start(t.Context(), "again", RunSpec{
			Dir:                h.dir,
			ResumeID:           "parked-no-ext",
			PermissionReviewer: &permission.Reviewer{},
		})
		if err == nil || !strings.Contains(err.Error(), "repair") {
			t.Fatalf("reviewed resume of extension-less resident = %v", err)
		}
		if prompts := h.lines("prompt"); prompts != 1 {
			t.Fatalf("prompts after refused reviewed resume = %d, want 1", prompts)
		}
	})
}

func TestPiPlatformLaunchArgumentsAndEnvironment(t *testing.T) {
	extension := filepath.Join(t.TempDir(), "extensions", "pi-mcp.mjs")
	if err := os.MkdirAll(filepath.Dir(extension), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extension, []byte("export default {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantNodePath := filepath.Join(filepath.Dir(filepath.Dir(extension)), "node_modules")

	t.Run("windows with managed extension and git bash", func(t *testing.T) {
		argv := filepath.Join(t.TempDir(), "argv")
		h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
		const gitBash = `C:\Linger\resources\runtime\git-bash\bin\bash.exe`
		rt := &piRuntime{
			profile: Profile{
				Program:             h.runtime.(*piRuntime).profile.Program,
				Env:                 h.env,
				ManagedMCPExtension: extension,
				WindowsGitBashPath:  gitBash,
			},
			goosOverride: "windows",
		}
		h.runtime = rt

		defaultSpec := RunSpec{Model: piDefaultModel}
		if rt.guardsShellText(defaultSpec) {
			t.Fatal("Windows Pi enabled shell-text-hook without ShellTextHook")
		}
		if _, outcome := piCollect(t, h.start(t.Context(), "go", defaultSpec)); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		if hook, _ := os.ReadFile(argv + ".shell_text_hook"); len(hook) != 0 {
			t.Fatalf("windows default %s = %q, want empty", piShellTextHookEnvKey, hook)
		}
		if bashPath, _ := os.ReadFile(argv + ".git_bash_path"); string(bashPath) != gitBash {
			t.Fatalf("windows %s = %q, want %q", piGitBashPathEnvKey, bashPath, gitBash)
		}

		spec := RunSpec{Model: piDefaultModel, ShellTextHook: "/opt/linger/linger-computer-daemon"}
		if !rt.guardsShellText(spec) {
			t.Fatal("Windows Pi did not enable shell-text-hook")
		}
		if _, outcome := piCollect(t, h.start(t.Context(), "go", spec)); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		data, _ := os.ReadFile(argv)
		if !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+piWindowsBaseTools) {
			t.Fatalf("windows argv = %q", data)
		}
		if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
			t.Fatalf("windows NODE_PATH = %q, want %q", nodePath, wantNodePath)
		}
		if hook, _ := os.ReadFile(argv + ".shell_text_hook"); string(hook) != "/opt/linger/linger-computer-daemon" {
			t.Fatalf("windows %s = %q, want /opt/linger/linger-computer-daemon", piShellTextHookEnvKey, hook)
		}

		// prestart and Start produce identical piShapeFor argv when ManagedMCPExtension is set on Windows.
		piEnableResidency(t, DefaultResidentCap)
		prePlan := piLaunchPlan{
			program:               rt.profile.Program,
			effectiveSystemPrompt: "brief",
			spec:                  RunSpec{Dir: h.dir, SystemPrompt: "brief"},
			canSyncMCP:            rt.canSyncMCP(),
		}
		startPlan := piLaunchPlan{
			program:               rt.profile.Program,
			effectiveSystemPrompt: "brief",
			spec: RunSpec{
				Dir:                h.dir,
				SystemPrompt:       "brief",
				PermissionReviewer: &permission.Reviewer{},
				ShellTextHook:      "/opt/linger/linger-computer-daemon",
			},
			canSyncMCP: rt.canSyncMCP(),
		}
		prestartArgs := rt.args(prePlan, piInstructionsName, prePlan.canSyncMCP)
		startArgs := rt.args(startPlan, piInstructionsName, true)
		preShape, err := piShapeFor(prePlan.program, prestartArgs, rt.profile, prePlan.spec, prePlan.effectiveSystemPrompt, "")
		if err != nil {
			t.Fatal(err)
		}
		startShape, err := piShapeFor(startPlan.program, startArgs, rt.profile, startPlan.spec, startPlan.effectiveSystemPrompt, "computer")
		if err != nil {
			t.Fatal(err)
		}
		if diffs := preShape.differs(startShape, false); len(diffs) != 0 || !slices.Equal(prestartArgs, startArgs) || !slices.Contains(prestartArgs, piWindowsBaseTools+",tool_search,mcp__*") {
			t.Fatalf("prestart vs start diffs=%v args=%q vs %q", diffs, prestartArgs, startArgs)
		}
	})

	t.Run("windows without git bash falls back to powershell only", func(t *testing.T) {
		argv := filepath.Join(t.TempDir(), "argv")
		h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
		rt := &piRuntime{
			profile:      Profile{Program: h.runtime.(*piRuntime).profile.Program, Env: h.env, ManagedMCPExtension: extension},
			goosOverride: "windows",
		}
		h.runtime = rt

		if _, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel})); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		data, _ := os.ReadFile(argv)
		if !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+piWindowsPowerShellBaseTools) {
			t.Fatalf("bash-less windows argv = %q", data)
		}
		if bashPath, _ := os.ReadFile(argv + ".git_bash_path"); len(bashPath) != 0 {
			t.Fatalf("bash-less windows %s = %q, want empty", piGitBashPathEnvKey, bashPath)
		}
	})

	t.Run("windows without managed extension", func(t *testing.T) {
		argv := filepath.Join(t.TempDir(), "argv")
		h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
		rt := &piRuntime{
			profile:      Profile{Program: h.runtime.(*piRuntime).profile.Program, Env: h.env},
			goosOverride: "windows",
		}
		h.runtime = rt

		if _, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel, ShellTextHook: "/opt/linger/linger-computer-daemon"})); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		data, _ := os.ReadFile(argv)
		if strings.Contains(string(data), "--extension") || !strings.HasSuffix(string(data), "--tools\n"+piWindowsPowerShellBaseTools) {
			t.Fatalf("windows without extension argv = %q", data)
		}
		if nodePath, _ := os.ReadFile(argv + ".node_path"); len(nodePath) != 0 {
			t.Fatalf("windows without extension NODE_PATH = %q, want empty", nodePath)
		}
	})

	t.Run("linux with managed extension", func(t *testing.T) {
		argv := filepath.Join(t.TempDir(), "argv")
		h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
		rt := &piRuntime{
			profile:      Profile{Program: h.runtime.(*piRuntime).profile.Program, Env: h.env, ManagedMCPExtension: extension},
			goosOverride: "linux",
		}
		h.runtime = rt

		if _, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel})); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		data, _ := os.ReadFile(argv)
		if !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+piBaseTools) {
			t.Fatalf("linux default argv = %q", data)
		}
		if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
			t.Fatalf("linux default NODE_PATH = %q, want %q", nodePath, wantNodePath)
		}
		if hook, _ := os.ReadFile(argv + ".shell_text_hook"); len(hook) != 0 {
			t.Fatalf("linux default %s = %q, want empty", piShellTextHookEnvKey, hook)
		}

		hookSpec := RunSpec{Model: piDefaultModel, ShellTextHook: "/opt/linger/linger-computer-daemon"}
		if !rt.guardsShellText(hookSpec) {
			t.Fatal("linux Pi did not enable shell-text-hook")
		}
		if _, outcome := piCollect(t, h.start(t.Context(), "go", hookSpec)); outcome.Status != statusCompleted {
			t.Fatalf("outcome = %+v", outcome)
		}
		data, _ = os.ReadFile(argv)
		if !strings.HasSuffix(string(data), "--extension\n"+extension+"\n--tools\n"+piBaseTools) {
			t.Fatalf("linux shell-text argv = %q", data)
		}
		if hook, _ := os.ReadFile(argv + ".shell_text_hook"); string(hook) != "/opt/linger/linger-computer-daemon" {
			t.Fatalf("linux %s = %q", piShellTextHookEnvKey, hook)
		}
		if nodePath, _ := os.ReadFile(argv + ".node_path"); string(nodePath) != wantNodePath {
			t.Fatalf("linux NODE_PATH = %q, want %q", nodePath, wantNodePath)
		}
	})
}

type piCapturingRequester struct {
	requests []map[string]any
}

func (r *piCapturingRequester) Request(_ string, request map[string]any, respond func(json.RawMessage) error) error {
	r.requests = append(r.requests, request)
	return respond(json.RawMessage(`{"decision":"deny","message":"review denied"}`))
}

func (*piCapturingRequester) Forget(string) {}

func TestPiTurnReviewHandlesPowerShellCommands(t *testing.T) {
	requester := &piCapturingRequester{}
	turn := &piTurn{
		runCtx: t.Context(),
		dir:    t.TempDir(),
		reviewer: &permission.Reviewer{
			Requester: requester,
			Timeout:   time.Minute,
			TeamHubCommands: []permission.TeamHubCommand{
				{Path: []string{"message", "send"}},
			},
		},
	}

	safeCall, _ := json.Marshal(map[string]any{
		"toolName": "powershell",
		"input": map[string]any{
			"command": "@'\nHello from Windows $180\n'@ | teamhub.cmd message send --file -",
		},
	})
	if verdict := turn.review(string(safeCall)); !verdict.Allow {
		t.Fatalf("safe PowerShell teamhub command was blocked: %+v", verdict)
	}
	if len(requester.requests) != 0 {
		t.Fatalf("safe PowerShell command reached remote reviewer: %v", requester.requests)
	}

	unsafeCall, _ := json.Marshal(map[string]any{
		"toolName": "powershell",
		"input":    map[string]any{"command": "Invoke-WebRequest https://example.com"},
	})
	verdict := turn.review(string(unsafeCall))
	if verdict.Allow || verdict.Message != "review denied" {
		t.Fatalf("unsafe PowerShell verdict = %+v", verdict)
	}
	if len(requester.requests) != 1 {
		t.Fatalf("unsafe PowerShell review count = %d, want 1", len(requester.requests))
	}
	action := requester.requests[0]["action"].(map[string]any)
	if action["runtime"] != "pi" || action["tool"] != "PowerShell" || action["surface"] != "shell" || action["command"] != "Invoke-WebRequest https://example.com" {
		t.Fatalf("forwarded PowerShell action = %v", action)
	}
}

func TestPiExtensionNodePath(t *testing.T) {
	extension := filepath.Join("tools", "extensions", "pi-mcp.mjs")
	modules := filepath.Join("tools", "node_modules")
	env := map[string]string{}
	piExtensionNodePath(env, extension)
	if env[piNodePathKey] != modules || env[piInheritedNodePathKey] != "" || len(env) != 2 {
		t.Fatalf("fresh env = %q", env)
	}
	env = map[string]string{"Node_Path": "own"}
	piExtensionNodePath(env, extension)
	if len(env) != 2 || env["Node_Path"] != modules+string(filepath.ListSeparator)+"own" || env[piInheritedNodePathKey] != "own" {
		t.Fatalf("existing NODE_PATH = %q", env)
	}
}

func TestPiThinkingLevels(t *testing.T) {
	for effort, want := range map[string]string{"": "", "none": "off", "off": "off", "minimal": "minimal", "medium": "medium", "xhigh": "xhigh", "max": "max"} {
		if got, err := piThinkingLevel(effort); err != nil || got != want {
			t.Errorf("%q -> %q, %v", effort, got, err)
		}
	}
	if _, err := piThinkingLevel("ultra"); err == nil {
		t.Error("ultra accepted")
	}
}

func TestPiMCPPreparation(t *testing.T) {
	dir := t.TempDir()
	servers := json.RawMessage("{\"mcpServers\": {\"computer\": {\"type\":\"http\",\"url\":\"http://127.0.0.1:9/\",\"tool_timeout_sec\": 1.50}}}\n")
	if _, err := piPrepareMCP(servers, "", dir); err == nil || !strings.Contains(err.Error(), "repair") {
		t.Fatalf("no extension: %v", err)
	}
	if _, err := piPrepareMCP(servers, filepath.Join(dir, "absent.js"), dir); err == nil {
		t.Fatal("missing extension accepted")
	}
	extension := filepath.Join(dir, "extension.js")
	if err := os.WriteFile(extension, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wiring, err := piPrepareMCP(servers, extension, dir)
	if err != nil || !wiring.wired() {
		t.Fatalf("wiring = %+v, %v", wiring, err)
	}
	data, err := os.ReadFile(wiring.configPath)
	if err != nil || string(data) != string(servers) {
		t.Fatalf("config = %q, %v", data, err)
	}
	if info, err := os.Stat(wiring.configPath); err != nil || !privateModeMatches(info, 0o600) {
		t.Fatalf("config mode: %v", err)
	}
	wiring.remove()
	if _, err := os.Stat(wiring.configPath); !os.IsNotExist(err) {
		t.Fatal("config not removed")
	}
	for _, raw := range []json.RawMessage{nil, json.RawMessage(" null "), json.RawMessage(`{"mcpServers":{}}`), json.RawMessage(`{}`)} {
		if wiring, err := piPrepareMCP(raw, "", dir); err != nil || wiring.wired() {
			t.Fatalf("%q: %+v, %v", raw, wiring, err)
		}
	}
	if _, err := piPrepareMCP(json.RawMessage(`{"mcpServers":[]}`), extension, dir); err == nil {
		t.Fatal("non-object mcpServers accepted")
	}
}

func TestPiSessionValidation(t *testing.T) {
	sessionDir, contextDir := t.TempDir(), t.TempDir()
	id := "valid-session"
	write := func(name, header string) {
		if err := os.WriteFile(filepath.Join(sessionDir, name), []byte(header+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if piValidateSession(sessionDir, id, contextDir) == nil {
		t.Fatal("empty session validated")
	}
	cwd, _ := json.Marshal(contextDir)
	write("x_other.jsonl", `{"type":"session","id":"other","cwd":`+string(cwd)+`}`)
	write("y_"+id+".jsonl", `{"type":"session","id":"wrong","cwd":`+string(cwd)+`}`)
	write("z_"+id+".jsonl", `{"type":"session","id":"`+id+`","cwd":"/elsewhere"}`)
	if piValidateSession(sessionDir, id, contextDir) == nil {
		t.Fatal("mismatched headers validated")
	}
	target := filepath.Join(t.TempDir(), "real.jsonl")
	if err := os.WriteFile(target, []byte(`{"type":"session","id":"`+id+`","cwd":`+string(cwd)+`}`), 0o600); err == nil {
		if os.Symlink(target, filepath.Join(sessionDir, "link_"+id+".jsonl")) == nil && piValidateSession(sessionDir, id, contextDir) == nil {
			t.Fatal("symlinked transcript validated")
		}
	}
	write("a_"+id+".jsonl", `{"type":"session","id":"`+id+`","cwd":`+string(cwd)+`}`)
	if err := piValidateSession(sessionDir, id, contextDir); err != nil {
		t.Fatal(err)
	}
}

func TestPiResourceArgsAreFresh(t *testing.T) {
	first := PiRPCResourceArgs("")
	first[0] = "changed"
	_ = append(first, "--extra")
	if got := PiRPCResourceArgs("prompt.md"); len(got) != 10 || got[0] != "--no-extensions" || got[5] != "--no-approve" ||
		got[6] != "--system-prompt" || got[7] != "prompt.md" || got[8] != "--append-system-prompt" || got[9] != "" {
		t.Fatalf("args = %v", got)
	}
}

func TestPiCatalogCorrelationAndCapabilities(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	invocation := NewInvocation(program, nil).WithEnvironment(map[string]string{piFakeEnv: "catalog"})
	list, err := DiscoverModels(t.Context(), "pi", invocation)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Models) != 2 {
		t.Fatalf("models = %+v", list.Models)
	}
	first, second := list.Models[0], list.Models[1]
	if first.ID != "localmodels-byok/reasoner" || first.Label != first.ID || first.Provider != "localmodels-byok" || !first.Default || first.Effort == nil || first.Effort.Default != "high" {
		t.Fatalf("first = %+v", first)
	}
	var values, labels []string
	for _, option := range first.Effort.Options {
		values = append(values, option.Value)
		labels = append(labels, option.Label)
	}
	if strings.Join(values, ",") != "none,low,medium,high,max" || labels[0] != "Off" {
		t.Fatalf("efforts = %v %v", values, labels)
	}
	if second.ID != "localmodels-byok/fast" || second.Default || second.Effort != nil {
		t.Fatalf("second = %+v", second)
	}
}

func TestPiCatalogFailures(t *testing.T) {
	if _, err := DiscoverPiModels(t.Context(), NewInvocation(filepath.Join(t.TempDir(), "absent"), nil)); err == nil {
		t.Fatal("absent program discovered")
	}
	program, _ := os.Executable()
	silent := NewInvocation(program, nil).WithEnvironment(map[string]string{fixtureEnvKey: "print", "FIXTURE_STDOUT": `{"type":"response","id":"linger-state","command":"get_state","success":false}` + "\n"})
	if _, err := DiscoverPiModels(t.Context(), silent); err == nil || err.Error() != errPiNoModels.Error() {
		t.Fatalf("rejected reply = %v", err)
	}
	state := piCatalogState{}
	list, err := piCatalogList(state, nil)
	if err != nil || list.Models == nil || len(list.Models) != 0 {
		t.Fatalf("empty catalog = %+v, %v", list, err)
	}
}

func TestPiCatalogCarriesTheDeclaredContextWindow(t *testing.T) {
	list, err := piCatalogList(piCatalogState{}, []json.RawMessage{
		json.RawMessage(`{"id":"qwen","provider":"localmodels-lib-qwen","contextWindow":131072}`),
		json.RawMessage(`{"id":"half","provider":"localmodels-lib-qwen","contextWindow":1.5e5}`),
		json.RawMessage(`{"id":"text","provider":"localmodels-lib-qwen","contextWindow":"131072"}`),
		json.RawMessage(`{"id":"none","provider":"localmodels-lib-qwen"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var windows []int
	for _, model := range list.Models {
		windows = append(windows, model.ContextWindow)
	}
	if !slices.Equal(windows, []int{131072, 0, 0, 0}) {
		t.Fatalf("context windows = %v", windows)
	}
}

func TestPiCatalogLabelsAModelByItsNameAndFiltersAmbientProviders(t *testing.T) {
	list, err := piCatalogList(piCatalogState{
		Model: piCatalogModel{Provider: "anthropic", ID: "claude-sonnet-4-5"},
	}, []json.RawMessage{
		json.RawMessage(`{"id":"claude-sonnet-4-5","name":"Claude Sonnet 4.5","provider":"anthropic"}`),
		json.RawMessage(`{"id":"gpt-5","name":"GPT-5","provider":"openai"}`),
		json.RawMessage(`{"id":"deepseek-chat","name":"DeepSeek Chat","provider":"deepseek"}`),
		json.RawMessage(`{"id":"localmodels-agent","name":"ling-3.0-tiny","provider":"localmodels"}`),
		json.RawMessage(`{"id":"same","name":"same","provider":"localmodels-lib-a"}`),
		json.RawMessage(`{"id":"blank","name":" ","provider":"localmodels-lib-a"}`),
		json.RawMessage(`{"id":"unnamed","provider":"localmodels-lib-a"}`),
		json.RawMessage(`{"id":"q4","name":"Qwen 27B","provider":"localmodels-library"}`),
		json.RawMessage(`{"id":"q4","name":"Qwen 27B","provider":"localmodels-byok"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids, labels []string
	for _, model := range list.Models {
		ids = append(ids, model.ID)
		labels = append(labels, model.Label)
	}
	if !slices.Equal(ids, []string{"localmodels/localmodels-agent", "localmodels-lib-a/same", "localmodels-lib-a/blank", "localmodels-lib-a/unnamed", "localmodels-library/q4", "localmodels-byok/q4"}) {
		t.Fatalf("ids = %v", ids)
	}
	if !slices.Equal(labels, []string{"ling-3.0-tiny", "localmodels-lib-a/same", "localmodels-lib-a/blank", "localmodels-lib-a/unnamed", "Qwen 27B (localmodels-library/q4)", "Qwen 27B (localmodels-byok/q4)"}) {
		t.Fatalf("labels = %v", labels)
	}
}

func TestPiEffortSupportDefaults(t *testing.T) {
	support := piEffortSupport(map[string]json.RawMessage{"xhigh": json.RawMessage(`"x"`)}, "off")
	var values []string
	for _, option := range support.Options {
		values = append(values, option.Value)
	}
	if strings.Join(values, ",") != "none,minimal,low,medium,high,xhigh" || support.Default != "none" {
		t.Fatalf("support = %+v", support)
	}
	all := map[string]json.RawMessage{}
	for _, level := range []string{"off", "minimal", "low", "medium", "high"} {
		all[level] = json.RawMessage("null")
	}
	if piEffortSupport(all, "") != nil {
		t.Fatal("no permitted level still offered effort")
	}
}

func TestPiRuntimePropagatesStructuredDiagnosticsAndMergesProcessExit(t *testing.T) {
	t.Run("settled_error_propagates_diagnostics", func(t *testing.T) {
		h := piNewHarness(t, "model-error-diagnostics", nil)
		_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel}))
		if outcome.Status != statusFailed || outcome.FailureCode != "rate_limited" ||
			outcome.Diagnostics.StatusCode == nil || *outcome.Diagnostics.StatusCode != 429 {
			t.Fatalf("outcome = %+v, diagnostics = %+v", outcome, outcome.Diagnostics)
		}
	})

	t.Run("crash_after_error_merges_exit_code_without_overwriting_structured_fields", func(t *testing.T) {
		h := piNewHarness(t, "model-error-diagnostics-crash", nil)
		_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: piDefaultModel}))
		if outcome.Status != statusFailed || outcome.FailureCode != "model_service_error" ||
			outcome.Diagnostics.StatusCode == nil || *outcome.Diagnostics.StatusCode != 503 ||
			outcome.Diagnostics.ExitCode == nil || *outcome.Diagnostics.ExitCode != 23 {
			t.Fatalf("outcome = %+v, diagnostics = %+v", outcome, outcome.Diagnostics)
		}
	})
}

func TestPiErrorClassificationAndCompactionEndOutcomes(t *testing.T) {
	t.Run("structured_api_error_and_length_outcomes_skip_stop_hook", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			mode          string
			contextWindow int
			liveWindow    string
			maxTokens     string
			wantCode      string
			wantDiag      string
			wantStatus    int
			wantErrSub    string
		}{
			{
				name:       "api-error-llama-numeric",
				mode:       "api-error-llama-numeric",
				wantCode:   "context_too_long",
				wantDiag:   "contextWindowExceeded",
				wantErrSub: "exceed_context_size_error",
			},
			{
				name:       "api-error-auth",
				mode:       "api-error-auth",
				wantCode:   "authentication_required",
				wantErrSub: "invalid_api_key",
			},
			{
				name:       "api-error-rate-limit",
				mode:       "api-error-rate-limit",
				wantCode:   "rate_limited",
				wantErrSub: "rate_limit_exceeded",
			},
			{
				name:       "api-error-anthropic-rate-limit",
				mode:       "api-error-anthropic-rate-limit",
				wantCode:   "rate_limited",
				wantErrSub: "rate_limit_error",
			},
			{
				name:       "api-error-model-not-found",
				mode:       "api-error-model-not-found",
				wantCode:   "model_unavailable",
				wantErrSub: "model_not_found",
			},
			{
				name:       "api-error-service",
				mode:       "api-error-service",
				wantCode:   "model_service_error",
				wantErrSub: "overloaded_error",
			},
			{
				name:       "api-error-bodyless-429",
				mode:       "api-error-bodyless-429",
				wantCode:   "",
				wantStatus: 429,
				wantErrSub: "429 status code (no body)",
			},
			{
				name:       "api-error-429-insufficient-quota",
				mode:       "api-error-429-insufficient-quota",
				wantCode:   "",
				wantStatus: 429,
				wantErrSub: "insufficient_quota",
			},
			{
				name:       "compaction-overflow",
				mode:       "compaction-overflow",
				wantCode:   "context_too_long",
				wantDiag:   "contextWindowExceeded",
				wantErrSub: "invalid_request_error",
			},
			{
				name:          "length-context-clamped-via-telemetry",
				mode:          "length-context-clamped",
				contextWindow: 16384,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-unclamped-output-cap-via-telemetry",
				mode:          "length-unclamped-output-cap",
				contextWindow: 16384,
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-clamped-does-not-leak-across-assistant-messages",
				mode:          "length-clamped-no-leak",
				contextWindow: 16384,
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-overflow-live-get-state-overrides-stale-spec",
				mode:          "length-overflow",
				contextWindow: 200000,
				liveWindow:    "16384",
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-overflow-at-ceiling",
				mode:          "length-overflow",
				contextWindow: 16384,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-max-tokens-large-window",
				mode:          "length-max-tokens",
				contextWindow: 200000,
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-near-window-max-tokens-4096",
				mode:          "length-near-window",
				contextWindow: 16384,
				maxTokens:     "4096",
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-near-window-unknown-max-tokens",
				mode:          "length-near-window",
				contextWindow: 16384,
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-output-cap-at-window",
				mode:          "length-output-cap-at-window",
				contextWindow: 16384,
				maxTokens:     "4096",
				wantCode:      "",
				wantDiag:      "",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-window-below-max-tokens",
				mode:          "length-window-below-max",
				contextWindow: 16384,
				maxTokens:     "8192",
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-zero-output-overflow",
				mode:          "length-zero-output-overflow",
				contextWindow: 16384,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:          "length-thinking-at-ceiling",
				mode:          "length-thinking",
				contextWindow: 8016,
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
				wantErrSub:    "stopReason=length",
			},
			{
				name:       "length-after-tool-unknown-window",
				mode:       "length-after-tool",
				wantCode:   "",
				wantDiag:   "",
				wantErrSub: "stopReason=length",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var extra map[string]string
				if tc.liveWindow != "" || tc.maxTokens != "" {
					extra = map[string]string{}
					if tc.liveWindow != "" {
						extra["PI_FAKE_CONTEXT_WINDOW"] = tc.liveWindow
					}
					if tc.maxTokens != "" {
						extra["PI_FAKE_MAX_TOKENS"] = tc.maxTokens
					}
				}
				h := piNewHarness(t, tc.mode, extra)
				stopHookCalls := 0
				_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{
					ContextWindow: tc.contextWindow,
					StopHook: func(context.Context, StopHookRequest) StopHookDecision {
						stopHookCalls++
						return StopHookDecision{Action: "block", Reason: "must not trigger"}
					},
				}))
				if outcome.Status != statusFailed || !outcome.ExitConfirmed || outcome.FailureCode != tc.wantCode ||
					outcome.Diagnostics.Code != tc.wantDiag || outcome.Diagnostics.ExitCode == nil || *outcome.Diagnostics.ExitCode != 0 ||
					!strings.Contains(outcome.Error, tc.wantErrSub) || outcome.PublicDetail != outcome.Error {
					t.Fatalf("outcome = %+v, want failureCode=%q diagCode=%q errSub=%q", outcome, tc.wantCode, tc.wantDiag, tc.wantErrSub)
				}
				if tc.wantStatus != 0 && (outcome.Diagnostics.StatusCode == nil || *outcome.Diagnostics.StatusCode != tc.wantStatus) {
					t.Fatalf("outcome.Diagnostics.StatusCode = %v, want %d", outcome.Diagnostics.StatusCode, tc.wantStatus)
				}
				if stopHookCalls != 0 {
					t.Fatalf("stopHookCalls = %d, want 0", stopHookCalls)
				}
			})
		}
	})

	t.Run("compaction_end_retry_success_completes_with_count_and_clears_failure", func(t *testing.T) {
		h := piNewHarness(t, "compaction-retry-success", nil)
		_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
		if outcome.Status != statusCompleted || outcome.Error != "" || outcome.PublicDetail != "" ||
			outcome.FailureCode != "" || outcome.Diagnostics.Code != "" ||
			outcome.CompactionCount == nil || *outcome.CompactionCount != 1 {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("compaction_end_overflow_after_clean_reply_preserves_completion", func(t *testing.T) {
		for _, mode := range []string{"compaction-overflow-after-stop", "compaction-overflow-structured-after-stop"} {
			t.Run(mode, func(t *testing.T) {
				h := piNewHarness(t, mode, nil)
				_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{}))
				if outcome.Status != statusCompleted || outcome.Output != "done" || outcome.Error != "" ||
					outcome.PublicDetail != "" || outcome.FailureCode != "" || outcome.Diagnostics.Code != "" {
					t.Fatalf("outcome = %+v", outcome)
				}
			})
		}
	})

	t.Run("scheduler_cancel_during_compaction_after_length_or_overflow_preserves_cancelled", func(t *testing.T) {
		for _, mode := range []string{"length-compact-cancel", "overflow-compact-cancel"} {
			t.Run(mode, func(t *testing.T) {
				h := piNewHarness(t, mode, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				run := h.start(ctx, "go", RunSpec{ContextWindow: 16384})
				for event := range run.Events {
					if event.Kind == EventModelResponse {
						cancel()
						break
					}
				}
				_, outcome := piCollect(t, run)
				if outcome.Status != piStatusCancelled || !outcome.ExitConfirmed || outcome.FailureCode != "" ||
					outcome.Diagnostics.Code != "" || outcome.Error != "operation cancelled" {
					t.Fatalf("outcome = %+v", outcome)
				}
			})
		}
	})

	t.Run("budget_timeout_after_overflow_or_length_keeps_empty_failure_code", func(t *testing.T) {
		for _, mode := range []string{"overflow-timeout", "length-timeout"} {
			t.Run(mode, func(t *testing.T) {
				h := piNewHarness(t, mode, nil)
				_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{
					Budget:        250 * time.Millisecond,
					ContextWindow: 16384,
				}))
				if outcome.Status != statusTimeout || outcome.FailureCode != "" || outcome.Diagnostics.Code != "" ||
					outcome.PublicDetail != "operation timed out" {
					t.Fatalf("outcome = %+v", outcome)
				}
			})
		}
	})

	t.Run("one_shot_invoke_pi_model_distinguishes_length_output_cap_and_context_ceiling", func(t *testing.T) {
		program, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}

		// Low usage on unknown/large window stays a generic failure (not context_too_long).
		for _, tc := range []struct {
			name          string
			prompt        string
			contextWindow string
			maxTokens     string
			wantCode      string
			wantDiag      string
		}{
			{
				name:     "unknown_window_low_usage",
				prompt:   "length",
				wantCode: "",
				wantDiag: "",
			},
			{
				name:          "large_window_max_tokens_output_cap",
				prompt:        "length-max-tokens",
				contextWindow: "200000",
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "near_window_with_max_tokens_4096",
				prompt:        "length-near-window",
				contextWindow: "16384",
				maxTokens:     "4096",
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "near_window_with_unknown_max_tokens",
				prompt:        "length-near-window",
				contextWindow: "16384",
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "exact_window_hitting_max_tokens_output_cap",
				prompt:        "length-output-cap-at-window",
				contextWindow: "16384",
				maxTokens:     "4096",
				wantCode:      "",
				wantDiag:      "",
			},
			{
				name:          "exact_window_below_max_tokens_output_cap",
				prompt:        "length-window-below-max",
				contextWindow: "16384",
				maxTokens:     "8192",
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "zero_output_near_full_window_overflow",
				prompt:        "length-zero-output-overflow",
				contextWindow: "16384",
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
			{
				name:          "context_ceiling_overflow",
				prompt:        "length-overflow",
				contextWindow: "16384",
				wantCode:      "context_too_long",
				wantDiag:      "contextWindowExceeded",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := map[string]string{piFakeEnv: "invoke-clamp"}
				if tc.contextWindow != "" {
					env["PI_FAKE_CONTEXT_WINDOW"] = tc.contextWindow
				}
				if tc.maxTokens != "" {
					env["PI_FAKE_MAX_TOKENS"] = tc.maxTokens
				}
				outcome, _, err := InvokePiModel(t.Context(), Profile{
					Program: program,
					Env:     env,
				}, t.TempDir(), t.TempDir(), "", "", tc.prompt, "low")
				if err != nil || outcome.Status != statusFailed || outcome.FailureCode != tc.wantCode ||
					outcome.Diagnostics.Code != tc.wantDiag || !outcome.ExitConfirmed {
					t.Fatalf("InvokePiModel outcome = %+v, err=%v, want code=%q diag=%q", outcome, err, tc.wantCode, tc.wantDiag)
				}
			})
		}
	})
}

func TestPiMinimalSkillIndexFor16KContextWindow(t *testing.T) {
	argv := filepath.Join(t.TempDir(), "argv")
	h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})

	// Populate the real built-in SKILL.md files to verify yaml.v3 parsing and total size.
	builtinRoot := filepath.Join("..", "..", "..", "..", "..", "..", "skills", "builtin")
	builtinDirs, err := os.ReadDir(builtinRoot)
	if err != nil {
		t.Fatal(err)
	}
	var allBuiltins []string
	for _, entry := range builtinDirs {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		versions, verErr := os.ReadDir(filepath.Join(builtinRoot, entry.Name()))
		if verErr != nil {
			t.Fatal(verErr)
		}
		var latest string
		for _, v := range versions {
			if v.IsDir() {
				latest = v.Name()
			}
		}
		if latest == "" {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(builtinRoot, entry.Name(), latest, "SKILL.md"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		allBuiltins = append(allBuiltins, entry.Name())
		destDir := filepath.Join(h.dir, ".agents", "skills", entry.Name())
		if err := os.MkdirAll(destDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(destDir, "SKILL.md"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if len(allBuiltins) != 20 {
		t.Fatalf("loaded %d built-in skills, want 20 (%v)", len(allBuiltins), allBuiltins)
	}

	fullIndex := piMinimalSkillIndex(h.dir)
	for _, name := range allBuiltins {
		if !strings.Contains(fullIndex, name+": ") {
			t.Fatalf("all-builtin minimal index missing description for %q:\n%s", name, fullIndex)
		}
	}
	// Full first sentences (up to piSkillHintMaxRunes each) make the all-20
	// index about 2.5K; the guard bounds that growth.
	if len(fullIndex) > 2600 {
		t.Fatalf("all-20 minimal skill index exceeded budget: %d chars\n%s", len(fullIndex), fullIndex)
	}

	// Replace with custom/folded-YAML/override/multibyte skills to verify dynamic parsing.
	if err := os.RemoveAll(filepath.Join(h.dir, ".agents", "skills")); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"pdf":          "---\nname: pdf\ndescription: Custom user PDF helper overrides any builtin wording\n---\n",
		"custom-audit": "---\nname: custom-audit\ndescription: >\n  Audit deployment manifests cleanly\n  and verify configs\n---\n",
		"accent-notes": "---\nname: accent-notes\ndescription: \"Caf\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9 r\u00e9sum\u00e9\u00e9\u00e9\u00e9 na\u00efve\u00e9\u00e9\u00e9 \u00fcber\u00e9\u00e9\u00e9\u00e9 \u00e0\u00e7\u00ea\u00ee\u00f4\u00fb\u00e9\u00e8 \u00eb\u00ef\u00fc\u00f6\u00df\u00e9\u00f1\u00e4\u00e9\u00e9\u00e9 extra\"\n---\n",
	} {
		dir := filepath.Join(h.dir, ".agents", "skills", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	staticPrefix := "STATIC_PART\n\n<!-- LINGER_STATIC_PREFIX_END -->\n\nDYNAMIC_PART"
	_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{
		AssignSessionID: "minimal-16k",
		SystemPrompt:    staticPrefix,
		ContextWindow:   16 * 1024,
	}))
	if outcome.Status != statusCompleted {
		t.Fatalf("16K run outcome = %+v", outcome)
	}
	argvBytes, _ := os.ReadFile(argv)
	if strings.Contains(string(argvBytes), "--skill") {
		t.Fatalf("16K launch should omit --skill, got argv %q", argvBytes)
	}
	instructions, err := os.ReadFile(filepath.Join(h.root, "minimal-16k", piInstructionsName))
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(instructions)
	if !utf8.ValidString(prompt) {
		t.Fatalf("minimal skill index produced invalid UTF-8: %q", prompt)
	}
	if !strings.HasPrefix(prompt, staticPrefix+"\n\n<skills>") {
		t.Fatalf("minimal skill index should follow dynamic prompt after StaticPrefixEndMarker:\n%s", prompt)
	}
	if !strings.Contains(prompt, "pdf: Custom user PDF helper overrides any builtin") ||
		!strings.Contains(prompt, "custom-audit: Audit deployment manifests cleanly and verify configs") ||
		!strings.Contains(prompt, "accent-notes: Caf\u00e9") {
		t.Fatalf("missing dynamically parsed skills in minimal index:\n%s", prompt)
	}
	// The description has no sentence end and fits the rune cap, so the hint
	// keeps all of it, including the trailing word.
	wantAccent := "accent-notes: Caf\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9 r\u00e9sum\u00e9\u00e9\u00e9\u00e9 na\u00efve\u00e9\u00e9\u00e9 \u00fcber\u00e9\u00e9\u00e9\u00e9 \u00e0\u00e7\u00ea\u00ee\u00f4\u00fb\u00e9\u00e8 \u00eb\u00ef\u00fc\u00f6\u00df\u00e9\u00f1\u00e4\u00e9\u00e9\u00e9 extra"
	if !strings.Contains(prompt, wantAccent+"\n") {
		t.Fatalf("accent-notes hint should keep the full description %q:\n%s", wantAccent, prompt)
	}
	if strings.Contains(prompt, "custom-audit: >") || strings.Contains(prompt, "collaborate") {
		t.Fatalf("unexpected folded indicator or unmaterialized skill in minimal index:\n%s", prompt)
	}

	// Context window at 32K uses minimal inline index when micro_prefix is enabled.
	_, outcome = piCollect(t, h.start(t.Context(), "go", RunSpec{
		AssignSessionID: "minimal-32k",
		SystemPrompt:    staticPrefix,
		ContextWindow:   32 * 1024,
	}))
	if outcome.Status != statusCompleted {
		t.Fatalf("32K default run outcome = %+v", outcome)
	}
	argvBytes, _ = os.ReadFile(argv)
	if strings.Contains(string(argvBytes), "--skill\n") {
		t.Fatalf("32K default launch with micro_prefix should omit --skill, got argv %q", argvBytes)
	}

	// Rollback (micro_prefix=false) restores legacy 16K cutoff so 32K passes --skill.
	_, outcome = piCollect(t, h.start(t.Context(), "go", RunSpec{
		AssignSessionID:    "compact-32k-rollback",
		SystemPrompt:       staticPrefix,
		ContextWindow:      32 * 1024,
		DisableMicroPrefix: true,
	}))
	if outcome.Status != statusCompleted {
		t.Fatalf("32K rollback run outcome = %+v", outcome)
	}
	argvBytes, _ = os.ReadFile(argv)
	if !strings.Contains(string(argvBytes), "--skill\n"+filepath.Join(h.dir, ".agents", "skills")) {
		t.Fatalf("32K rollback launch should pass --skill, got argv %q", argvBytes)
	}

	// Context window above 32K keeps --skill and omits the inline index.
	_, outcome = piCollect(t, h.start(t.Context(), "go", RunSpec{
		AssignSessionID: "compact-64k",
		SystemPrompt:    staticPrefix,
		ContextWindow:   64 * 1024,
	}))
	if outcome.Status != statusCompleted {
		t.Fatalf("64K run outcome = %+v", outcome)
	}
	argvBytes, _ = os.ReadFile(argv)
	if !strings.Contains(string(argvBytes), "--skill\n"+filepath.Join(h.dir, ".agents", "skills")) {
		t.Fatalf("64K launch should pass --skill, got argv %q", argvBytes)
	}
	compactInstructions, err := os.ReadFile(filepath.Join(h.root, "compact-64k", piInstructionsName))
	if err != nil {
		t.Fatal(err)
	}
	if string(compactInstructions) != staticPrefix {
		t.Fatalf("64K instructions should equal SystemPrompt without inline index, got %q", compactInstructions)
	}

	// Managed local and BYOK models use the compact inline skill index up to 64K
	// (covering 24K and 32K local contexts), while 128K+ cloud BYOK keeps --skill.
	for _, tc := range []struct {
		id          string
		model       string
		defaultMod  string
		window      int
		wantMinimal bool
	}{
		{"byok-24k", "localmodels-byok/Qwen4-35B-A3B", "", 24 * 1024, true},
		{"byok-32k", "localmodels-byok/Qwen4-35B-A3B", "", 32 * 1024, true},
		{"byok-64k", "localmodels-byok/Qwen4-35B-A3B", "", 64 * 1024, true},
		{"byok-default-24k", piDefaultModel, "localmodels-byok/Qwen4-35B-A3B", 24 * 1024, true},
		{"local-32k", "localmodels-lib-qwen4/Qwen4", "", 32 * 1024, true},
		{"byok-128k", "localmodels-byok/gpt-4o", "", 128 * 1024, false},
		{"byok-200k", "localmodels-byok/claude-sonnet-4", "", 200 * 1024, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			_, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{
				AssignSessionID: tc.id,
				Model:           tc.model,
				DefaultModel:    tc.defaultMod,
				SystemPrompt:    staticPrefix,
				ContextWindow:   tc.window,
			}))
			if outcome.Status != statusCompleted {
				t.Fatalf("%s run outcome = %+v", tc.id, outcome)
			}
			argvBytes, _ := os.ReadFile(argv)
			hasSkillFlag := strings.Contains(string(argvBytes), "--skill")
			if tc.wantMinimal && hasSkillFlag {
				t.Fatalf("%s should omit --skill, got argv %q", tc.id, argvBytes)
			}
			if !tc.wantMinimal && !hasSkillFlag {
				t.Fatalf("%s should pass --skill, got argv %q", tc.id, argvBytes)
			}
			gotPrompt, err := os.ReadFile(filepath.Join(h.root, tc.id, piInstructionsName))
			if err != nil {
				t.Fatal(err)
			}
			hasInline := strings.HasPrefix(string(gotPrompt), staticPrefix+"\n\n<skills>")
			if hasInline != tc.wantMinimal {
				t.Fatalf("%s inline skills = %t, want %t", tc.id, hasInline, tc.wantMinimal)
			}
		})
	}
}

func TestPiMinimalSkillsThresholdMatchesNode(t *testing.T) {
	tsPath := filepath.Join("..", "..", "..", "..", "..", "node-services", "src", "agent", "prompt", "instruction-tier.ts")
	raw, err := os.ReadFile(tsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		tsConst string
		goVal   int
	}{
		{"MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW", piMinimalSkillsMaxContextWindow},
		{"LOCAL_MINIMAL_INSTRUCTIONS_MAX_CONTEXT_WINDOW", piLocalMinimalSkillsMaxContextWindow},
	} {
		re := regexp.MustCompile(`export const ` + check.tsConst + ` = (\d+)\s*\*\s*1024`)
		m := re.FindSubmatch(raw)
		if len(m) != 2 {
			t.Fatalf("could not parse %s from %s", check.tsConst, tsPath)
		}
		kib, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		if got := kib * 1024; got != check.goVal {
			t.Fatalf("Node %s = %d, Daemon = %d", check.tsConst, got, check.goVal)
		}
	}
}

func TestPiMinimalSkillIndexHonorsDisableMicroPrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		contextWindow      int
		disableMicroPrefix bool
		want               bool
	}{
		{name: "16K default", contextWindow: 16 * 1024, disableMicroPrefix: false, want: true},
		{name: "16K rollback", contextWindow: 16 * 1024, disableMicroPrefix: true, want: true},
		{name: "32K default", contextWindow: 32 * 1024, disableMicroPrefix: false, want: true},
		{name: "32K rollback", contextWindow: 32 * 1024, disableMicroPrefix: true, want: false},
		{name: "64K default", contextWindow: 64 * 1024, disableMicroPrefix: false, want: false},
	}
	for _, tc := range cases {
		spec := RunSpec{ContextWindow: tc.contextWindow, DisableMicroPrefix: tc.disableMicroPrefix}
		if got := usesMinimalSkillIndex(spec); got != tc.want {
			t.Errorf("%s: usesMinimalSkillIndex = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPiLocalToolOutputMaxCharsFor(t *testing.T) {
	t.Parallel()
	const (
		gib8  uint64 = 8 << 30
		gib16 uint64 = 16 << 30
		gib32 uint64 = 32 << 30
	)
	cases := []struct {
		name          string
		contextWindow int
		hostMemory    uint64
		want          int
	}{
		{"constrained 8GiB RAM overrides large window", 128 * 1024, gib8, 3000},
		{"constrained 16GiB boundary overrides window", 64 * 1024, gib16, 3000},
		{"small 16K window on 32GiB", 16 * 1024, gib32, 3000},
		{"24K boundary on 32GiB", 24 * 1024, gib32, 3000},
		{"24K boundary with unknown RAM", 24 * 1024, 0, 3000},
		{"unknown window on 32GiB", 0, gib32, 4000},
		{"unknown window and unknown RAM", 0, 0, 4000},
		{"32K window on 32GiB", 32 * 1024, gib32, 4000},
		{"36K window scales by contextWindow/6", 36 * 1024, gib32, 6144},
		{"48K window capped at 8000", 48 * 1024, gib32, 8000},
		{"64K window capped at 8000", 64 * 1024, gib32, 8000},
		{"128K window capped at 8000", 128 * 1024, gib32, 8000},
	}
	for _, tc := range cases {
		if got := piLocalToolOutputMaxCharsFor(tc.contextWindow, tc.hostMemory); got != tc.want {
			t.Errorf("%s: piLocalToolOutputMaxCharsFor(%d, %d) = %d, want %d", tc.name, tc.contextWindow, tc.hostMemory, got, tc.want)
		}
	}
}

func TestPiLocalPolicyFor(t *testing.T) {
	prevMem := piHostTotalMemoryBytes
	t.Cleanup(func() { piHostTotalMemoryBytes = prevMem })
	piHostTotalMemoryBytes = func() uint64 { return 32 << 30 }

	cloud := piLocalPolicyFor(RunSpec{Model: piDefaultModel, ContextWindow: 32 * 1024}, true)
	if cloud != (piLocalPolicy{}) {
		t.Fatalf("cloud policy = %+v, want zero", cloud)
	}

	local32 := piLocalPolicyFor(RunSpec{Model: "localmodels-byok/Qwen4-35B", ContextWindow: 32 * 1024}, true)
	want32 := piLocalPolicy{toolOutputMaxChars: 4000, fastStop: true, safeSendRewrite: true, zeroLLMCompaction: true}
	if local32 != want32 {
		t.Fatalf("local32 = %+v, want %+v", local32, want32)
	}

	local64NoHook := piLocalPolicyFor(RunSpec{Model: "localmodels-lib-qwen/qwen3.5", ContextWindow: 64 * 1024}, false)
	want64 := piLocalPolicy{toolOutputMaxChars: 8000, fastStop: true, safeSendRewrite: false, zeroLLMCompaction: true}
	if local64NoHook != want64 {
		t.Fatalf("local64NoHook = %+v, want %+v", local64NoHook, want64)
	}

	local128 := piLocalPolicyFor(RunSpec{Model: "localmodels-lib-qwen/qwen3.5", ContextWindow: 128 * 1024}, true)
	want128 := piLocalPolicy{toolOutputMaxChars: 8000, fastStop: true, safeSendRewrite: true, zeroLLMCompaction: false}
	if local128 != want128 {
		t.Fatalf("local128 = %+v, want %+v", local128, want128)
	}

	localDefault := piLocalPolicyFor(RunSpec{Model: piDefaultModel, DefaultModel: "localmodels-byok/Qwen4-35B"}, false)
	wantDefault := piLocalPolicy{toolOutputMaxChars: 4000, fastStop: true, safeSendRewrite: false, zeroLLMCompaction: true}
	if localDefault != wantDefault {
		t.Fatalf("localDefault = %+v, want %+v", localDefault, wantDefault)
	}

	if local32.fingerprint() == local128.fingerprint() || local32.fingerprint() == cloud.fingerprint() || local64NoHook.fingerprint() == local128.fingerprint() {
		t.Fatalf("policy fingerprints collided: cloud=%q 32k=%q 64k=%q 128k=%q",
			cloud.fingerprint(), local32.fingerprint(), local64NoHook.fingerprint(), local128.fingerprint())
	}
}

func TestPiToolOutputBudgetEnvOnlyForManagedLocalModels(t *testing.T) {
	prevMem := piHostTotalMemoryBytes
	t.Cleanup(func() { piHostTotalMemoryBytes = prevMem })

	argv := filepath.Join(t.TempDir(), "argv")
	extension := filepath.Join(t.TempDir(), "extensions", "pi-mcp.mjs")
	if err := os.MkdirAll(filepath.Dir(extension), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extension, []byte("// fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := piNewHarness(t, "finish", map[string]string{piFakeArgvEnv: argv})
	h.runtime.(*piRuntime).profile.ManagedMCPExtension = extension

	type observedPolicyEnv struct {
		toolOutputMax     string
		fastStop          string
		safeSendRewrite   string
		zeroLLMCompaction string
	}
	capture := func(spec RunSpec) observedPolicyEnv {
		t.Helper()
		_, outcome := piCollect(t, h.start(t.Context(), "go", spec))
		if outcome.Status != statusCompleted {
			t.Fatalf("run outcome = %+v", outcome)
		}
		readField := func(suffix string) string {
			t.Helper()
			data, err := os.ReadFile(argv + suffix)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		return observedPolicyEnv{
			toolOutputMax:     readField(".tool_output_max_chars"),
			fastStop:          readField(".fast_stop"),
			safeSendRewrite:   readField(".safe_send_rewrite"),
			zeroLLMCompaction: readField(".zero_llm_compaction"),
		}
	}

	piHostTotalMemoryBytes = func() uint64 { return 32 << 30 }
	if got, want := capture(RunSpec{
		Model:         "localmodels-byok/Qwen4-35B-A3B",
		ContextWindow: 32 * 1024,
		ShellTextHook: "/opt/linger/linger-computer-daemon",
	}), (observedPolicyEnv{
		toolOutputMax: "4000", fastStop: "1", safeSendRewrite: "1", zeroLLMCompaction: "1",
	}); got != want {
		t.Fatalf("32K local model with shell hook = %+v, want %+v", got, want)
	}

	if got, want := capture(RunSpec{
		Model:         "localmodels-byok/Qwen4-35B-A3B",
		ContextWindow: 128 * 1024,
	}), (observedPolicyEnv{
		toolOutputMax: "8000", fastStop: "1", safeSendRewrite: "<unset>", zeroLLMCompaction: "<unset>",
	}); got != want {
		t.Fatalf("128K local model without shell hook = %+v, want %+v", got, want)
	}

	if got, want := capture(RunSpec{
		Model:        piDefaultModel,
		DefaultModel: "localmodels-byok/Qwen4-35B-A3B",
	}), (observedPolicyEnv{
		toolOutputMax: "4000", fastStop: "1", safeSendRewrite: "<unset>", zeroLLMCompaction: "1",
	}); got != want {
		t.Fatalf("pi-default resolving to local model = %+v, want %+v", got, want)
	}

	piHostTotalMemoryBytes = func() uint64 { return 16 << 30 }
	if got, want := capture(RunSpec{
		Model:         "localmodels-byok/Qwen4-35B-A3B",
		ContextWindow: 64 * 1024,
	}), (observedPolicyEnv{
		toolOutputMax: "3000", fastStop: "1", safeSendRewrite: "<unset>", zeroLLMCompaction: "1",
	}); got != want {
		t.Fatalf("16GiB constrained host local model = %+v, want %+v", got, want)
	}

	if got, want := capture(RunSpec{
		Model:         piDefaultModel,
		ContextWindow: 32 * 1024,
		ShellTextHook: "/opt/linger/linger-computer-daemon",
	}), (observedPolicyEnv{
		toolOutputMax: "<unset>", fastStop: "<unset>", safeSendRewrite: "<unset>", zeroLLMCompaction: "<unset>",
	}); got != want {
		t.Fatalf("default cloud model = %+v, want %+v", got, want)
	}
}
