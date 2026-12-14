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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func TestPrefixWarmupSelectionStateAndDedup(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-one", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 1

	mStrata := model("strata-nil", "loaded")
	mStrata["engine"] = "strata"

	mLlama := model("llama-ignored", "loaded")
	mLlama["engine"] = "llama.cpp"

	fake.write("status.json", status(mPoly, mStrata, mLlama))

	started := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	calls := map[string]int{}

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Second,
		WarmupPrefix: func(ctx context.Context, target PrefixWarmupTarget) (bool, error) {
			mu.Lock()
			calls[target.ModelID]++
			mu.Unlock()
			started <- target.ModelID
			select {
			case <-release:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		},
	})
	t.Cleanup(library.Close)

	snap := library.Refresh(context.Background())
	// Warmup never overlays "loading" onto model.State even while in flight.
	if got := modelState(snap, "poly-one"); got == nil || got.State != "loaded" || got.ConcurrencyProbing != nil {
		t.Fatalf("poly-one snapshot during warmup = %+v, want loaded without ConcurrencyProbing", got)
	}
	if got := modelState(snap, "strata-nil"); got == nil || got.State != "loaded" || got.ConcurrencyProbing != nil {
		t.Fatalf("strata-nil snapshot during warmup = %+v, want loaded without ConcurrencyProbing", got)
	}

	gotIDs := map[string]bool{}
	for range 2 {
		select {
		case id := <-started:
			gotIDs[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for warmup start; got %v", gotIDs)
		}
	}
	if !gotIDs["poly-one"] || !gotIDs["strata-nil"] {
		t.Fatalf("unexpected warmed models: %v", gotIDs)
	}
	close(release)

	waitFor(t, "warmup goroutines to settle", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		return len(library.prefixWarmups) == 0 && len(library.prefixWarmed) == 2
	})

	// Repeated refresh deduplicates identical loaded models; llama.cpp stays ignored.
	library.Refresh(context.Background())
	library.mu.Lock()
	inFlight := len(library.prefixWarmups)
	_, polyWarmed := library.prefixWarmed["poly-one"]
	_, strataWarmed := library.prefixWarmed["strata-nil"]
	_, llamaWarmed := library.prefixWarmed["llama-ignored"]
	library.mu.Unlock()
	if inFlight != 0 || !polyWarmed || !strataWarmed || llamaWarmed {
		t.Fatalf("dedup state = (inFlight=%d, poly=%t, strata=%t, llama=%t), want (0, true, true, false)",
			inFlight, polyWarmed, strataWarmed, llamaWarmed)
	}
	mu.Lock()
	if calls["poly-one"] != 1 || calls["strata-nil"] != 1 || calls["llama-ignored"] != 0 {
		mu.Unlock()
		t.Fatalf("calls after dedup refresh = %#v", calls)
	}
	mu.Unlock()

	// Unload clears warmed state; reloading triggers a fresh warm-up.
	mPolyIdle := model("poly-one", "idle")
	mPolyIdle["engine"] = "polystrata"
	fake.write("status.json", status(mPolyIdle, mStrata, mLlama))
	library.Refresh(context.Background())

	fake.write("status.json", status(mPoly, mStrata, mLlama))
	library.Refresh(context.Background())
	waitFor(t, "poly-one reload warmup", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return calls["poly-one"] == 2 && calls["strata-nil"] == 1
	})
}

func TestPrefixWarmupRetriesUnreadyOnRefresh(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-one", "loaded")
	mPoly["engine"] = "polystrata"
	fake.write("status.json", status(mPoly))

	var piReady atomic.Bool
	var attempts atomic.Int32

	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		RuntimeChanged:   record.runtimeChanged,
		ProgressInterval: time.Second,
		WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
			attempts.Add(1)
			if !piReady.Load() {
				return false, nil
			}
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	waitFor(t, "initial unready warmup attempt", func() bool { return attempts.Load() >= 1 })
	// Still unready: another explicit Refresh retries.
	library.Refresh(context.Background())
	waitFor(t, "second unready retry on Refresh", func() bool { return attempts.Load() >= 2 })

	// Once ready, a subsequent Refresh finishes warmup and records it.
	piReady.Store(true)
	library.Refresh(context.Background())
	waitFor(t, "warmup completes on Refresh once ready", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		return library.prefixWarmed["poly-one"].ModelID == "poly-one"
	})
	if attempts.Load() < 3 {
		t.Fatalf("attempts = %d, want >= 3", attempts.Load())
	}
}

func TestPrefixWarmupCancelsOnLifecycleEvents(t *testing.T) {
	newLoadedLibrary := func(t *testing.T) (*fakeTool, *Library, <-chan struct{}, <-chan struct{}) {
		t.Helper()
		fake := newFakeTool(t)
		mPoly := model("poly-one", "loaded")
		mPoly["engine"] = "polystrata"
		fake.write("status.json", status(mPoly))

		started := make(chan struct{}, 1)
		cancelled := make(chan struct{}, 1)
		record := &recorder{}
		library := New(Options{
			Tool:             &fake.tool,
			Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
			JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
			Publish:          record.publish,
			RuntimeChanged:   record.runtimeChanged,
			ProgressInterval: time.Second,
			WarmupPrefix: func(ctx context.Context, _ PrefixWarmupTarget) (bool, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-ctx.Done()
				select {
				case cancelled <- struct{}{}:
				default:
				}
				return false, ctx.Err()
			},
		})
		t.Cleanup(library.Close)
		library.Refresh(context.Background())
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for warmup start")
		}
		return fake, library, started, cancelled
	}

	awaitCancel := func(t *testing.T, ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for cancel on %s", what)
		}
	}

	t.Run("unload", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		idle, _ := json.Marshal(status(model("poly-one", "idle")))
		fake.script("unload", fakeScript{Lines: []fakeLine{{Line: resultLine("poly-one")}}, StatusAfter: idle})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionUnload, Model: "poly-one"}, soon()); refusal != nil || !answered {
			t.Fatalf("unload refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "unload")
	})

	t.Run("remove", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		absent, _ := json.Marshal(status(model("poly-one", "absent")))
		fake.script("remove", fakeScript{Lines: []fakeLine{{Line: resultLine("poly-one")}}, StatusAfter: absent})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionRemove, Model: "poly-one"}, soon()); refusal != nil || !answered {
			t.Fatalf("remove refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "remove")
	})

	t.Run("load cancels UnloadFirst", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		second := model("other", "loaded")
		second["engine"] = "polystrata"
		loaded, _ := json.Marshal(status(model("poly-one", "idle"), second))
		fake.script("load", fakeScript{
			Lines:       []fakeLine{{Line: progressLine("other", "load", 0, 2)}, {Line: resultLine("other")}},
			StatusAfter: loaded,
		})
		if refusal, answered := library.Act(context.Background(), Action{Name: ActionLoad, Model: "other", UnloadFirst: []string{"poly-one"}}, soon()); refusal != nil || !answered {
			t.Fatalf("load refused=%+v answered=%t", refusal, answered)
		}
		awaitCancel(t, cancelled, "load UnloadFirst")
	})

	t.Run("unavailable snapshot", func(t *testing.T) {
		fake, library, _, cancelled := newLoadedLibrary(t)
		failStatus(t, fake, true)
		library.Refresh(context.Background())
		awaitCancel(t, cancelled, "unavailable")
	})

	t.Run("Close", func(t *testing.T) {
		_, library, _, cancelled := newLoadedLibrary(t)
		library.Close()
		awaitCancel(t, cancelled, "Close")
	})
}

func TestPrefixWarmupWaitsForConcurrencyProbeOverlay(t *testing.T) {
	fake := newFakeTool(t)
	probeGate := make(chan struct{})
	probeEntered := make(chan struct{}, 1)
	var closeProbeOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":[]}`)
		case "/v1/chat/completions":
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case probeEntered <- struct{}{}:
			default:
			}
			<-probeGate
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer closeProbeOnce.Do(func() { close(probeGate) })

	mPoly := model("poly-probed", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 2
	mPoly["endpoint"] = map[string]any{"base_url": server.URL + "/v1", "gateway_model": "localmodels-library/poly-probed"}
	fake.write("status.json", status(mPoly))

	var warmedCount atomic.Int32
	record := &recorder{}
	library := New(Options{
		Tool:                &fake.tool,
		Environment:         map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:        filepath.Join(t.TempDir(), "jobs"),
		ProbeCacheDirectory: t.TempDir(),
		Publish:             record.publish,
		RuntimeChanged:      record.runtimeChanged,
		ProgressInterval:    time.Second,
		WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
			warmedCount.Add(1)
			return true, nil
		},
	})
	t.Cleanup(library.Close)
	library.prober.cfg.promptWords = 16

	snap := library.Refresh(context.Background())
	if got := modelState(snap, "poly-probed"); got == nil || got.State != "loading" || got.ConcurrencyProbing == nil || !*got.ConcurrencyProbing {
		t.Fatalf("expected concurrency_probing to overlay state=loading, got %+v", got)
	}
	select {
	case <-probeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrency probe request")
	}
	if warmedCount.Load() != 0 {
		t.Fatalf("warmedCount = %d while concurrency probe still running, want 0", warmedCount.Load())
	}

	closeProbeOnce.Do(func() { close(probeGate) })
	waitFor(t, "warmup after concurrency probe finishes", func() bool {
		return warmedCount.Load() == 1
	})
}

func TestPrefixWarmupDoesNotSpinAfterErrorUntilReload(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-err", "loaded")
	mPoly["engine"] = "polystrata"
	fake.write("status.json", status(mPoly))

	var calls atomic.Int32
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
			calls.Add(1)
			return false, errors.New("boom")
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	waitFor(t, "initial failing warmup", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		_, warmed := library.prefixWarmed["poly-err"]
		return calls.Load() == 1 && len(library.prefixWarmups) == 0 && warmed
	})
	library.Refresh(context.Background())
	library.mu.Lock()
	inFlight := len(library.prefixWarmups)
	_, warmed := library.prefixWarmed["poly-err"]
	library.mu.Unlock()
	if inFlight != 0 || !warmed {
		t.Fatalf("error dedup state = (inFlight=%d, warmed=%t), want (0, true)", inFlight, warmed)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 after error dedup", calls.Load())
	}
}

func TestPrefixWarmupUsesEffectivePostureContextTokens(t *testing.T) {
	fake := newFakeTool(t)
	mPoly := model("poly-posture", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["concurrency"] = 1
	mPoly["context_tokens"] = 131072
	mPoly["effective_posture"] = map[string]any{
		"context_tokens": 16384,
		"slots":          1,
	}
	fake.write("status.json", status(mPoly))

	gotTarget := make(chan PrefixWarmupTarget, 1)
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			gotTarget <- target
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	select {
	case target := <-gotTarget:
		if target.ContextTokens != 16384 {
			t.Fatalf("target.ContextTokens = %d, want 16384", target.ContextTokens)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prefix warmup target")
	}
}

func TestPrefixWarmupMacOSUnifiedDualEngine(t *testing.T) {
	fake := newFakeTool(t)

	mPoly := model("inkling-2-mini-q4-poly:UD-Q4_K_XL", "loaded")
	mPoly["engine"] = "polystrata"
	mPoly["engine_label"] = "PolyStrata 0.2.20-poly.9 · Metal"
	mPoly["fit"] = "unified"
	mPoly["pool"] = "unified"
	mPoly["concurrency"] = 1
	mPoly["context_tokens"] = 204800
	mPoly["endpoint"] = map[string]any{
		"base_url":      "http://127.0.0.1:18201/v1",
		"gateway_model": "Inkling-2-Mini",
	}

	mLlama := model("inkling-2-mini:UD-Q4_K_M", "loaded")
	mLlama["engine"] = "llama.cpp"
	mLlama["engine_label"] = "llama.cpp b12588 · Metal"
	mLlama["fit"] = "unified"
	mLlama["pool"] = "unified"
	mLlama["concurrency"] = 1

	doc := status(mPoly, mLlama)
	doc["host"].(map[string]any)["platform"] = "darwin"
	doc["host"].(map[string]any)["arch"] = "arm64"
	doc["host"].(map[string]any)["gpus"] = []any{}
	doc["pools"] = []any{
		map[string]any{"id": "unified", "kind": "unified", "total_bytes": 50 << 30, "used_bytes": 26 << 30, "holders": []any{}},
	}
	fake.write("status.json", doc)

	warmed := make(chan PrefixWarmupTarget, 2)
	record := &recorder{}
	library := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		Publish:          record.publish,
		ProgressInterval: time.Second,
		WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
			warmed <- target
			return true, nil
		},
	})
	t.Cleanup(library.Close)

	library.Refresh(context.Background())
	select {
	case target := <-warmed:
		if target.ModelID != "inkling-2-mini-q4-poly:UD-Q4_K_XL" || target.Engine != "polystrata" || target.ContextTokens != 204800 {
			t.Fatalf("unexpected macOS unified warmup target = %+v", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for macOS unified PolyStrata prefix warmup")
	}

	waitFor(t, "macOS unified warmup settled", func() bool {
		library.mu.Lock()
		defer library.mu.Unlock()
		_, polyDone := library.prefixWarmed["inkling-2-mini-q4-poly:UD-Q4_K_XL"]
		_, llamaDone := library.prefixWarmed["inkling-2-mini:UD-Q4_K_M"]
		return len(library.prefixWarmups) == 0 && polyDone && !llamaDone
	})
}

func TestIsLoopbackByokBaseURLRejectsRemoteAndLAN(t *testing.T) {
	for _, allowed := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://[::1]:8080",
		"https://127.0.0.1:8443",
		"http://127.0.0.2:8080",
		"http://LOCALHOST.:8080",
	} {
		if !isLoopbackByokBaseURL(allowed) {
			t.Fatalf("isLoopbackByokBaseURL(%q) = false, want true", allowed)
		}
	}
	for _, rejected := range []string{
		"",
		"https://api.openai.com",
		"https://openrouter.ai",
		"http://192.168.10.119:8080",
		"http://10.0.0.5:8080",
		"http://172.16.0.10:8080",
		"http://localhost.evil.com:8080",
		"http://127.0.0.1.nip.io:8080",
		"http://0.0.0.0:8080",
		"http://[::]:8080",
		"http://user@127.0.0.1:8080",
		"http://127.0.0.1:8080?x=1",
		"http://127.0.0.1:8080#frag",
		"ftp://127.0.0.1:8080",
	} {
		if isLoopbackByokBaseURL(rejected) {
			t.Fatalf("isLoopbackByokBaseURL(%q) = true, want false", rejected)
		}
	}
}

func TestModelSourceByokPrefixWarmupLoopbackOnlySingleFlightAndDedup(t *testing.T) {
	var healthHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			healthHits.Add(1)
			_, _ = io.WriteString(w, `{"status":"ok","loaded":true,"service":"strata"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          srv.URL,
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    24576,
		SupportedEfforts: []string{"none", "low", "high", "xhigh"},
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
	})

	var ready atomic.Bool
	var warmupCalls atomic.Int32
	started := make(chan PrefixWarmupTarget, 4)
	release := make(chan struct{})

	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		HTTPClient:     srv.Client(),
		WarmupPrefix: func(ctx context.Context, target PrefixWarmupTarget) (bool, error) {
			warmupCalls.Add(1)
			started <- target
			if !ready.Load() {
				return false, nil
			}
			select {
			case <-release:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		},
	})
	t.Cleanup(ms.Close)

	// 1. Prerequisites not ready yet (ContentURL empty -> returns (false, nil)):
	// does NOT mark warmed so a later welcome retries.
	ms.ReconcileByokPrefixWarmup()
	select {
	case target := <-started:
		if target.PiModel != "localmodels-byok/Qwen4-35B-A3B" ||
			target.ContextTokens != 24576 ||
			target.Effort != "none" ||
			!target.MetaOnly ||
			target.Timeout <= 0 ||
			target.Engine != "polystrata" {
			t.Fatalf("unexpected BYOK warmup target = %+v", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial BYOK warmup attempt")
	}
	waitFor(t, "unready warmup settled", func() bool {
		ms.byokWarmupMu.Lock()
		defer ms.byokWarmupMu.Unlock()
		return ms.byokWarmupActive == nil && ms.byokWarmedFP == nil
	})

	// 2. Once ready, concurrent ReconcileByokPrefixWarmup calls are single-flight.
	ready.Store(true)
	ms.ReconcileByokPrefixWarmup()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ready BYOK warmup")
	}
	ms.ReconcileByokPrefixWarmup()
	ms.ReconcileByokPrefixWarmup()
	if warmupCalls.Load() != 2 {
		t.Fatalf("single-flight broken: warmupCalls = %d, want 2", warmupCalls.Load())
	}
	close(release)
	waitFor(t, "ready warmup marked done", func() bool {
		ms.byokWarmupMu.Lock()
		defer ms.byokWarmupMu.Unlock()
		return ms.byokWarmupActive == nil && ms.byokWarmedFP != nil
	})

	// 3. Subsequent calls for the same fingerprint are deduplicated.
	ms.ReconcileByokPrefixWarmup()
	time.Sleep(50 * time.Millisecond)
	if warmupCalls.Load() != 2 {
		t.Fatalf("dedup broken: warmupCalls = %d, want 2", warmupCalls.Load())
	}
}

func TestModelSourceByokPrefixWarmupNeverWarmsRemoteOrNonStrataEndpoints(t *testing.T) {
	t.Run("remote_url_even_with_custom_path_proxy_never_warms", func(t *testing.T) {
		stateDir := t.TempDir()
		// Remote URL with custom path (which uses a loopback byokPathProxy in models.json):
		// warmup must inspect creds.BaseURL, NOT the proxy address, and NEVER warm.
		creds := ByokCredentials{
			Schema:           byokCredentialsSchema,
			Protocol:         "openai-chat",
			BaseURL:          "https://api.openai.com",
			Path:             "/custom",
			Endpoint:         "/completions",
			APIKey:           "sk-paid",
			ModelID:          "gpt-5",
			ContextWindow:    32768,
			SupportedEfforts: []string{"none", "low", "high"},
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/gpt-5",
			"gateway_url":   "http://127.0.0.1:45123",
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})
		var warmupCalls atomic.Int32
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
				warmupCalls.Add(1)
				return true, nil
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		time.Sleep(50 * time.Millisecond)
		if warmupCalls.Load() != 0 {
			t.Fatalf("remote BYOK unexpectedly warmed (%d calls)", warmupCalls.Load())
		}
	})

	t.Run("lan_ip_never_warms", func(t *testing.T) {
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       "http://192.168.10.119:8080",
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			ModelID:       "Qwen4-35B-A3B",
			ContextWindow: 24576,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})
		var warmupCalls atomic.Int32
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
				warmupCalls.Add(1)
				return true, nil
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		time.Sleep(50 * time.Millisecond)
		if warmupCalls.Load() != 0 {
			t.Fatalf("LAN BYOK unexpectedly warmed (%d calls)", warmupCalls.Load())
		}
	})

	t.Run("non_strata_loopback_server_is_not_warmed", func(t *testing.T) {
		var healthHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				healthHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"ok"}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       srv.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			ModelID:       "llama3",
			ContextWindow: 32768,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/llama3",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})
		var warmupCalls atomic.Int32
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient:     srv.Client(),
			WarmupPrefix: func(context.Context, PrefixWarmupTarget) (bool, error) {
				warmupCalls.Add(1)
				return true, nil
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		waitFor(t, "non-strata probe completed", func() bool {
			ms.byokWarmupMu.Lock()
			defer ms.byokWarmupMu.Unlock()
			return ms.byokWarmupActive == nil && ms.byokWarmedFP != nil
		})
		if healthHits.Load() != 1 {
			t.Fatalf("healthHits = %d, want 1", healthHits.Load())
		}
		if warmupCalls.Load() != 0 {
			t.Fatalf("non-strata loopback server unexpectedly warmed (%d calls)", warmupCalls.Load())
		}
	})

	t.Run("close_cancels_in_flight_byok_warmup_cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"ok","loaded":true,"service":"strata"}`)
		}))
		defer srv.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       srv.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			ModelID:       "Qwen4-35B-A3B",
			ContextWindow: 32768,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})
		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient:     srv.Client(),
			WarmupPrefix: func(ctx context.Context, _ PrefixWarmupTarget) (bool, error) {
				started <- struct{}{}
				<-ctx.Done()
				canceled <- struct{}{}
				return false, ctx.Err()
			},
		})
		ms.ReconcileByokPrefixWarmup()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for BYOK warmup start")
		}
		ms.Close()
		select {
		case <-canceled:
		default:
			t.Fatal("Close returned before in-flight BYOK warmup unwound")
		}
	})
}

func TestModelSourceByokPrefixWarmupLargeContextEffortAndPrivateLANPolyStrata(t *testing.T) {
	t.Run("64k_plus_polystrata_warms_both_prefixes_with_low_effort", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/health" {
				_, _ = io.WriteString(w, `{"status":"ok","loaded":true,"service":"strata"}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:           byokCredentialsSchema,
			Protocol:         "openai-chat",
			BaseURL:          srv.URL,
			Path:             "/v1",
			Endpoint:         "/chat/completions",
			ModelID:          "Qwen4-35B-A3B",
			ContextWindow:    262144,
			SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
			ProbedSlots:      8,
			Engine:           "polystrata",
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})

		gotTarget := make(chan PrefixWarmupTarget, 1)
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient:     srv.Client(),
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				gotTarget <- target
				return true, nil
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		select {
		case target := <-gotTarget:
			if target.MetaOnly {
				t.Fatalf("MetaOnly = true, want false so both linger-meta and linger-alter-ego warm")
			}
			if target.Effort != "low" {
				t.Fatalf("Effort = %q, want low", target.Effort)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for large-context PolyStrata BYOK warmup")
		}
	})

	t.Run("private_lan_polystrata_allowed_while_public_rejected", func(t *testing.T) {
		if !isPrivateByokBaseURL("http://192.168.10.119:8000") {
			t.Fatal("expected 192.168.10.119 to qualify as private BYOK URL")
		}
		if isPrivateByokBaseURL("https://api.openai.com") {
			t.Fatal("public URL must never qualify as private BYOK URL")
		}
		if got := probePrivateStrataHealth(t.Context(), nil, "https://api.openai.com", "sk-paid"); got != loopbackNotStrata {
			t.Fatalf("probePrivateStrataHealth(public) = %v, want loopbackNotStrata", got)
		}

		var requestedHost atomic.Value
		lanClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requestedHost.Store(req.URL.Host + req.URL.Path)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":"ok","loaded":true,"service":"strata"}`)),
				}, nil
			}),
		}
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:           byokCredentialsSchema,
			Protocol:         "openai-chat",
			BaseURL:          "http://192.168.10.119:8000",
			Path:             "/v1",
			Endpoint:         "/chat/completions",
			APIKey:           "sk-lan",
			ModelID:          "Qwen4-35B-A3B",
			ContextWindow:    262144,
			SupportedEfforts: []string{"none", "low", "high", "xhigh"},
			ProbedSlots:      4,
			Engine:           "polystrata",
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})

		warmed := make(chan PrefixWarmupTarget, 1)
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient:     lanClient,
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				warmed <- target
				return true, nil
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		select {
		case target := <-warmed:
			if target.EndpointBaseURL != "http://192.168.10.119:8000" || target.MetaOnly || target.Effort != "low" {
				t.Fatalf("LAN PolyStrata warmup target = %+v", target)
			}
			if got := requestedHost.Load(); got != "192.168.10.119:8000/health" {
				t.Fatalf("LAN health probe target = %v, want 192.168.10.119:8000/health", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for private LAN PolyStrata BYOK warmup")
		}
	})

	t.Run("single_slot_polystrata_keeps_meta_only_true", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/health" {
				_, _ = io.WriteString(w, `{"status":"ok","loaded":true,"service":"strata"}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		for _, tc := range []struct {
			name         string
			concurrency  uint64
			probedSlots  uint64
			wantMetaOnly bool
		}{
			{name: "probed_1_keeps_meta_only", probedSlots: 1, wantMetaOnly: true},
			{name: "manual_1_overrides_probed_8", concurrency: 1, probedSlots: 8, wantMetaOnly: true},
			{name: "probed_2_warms_both", probedSlots: 2, wantMetaOnly: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stateDir := t.TempDir()
				if err := SaveByokCredentials(stateDir, ByokCredentials{
					Schema:           byokCredentialsSchema,
					Protocol:         "openai-chat",
					BaseURL:          srv.URL,
					Path:             "/v1",
					Endpoint:         "/chat/completions",
					ModelID:          "Qwen4-35B-A3B",
					ContextWindow:    262144,
					SupportedEfforts: []string{"none", "low", "high"},
					Concurrency:      tc.concurrency,
					ProbedSlots:      tc.probedSlots,
					Engine:           "polystrata",
				}); err != nil {
					t.Fatal(err)
				}
				writeModelSourceJSON(t, stateDir, map[string]any{
					"schema":        modelSourceSchema,
					"mode":          "byok",
					"runtime":       "pi",
					"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
					"gateway_url":   nil,
					"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
				})
				gotTarget := make(chan PrefixWarmupTarget, 1)
				ms := NewModelSource(ModelSourceOptions{
					StateDirectory: stateDir,
					HTTPClient:     srv.Client(),
					WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
						gotTarget <- target
						return true, nil
					},
				})
				defer ms.Close()
				ms.ReconcileByokPrefixWarmup()
				select {
				case target := <-gotTarget:
					if target.MetaOnly != tc.wantMetaOnly {
						t.Fatalf("%s: MetaOnly = %v, want %v", tc.name, target.MetaOnly, tc.wantMetaOnly)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out waiting for warmup", tc.name)
				}
			})
		}
	})
}

func TestPrefixWarmupInvalidationCallbacks(t *testing.T) {
	t.Run("library unload, cancel, and cancelAll notify invalidation", func(t *testing.T) {
		var mu sync.Mutex
		var invalidated []string
		record := func(piModel string) {
			mu.Lock()
			invalidated = append(invalidated, piModel)
			mu.Unlock()
		}
		takeInvalidated := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := append([]string(nil), invalidated...)
			invalidated = nil
			return out
		}

		warmed := make(chan string, 4)
		lib := New(Options{
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				warmed <- target.PiModel
				return true, nil
			},
			OnPrefixWarmupInvalidated: record,
		})
		defer lib.Close()

		const (
			modelA = "qwen4-24k"
			piA    = "localmodels-lib-qwen4/Qwen4-24K"
		)
		loadedSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 24 * 1024,
				},
			},
		}
		lib.reconcilePrefixWarmups(loadedSnap)
		select {
		case got := <-warmed:
			if got != piA {
				t.Fatalf("warmed = %q, want %q", got, piA)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for initial warmup")
		}
		waitFor(t, "initial warmup recorded", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			_, ok := lib.prefixWarmed[modelA]
			return ok
		})
		takeInvalidated()

		// Context posture reload (24K -> 128K) invalidates prior warmed pin before re-warming.
		reloadedSnap := &wire.LocalModelsSnapshot{
			Available:   true,
			ToolVersion: "1.0.0",
			Models: []wire.LocalModel{
				{
					ID:            modelA,
					PiModel:       piA,
					State:         "loaded",
					Engine:        "polystrata",
					ContextTokens: 128 * 1024,
				},
			},
		}
		lib.reconcilePrefixWarmups(reloadedSnap)
		select {
		case <-warmed:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for reload warmup")
		}
		if got := takeInvalidated(); len(got) != 1 || got[0] != piA {
			t.Fatalf("reload invalidated = %q, want [%q]", got, piA)
		}

		// Explicit cancelPrefixWarmup invalidates the model's PiModel.
		waitFor(t, "reload warmup recorded", func() bool {
			lib.mu.Lock()
			defer lib.mu.Unlock()
			_, ok := lib.prefixWarmed[modelA]
			return ok
		})
		lib.cancelPrefixWarmup(modelA)
		if got := takeInvalidated(); len(got) != 1 || got[0] != piA {
			t.Fatalf("cancelPrefixWarmup invalidated = %q, want [%q]", got, piA)
		}

		// cancelAllPrefixWarmups emits empty piModel to invalidate all cached pins.
		lib.cancelAllPrefixWarmups()
		if got := takeInvalidated(); len(got) != 1 || got[0] != "" {
			t.Fatalf("cancelAllPrefixWarmups invalidated = %q, want [\"\"]", got)
		}
	})

	t.Run("model source cancelByokPrefixWarmup invalidates BYOK piModel", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"service":"strata","loaded":true}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		stateDir := t.TempDir()
		const byokPiModel = "localmodels-byok/Qwen4-35B-A3B"
		if err := SaveByokCredentials(stateDir, ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       srv.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			ModelID:       "Qwen4-35B-A3B",
			ContextWindow: 24 * 1024,
			Engine:        "polystrata",
		}); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": byokPiModel,
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})

		var mu sync.Mutex
		var invalidated []string
		warmed := make(chan string, 2)
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient:     srv.Client(),
			WarmupPrefix: func(_ context.Context, target PrefixWarmupTarget) (bool, error) {
				warmed <- target.PiModel
				return true, nil
			},
			OnPrefixWarmupInvalidated: func(piModel string) {
				mu.Lock()
				invalidated = append(invalidated, piModel)
				mu.Unlock()
			},
		})
		defer ms.Close()

		ms.ReconcileByokPrefixWarmup()
		select {
		case got := <-warmed:
			if got != byokPiModel {
				t.Fatalf("warmed = %q, want %q", got, byokPiModel)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for BYOK warmup")
		}
		waitFor(t, "BYOK warmup recorded", func() bool {
			ms.byokWarmupMu.Lock()
			defer ms.byokWarmupMu.Unlock()
			return ms.byokWarmedFP != nil
		})

		ms.cancelByokPrefixWarmup()
		mu.Lock()
		got := append([]string(nil), invalidated...)
		mu.Unlock()
		if len(got) != 1 || got[0] != byokPiModel {
			t.Fatalf("cancelByokPrefixWarmup invalidated = %q, want [%q]", got, byokPiModel)
		}
	})
}
