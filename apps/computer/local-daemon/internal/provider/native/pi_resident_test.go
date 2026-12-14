package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
)

// piResidentHome is one Context with the resident fake Pi and residency on.
type piResidentHome struct {
	t       *testing.T
	root    string
	dir     string
	log     string
	profile Profile
}

type piSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *piSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *piSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func piEnableResidency(t *testing.T, limit int) {
	t.Helper()
	withResidentCap(t, piResidents, limit)
}

func piNewResidentHome(t *testing.T, extra map[string]string) *piResidentHome {
	t.Helper()
	piEnableResidency(t, DefaultResidentCap)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	h := &piResidentHome{t: t, root: filepath.Join(base, "sessions"), dir: filepath.Join(base, "context"), log: filepath.Join(base, "fake.log")}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{piFakeEnv: "resident", piSessionRootKey: h.root, piResidentLogEnv: h.log}
	for key, value := range extra {
		env[key] = value
	}
	h.profile = Profile{Program: program, Env: env, ContextKey: "pi-ctx-" + piRandomHex(6), AgentID: "pi-agent-" + piRandomHex(6)}
	t.Cleanup(func() { _, _ = StopParkedResidentsForContext(h.profile.ContextKey) })
	return h
}

func (h *piResidentHome) runtime() Runtime {
	rt, err := Open("pi", h.profile)
	if err != nil {
		h.t.Fatal(err)
	}
	return rt
}

func (h *piResidentHome) start(ctx context.Context, prompt string, spec RunSpec) *Run {
	h.t.Helper()
	if spec.Dir == "" {
		spec.Dir = h.dir
	}
	run, err := h.runtime().Start(ctx, prompt, spec)
	if err != nil {
		h.t.Fatalf("start %q: %v", prompt, err)
	}
	return run
}

func (h *piResidentHome) turn(prompt string, spec RunSpec) ([]Event, Outcome) {
	h.t.Helper()
	return piCollect(h.t, h.start(h.t.Context(), prompt, spec))
}

func (h *piResidentHome) lines(kind string) int {
	data, _ := os.ReadFile(h.log)
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if _, rest, ok := strings.Cut(line, " "); ok && (rest == kind || strings.HasPrefix(rest, kind+":")) {
			count++
		}
	}
	return count
}

func (h *piResidentHome) sessionDir(id string) string { return filepath.Join(h.root, id) }

// parked returns the live, non-retiring process parked for session id.
func (h *piResidentHome) parked(id string) *piProcess {
	proc, retiring, ok := residentEntryOf(piResidents, h.sessionDir(id))
	if !ok || retiring || !proc.alive() {
		return nil
	}
	return proc
}

// createParked runs a create turn for id and requires that it parks.
func (h *piResidentHome) createParked(id string, spec RunSpec) *piProcess {
	h.t.Helper()
	spec.AssignSessionID = id
	_, outcome := h.turn("go", spec)
	if outcome.Status != statusCompleted || outcome.ExitConfirmed || outcome.ExitUnconfirmed {
		h.t.Fatalf("create turn = %+v", outcome)
	}
	proc := h.parked(id)
	if proc == nil {
		h.t.Fatal("create turn did not park")
	}
	return proc
}

func (h *piResidentHome) assertLockFree(id string) {
	h.t.Helper()
	lock, err := piLockSession(h.sessionDir(id))
	if err != nil {
		h.t.Fatalf("session lock: %v", err)
	}
	piReleaseLock(lock)
}

func piAwaitGone(t *testing.T, proc *piProcess) {
	t.Helper()
	awaitTrue(t, "Pi process exit", 10*time.Second, func() bool { return piProcessGone(proc.pid) })
}

// Scenario 56.
func TestPiResidentReuseAcrossTurns(t *testing.T) {
	// The fake hangs at exit, so the stop's stdin-close wait expires. Restore
	// the wait only after the resident stop in the home's cleanup.
	shortenForTest(t, &piExitWait, 200*time.Millisecond)
	h := piNewResidentHome(t, map[string]string{piResidentExitHangEnv: "1"})
	proc := h.createParked("reuse-session", RunSpec{})
	if piProcessGone(proc.pid) {
		t.Fatal("parked process is gone")
	}
	events, outcome := h.turn("again", RunSpec{ResumeID: "reuse-session"})
	if outcome.Status != statusCompleted || outcome.Output != "done" || outcome.SessionID != "reuse-session" {
		t.Fatalf("resume turn = %+v", outcome)
	}
	if h.parked("reuse-session") != proc || h.lines("spawn") != 1 || h.lines("prompt") != 2 {
		t.Fatalf("spawns=%d prompts=%d", h.lines("spawn"), h.lines("prompt"))
	}
	running := 0
	for _, event := range events {
		if event.Kind == EventStatus {
			running++
			if event.ProcessReused == nil || !*event.ProcessReused || event.SentAt.IsZero() || event.TurnID != outcome.TurnID {
				t.Fatalf("running = %+v", event)
			}
		}
	}
	if running != 1 {
		t.Fatalf("running statuses = %d", running)
	}
}

// Scenario 57.
func TestPiResidentRespawnsOnShapeMismatch(t *testing.T) {
	extension := filepath.Join(t.TempDir(), "mcp-extension.js")
	if err := os.WriteFile(extension, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mcp := func(name string) json.RawMessage {
		return json.RawMessage(`{"mcpServers":{"` + name + `":{"type":"http","url":"http://127.0.0.1:9/target"}}}`)
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]struct {
		first, second RunSpec
		change        func(t *testing.T, h *piResidentHome)
	}{
		"model":         {first: RunSpec{Model: "localmodels-byok/a"}, second: RunSpec{Model: "localmodels-byok/b"}},
		"thinking":      {first: RunSpec{Effort: "low"}, second: RunSpec{Effort: "high"}},
		"system prompt": {first: RunSpec{SystemPrompt: "a"}, second: RunSpec{SystemPrompt: "b"}},
		"delivered skills": {change: func(t *testing.T, h *piResidentHome) {
			h.profile.ResidentSkillDigest = "skills-b"
		}},
		"project settings": {change: func(t *testing.T, h *piResidentHome) {
			write(t, filepath.Join(h.dir, ".pi", "settings.json"), `{"b":1}`)
		}},
		"agent settings": {change: func(t *testing.T, h *piResidentHome) {
			h.profile.PiConfigDigest = "config-b"
		}},
		"mcp server name": {first: RunSpec{MCPServers: mcp("one")}, second: RunSpec{MCPServers: mcp("two")}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": filepath.Join(t.TempDir(), "agent")})
			h.profile.ManagedMCPExtension = extension
			write(t, filepath.Join(h.dir, ".agents", "skills", "s", "SKILL.md"), "first")
			write(t, filepath.Join(h.dir, ".pi", "settings.json"), `{"a":1}`)
			write(t, filepath.Join(h.profile.Env["PI_CODING_AGENT_DIR"], "settings.json"), `{"a":1}`)
			old := h.createParked("shape-session", tc.first)
			if tc.change != nil {
				tc.change(t, h)
			}
			second := tc.second
			second.ResumeID = "shape-session"
			if _, outcome := h.turn("again", second); outcome.Status != statusCompleted {
				t.Fatalf("second turn = %+v", outcome)
			}
			if got := h.lines("spawn"); got != 2 {
				t.Fatalf("spawns = %d", got)
			}
			piAwaitGone(t, old)
		})
	}
}

// Scenario 58.
func TestPiResidentNotParkedAfterUncleanTurn(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, status, failureCode string
		contextWindow                     int
	}{
		{"fail", "fail", statusFailed, "", 0},
		{"length_output_cap", "length", statusFailed, "", 0},
		{"length_context_ceiling", "length", statusFailed, "context_too_long", 5},
		{"api_error_context", "api_error_context", statusFailed, "context_too_long", 0},
		{"no_assistant", "no_assistant", statusFailed, "", 0},
		{"aborted", "aborted", statusAborted, "", 0},
		{"pending", "pending", statusCompleted, "", 0},
		{"streaming", "streaming", statusCompleted, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := piNewResidentHome(t, nil)
			_, outcome := h.turn(tc.prompt, RunSpec{AssignSessionID: "unclean", ContextWindow: tc.contextWindow})
			if outcome.Status != tc.status || outcome.FailureCode != tc.failureCode || !outcome.ExitConfirmed || outcome.ExitUnconfirmed {
				t.Fatalf("outcome = %+v", outcome)
			}
			if _, _, ok := residentEntryOf(piResidents, h.sessionDir("unclean")); ok {
				t.Fatal("unclean turn parked")
			}
			h.assertLockFree("unclean")
		})
	}
	t.Run("reused_turn_applies_context_window_to_length", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			contextWindow int
			wantCode      string
		}{
			{"output_cap", 200000, ""},
			{"context_ceiling", 5, "context_too_long"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := piNewResidentHome(t, nil)
				h.createParked("reuse-length", RunSpec{ContextWindow: tc.contextWindow})
				_, outcome := h.turn("length", RunSpec{ResumeID: "reuse-length", ContextWindow: tc.contextWindow})
				if outcome.Status != statusFailed || outcome.FailureCode != tc.wantCode || !outcome.ExitConfirmed || h.parked("reuse-length") != nil {
					t.Fatalf("outcome = %+v", outcome)
				}
			})
		}
		t.Run("live_get_state_overrides_stale_spec_window_on_reuse", func(t *testing.T) {
			h := piNewResidentHome(t, map[string]string{"PI_FAKE_CONTEXT_WINDOW": "16384"})
			h.createParked("reuse-live-window", RunSpec{ContextWindow: 200000})
			_, outcome := h.turn("length_overflow", RunSpec{ResumeID: "reuse-live-window", ContextWindow: 200000})
			if outcome.Status != statusFailed || outcome.FailureCode != "context_too_long" || outcome.Diagnostics.Code != "contextWindowExceeded" ||
				!outcome.ExitConfirmed || h.parked("reuse-live-window") != nil {
				t.Fatalf("outcome = %+v", outcome)
			}
		})
	})
	t.Run("timeout", func(t *testing.T) {
		h := piNewResidentHome(t, nil)
		if _, outcome := h.turn("hold", RunSpec{AssignSessionID: "unclean", Budget: 300 * time.Millisecond}); outcome.Status != statusTimeout {
			t.Fatalf("outcome = %+v", outcome)
		}
		if h.parked("unclean") != nil {
			t.Fatal("timed out turn parked")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		h := piNewResidentHome(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := h.start(ctx, "hold", RunSpec{AssignSessionID: "unclean"})
		piWaitRunning(t, run)
		cancel()
		if _, outcome := piCollect(t, run); outcome.Status != piStatusCancelled {
			t.Fatalf("outcome = %+v", outcome)
		}
		if h.parked("unclean") != nil {
			t.Fatal("cancelled turn parked")
		}
	})
}

// Scenario 59.
func TestPiResidentUnconfirmedStopBlocksSession(t *testing.T) {
	h := piNewResidentHome(t, nil)
	proc := h.createParked("stuck-session", RunSpec{})
	check := func(cmd *exec.Cmd, budget time.Duration) bool {
		if cmd == proc.cmd {
			return false
		}
		return process.WaitEmpty(cmd, budget)
	}
	piTreeCheck.Store(&check)
	t.Cleanup(func() { piTreeCheck.Store(nil) })
	if _, err := StopParkedResidentsForContext(h.profile.ContextKey); !errors.Is(err, errResidentRecycleUnconfirmed) {
		t.Fatalf("stop = %v", err)
	}
	if _, err := h.runtime().Start(t.Context(), "again", RunSpec{ResumeID: "stuck-session", Dir: h.dir}); !errors.Is(err, errResidentRecycleUnconfirmed) {
		t.Fatalf("resume while held = %v", err)
	}
	if got := h.lines("spawn"); got != 1 {
		t.Fatalf("spawns = %d", got)
	}
	piTreeCheck.Store(nil)
	if _, outcome := h.turn("again", RunSpec{ResumeID: "stuck-session"}); outcome.Status != statusCompleted {
		t.Fatalf("resume = %+v", outcome)
	}
	if got := h.lines("spawn"); got != 2 {
		t.Fatalf("spawns = %d", got)
	}
}

// Scenario 60.
func TestPiResidentStopPaths(t *testing.T) {
	for name, stop := range map[string]func(h *piResidentHome) (int, error){
		"context": func(h *piResidentHome) (int, error) { return StopParkedResidentsForContext(h.profile.ContextKey) },
		"agent":   func(h *piResidentHome) (int, error) { return StopParkedResidentsForAgent(h.profile.AgentID) },
		"all":     func(*piResidentHome) (int, error) { return StopAllParkedResidents() },
	} {
		t.Run(name, func(t *testing.T) {
			h := piNewResidentHome(t, nil)
			proc := h.createParked("stop-session", RunSpec{})
			if count, err := stop(h); count != 1 || err != nil {
				t.Fatalf("stop = %d %v", count, err)
			}
			if _, _, ok := residentEntryOf(piResidents, h.sessionDir("stop-session")); ok {
				t.Fatal("stopped process stayed in the table")
			}
			piAwaitGone(t, proc)
			h.assertLockFree("stop-session")
		})
	}
}

// Scenario 61.
func TestPiResidentFrontRoutesEachTurn(t *testing.T) {
	target := func(body string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
		t.Cleanup(server.Close)
		return server.URL
	}
	first, second := target("first"), target("second")
	config := func(url string) json.RawMessage {
		return json.RawMessage(`{"mcpServers":{"computer":{"type":"http","url":"` + url + `"}}}`)
	}
	extension := filepath.Join(t.TempDir(), "mcp-extension.js")
	if err := os.WriteFile(extension, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := piNewResidentHome(t, nil)
	h.profile.ManagedMCPExtension = extension
	proc := h.createParked("front-session", RunSpec{MCPServers: config(first)})
	data, err := os.ReadFile(filepath.Join(h.sessionDir("front-session"), piMCPConfigName))
	if err != nil {
		t.Fatal(err)
	}
	var written struct {
		MCPServers map[string]struct{ URL string } `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &written); err != nil {
		t.Fatal(err)
	}
	front := written.MCPServers["computer"].URL
	if !strings.Contains(front, "/mcp/") || strings.Contains(string(data), first) {
		t.Fatalf("MCP file = %s", data)
	}
	get := func() (int, string) {
		t.Helper()
		response, err := http.Get(front)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	if code, _ := get(); code != http.StatusServiceUnavailable {
		t.Fatalf("parked front = %d", code)
	}
	run := h.start(t.Context(), "hold", RunSpec{ResumeID: "front-session", MCPServers: config(second)})
	turn := piWaitRunning(t, run).TurnID
	if code, body := get(); code != http.StatusOK || body != "second" {
		t.Fatalf("turn 2 front = %d %q", code, body)
	}
	if _, err := run.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "finish"}); err != nil {
		t.Fatal(err)
	}
	if _, outcome := piCollect(t, run); outcome.Status != statusCompleted {
		t.Fatalf("turn 2 = %+v", outcome)
	}
	if h.parked("front-session") != proc {
		t.Fatal("turn 2 did not park the same process")
	}
	if code, _ := get(); code != http.StatusServiceUnavailable {
		t.Fatalf("parked again front = %d", code)
	}
}

// piHeldReuse parks a process, then starts a settle_later resume turn on
// it and returns with the process write lock held after turn start.
func piHeldReuse(t *testing.T, h *piResidentHome) (*piProcess, *Run, string) {
	t.Helper()
	proc := h.createParked("held-session", RunSpec{})
	run := h.start(t.Context(), "settle_later", RunSpec{ResumeID: "held-session"})
	turn := piWaitRunning(t, run).TurnID
	proc.writeMu.Lock()
	return proc, run, turn
}

func waitPiTurnUnadmitted(t *testing.T, proc *piProcess) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		bound := proc.boundTurn()
		if bound == nil || !bound.admitted() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Pi turn stayed admitted after settle_later")
}

// Scenario 10.
func TestPiReleaseDuringParkProbe(t *testing.T) {
	for name, stop := range map[string]func(h *piResidentHome) (int, error){
		"context": func(h *piResidentHome) (int, error) { return StopParkedResidentsForContext(h.profile.ContextKey) },
		"agent":   func(h *piResidentHome) (int, error) { return StopParkedResidentsForAgent(h.profile.AgentID) },
		"all":     func(*piResidentHome) (int, error) { return StopAllParkedResidents() },
	} {
		t.Run(name, func(t *testing.T) {
			h := piNewResidentHome(t, nil)
			proc, run, _ := piHeldReuse(t, h)
			// Wait until agent_settled closes admission before stopping and releasing writeMu.
			waitPiTurnUnadmitted(t, proc)
			_, err := stop(h)
			proc.writeMu.Unlock()
			if err != nil {
				t.Fatalf("stop = %v", err)
			}
			if _, outcome := piCollect(t, run); outcome.Status != statusCompleted || !outcome.ExitConfirmed {
				t.Fatalf("outcome = %+v", outcome)
			}
			if _, _, ok := residentEntryOf(piResidents, h.sessionDir("held-session")); ok {
				t.Fatal("a released turn parked")
			}
			if proc.alive() || !piProcessGone(proc.pid) {
				t.Fatal("released process is alive")
			}
			h.assertLockFree("held-session")
		})
	}
}

// Scenario 11 for Pi: a release of one Context leaves another parking.
func TestPiReleaseOfAnotherContextStillParks(t *testing.T) {
	h := piNewResidentHome(t, nil)
	if _, err := StopParkedResidentsForContext("ctx-released-" + piRandomHex(4)); err != nil {
		t.Fatal(err)
	}
	h.createParked("other-session", RunSpec{})
}

// Scenario 62.
func TestPiSteerRacingParkIsRejected(t *testing.T) {
	h := piNewResidentHome(t, nil)
	proc, run, turn := piHeldReuse(t, h)
	steered := make(chan error, 1)
	go func() {
		_, err := run.Steer(context.Background(), SteerRequest{ExpectedTurnID: turn, Input: "late"})
		steered <- err
	}()
	// Wait until agent_settled closes admission before releasing writeMu.
	waitPiTurnUnadmitted(t, proc)
	proc.writeMu.Unlock()
	var refused *SteerError
	if err := <-steered; !errors.As(err, &refused) || refused.Effect != "definitely_not_applied" {
		t.Fatalf("steer = %v", err)
	}
	if _, outcome := piCollect(t, run); outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := h.lines("steer"); got != 0 {
		t.Fatalf("steer lines = %d", got)
	}
}

// Scenario 63.
func TestPiSteerFromEarlierTurnIsRejected(t *testing.T) {
	h := piNewResidentHome(t, nil)
	first := h.start(t.Context(), "go", RunSpec{AssignSessionID: "steer-session"})
	if _, outcome := piCollect(t, first); outcome.Status != statusCompleted || h.parked("steer-session") == nil {
		t.Fatalf("turn 1 = %+v", outcome)
	}
	second := h.start(t.Context(), "hold", RunSpec{ResumeID: "steer-session"})
	turn := piWaitRunning(t, second).TurnID
	var refused *SteerError
	if _, err := first.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "stale"}); !errors.As(err, &refused) || refused.Effect != "definitely_not_applied" || refused.ActualTurnID != turn {
		t.Fatalf("earlier turn steer = %v", err)
	}
	if ack, err := second.Steer(t.Context(), SteerRequest{ExpectedTurnID: turn, Input: "finish"}); err != nil || ack.TurnID != turn {
		t.Fatalf("own steer = %+v %v", ack, err)
	}
	if _, outcome := piCollect(t, second); outcome.Status != statusCompleted {
		t.Fatalf("turn 2 = %+v", outcome)
	}
	if got := h.lines("steer"); got != 1 {
		t.Fatalf("steer lines = %d", got)
	}
}

// Scenario 64.
func TestPiCallerCancelDuringReuseProbe(t *testing.T) {
	h := piNewResidentHome(t, nil)
	proc := h.createParked("probe-session", RunSpec{})
	proc.writeMu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := h.runtime().Start(ctx, "again", RunSpec{ResumeID: "probe-session", Dir: h.dir})
	proc.writeMu.Unlock()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("start = %v", err)
	}
	if _, _, ok := residentEntryOf(piResidents, h.sessionDir("probe-session")); ok || proc.alive() {
		t.Fatal("probed process was not retired")
	}
	piAwaitGone(t, proc)
	if got := h.lines("spawn"); got != 1 {
		t.Fatalf("spawns = %d", got)
	}
	if _, outcome := h.turn("later", RunSpec{ResumeID: "probe-session"}); outcome.Status != statusCompleted {
		t.Fatalf("later turn = %+v", outcome)
	}
}

// Scenario 65.
func TestPiResidentDiagnosticsFollowCurrentTurn(t *testing.T) {
	h := piNewResidentHome(t, nil)
	piEnableResidency(t, 1)
	var logs1, logs2 piSyncBuffer
	h.profile.Logger = slog.New(slog.NewTextHandler(&logs1, nil))
	victim := h.createParked("session-a", RunSpec{})
	h.profile.Logger = slog.New(slog.NewTextHandler(&logs2, nil))
	if _, outcome := h.turn("again", RunSpec{ResumeID: "session-a"}); outcome.Status != statusCompleted {
		t.Fatalf("reuse = %+v", outcome)
	}
	h.createParked("session-b", RunSpec{})
	piAwaitGone(t, victim)
	second := logs2.String()
	for _, want := range []string{"pi resident reused", "pi resident parked", "reason=cap"} {
		if !strings.Contains(second, want) {
			t.Fatalf("run-2 log lacks %q:\n%s", want, second)
		}
	}
	if first := logs1.String(); strings.Contains(first, "reason=cap") || strings.Contains(first, "pi resident reused") {
		t.Fatalf("run-1 log:\n%s", first)
	}
}

// Reuse depends only on the Skills the Daemon delivered: a file an Agent or
// Pi writes under the workspace Skills never recycles the process.
func TestPiWorkspaceSkillWritesKeepProcess(t *testing.T) {
	h := piNewResidentHome(t, nil)
	path := filepath.Join(h.dir, ".agents", "skills", "s", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.createParked("skill-session", RunSpec{})
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, outcome := h.turn("again", RunSpec{ResumeID: "skill-session"}); outcome.Status != statusCompleted || h.lines("spawn") != 1 {
		t.Fatalf("outcome=%+v spawns=%d", outcome, h.lines("spawn"))
	}
}

// The Daemon reads Pi's settings.json and models.json once while it prepares
// an Operation. A write to them after the process parked, by Pi or anyone,
// does not recycle it within that identity.
func TestPiAgentSettingsWriteAfterParkKeepsProcess(t *testing.T) {
	agentDir := filepath.Join(t.TempDir(), "agent")
	h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
	settings := filepath.Join(agentDir, "settings.json")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.profile.PiConfigDigest = "config-a"
	h.createParked("settings-session", RunSpec{})
	if err := os.WriteFile(settings, []byte(`{"lastChangelogVersion":"1.2.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, outcome := h.turn("again", RunSpec{ResumeID: "settings-session"}); outcome.Status != statusCompleted || h.lines("spawn") != 1 {
		t.Fatalf("outcome=%+v spawns=%d", outcome, h.lines("spawn"))
	}
}

// Scenario 42 for Pi.
func TestPiToolActivityKinds(t *testing.T) {
	h := piNewResidentHome(t, nil)
	events, outcome := h.turn("tools", RunSpec{})
	if outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
	want := map[string]string{
		"read": ActivityRead, "edit": ActivityFileChange, "write": ActivityFileChange, "grep": ActivitySearch,
		"bash": ActivityCommand, "powershell": ActivityCommand, "mcp__browser__navigate": ActivityBrowse, "mcp__computer__run_actions": ActivityTool, "notebook": ActivityTool,
	}
	seen := 0
	for _, event := range events {
		if event.Kind != EventToolCall {
			continue
		}
		seen++
		if event.ActivityKind != want[event.ToolName] {
			t.Fatalf("%s = %q", event.ToolName, event.ActivityKind)
		}
	}
	if seen != len(want) {
		t.Fatalf("tool calls = %d", seen)
	}
	if piToolActivities["find"] != ActivitySearch || piToolActivities["ls"] != ActivitySearch || piToolActivities["powershell"] != ActivityCommand {
		t.Fatal("find and ls are searches, and powershell is a command")
	}
}

func TestPiTempLeaseFollowsProcess(t *testing.T) {
	h := piNewResidentHome(t, nil)
	temp := filepath.Join(t.TempDir(), "process-temp")
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	retained := 0
	h.profile.RetainProcessTemp = func() (func() error, error) {
		retained++
		return func() error { return os.RemoveAll(temp) }, nil
	}
	h.createParked("temp-session", RunSpec{})
	if _, outcome := h.turn("again", RunSpec{ResumeID: "temp-session"}); outcome.Status != statusCompleted {
		t.Fatalf("resume = %+v", outcome)
	}
	if _, err := os.Stat(temp); err != nil || retained != 1 {
		t.Fatalf("parked process lost its temp lease (retained %d): %v", retained, err)
	}
	if _, err := StopParkedResidentsForContext(h.profile.ContextKey); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("temp directory after stop: %v", err)
	}
}

func TestPiResidentRecyclesWhenContextWindowChanges(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "localmodels", "state")
	agentDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi", "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := piNewResidentHome(t, map[string]string{"PI_CODING_AGENT_DIR": agentDir})
	refreshDigest := func() {
		t.Helper()
		digest, err := piFileFingerprint(filepath.Join(agentDir, "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		h.profile.PiConfigDigest = digest
	}

	// First turn at 128K syncs thresholds (16384, 16384) off-lock and parks the process.
	if err := SyncPiCompactionModelOverride(agentDir, "localmodels-lib-qwen/qwen3.5", 131072, stateDir); err != nil {
		t.Fatal(err)
	}
	refreshDigest()
	_, firstOutcome := h.turn("first", RunSpec{
		AssignSessionID: "cw-change-session",
		Model:           "localmodels-lib-qwen/qwen3.5",
		ContextWindow:   131072,
	})
	if firstOutcome.Status != statusCompleted || h.lines("spawn") != 1 {
		t.Fatalf("first outcome=%+v spawns=%d", firstOutcome, h.lines("spawn"))
	}

	// Second turn with the same 128K context window reuses the parked process.
	if err := SyncPiCompactionModelOverride(agentDir, "localmodels-lib-qwen/qwen3.5", 131072, stateDir); err != nil {
		t.Fatal(err)
	}
	refreshDigest()
	eventsSecond, secondOutcome := h.turn("second", RunSpec{
		ResumeID:      "cw-change-session",
		Model:         "localmodels-lib-qwen/qwen3.5",
		ContextWindow: 131072,
	})
	if reused, ok := piEventReused(eventsSecond); secondOutcome.Status != statusCompleted || h.lines("spawn") != 1 || !ok || !reused {
		t.Fatalf("second outcome=%+v spawns=%d reused=(%v,%v)", secondOutcome, h.lines("spawn"), reused, ok)
	}

	// Model reloads with a 16K window: settings.json updates to (6144, 2048) and
	// the refreshed PiConfigDigest recycles the stale parked process through settings.
	if err := SyncPiCompactionModelOverride(agentDir, "localmodels-lib-qwen/qwen3.5", 16384, stateDir); err != nil {
		t.Fatal(err)
	}
	refreshDigest()
	eventsThird, thirdOutcome := h.turn("third", RunSpec{
		ResumeID:      "cw-change-session",
		Model:         "localmodels-lib-qwen/qwen3.5",
		ContextWindow: 16384,
	})
	if reused, ok := piEventReused(eventsThird); thirdOutcome.Status != statusCompleted || h.lines("spawn") != 2 || (ok && reused) {
		t.Fatalf("third outcome=%+v spawns=%d reused=(%v,%v)", thirdOutcome, h.lines("spawn"), reused, ok)
	}

	loaded := piLoadCompactionSettings(agentDir)
	if got := piResolveKeepRecentTokens(loaded, "localmodels-lib-qwen/qwen3.5"); got != 2048 {
		t.Fatalf("updated keepRecentTokens = %d, want 2048", got)
	}
}

func TestPiRuntimeNeverWritesPersonalSettings(t *testing.T) {
	personalHome := t.TempDir()
	personalAgentDir := filepath.Join(personalHome, ".pi", "agent")
	const original = "{\"defaultProvider\":\"anthropic\",\"defaultModel\":\"claude-sonnet\"}\n"
	piWriteAgentSettings(t, personalAgentDir, original)

	h := piNewResidentHome(t, map[string]string{
		"HOME":                personalHome,
		"PI_CODING_AGENT_DIR": personalAgentDir,
	})

	if _, outcome := h.turn("hello", RunSpec{
		Model:         "localmodels-byok/demo",
		ContextWindow: 16384,
	}); outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
	after, err := os.ReadFile(filepath.Join(personalAgentDir, "settings.json"))
	if err != nil || string(after) != original {
		t.Fatalf("personal settings.json changed to %q (%v)", after, err)
	}
}

func TestPiContextWindowTierSwitchRespawnsResident(t *testing.T) {
	h := piNewResidentHome(t, nil)
	skillDir := filepath.Join(h.dir, ".agents", "skills", "docx")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: docx\ndescription: Word helper\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.createParked("tier-session", RunSpec{ContextWindow: 16 * 1024})
	if h.lines("spawn") != 1 {
		t.Fatalf("initial spawns = %d, want 1", h.lines("spawn"))
	}

	// Same 16K tier keeps the parked process.
	if _, outcome := h.turn("same tier", RunSpec{ResumeID: "tier-session", ContextWindow: 16 * 1024}); outcome.Status != statusCompleted {
		t.Fatalf("same tier resume = %+v", outcome)
	}
	if h.lines("spawn") != 1 {
		t.Fatalf("spawns after same-tier resume = %d, want 1", h.lines("spawn"))
	}

	// Switching above 16K must respawn rather than reusing a minimal-tier process.
	if _, outcome := h.turn("compact tier", RunSpec{ResumeID: "tier-session", ContextWindow: 32 * 1024}); outcome.Status != statusCompleted {
		t.Fatalf("compact tier resume = %+v", outcome)
	}
	if h.lines("spawn") != 2 {
		t.Fatalf("spawns after tier upgrade = %d, want 2", h.lines("spawn"))
	}

	// Switching back to 16K must respawn again.
	if _, outcome := h.turn("minimal tier", RunSpec{ResumeID: "tier-session", ContextWindow: 16 * 1024}); outcome.Status != statusCompleted {
		t.Fatalf("minimal tier resume = %+v", outcome)
	}
	if h.lines("spawn") != 3 {
		t.Fatalf("spawns after tier downgrade = %d, want 3", h.lines("spawn"))
	}
}

func TestPiContextWindowSamePlateauChangeRespawnsResident(t *testing.T) {
	h := piNewResidentHome(t, nil)
	h.createParked("window-session", RunSpec{ContextWindow: 262144})
	if h.lines("spawn") != 1 {
		t.Fatalf("initial spawns = %d, want 1", h.lines("spawn"))
	}

	// Same window reuses the parked process.
	if _, outcome := h.turn("same window", RunSpec{ResumeID: "window-session", ContextWindow: 262144}); outcome.Status != statusCompleted {
		t.Fatalf("same window resume = %+v", outcome)
	}
	if h.lines("spawn") != 1 {
		t.Fatalf("spawns after same-window resume = %d, want 1", h.lines("spawn"))
	}

	// Shrinking the context window within the same compaction plateau must still respawn.
	if _, outcome := h.turn("smaller window", RunSpec{ResumeID: "window-session", ContextWindow: 131072}); outcome.Status != statusCompleted {
		t.Fatalf("smaller window resume = %+v", outcome)
	}
	if h.lines("spawn") != 2 {
		t.Fatalf("spawns after context window shrink = %d, want 2", h.lines("spawn"))
	}
}

func TestPiSteerDrainsConsumedAndSettledOnCloseAndCancel(t *testing.T) {
	runCase := func(t *testing.T, mode string) {
		t.Helper()
		for i := range 50 {
			stdinR, stdinW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			stdoutR, stdoutW, err := os.Pipe()
			if err != nil {
				_ = stdinR.Close()
				_ = stdinW.Close()
				t.Fatal(err)
			}

			runCtx, cancelRun := context.WithCancel(t.Context())
			steerCtx, cancelSteer := context.WithCancel(t.Context())
			proc := &piProcess{
				stdin:   stdinW,
				stdout:  stdoutR,
				closed:  make(chan struct{}),
				exited:  make(chan struct{}),
				pending: map[string]chan piReply{},
			}
			turn := newPiTurn(runCtx, cancelRun, proc, false, releaseFence{}, nil)
			turn.mu.Lock()
			turn.active = true
			turn.mu.Unlock()
			proc.mu.Lock()
			proc.turn = turn
			proc.mu.Unlock()

			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				var req struct {
					ID string `json:"id"`
				}
				if err := json.NewDecoder(stdinR).Decode(&req); err != nil {
					return
				}
				proc.mu.Lock()
				pending := proc.pending[req.ID]
				delete(proc.pending, req.ID)
				proc.mu.Unlock()

				// Hold turn.mu across reply delivery and state closure so
				// turn.settledCh() blocks until both competing select cases
				// are ready.
				turn.mu.Lock()
				if pending != nil {
					pending <- piReply{piReplyFrame: piReplyFrame{
						Type:    "response",
						ID:      req.ID,
						Command: "steer",
						Success: true,
						Data:    json.RawMessage(`{"disposition":"queued"}`),
					}}
				}
				switch mode {
				case "consumed_and_closed":
					close(proc.closed)
					close(turn.steering.consumed)
					turn.steering = nil
				case "settled_and_closed":
					close(proc.closed)
					turn.active = false
					turn.settledClosed = true
					close(turn.settled)
				case "consumed_and_canceled":
					cancelSteer()
					close(turn.steering.consumed)
					turn.steering = nil
				case "settled_and_canceled":
					cancelSteer()
					turn.active = false
					turn.settledClosed = true
					close(turn.settled)
				}
				turn.mu.Unlock()
			}()

			ack, steerErr := turn.steer(steerCtx, SteerRequest{ExpectedTurnID: turn.id, Input: "follow up"})
			<-serverDone
			cancelSteer()
			cancelRun()
			_ = stdinR.Close()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()

			switch mode {
			case "consumed_and_closed", "consumed_and_canceled":
				if steerErr != nil || ack.TurnID != turn.id {
					t.Fatalf("iter %d (%s): ack=%+v err=%v, want turnID=%q nil err", i, mode, ack, steerErr, turn.id)
				}
			case "settled_and_closed", "settled_and_canceled":
				var se *SteerError
				if !errors.As(steerErr, &se) || se.Effect != "definitely_not_applied" || se.Reason != "no_active_turn" {
					t.Fatalf("iter %d (%s): err=%v se=%+v, want definitely_not_applied/no_active_turn", i, mode, steerErr, se)
				}
			}
		}
	}

	t.Run("consumed_and_closed", func(t *testing.T) { runCase(t, "consumed_and_closed") })
	t.Run("settled_and_closed", func(t *testing.T) { runCase(t, "settled_and_closed") })
	t.Run("consumed_and_canceled", func(t *testing.T) { runCase(t, "consumed_and_canceled") })
	t.Run("settled_and_canceled", func(t *testing.T) { runCase(t, "settled_and_canceled") })
}

func TestPiShapeDiffersOnLocalPolicy(t *testing.T) {
	prevMem := piHostTotalMemoryBytes
	t.Cleanup(func() { piHostTotalMemoryBytes = prevMem })
	piHostTotalMemoryBytes = func() uint64 { return 32 << 30 }

	dir := t.TempDir()
	profile := Profile{ManagedMCPExtension: "/opt/linger/extensions/pi-mcp.mjs"}
	baseArgs := []string{"--mode", "rpc"}

	localWithoutHook, err := piShapeFor("/usr/bin/pi", baseArgs, profile, RunSpec{
		Dir:           dir,
		Model:         "localmodels-byok/Qwen4-35B",
		ContextWindow: 32 * 1024,
	}, "sys", "")
	if err != nil {
		t.Fatal(err)
	}
	localWithHook, err := piShapeFor("/usr/bin/pi", baseArgs, profile, RunSpec{
		Dir:           dir,
		Model:         "localmodels-byok/Qwen4-35B",
		ContextWindow: 32 * 1024,
		ShellTextHook: "/opt/linger/linger-computer-daemon",
	}, "sys", "")
	if err != nil {
		t.Fatal(err)
	}
	if diffs := localWithoutHook.differs(localWithHook, false); !slices.Equal(diffs, []string{"local_policy"}) {
		t.Fatalf("local hook toggle diffs = %v, want [local_policy]", diffs)
	}

	// Non-local models keep an empty local policy regardless of ShellTextHook.
	cloudWithoutHook, err := piShapeFor("/usr/bin/pi", baseArgs, profile, RunSpec{
		Dir:           dir,
		Model:         piDefaultModel,
		ContextWindow: 32 * 1024,
	}, "sys", "")
	if err != nil {
		t.Fatal(err)
	}
	cloudWithHook, err := piShapeFor("/usr/bin/pi", baseArgs, profile, RunSpec{
		Dir:           dir,
		Model:         piDefaultModel,
		ContextWindow: 32 * 1024,
		ShellTextHook: "/opt/linger/linger-computer-daemon",
	}, "sys", "")
	if err != nil {
		t.Fatal(err)
	}
	if diffs := cloudWithoutHook.differs(cloudWithHook, false); len(diffs) != 0 {
		t.Fatalf("cloud hook toggle diffs = %v, want empty", diffs)
	}
}
