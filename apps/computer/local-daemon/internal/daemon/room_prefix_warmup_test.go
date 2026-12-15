package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/mcpproxy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

const (
	roomWarmupTestModel  = "localmodels-lib-qwen4-24k/Qwen4-24K"
	roomWarmupStaticPart = "Static Layer-1 prefix"
	roomWarmupDynamic    = "## Who you are\nCustom room instructions\n\n## Current context\nRoom 1"
	roomWarmupFullPrompt = roomWarmupStaticPart + "\n\n" + roomWarmupDynamic
)

func metaRoomKey(agentID, roomID string) string {
	encoded, err := json.Marshal([]string{"meta", agentID, "room", roomID})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

type roomWarmupBackend struct {
	mu      sync.Mutex
	parked  bool
	started chan struct{}
	release chan struct{}
}

func (b *roomWarmupBackend) Start(ctx context.Context, _ string, options native.RunSpec) (*native.Run, error) {
	if !options.PrepareOnly && b.started != nil {
		select {
		case b.started <- struct{}{}:
		default:
		}
	}
	if !options.PrepareOnly && b.release != nil {
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	events := make(chan native.Event)
	close(events)
	outcome := make(chan native.Outcome, 1)
	b.mu.Lock()
	parked := b.parked
	b.mu.Unlock()
	outcome <- native.Outcome{Status: "completed", SessionID: "pi-session-1", Parked: options.PrepareOnly && parked}
	close(outcome)
	return &native.Run{Events: events, Outcome: outcome}, nil
}

type roomWarmupResolver struct {
	mu   sync.Mutex
	spec provider.OperationSpec
}

func (r *roomWarmupResolver) Resolve(_ context.Context, command protocol.Command, _ json.RawMessage) (provider.OperationSpec, error) {
	r.mu.Lock()
	spec := r.spec
	r.mu.Unlock()
	spec.TenantID = command.TenantID
	spec.AgentID = command.AgentID
	spec.ScopeID = command.ExecutionContextKey
	return spec, nil
}

func defaultRoomWarmupSpec(t *testing.T, workingDir string) provider.OperationSpec {
	t.Helper()
	piDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return provider.OperationSpec{
		OperationKind:           "run.start",
		Provider:                "pi",
		ExecutablePath:          "/bin/pi",
		WorkingDirectory:        workingDir,
		OwnerActorID:            "owner-1",
		Model:                   roomWarmupTestModel,
		ThinkingLevel:           "none",
		ContextWindow:           24 * 1024,
		CreateProviderSessionID: "pi-session-1",
		SystemPrompt:            roomWarmupFullPrompt,
		StaticPrefixBytes:       len(roomWarmupStaticPart),
		SkillsIndexed:           true,
		MCPRelays:               json.RawMessage(`[]`),
		Environment:             map[string]string{"PI_CODING_AGENT_DIR": piDir},
	}
}

func piRoomPrepareCommand(prepareID, agentID, roomID string) protocol.Command {
	command := providerPrepareCommand(prepareID)
	command.RuntimeType = "pi"
	command.AgentID = agentID
	command.ExecutionContextKey = metaRoomKey(agentID, roomID)
	command.Payload = mustJSON(map[string]any{
		"prepare_id": prepareID,
		"runtime":    map[string]any{"type": "pi", "model": roomWarmupTestModel},
	})
	return command
}

func newRoomWarmupTestDaemon(
	t *testing.T,
	resolver OperationResolver,
	backend *roomWarmupBackend,
	localModels LocalModelLibrary,
	invoker ModelInvoker,
	debounce time.Duration,
	warmupFn func(ctx context.Context, req RoomPrefixWarmupRequest) (int, error),
) (*Daemon, *fakeStream) {
	t.Helper()
	stream := &fakeStream{}
	d, err := newTestDaemon(t, Options{
		ComputerID:         "computer-1",
		ControlPlane:       fakeControlPlane{stream: stream},
		IdentityStore:      fakeStore{},
		OperationResolver:  resolver,
		LocalModels:        localModels,
		ModelInvoker:       invoker,
		WarmupRoomPrefix:   warmupFn,
		RoomWarmupDebounce: debounce,
		RoomWarmupTimeout:  5 * time.Second,
		Executor: provider.Executor{
			RuntimeHomeRoot: t.TempDir(),
			TempBase:        t.TempDir(),
			NewBackend: func(string, native.Profile) (native.Runtime, error) {
				return backend, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.openMCPProxies = func(context.Context, json.RawMessage, mcpproxy.OperationIdentity) (*mcpproxy.Set, error) {
		return &mcpproxy.Set{}, nil
	}
	return d, stream
}

func TestParseMetaRoomContextKey(t *testing.T) {
	agentID, roomID, ok := parseMetaRoomContextKey(metaRoomKey("agent-1", "room-42"))
	if !ok || agentID != "agent-1" || roomID != "room-42" {
		t.Fatalf("parseMetaRoomContextKey valid = (%q, %q, %t), want (agent-1, room-42, true)", agentID, roomID, ok)
	}
	for _, invalid := range []string{
		"",
		"context-1",
		`["alter_ego","agent-1","room","room-42"]`,
		`["meta","agent-1","task","task-1"]`,
		`["meta","","room","room-42"]`,
		`["meta","agent-1","room",""]`,
		`["meta","agent-1","room","room-42","extra"]`,
		`["meta","agent-1","room"]`,
		`{"kind":"meta"}`,
	} {
		if a, r, ok := parseMetaRoomContextKey(invalid); ok {
			t.Fatalf("parseMetaRoomContextKey(%q) = (%q, %q, true), want false", invalid, a, r)
		}
	}
}

func TestRoomPrefixWarmupSingleAgentDoesNotBlockPrepareAndDeduplicates(t *testing.T) {
	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	var seenReq RoomPrefixWarmupRequest
	var mu sync.Mutex

	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 15*time.Millisecond,
		func(ctx context.Context, req RoomPrefixWarmupRequest) (int, error) {
			calls.Add(1)
			mu.Lock()
			seenReq = req
			mu.Unlock()
			started <- struct{}{}
			select {
			case <-release:
				return 5120, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		},
	)

	// 1. First prepare completes immediately with "ready" BEFORE Layer-2 warm-up finishes.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-1", "agent-1", "room-1")); err != nil {
		t.Fatal(err)
	}
	payload := waitForProviderPrepared(t, stream, "prep-1")
	if payload["outcome"] != "ready" {
		t.Fatalf("prepare outcome = %v, want ready", payload)
	}

	// Layer-2 warm-up fires after debounce while prepare receipt is already sent.
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Layer-2 warm-up did not start after debounce")
	}
	close(release)
	d.WaitForOperations()

	if calls.Load() != 1 {
		t.Fatalf("warmup calls = %d, want 1", calls.Load())
	}
	mu.Lock()
	if seenReq.Model != roomWarmupTestModel ||
		seenReq.Effort != "none" ||
		seenReq.Engine != "polystrata" ||
		seenReq.WorkingDir != ws ||
		seenReq.SkillsDir != "" ||
		seenReq.SystemPrompt != roomWarmupFullPrompt {
		t.Fatalf("unexpected warmup request: %+v", seenReq)
	}
	mu.Unlock()

	// 2. Repeated prepare for the exact same inputs deduplicates within TTL.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-2", "agent-1", "room-1")); err != nil {
		t.Fatal(err)
	}
	payload2 := waitForProviderPrepared(t, stream, "prep-2")
	if payload2["outcome"] != "ready" {
		t.Fatalf("second prepare outcome = %v, want ready", payload2)
	}
	d.WaitForOperations()
	if calls.Load() != 1 {
		t.Fatalf("deduplicated warmup calls = %d, want 1", calls.Load())
	}
}

func TestRoomPrefixWarmupFingerprintTracksWorkingDirSkillsDirAndDigest(t *testing.T) {
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	writeWarmupSkillFixture(t, ws1, "canvas", "Draft outbound content.")
	writeWarmupSkillFixture(t, ws2, "canvas", "Draft outbound content.")

	spec := defaultRoomWarmupSpec(t, ws1)
	spec.ContextWindow = 128 * 1024
	spec.SkillsIndexed = false
	spec.ContextSkillDigest = "digest-v1"

	resolver := &roomWarmupResolver{spec: spec}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	var calls atomic.Int32
	var seen []RoomPrefixWarmupRequest
	var mu sync.Mutex
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
		func(_ context.Context, req RoomPrefixWarmupRequest) (int, error) {
			calls.Add(1)
			mu.Lock()
			seen = append(seen, req)
			mu.Unlock()
			return 5120, nil
		},
	)

	runPrepare := func(id string) {
		t.Helper()
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand(id, "agent-1", "room-fp")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, id); payload["outcome"] != "ready" {
			t.Fatalf("%s outcome = %v, want ready", id, payload)
		}
		d.WaitForOperations()
	}

	// 1. Initial warm-up with ws1, SkillsDir present, digest-v1.
	runPrepare("prep-fp-1")
	if calls.Load() != 1 {
		t.Fatalf("calls after initial = %d, want 1", calls.Load())
	}

	// 2. ContextSkillDigest changes -> distinct fingerprint -> re-warms.
	resolver.mu.Lock()
	resolver.spec.ContextSkillDigest = "digest-v2"
	resolver.mu.Unlock()
	runPrepare("prep-fp-2")
	if calls.Load() != 2 {
		t.Fatalf("calls after digest change = %d, want 2", calls.Load())
	}

	// 3. WorkingDirectory changes -> distinct fingerprint -> re-warms with ws2.
	resolver.mu.Lock()
	resolver.spec.WorkingDirectory = ws2
	resolver.mu.Unlock()
	runPrepare("prep-fp-3")
	if calls.Load() != 3 {
		t.Fatalf("calls after WorkingDir change = %d, want 3", calls.Load())
	}

	// 4. Removing .agents/skills changes SkillsDir (non-empty -> empty) -> distinct fingerprint -> re-warms.
	if err := os.RemoveAll(filepath.Join(ws2, ".agents", "skills")); err != nil {
		t.Fatal(err)
	}
	runPrepare("prep-fp-4")
	if calls.Load() != 4 {
		t.Fatalf("calls after SkillsDir removal = %d, want 4", calls.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if seen[0].WorkingDir != ws1 || seen[0].SkillsDir != filepath.Join(ws1, ".agents", "skills") {
		t.Fatalf("seen[0] = %+v, want ws1 + skillsDir", seen[0])
	}
	if seen[2].WorkingDir != ws2 || seen[2].SkillsDir != filepath.Join(ws2, ".agents", "skills") {
		t.Fatalf("seen[2] = %+v, want ws2 + skillsDir", seen[2])
	}
	if seen[3].WorkingDir != ws2 || seen[3].SkillsDir != "" {
		t.Fatalf("seen[3] = %+v, want ws2 + empty skillsDir", seen[3])
	}
}

func TestRoomPrefixWarmupSkillsDirRespectsMinimalSkillThreshold(t *testing.T) {
	ws := t.TempDir()
	writeWarmupSkillFixture(t, ws, "canvas", "Draft outbound content.")
	wantSkillsDir := filepath.Join(ws, ".agents", "skills")

	cases := []struct {
		name               string
		contextWindow      int
		disableMicroPrefix bool
		dynamicTail        bool
		wantSkillsDir      string
	}{
		{
			name:          "minimal_24k_omits_skills_dir",
			contextWindow: 24 * 1024,
			dynamicTail:   true,
			wantSkillsDir: "",
		},
		{
			name:          "non_minimal_128k_forwards_skills_dir",
			contextWindow: 128 * 1024,
			dynamicTail:   true,
			wantSkillsDir: wantSkillsDir,
		},
		{
			name:               "disable_micro_prefix_24k_forwards_skills_dir",
			contextWindow:      24 * 1024,
			disableMicroPrefix: true,
			dynamicTail:        true,
			wantSkillsDir:      wantSkillsDir,
		},
		{
			name:          "non_minimal_128k_without_dynamic_tail_still_warms_skills_dir",
			contextWindow: 128 * 1024,
			dynamicTail:   false,
			wantSkillsDir: wantSkillsDir,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := defaultRoomWarmupSpec(t, ws)
			spec.ContextWindow = tc.contextWindow
			spec.SkillsIndexed = false
			if !tc.dynamicTail {
				spec.SystemPrompt = roomWarmupStaticPart
				spec.StaticPrefixBytes = len(roomWarmupStaticPart)
			}
			resolver := &roomWarmupResolver{spec: spec}
			backend := &roomWarmupBackend{parked: true}
			models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

			var calls atomic.Int32
			var seenReq RoomPrefixWarmupRequest
			var mu sync.Mutex
			d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
				func(_ context.Context, req RoomPrefixWarmupRequest) (int, error) {
					calls.Add(1)
					mu.Lock()
					seenReq = req
					mu.Unlock()
					return 5000, nil
				},
			)
			d.executor.DisableMicroPrefix = tc.disableMicroPrefix

			if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-"+tc.name, "agent-1", "room-"+tc.name)); err != nil {
				t.Fatal(err)
			}
			if payload := waitForProviderPrepared(t, stream, "prep-"+tc.name); payload["outcome"] != "ready" {
				t.Fatalf("prepare outcome = %v, want ready", payload)
			}
			d.WaitForOperations()

			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			mu.Lock()
			if seenReq.SkillsDir != tc.wantSkillsDir {
				t.Fatalf("SkillsDir = %q, want %q", seenReq.SkillsDir, tc.wantSkillsDir)
			}
			mu.Unlock()
		})
	}
}

func TestRoomPrefixWarmupMultiAgentBlocksDuringDebounceAndCancelsInFlight(t *testing.T) {
	t.Run("second_agent_within_debounce_prevents_spawn", func(t *testing.T) {
		ws := t.TempDir()
		resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		var calls atomic.Int32
		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 150*time.Millisecond,
			func(context.Context, RoomPrefixWarmupRequest) (int, error) {
				calls.Add(1)
				return 5000, nil
			},
		)

		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-a1", "agent-1", "room-multi")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, "prep-a1"); payload["outcome"] != "ready" {
			t.Fatalf("agent-1 prepare = %v", payload)
		}
		// Second distinct Agent in the same Room arrives during debounce window.
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-a2", "agent-2", "room-multi")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, "prep-a2"); payload["outcome"] != "ready" {
			t.Fatalf("agent-2 prepare = %v", payload)
		}
		d.WaitForOperations()
		if calls.Load() != 0 {
			t.Fatalf("multi-agent warmup calls = %d, want 0", calls.Load())
		}
	})

	t.Run("second_agent_after_debounce_cancels_in_flight", func(t *testing.T) {
		ws := t.TempDir()
		resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		var calls atomic.Int32
		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 10*time.Millisecond,
			func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
				calls.Add(1)
				started <- struct{}{}
				<-ctx.Done()
				canceled <- struct{}{}
				return 0, ctx.Err()
			},
		)

		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-b1", "agent-1", "room-multi-late")); err != nil {
			t.Fatal(err)
		}
		waitForProviderPrepared(t, stream, "prep-b1")
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("agent-1 warmup did not start")
		}

		// Second agent arrives even on a non-Pi/disabled runtime; presence is still recorded and cancels in-flight warm-up.
		otherAgentCmd := piRoomPrepareCommand("prep-b2", "agent-2", "room-multi-late")
		otherAgentCmd.RuntimeType = "codex"
		if err := d.handleProviderPrepare(t.Context(), stream, otherAgentCmd); err != nil {
			t.Fatal(err)
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight warmup was not canceled when second agent arrived for the same room")
		}
		d.WaitForOperations()
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1 (agent-2 must not schedule another warmup)", calls.Load())
		}
	})
}

func TestRoomPrefixWarmupCanceledByOperationStartAndBlockedWhenActive(t *testing.T) {
	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true, started: make(chan struct{}, 1), release: make(chan struct{})}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	warmupStarted := make(chan struct{}, 1)
	warmupCanceled := make(chan struct{}, 1)
	var warmupCalls atomic.Int32
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 10*time.Millisecond,
		func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
			warmupCalls.Add(1)
			warmupStarted <- struct{}{}
			<-ctx.Done()
			warmupCanceled <- struct{}{}
			return 0, ctx.Err()
		},
	)

	// 1. Start warm-up for room-1, then admit an Operation; in-flight warm-up cancels immediately.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-op-1", "agent-1", "room-op-1")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-op-1")
	select {
	case <-warmupStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("warmup did not start")
	}

	opStart := startFromPrepare(prepareCommand("op-1"))
	opStart.RuntimeType = "pi"
	opStart.AgentID = "agent-1"
	opStart.ExecutionContextKey = metaRoomKey("agent-1", "room-op-1")
	if err := d.handleOperationStart(t.Context(), stream, opStart); err != nil {
		t.Fatal(err)
	}
	select {
	case <-warmupCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("handleOperationStart did not cancel in-flight Layer-2 warmup")
	}

	// 2. While the Operation is active, a prepare for another single-Agent Room must NOT launch warm-up.
	select {
	case <-backend.started:
	case <-time.After(3 * time.Second):
		t.Fatal("operation did not reach backend")
	}
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-op-2", "agent-2", "room-op-2")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-op-2")

	close(backend.release)
	d.WaitForOperations()
	if warmupCalls.Load() != 1 {
		t.Fatalf("warmupCalls = %d, want 1 (blocked while Operation active)", warmupCalls.Load())
	}
}

func TestRoomPrefixWarmupObservedCustomMCPRelaysSuppressesAndClears(t *testing.T) {
	ws := t.TempDir()
	spec := defaultRoomWarmupSpec(t, ws)
	resolver := &roomWarmupResolver{spec: spec}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	var calls atomic.Int32
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
		func(context.Context, RoomPrefixWarmupRequest) (int, error) {
			calls.Add(1)
			return 5100, nil
		},
	)

	roomKey := metaRoomKey("agent-1", "room-custom-mcp")

	// 1. operation.start observes custom external MCP relays for this Room context.
	resolver.mu.Lock()
	resolver.spec.MCPRelays = json.RawMessage(`[{"name":"docs","url":"http://127.0.0.1:9999"}]`)
	resolver.mu.Unlock()
	opWithMCP := startFromPrepare(prepareCommand("op-mcp-1"))
	opWithMCP.RuntimeType = "pi"
	opWithMCP.AgentID = "agent-1"
	opWithMCP.ExecutionContextKey = roomKey
	if err := d.handleOperationStart(t.Context(), stream, opWithMCP); err != nil {
		t.Fatal(err)
	}
	d.WaitForOperations()

	// 2. Subsequent provider.prepare carries empty MCPRelays ([]), yet observed cache suppresses Layer-2 warm-up.
	resolver.mu.Lock()
	resolver.spec.MCPRelays = json.RawMessage(`[]`)
	resolver.mu.Unlock()
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-mcp-suppressed", "agent-1", "room-custom-mcp")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-mcp-suppressed"); payload["outcome"] != "ready" {
		t.Fatalf("prepare outcome = %v, want ready", payload)
	}
	d.WaitForOperations()
	if calls.Load() != 0 {
		t.Fatalf("warmup calls while custom MCP relays observed = %d, want 0", calls.Load())
	}

	// 3. A later operation.start with empty MCPRelays clears the observed flag, re-enabling Layer-2 warm-up.
	opNoMCP := startFromPrepare(prepareCommand("op-mcp-2"))
	opNoMCP.RuntimeType = "pi"
	opNoMCP.AgentID = "agent-1"
	opNoMCP.ExecutionContextKey = roomKey
	if err := d.handleOperationStart(t.Context(), stream, opNoMCP); err != nil {
		t.Fatal(err)
	}
	d.WaitForOperations()

	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-mcp-reenabled", "agent-1", "room-custom-mcp")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-mcp-reenabled"); payload["outcome"] != "ready" {
		t.Fatalf("prepare outcome = %v, want ready", payload)
	}
	d.WaitForOperations()
	if calls.Load() != 1 {
		t.Fatalf("warmup calls after clearing observed custom MCP relays = %d, want 1", calls.Load())
	}
}

func TestRoomPrefixWarmupEndToEndWithRealExecutionResolver(t *testing.T) {
	ws := t.TempDir()
	piDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realResolver := lingercontext.ExecutionResolver{
		TeamHubCLIBin:  "/opt/linger/cli",
		CLICredentials: pinnedSkillsFakeCLI{},
		Providers: map[string]lingercontext.ProviderInstallation{
			"pi": {
				Type:           "pi",
				ExecutablePath: "/bin/pi",
				DefaultModel:   roomWarmupTestModel,
				ContextWindows: map[string]int{roomWarmupTestModel: 24 * 1024},
				Environment:    map[string]string{"PI_CODING_AGENT_DIR": piDir},
			},
		},
		WorkspaceGrants: map[string]lingercontext.WorkspaceGrant{
			"grant-1": {GrantID: "grant-1", TenantID: "tenant-1", Path: ws},
		},
		Views: pinnedSkillsTestViews{root: ws},
		Registrations: map[string]lingercontext.RegistrationBinding{
			"reg-pi": {
				RegistrationID: "reg-pi",
				TenantID:       "tenant-1",
				OwnerActorID:   "owner-1",
				ProviderType:   "pi",
				Status:         registration.StatusOnline,
			},
		},
	}

	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}
	var calls atomic.Int32
	var seenReq RoomPrefixWarmupRequest
	var mu sync.Mutex

	d, stream := newRoomWarmupTestDaemon(t, realResolver, backend, models, nil, 5*time.Millisecond,
		func(_ context.Context, req RoomPrefixWarmupRequest) (int, error) {
			calls.Add(1)
			mu.Lock()
			seenReq = req
			mu.Unlock()
			return 5200, nil
		},
	)

	cmd := piRoomPrepareCommand("prep-real-resolver", "agent-1", "room-real")
	cmd.TenantID = "tenant-1"
	cmd.RegistrationID = "reg-pi"
	cmd.AssignmentRevision = 1
	cmd.WorkspaceGrantID = "grant-1"
	cmd.ContextViewRef = json.RawMessage(`{"receipt_ref":"receipt-1"}`)
	cmd.Payload = mustJSON(map[string]any{
		"prepare_id": "prep-real-resolver",
		"runtime":    map[string]any{"type": "pi", "model": roomWarmupTestModel, "reasoning_effort": "none"},
		"session_options": map[string]any{
			"thread_name":            "Meta",
			"base_instructions":      "Agent Persona",
			"developer_instructions": roomWarmupStaticPart + "\n\n" + lingercontext.StaticPrefixEndMarker + "\n\n" + roomWarmupDynamic,
		},
		"session": map[string]any{
			"session_id":         "123e4567-e89b-12d3-a456-426614174000",
			"lingerMaterialized": false,
		},
	})

	if err := d.handleProviderPrepare(t.Context(), stream, cmd); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-real-resolver"); payload["outcome"] != "ready" {
		t.Fatalf("real resolver prepare outcome = %v, want ready", payload)
	}
	d.WaitForOperations()

	if calls.Load() != 1 {
		t.Fatalf("real resolver warmup calls = %d, want 1", calls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if seenReq.WorkingDir != ws || seenReq.Model != roomWarmupTestModel || seenReq.Effort != "none" ||
		!strings.Contains(seenReq.SystemPrompt, roomWarmupDynamic) {
		t.Fatalf("real resolver warmup request = %+v", seenReq)
	}
}

func TestRoomPrefixWarmupCanceledByStopAgentOperationsAndBlockedWhenLocallyStopped(t *testing.T) {
	t.Run("stops_target_agent_without_canceling_other_agent", func(t *testing.T) {
		ws := t.TempDir()
		resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		started := make(chan struct{}, 2)
		canceled := make(chan struct{}, 2)
		releaseOther := make(chan struct{})
		var calls atomic.Int32

		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 10*time.Millisecond,
			func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
				n := calls.Add(1)
				started <- struct{}{}
				if n == 1 {
					<-ctx.Done()
					canceled <- struct{}{}
					return 0, ctx.Err()
				}
				select {
				case <-releaseOther:
					return 5100, nil
				case <-ctx.Done():
					canceled <- struct{}{}
					return 0, ctx.Err()
				}
			},
		)

		// 1. Start warm-up for agent-1 and stop agent-1 via stopAgentOperations -> cancels immediately.
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-stop-a1", "agent-1", "room-stop-1")); err != nil {
			t.Fatal(err)
		}
		waitForProviderPrepared(t, stream, "prep-stop-a1")
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("agent-1 warmup did not start")
		}

		if err := d.stopAgentOperations(t.Context(), "agent-1", "stopped by owner"); err != nil {
			t.Fatalf("stopAgentOperations(agent-1): %v", err)
		}
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("stopAgentOperations did not cancel agent-1 Layer-2 warmup")
		}
		d.WaitForOperations()

		// 2. Start warm-up for agent-2, then stop agent-3 -> agent-2 warm-up must NOT be canceled.
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-stop-a2", "agent-2", "room-stop-2")); err != nil {
			t.Fatal(err)
		}
		waitForProviderPrepared(t, stream, "prep-stop-a2")
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("agent-2 warmup did not start")
		}
		if err := d.stopAgentOperations(t.Context(), "agent-3", "stopped unrelated agent"); err != nil {
			t.Fatalf("stopAgentOperations(agent-3): %v", err)
		}
		select {
		case <-canceled:
			t.Fatal("stopping agent-3 unexpectedly canceled agent-2 warmup")
		case <-time.After(30 * time.Millisecond):
		}
		close(releaseOther)
		d.WaitForOperations()
	})

	t.Run("locally_stopped_blocks_scheduling_and_post_debounce", func(t *testing.T) {
		ws := t.TempDir()
		spec := defaultRoomWarmupSpec(t, ws)
		resolver := &roomWarmupResolver{spec: spec}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		var calls atomic.Int32
		d, _ := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 40*time.Millisecond,
			func(context.Context, RoomPrefixWarmupRequest) (int, error) {
				calls.Add(1)
				return 5000, nil
			},
		)

		cmd := piRoomPrepareCommand("prep-stopped-direct", "agent-stopped", "room-stopped")
		spec.LocalEngine = "polystrata"

		// Pre-existing locallyStopped blocks scheduling immediately.
		d.activeMu.Lock()
		d.locallyStopped["agent-stopped"] = true
		d.activeMu.Unlock()
		d.maybeScheduleRoomPrefixWarmup(cmd, spec)
		d.WaitForOperations()
		if calls.Load() != 0 {
			t.Fatalf("calls when locallyStopped before schedule = %d, want 0", calls.Load())
		}

		// Marking locallyStopped during debounce blocks post-debounce execution even without cancel.
		d.activeMu.Lock()
		delete(d.locallyStopped, "agent-stopped")
		d.activeMu.Unlock()
		d.maybeScheduleRoomPrefixWarmup(cmd, spec)
		d.activeMu.Lock()
		d.locallyStopped["agent-stopped"] = true
		d.activeMu.Unlock()
		d.WaitForOperations()
		if calls.Load() != 0 {
			t.Fatalf("calls when locallyStopped set during debounce = %d, want 0", calls.Load())
		}
	})
}

func TestRoomPrefixWarmupCanceledByModelInvokeAndBlockedWhenActive(t *testing.T) {
	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	invokeStarted := make(chan struct{}, 1)
	invokeRelease := make(chan struct{})
	invoker := &callbackModelInvoker{
		invoke: func(ctx context.Context, _ provider.ModelInvokeRequest) provider.ModelInvokeResult {
			invokeStarted <- struct{}{}
			select {
			case <-invokeRelease:
				return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCompleted, Text: "ok"}
			case <-ctx.Done():
				return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled}
			}
		},
	}

	warmupStarted := make(chan struct{}, 1)
	warmupCanceled := make(chan struct{}, 1)
	var warmupCalls atomic.Int32
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, invoker, 10*time.Millisecond,
		func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
			warmupCalls.Add(1)
			warmupStarted <- struct{}{}
			<-ctx.Done()
			warmupCanceled <- struct{}{}
			return 0, ctx.Err()
		},
	)

	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-mi-1", "agent-1", "room-mi-1")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-mi-1")
	select {
	case <-warmupStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("warmup did not start")
	}

	// Admitting model.invoke cancels in-flight warm-up immediately.
	invokeCmd := modelInvokeCommand("invoke-1", map[string]any{
		"invoke_id":        "invoke-1",
		"model":            roomWarmupTestModel,
		"mode":             "text",
		"reasoning_effort": "none",
		"input":            "ping",
	})
	invokeCmd.RuntimeType = "pi"
	if err := d.handleModelInvoke(t.Context(), stream, invokeCmd); err != nil {
		t.Fatal(err)
	}
	select {
	case <-warmupCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("handleModelInvoke did not cancel in-flight Layer-2 warmup")
	}
	select {
	case <-invokeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("model invoke did not start")
	}

	// Active model.invoke blocks scheduling new Layer-2 warm-ups.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-mi-2", "agent-2", "room-mi-2")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-mi-2")

	close(invokeRelease)
	d.WaitForOperations()
	if warmupCalls.Load() != 1 {
		t.Fatalf("warmupCalls = %d, want 1 (blocked while model.invoke active)", warmupCalls.Load())
	}
}

func TestRoomPrefixWarmupSkippedOrFailedDoesNotPopulateDedupCache(t *testing.T) {
	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	var calls atomic.Int32
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
		func(context.Context, RoomPrefixWarmupRequest) (int, error) {
			switch calls.Add(1) {
			case 1:
				// PolyStrata busy/preempted -> 0 tokens, nil error.
				return 0, nil
			case 2:
				// Best-effort error.
				return 0, errors.New("transient polystrata timeout")
			default:
				// Third attempt succeeds -> populates dedup cache.
				return 5120, nil
			}
		},
	)

	for i := 1; i <= 4; i++ {
		prepID := fmt.Sprintf("prep-retry-%d", i)
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand(prepID, "agent-1", "room-retry")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, prepID); payload["outcome"] != "ready" {
			t.Fatalf("%s outcome = %v, want ready", prepID, payload)
		}
		d.WaitForOperations()
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (skipped and failed do not cache; 3rd caches so 4th dedups)", calls.Load())
	}
}

func TestRoomPrefixWarmupEligibilityGuards(t *testing.T) {
	ws := t.TempDir()
	writeWarmupSkillFixture(t, ws, "canvas", "Draft outbound content.")

	cases := []struct {
		name       string
		runtime    string
		contextKey string
		engine     string
		parked     bool
		mutate     func(*provider.OperationSpec)
		wantWarmup bool
		wantSuffix string
	}{
		{
			name:       "resumed_session_warmed",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-resumed"),
			engine:     "polystrata",
			parked:     true,
			mutate: func(s *provider.OperationSpec) {
				s.CreateProviderSessionID = ""
				s.ResumeSessionID = "existing-session"
			},
			wantWarmup: true,
		},
		{
			name:       "llama_cpp_engine_skipped",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-llama"),
			engine:     "llama_cpp",
			parked:     true,
			wantWarmup: false,
		},
		{
			name:       "empty_engine_skipped",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-empty-engine"),
			engine:     "",
			parked:     true,
			wantWarmup: false,
		},
		{
			name:       "custom_mcp_relays_skipped",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-mcp"),
			engine:     "polystrata",
			parked:     true,
			mutate:     func(s *provider.OperationSpec) { s.MCPRelays = json.RawMessage(`[{"name":"docs"}]`) },
			wantWarmup: false,
		},
		{
			name:       "alter_ego_key_skipped",
			runtime:    "pi",
			contextKey: `["alter_ego","agent-1","task","task-1"]`,
			engine:     "polystrata",
			parked:     true,
			wantWarmup: false,
		},
		{
			name:       "non_meta_key_skipped",
			runtime:    "pi",
			contextKey: "context-plain",
			engine:     "polystrata",
			parked:     true,
			wantWarmup: false,
		},
		{
			name:       "zero_static_prefix_skipped",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-no-marker"),
			engine:     "polystrata",
			parked:     true,
			mutate:     func(s *provider.OperationSpec) { s.StaticPrefixBytes = 0 },
			wantWarmup: false,
		},
		{
			name:       "no_dynamic_tail_skipped",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-no-tail"),
			engine:     "polystrata",
			parked:     true,
			mutate: func(s *provider.OperationSpec) {
				s.SystemPrompt = roomWarmupStaticPart
				s.StaticPrefixBytes = len(roomWarmupStaticPart)
			},
			wantWarmup: false,
		},
		{
			name:       "already_parked_not_scheduled",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-already-parked"),
			engine:     "polystrata",
			parked:     false,
			wantWarmup: false,
		},
		{
			name:       "unindexed_minimal_skills_uses_effective_prompt",
			runtime:    "pi",
			contextKey: metaRoomKey("agent-1", "room-effective"),
			engine:     "polystrata",
			parked:     true,
			mutate:     func(s *provider.OperationSpec) { s.SkillsIndexed = false },
			wantWarmup: true,
			wantSuffix: native.FormatPiMinimalSkillIndex([]native.PiSkillEntry{{Name: "canvas", Hint: "Draft outbound content"}}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := defaultRoomWarmupSpec(t, ws)
			if tc.mutate != nil {
				tc.mutate(&spec)
			}
			resolver := &roomWarmupResolver{spec: spec}
			backend := &roomWarmupBackend{parked: tc.parked}
			models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: tc.engine}}

			var calls atomic.Int32
			var gotPrompt string
			var mu sync.Mutex
			d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
				func(_ context.Context, req RoomPrefixWarmupRequest) (int, error) {
					calls.Add(1)
					mu.Lock()
					gotPrompt = req.SystemPrompt
					mu.Unlock()
					return 4800, nil
				},
			)

			cmd := piRoomPrepareCommand("prep-"+tc.name, "agent-1", "room-x")
			cmd.RuntimeType = tc.runtime
			cmd.ExecutionContextKey = tc.contextKey
			if err := d.handleProviderPrepare(t.Context(), stream, cmd); err != nil {
				t.Fatal(err)
			}
			payload := waitForProviderPrepared(t, stream, "prep-"+tc.name)
			wantOutcome := "ready"
			if !tc.parked {
				wantOutcome = "already_ready"
			}
			if payload["outcome"] != wantOutcome {
				t.Fatalf("prepare outcome = %v, want %s", payload, wantOutcome)
			}
			d.WaitForOperations()

			if tc.wantWarmup && calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1", calls.Load())
			}
			if !tc.wantWarmup && calls.Load() != 0 {
				t.Fatalf("calls = %d, want 0", calls.Load())
			}
			if tc.wantSuffix != "" {
				mu.Lock()
				hasSuffix := strings.HasSuffix(gotPrompt, tc.wantSuffix)
				mu.Unlock()
				if !hasSuffix {
					t.Fatalf("effective prompt missing minimal skill index suffix %q: got %q", tc.wantSuffix, gotPrompt)
				}
			}
		})
	}
}

func TestRoomPrefixWarmupInvalidateAndBounds(t *testing.T) {
	// Nil receiver must be safe.
	var nilDaemon *Daemon
	nilDaemon.InvalidateRoomPrefixWarmups()

	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	blockFirst := atomic.Bool{}
	blockFirst.Store(true)
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 1)
	var calls atomic.Int32

	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
		func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
			n := calls.Add(1)
			started <- struct{}{}
			if n == 1 && blockFirst.Load() {
				<-ctx.Done()
				canceled <- struct{}{}
				return 0, ctx.Err()
			}
			return 5100, nil
		},
	)

	// 1. InvalidateRoomPrefixWarmups cancels an in-flight warm-up immediately.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-inv-1", "agent-1", "room-inv")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-inv-1")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first warmup did not start")
	}
	d.InvalidateRoomPrefixWarmups()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("InvalidateRoomPrefixWarmups did not cancel active warmup")
	}
	d.WaitForOperations()

	// 2. Next prepare succeeds and populates cache, then Invalidate clears cache so a 3rd prepare warms again.
	blockFirst.Store(false)
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-inv-2", "agent-1", "room-inv")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-inv-2")
	d.WaitForOperations()
	if calls.Load() != 2 {
		t.Fatalf("calls after warm = %d, want 2", calls.Load())
	}

	d.InvalidateRoomPrefixWarmups()

	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-inv-3", "agent-1", "room-inv")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-inv-3")
	d.WaitForOperations()
	if calls.Load() != 3 {
		t.Fatalf("calls after invalidate + re-prepare = %d, want 3", calls.Load())
	}

	// 3. Map size bounds stay capped at maxRoomPrepareAgents, maxRoomWarmupWarmed, and maxRoomCustomMCPRelays.
	baseNow := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return baseNow }
	for i := range maxRoomPrepareAgents + 20 {
		baseNow = baseNow.Add(time.Millisecond)
		d.recordRoomPresencePrepare(metaRoomKey("agent-1", fmt.Sprintf("room-cap-%03d", i)))
	}
	for i := range maxRoomCustomMCPRelays + 20 {
		baseNow = baseNow.Add(time.Millisecond)
		d.recordRoomCustomMCPRelays(metaRoomKey("agent-1", fmt.Sprintf("room-mcp-cap-%03d", i)), true)
	}
	d.roomWarmupMu.Lock()
	presenceCount := len(d.roomPrepareAgents)
	customMCPCount := len(d.roomCustomMCPRelays)
	for i := range maxRoomWarmupWarmed + 10 {
		baseNow = baseNow.Add(time.Millisecond)
		d.recordRoomWarmupWarmedLocked(fmt.Sprintf("fp-%03d", i), baseNow)
	}
	warmedCount := len(d.roomWarmupWarmed)
	d.roomWarmupMu.Unlock()
	if presenceCount > maxRoomPrepareAgents {
		t.Fatalf("roomPrepareAgents len = %d, want <= %d", presenceCount, maxRoomPrepareAgents)
	}
	if warmedCount > maxRoomWarmupWarmed {
		t.Fatalf("roomWarmupWarmed len = %d, want <= %d", warmedCount, maxRoomWarmupWarmed)
	}
	if customMCPCount > maxRoomCustomMCPRelays {
		t.Fatalf("roomCustomMCPRelays len = %d, want <= %d", customMCPCount, maxRoomCustomMCPRelays)
	}
}

func TestRoomPrefixWarmupDrainAndCleanShutdownUnderRace(t *testing.T) {
	ws := t.TempDir()
	resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 10*time.Millisecond,
		func(ctx context.Context, _ RoomPrefixWarmupRequest) (int, error) {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
			return 0, ctx.Err()
		},
	)

	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-drain", "agent-1", "room-drain")); err != nil {
		t.Fatal(err)
	}
	waitForProviderPrepared(t, stream, "prep-drain")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("warmup did not start before Drain")
	}

	d.Drain()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("Drain did not cancel in-flight Layer-2 warmup")
	}

	done := make(chan struct{})
	go func() {
		d.WaitForOperations()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("WaitForOperations did not finish cleanly after Drain")
	}
}

func TestRoomPrefixWarmupYieldingModelInvoke(t *testing.T) {
	t.Run("canceling_model_invoke_waits_for_unwind_then_warms_and_caches", func(t *testing.T) {
		ws := t.TempDir()
		resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		invokeStarted := make(chan struct{}, 1)
		invokeCanceled := make(chan struct{}, 1)
		releaseUnwind := make(chan struct{})
		invoker := &callbackModelInvoker{
			invoke: func(ctx context.Context, _ provider.ModelInvokeRequest) provider.ModelInvokeResult {
				invokeStarted <- struct{}{}
				<-ctx.Done()
				invokeCanceled <- struct{}{}
				<-releaseUnwind
				return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled}
			},
		}

		warmupDone := make(chan struct{}, 2)
		var warmupCalls atomic.Int32
		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, invoker, 10*time.Millisecond,
			func(context.Context, RoomPrefixWarmupRequest) (int, error) {
				warmupCalls.Add(1)
				warmupDone <- struct{}{}
				return 5120, nil
			},
		)

		// 1. Start a background model_invoke and send cancel:model_invoke (scheduler_yield),
		// keeping runModelInvoke unwinding while provider.prepare runs.
		invokeCmd := modelInvokeCommand("invoke-yield", map[string]any{
			"invoke_id":        "invoke-yield",
			"model":            roomWarmupTestModel,
			"mode":             "structured",
			"reasoning_effort": "none",
			"input":            "summarize",
			"output_schema":    map[string]any{"type": "object"},
		})
		invokeCmd.RuntimeType = "pi"
		if err := d.handleModelInvoke(t.Context(), stream, invokeCmd); err != nil {
			t.Fatal(err)
		}
		select {
		case <-invokeStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("model invoke did not start")
		}

		cancelCmd := protocol.Command{
			Type:            protocol.CommandModelInvokeCancel,
			ProtocolVersion: "2",
			CommandID:       "cancel-invoke-yield",
			RunnerID:        "computer-1",
			Payload:         mustJSON(map[string]any{"invoke_id": "invoke-yield", "reason": "scheduler_yield"}),
		}
		if err := d.cancelModelInvoke(cancelCmd); err != nil {
			t.Fatal(err)
		}
		select {
		case <-invokeCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("model invoke did not observe cancellation")
		}

		// 2. provider.prepare completes while the canceled model_invoke is still unwinding.
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-yield-1", "agent-1", "room-yield")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, "prep-yield-1"); payload["outcome"] != "ready" {
			t.Fatalf("prepare outcome = %v, want ready", payload)
		}

		// Warm-up must stay parked until the canceled model_invoke finishes unwinding.
		select {
		case <-warmupDone:
			t.Fatal("warmup ran before canceled model_invoke finished unwinding")
		case <-time.After(50 * time.Millisecond):
		}
		if warmupCalls.Load() != 0 {
			t.Fatalf("warmupCalls while unwinding = %d, want 0", warmupCalls.Load())
		}

		// 3. Once the canceled model_invoke unwinds and closes done, Layer-2 warm-up executes.
		close(releaseUnwind)
		select {
		case <-warmupDone:
		case <-time.After(3 * time.Second):
			t.Fatal("warmup did not run after canceled model_invoke finished unwinding")
		}
		d.WaitForOperations()
		if warmupCalls.Load() != 1 {
			t.Fatalf("warmupCalls after unwind = %d, want 1", warmupCalls.Load())
		}

		// 4. Repeated prepare deduplicates because the warmed fingerprint was recorded.
		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-yield-2", "agent-1", "room-yield")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, "prep-yield-2"); payload["outcome"] != "ready" {
			t.Fatalf("second prepare outcome = %v, want ready", payload)
		}
		d.WaitForOperations()
		if warmupCalls.Load() != 1 {
			t.Fatalf("deduplicated warmupCalls = %d, want 1", warmupCalls.Load())
		}
	})

	t.Run("uncanceled_model_invoke_still_blocks_scheduling", func(t *testing.T) {
		ws := t.TempDir()
		resolver := &roomWarmupResolver{spec: defaultRoomWarmupSpec(t, ws)}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		invokeStarted := make(chan struct{}, 1)
		releaseInvoke := make(chan struct{})
		invoker := &callbackModelInvoker{
			invoke: func(ctx context.Context, _ provider.ModelInvokeRequest) provider.ModelInvokeResult {
				invokeStarted <- struct{}{}
				select {
				case <-releaseInvoke:
					return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCompleted, Text: "ok"}
				case <-ctx.Done():
					return provider.ModelInvokeResult{Outcome: provider.ModelInvokeCanceled}
				}
			},
		}

		var warmupCalls atomic.Int32
		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, invoker, 5*time.Millisecond,
			func(context.Context, RoomPrefixWarmupRequest) (int, error) {
				warmupCalls.Add(1)
				return 5120, nil
			},
		)

		invokeCmd := modelInvokeCommand("invoke-active", map[string]any{
			"invoke_id":        "invoke-active",
			"model":            roomWarmupTestModel,
			"mode":             "text",
			"reasoning_effort": "none",
			"input":            "ping",
		})
		invokeCmd.RuntimeType = "pi"
		if err := d.handleModelInvoke(t.Context(), stream, invokeCmd); err != nil {
			t.Fatal(err)
		}
		select {
		case <-invokeStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("active model invoke did not start")
		}

		if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-blocked", "agent-1", "room-blocked")); err != nil {
			t.Fatal(err)
		}
		if payload := waitForProviderPrepared(t, stream, "prep-blocked"); payload["outcome"] != "ready" {
			t.Fatalf("prepare outcome = %v, want ready", payload)
		}

		// Even after the un-canceled invoke later finishes, no warm-up was scheduled.
		close(releaseInvoke)
		d.WaitForOperations()
		if warmupCalls.Load() != 0 {
			t.Fatalf("warmupCalls = %d, want 0 when un-canceled model_invoke was active", warmupCalls.Load())
		}
	})

	t.Run("stuck_canceling_model_invoke_unwinds_cleanly_on_timeout_and_cancel", func(t *testing.T) {
		ws := t.TempDir()
		spec := defaultRoomWarmupSpec(t, ws)
		spec.LocalEngine = "polystrata"
		resolver := &roomWarmupResolver{spec: spec}
		backend := &roomWarmupBackend{parked: true}
		models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

		var warmupCalls atomic.Int32
		d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 5*time.Millisecond,
			func(context.Context, RoomPrefixWarmupRequest) (int, error) {
				warmupCalls.Add(1)
				return 5120, nil
			},
		)

		// 1. Timeout bounds the wait when a canceled model_invoke never exits.
		d.roomWarmupTimeout = 40 * time.Millisecond
		stuckDone := make(chan struct{})
		d.modelInvokeMu.Lock()
		d.modelInvokes["stuck-timeout"] = &modelInvoke{
			id:       "stuck-timeout",
			cancel:   func() {},
			canceled: true,
			done:     stuckDone,
		}
		d.modelInvokeMu.Unlock()

		d.maybeScheduleRoomPrefixWarmup(piRoomPrepareCommand("prep-stuck-timeout", "agent-1", "room-stuck-1"), spec)

		waitDone := make(chan struct{})
		go func() {
			d.roomWarmupWG.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
			t.Fatal("roomWarmupWG.Wait did not unwind after warmCtx timeout")
		}
		if warmupCalls.Load() != 0 {
			t.Fatalf("warmupCalls after timeout = %d, want 0", warmupCalls.Load())
		}

		// 2. Real Run admission (handleOperationStart) cancels the wait immediately with zero leak.
		d.roomWarmupTimeout = 5 * time.Second
		d.maybeScheduleRoomPrefixWarmup(piRoomPrepareCommand("prep-stuck-cancel", "agent-1", "room-stuck-2"), spec)
		time.Sleep(25 * time.Millisecond)

		opStart := startFromPrepare(prepareCommand("op-preempt-stuck"))
		opStart.RuntimeType = "pi"
		opStart.AgentID = "agent-1"
		opStart.ExecutionContextKey = metaRoomKey("agent-1", "room-stuck-2")
		if err := d.handleOperationStart(t.Context(), stream, opStart); err != nil {
			t.Fatal(err)
		}

		cancelWaitDone := make(chan struct{})
		go func() {
			d.roomWarmupWG.Wait()
			close(cancelWaitDone)
		}()
		select {
		case <-cancelWaitDone:
		case <-time.After(3 * time.Second):
			t.Fatal("roomWarmupWG.Wait did not unwind after handleOperationStart")
		}
		d.WaitForOperations()
		if warmupCalls.Load() != 0 {
			t.Fatalf("warmupCalls after operation preemption = %d, want 0", warmupCalls.Load())
		}
	})
}

func TestRoomPrefixWarmupResumedRoomWarmsDeduplicatesAndCancelsOnOperationStart(t *testing.T) {
	ws := t.TempDir()
	spec := defaultRoomWarmupSpec(t, ws)
	spec.CreateProviderSessionID = ""
	spec.ResumeSessionID = "existing-pi-session-42"

	resolver := &roomWarmupResolver{spec: spec}
	backend := &roomWarmupBackend{parked: true}
	models := &fakeLocalModels{engines: map[string]string{roomWarmupTestModel: "polystrata"}}

	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 1)
	blockSecond := atomic.Bool{}
	var calls atomic.Int32
	var seenReq RoomPrefixWarmupRequest
	var mu sync.Mutex

	d, stream := newRoomWarmupTestDaemon(t, resolver, backend, models, nil, 10*time.Millisecond,
		func(ctx context.Context, req RoomPrefixWarmupRequest) (int, error) {
			n := calls.Add(1)
			mu.Lock()
			seenReq = req
			mu.Unlock()
			started <- struct{}{}
			if n == 2 && blockSecond.Load() {
				<-ctx.Done()
				canceled <- struct{}{}
				return 0, ctx.Err()
			}
			return 5200, nil
		},
	)

	// 1. First prepare for a resumed Meta Room executes Layer-2 warm-up cleanly.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-resumed-1", "agent-1", "room-resumed-1")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-resumed-1"); payload["outcome"] != "ready" {
		t.Fatalf("prepare outcome = %v, want ready", payload)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("resumed room warmup did not start")
	}
	d.WaitForOperations()
	if calls.Load() != 1 {
		t.Fatalf("resumed room warmup calls = %d, want 1", calls.Load())
	}
	mu.Lock()
	if seenReq.Model != roomWarmupTestModel || seenReq.SystemPrompt != roomWarmupFullPrompt || seenReq.WorkingDir != ws {
		t.Fatalf("unexpected resumed room warmup request: %+v", seenReq)
	}
	mu.Unlock()

	// 2. Repeated prepare for the same resumed Room deduplicates within TTL.
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-resumed-2", "agent-1", "room-resumed-1")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-resumed-2"); payload["outcome"] != "ready" {
		t.Fatalf("second prepare outcome = %v, want ready", payload)
	}
	d.WaitForOperations()
	if calls.Load() != 1 {
		t.Fatalf("deduplicated resumed room warmup calls = %d, want 1", calls.Load())
	}

	// 3. In-flight warm-up on a resumed Room is canceled immediately by operation.start.
	d.InvalidateRoomPrefixWarmups()
	blockSecond.Store(true)
	if err := d.handleProviderPrepare(t.Context(), stream, piRoomPrepareCommand("prep-resumed-3", "agent-1", "room-resumed-1")); err != nil {
		t.Fatal(err)
	}
	if payload := waitForProviderPrepared(t, stream, "prep-resumed-3"); payload["outcome"] != "ready" {
		t.Fatalf("third prepare outcome = %v, want ready", payload)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("resumed room second warmup did not start")
	}

	opStart := startFromPrepare(prepareCommand("op-resumed-1"))
	opStart.RuntimeType = "pi"
	opStart.AgentID = "agent-1"
	opStart.ExecutionContextKey = metaRoomKey("agent-1", "room-resumed-1")
	if err := d.handleOperationStart(t.Context(), stream, opStart); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("operation.start did not cancel in-flight resumed room warmup")
	}
	d.WaitForOperations()
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}
