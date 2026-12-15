package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func TestEnsureGatewayUpgradesLegacyBifrostByokToDirectPi(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-legacy-key",
		ModelID:       "gpt-4o",
		ContextWindow: 128000,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	// Simulate an upgraded Computer still carrying a legacy Bifrost BYOK record.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "claude",
		"runtime_model": "localmodels-byok",
		"model_label":   "gpt-4o",
		"gateway_url":   "http://127.0.0.1:18480",
		"environment": map[string]string{
			"CLAUDE_CONFIG_DIR": filepath.Join(stateDir, "byok-home", ".claude"),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	if !ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected ReconcileOnStartup to migrate legacy Bifrost BYOK state")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil {
		t.Fatal("expected model-source.json after startup reconciliation")
	}
	if overlay.Mode != "byok" || overlay.Runtime != "pi" || overlay.RuntimeModel != "localmodels-byok/gpt-4o" || overlay.GatewayURL != "" {
		t.Fatalf("unexpected migrated overlay: %+v", overlay)
	}
	if overlay.Environment["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
		t.Fatalf("PI_CODING_AGENT_DIR = %q, want %q", overlay.Environment["PI_CODING_AGENT_DIR"], ManagedPiDir(stateDir))
	}
	if overlay.NeedsCleanup {
		t.Fatalf("expected NeedsCleanup=false after migration, got %+v", overlay)
	}

	// Second call is an immediate no-op.
	if ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected second ReconcileOnStartup to be a no-op")
	}
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway error: %v", err)
	}
}

func TestReconcileOnStartupScrubsLegacyLocalModeAndKeepsSavedByok(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-saved-byok",
		ModelID:       "deepseek/v4.1-flash",
		ContextWindow: 128000,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	// Legacy local-mode record carrying stale CODEX_HOME/CLAUDE_CONFIG_DIR and gateway_url.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-lib-qwen/Qwen",
		"gateway_url":   "http://127.0.0.1:18480",
		"environment": map[string]string{
			"CODEX_HOME":          filepath.Join(stateDir, "byok-home", ".codex"),
			"CLAUDE_CONFIG_DIR":   filepath.Join(stateDir, "byok-home", ".claude"),
			"PI_CODING_AGENT_DIR": filepath.Join(stateDir, "gateway-home", ".pi", "agent"),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	if !ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected ReconcileOnStartup to clean legacy local model-source.json")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || overlay.Mode != "local" || overlay.GatewayURL != "" || overlay.NeedsCleanup ||
		overlay.Environment["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
		t.Fatalf("unexpected cleaned local overlay: %+v", overlay)
	}
	// Saved BYOK provider is materialized inside unified models.json even while active mode is local.
	if !managedPiMatchesByok(stateDir, creds, "https://api.example.com/v1", "openai-completions") {
		t.Fatal("expected saved BYOK provider materialized in unified models.json during local startup reconcile")
	}
	if ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected second local ReconcileOnStartup to be a no-op")
	}
}

func TestEnsureGatewayStartsInProcessProxyForCustomByokEndpointPath(t *testing.T) {
	var (
		mu       sync.Mutex
		seenPath string
		seenAuth string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          upstream.URL,
		Path:             "/custom",
		Endpoint:         "/my-chat",
		APIKey:           "sk-custom-path",
		ModelID:          "custom-model",
		ContextWindow:    65536,
		ThinkingControl:  piThinkingControlNone,
		NativeJSONSchema: piNativeJSONSchemaUnsupported,
		KeySaved:         true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/custom-model",
		"model_label":   "custom-model",
		"gateway_url":   nil,
		"environment": map[string]string{
			"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir),
		},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms.Close()

	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway failed: %v", err)
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || !strings.HasPrefix(overlay.GatewayURL, "http://127.0.0.1:") {
		t.Fatalf("expected loopback proxy gateway_url, got %+v", overlay)
	}
	if !gatewayAnswers(t.Context(), overlay.GatewayURL+"/health") {
		t.Fatalf("custom path proxy health check failed at %s", overlay.GatewayURL)
	}

	// Verify models.json points to the loopback proxy and requests rewrite to /custom/my-chat.
	raw, err := os.ReadFile(filepath.Join(ManagedPiDir(stateDir), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	provider := doc.Providers[byokPiProviderID]
	if provider.BaseURL != overlay.GatewayURL+"/v1" {
		t.Fatalf("models.json baseUrl = %q, want %q", provider.BaseURL, overlay.GatewayURL+"/v1")
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, provider.BaseURL+"/chat/completions", strings.NewReader(`{"model":"custom-model"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sk-custom-path")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200", resp.StatusCode)
	}
	mu.Lock()
	gotPath, gotAuth := seenPath, seenAuth
	mu.Unlock()
	if gotPath != "/custom/my-chat" || gotAuth != "Bearer sk-custom-path" {
		t.Fatalf("upstream saw path=%q auth=%q, want /custom/my-chat and Bearer sk-custom-path", gotPath, gotAuth)
	}

	// Unknown paths are rejected by the proxy mux.
	badResp, err := http.Get(overlay.GatewayURL + "/admin/secrets")
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("disallowed path status = %d, want 404", badResp.StatusCode)
	}
}

func TestGatewayModeNamesTheManagedSourceARuntimeReaches(t *testing.T) {
	stateDir := t.TempDir()
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	if got := ms.GatewayMode("pi"); got != "" {
		t.Fatalf("mode without a saved source = %q, want empty", got)
	}
	for _, tc := range []struct {
		mode, home, runtime, want string
	}{
		{"byok", "byok-home", "pi", "byok"},
		{"local", "pi-home", "pi", "local"},
		{"local", "gateway-home", "pi", "local"},
		{"byok", "byok-home", "codex", ""},
		{"subscription", "byok-home", "pi", ""},
	} {
		t.Run(tc.mode+"/"+tc.home+"/"+tc.runtime, func(t *testing.T) {
			writeModelSourceJSON(t, stateDir, map[string]any{
				"schema":        modelSourceSchema,
				"mode":          tc.mode,
				"runtime":       "pi",
				"runtime_model": "localmodels-byok/gpt-4o",
				"gateway_url":   nil,
				"environment":   map[string]string{"PI_CODING_AGENT_DIR": filepath.Join(stateDir, tc.home, ".pi", "agent")},
			})
			if got := ms.GatewayMode(tc.runtime); got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnsureGatewayFastPathDetectsCredentialChangesAndReconcileNormalizesLegacy(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/v1", Endpoint: "/chat/completions",
		APIKey: "sk-key-v1", ModelID: "gpt-4o", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("initial EnsureGateway: %v", err)
	}
	// Rotate API key and context window in byok-credentials.json; fast path must rewrite models.json.
	creds.APIKey = "sk-key-v2"
	creds.ContextWindow = 256000
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("second EnsureGateway: %v", err)
	}
	providers := readManagedPiModels(ManagedPiDir(stateDir))
	gotByok := providers[byokPiProviderID]
	if gotByok.APIKey != "sk-key-v2" || len(gotByok.Models) != 1 || gotByok.Models[0].ContextWindow != 256000 {
		t.Fatalf("models.json not updated after credential change: %+v", gotByok)
	}

	// ReconcileOnStartup normalizes legacy 3-segment localmodels-library/ runtime_model.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-library/localmodels-lib-qwen3-4b/Qwen3-4B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
	})
	if changed := ms.ReconcileOnStartup(t.Context()); !changed {
		t.Fatal("expected ReconcileOnStartup to normalize legacy local runtime_model")
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || overlay.RuntimeModel != "localmodels-lib-qwen3-4b/Qwen3-4B" {
		t.Fatalf("overlay after ReconcileOnStartup = %+v", overlay)
	}
}

func TestEnsureGatewaySkipsWriteWhenContextCanceled(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/custom/v1", Endpoint: "/chat/completions",
		APIKey: "sk-key-cancel", ModelID: "gpt-4o", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ms.EnsureGateway(canceledCtx, "pi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureGateway(canceled) = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(ManagedPiDir(stateDir), "models.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no models.json written after canceled EnsureGateway, stat err=%v", err)
	}
}

func TestEnsureGatewayForExplicitByokModelWorksInSubscriptionMode(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema: byokCredentialsSchema, Protocol: "openai-chat",
		BaseURL: "https://api.example.com", Path: "/custom/v1", Endpoint: "/custom/completions",
		APIKey: "sk-key-sub", ModelID: "gpt-5.4", ContextWindow: 128000, KeySaved: true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "claude",
		"runtime_model": "claude-default",
		"gateway_url":   nil,
		"environment":   map[string]string{},
	})
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	// Without an explicit BYOK model, subscription mode skips BYOK proxy/profile setup.
	if err := ms.EnsureGatewayForModel(t.Context(), "pi", ""); err != nil {
		t.Fatalf("EnsureGatewayForModel(empty): %v", err)
	}
	if providers := readManagedPiModels(ManagedPiDir(stateDir)); len(providers) != 0 {
		t.Fatalf("expected no models.json written for non-BYOK call in subscription mode, got %+v", providers)
	}

	// An explicit localmodels-byok/* call in subscription mode must start the
	// custom-path loopback proxy and materialize localmodels-byok without
	// writing settings.json's default to paid BYOK.
	if err := ms.EnsureGatewayForModel(t.Context(), "pi", "localmodels-byok/gpt-5.4"); err != nil {
		t.Fatalf("EnsureGatewayForModel(explicit BYOK): %v", err)
	}
	providers := readManagedPiModels(ManagedPiDir(stateDir))
	entry, ok := providers[byokPiProviderID]
	if !ok || !strings.HasPrefix(entry.BaseURL, "http://127.0.0.1:") {
		t.Fatalf("expected proxy-backed BYOK entry in models.json, got %+v", entry)
	}
	if settings := readManagedPiSettings(ManagedPiDir(stateDir)); settings.DefaultProvider == byokPiProviderID {
		t.Fatalf("explicit BYOK in subscription mode must not hijack settings.json default: %+v", settings)
	}
}

func TestEnsureGatewayBackfillsLegacyPrivateByokThinkingControl(t *testing.T) {
	var propsCalls atomic.Int32
	var seenAuth atomic.Value
	propsGate := make(chan struct{})
	propsEntered := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/props" {
			propsCalls.Add(1)
			seenAuth.Store(r.Header.Get("Authorization"))
			select {
			case propsEntered <- struct{}{}:
			default:
			}
			<-propsGate
			_, _ = io.WriteString(w, `{"chat_template":"{%- set eff = reasoning_effort if reasoning_effort is defined else 0.9 -%}"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       upstream.URL,
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-llama-local",
		ModelID:       "inkling-2-mini",
		ContextWindow: 65536,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	piDir := ManagedPiDir(stateDir)
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/inkling-2-mini",
		"model_label":   "inkling-2-mini",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	// Write a pre-upgrade models.json lacking thinkingLevelMap.off="none".
	if _, _, err := WriteByokPiProfile(stateDir, creds, upstream.URL+"/v1", "openai-completions"); err != nil {
		t.Fatal(err)
	}

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms.Close()

	// EnsureGateway must return immediately without blocking the user turn on /props.
	started := time.Now()
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("first EnsureGateway: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("EnsureGateway blocked on backfill for %v, want immediate return", elapsed)
	}
	select {
	case <-propsEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("background /props backfill did not start")
	}
	close(propsGate)
	ms.waitByokBackfill()

	gotAuth, _ := seenAuth.Load().(string)
	if propsCalls.Load() != 1 || gotAuth != "Bearer sk-llama-local" {
		t.Fatalf("/props calls=%d auth=%q, want 1 and Bearer sk-llama-local", propsCalls.Load(), gotAuth)
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials: %v", err)
	}
	if loaded.ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("saved ThinkingControl = %q, want %q", loaded.ThinkingControl, piThinkingControlReasoningEffortNone)
	}
	model := readRawPiModelJSON(t, piDir, byokPiProviderID)
	levelMap, _ := model["thinkingLevelMap"].(map[string]any)
	if got, _ := levelMap["off"].(string); got != "none" {
		t.Fatalf("rewritten models.json thinkingLevelMap.off = %#v, want \"none\"", levelMap["off"])
	}

	// Second call must take the zero-network fast path.
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("second EnsureGateway: %v", err)
	}
	ms.waitByokBackfill()
	if propsCalls.Load() != 1 {
		t.Fatalf("/props calls after second EnsureGateway = %d, want 1", propsCalls.Load())
	}
}

func TestEnsureGatewayBackfillsLegacyPrivateByokNativeJSONSchema(t *testing.T) {
	var propsCalls atomic.Int32
	var schemaCalls atomic.Int32
	var seenReasoningEffort atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			propsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"chat_template":"{%- set eff = reasoning_effort if reasoning_effort is defined else 0.9 -%}"}`)
		case "/v1/chat/completions":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, ok := body["response_format"]; ok {
				schemaCalls.Add(1)
				if eff, ok := body["reasoning_effort"]; ok {
					seenReasoningEffort.Store(eff)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       upstream.URL,
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-llama-local",
		ModelID:       "inkling-2-mini",
		ContextWindow: 65536,
		KeySaved:      true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	piDir := ManagedPiDir(stateDir)
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/inkling-2-mini",
		"model_label":   "inkling-2-mini",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms.Close()

	if ms.SupportsByokNativeJSONSchema("localmodels-byok/inkling-2-mini", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema=false before backfill")
	}

	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("first EnsureGateway: %v", err)
	}
	ms.waitByokBackfill()
	if propsCalls.Load() != 1 || schemaCalls.Load() != 1 {
		t.Fatalf("calls props=%d schema=%d, want 1 and 1", propsCalls.Load(), schemaCalls.Load())
	}
	if seenReasoningEffort.Load() != "none" {
		t.Fatalf("schema backfill reasoning_effort = %#v, want \"none\" from preceding /props backfill", seenReasoningEffort.Load())
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials: %v", err)
	}
	if loaded.NativeJSONSchema != piNativeJSONSchemaSupportedBuffered {
		t.Fatalf("saved NativeJSONSchema = %q, want %q", loaded.NativeJSONSchema, piNativeJSONSchemaSupportedBuffered)
	}
	if !ms.SupportsByokNativeJSONSchema("localmodels-byok/inkling-2-mini", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema(streaming=false)=true for buffered BYOK model")
	}
	if ms.SupportsByokNativeJSONSchema("localmodels-byok/inkling-2-mini", true) {
		t.Fatal("expected SupportsByokNativeJSONSchema(streaming=true)=false for buffered BYOK model")
	}
	if !ms.SupportsByokNativeJSONSchema("", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema(empty, streaming=false)=true for active buffered BYOK model")
	}
	if ms.SupportsByokNativeJSONSchema("localmodels-byok/other-model", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema=false for mismatched BYOK model")
	}
	if ms.SupportsByokNativeJSONSchema("localmodels-lib-foo/bar", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema=false for non-BYOK model")
	}

	// Second call takes the zero-network fast path.
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("second EnsureGateway: %v", err)
	}
	ms.waitByokBackfill()
	if propsCalls.Load() != 1 || schemaCalls.Load() != 1 {
		t.Fatalf("calls after second EnsureGateway props=%d schema=%d, want 1 and 1", propsCalls.Load(), schemaCalls.Load())
	}

	// Legacy "supported" value saved before streaming classification upgrades once in background.
	loaded.NativeJSONSchema = piNativeJSONSchemaLegacySupported
	if err := SaveByokCredentials(stateDir, *loaded); err != nil {
		t.Fatal(err)
	}
	ms2 := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms2.Close()
	if err := ms2.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("upgrade EnsureGateway: %v", err)
	}
	ms2.waitByokBackfill()
	upgraded, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials upgraded: %v", err)
	}
	if upgraded.NativeJSONSchema != piNativeJSONSchemaSupportedBuffered ||
		upgraded.NativeJSONSchemaProbeVersion != byokNativeJSONSchemaProbeVersion ||
		schemaCalls.Load() != 2 {
		t.Fatalf("upgraded NativeJSONSchema=%q probeVersion=%d schemaCalls=%d, want %q, %d, and 2",
			upgraded.NativeJSONSchema, upgraded.NativeJSONSchemaProbeVersion, schemaCalls.Load(),
			piNativeJSONSchemaSupportedBuffered, byokNativeJSONSchemaProbeVersion)
	}

	// Once saved at the current probe version, supported_buffered does not re-probe.
	ms3 := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms3.Close()
	if err := ms3.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("versioned EnsureGateway: %v", err)
	}
	ms3.waitByokBackfill()
	if schemaCalls.Load() != 2 {
		t.Fatalf("schemaCalls after versioned supported_buffered=%d, want 2", schemaCalls.Load())
	}

	// A stale supported_buffered saved without probe version re-probes once and records the version.
	upgraded.NativeJSONSchemaProbeVersion = 0
	if err := SaveByokCredentials(stateDir, *upgraded); err != nil {
		t.Fatal(err)
	}
	ms4 := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
	defer ms4.Close()
	if err := ms4.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("stale buffered EnsureGateway: %v", err)
	}
	ms4.waitByokBackfill()
	reprobed, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials reprobed: %v", err)
	}
	if reprobed.NativeJSONSchemaProbeVersion != byokNativeJSONSchemaProbeVersion || schemaCalls.Load() != 3 {
		t.Fatalf("reprobed probeVersion=%d schemaCalls=%d, want %d and 3",
			reprobed.NativeJSONSchemaProbeVersion, schemaCalls.Load(), byokNativeJSONSchemaProbeVersion)
	}
}

func TestByokBackfillSingleflightTransientRetryAndPublicGuard(t *testing.T) {
	t.Run("concurrent_callers_share_singleflight_and_wait", func(t *testing.T) {
		var propsCalls atomic.Int32
		var schemaCalls atomic.Int32
		propsGate := make(chan struct{})
		propsEntered := make(chan struct{}, 1)
		schemaGate := make(chan struct{})
		schemaEntered := make(chan struct{}, 1)

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				propsCalls.Add(1)
				select {
				case propsEntered <- struct{}{}:
				default:
				}
				<-propsGate
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"chat_template":"reasoning_effort"}`)
			case "/v1/chat/completions":
				schemaCalls.Add(1)
				select {
				case schemaEntered <- struct{}{}:
				default:
				}
				<-schemaGate
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"true}\"}}]}\n\ndata: [DONE]\n\n")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer upstream.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       upstream.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-singleflight",
			ModelID:       "model-a",
			ContextWindow: 65536,
			KeySaved:      true,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
		defer ms.Close()

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ms.backfillByokThinkingControl(t.Context(), creds)
			}()
		}
		select {
		case <-propsEntered:
		case <-time.After(3 * time.Second):
			close(propsGate)
			t.Fatal("timed out waiting for /props probe")
		}
		time.Sleep(25 * time.Millisecond)
		close(propsGate)
		wg.Wait()

		if propsCalls.Load() != 1 {
			t.Fatalf("concurrent thinking backfill made %d /props calls, want 1", propsCalls.Load())
		}
		loaded, err := LoadByokCredentials(stateDir)
		if err != nil || loaded.ThinkingControl != piThinkingControlReasoningEffortNone {
			t.Fatalf("loaded ThinkingControl = %+v (err=%v), want %q", loaded, err, piThinkingControlReasoningEffortNone)
		}

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ms.backfillByokNativeJSONSchema(t.Context(), *loaded)
			}()
		}
		select {
		case <-schemaEntered:
		case <-time.After(3 * time.Second):
			close(schemaGate)
			t.Fatal("timed out waiting for schema probe")
		}
		time.Sleep(25 * time.Millisecond)
		close(schemaGate)
		wg.Wait()

		if schemaCalls.Load() != 1 {
			t.Fatalf("concurrent schema backfill made %d calls, want 1", schemaCalls.Load())
		}
		loaded, err = LoadByokCredentials(stateDir)
		if err != nil || loaded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
			t.Fatalf("loaded NativeJSONSchema = %+v (err=%v), want %q", loaded, err, piNativeJSONSchemaSupportedStreaming)
		}
	})

	t.Run("transient_empty_result_does_not_permanently_cache_probed_key", func(t *testing.T) {
		var propsAttempt atomic.Int32
		var schemaAttempt atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				if propsAttempt.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"chat_template":"reasoning_effort"}`)
			case "/v1/chat/completions":
				if schemaAttempt.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"}}]}\n\ndata: [DONE]\n\n")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer upstream.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       upstream.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-retry",
			ModelID:       "model-retry",
			ContextWindow: 65536,
			KeySaved:      true,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
		defer ms.Close()

		// Attempt 1 sees transient HTTP 503 (empty outcome); must NOT poison probedKey.
		if updated, transientFailure := ms.backfillByokThinkingControl(t.Context(), creds); updated || !transientFailure {
			t.Fatalf("transient 503 /props = (updated=%v, transient=%v), want (false, true)", updated, transientFailure)
		}
		if !ms.needsByokThinkingBackfill(creds) {
			t.Fatal("transient /props failure permanently cached probedKey")
		}
		if updated, transientFailure := ms.backfillByokNativeJSONSchema(t.Context(), creds); updated || !transientFailure {
			t.Fatalf("transient 503 schema = (updated=%v, transient=%v), want (false, true)", updated, transientFailure)
		}
		if !ms.needsByokNativeJSONSchemaBackfill(creds) {
			t.Fatal("transient schema failure permanently cached probedKey")
		}

		// Attempt 2 retries and persists definitive results.
		if updated, transientFailure := ms.backfillByokThinkingControl(t.Context(), creds); !updated || transientFailure {
			t.Fatalf("retry /props = (updated=%v, transient=%v), want (true, false)", updated, transientFailure)
		}
		if updated, transientFailure := ms.backfillByokNativeJSONSchema(t.Context(), creds); !updated || transientFailure {
			t.Fatalf("retry schema = (updated=%v, transient=%v), want (true, false)", updated, transientFailure)
		}
		loaded, err := LoadByokCredentials(stateDir)
		if err != nil || loaded.ThinkingControl != piThinkingControlReasoningEffortNone ||
			loaded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
			t.Fatalf("retried credentials = %+v (err=%v)", loaded, err)
		}
	})

	t.Run("exponential_backoff_cooldown_prevents_per_turn_reprobing", func(t *testing.T) {
		var propsCalls atomic.Int32
		var schemaCalls atomic.Int32
		var failProbes atomic.Bool
		failProbes.Store(true)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				propsCalls.Add(1)
				if failProbes.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"chat_template":"reasoning_effort"}`)
			case "/v1/chat/completions":
				schemaCalls.Add(1)
				if failProbes.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"}}]}\n\ndata: [DONE]\n\n")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer upstream.Close()

		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       upstream.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-backoff",
			ModelID:       "model-backoff",
			ContextWindow: 65536,
			KeySaved:      true,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
		ms.now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		defer ms.Close()

		// Failure 1 triggers one probe and arms the initial 30s cooldown.
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-backoff"); err != nil {
			t.Fatal(err)
		}
		ms.waitByokBackfill()
		if propsCalls.Load() != 1 || schemaCalls.Load() != 1 {
			t.Fatalf("after first failure: props=%d schema=%d, want 1/1", propsCalls.Load(), schemaCalls.Load())
		}

		// Subsequent turns within the 30s cooldown must NOT re-probe.
		advance(29 * time.Second)
		for range 3 {
			if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-backoff"); err != nil {
				t.Fatal(err)
			}
		}
		ms.waitByokBackfill()
		if propsCalls.Load() != 1 || schemaCalls.Load() != 1 {
			t.Fatalf("during first cooldown: props=%d schema=%d, want 1/1", propsCalls.Load(), schemaCalls.Load())
		}

		// After 30s elapses, failure 2 probes once and doubles cooldown to 60s.
		advance(2 * time.Second)
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-backoff"); err != nil {
			t.Fatal(err)
		}
		ms.waitByokBackfill()
		if propsCalls.Load() != 2 || schemaCalls.Load() != 2 {
			t.Fatalf("after second failure: props=%d schema=%d, want 2/2", propsCalls.Load(), schemaCalls.Load())
		}

		// Within the doubled 60s cooldown, turns still skip re-probing.
		advance(59 * time.Second)
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-backoff"); err != nil {
			t.Fatal(err)
		}
		ms.waitByokBackfill()
		if propsCalls.Load() != 2 || schemaCalls.Load() != 2 {
			t.Fatalf("during second cooldown: props=%d schema=%d, want 2/2", propsCalls.Load(), schemaCalls.Load())
		}

		// Once cooldown expires and endpoint recovers, backfill succeeds and persists.
		failProbes.Store(false)
		advance(2 * time.Second)
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-backoff"); err != nil {
			t.Fatal(err)
		}
		ms.waitByokBackfill()
		if propsCalls.Load() != 3 || schemaCalls.Load() != 3 {
			t.Fatalf("after recovery: props=%d schema=%d, want 3/3", propsCalls.Load(), schemaCalls.Load())
		}
		loaded, err := LoadByokCredentials(stateDir)
		if err != nil || loaded.ThinkingControl != piThinkingControlReasoningEffortNone ||
			loaded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
			t.Fatalf("recovered credentials = %+v (err=%v)", loaded, err)
		}
	})

	t.Run("backfill_profile_sync_serializes_with_settingsSyncMu", func(t *testing.T) {
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:          byokCredentialsSchema,
			Protocol:        "openai-chat",
			BaseURL:         "http://127.0.0.1:18100",
			Path:            "/v1",
			Endpoint:        "/chat/completions",
			APIKey:          "sk-sync",
			ModelID:         "model-sync",
			ContextWindow:   65536,
			ThinkingControl: piThinkingControlReasoningEffortNone,
			KeySaved:        true,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		if err := WriteModelSourceState(stateDir, storedModelSourceFile{
			Schema:       modelSourceSchema,
			Mode:         "byok",
			Runtime:      "pi",
			RuntimeModel: byokPiProviderID + "/model-sync",
			Environment:  map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		}); err != nil {
			t.Fatal(err)
		}
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
		defer ms.Close()

		// Hold settingsSyncMu read lock (simulating Library.Refresh) and confirm
		// syncByokProfileAfterBackfill waits for exclusive settingsSyncMu write lock.
		ms.settingsSyncMu.RLock()
		done := make(chan struct{})
		go func() {
			ms.syncByokProfileAfterBackfill(creds, 0)
			close(done)
		}()
		select {
		case <-done:
			ms.settingsSyncMu.RUnlock()
			t.Fatal("syncByokProfileAfterBackfill wrote settings.json without waiting for settingsSyncMu")
		case <-time.After(40 * time.Millisecond):
		}
		ms.settingsSyncMu.RUnlock()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("syncByokProfileAfterBackfill did not complete after releasing settingsSyncMu")
		}
	})

	t.Run("public_endpoint_never_receives_props_or_backfill_requests", func(t *testing.T) {
		var outgoing atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				outgoing.Add(1)
				return nil, errors.New("unexpected network call to " + r.URL.String())
			}),
		}
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       "https://api.example.com",
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-public-secret",
			ModelID:       "gpt-4o",
			ContextWindow: 128000,
			KeySaved:      true,
		}
		if err := SaveByokCredentials(stateDir, creds); err != nil {
			t.Fatal(err)
		}
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: client})
		defer ms.Close()

		if updated, failed := ms.backfillByokThinkingControl(t.Context(), creds); updated || failed {
			t.Fatalf("public thinking backfill = (updated=%v, failed=%v), want (false, false)", updated, failed)
		}
		if updated, failed := ms.backfillByokNativeJSONSchema(t.Context(), creds); updated || failed {
			t.Fatalf("public schema backfill = (updated=%v, failed=%v), want (false, false)", updated, failed)
		}
		if outgoing.Load() != 0 {
			t.Fatalf("public endpoint sent %d HTTP requests during backfill, want 0", outgoing.Load())
		}
	})

	t.Run("stale_backfill_failure_from_old_key_does_not_cooldown_new_key", func(t *testing.T) {
		oldProbeEntered := make(chan struct{})
		oldProbeRelease := make(chan struct{})
		var oldProbeOnce sync.Once
		var newKeyHealthy atomic.Bool
		var newKeyPropsCalls atomic.Int32
		var newKeySchemaCalls atomic.Int32

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			switch r.URL.Path {
			case "/props":
				if auth == "Bearer sk-old-bad" {
					oldProbeOnce.Do(func() { close(oldProbeEntered) })
					<-oldProbeRelease
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				newKeyPropsCalls.Add(1)
				if !newKeyHealthy.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"chat_template":"reasoning_effort"}`)
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"model-gen","context_length":65536}]}`)
			case "/v1/chat/completions":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_, hasSchema := body["response_format"]
				if auth == "Bearer sk-old-bad" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if hasSchema {
					newKeySchemaCalls.Add(1)
					if !newKeyHealthy.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"}}]}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer upstream.Close()

		stateDir := t.TempDir()
		oldCreds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       upstream.URL,
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-old-bad",
			ModelID:       "model-gen",
			ContextWindow: 65536,
			KeySaved:      true,
		}
		if err := SaveByokCredentials(stateDir, oldCreds); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
		ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: upstream.Client()})
		ms.now = func() time.Time { return now }
		defer ms.Close()

		// Launch async backfill for old bad key and pause it inside /props.
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-gen"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-oldProbeEntered:
		case <-time.After(3 * time.Second):
			close(oldProbeRelease)
			t.Fatal("timed out waiting for old-key backfill probe")
		}

		// Save a new valid key via Apply while old-key backfill is still in flight.
		// Keep capability probes transiently 503 during Apply so the new key still
		// needs backfill right after Apply.
		if _, err := ms.Apply(t.Context(), ModelSourceApply{
			Mode:    "byok",
			Runtime: "pi",
			Byok: &wire.ByokConfigInput{
				BaseURL:  upstream.URL,
				Path:     "/v1",
				Endpoint: "/chat/completions",
				Protocol: "openai-chat",
				APIKey:   "sk-new-valid",
				ModelID:  "model-gen",
			},
		}); err != nil {
			close(oldProbeRelease)
			t.Fatalf("Apply with new key failed: %v", err)
		}

		// Release the stale old-key backfill so it completes with transientFailure=true.
		close(oldProbeRelease)
		ms.waitByokBackfill()

		// Stale failure from old generation must NOT record cooldown for the new generation.
		ms.mu.Lock()
		cooldownLen := len(ms.byokBackfillCooldown)
		ms.mu.Unlock()
		if cooldownLen != 0 {
			t.Fatalf("stale old-key failure recorded %d cooldown entries for newly applied key", cooldownLen)
		}

		// With zero clock advance, the next turn under the new valid key must
		// backfill immediately and persist its capabilities.
		newKeyHealthy.Store(true)
		propsBefore := newKeyPropsCalls.Load()
		schemaBefore := newKeySchemaCalls.Load()
		if err := ms.EnsureGatewayForModel(t.Context(), "pi", byokPiProviderID+"/model-gen"); err != nil {
			t.Fatal(err)
		}
		ms.waitByokBackfill()
		if newKeyPropsCalls.Load() != propsBefore+1 || newKeySchemaCalls.Load() != schemaBefore+1 {
			t.Fatalf("expected immediate new-key backfill without cooldown: props %d->%d schema %d->%d",
				propsBefore, newKeyPropsCalls.Load(), schemaBefore, newKeySchemaCalls.Load())
		}
		loaded, err := LoadByokCredentials(stateDir)
		if err != nil || loaded == nil ||
			loaded.APIKey != "sk-new-valid" ||
			loaded.ThinkingControl != piThinkingControlReasoningEffortNone ||
			loaded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
			t.Fatalf("loaded new-key credentials = %+v (err=%v)", loaded, err)
		}

		// Calling scheduleByokBackfill with a pre-Apply generation must abort immediately
		// without running another probe or arming cooldown on the newer generation.
		propsBeforeStale := newKeyPropsCalls.Load()
		schemaBeforeStale := newKeySchemaCalls.Load()
		ms.mu.Lock()
		staleGen := ms.byokGeneration - 1
		ms.mu.Unlock()
		ms.scheduleByokBackfill(oldCreds, staleGen)
		ms.waitByokBackfill()
		if newKeyPropsCalls.Load() != propsBeforeStale || newKeySchemaCalls.Load() != schemaBeforeStale {
			t.Fatalf("stale expectedGen triggered probes: props %d->%d schema %d->%d",
				propsBeforeStale, newKeyPropsCalls.Load(), schemaBeforeStale, newKeySchemaCalls.Load())
		}
	})
}

func TestStartupByokMetadataRefreshUpgradesStaleByokJSONAndModelsJSON(t *testing.T) {
	var modelsHits atomic.Int32
	var chatHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			modelsHits.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"Qwen4-35B-A3B","max_model_len":24576,"supported_reasoning_efforts":["none","low","high","xhigh"]}]}`)
		case "/v1/chat/completions":
			chatHits.Add(1)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	// Simulate pre-upgrade stale byok.json missing supported_efforts with default 128K window.
	staleCreds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       srv.URL,
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		ModelID:       "Qwen4-35B-A3B",
		ContextWindow: defaultByokContextWindow,
	}
	if err := SaveByokCredentials(stateDir, staleCreds); err != nil {
		t.Fatal(err)
	}
	piDir, _, err := WriteByokPiProfile(stateDir, staleCreds, srv.URL+"/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
		"model_label":   "Qwen4-35B-A3B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})

	updatedCh := make(chan struct{}, 1)
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		HTTPClient:     srv.Client(),
	})
	defer ms.Close()

	ms.StartStartupByokMetadataRefresh(t.Context(), func() {
		select {
		case updatedCh <- struct{}{}:
		default:
		}
	})
	select {
	case <-updatedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for startup BYOK metadata refresh")
	}

	if chatHits.Load() != 0 {
		t.Fatalf("startup metadata refresh must use read-only GET /models, got %d chat hits", chatHits.Load())
	}
	if modelsHits.Load() != 1 {
		t.Fatalf("modelsHits = %d, want 1", modelsHits.Load())
	}
	reloaded, err := LoadByokCredentials(stateDir)
	if err != nil || reloaded == nil {
		t.Fatalf("LoadByokCredentials = %+v, %v", reloaded, err)
	}
	if reloaded.ContextWindow != 24576 {
		t.Fatalf("refreshed ContextWindow = %d, want 24576", reloaded.ContextWindow)
	}
	if !slices.Equal(reloaded.SupportedEfforts, []string{"none", "low", "high", "xhigh"}) {
		t.Fatalf("refreshed SupportedEfforts = %v, want [none low high xhigh]", reloaded.SupportedEfforts)
	}
	model := readRawPiModelJSON(t, piDir, byokPiProviderID)
	levelMap, ok := model["thinkingLevelMap"].(map[string]any)
	if !ok || levelMap["off"] != "none" || levelMap["medium"] != nil {
		t.Fatalf("refreshed models.json thinkingLevelMap = %#v, want off=none and medium=nil", model["thinkingLevelMap"])
	}
	if got := readManagedPiSettings(piDir).DefaultThinkingLevel; got != "off" {
		t.Fatalf("defaultThinkingLevel = %q, want off", got)
	}

	// ExplicitContextWindow is preserved on subsequent refreshes while SupportedEfforts still updates.
	explicitCreds := *reloaded
	explicitCreds.ContextWindow = 16384
	explicitCreds.ExplicitContextWindow = true
	explicitCreds.SupportedEfforts = nil
	if err := SaveByokCredentials(stateDir, explicitCreds); err != nil {
		t.Fatal(err)
	}
	if !ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected RefreshByokMetadata to refresh missing SupportedEfforts")
	}
	reloadedExplicit, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedExplicit.ContextWindow != 16384 {
		t.Fatalf("explicit ContextWindow overwritten to %d, want 16384", reloadedExplicit.ContextWindow)
	}
	if !slices.Equal(reloadedExplicit.SupportedEfforts, []string{"none", "low", "high", "xhigh"}) {
		t.Fatalf("SupportedEfforts = %v, want [none low high xhigh]", reloadedExplicit.SupportedEfforts)
	}

	// Public/remote BYOK never re-probes on startup even with empty SupportedEfforts;
	// private LAN re-probes only when SupportedEfforts is empty; loopback always qualifies.
	if shouldRefreshByokMetadataOnStartup(ByokCredentials{
		BaseURL: "https://api.openai.com",
	}) {
		t.Fatal("public remote BYOK with empty SupportedEfforts must not re-probe on startup")
	}
	if shouldRefreshByokMetadataOnStartup(ByokCredentials{
		BaseURL:          "https://api.openai.com",
		SupportedEfforts: []string{"low", "medium", "high"},
	}) {
		t.Fatal("public remote BYOK with populated SupportedEfforts must not re-probe on startup")
	}
	if !shouldRefreshByokMetadataOnStartup(ByokCredentials{
		BaseURL: "http://192.168.10.119:8080",
	}) {
		t.Fatal("private LAN BYOK with empty SupportedEfforts should qualify for startup refresh")
	}
	if !shouldRefreshByokMetadataOnStartup(ByokCredentials{
		BaseURL:          "http://192.168.10.119:8080",
		SupportedEfforts: []string{"none", "low", "high"},
	}) {
		t.Fatal("private LAN BYOK with populated SupportedEfforts should still refresh /v1/status and /props on startup")
	}
}

func TestStartupByokMetadataRefreshSkipsRemoteURLsAndInactiveModes(t *testing.T) {
	t.Run("public_remote_url_with_empty_efforts_makes_zero_http_calls", func(t *testing.T) {
		stateDir := t.TempDir()
		remoteCreds := ByokCredentials{
			Schema:        byokCredentialsSchema,
			Protocol:      "openai-chat",
			BaseURL:       "https://api.openai.com",
			Path:          "/v1",
			Endpoint:      "/chat/completions",
			APIKey:        "sk-remote-secret",
			ModelID:       "gpt-4o",
			ContextWindow: defaultByokContextWindow,
		}
		if err := SaveByokCredentials(stateDir, remoteCreds); err != nil {
			t.Fatal(err)
		}
		writeModelSourceJSON(t, stateDir, map[string]any{
			"schema":        modelSourceSchema,
			"mode":          "byok",
			"runtime":       "pi",
			"runtime_model": "localmodels-byok/gpt-4o",
			"gateway_url":   nil,
			"environment":   map[string]string{"PI_CODING_AGENT_DIR": ManagedPiDir(stateDir)},
		})
		var httpCalls atomic.Int32
		ms := NewModelSource(ModelSourceOptions{
			StateDirectory: stateDir,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				httpCalls.Add(1)
				return nil, errors.New("unexpected outbound request")
			})},
		})
		ms.StartStartupByokMetadataRefresh(t.Context(), func() {
			t.Error("unexpected onUpdated callback for public remote BYOK")
		})
		ms.Close()
		if httpCalls.Load() != 0 {
			t.Fatalf("public remote BYOK made %d HTTP calls on startup, want 0", httpCalls.Load())
		}
	})

	for _, mode := range []string{"subscription", "local", "absent"} {
		t.Run("inactive_mode_"+mode+"_makes_zero_http_calls", func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"Qwen4-35B-A3B","max_model_len":24576,"supported_reasoning_efforts":["none","low","high"]}]}`)
			}))
			defer srv.Close()

			stateDir := t.TempDir()
			if err := SaveByokCredentials(stateDir, ByokCredentials{
				Schema:        byokCredentialsSchema,
				Protocol:      "openai-chat",
				BaseURL:       srv.URL,
				Path:          "/v1",
				Endpoint:      "/chat/completions",
				ModelID:       "Qwen4-35B-A3B",
				ContextWindow: defaultByokContextWindow,
			}); err != nil {
				t.Fatal(err)
			}
			if mode != "absent" {
				rt := "claude"
				if mode == "local" {
					rt = "pi"
				}
				writeModelSourceJSON(t, stateDir, map[string]any{
					"schema":        modelSourceSchema,
					"mode":          mode,
					"runtime":       rt,
					"runtime_model": "",
					"gateway_url":   nil,
					"environment":   map[string]string{},
				})
			}
			ms := NewModelSource(ModelSourceOptions{
				StateDirectory: stateDir,
				HTTPClient:     srv.Client(),
			})
			ms.StartStartupByokMetadataRefresh(t.Context(), func() {
				t.Errorf("unexpected onUpdated callback when mode=%s", mode)
			})
			ms.Close()
			if hits.Load() != 0 {
				t.Fatalf("mode=%s made %d HTTP calls on startup, want 0", mode, hits.Load())
			}
		})
	}
}

func TestStartupByokMetadataRefreshUpdatesPolyStrataSlotsAndSchema(t *testing.T) {
	var (
		servingSlots atomic.Int32
		statusHits   atomic.Int32
	)
	servingSlots.Store(8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"Qwen4-35B-A3B","context_window":262144,"supported_reasoning_efforts":["none","low","medium","high","xhigh"]}]}`)
		case "/v1/status":
			statusHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"service":"strata","loaded":true,"concurrency":{"serving":%d,"requested":%d},"structured_output":{"constrained_decoding":false,"stream_buffered":true}}`, servingSlots.Load(), servingSlots.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	staleCreds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          srv.URL,
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		APIKey:           "sk-strata",
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    262144,
		SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
		ProbedSlots:      2,
		NativeJSONSchema: piNativeJSONSchemaSupportedStreaming,
		KeySaved:         true,
	}
	if err := SaveByokCredentials(stateDir, staleCreds); err != nil {
		t.Fatal(err)
	}
	piDir, _, err := WriteByokPiProfile(stateDir, staleCreds, srv.URL+"/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
		"model_label":   "Qwen4-35B-A3B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})

	updatedCh := make(chan struct{}, 1)
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		HTTPClient:     srv.Client(),
	})
	defer ms.Close()

	ms.StartStartupByokMetadataRefresh(t.Context(), func() {
		select {
		case updatedCh <- struct{}{}:
		default:
		}
	})
	select {
	case <-updatedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for startup PolyStrata status refresh")
	}

	if statusHits.Load() < 1 {
		t.Fatalf("statusHits = %d, want >= 1", statusHits.Load())
	}
	reloaded, err := LoadByokCredentials(stateDir)
	if err != nil || reloaded == nil {
		t.Fatalf("LoadByokCredentials = %+v, %v", reloaded, err)
	}
	if reloaded.ProbedSlots != 8 {
		t.Fatalf("refreshed ProbedSlots = %d, want 8", reloaded.ProbedSlots)
	}
	if reloaded.Engine != "polystrata" {
		t.Fatalf("refreshed Engine = %q, want polystrata", reloaded.Engine)
	}
	if reloaded.NativeJSONSchema != piNativeJSONSchemaUnsupported {
		t.Fatalf("refreshed NativeJSONSchema = %q, want %q", reloaded.NativeJSONSchema, piNativeJSONSchemaUnsupported)
	}
	if ms.ByokEngineForModel("localmodels-byok/Qwen4-35B-A3B") != "polystrata" {
		t.Fatalf("ByokEngineForModel = %q, want polystrata", ms.ByokEngineForModel("localmodels-byok/Qwen4-35B-A3B"))
	}
	if got := readManagedPiSettings(piDir).DefaultThinkingLevel; got != "low" {
		t.Fatalf("defaultThinkingLevel for 256K multi-level PolyStrata = %q, want low", got)
	}
}

func TestRefreshByokMetadataPolyStrataBidirectionalSyncAndThinkingHeal(t *testing.T) {
	var (
		propsHits  atomic.Int32
		schemaHits atomic.Int32
		statusBody atomic.Value
	)
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"structured_output": {"constrained_decoding": true, "stream_buffered": false}
	}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"Qwen4-35B-A3B","context_window":262144,"supported_reasoning_efforts":["none","low","medium","high","xhigh"]}]}`)
		case "/v1/status":
			_, _ = io.WriteString(w, statusBody.Load().(string))
		case "/props":
			propsHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/v1/chat/completions":
			schemaHits.Add(1)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	// Start from pre-upgrade PolyStrata poly.10 saved metadata: unsupported schema
	// and ThinkingControl="none" from an older /props 404 probe.
	oldCreds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          srv.URL,
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		APIKey:           "sk-strata",
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    262144,
		SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
		ProbedSlots:      4,
		Engine:           "polystrata",
		ThinkingControl:  piThinkingControlNone,
		NativeJSONSchema: piNativeJSONSchemaUnsupported,
		KeySaved:         true,
	}
	if err := SaveByokCredentials(stateDir, oldCreds); err != nil {
		t.Fatal(err)
	}
	piDir, _, err := WriteByokPiProfile(stateDir, oldCreds, srv.URL+"/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/Qwen4-35B-A3B",
		"model_label":   "Qwen4-35B-A3B",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})

	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		HTTPClient:     srv.Client(),
	})
	defer ms.Close()

	// 1. Upgrade: unsupported -> supported_streaming and ThinkingControl "none" -> "reasoning_effort_none".
	if !ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected RefreshByokMetadata to upgrade PolyStrata NativeJSONSchema and heal ThinkingControl")
	}
	if propsHits.Load() != 0 {
		t.Fatalf("/props hits = %d, want 0", propsHits.Load())
	}
	upgraded, err := LoadByokCredentials(stateDir)
	if err != nil || upgraded == nil {
		t.Fatalf("LoadByokCredentials(upgraded) = %+v, %v", upgraded, err)
	}
	if upgraded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming ||
		upgraded.NativeJSONSchemaProbeVersion != byokNativeJSONSchemaProbeVersion {
		t.Fatalf("upgraded NativeJSONSchema=%q probeVersion=%d, want %q/%d",
			upgraded.NativeJSONSchema, upgraded.NativeJSONSchemaProbeVersion,
			piNativeJSONSchemaSupportedStreaming, byokNativeJSONSchemaProbeVersion)
	}
	if upgraded.ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("healed ThinkingControl = %q, want %q", upgraded.ThinkingControl, piThinkingControlReasoningEffortNone)
	}
	if !ms.SupportsByokNativeJSONSchema("localmodels-byok/Qwen4-35B-A3B", true) ||
		!ms.SupportsByokNativeJSONSchema("localmodels-byok/Qwen4-35B-A3B", false) {
		t.Fatal("expected SupportsByokNativeJSONSchema=true for both streaming and non-streaming after upgrade")
	}
	if !ms.SupportsByokThinkingDisable("localmodels-byok/Qwen4-35B-A3B") ||
		!ms.SupportsByokReasoningEffortControl("localmodels-byok/Qwen4-35B-A3B") {
		t.Fatal("expected BYOK thinking disable and reasoning effort control after ThinkingControl heal")
	}
	// Pi models.json was resynced with off -> "none".
	byokModel := readRawPiModelJSON(t, piDir, byokPiProviderID)
	levelMap, _ := byokModel["thinkingLevelMap"].(map[string]any)
	if gotOff, _ := levelMap["off"].(string); gotOff != "none" {
		t.Fatalf("models.json thinkingLevelMap.off = %#v, want \"none\"", levelMap["off"])
	}

	// Repeating with unchanged live /v1/status is a no-op.
	if ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected second RefreshByokMetadata with unchanged /v1/status to return false")
	}

	// 2. Downgrade: server flips back to constrained_decoding=false -> unsupported.
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"structured_output": {"constrained_decoding": false, "stream_buffered": true}
	}`)
	if !ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected RefreshByokMetadata to downgrade NativeJSONSchema to unsupported")
	}
	downgraded, err := LoadByokCredentials(stateDir)
	if err != nil || downgraded == nil {
		t.Fatalf("LoadByokCredentials(downgraded) = %+v, %v", downgraded, err)
	}
	if downgraded.NativeJSONSchema != piNativeJSONSchemaUnsupported {
		t.Fatalf("downgraded NativeJSONSchema = %q, want %q", downgraded.NativeJSONSchema, piNativeJSONSchemaUnsupported)
	}
	if ms.SupportsByokNativeJSONSchema("localmodels-byok/Qwen4-35B-A3B", false) ||
		ms.SupportsByokNativeJSONSchema("localmodels-byok/Qwen4-35B-A3B", true) {
		t.Fatal("expected SupportsByokNativeJSONSchema=false after downgrade")
	}

	// 2b. Bidirectional thinking_control switch: reasoning_effort_none -> qwen_chat_template -> none.
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"thinking_control": "qwen_chat_template",
		"structured_output": {"constrained_decoding": false, "stream_buffered": true}
	}`)
	if !ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected RefreshByokMetadata to switch ThinkingControl to qwen_chat_template")
	}
	switchedQwen, err := LoadByokCredentials(stateDir)
	if err != nil || switchedQwen == nil || switchedQwen.ThinkingControl != piThinkingControlQwenChatTemplate {
		t.Fatalf("switched ThinkingControl = %+v, %v, want %q", switchedQwen, err, piThinkingControlQwenChatTemplate)
	}
	qwenModel := readRawPiModelJSON(t, piDir, byokPiProviderID)
	compatMap, _ := qwenModel["compat"].(map[string]any)
	if gotFmt, _ := compatMap["thinkingFormat"].(string); gotFmt != "qwen-chat-template" {
		t.Fatalf("models.json compat.thinkingFormat = %#v, want qwen-chat-template", compatMap["thinkingFormat"])
	}

	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"thinking_control": "none",
		"structured_output": {"constrained_decoding": false, "stream_buffered": true}
	}`)
	if !ms.RefreshByokMetadata(t.Context()) {
		t.Fatal("expected RefreshByokMetadata to switch ThinkingControl to none")
	}
	switchedNone, err := LoadByokCredentials(stateDir)
	if err != nil || switchedNone == nil || switchedNone.ThinkingControl != piThinkingControlNone {
		t.Fatalf("switched ThinkingControl(none) = %+v, %v, want %q", switchedNone, err, piThinkingControlNone)
	}
	if ms.SupportsByokThinkingDisable("localmodels-byok/Qwen4-35B-A3B") {
		t.Fatal("expected SupportsByokThinkingDisable=false after /v1/status switched thinking_control to none")
	}
	if propsHits.Load() != 0 {
		t.Fatalf("/props hits after bidirectional thinking switches = %d, want 0", propsHits.Load())
	}

	// 3. Backfill path also adopts supported_streaming from /v1/status without a dummy completion probe.
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"structured_output": {"constrained_decoding": true, "stream_buffered": false}
	}`)
	downgraded.NativeJSONSchema = ""
	downgraded.NativeJSONSchemaProbeVersion = 0
	if err := SaveByokCredentials(stateDir, *downgraded); err != nil {
		t.Fatal(err)
	}
	updated, transient := ms.backfillByokNativeJSONSchema(t.Context(), *downgraded)
	if !updated || transient {
		t.Fatalf("backfillByokNativeJSONSchema = (updated=%v, transient=%v), want (true, false)", updated, transient)
	}
	if schemaHits.Load() != 0 {
		t.Fatalf("backfill ran %d dummy chat schema probes, want 0", schemaHits.Load())
	}
	backfilled, err := LoadByokCredentials(stateDir)
	if err != nil || backfilled == nil || backfilled.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
		t.Fatalf("backfilled creds = %+v, %v", backfilled, err)
	}
}
