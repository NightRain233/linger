package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const testModel = "qwen3-4b:Q4_K_M"

// recorder collects what a Library publishes and how often it asked for
// the Runtime diagnostics again.
type recorder struct {
	mu             sync.Mutex
	snapshots      []wire.LocalModelsSnapshot
	at             []time.Time
	runtimeChanges int
}

func (r *recorder) publish(snapshot wire.LocalModelsSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshots = append(r.snapshots, snapshot)
	r.at = append(r.at, time.Now())
}

func (r *recorder) runtimeChanged() {
	r.mu.Lock()
	r.runtimeChanges++
	r.mu.Unlock()
}

func (r *recorder) last() wire.LocalModelsSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.snapshots) == 0 {
		return wire.LocalModelsSnapshot{}
	}
	return r.snapshots[len(r.snapshots)-1]
}

func (r *recorder) changes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runtimeChanges
}

// waitFor polls condition; the budget is a harness bound for loaded machines.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newLibrary(t *testing.T, fake *fakeTool, record *recorder, interval time.Duration) *Library {
	t.Helper()
	var tool *Tool
	if fake != nil {
		tool = &fake.tool
	}
	library := New(Options{
		Tool: tool, Environment: map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory: filepath.Join(t.TempDir(), "jobs"), Publish: record.publish, RuntimeChanged: record.runtimeChanged,
		ProgressInterval: interval,
	})
	t.Cleanup(library.Close)
	return library
}

func modelState(snapshot wire.LocalModelsSnapshot, id string) *wire.LocalModel {
	for index := range snapshot.Models {
		if snapshot.Models[index].ID == id {
			return &snapshot.Models[index]
		}
	}
	return nil
}

func soon() time.Time { return time.Now().Add(15 * time.Second) }

func TestRefreshMapsLibraryStatusToTheWireSnapshot(t *testing.T) {
	fake := newFakeTool(t)
	unfit := model("giant-405b:Q4_K_M", "absent")
	unfit["fit"], unfit["pool"] = "none", ""
	unfit["availability"] = map[string]any{"downloadable": false, "reason": map[string]any{"code": "MEMORY_INSUFFICIENT", "need_bytes": 200 << 30, "have_bytes": 24 << 30}}
	fake.write("status.json", status(model(testModel, "downloading"), unfit))
	record := &recorder{}
	snapshot := newLibrary(t, fake, record, time.Second).Refresh(context.Background())
	if !snapshot.Available || snapshot.ToolVersion != "0.9.0" || snapshot.ObservedAt != "2026-11-13T08:00:00Z" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if len(snapshot.Pools) != 2 || snapshot.Pools[0].Kind != "gpu" || snapshot.Pools[0].GpuIndex == nil || *snapshot.Pools[0].GpuIndex != 0 ||
		snapshot.Pools[1].Kind != "system" || snapshot.Pools[1].GpuIndex != nil || snapshot.Pools[1].Holders[0].Kind != "component" {
		t.Fatalf("pools = %+v", snapshot.Pools)
	}
	downloading := modelState(snapshot, testModel)
	if downloading == nil || downloading.State != "downloading" || downloading.Download.DoneBytes != 1<<30 || *downloading.Download.BytesPerSecond != 1<<20 {
		t.Fatalf("model = %+v", downloading)
	}
	if giant := modelState(snapshot, "giant-405b:Q4_K_M"); giant == nil || giant.Pool != "" || giant.Availability.Reason.Code != "MEMORY_INSUFFICIENT" {
		t.Fatalf("model that fits nowhere = %+v", giant)
	}
	encoded, _ := json.Marshal(snapshot)
	if strings.Contains(string(encoded), `"pool":""`) {
		t.Fatalf("a model without a pool sent an empty pool: %s", encoded)
	}
	if len(record.snapshots) != 1 {
		t.Fatalf("published %d snapshots", len(record.snapshots))
	}
	call := fake.calls()[0]
	if !strings.HasPrefix(call, "status --base-dir "+fake.tool.BaseDirectory+" --json|PYTHONPATH="+fake.tool.ModuleDirectory+"|cwd="+fake.tool.ModuleDirectory) {
		t.Fatalf("status call = %q", call)
	}
}

func TestRefreshDerivesModelsDirFallbackWhenToolOmitsIt(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	wantDir := filepath.Join(filepath.Clean(fake.tool.BaseDirectory), "models")

	// Before <base_dir>/models exists on disk, fallback reports models_dir_exists=false.
	snapshot := newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if snapshot.Host == nil || snapshot.Host.ModelsDir != wantDir ||
		snapshot.Host.ModelsDirExists == nil || *snapshot.Host.ModelsDirExists {
		t.Fatalf("missing dir fallback host = %+v, want models_dir=%q exists=false", snapshot.Host, wantDir)
	}

	// Once <base_dir>/models is created, fallback reports models_dir_exists=true.
	if err := os.MkdirAll(wantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot = newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if snapshot.Host == nil || snapshot.Host.ModelsDir != wantDir ||
		snapshot.Host.ModelsDirExists == nil || !*snapshot.Host.ModelsDirExists {
		t.Fatalf("existing dir fallback host = %+v, want models_dir=%q exists=true", snapshot.Host, wantDir)
	}

	// When the tool explicitly emits host.models_dir, Library preserves it untouched.
	explicit := status(model(testModel, "absent"))
	explicit["host"].(map[string]any)["models_dir"] = "/custom/models/root"
	explicit["host"].(map[string]any)["models_dir_exists"] = false
	fake.write("status.json", explicit)
	snapshot = newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if snapshot.Host == nil || snapshot.Host.ModelsDir != "/custom/models/root" ||
		snapshot.Host.ModelsDirExists == nil || *snapshot.Host.ModelsDirExists {
		t.Fatalf("explicit host = %+v, want /custom/models/root exists=false", snapshot.Host)
	}
}

func TestRefreshDerivesModelsDirFallbackPreservesSymlinkBaseDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	fake := newFakeTool(t)
	outer := t.TempDir()
	realBase := filepath.Join(outer, "private-var", "linger", "models")
	if err := os.MkdirAll(realBase, 0o700); err != nil {
		t.Fatal(err)
	}
	varAlias := filepath.Join(outer, "var-alias")
	if err := os.Symlink(filepath.Join(outer, "private-var"), varAlias); err != nil {
		t.Fatal(err)
	}
	symlinkBase := filepath.Join(varAlias, "linger", "models")
	fake.tool.BaseDirectory = symlinkBase
	fake.write("status.json", status(model(testModel, "absent")))

	wantDir := filepath.Join(symlinkBase, "models")
	snapshot := newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if snapshot.Host == nil || snapshot.Host.ModelsDir != wantDir ||
		snapshot.Host.ModelsDirExists == nil || *snapshot.Host.ModelsDirExists {
		t.Fatalf("symlink fallback (missing) host = %+v, want models_dir=%q exists=false", snapshot.Host, wantDir)
	}

	if err := os.MkdirAll(filepath.Join(realBase, "models"), 0o700); err != nil {
		t.Fatal(err)
	}
	snapshot = newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if snapshot.Host == nil || snapshot.Host.ModelsDir != wantDir ||
		snapshot.Host.ModelsDirExists == nil || !*snapshot.Host.ModelsDirExists {
		t.Fatalf("symlink fallback (present) host = %+v, want models_dir=%q exists=true", snapshot.Host, wantDir)
	}
}

func TestRefreshRejectsStatusOutsideTheContract(t *testing.T) {
	fake := newFakeTool(t)
	badSchema := status(model(testModel, "idle"))
	badSchema["schema"] = "localmodels.library-status/v99-warming"
	badHost := status(model(testModel, "idle"))
	badHost["host"] = map[string]any{"platform": "solaris-warming", "arch": "sparc64"}
	for _, doc := range []map[string]any{badSchema, badHost} {
		fake.write("status.json", doc)
		snapshot := newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
		if snapshot.Available || snapshot.Reason == nil || snapshot.Reason.Code != CodeToolFailed || strings.Contains(snapshot.Reason.Detail, "warming") {
			t.Fatalf("top-level invalid snapshot = %+v", snapshot)
		}
	}

	healthy := model("healthy-keep:Q4_K_M", "idle")
	broken := model(testModel, "warming")
	// An Agent stores pi_model whole, so one longer than the contract is not cut.
	long := model("other:Q4_K_M", "idle")
	long["pi_model"] = "localmodels-library/" + strings.Repeat("x", 200)
	badURL := model("bad-url:Q4_K_M", "absent")
	badURL["source_url"] = "http://huggingface.co/Qwen/Qwen3-4B"
	badPromptSpeed := model("bad-speed:Q4_K_M", "loaded")
	badPromptSpeed["prompt_tokens_per_second"] = -5.0
	for _, entry := range []map[string]any{broken, long, badURL, badPromptSpeed} {
		fake.write("status.json", status(healthy, entry))
		snapshot := newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
		if !snapshot.Available {
			t.Fatalf("expected healthy sibling to survive incompatible row, got %+v", snapshot)
		}
		if len(snapshot.Models) != 1 || snapshot.Models[0].ID != "healthy-keep:Q4_K_M" {
			t.Fatalf("expected only healthy sibling row to survive, got %+v", snapshot.Models)
		}
	}
}

func TestRefreshDegradesUnknownDisplayAndDiagnosticEnumsForwardCompatibly(t *testing.T) {
	fake := newFakeTool(t)
	future := model("future-model:Q4_K_M", "absent")
	future["family"] = "unknown_vendor"
	future["architecture"] = "ssm"
	future["capabilities"] = []string{"vision", "vision", "audio"}
	future["availability"] = map[string]any{
		"downloadable": false,
		"reason":       map[string]any{"code": "FUTURE_REASON", "need_bytes": 100},
	}
	failed := model("future-fail:Q4_K_M", "failed")
	failed["error"] = map[string]any{"code": "FUTURE_ERROR", "detail": "new failure"}
	idle := model("future-note:Q4_K_M", "idle")
	idle["note"] = map[string]any{"code": "FUTURE_NOTE"}
	doc := status(future, failed, idle)
	doc["debug"] = map[string]any{"mode": "tiny", "source": "user_config", "config_path": "/tmp/debug.json"}
	fake.write("status.json", doc)

	snapshot := newLibrary(t, fake, &recorder{}, time.Second).Refresh(context.Background())
	if !snapshot.Available {
		t.Fatalf("snapshot should degrade forward-compatibly, got %+v", snapshot)
	}
	if snapshot.Debug == nil || snapshot.Debug.Mode != "tiny" || snapshot.Debug.Source != "user_config" || snapshot.Debug.ConfigPath != "/tmp/debug.json" {
		t.Fatalf("debug = %+v", snapshot.Debug)
	}
	gotFuture := modelState(snapshot, "future-model:Q4_K_M")
	if gotFuture == nil || gotFuture.Family != "other" || gotFuture.Architecture != "" ||
		!slices.Equal(gotFuture.Capabilities, []string{"vision"}) ||
		gotFuture.Availability.Reason == nil || gotFuture.Availability.Reason.Code != "UNAVAILABLE" {
		t.Fatalf("future model = %+v", gotFuture)
	}
	gotFailed := modelState(snapshot, "future-fail:Q4_K_M")
	if gotFailed == nil || gotFailed.Error == nil || gotFailed.Error.Code != "UNKNOWN_ERROR" {
		t.Fatalf("failed model = %+v", gotFailed)
	}
	gotIdle := modelState(snapshot, "future-note:Q4_K_M")
	if gotIdle == nil || gotIdle.Note != nil {
		t.Fatalf("idle model = %+v", gotIdle)
	}
}

func TestFailedStatusReportsToolFailedWithoutLocalDetail(t *testing.T) {
	fake := newFakeTool(t)
	if err := os.WriteFile(filepath.Join(fake.state, "status-exit"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	library := newLibrary(t, fake, &recorder{}, time.Second)
	snapshot := library.Refresh(context.Background())
	if snapshot.Available || snapshot.Reason.Code != CodeToolFailed || strings.Contains(snapshot.Reason.Detail, "/private/path") {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	refusal, _ := library.Act(context.Background(), Action{Name: ActionRefresh}, soon())
	if refusal == nil || refusal.Code != CodeToolFailed {
		t.Fatalf("refresh refusal = %+v", refusal)
	}
}

func TestComputerWithoutTheToolReportsToolNotInstalled(t *testing.T) {
	missing := newFakeTool(t)
	missing.tool.Python = filepath.Join(t.TempDir(), "python3")
	for name, fake := range map[string]*fakeTool{"no config": nil, "missing interpreter": missing} {
		t.Run(name, func(t *testing.T) {
			record := &recorder{}
			library := newLibrary(t, fake, record, time.Second)
			snapshot := library.Refresh(context.Background())
			if snapshot.Available || snapshot.Reason == nil || snapshot.Reason.Code != CodeToolNotInstalled ||
				snapshot.Pools == nil || snapshot.Models == nil {
				t.Fatalf("snapshot = %+v", snapshot)
			}
			for _, action := range []Action{{Name: ActionDownload, Model: testModel}, {Name: ActionRefresh}} {
				if refusal, _ := library.Act(context.Background(), action, soon()); refusal == nil || refusal.Code != CodeToolNotInstalled {
					t.Fatalf("%s refusal = %+v", action.Name, refusal)
				}
			}
		})
	}
}

func TestDownloadIsAcceptedAtItsFirstProgressAndThrottlesProgress(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	lines := []fakeLine{{Line: progressLine(testModel, "download", 0, 3000)}}
	for done := 100; done <= 3000; done += 100 {
		line := fakeLine{Line: progressLine(testModel, "download", done, 3000), DelayMS: 20}
		if done == 100 {
			line.WaitFile = "release-download"
		}
		lines = append(lines, line)
	}
	lines = append(lines, fakeLine{Line: progressLine(testModel, "verify", 3000, 3000)}, fakeLine{Line: resultLine(testModel), DelayMS: 50})
	loaded := status(model(testModel, "loaded"))
	encodedLoaded, _ := json.Marshal(loaded)
	fake.script("download", fakeScript{Lines: lines, StatusAfter: encodedLoaded})
	record := &recorder{}
	interval := 200 * time.Millisecond
	library := newLibrary(t, fake, record, interval)
	library.Refresh(context.Background())

	// Hold the second progress line behind a gate so acceptance proves Act
	// returned on the first event rather than waiting for the download to end.
	gatePath := filepath.Join(fake.state, "release-download")
	if err := os.WriteFile(gatePath, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(gatePath) })

	if refusal, answered := library.Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon()); refusal != nil || !answered {
		t.Fatalf("download refused=%+v answered=%v", refusal, answered)
	}
	library.mu.Lock()
	_, running := library.jobs[testModel]
	library.mu.Unlock()
	if !running {
		t.Fatal("download job was not active when Act returned")
	}
	if model := modelState(record.last(), testModel); model != nil && model.State == "loaded" {
		t.Fatalf("download already reached loaded before the remaining lines were released: %+v", model)
	}

	releasedAt := time.Now()
	if err := os.Remove(gatePath); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the loaded snapshot", func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		last := record.snapshots[len(record.snapshots)-1]
		model := modelState(last, testModel)
		return model != nil && model.State == "loaded"
	})
	downloadElapsed := time.Since(releasedAt)
	record.mu.Lock()
	defer record.mu.Unlock()
	var progressTimes []time.Time
	for index, snapshot := range record.snapshots {
		if model := modelState(snapshot, testModel); model != nil && model.State == "downloading" {
			progressTimes = append(progressTimes, record.at[index])
		}
	}
	// 31 download lines publish at most once per progress interval; bound the
	// count by elapsed wall time so coarser OS timers (such as Windows) do not
	// cause false failures while staying well below the unthrottled line count.
	maxSnapshots := min(int(downloadElapsed/interval)+3, 15)
	if len(progressTimes) < 2 || len(progressTimes) > maxSnapshots {
		t.Fatalf("published %d progress snapshots over %s (want 2..%d)", len(progressTimes), downloadElapsed, maxSnapshots)
	}
	for index := 1; index < len(progressTimes); index++ {
		if gap := progressTimes[index].Sub(progressTimes[index-1]); gap < interval-20*time.Millisecond {
			t.Fatalf("progress snapshots %s apart, interval %s", gap, interval)
		}
	}
	final := modelState(record.snapshots[len(record.snapshots)-1], testModel)
	if final.Endpoint == nil || final.Endpoint.BaseURL != "http://127.0.0.1:18100/v1" || final.PiModel != testPiModel {
		t.Fatalf("loaded model = %+v, endpoint %+v", final, final.Endpoint)
	}
}

func TestLoadRefusalBeforeWorkStartsIsTheAnswer(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "idle")))
	fake.script("load", fakeScript{
		Lines: []fakeLine{{Line: errorLine(testModel, "LOAD_NO_ROOM", `,"pool":"gpu:0","need_bytes":4294967296,"free_bytes":1073741824`)}},
		Exit:  2,
	})
	record := &recorder{}
	library := newLibrary(t, fake, record, time.Second)
	library.Refresh(context.Background())
	refusal, _ := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel, UnloadFirst: []string{"gemma3-4b:Q4_K_M"}}, soon())
	if refusal == nil || refusal.Code != "LOAD_NO_ROOM" || refusal.Pool != "gpu:0" ||
		refusal.NeedBytes == nil || *refusal.NeedBytes != 4<<30 || refusal.FreeBytes == nil || *refusal.FreeBytes != 1<<30 {
		t.Fatalf("refusal = %+v", refusal)
	}
	waitFor(t, "the load call", func() bool { return len(fake.calls()) == 2 })
	if call := fake.calls()[1]; !strings.HasPrefix(call, "load "+testModel+" --unload gemma3-4b:Q4_K_M --base-dir ") {
		t.Fatalf("load call = %q", call)
	}
	time.Sleep(100 * time.Millisecond)
	if len(record.snapshots) != 1 || record.changes() != 0 {
		t.Fatalf("a refused load published %d snapshots and %d runtime changes", len(record.snapshots), record.changes())
	}
}

func TestDownloadRefusalCarriesWhatTheDiskHas(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	fake.script("download", fakeScript{
		Lines: []fakeLine{{Line: errorLine(testModel, "DISK_INSUFFICIENT", `,"need_bytes":10,"have_bytes":4`)}}, Exit: 2,
	})
	refusal, _ := newLibrary(t, fake, &recorder{}, time.Second).Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon())
	if refusal == nil || refusal.Code != "DISK_INSUFFICIENT" || *refusal.NeedBytes != 10 || *refusal.FreeBytes != 4 {
		t.Fatalf("refusal = %+v", refusal)
	}
}

func TestUnloadAndRemoveAnswerWhenTheToolFinishes(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "loaded")))
	idle, _ := json.Marshal(status(model(testModel, "idle")))
	fake.script("unload", fakeScript{Lines: []fakeLine{{Line: resultLine(testModel)}}, StatusAfter: idle})
	fake.script("remove", fakeScript{Lines: []fakeLine{{Line: errorLine(testModel, "INVALID_STATE", "")}}, Exit: 2})
	record := &recorder{}
	library := newLibrary(t, fake, record, time.Second)
	library.Refresh(context.Background())

	if refusal, _ := library.Act(context.Background(), Action{Name: ActionUnload, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("unload refused: %+v", refusal)
	}
	// The refreshed idle snapshot must already be committed when Act returns so
	// callers refetching immediately never observe the stale loaded state.
	if state := modelState(record.last(), testModel); state == nil || state.State != "idle" || state.Endpoint != nil {
		t.Fatalf("model state immediately after unload = %+v, want idle without endpoint", state)
	}
	waitFor(t, "a diagnostics re-run", func() bool {
		return record.changes() > 0
	})
	refusal, _ := library.Act(context.Background(), Action{Name: ActionRemove, Model: testModel}, soon())
	if refusal == nil || refusal.Code != "INVALID_STATE" || refusal.Detail != "refused by the fake" {
		t.Fatalf("remove refusal = %+v", refusal)
	}
}

func TestCancelStopsARunningDownload(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	lines := []fakeLine{{Line: progressLine(testModel, "download", 0, 100)}}
	for range 200 {
		lines = append(lines, fakeLine{Line: progressLine(testModel, "download", 1, 100), DelayMS: 50, CancelAware: true})
	}
	fake.script("download", fakeScript{Lines: lines})
	fake.script("cancel", fakeScript{Lines: []fakeLine{{Line: resultLine(testModel)}}, MarkCancelled: true})
	record := &recorder{}
	library := newLibrary(t, fake, record, 50*time.Millisecond)
	library.Refresh(context.Background())
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("download refused: %+v", refusal)
	}
	waitFor(t, "a downloading snapshot", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "downloading"
	})
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionCancel, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("cancel refused: %+v", refusal)
	}
	waitFor(t, "the cancelled download to end", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		if len(library.jobs) != 0 || library.current == nil {
			return false
		}
		model := modelState(*library.current, testModel)
		return model != nil && model.State == "absent"
	})
	if !slices.ContainsFunc(fake.calls(), func(call string) bool { return strings.HasPrefix(call, "cancel "+testModel+" --base-dir ") }) {
		t.Fatalf("calls = %q", fake.calls())
	}
}

func TestJobThatExitsWithoutEventsIsRefusedAndOneThatCrashesIsReread(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	fake.script("download", fakeScript{Exit: 1})
	record := &recorder{}
	library := newLibrary(t, fake, record, time.Second)
	library.Refresh(context.Background())
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon()); refusal == nil || refusal.Code != CodeToolFailed {
		t.Fatalf("silent exit answer = %+v", refusal)
	}

	failed := model(testModel, "failed")
	failed["error"] = map[string]any{"code": "DOWNLOAD_FAILED", "detail": "stale job"}
	encodedFailed, _ := json.Marshal(status(failed))
	fake.script("download", fakeScript{Lines: []fakeLine{{Line: progressLine(testModel, "download", 0, 100)}}, Exit: 1, StatusAfter: encodedFailed})
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("download refused: %+v", refusal)
	}
	waitFor(t, "the failed state from status", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "failed" && model.Error != nil && model.Error.Code == "DOWNLOAD_FAILED"
	})
}

func TestAnswerAfterTheDeadlineIsNotAGuessAndShowsInASnapshot(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		action Action
		script fakeScript
	}{
		{"load refused late", Action{Name: ActionLoad, Model: testModel},
			fakeScript{Lines: []fakeLine{{Line: errorLine(testModel, "LOAD_NO_ROOM", ""), WaitFile: "release-refusal"}}, Exit: 2}},
		{"unload refused late", Action{Name: ActionUnload, Model: testModel},
			fakeScript{Lines: []fakeLine{{Line: errorLine(testModel, "INVALID_STATE", ""), WaitFile: "release-refusal"}}, Exit: 2}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fake := newFakeTool(t)
			fake.write("status.json", status(model(testModel, "idle")))
			fake.script(scenario.action.Name, scenario.script)
			record := &recorder{}
			library := newLibrary(t, fake, record, 20*time.Millisecond)
			library.Refresh(context.Background())
			gate := filepath.Join(fake.state, "release-refusal")
			if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(gate) })
			started := time.Now()
			refusal, answered := library.Act(context.Background(), scenario.action, started.Add(50*time.Millisecond))
			if answered || refusal != nil {
				t.Fatalf("the deadline passed before the tool decided, yet the answer is %+v (answered %v)", refusal, answered)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Fatalf("the answer waited %s past the deadline", elapsed)
			}
			record.mu.Lock()
			publishedWhileBlocked := len(record.snapshots)
			record.mu.Unlock()
			if publishedWhileBlocked != 1 {
				t.Fatalf("published %d snapshots before the tool decided, want 1", publishedWhileBlocked)
			}
			if err := os.Remove(gate); err != nil {
				t.Fatal(err)
			}
			// The late refusal changes nothing, and a fresh snapshot shows it.
			waitFor(t, "the snapshot after the late refusal", func() bool {
				record.mu.Lock()
				defer record.mu.Unlock()
				return len(record.snapshots) == 2
			})
			if got := modelState(record.last(), testModel); got == nil || got.State != "idle" {
				t.Fatalf("model = %+v", got)
			}
		})
	}
}

func TestCloseWaitsCleanlyAfterStartJobDeadlineTimeout(t *testing.T) {
	t.Run("while gated job is running", func(t *testing.T) {
		fake := newFakeTool(t)
		fake.write("status.json", status(model(testModel, "idle")))
		fake.script("load", fakeScript{
			Lines: []fakeLine{{Line: errorLine(testModel, "LOAD_NO_ROOM", ""), WaitFile: "release-load"}},
			Exit:  2,
		})
		record := &recorder{}
		// Keep JobDirectory under fake's temp root so fake's job-exit cleanup
		// runs before TempDir removes the job output file on Windows.
		library := New(Options{
			Tool:             &fake.tool,
			Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PATH": os.Getenv("PATH")},
			JobDirectory:     filepath.Join(filepath.Dir(fake.state), "jobs"),
			Publish:          record.publish,
			RuntimeChanged:   record.runtimeChanged,
			ProgressInterval: 20 * time.Millisecond,
		})
		t.Cleanup(library.Close)
		library.Refresh(context.Background())
		gate := filepath.Join(fake.state, "release-load")
		if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(gate) })

		refusal, answered := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel}, time.Now().Add(50*time.Millisecond))
		if answered || refusal != nil {
			t.Fatalf("Act returned refusal=%+v answered=%t, want unconfirmed timeout", refusal, answered)
		}
		waitFor(t, "the fake load job to start", func() bool {
			entries, err := os.ReadDir(filepath.Join(fake.state, "jobs"))
			return err == nil && len(entries) > 0
		})
		closed := make(chan struct{})
		go func() {
			library.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("Close stalled while a timed-out startJob child was still gated")
		}
		record.mu.Lock()
		publishedAtClose := len(record.snapshots)
		record.mu.Unlock()
		if err := os.Remove(gate); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the fake load job to exit", func() bool {
			entries, err := os.ReadDir(filepath.Join(fake.state, "jobs"))
			return err != nil || len(entries) == 0
		})
		record.mu.Lock()
		publishedAfterExit := len(record.snapshots)
		record.mu.Unlock()
		if publishedAfterExit != publishedAtClose {
			t.Fatalf("published %d snapshots after Close, want 0", publishedAfterExit-publishedAtClose)
		}
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel}, soon()); !answered || refusal == nil || refusal.Code != CodeToolFailed {
			t.Fatalf("Act after Close returned refusal=%+v answered=%t, want closed refusal", refusal, answered)
		}
	})

	t.Run("racing immediate deadline and Close during launch", func(t *testing.T) {
		root := t.TempDir()
		nonExec := filepath.Join(root, "not-a-binary")
		if err := os.WriteFile(nonExec, []byte("not executable"), 0o600); err != nil {
			t.Fatal(err)
		}
		tool := Tool{
			Python:          nonExec,
			ModuleDirectory: root,
			StateDirectory:  root,
			BaseDirectory:   root,
		}
		jobDir := filepath.Join(root, "jobs")
		for range 20 {
			record := &recorder{}
			library := New(Options{
				Tool:             &tool,
				JobDirectory:     jobDir,
				Publish:          record.publish,
				RuntimeChanged:   record.runtimeChanged,
				ProgressInterval: 20 * time.Millisecond,
			})
			// Seed an initial snapshot so Act goes straight into startJob
			// without spawning a status subprocess before racing Close.
			library.current = &wire.LocalModelsSnapshot{
				Available: true,
				Models:    []wire.LocalModel{{ID: testModel, State: "idle"}},
			}

			_, _ = library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel}, time.Now().Add(-time.Millisecond))
			library.Close()
			if entries, err := os.ReadDir(jobDir); err == nil && len(entries) != 0 {
				t.Fatalf("job directory still contains %d file(s) after Close", len(entries))
			}
		}
	})
}

func TestFollowingAJobSurvivesAFailedStatusRead(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "downloading")))
	record := &recorder{}
	library := newLibrary(t, fake, record, 20*time.Millisecond)
	library.Refresh(context.Background())
	failStatus(t, fake, true)
	waitFor(t, "the failed read", func() bool { return !record.last().Available })
	// The tool recovers and the job it was following has finished meanwhile.
	failStatus(t, fake, false)
	fake.write("status.json", status(model(testModel, "loaded")))
	waitFor(t, "the read after recovery", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "loaded"
	})
	waitFor(t, "the Pi diagnostics for the new model", func() bool { return record.changes() == 1 })
}

func TestAFailedFirstReadIsRetried(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "idle")))
	failStatus(t, fake, true)
	record := &recorder{}
	library := newLibrary(t, fake, record, 20*time.Millisecond)
	if library.Refresh(context.Background()).Available {
		t.Fatal("the failing read reported a library")
	}
	failStatus(t, fake, false)
	waitFor(t, "a retried read", func() bool { return record.last().Available })
	calls := len(fake.calls())
	time.Sleep(200 * time.Millisecond)
	if len(fake.calls()) != calls {
		t.Fatal("reads continued after a library with nothing to follow")
	}
}

// failStatus makes `library status` exit 1 until it is called with false.
func failStatus(t *testing.T, fake *fakeTool, fail bool) {
	t.Helper()
	path := filepath.Join(fake.state, "status-exit")
	if !fail {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestALoadingSnapshotShowsWhatTheLoadReservedAndFreed(t *testing.T) {
	fake := newFakeTool(t)
	other := model("gemma3-4b:Q4_K_M", "loaded")
	fake.write("status.json", status(model(testModel, "idle"), other))
	lines := []fakeLine{{Line: progressLine(testModel, "load", 0, 3), DelayMS: 100}}
	for range 200 {
		lines = append(lines, fakeLine{Line: progressLine(testModel, "load", 1, 3), DelayMS: 50, CancelAware: true})
	}
	fake.script("load", fakeScript{Lines: lines})
	record := &recorder{}
	library := newLibrary(t, fake, record, 20*time.Millisecond)
	library.Refresh(context.Background())
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(fake.state, "cancelled"), nil, 0o600)
		waitFor(t, "the job to end", func() bool { library.mu.Lock(); defer library.mu.Unlock(); return len(library.jobs) == 0 })
	})
	// What localmodels records before its first load line: the model it
	// unloads first is idle and the load's memory is reserved.
	reserved := status(model(testModel, "loading"), model("gemma3-4b:Q4_K_M", "idle"))
	pool := reserved["pools"].([]any)[0].(map[string]any)
	pool["used_bytes"] = 4 << 30
	pool["holders"] = []any{map[string]any{"kind": "model", "id": testModel, "name": "Qwen3 4B", "bytes": 4 << 30}}
	fake.write("status.json", reserved)
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel, UnloadFirst: []string{"gemma3-4b:Q4_K_M"}}, soon()); refusal != nil {
		t.Fatal(refusal)
	}
	waitFor(t, "the loading snapshot", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "loading"
	})
	record.mu.Lock()
	defer record.mu.Unlock()
	for _, snapshot := range record.snapshots {
		model := modelState(snapshot, testModel)
		if model == nil || model.State != "loading" {
			continue
		}
		if snapshot.Pools[0].UsedBytes != 4<<30 || len(snapshot.Pools[0].Holders) != 1 {
			t.Fatalf("a loading snapshot shows the pool before its reservation: %+v", snapshot.Pools[0])
		}
		if freed := modelState(snapshot, "gemma3-4b:Q4_K_M"); freed == nil || freed.State != "idle" || freed.Endpoint != nil {
			t.Fatalf("the model unloaded first still shows %+v", freed)
		}
	}
}

func TestAFailedPhaseReadIsRetriedWithinThePhase(t *testing.T) {
	fake := newFakeTool(t)
	other := "gemma3-4b:Q4_K_M"
	fake.write("status.json", status(model(testModel, "idle"), model(other, "loaded")))
	lines := []fakeLine{{Line: progressLine(testModel, "load", 0, 3)}}
	for range 2000 {
		lines = append(lines, fakeLine{Line: progressLine(testModel, "load", 1, 3), DelayMS: 50, CancelAware: true})
	}
	fake.script("load", fakeScript{Lines: lines})
	record := &recorder{}
	library := newLibrary(t, fake, record, 20*time.Millisecond)
	library.Refresh(context.Background())
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(fake.state, "cancelled"), nil, 0o600)
		waitFor(t, "the job to end", func() bool { library.mu.Lock(); defer library.mu.Unlock(); return len(library.jobs) == 0 })
	})
	// The read at the start of the load phase fails.
	failStatus(t, fake, true)
	if refusal, answered := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel, UnloadFirst: []string{other}}, soon()); refusal != nil || !answered {
		t.Fatalf("refusal = %+v, answered = %v", refusal, answered)
	}
	waitFor(t, "the loading snapshot", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "loading"
	})
	// The tool recovers while the job stays in the same phase: what the load
	// reserved and freed must still reach the page.
	reserved := status(model(testModel, "loading"), model(other, "idle"))
	pool := reserved["pools"].([]any)[0].(map[string]any)
	pool["used_bytes"] = 4 << 30
	pool["holders"] = []any{map[string]any{"kind": "model", "id": testModel, "name": "Qwen3 4B", "bytes": 4 << 30}}
	fake.write("status.json", reserved)
	failStatus(t, fake, false)
	waitFor(t, "the reread after the failed phase read", func() bool {
		last := record.last()
		if !last.Available || len(last.Pools) == 0 {
			return false
		}
		freed := modelState(last, other)
		return last.Pools[0].UsedBytes == 4<<30 && freed != nil && freed.State == "idle" && freed.Endpoint == nil
	})
}

func TestRestartedLibraryFollowsAJobFromStatus(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "downloading")))
	record := &recorder{}
	library := newLibrary(t, fake, record, 50*time.Millisecond)
	library.Refresh(context.Background())
	waitFor(t, "a status poll", func() bool { return len(fake.calls()) >= 3 })
	fake.write("status.json", status(model(testModel, "idle")))
	waitFor(t, "the finished job", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "idle"
	})
	time.Sleep(200 * time.Millisecond)
	calls := len(fake.calls())
	time.Sleep(200 * time.Millisecond)
	if len(fake.calls()) != calls {
		t.Fatal("polling continued after the job ended")
	}
}

func TestPiModelPassesThroughAndTheEndpointKeepsOnlyItsURL(t *testing.T) {
	fake := newFakeTool(t)
	idle := model(testModel, "idle")
	// An endpoint outside the loaded state is not the contract's.
	idle["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18100/v1"}
	fake.write("status.json", status(idle))
	record := &recorder{}
	library := newLibrary(t, fake, record, time.Second)
	if got := modelState(library.Refresh(context.Background()), testModel); got.PiModel != testPiModel || got.Endpoint != nil {
		t.Fatalf("idle model = %+v", got)
	}
	fake.write("status.json", status(model(testModel, "loaded")))
	loaded := library.Refresh(context.Background())
	got := modelState(loaded, testModel)
	if got.PiModel != testPiModel || got.Endpoint == nil || got.Endpoint.BaseURL != "http://127.0.0.1:18100/v1" {
		t.Fatalf("loaded model = %+v", got)
	}
	// The gateway's own model id is not an Agent's runtime_model.
	if encoded, _ := json.Marshal(loaded); strings.Contains(string(encoded), "gateway_model") {
		t.Fatalf("snapshot carries the gateway's model id: %s", encoded)
	}
}

func TestChangeOfTheLoadedModelsAsksForRuntimeDiagnostics(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "idle")))
	record := &recorder{}
	library := newLibrary(t, fake, record, time.Second)
	library.Refresh(context.Background())
	if record.changes() != 0 {
		t.Fatalf("the first read asked for %d diagnostics", record.changes())
	}
	fake.write("status.json", status(model(testModel, "loaded")))
	library.Refresh(context.Background())
	library.Refresh(context.Background())
	if record.changes() != 1 {
		t.Fatalf("a load asked for %d diagnostics, want 1", record.changes())
	}
	fake.write("status.json", status(model(testModel, "idle")))
	library.Refresh(context.Background())
	if record.changes() != 2 {
		t.Fatalf("an unload asked for %d diagnostics in all, want 2", record.changes())
	}
}

func TestRefreshMapsRichModelCardMetadataAndKeepsItAcrossProgress(t *testing.T) {
	fake := newFakeTool(t)
	rich := model(testModel, "absent")
	rich["family"] = "qwen"
	rich["publisher"] = "  Alibaba Cloud  "
	rich["architecture"] = "moe"
	rich["parameters"] = "30B"
	rich["active_parameters"] = "3B"
	rich["capabilities"] = []string{"tool_use", "reasoning", "coding"}
	rich["license"] = "Apache-2.0"
	rich["source_url"] = "https://huggingface.co/Qwen/Qwen3-Coder-30B-A3B-Instruct"
	rich["prompt_tokens_per_second"] = 612.5
	fake.write("status.json", status(rich))
	library := newLibrary(t, fake, &recorder{}, time.Second)
	snapshot := library.Refresh(context.Background())
	got := modelState(snapshot, testModel)
	if got == nil || got.Family != "qwen" || got.Publisher != "Alibaba Cloud" || got.Architecture != "moe" ||
		got.Parameters != "30B" || got.ActiveParameters != "3B" ||
		!slices.Equal(got.Capabilities, []string{"tool_use", "reasoning", "coding"}) ||
		got.License != "Apache-2.0" ||
		got.SourceURL != "https://huggingface.co/Qwen/Qwen3-Coder-30B-A3B-Instruct" ||
		got.PromptTokensPerSecond == nil || *got.PromptTokensPerSecond != 612.5 {
		t.Fatalf("rich model = %+v", got)
	}
	if !applyProgress(&snapshot, libraryEvent{Event: "progress", Model: json.RawMessage(`"` + testModel + `"`), Phase: "download", Done: 512, Total: 1024, BytesPerSecond: 1024}) {
		t.Fatal("applyProgress did not update downloading model")
	}
	after := modelState(snapshot, testModel)
	if after.Family != "qwen" || after.Publisher != "Alibaba Cloud" || !slices.Equal(after.Capabilities, []string{"tool_use", "reasoning", "coding"}) {
		t.Fatalf("progress dropped model card fields: %+v", after)
	}
}

// localmodels names why a load could not register with its gateway only on
// the job's error line; the snapshot's failed row carries it until another
// job for that model ends.
func TestAFailedLoadKeepsTheGatewayCauseOnItsRow(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "idle")))
	failed := model(testModel, "failed")
	failed["error"] = map[string]any{"code": "GATEWAY_REGISTRATION_FAILED", "detail": "gateway-home is not private"}
	encodedFailed, _ := json.Marshal(status(failed))
	const home = `C:\Users\ana\AppData\Local\localmodels\tools\gateway-home`
	causeLine := errorLine(testModel, "GATEWAY_REGISTRATION_FAILED", `,"cause":"GATEWAY_HOME_NOT_PRIVATE","path":"C:\\Users\\ana\\AppData\\Local\\localmodels\\tools\\gateway-home"`)
	fake.script("load", fakeScript{
		Lines: []fakeLine{{Line: progressLine(testModel, "load", 0, 2)}, {Line: causeLine, DelayMS: 20}},
		Exit:  1, StatusAfter: encodedFailed,
	})
	record := &recorder{}
	library := newLibrary(t, fake, record, 10*time.Millisecond)
	library.Refresh(context.Background())

	if refusal, _ := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("load refused: %+v", refusal)
	}
	waitFor(t, "the failed row with its cause", func() bool {
		model := modelState(record.last(), testModel)
		return model != nil && model.State == "failed" && model.Error != nil && model.Error.Cause == "GATEWAY_HOME_NOT_PRIVATE" && model.Error.Path == home
	})
	if again := modelState(library.Refresh(context.Background()), testModel); again == nil || again.Error == nil || again.Error.Cause != "GATEWAY_HOME_NOT_PRIVATE" {
		t.Fatalf("a later read dropped the cause: %+v", again)
	}

	// A retry that fails for another reason carries no stale cause.
	fake.script("load", fakeScript{
		Lines: []fakeLine{{Line: progressLine(testModel, "load", 0, 2)}, {Line: errorLine(testModel, "GATEWAY_REGISTRATION_FAILED", ""), DelayMS: 20}},
		Exit:  1, StatusAfter: encodedFailed,
	})
	if refusal, _ := library.Act(context.Background(), Action{Name: ActionLoad, Model: testModel}, soon()); refusal != nil {
		t.Fatalf("retry refused: %+v", refusal)
	}
	waitFor(t, "the cause to clear", func() bool {
		model := modelState(library.Refresh(context.Background()), testModel)
		return model != nil && model.Error != nil && model.Error.Cause == "" && model.Error.Path == ""
	})
}

func TestDownloadPublishesDownloadingBeforeSlowPhaseStatusReturns(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "absent")))
	lines := []fakeLine{
		{Line: progressLine(testModel, "download", 0, 1000)},
		{Line: progressLine(testModel, "download", 500, 1000), WaitFile: "download-hold"},
		{Line: resultLine(testModel)},
	}
	loaded, _ := json.Marshal(status(model(testModel, "loaded")))
	fake.script("download", fakeScript{Lines: lines, StatusAfter: loaded})
	record := &recorder{}
	library := newLibrary(t, fake, record, 50*time.Millisecond)
	library.Refresh(context.Background())

	statusGate := filepath.Join(fake.state, "status-wait")
	downloadGate := filepath.Join(fake.state, "download-hold")
	if err := os.WriteFile(statusGate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(downloadGate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(statusGate)
		_ = os.Remove(downloadGate)
	})

	if refusal, answered := library.Act(context.Background(), Action{Name: ActionDownload, Model: testModel}, soon()); refusal != nil || !answered {
		t.Fatalf("download refusal = %+v, answered = %v", refusal, answered)
	}
	waitFor(t, "status read to enter gate", func() bool {
		_, err := os.Stat(filepath.Join(fake.state, "status-entered"))
		return err == nil
	})
	// While library status is still blocked, the downloading state is already published.
	waitFor(t, "immediate downloading snapshot", func() bool {
		got := modelState(record.last(), testModel)
		return got != nil && got.State == "downloading" && got.Download != nil && got.Download.TotalBytes == 1000
	})

	_ = os.Remove(statusGate)
	_ = os.Remove(downloadGate)
	waitFor(t, "the loaded snapshot", func() bool {
		got := modelState(record.last(), testModel)
		return got != nil && got.State == "loaded"
	})
}

func TestLibraryRefreshSyncsDirectLocalPiProfile(t *testing.T) {
	fake := newFakeTool(t)
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("local-secret-$key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded := model(testModel, "loaded")
	loaded["pi_model"] = "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B"
	loaded["pi_spec"] = map[string]any{
		"provider":       "localmodels-lib-qwen3-4b-q4-k-m",
		"model":          "Qwen3-4B",
		"pi_model":       "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B",
		"name":           "Qwen3 4B",
		"api":            "openai-completions",
		"base_url":       "http://127.0.0.1:18100/v1",
		"context_tokens": 32768,
		"vision":         true,
		"efforts":        []string{"low", "high"},
		"default_effort": "low",
		"api_key_file":   keyFile,
	}
	fake.write("status.json", status(loaded))

	library := newLibrary(t, fake, &recorder{}, time.Second)
	snap := library.Refresh(t.Context())
	if !snap.Available {
		t.Fatalf("expected available snapshot, got %+v", snap)
	}
	modelsPath := filepath.Join(ManagedPiDir(fake.state), "models.json")
	raw, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("expected synced local Pi models.json: %v", err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode models.json: %v", err)
	}
	entry, ok := doc.Providers["localmodels-lib-qwen3-4b-q4-k-m"]
	if !ok {
		t.Fatalf("missing provider in models.json: %+v", doc.Providers)
	}
	if entry.BaseURL != "http://127.0.0.1:18100/v1" || entry.API != "openai-completions" {
		t.Fatalf("unexpected provider entry: %+v", entry)
	}
	if _, hasConn := entry.Headers["Connection"]; hasConn {
		t.Fatalf("expected Connection header omitted for HTTP/1.1 keep-alive, got %+v", entry.Headers)
	}
	if entry.APIKey != "local-secret-$$key" {
		t.Fatalf("APIKey = %q, want escaped local-secret-$$key", entry.APIKey)
	}
	if len(entry.Models) != 1 || entry.Models[0].ID != "Qwen3-4B" || !slices.Equal(entry.Models[0].Input, []string{"text", "image"}) {
		t.Fatalf("unexpected models: %+v", entry.Models)
	}

	// Unloading clears providers in models.json cleanly.
	fake.write("status.json", status(model(testModel, "idle")))
	library.Refresh(t.Context())
	raw, err = os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	var afterDoc piModelsFile
	if err := json.Unmarshal(raw, &afterDoc); err != nil {
		t.Fatal(err)
	}
	if len(afterDoc.Providers) != 0 {
		t.Fatalf("expected empty providers after unload, got %+v", afterDoc.Providers)
	}
}

func TestLibraryEmitsRuntimeChangedWhenEffectiveContextTokensChange(t *testing.T) {
	fake := newFakeTool(t)
	first := model(testModel, "loaded")
	first["context_tokens"] = 131072
	first["effective_posture"] = map[string]any{"context_tokens": 131072, "slots": 1}
	fake.write("status.json", status(first))

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Hour,
	})
	t.Cleanup(library.Close)

	library.Refresh(t.Context())
	record.mu.Lock()
	initialChanges := record.runtimeChanges
	record.mu.Unlock()
	if initialChanges != 0 {
		t.Fatalf("initial runtimeChanges = %d, want 0", initialChanges)
	}

	degraded := model(testModel, "loaded")
	degraded["context_tokens"] = 131072
	degraded["effective_posture"] = map[string]any{"context_tokens": 16384, "slots": 1}
	fake.write("status.json", status(degraded))
	library.Refresh(t.Context())

	record.mu.Lock()
	afterChanges := record.runtimeChanges
	record.mu.Unlock()
	if afterChanges != 1 {
		t.Fatalf("runtimeChanges after posture change = %d, want 1", afterChanges)
	}
}

func TestLoadPhaseStartedPublishesImmediatelyDespiteProgressThrottle(t *testing.T) {
	fake := newFakeTool(t)
	fake.write("status.json", status(model(testModel, "idle")))
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: 10 * time.Second,
	})
	t.Cleanup(library.Close)
	library.Refresh(t.Context())

	// Seed a recent progress publish within ProgressInterval so any throttled
	// publish would be delayed until after the fast failure below finishes.
	library.publishMu.Lock()
	library.mu.Lock()
	library.publishProgressLocked()
	library.mu.Unlock()
	library.publishMu.Unlock()

	failed := model(testModel, "failed")
	failed["error"] = map[string]any{"code": "OUT_OF_MEMORY"}
	fake.script("load", fakeScript{
		Lines: []fakeLine{
			{Line: progressLine(testModel, "load", 0, 2)},
			{Line: errorLine(testModel, "OUT_OF_MEMORY", ""), DelayMS: 20},
		},
		Exit:        1,
		StatusAfter: statusJSON(failed),
	})

	if refusal, answered := library.Act(t.Context(), Action{Name: ActionLoad, Model: testModel}, soon()); !answered || refusal != nil {
		t.Fatalf("Act returned answered=%v refusal=%+v, want accepted", answered, refusal)
	}

	waitFor(t, "both loading and post-exit failed snapshots published", func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		sawLoading := false
		sawFailedAfterLoading := false
		for _, snap := range record.snapshots {
			row := modelState(snap, testModel)
			if row == nil {
				continue
			}
			if row.State == "loading" {
				sawLoading = true
			} else if sawLoading && row.State == "failed" {
				sawFailedAfterLoading = true
			}
		}
		return sawLoading && sawFailedAfterLoading
	})
}

func TestRetiredInvalidStateModelIsExcludedFromCatalogStandbyAndFailsFast(t *testing.T) {
	fake := newFakeTool(t)
	retired := model(testModel, "failed")
	retired["error"] = map[string]any{
		"code":   "INVALID_STATE",
		"detail": "Model is no longer in the catalog. Remove it to free disk space.",
	}
	fake.write("status.json", status(retired))

	catalogChanges := 0
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		CatalogChanged:   func() { catalogChanges++ },
		ProgressInterval: time.Hour,
	})
	t.Cleanup(library.Close)

	snap := library.Refresh(t.Context())
	row := modelState(snap, testModel)
	if row == nil {
		t.Fatal("retired model missing from snapshot")
	}
	if InPiCatalog(*row) {
		t.Fatal("retired INVALID_STATE model should not be in Pi catalog")
	}
	if library.IsStandbyModel(testPiModel) {
		t.Fatal("retired INVALID_STATE model should not be treated as standby")
	}
	if catalogChanges != 1 {
		t.Fatalf("catalogChanges = %d, want 1 so stale pi-catalog.json entries are pruned", catalogChanges)
	}
	err := library.EnsureLoaded(t.Context(), testPiModel)
	var loadErr *LocalModelLoadError
	if !errors.As(err, &loadErr) || loadErr.Code != "INVALID_STATE" {
		t.Fatalf("EnsureLoaded error = %v, want LocalModelLoadError{Code: INVALID_STATE}", err)
	}
	for _, call := range fake.calls() {
		if strings.Contains(call, "library load") {
			t.Fatalf("EnsureLoaded invoked load for retired INVALID_STATE model: %q", call)
		}
	}
}

func TestSupportsNativeJSONSchemaChecksLlamaCppEngine(t *testing.T) {
	fake := newFakeTool(t)
	llama := model(testModel, "loaded")
	llama["engine"] = "llama.cpp"
	llama["engine_label"] = "llama.cpp b11370 · CUDA"

	polystrata := model("gemma-4-26b:Q4_K_M", "loaded")
	polystrata["pi_model"] = "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M"
	polystrata["engine"] = "polystrata"
	polystrata["engine_label"] = "PolyStrata 0.2.19"

	untyped := model("legacy-model:Q4_K_M", "idle")
	untyped["pi_model"] = "localmodels-lib-legacy-model-q4-k-m/Legacy-Q4_K_M"
	// EngineLabel is display-only and must not enable native json_schema when
	// the structured engine enum is absent or sanitized.
	untyped["engine_label"] = "llama.cpp b11370 · CUDA"

	fake.write("status.json", status(llama, polystrata, untyped))
	library := newLibrary(t, fake, &recorder{}, time.Second)
	if library.SupportsNativeJSONSchema(testPiModel, false) {
		t.Fatal("expected false before first Refresh")
	}
	library.Refresh(t.Context())

	if !library.SupportsNativeJSONSchema(testPiModel, false) || !library.SupportsNativeJSONSchema(testPiModel, true) {
		t.Fatalf("SupportsNativeJSONSchema(%q) = (non-stream=%v, stream=%v), want true/true",
			testPiModel, library.SupportsNativeJSONSchema(testPiModel, false), library.SupportsNativeJSONSchema(testPiModel, true))
	}
	normalizedLlama := NormalizeLocalPiModel(testPiModel)
	if !library.SupportsNativeJSONSchema(normalizedLlama, false) || !library.SupportsNativeJSONSchema(normalizedLlama, true) {
		t.Fatalf("SupportsNativeJSONSchema(%q) = false, want true", normalizedLlama)
	}
	if library.SupportsNativeJSONSchema("localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M", false) ||
		library.SupportsNativeJSONSchema("localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M", true) {
		t.Fatal("unprobed PolyStrata model must not report SupportsNativeJSONSchema")
	}
	if library.SupportsNativeJSONSchema("localmodels-lib-legacy-model-q4-k-m/Legacy-Q4_K_M", false) {
		t.Fatal("model without structured engine==llama.cpp must not report SupportsNativeJSONSchema")
	}
	if library.SupportsNativeJSONSchema("", false) || library.SupportsNativeJSONSchema("localmodels-byok/vendor/model", false) {
		t.Fatal("empty or BYOK model must not report SupportsNativeJSONSchema")
	}

	if got := library.EngineForModel(testPiModel); got != "llama.cpp" {
		t.Fatalf("EngineForModel(%q) = %q, want llama.cpp", testPiModel, got)
	}
	if got := library.EngineForModel("localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M"); got != "polystrata" {
		t.Fatalf("EngineForModel(gemma polystrata) = %q, want polystrata", got)
	}
	if got := library.EngineForModel("localmodels-lib-legacy-model-q4-k-m/Legacy-Q4_K_M"); got != "" {
		t.Fatalf("EngineForModel(untyped) = %q, want empty", got)
	}
	if got := library.EngineForModel("localmodels-byok/vendor/model"); got != "" {
		t.Fatalf("EngineForModel(byok) = %q, want empty", got)
	}

	strata := model("swift-1.5:IQ3_S", "loaded")
	strata["pi_model"] = "localmodels-lib-swift-1-5-iq3-s/Swift-1.5-IQ3_S"
	strata["engine"] = "strata"
	mlxRow := model("qwen3-8b-mlx:4bit", "loaded")
	mlxRow["pi_model"] = "localmodels-lib-qwen3-8b-mlx-4bit/Qwen3-8B-MLX-4bit"
	mlxRow["engine"] = "mlx"
	fake.write("status.json", status(strata, mlxRow))
	library.Refresh(t.Context())
	if got := library.EngineForModel("localmodels-lib-swift-1-5-iq3-s/Swift-1.5-IQ3_S"); got != "polystrata" {
		t.Fatalf("EngineForModel(strata) = %q, want polystrata", got)
	}
	if got := library.EngineForModel("localmodels-lib-qwen3-8b-mlx-4bit/Qwen3-8B-MLX-4bit"); got != "mlx" {
		t.Fatalf("EngineForModel(mlx) = %q, want mlx", got)
	}
	if library.SupportsNativeJSONSchema("localmodels-lib-qwen3-8b-mlx-4bit/Qwen3-8B-MLX-4bit", false) ||
		library.SupportsNativeJSONSchema("localmodels-lib-qwen3-8b-mlx-4bit/Qwen3-8B-MLX-4bit", true) {
		t.Fatal("mlx model must not report SupportsNativeJSONSchema")
	}
}

func TestSupportsNativeJSONSchemaPolyStrataCapabilities(t *testing.T) {
	const polyPiModel = "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M"
	const polyModelID = "gemma-4-26b:Q4_K_M"

	for _, tc := range []struct {
		name           string
		engine         string
		statusCode     int
		statusBody     string
		wantNonStream  bool
		wantStreaming  bool
		wantStatusHits int32
	}{
		{
			name:           "xgrammar streaming enabled",
			engine:         "polystrata",
			statusCode:     http.StatusOK,
			statusBody:     `{"service":"strata","concurrency":{"serving":4,"requested":4},"structured_output":{"constrained_decoding":true,"stream_buffered":false}}`,
			wantNonStream:  true,
			wantStreaming:  true,
			wantStatusHits: 1,
		},
		{
			name:           "xgrammar buffered only",
			engine:         "strata",
			statusCode:     http.StatusOK,
			statusBody:     `{"service":"strata","concurrency":{"serving":2,"requested":2},"structured_output":{"constrained_decoding":true,"stream_buffered":true}}`,
			wantNonStream:  true,
			wantStreaming:  false,
			wantStatusHits: 1,
		},
		{
			name:           "omitted stream_buffered fails closed for streaming",
			engine:         "polystrata",
			statusCode:     http.StatusOK,
			statusBody:     `{"service":"strata","concurrency":{"serving":2,"requested":2},"structured_output":{"constrained_decoding":true}}`,
			wantNonStream:  true,
			wantStreaming:  false,
			wantStatusHits: 1,
		},
		{
			name:           "legacy poly.10 constrained_decoding false",
			engine:         "polystrata",
			statusCode:     http.StatusOK,
			statusBody:     `{"service":"strata","concurrency":{"serving":2,"requested":2},"structured_output":{"constrained_decoding":false,"stream_buffered":true}}`,
			wantNonStream:  false,
			wantStreaming:  false,
			wantStatusHits: 1,
		},
		{
			name:           "missing structured_output fails safe",
			engine:         "polystrata",
			statusCode:     http.StatusOK,
			statusBody:     `{"service":"strata","concurrency":{"serving":2,"requested":2}}`,
			wantNonStream:  false,
			wantStreaming:  false,
			wantStatusHits: 1,
		},
		{
			name:           "unreachable /v1/status fails safe",
			engine:         "polystrata",
			statusCode:     http.StatusNotFound,
			statusBody:     "",
			wantNonStream:  false,
			wantStreaming:  false,
			wantStatusHits: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statusHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/status" {
					statusHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.statusCode)
					_, _ = io.WriteString(w, tc.statusBody)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			fake := newFakeTool(t)
			polyRow := model(polyModelID, "loaded")
			polyRow["pi_model"] = polyPiModel
			polyRow["engine"] = tc.engine
			polyRow["concurrency"] = 1 // differs from probed serving slots so target match must ignore mutated concurrency
			polyRow["endpoint"] = map[string]any{"base_url": srv.URL + "/v1"}
			fake.write("status.json", status(polyRow))

			lib := newProbeTestLibrary(t, fake, t.TempDir(), &recorder{})
			lib.Refresh(t.Context())

			if got := statusHits.Load(); got != tc.wantStatusHits {
				t.Fatalf("/v1/status hits = %d, want %d", got, tc.wantStatusHits)
			}
			if got := lib.SupportsNativeJSONSchema(polyPiModel, false); got != tc.wantNonStream {
				t.Fatalf("SupportsNativeJSONSchema(streaming=false) = %v, want %v", got, tc.wantNonStream)
			}
			if got := lib.SupportsNativeJSONSchema(polyPiModel, true); got != tc.wantStreaming {
				t.Fatalf("SupportsNativeJSONSchema(streaming=true) = %v, want %v", got, tc.wantStreaming)
			}
		})
	}
}

func TestEnrichLocalSpecsThinkingControlPolyStrataSkipsProps(t *testing.T) {
	var propsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			propsHits.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	lib := New(Options{Tool: &Tool{StateDirectory: t.TempDir()}})
	defer lib.Close()

	// 1. Unprobed PolyStrata spec (BootstrapDiskFastPath before reconcileProbes)
	// returns fallback reasoning_effort_none without hitting /props and without
	// permanently caching the unprobed default in thinkingControls.
	polySpecWithNone := DirectPiModelSpec{
		Provider: "localmodels-lib-gemma",
		Model:    "Gemma-4-26B",
		PiModel:  "localmodels-lib-gemma/Gemma-4-26B",
		BaseURL:  srv.URL + "/v1",
		API:      "openai-completions",
		Efforts:  []string{"none", "low", "medium", "high"},
		Engine:   "polystrata",
	}
	_, gen := lib.stopState()
	out := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{polySpecWithNone}, gen)
	if propsHits.Load() != 0 {
		t.Fatalf("PolyStrata spec hit /props %d times, want 0", propsHits.Load())
	}
	if len(out) != 1 || out[0].ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("PolyStrata ThinkingControl = %+v, want %q", out, piThinkingControlReasoningEffortNone)
	}
	if !SpecSupportsThinkingDisable(out[0]) {
		t.Fatal("expected SpecSupportsThinkingDisable=true for PolyStrata spec with Efforts containing none")
	}
	lib.mu.Lock()
	_, cachedBeforeProbe := lib.thinkingControls[localThinkingControlKey(polySpecWithNone)]
	lib.mu.Unlock()
	if cachedBeforeProbe {
		t.Fatal("unprobed PolyStrata fallback must not be permanently cached in thinkingControls")
	}

	// 2. PolyStrata spec omitting "none" in Efforts still gets reasoning_effort_none
	// without hitting /props, while SpecSupportsThinkingDisable remains false.
	polySpecNoNone := DirectPiModelSpec{
		Provider: "localmodels-lib-inkling",
		Model:    "Inkling-2-Mini",
		PiModel:  "localmodels-lib-inkling/Inkling-2-Mini",
		BaseURL:  srv.URL + "/v1",
		API:      "openai-completions",
		Efforts:  []string{"low", "medium", "high"},
		Engine:   "strata",
	}
	outNoNone := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{polySpecNoNone}, gen)
	if propsHits.Load() != 0 {
		t.Fatalf("strata spec hit /props %d times, want 0", propsHits.Load())
	}
	if len(outNoNone) != 1 || outNoNone[0].ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("strata ThinkingControl = %+v, want %q", outNoNone, piThinkingControlReasoningEffortNone)
	}
	if SpecSupportsThinkingDisable(outNoNone[0]) {
		t.Fatal("expected SpecSupportsThinkingDisable=false when Efforts omit none")
	}

	// 3. Subsequent reconcileProbes reporting an authoritative /v1/status
	// thinking_control overrides the unprobed default (and updates cached entries),
	// and EngineForModel fallback identifies PolyStrata even when spec.Engine is blank.
	lib.mu.Lock()
	lib.diskEngines["localmodels-lib-qwen/Qwen4-35B"] = "polystrata"
	lib.polySlots["gemma-4-26b"] = polySlotResult{
		target: probeTarget{baseURL: srv.URL},
		slots:  4,
		status: polyStatusProbeResult{
			hasStatus:       true,
			thinkingControl: piThinkingControlQwenChatTemplate,
		},
	}
	lib.mu.Unlock()

	outAfterProbe := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{polySpecWithNone}, gen)
	if len(outAfterProbe) != 1 || outAfterProbe[0].ThinkingControl != piThinkingControlQwenChatTemplate {
		t.Fatalf("probed PolyStrata ThinkingControl = %+v, want %q", outAfterProbe, piThinkingControlQwenChatTemplate)
	}

	// Authoritative /v1/status switching thinking_control to "none" overrides the
	// previously cached qwen_chat_template entry as well.
	lib.mu.Lock()
	lib.polySlots["gemma-4-26b"] = polySlotResult{
		target: probeTarget{baseURL: srv.URL},
		slots:  4,
		status: polyStatusProbeResult{
			hasStatus:       true,
			thinkingControl: piThinkingControlNone,
		},
	}
	lib.mu.Unlock()
	outAfterDisable := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{polySpecWithNone}, gen)
	if len(outAfterDisable) != 1 || outAfterDisable[0].ThinkingControl != piThinkingControlNone {
		t.Fatalf("probed PolyStrata ThinkingControl(none) = %+v, want %q", outAfterDisable, piThinkingControlNone)
	}
	if SpecSupportsThinkingDisable(outAfterDisable[0]) {
		t.Fatal("expected SpecSupportsThinkingDisable=false when /v1/status reports thinking_control=none")
	}

	lib.mu.Lock()
	lib.polySlots["gemma-4-26b"] = polySlotResult{
		target: probeTarget{baseURL: srv.URL},
		slots:  4,
		status: polyStatusProbeResult{
			hasStatus:       true,
			thinkingControl: piThinkingControlQwenChatTemplate,
		},
	}
	lib.mu.Unlock()
	specViaEngineLookup := DirectPiModelSpec{
		Provider: "localmodels-lib-qwen",
		Model:    "Qwen4-35B",
		PiModel:  "localmodels-lib-qwen/Qwen4-35B",
		BaseURL:  srv.URL + "/v1",
		API:      "openai-completions",
		Efforts:  []string{"none", "low"},
	}
	outCached := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{specViaEngineLookup}, gen)
	if propsHits.Load() != 0 {
		t.Fatalf("EngineForModel PolyStrata spec hit /props %d times, want 0", propsHits.Load())
	}
	if len(outCached) != 1 || outCached[0].ThinkingControl != piThinkingControlQwenChatTemplate {
		t.Fatalf("cached /v1/status ThinkingControl = %+v, want %q", outCached, piThinkingControlQwenChatTemplate)
	}
}

func TestEngineForModelColdStartDiskFastPath(t *testing.T) {
	engine := startHealthServer(t)
	fake := newFakeTool(t)
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("cold-start-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		gemmaID      = "gemma-4-26b:Q4_K_M"
		gemmaPiModel = "localmodels-lib-gemma-4-26b-q4-k-m/Gemma-4-26B-Q4_K_M"
		mlxID        = "qwen3-8b-mlx:4bit"
		mlxPiModel   = "localmodels-lib-qwen3-8b-mlx-4bit/Qwen3-8B-MLX-4bit"
		strataID     = "swift-1.5:IQ3_S"
		strataModel  = "localmodels-lib-swift-1-5-iq3-s/Swift-1.5-IQ3_S"
	)

	writeRuntimeIndex(t, fake.state, map[string]any{
		"schema":       runtimeIndexSchemaV1,
		"updated_at":   "2026-12-05T10:00:00Z",
		"tool_version": "0.1.0.dev105",
		"models": []any{
			map[string]any{
				"id":           gemmaID,
				"state":        "loaded",
				"pool":         "gpu:0",
				"engine":       "polystrata",
				"pi_model":     gemmaPiModel,
				"base_url":     engine.URL + "/v1",
				"health_url":   engine.URL + "/health",
				"api_key_file": keyFile,
				"pi_spec": map[string]any{
					"provider":       "localmodels-lib-gemma-4-26b-q4-k-m",
					"model":          "Gemma-4-26B-Q4_K_M",
					"pi_model":       gemmaPiModel,
					"name":           "Gemma 4 26B (Q4_K_M)",
					"api":            "openai-completions",
					"base_url":       engine.URL + "/v1",
					"context_tokens": 32768,
					"api_key_file":   keyFile,
				},
			},
			map[string]any{
				"id":           mlxID,
				"state":        "loaded",
				"pool":         "gpu:0",
				"engine":       "mlx",
				"pi_model":     mlxPiModel,
				"base_url":     engine.URL + "/v1",
				"health_url":   engine.URL + "/health",
				"api_key_file": keyFile,
				"pi_spec": map[string]any{
					"provider":       "localmodels-lib-qwen3-8b-mlx-4bit",
					"model":          "Qwen3-8B-MLX-4bit",
					"pi_model":       mlxPiModel,
					"name":           "Qwen3 8B MLX (4bit)",
					"api":            "openai-completions",
					"base_url":       engine.URL + "/v1",
					"context_tokens": 32768,
					"api_key_file":   keyFile,
				},
			},
			map[string]any{
				"id":           strataID,
				"state":        "loaded",
				"pool":         "gpu:0",
				"engine":       "strata",
				"pi_model":     strataModel,
				"base_url":     engine.URL + "/v1",
				"health_url":   engine.URL + "/health",
				"api_key_file": keyFile,
				"pi_spec": map[string]any{
					"provider":       "localmodels-lib-swift-1-5-iq3-s",
					"model":          "Swift-1.5-IQ3_S",
					"pi_model":       strataModel,
					"name":           "Swift 1.5 (IQ3_S)",
					"api":            "openai-completions",
					"base_url":       engine.URL + "/v1",
					"context_tokens": 32768,
					"api_key_file":   keyFile,
				},
			},
		},
	})

	library := newEnsureLibrary(t, fake, 0)
	library.healthCheck = gatewayAnswers
	library.backgroundRefresh = func() {}

	// Before EnsureLoaded or Refresh, l.current == nil and diskEngines is empty.
	if got := library.EngineForModel(gemmaPiModel); got != "" {
		t.Fatalf("pre-sync EngineForModel(%q) = %q, want empty", gemmaPiModel, got)
	}

	if err := library.EnsureLoaded(t.Context(), gemmaPiModel); err != nil {
		t.Fatalf("EnsureLoaded(%q) failed: %v", gemmaPiModel, err)
	}
	if calls := recordedCalls(fake); len(calls) != 0 {
		t.Fatalf("expected 0 Python executions on cold-start disk fast path, got %v", calls)
	}

	// l.current is still nil, yet EngineForModel resolves cached disk engines lock-only.
	if got := library.EngineForModel(gemmaPiModel); got != "polystrata" {
		t.Fatalf("cold-start EngineForModel(gemma) = %q, want polystrata", got)
	}
	if got := library.EngineForModel(mlxPiModel); got != "mlx" {
		t.Fatalf("cold-start EngineForModel(mlx) = %q, want mlx", got)
	}
	if got := library.EngineForModel(strataModel); got != "polystrata" {
		t.Fatalf("cold-start EngineForModel(strata) = %q, want polystrata", got)
	}
}

func TestLibraryDownloadMonotonicAcrossVerifyRefreshAndSiblingPhaseStarted(t *testing.T) {
	fake := newFakeTool(t)
	const modelA = "qwen3-4b:Q4_K_M"
	const modelB = "gemma3-4b:Q4_K_M"
	const total uint64 = 1_000_000_000

	fake.write("status.json", status(model(modelA, "absent"), model(modelB, "absent")))

	gateA := filepath.Join(fake.state, "lib-mono-a")
	gateB := filepath.Join(fake.state, "lib-mono-b")
	for _, path := range []string{gateA, gateB} {
		if err := os.WriteFile(path, []byte("hold"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_ = os.Remove(gateA)
		_ = os.Remove(gateB)
	}()

	idleAfter, _ := json.Marshal(status(model(modelA, "idle"), model(modelB, "idle")))
	fake.script("download", fakeScript{
		Lines: []fakeLine{
			{Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"download","done":400000000,"total":1000000000,"bytes_per_second":20000000,"source":"modelscope"}`)},
			{DelayMS: 30, Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"verify","done":8388608,"total":1000000000,"bytes_per_second":0,"source":"huggingface"}`)},
			{DelayMS: 30, Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"download","done":500000000,"total":1000000000,"bytes_per_second":25000000,"source":"modelscope"}`)},
			{WaitFile: "lib-mono-a", Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"result","ok":true,"model":{"id":"qwen3-4b:Q4_K_M"}}`)},
		},
		StatusAfter: idleAfter,
	})

	record := &recorder{}
	lib := newLibrary(t, fake, record, 20*time.Millisecond)
	lib.Refresh(context.Background())

	if refusal, answered := lib.Act(context.Background(), Action{Name: ActionDownload, Model: modelA}, soon()); refusal != nil || !answered {
		t.Fatalf("download modelA refused=%+v answered=%v", refusal, answered)
	}
	waitFor(t, "modelA reaches 500MB", func() bool {
		row := modelState(record.last(), modelA)
		return row != nil && row.State == "downloading" && row.Download != nil && row.Download.DoneBytes == 500_000_000
	})

	// Stale status.json reports modelA at 50 MB; Refresh must keep modelA at 500 MB.
	staleA := model(modelA, "downloading")
	staleA["download"] = map[string]any{"step": "download", "done_bytes": 50_000_000, "total_bytes": total, "bytes_per_second": 5_000_000, "source": "modelscope"}
	fake.write("status.json", status(staleA, model(modelB, "absent")))
	refreshed := lib.Refresh(context.Background())
	rowA := modelState(refreshed, modelA)
	if rowA == nil || rowA.State != "downloading" || rowA.Download == nil || rowA.Download.DoneBytes != 500_000_000 {
		t.Fatalf("stale Refresh rolled back modelA: %+v", rowA)
	}

	// Start sibling download modelB; its phaseStarted(status.json) must not roll back modelA.
	fake.script("download", fakeScript{
		Lines: []fakeLine{
			{Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"gemma3-4b:Q4_K_M","phase":"download","done":100000000,"total":1000000000,"bytes_per_second":10000000,"source":"modelscope"}`)},
			{WaitFile: "lib-mono-b", Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"result","ok":true,"model":{"id":"gemma3-4b:Q4_K_M"}}`)},
		},
		StatusAfter: idleAfter,
	})
	if refusal, answered := lib.Act(context.Background(), Action{Name: ActionDownload, Model: modelB}, soon()); refusal != nil || !answered {
		t.Fatalf("download modelB refused=%+v answered=%v", refusal, answered)
	}
	waitFor(t, "modelB downloading while modelA keeps 500MB", func() bool {
		snap := record.last()
		a := modelState(snap, modelA)
		b := modelState(snap, modelB)
		return b != nil && b.State == "downloading" && b.Download != nil && b.Download.DoneBytes == 100_000_000 &&
			a != nil && a.State == "downloading" && a.Download != nil && a.Download.DoneBytes == 500_000_000
	})

	_ = os.Remove(gateA)
	_ = os.Remove(gateB)
	waitFor(t, "both models settle to idle", func() bool {
		snap := record.last()
		a := modelState(snap, modelA)
		b := modelState(snap, modelB)
		return a != nil && a.State == "idle" && b != nil && b.State == "idle"
	})

	record.mu.Lock()
	defer record.mu.Unlock()
	var highWaterA uint64
	for _, snap := range record.snapshots {
		a := modelState(snap, modelA)
		if a == nil || a.State != "downloading" || a.Download == nil {
			continue
		}
		if a.Download.DoneBytes < highWaterA {
			t.Fatalf("modelA regressed DoneBytes %d after %d", a.Download.DoneBytes, highWaterA)
		}
		if a.Download.Source != "modelscope" {
			t.Fatalf("modelA flashed source %q during download/verify, want modelscope", a.Download.Source)
		}
		highWaterA = a.Download.DoneBytes
	}
}

func TestLibraryEvictsStaleThinkingControlsOnUnloadReloadAndStop(t *testing.T) {
	lib := New(Options{})
	defer lib.Close()

	specA := DirectPiModelSpec{
		Provider: localPiProviderID("model-a"),
		Model:    "model-a",
		PiModel:  localPiProviderID("model-a") + "/model-a",
		BaseURL:  "http://127.0.0.1:18101/v1",
	}
	specB := DirectPiModelSpec{
		Provider: localPiProviderID("model-b"),
		Model:    "model-b",
		PiModel:  localPiProviderID("model-b") + "/model-b",
		BaseURL:  "http://127.0.0.1:18102/v1",
	}
	keyA := localThinkingControlKey(specA)
	keyB := localThinkingControlKey(specB)

	lib.mu.Lock()
	lib.specs = []DirectPiModelSpec{specA, specB}
	lib.current = &wire.LocalModelsSnapshot{
		Available: true,
		Models: []wire.LocalModel{
			{ID: "model-a", State: "loaded", PiModel: specA.PiModel, Endpoint: &wire.LocalModelEndpoint{BaseURL: specA.BaseURL}},
			{ID: "model-b", State: "loaded", PiModel: specB.PiModel, Endpoint: &wire.LocalModelEndpoint{BaseURL: specB.BaseURL}},
		},
	}
	lib.thinkingControls[keyA] = piThinkingControlReasoningEffortNone
	lib.thinkingControls[keyB] = piThinkingControlQwenChatTemplate
	lib.mu.Unlock()

	// Unloading model-a evicts only model-a's cached thinking control.
	lib.markModelsUnloaded(map[string]struct{}{"model-a": {}})
	lib.mu.Lock()
	_, hasA := lib.thinkingControls[keyA]
	gotB := lib.thinkingControls[keyB]
	lib.mu.Unlock()
	if hasA || gotB != piThinkingControlQwenChatTemplate {
		t.Fatalf("after markModelsUnloaded(model-a): hasA=%v gotB=%q, want false and %q", hasA, gotB, piThinkingControlQwenChatTemplate)
	}

	// Pruning against an active spec set drops entries no longer loaded.
	lib.mu.Lock()
	lib.thinkingControls[keyA] = piThinkingControlReasoningEffortNone
	lib.pruneThinkingControlsLocked([]DirectPiModelSpec{specB})
	_, hasA = lib.thinkingControls[keyA]
	gotB = lib.thinkingControls[keyB]
	lib.mu.Unlock()
	if hasA || gotB != piThinkingControlQwenChatTemplate {
		t.Fatalf("after pruneThinkingControlsLocked([specB]): hasA=%v gotB=%q, want false and %q", hasA, gotB, piThinkingControlQwenChatTemplate)
	}

	// Engine upgrade invalidation evicts model-b's cached thinking control.
	lib.invalidateEngineUpgradeCaches("model-b")
	lib.mu.Lock()
	_, hasB := lib.thinkingControls[keyB]
	lib.mu.Unlock()
	if hasB {
		t.Fatal("expected invalidateEngineUpgradeCaches(model-b) to evict model-b thinkingControls entry")
	}

	// StopAll reset clears all thinkingControls entries.
	lib.mu.Lock()
	lib.thinkingControls[keyA] = piThinkingControlReasoningEffortNone
	lib.thinkingControls[keyB] = piThinkingControlQwenChatTemplate
	lib.mu.Unlock()
	lib.resetStateAfterStop("")
	lib.mu.Lock()
	remaining := len(lib.thinkingControls)
	lib.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("after resetStateAfterStop: remaining thinkingControls=%d, want 0", remaining)
	}
}

func TestEnrichLocalSpecsThinkingControlGuardsAgainstStopGenBump(t *testing.T) {
	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		close(probeEntered)
		<-probeRelease
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chat_template":"reasoning_effort"}`))
	}))
	defer server.Close()

	lib := New(Options{Tool: &Tool{StateDirectory: t.TempDir()}})
	defer lib.Close()
	spec := DirectPiModelSpec{
		Provider: "localmodels-llama",
		Model:    "model-a",
		PiModel:  "localmodels-llama/model-a",
		BaseURL:  server.URL + "/v1",
		API:      "openai-completions",
		Efforts:  []string{"none", "low"},
	}
	key := localThinkingControlKey(spec)

	_, startStopGen := lib.stopState()
	done := make(chan []DirectPiModelSpec, 1)
	go func() {
		done <- lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{spec}, startStopGen)
	}()

	select {
	case <-probeEntered:
	case <-time.After(3 * time.Second):
		close(probeRelease)
		t.Fatal("timed out waiting for /props probe")
	}

	// Simulate StopAll bumping stopGen and clearing cached state while the
	// probe is still in flight.
	lib.mu.Lock()
	lib.stopGen++
	clear(lib.thinkingControls)
	lib.mu.Unlock()
	close(probeRelease)

	out := <-done
	if len(out) != 1 || out[0].ThinkingControl != "" {
		t.Fatalf("stale probe populated output ThinkingControl: %+v", out)
	}
	lib.mu.Lock()
	_, exists := lib.thinkingControls[key]
	lib.mu.Unlock()
	if exists {
		t.Fatal("stale probe wrote back thinkingControls after stopGen advanced")
	}

	// With current stopGen, a fresh probe records thinkingControls normally.
	freshServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chat_template":"reasoning_effort"}`))
	}))
	defer freshServer.Close()
	freshSpec := spec
	freshSpec.BaseURL = freshServer.URL + "/v1"
	freshKey := localThinkingControlKey(freshSpec)
	_, freshGen := lib.stopState()
	freshOut := lib.enrichLocalSpecsThinkingControl(t.Context(), []DirectPiModelSpec{freshSpec}, freshGen)
	if len(freshOut) != 1 || freshOut[0].ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("fresh probe output = %+v, want %q", freshOut, piThinkingControlReasoningEffortNone)
	}
	lib.mu.Lock()
	got := lib.thinkingControls[freshKey]
	lib.mu.Unlock()
	if got != piThinkingControlReasoningEffortNone {
		t.Fatalf("fresh thinkingControls = %q, want %q", got, piThinkingControlReasoningEffortNone)
	}
}

func TestBootstrapDiskFastPathFencedByStopAllDuringPropsProbe(t *testing.T) {
	propsEntered := make(chan struct{})
	propsRelease := make(chan struct{})
	var propsOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/props":
			propsOnce.Do(func() {
				close(propsEntered)
				<-propsRelease
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"chat_template":"reasoning_effort"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	fake := newFakeTool(t)
	stateDir := fake.state
	deployDir := filepath.Join(t.TempDir(), "deploy")
	if err := os.MkdirAll(deployDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const piModel = "localmodels-lib-bootstrap-race/bootstrap-model"
	rec := makeDiskModelRecord("bootstrap-model:Q4_K_M", "loaded", piModel, server.URL+"/v1", "bootstrap-model", deployDir)
	rec["pi_spec"] = DirectPiModelSpec{
		Provider:      "localmodels-lib-bootstrap-race",
		Model:         "bootstrap-model",
		PiModel:       piModel,
		API:           "openai-completions",
		BaseURL:       server.URL + "/v1",
		ContextTokens: 32768,
		Efforts:       []string{"none", "low"},
		DefaultEffort: "low",
	}
	writeDiskModelRecord(t, stateDir, "bootstrap-model.json", rec)

	lib := New(Options{Tool: &fake.tool})
	defer lib.Close()
	lib.healthCheck = gatewayAnswers

	done := make(chan struct{})
	go func() {
		defer close(done)
		lib.BootstrapDiskFastPath(t.Context())
	}()

	select {
	case <-propsEntered:
	case <-time.After(3 * time.Second):
		close(propsRelease)
		t.Fatal("timed out waiting for BootstrapDiskFastPath /props probe")
	}

	// Simulate StopAll completing while /props is in flight (stopGen++ and
	// state cleared, stoppingCount back to 0).
	lib.mu.Lock()
	lib.stopGen++
	lib.stoppingCount = 0
	lib.mu.Unlock()
	lib.resetStateAfterStop(stateDir)
	close(propsRelease)
	<-done

	if specs := lib.Specs(); len(specs) != 0 {
		t.Fatalf("stale BootstrapDiskFastPath resurrected specs after StopAll: %+v", specs)
	}
	lib.mu.Lock()
	thinkingCount := len(lib.thinkingControls)
	lib.mu.Unlock()
	if thinkingCount != 0 {
		t.Fatalf("stale BootstrapDiskFastPath wrote %d thinkingControls after StopAll", thinkingCount)
	}
	if providers := readManagedPiModels(ManagedPiDir(stateDir)); len(providers) != 0 {
		t.Fatalf("stale BootstrapDiskFastPath wrote models.json providers after StopAll: %+v", providers)
	}

	// Without a concurrent StopAll, BootstrapDiskFastPath populates specs,
	// thinkingControls, and models.json normally.
	lib.BootstrapDiskFastPath(t.Context())
	specs := lib.Specs()
	if len(specs) != 1 || specs[0].ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("fresh BootstrapDiskFastPath specs = %+v, want 1 spec with %q", specs, piThinkingControlReasoningEffortNone)
	}
	providers := readManagedPiModels(ManagedPiDir(stateDir))
	if _, ok := providers["localmodels-lib-bootstrap-race"]; !ok {
		t.Fatalf("fresh BootstrapDiskFastPath missing provider in models.json: %+v", providers)
	}
}

func TestLibraryDownloadPostFinalVerifyRetryExitsVerifyAndSurfacesStall(t *testing.T) {
	fake := newFakeTool(t)
	const modelID = "qwen3-4b:Q4_K_M"
	fake.write("status.json", status(model(modelID, "absent")))

	gateRetry := filepath.Join(fake.state, "retry-gate")
	gateFinish := filepath.Join(fake.state, "finish-gate")
	for _, path := range []string{gateRetry, gateFinish} {
		if err := os.WriteFile(path, []byte("hold"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_ = os.Remove(gateRetry)
		_ = os.Remove(gateFinish)
	}()

	idleAfter, _ := json.Marshal(status(model(modelID, "idle")))
	fake.script("download", fakeScript{
		Lines: []fakeLine{
			{Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"download","done":1000000000,"total":1000000000,"bytes_per_second":20000000,"source":"modelscope"}`)},
			{DelayMS: 30, Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"verify","done":1000000000,"total":1000000000,"bytes_per_second":0,"source":"modelscope"}`)},
			{WaitFile: "retry-gate", Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"download","done":200000000,"total":1000000000,"bytes_per_second":15000000,"source":"modelscope"}`)},
			{DelayMS: 220, Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"progress","model":"qwen3-4b:Q4_K_M","phase":"download","done":200000000,"total":1000000000,"bytes_per_second":0,"source":"modelscope"}`)},
			{WaitFile: "finish-gate", Line: json.RawMessage(`{"schema":"localmodels.library-event/v1","event":"result","ok":true,"model":{"id":"qwen3-4b:Q4_K_M"}}`)},
		},
		StatusAfter: idleAfter,
	})

	record := &recorder{}
	lib := newLibrary(t, fake, record, 20*time.Millisecond)
	lib.mu.Lock()
	lib.downloadTracker = newDownloadProgressTracker(120 * time.Millisecond)
	lib.mu.Unlock()
	lib.Refresh(context.Background())

	if refusal, answered := lib.Act(context.Background(), Action{Name: ActionDownload, Model: modelID}, soon()); refusal != nil || !answered {
		t.Fatalf("download refused=%+v answered=%v", refusal, answered)
	}

	waitFor(t, "model enters final verify", func() bool {
		row := modelState(record.last(), modelID)
		return row != nil && row.State == "downloading" && row.Download != nil && row.Download.Step == "verify"
	})

	_ = os.Remove(gateRetry)
	waitFor(t, "retry exits final verify with live speed", func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		for _, snap := range record.snapshots {
			row := modelState(snap, modelID)
			if row != nil && row.State == "downloading" && row.Download != nil &&
				row.Download.Step == "download" &&
				row.Download.BytesPerSecond != nil && *row.Download.BytesPerSecond == 15_000_000 {
				return true
			}
		}
		return false
	})

	waitFor(t, "subsequent retry stall surfaces 0 B/s", func() bool {
		row := modelState(record.last(), modelID)
		return row != nil && row.State == "downloading" && row.Download != nil &&
			row.Download.Step == "download" &&
			row.Download.BytesPerSecond != nil && *row.Download.BytesPerSecond == 0
	})

	_ = os.Remove(gateFinish)
	waitFor(t, "model settles to idle", func() bool {
		row := modelState(record.last(), modelID)
		return row != nil && row.State == "idle"
	})
}
