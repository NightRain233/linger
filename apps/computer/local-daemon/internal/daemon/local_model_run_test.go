package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

const localRunModel = "localmodels-library/localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B-Q4_K_M"

type localModelOperationResolver struct {
	fakeOperationResolver
	piAgentDir      string
	includeIdentity bool
}

func (r localModelOperationResolver) Resolve(ctx context.Context, command protocol.Command, request json.RawMessage) (provider.OperationSpec, error) {
	spec, err := r.fakeOperationResolver.Resolve(ctx, command, request)
	spec.Model = localRunModel
	if r.piAgentDir != "" || r.includeIdentity {
		spec.TenantID = command.TenantID
		spec.OwnerActorID = "owner-1"
		spec.AgentID = command.AgentID
		spec.ScopeID = command.ExecutionContextKey
	}
	if r.piAgentDir != "" {
		spec.Environment = map[string]string{"PI_CODING_AGENT_DIR": r.piAgentDir}
	}
	return spec, err
}

// A Pi Run whose local model cannot be loaded fails before its Runtime
// starts, with local_model_unavailable when the Agent Service accepts it and
// model_unavailable otherwise, and the model stays offered.
func TestPiRunFailsWhenItsLocalModelCannotLoad(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		code     string
	}{
		{"service accepts local_model_unavailable", []string{serviceFeatureLocalModelUnavailable}, "local_model_unavailable"},
		{"older service", nil, "model_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) { runPiRunWithUnloadableModel(t, tc.features, tc.code) })
	}
}

func runPiRunWithUnloadableModel(t *testing.T, features []string, wantCode string) {
	device, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	payload := mustJSON(map[string]any{
		"kind": "run.start", "runtime": map[string]any{"type": "pi"},
		"input": map[string]any{"type": "text", "text": "hello"},
	})
	stream := &fakeStream{commands: []protocol.Command{
		{Type: "runner.welcome", ConnectionEpoch: 7, ServiceFeatures: features},
		{Type: protocol.CommandRegistrationSnapshot, CommandID: "registration-snapshot-1", ConnectionEpoch: 7,
			Payload: mustJSON([]transport.RuntimeRegistration{{
				RegistrationID: "reg-1",
				Observation: transport.RegistrationObservation{
					TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
					Status: "online", Revision: 1, Capabilities: []string{"turn"},
				},
			}})},
		{Type: protocol.CommandOperationStart, CommandID: "cmd-123",
			ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
			AgentID: "agent-1", OperationID: "op-1", ConnectionEpoch: 7, Payload: payload,
			RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
			ExecutionContextKey: "context-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
		},
	}}
	library := &fakeLocalModels{ensureErr: &localmodels.LocalModelLoadError{Code: "LOAD_NO_ROOM", ModelID: "qwen3-4b:Q4_K_M"}}
	started := false
	var rejected []string
	daemon, err := newTestDaemon(t, Options{
		OnModelUnavailable: func(runtimeType, modelID string) { rejected = append(rejected, runtimeType, modelID) },
		ComputerID:         "computer-1",
		OperationResolver:  localModelOperationResolver{},
		ControlPlane:       fakeControlPlane{stream: stream},
		IdentityStore:      fakeStore{value: device},
		LocalModels:        library,
		Executor: provider.Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
			started = true
			return nil, errors.New("the Runtime must not start")
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon.daemonID = device.DaemonID
	if err := daemon.runConnection(context.Background(), device); !errors.Is(err, io.EOF) {
		t.Fatalf("Run() error = %v, want EOF from fake stream", err)
	}
	var terminal protocol.Event
	deadline := time.Now().Add(5 * time.Second)
	for terminal.Type == "" && time.Now().Before(deadline) {
		for _, event := range stream.snapshotEvents() {
			if event.Type == protocol.EventOperationCompleted || event.Type == protocol.EventOperationFailed {
				terminal = event
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if terminal.Type != protocol.EventOperationFailed {
		t.Fatalf("terminal = %s, want %s", terminal.Type, protocol.EventOperationFailed)
	}
	if started {
		t.Fatal("the Runtime started")
	}
	if len(library.ensured) != 1 || library.ensured[0] != localRunModel {
		t.Fatalf("EnsureLoaded calls = %v", library.ensured)
	}
	var failed struct {
		Failure provider.RuntimeExecutionFailure `json:"failure"`
	}
	if err := json.Unmarshal(terminal.Payload, &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Failure.Code != wantCode || failed.Failure.RuntimeType != "pi" {
		t.Fatalf("failure = %+v", failed.Failure)
	}
	// The Computer could not load the model; the provider did not refuse it.
	if len(rejected) != 0 {
		t.Fatalf("rejected %v", rejected)
	}
}

// Only a Pi Run that names a model asks the library.
func TestEnsureLocalModelSkipsRunsWithoutAPiModel(t *testing.T) {
	library := &fakeLocalModels{}
	d := &Daemon{localModels: library}
	for _, tc := range []struct{ runtimeType, model string }{{"codex", localRunModel}, {"claude", localRunModel}, {"pi", ""}} {
		if code, err := d.ensureLocalModel(t.Context(), tc.runtimeType, tc.model); code != "" || err != nil {
			t.Fatalf("%s %q: code %q, err %v", tc.runtimeType, tc.model, code, err)
		}
	}
	if len(library.ensured) != 0 {
		t.Fatalf("EnsureLoaded calls = %v", library.ensured)
	}
	if code, err := d.ensureLocalModel(t.Context(), "pi", localRunModel); code != "" || err != nil || len(library.ensured) != 1 {
		t.Fatalf("a loaded model: code %q, err %v, calls %v", code, err, library.ensured)
	}
}

// A Pi Run on a library model holds an active use lease while the provider runs
// and releases it once after the terminal event, preventing idle auto-unload
// mid-run without leaking leases.
func TestPiRunHoldsAndReleasesLocalModelUseLease(t *testing.T) {
	device, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	payload := mustJSON(map[string]any{
		"kind": "run.start", "runtime": map[string]any{"type": "pi"},
		"input": map[string]any{"type": "text", "text": "hello"},
	})
	streamRelease := make(chan struct{})
	stream := &fakeStream{
		commands: []protocol.Command{
			{Type: "runner.welcome", ConnectionEpoch: 7, ServiceFeatures: []string{serviceFeatureLocalModelUnavailable}},
			{Type: protocol.CommandRegistrationSnapshot, CommandID: "registration-snapshot-1", ConnectionEpoch: 7,
				Payload: mustJSON([]transport.RuntimeRegistration{{
					RegistrationID: "reg-1",
					Observation: transport.RegistrationObservation{
						TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
						Status: "online", Revision: 1, Capabilities: []string{"turn"},
					},
				}})},
			{Type: protocol.CommandOperationStart, CommandID: "cmd-lease-1",
				ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
				AgentID: "agent-1", OperationID: "op-lease-1", ConnectionEpoch: 7, Payload: payload,
				RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
				ExecutionContextKey: "context-lease-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
			},
		},
		wait: streamRelease,
	}
	library := &fakeLocalModels{}
	providerStarted := make(chan struct{}, 1)
	providerRelease := make(chan struct{})
	d, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		OperationResolver: localModelOperationResolver{piAgentDir: t.TempDir()},
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{value: device},
		LocalModels:       library,
		Executor: provider.Executor{
			RuntimeHomeRoot: t.TempDir(),
			TempBase:        t.TempDir(),
			NewBackend: func(string, native.Profile) (native.Runtime, error) {
				providerStarted <- struct{}{}
				return heldBackend{release: providerRelease}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.daemonID = device.DaemonID
	done := make(chan error, 1)
	go func() { done <- d.runConnection(context.Background(), device) }()

	select {
	case <-providerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("Pi provider did not start")
	}
	library.mu.Lock()
	activeWhileRunning := library.activeLeases[localRunModel]
	releasesWhileRunning := library.leaseReleases
	library.mu.Unlock()
	if activeWhileRunning != 1 || releasesWhileRunning != 0 {
		t.Fatalf("while running: activeLeases=%d releases=%d, want 1 and 0", activeWhileRunning, releasesWhileRunning)
	}

	close(providerRelease)
	awaitAcceptedOperationEvent(t, stream, "op-lease-1", protocol.EventOperationCompleted)
	close(streamRelease)
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("runConnection() error = %v, want EOF", err)
	}
	d.WaitForOperations()

	library.mu.Lock()
	activeAfter := library.activeLeases[localRunModel]
	releasesAfter := library.leaseReleases
	library.mu.Unlock()
	if activeAfter != 0 || releasesAfter != 1 {
		t.Fatalf("after terminal event: activeLeases=%d releases=%d, want 0 and 1", activeAfter, releasesAfter)
	}
}

func TestPiRunEmitsLoadingLocalModelStatusBeforeEnsureLoaded(t *testing.T) {
	for _, tc := range []struct {
		name         string
		features     []string
		standby      bool
		wantPreStart bool
	}{
		{"standby with loading status feature", []string{serviceFeatureLocalModelUnavailable, serviceFeatureLocalModelLoadingStatus}, true, true},
		{"standby without loading status feature", []string{serviceFeatureLocalModelUnavailable}, true, false},
		{"already loaded with loading status feature", []string{serviceFeatureLocalModelUnavailable, serviceFeatureLocalModelLoadingStatus}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device, err := transport.GenerateIdentity()
			if err != nil {
				t.Fatal(err)
			}
			payload := mustJSON(map[string]any{
				"kind": "run.start", "runtime": map[string]any{"type": "pi"},
				"input": map[string]any{"type": "text", "text": "hello"},
			})
			stream := &fakeStream{commands: []protocol.Command{
				{Type: "runner.welcome", ConnectionEpoch: 7, ServiceFeatures: tc.features},
				{Type: protocol.CommandRegistrationSnapshot, CommandID: "registration-snapshot-1", ConnectionEpoch: 7,
					Payload: mustJSON([]transport.RuntimeRegistration{{
						RegistrationID: "reg-1",
						Observation: transport.RegistrationObservation{
							TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
							Status: "online", Revision: 1, Capabilities: []string{"turn"},
						},
					}})},
				{Type: protocol.CommandOperationStart, CommandID: "cmd-loading-1",
					ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
					AgentID: "agent-1", OperationID: "op-loading-1", ConnectionEpoch: 7, Payload: payload,
					RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
					ExecutionContextKey: "context-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
				},
			}}
			library := &fakeLocalModels{
				standby:   map[string]bool{localRunModel: tc.standby},
				ensureErr: &localmodels.LocalModelLoadError{Code: "LOAD_NO_ROOM", ModelID: "qwen3-4b:Q4_K_M"},
			}
			daemon, err := newTestDaemon(t, Options{
				ComputerID:        "computer-1",
				OperationResolver: localModelOperationResolver{},
				ControlPlane:      fakeControlPlane{stream: stream},
				IdentityStore:     fakeStore{value: device},
				LocalModels:       library,
				Executor: provider.Executor{NewBackend: func(string, native.Profile) (native.Runtime, error) {
					return nil, errors.New("the Runtime must not start")
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			daemon.daemonID = device.DaemonID
			if err := daemon.runConnection(context.Background(), device); !errors.Is(err, io.EOF) {
				t.Fatalf("runConnection error = %v, want EOF", err)
			}
			var foundLoadingEvent bool
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				events := stream.snapshotEvents()
				var terminal bool
				for _, ev := range events {
					if ev.Type == protocol.EventOperationFailed {
						terminal = true
					}
					if ev.Type == protocol.EventOperationEvent {
						var body map[string]any
						if json.Unmarshal(ev.Payload, &body) == nil &&
							body["type"] == "status.changed" &&
							body["status"] == "queued" &&
							body["stage"] == "loading_local_model" {
							foundLoadingEvent = true
						}
					}
				}
				if terminal {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if foundLoadingEvent != tc.wantPreStart {
				t.Fatalf("foundLoadingEvent = %v, want %v", foundLoadingEvent, tc.wantPreStart)
			}
		})
	}
}

type windowAwareLocalModels struct {
	*fakeLocalModels
	nominalWindow   int
	effectiveWindow int
	onEnsure        func()
}

func (w *windowAwareLocalModels) EnsureLoaded(ctx context.Context, piModel string) error {
	if err := w.fakeLocalModels.EnsureLoaded(ctx, piModel); err != nil {
		return err
	}
	if w.onEnsure != nil {
		w.onEnsure()
	}
	return nil
}

func (w *windowAwareLocalModels) PiModelContextWindow(piModel string) int {
	if piModel == localRunModel {
		return w.nominalWindow
	}
	return 0
}

func (w *windowAwareLocalModels) PiModelEffectiveContextWindow(piModel string) int {
	if piModel == localRunModel {
		return w.effectiveWindow
	}
	return 0
}

type contextWindowResolver struct {
	localModelOperationResolver
	contextWindow int
}

func (r contextWindowResolver) Resolve(ctx context.Context, command protocol.Command, request json.RawMessage) (provider.OperationSpec, error) {
	spec, err := r.localModelOperationResolver.Resolve(ctx, command, request)
	spec.ContextWindow = r.contextWindow
	return spec, err
}

func TestResolveLocalModelContextWindowAndOffLockPiSync(t *testing.T) {
	t.Run("prefers effective posture, preserves discovered when posture missing, falls back to nominal", func(t *testing.T) {
		withEffective := &Daemon{localModels: &windowAwareLocalModels{
			fakeLocalModels: &fakeLocalModels{},
			nominalWindow:   131072,
			effectiveWindow: 16384,
		}}
		if got := withEffective.resolveLocalModelContextWindow("pi", localRunModel, 65536); got != 16384 {
			t.Fatalf("effective present: got %d, want 16384", got)
		}

		withoutEffective := &Daemon{localModels: &windowAwareLocalModels{
			fakeLocalModels: &fakeLocalModels{},
			nominalWindow:   131072,
			effectiveWindow: 0,
		}}
		if got := withoutEffective.resolveLocalModelContextWindow("pi", localRunModel, 32768); got != 32768 {
			t.Fatalf("effective missing with discovered: got %d, want 32768", got)
		}
		if got := withoutEffective.resolveLocalModelContextWindow("pi", localRunModel, 0); got != 131072 {
			t.Fatalf("effective missing without discovered: got %d, want 131072", got)
		}
	})

	t.Run("operation start syncs Pi settings before acquiring admissionMu", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "localmodels", "state")
		agentDir := filepath.Join(root, "localmodels", "tools", "gateway-home", ".pi", "agent")
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		settingsPath := filepath.Join(agentDir, "settings.json")
		if err := os.WriteFile(settingsPath, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}

		device, err := transport.GenerateIdentity()
		if err != nil {
			t.Fatal(err)
		}
		payload := mustJSON(map[string]any{
			"kind": "run.start", "runtime": map[string]any{"type": "pi"},
			"input": map[string]any{"type": "text", "text": "hello"},
		})
		streamRelease := make(chan struct{})
		stream := &fakeStream{
			commands: []protocol.Command{
				{Type: "runner.welcome", ConnectionEpoch: 7},
				{Type: protocol.CommandRegistrationSnapshot, CommandID: "reg-snap-1", ConnectionEpoch: 7,
					Payload: mustJSON([]transport.RuntimeRegistration{{
						RegistrationID: "reg-1",
						Observation: transport.RegistrationObservation{
							TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
							Status: "online", Revision: 1, Capabilities: []string{"turn"},
						},
					}})},
				{Type: protocol.CommandOperationStart, CommandID: "cmd-sync-1",
					ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
					AgentID: "agent-1", OperationID: "op-sync-1", ConnectionEpoch: 7, Payload: payload,
					RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
					ExecutionContextKey: "context-sync-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
				},
			},
			wait: streamRelease,
		}

		ensured := make(chan struct{})
		var observedContextWindow int
		var d *Daemon
		library := &windowAwareLocalModels{
			fakeLocalModels: &fakeLocalModels{},
			nominalWindow:   131072,
			effectiveWindow: 0,
			onEnsure: func() {
				// Hold admissionMu while EnsureLoaded returns so SyncPiCompactionSettings
				// can only finish if it runs before d.admissionMu.Lock().
				d.admissionMu.Lock()
				close(ensured)
			},
		}
		d, err = newTestDaemon(t, Options{
			ComputerID: "computer-1",
			OperationResolver: contextWindowResolver{
				localModelOperationResolver: localModelOperationResolver{piAgentDir: agentDir},
				contextWindow:               32768,
			},
			ControlPlane:  fakeControlPlane{stream: stream},
			IdentityStore: fakeStore{value: device},
			LocalModels:   library,
			Executor: provider.Executor{
				RuntimeHomeRoot: t.TempDir(),
				TempBase:        t.TempDir(),
				ManagedPiRoots:  func() []string { return []string{stateDir} },
				NewBackend: func(_ string, _ native.Profile) (native.Runtime, error) {
					return captureContextWindowBackend{onStart: func(spec native.RunSpec) {
						observedContextWindow = spec.ContextWindow
					}}, nil
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		d.daemonID = device.DaemonID

		done := make(chan error, 1)
		go func() { done <- d.runConnection(context.Background(), device) }()

		select {
		case <-ensured:
		case <-time.After(5 * time.Second):
			t.Fatal("EnsureLoaded was not called")
		}
		// Wait for settings.json sync while admissionMu is still held.
		deadline := time.Now().Add(5 * time.Second)
		synced := false
		for time.Now().Before(deadline) {
			raw, readErr := os.ReadFile(settingsPath)
			if readErr == nil && len(raw) > 2 {
				var doc map[string]any
				if json.Unmarshal(raw, &doc) == nil {
					if compaction, ok := doc["compaction"].(map[string]any); ok {
						if overrides, ok := compaction["modelOverrides"].(map[string]any); ok {
							if _, ok := overrides[localRunModel]; ok {
								synced = true
								break
							}
						}
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		d.admissionMu.Unlock()
		if !synced {
			t.Fatal("Pi settings.json was not synced off admissionMu")
		}

		awaitAcceptedOperationEvent(t, stream, "op-sync-1", protocol.EventOperationCompleted)
		close(streamRelease)
		if err := <-done; !errors.Is(err, io.EOF) {
			t.Fatalf("runConnection() error = %v, want EOF", err)
		}
		d.WaitForOperations()

		if observedContextWindow != 32768 {
			t.Fatalf("observed RunSpec.ContextWindow = %d, want preserved discovered 32768", observedContextWindow)
		}
		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		override := doc["compaction"].(map[string]any)["modelOverrides"].(map[string]any)[localRunModel].(map[string]any)
		if override["reserveTokens"] != float64(8192) || override["keepRecentTokens"] != float64(4096) {
			t.Fatalf("synced override = %+v, want (8192, 4096)", override)
		}
	})
}

type captureContextWindowBackend struct {
	onStart func(native.RunSpec)
}

func (b captureContextWindowBackend) Start(_ context.Context, _ string, spec native.RunSpec) (*native.Run, error) {
	if b.onStart != nil {
		b.onStart(spec)
	}
	events := make(chan native.Event)
	outcome := make(chan native.Outcome, 1)
	close(events)
	outcome <- native.Outcome{Status: "completed"}
	close(outcome)
	return &native.Run{Events: events, Outcome: outcome}, nil
}

func (f *fakeLocalModels) ManagedPiDirFor(piModel string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if piModel == "" || f.managedPiDir == "" {
		return ""
	}
	return f.managedPiDir
}

func (f *fakeLocalModels) EngineForModel(piModel string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.engines[piModel]
}

func (f *fakeLocalModels) SupportsNativeJSONSchema(piModel string, _ bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nativeJSONSchema[piModel]
}

func TestPiStandbyWakeInjectsManagedPiProfileBeforeStart(t *testing.T) {
	device, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	wantPiDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := mustJSON(map[string]any{
		"kind": "run.start", "runtime": map[string]any{"type": "pi"},
		"input": map[string]any{"type": "text", "text": "hello"},
	})
	stream := &fakeStream{commands: []protocol.Command{
		{Type: "runner.welcome", ConnectionEpoch: 7, ServiceFeatures: []string{serviceFeatureLocalModelLoadingStatus}},
		{Type: protocol.CommandRegistrationSnapshot, CommandID: "registration-snapshot-1", ConnectionEpoch: 7,
			Payload: mustJSON([]transport.RuntimeRegistration{{
				RegistrationID: "reg-1",
				Observation: transport.RegistrationObservation{
					TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
					Status: "online", Revision: 1, Capabilities: []string{"turn"},
				},
			}})},
		{Type: protocol.CommandOperationStart, CommandID: "cmd-standby-wake-1",
			ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
			AgentID: "agent-1", OperationID: "op-standby-wake-1", ConnectionEpoch: 7, Payload: payload,
			RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
			ExecutionContextKey: "context-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
		},
	}}
	library := &fakeLocalModels{
		standby:      map[string]bool{localRunModel: true},
		managedPiDir: wantPiDir,
	}
	var gotPiDir string
	// Resolver intentionally omits PI_CODING_AGENT_DIR to simulate admission
	// while all local models were unloaded and pi-home/models.json was empty.
	daemon, err := newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		OperationResolver: localModelOperationResolver{includeIdentity: true},
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{value: device},
		LocalModels:       library,
		Executor: provider.Executor{
			RuntimeHomeRoot: t.TempDir(),
			TempBase:        t.TempDir(),
			NewBackend: func(_ string, profile native.Profile) (native.Runtime, error) {
				gotPiDir = profile.Env["PI_CODING_AGENT_DIR"]
				return nil, errors.New("stop after capturing environment")
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon.daemonID = device.DaemonID
	if err := daemon.runConnection(context.Background(), device); !errors.Is(err, io.EOF) {
		t.Fatalf("runConnection error = %v, want EOF", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var done bool
		for _, ev := range stream.snapshotEvents() {
			if ev.Type == protocol.EventOperationFailed || ev.Type == protocol.EventOperationCompleted {
				done = true
			}
		}
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(library.ensured) != 1 || library.ensured[0] != localRunModel {
		t.Fatalf("EnsureLoaded calls = %v, want [%s]", library.ensured, localRunModel)
	}
	if gotPiDir != wantPiDir {
		t.Fatalf("PI_CODING_AGENT_DIR = %q, want %q", gotPiDir, wantPiDir)
	}
}

func TestPiStandbyWakeSurvivesAuthorityRevisionDriftAndNormalizesLegacySelector(t *testing.T) {
	device, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	wantPiDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := mustJSON(map[string]any{
		"kind": "run.start", "runtime": map[string]any{"type": "pi"},
		"input": map[string]any{"type": "text", "text": "hello"},
	})
	streamRelease := make(chan struct{})
	stream := &fakeStream{
		commands: []protocol.Command{
			{Type: "runner.welcome", ConnectionEpoch: 7, ServiceFeatures: []string{serviceFeatureLocalModelLoadingStatus}},
			{Type: protocol.CommandRegistrationSnapshot, CommandID: "registration-snapshot-1", ConnectionEpoch: 7,
				Payload: mustJSON([]transport.RuntimeRegistration{{
					RegistrationID: "reg-1",
					Observation: transport.RegistrationObservation{
						TenantID: "tenant-1", OwnerActorID: "owner-1", ProviderType: "pi",
						Status: "online", Revision: 1, Capabilities: []string{"turn"},
					},
				}})},
			{Type: protocol.CommandOperationStart, CommandID: "cmd-standby-drift-1",
				ProtocolVersion: "1.2", TenantID: "tenant-1", RunnerID: "computer-1", RegistrationID: "reg-1", AssignmentRevision: 1,
				AgentID: "agent-1", OperationID: "op-standby-drift-1", ConnectionEpoch: 7, Payload: payload,
				RunnerRevision: 1, Generation: 1, ExecutionLeaseID: "lease-1", WorkspaceGrantID: "grant-1", RuntimeType: "pi",
				ExecutionContextKey: "context-1", RuntimeInstanceID: "runtime-1", ContextViewRef: testContextViewRef,
			},
		},
		wait: streamRelease,
	}
	var d *Daemon
	library := &windowAwareLocalModels{
		fakeLocalModels: &fakeLocalModels{
			standby:      map[string]bool{localRunModel: true},
			managedPiDir: wantPiDir,
		},
		onEnsure: func() {
			// Simulate a concurrent registration/authority bump while waking a standby model.
			d.admissionMu.Lock()
			d.authorityRevision++
			d.admissionMu.Unlock()
		},
	}
	var gotPiDir, gotModel string
	d, err = newTestDaemon(t, Options{
		ComputerID:        "computer-1",
		OperationResolver: localModelOperationResolver{includeIdentity: true},
		ControlPlane:      fakeControlPlane{stream: stream},
		IdentityStore:     fakeStore{value: device},
		LocalModels:       library,
		Executor: provider.Executor{
			RuntimeHomeRoot: t.TempDir(),
			TempBase:        t.TempDir(),
			NewBackend: func(_ string, profile native.Profile) (native.Runtime, error) {
				gotPiDir = profile.Env["PI_CODING_AGENT_DIR"]
				return captureContextWindowBackend{onStart: func(spec native.RunSpec) {
					gotModel = spec.Model
				}}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.daemonID = device.DaemonID
	done := make(chan error, 1)
	go func() { done <- d.runConnection(context.Background(), device) }()
	awaitAcceptedOperationEvent(t, stream, "op-standby-drift-1", protocol.EventOperationCompleted)
	close(streamRelease)
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("runConnection error = %v, want EOF", err)
	}
	d.WaitForOperations()
	if gotPiDir != wantPiDir {
		t.Fatalf("PI_CODING_AGENT_DIR = %q, want %q", gotPiDir, wantPiDir)
	}
	wantNormalized := "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B-Q4_K_M"
	if gotModel != wantNormalized {
		t.Fatalf("RunSpec.Model = %q, want %q", gotModel, wantNormalized)
	}
}

func TestManagedPiDirForByokWorksWithoutLocalModelsKit(t *testing.T) {
	stateDir := t.TempDir()
	if err := localmodels.SaveByokCredentials(stateDir, localmodels.ByokCredentials{
		BaseURL:  "https://api.example.com",
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-test-byok",
		ModelID:  "vendor/model",
	}); err != nil {
		t.Fatal(err)
	}
	// Pure-BYOK install: Library has Tool == nil, while ModelSource owns stateDir.
	lib := localmodels.New(localmodels.Options{JobDirectory: t.TempDir()})
	defer lib.Close()
	ms := localmodels.NewModelSource(localmodels.ModelSourceOptions{
		Library:        lib,
		StateDirectory: stateDir,
		JobDirectory:   t.TempDir(),
	})
	defer ms.Close()

	d := &Daemon{
		localModels: lib,
		modelSource: ms,
	}
	gotDir, gotModel := d.managedPiDirForModel("pi", "localmodels-byok/vendor/model")
	wantDir := localmodels.ManagedPiDir(stateDir)
	if gotDir != wantDir || gotModel != "localmodels-byok/vendor/model" {
		t.Fatalf("managedPiDirForModel(byok) = (%q, %q), want (%q, %q)", gotDir, gotModel, wantDir, "localmodels-byok/vendor/model")
	}
	if otherDir, _ := d.managedPiDirForModel("pi", "anthropic/claude-sonnet-4"); otherDir != "" {
		t.Fatalf("external Pi subscription model unexpectedly received managed piDir = %q", otherDir)
	}
}

type fakeLocalModelPiSpecProvider struct {
	fakeLocalModels
	piDir string
	specs map[string]localmodels.DirectPiModelSpec
}

func (f *fakeLocalModelPiSpecProvider) ManagedPiDirFor(piModel string) string {
	if _, ok := f.specs[localmodels.NormalizeLocalPiModel(piModel)]; ok {
		return f.piDir
	}
	return ""
}

func (f *fakeLocalModelPiSpecProvider) PiSpecForModel(piModel string) (localmodels.DirectPiModelSpec, bool) {
	spec, ok := f.specs[localmodels.NormalizeLocalPiModel(piModel)]
	return spec, ok
}

func TestApplyLocalModelPiProfileResolvesQwen4ThinkingLevel(t *testing.T) {
	const (
		qwen4PiModel       = "localmodels-lib-qwen4-35b-a3b/Qwen4-35B-A3B"
		nonThinkingPiModel = "localmodels-lib-lfm2-5-24b-a2b/LFM2.5-24B-A2B"
		byokPiModel        = "localmodels-byok/remote-model"
	)
	d := &Daemon{
		localModels: &fakeLocalModelPiSpecProvider{
			piDir: "/tmp/managed-pi",
			specs: map[string]localmodels.DirectPiModelSpec{
				qwen4PiModel: {
					Provider:      "localmodels-lib-qwen4-35b-a3b",
					Model:         "Qwen4-35B-A3B",
					PiModel:       qwen4PiModel,
					Efforts:       []string{"low", "high", "xhigh"},
					DefaultEffort: "low",
				},
				nonThinkingPiModel: {
					Provider: "localmodels-lib-lfm2-5-24b-a2b",
					Model:    "LFM2.5-24B-A2B",
					PiModel:  nonThinkingPiModel,
				},
			},
		},
	}

	for requested, want := range map[string]string{
		"":       "low",
		"medium": "low",
		"none":   "low",
		"off":    "low",
		"low":    "low",
		"high":   "high",
		"xhigh":  "xhigh",
	} {
		spec := provider.OperationSpec{
			Provider:      "pi",
			Model:         qwen4PiModel,
			ThinkingLevel: requested,
		}
		d.applyLocalModelPiProfile(&spec)
		if spec.ThinkingLevel != want {
			t.Fatalf("applyLocalModelPiProfile(requested=%q) ThinkingLevel = %q, want %q", requested, spec.ThinkingLevel, want)
		}
		if spec.Environment["PI_CODING_AGENT_DIR"] != "/tmp/managed-pi" {
			t.Fatalf("PI_CODING_AGENT_DIR = %q, want /tmp/managed-pi", spec.Environment["PI_CODING_AGENT_DIR"])
		}
		if got := d.resolveLocalPiThinkingLevel("pi", qwen4PiModel, requested); got != want {
			t.Fatalf("resolveLocalPiThinkingLevel(%q) = %q, want %q", requested, got, want)
		}
	}

	// Non-thinking local models and BYOK models keep requested thinking level unchanged.
	if got := d.resolveLocalPiThinkingLevel("pi", nonThinkingPiModel, ""); got != "" {
		t.Fatalf("resolveLocalPiThinkingLevel(nonThinking, empty) = %q, want empty", got)
	}
	if got := d.resolveLocalPiThinkingLevel("pi", byokPiModel, "none"); got != "none" {
		t.Fatalf("resolveLocalPiThinkingLevel(byok, none) = %q, want none", got)
	}
}
