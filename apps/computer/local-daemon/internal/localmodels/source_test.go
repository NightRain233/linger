package localmodels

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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func writeModelSourceJSON(t *testing.T, stateDir string, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "model-source.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOverlayEnvironmentSwitchesCleanlyBetweenByokLocalAndSubscription(t *testing.T) {
	stateDir := t.TempDir()
	managedPi := ManagedPiDir(stateDir)
	legacyByokPi := filepath.Join(stateDir, "byok-home", ".pi", "agent")
	for _, dir := range []string{managedPi, legacyByokPi} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	base := map[string]string{
		"HOME":                 "/Users/test",
		"CODEX_HOME":           filepath.Join(stateDir, "byok-home", ".codex"),
		"CLAUDE_CONFIG_DIR":    filepath.Join(stateDir, "gateway-home", ".claude"),
		"PI_CODING_AGENT_DIR":  filepath.Join(stateDir, "gateway-home", ".pi", "agent"),
		"ANTHROPIC_BASE_URL":   "http://shell-gateway.example",
		"ANTHROPIC_AUTH_TOKEN": "shell-token",
	}

	// Without model-source.json, stale managed CODEX_HOME/CLAUDE_CONFIG_DIR
	// overrides are stripped and PI_CODING_AGENT_DIR is always pinned to managed
	// pi-home while personal shell env stays intact for subscription runtimes.
	unchanged := OverlayEnvironment(base, stateDir)
	if unchanged["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("expected managed Pi profile %q, got %v", managedPi, unchanged)
	}
	if _, hasCodex := unchanged["CODEX_HOME"]; hasCodex {
		t.Fatalf("expected stale managed CODEX_HOME stripped, got %v", unchanged)
	}
	if _, hasClaude := unchanged["CLAUDE_CONFIG_DIR"]; hasClaude {
		t.Fatalf("expected stale managed CLAUDE_CONFIG_DIR stripped, got %v", unchanged)
	}

	// Legacy BYOK model-source.json carrying CODEX_HOME/CLAUDE_CONFIG_DIR must
	// NEVER hijack Codex or Claude and must preserve user shell Claude auth env.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/gpt-4o",
		"gateway_url":   nil,
		"environment": map[string]string{
			"CODEX_HOME":          filepath.Join(stateDir, "byok-home", ".codex"),
			"CLAUDE_CONFIG_DIR":   filepath.Join(stateDir, "byok-home", ".claude"),
			"PI_CODING_AGENT_DIR": legacyByokPi,
		},
	})
	byokEnv := OverlayEnvironment(base, stateDir)
	if byokEnv["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("expected unified pi-home Pi profile %q, got %v", managedPi, byokEnv)
	}
	if _, hasCodex := byokEnv["CODEX_HOME"]; hasCodex {
		t.Fatalf("CODEX_HOME must never be injected in BYOK mode, got %v", byokEnv)
	}
	if _, hasClaude := byokEnv["CLAUDE_CONFIG_DIR"]; hasClaude {
		t.Fatalf("CLAUDE_CONFIG_DIR must never be injected in BYOK mode, got %v", byokEnv)
	}
	if byokEnv["ANTHROPIC_BASE_URL"] != "http://shell-gateway.example" || byokEnv["ANTHROPIC_AUTH_TOKEN"] != "shell-token" {
		t.Fatalf("Claude shell auth env must not be stripped in BYOK mode, got %v", byokEnv)
	}

	// Switching to Local mode selects the same unified pi-home/.pi/agent and never hijacks Codex/Claude.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-lib-qwen3-4b/Qwen3-4B",
		"gateway_url":   nil,
		"environment": map[string]string{
			"CODEX_HOME":          filepath.Join(stateDir, "byok-home", ".codex"),
			"PI_CODING_AGENT_DIR": legacyByokPi,
		},
	})
	localEnv := OverlayEnvironment(map[string]string{"HOME": "/Users/test", "PI_CODING_AGENT_DIR": legacyByokPi}, stateDir)
	if localEnv["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("expected unified pi-home Pi profile %q, got %v", managedPi, localEnv)
	}
	if _, hasCodex := localEnv["CODEX_HOME"]; hasCodex {
		t.Fatalf("CODEX_HOME must never be injected in local mode, got %v", localEnv)
	}

	// Switching to Subscription keeps PI_CODING_AGENT_DIR pinned to managed
	// pi-home (never falling back to ~/.pi/agent) while keeping Claude shell env.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "claude",
		"runtime_model": "",
		"gateway_url":   nil,
		"environment":   map[string]string{},
	})
	subEnv := OverlayEnvironment(map[string]string{
		"HOME":                "/Users/test",
		"PI_CODING_AGENT_DIR": "/Users/test/.pi/agent",
		"ANTHROPIC_BASE_URL":  "http://shell-gateway.example",
	}, stateDir)
	if subEnv["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("expected managed PI_CODING_AGENT_DIR %q in subscription mode, got %v", managedPi, subEnv)
	}
	if subEnv["ANTHROPIC_BASE_URL"] != "http://shell-gateway.example" {
		t.Fatalf("expected user's own Claude endpoint kept for subscriptions, got %v", subEnv)
	}

	// While a Computer's default subscription is Claude/Codex, loading a local
	// model into pi-home/.pi/agent/models.json still exposes PI_CODING_AGENT_DIR
	// to Pi without affecting CODEX_HOME or CLAUDE_CONFIG_DIR.
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{{
		Provider:      "localmodels-lib-spark-4b",
		Model:         "Spark-4B",
		PiModel:       "localmodels-lib-spark-4b/Spark-4B",
		Name:          "Spark 4B",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18100/v1",
		ContextTokens: 65536,
	}}, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile: %v", err)
	}
	subWithLocalEnv := OverlayEnvironment(map[string]string{
		"HOME":               "/Users/test",
		"CODEX_HOME":         filepath.Join(stateDir, "byok-home", ".codex"),
		"CLAUDE_CONFIG_DIR":  filepath.Join(stateDir, "gateway-home", ".claude"),
		"ANTHROPIC_BASE_URL": "http://shell-gateway.example",
	}, stateDir)
	if subWithLocalEnv["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("expected managed Pi profile %q when local model is loaded under subscription mode, got %v", managedPi, subWithLocalEnv)
	}
	if _, hasCodex := subWithLocalEnv["CODEX_HOME"]; hasCodex {
		t.Fatalf("CODEX_HOME must remain stripped, got %v", subWithLocalEnv)
	}
	if _, hasClaude := subWithLocalEnv["CLAUDE_CONFIG_DIR"]; hasClaude {
		t.Fatalf("CLAUDE_CONFIG_DIR must remain stripped, got %v", subWithLocalEnv)
	}
	if subWithLocalEnv["ANTHROPIC_BASE_URL"] != "http://shell-gateway.example" {
		t.Fatalf("Claude shell env must remain intact, got %v", subWithLocalEnv)
	}
}

func TestModelSourcePureGoByokAndSubscriptionWorkWithoutLocalmodelsTool(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/responses":
			if r.Header.Get("Authorization") != "Bearer sk-pure-go" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"output":[{"type":"message"}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-5.4","name":"GPT 5.4","context_length":200000}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	appliedCalls := 0
	// Notice Tool is nil: subscription and BYOK require zero Python and zero Bifrost.
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		HTTPClient:     upstream.Client(),
		OnApplied: func(context.Context) map[string][]RuntimeModelOption {
			appliedCalls++
			return map[string][]RuntimeModelOption{
				"pi": {
					{ID: "localmodels-byok/gpt-5.4", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "high"},
				},
				"claude": {
					{ID: "claude-sonnet-4-5", IsDefault: true},
				},
			}
		},
	})
	defer ms.Close()

	initial, err := ms.Status(t.Context())
	if err != nil || initial.Mode != "subscription" || initial.Byok.Configured {
		t.Fatalf("initial Status = %+v, %v", initial, err)
	}

	testRes, err := ms.TestByok(t.Context(), wire.ByokConfigInput{
		BaseURL:  upstream.URL,
		Path:     "/v1",
		Endpoint: "/responses",
		Protocol: "openai-responses",
		APIKey:   "sk-pure-go",
		ModelID:  "gpt-5.4",
	})
	if err != nil || !testRes.Ok || testRes.ContextWindow != 200000 || testRes.ModelID != "gpt-5.4" {
		t.Fatalf("TestByok = %+v, %v", testRes, err)
	}

	listRes, err := ms.ListByokModels(t.Context(), wire.ByokConfigInput{
		BaseURL:  upstream.URL,
		Path:     "/v1",
		Endpoint: "/responses",
		Protocol: "openai-responses",
		APIKey:   "sk-pure-go",
	})
	if err != nil || len(listRes.Models) != 1 || listRes.Models[0].ID != "gpt-5.4" {
		t.Fatalf("ListByokModels = %+v, %v", listRes, err)
	}

	// Legacy runtime "codex" submitted to BYOK normalizes cleanly to bundled Pi.
	status, err := ms.Apply(t.Context(), ModelSourceApply{
		Mode:    "byok",
		Runtime: "codex",
		Byok: &wire.ByokConfigInput{
			BaseURL:  upstream.URL,
			Path:     "/v1",
			Endpoint: "/responses",
			Protocol: "openai-responses",
			APIKey:   "sk-pure-go",
			ModelID:  "gpt-5.4",
		},
	})
	if err != nil {
		t.Fatalf("Apply BYOK error: %v", err)
	}
	if status.Mode != "byok" || status.Runtime != "pi" || status.RuntimeModel != "localmodels-byok/gpt-5.4" ||
		status.ReasoningEffort != "high" || status.GatewayURL != "" || !status.Byok.KeySaved {
		t.Fatalf("unexpected BYOK Apply status: %+v", status)
	}
	if appliedCalls != 1 {
		t.Fatalf("appliedCalls = %d, want 1", appliedCalls)
	}

	// Verify Pi models.json points directly at upstream with openai-responses API.
	rawModels, err := os.ReadFile(filepath.Join(ManagedPiDir(stateDir), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(rawModels, &doc); err != nil {
		t.Fatal(err)
	}
	entry := doc.Providers[byokPiProviderID]
	if entry.BaseURL != upstream.URL+"/v1" || entry.API != "openai-responses" || entry.APIKey != "sk-pure-go" {
		t.Fatalf("unexpected BYOK Pi provider entry: %+v", entry)
	}

	// Switch back to subscription mode without Python.
	subStatus, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "subscription", Runtime: "claude"})
	if err != nil {
		t.Fatalf("Apply subscription error: %v", err)
	}
	if subStatus.Mode != "subscription" || subStatus.Runtime != "claude" || subStatus.RuntimeModel != "claude-sonnet-4-5" {
		t.Fatalf("unexpected subscription status: %+v", subStatus)
	}
	// Saved BYOK summary stays configured so switching back can reuse the saved key.
	if !subStatus.Byok.Configured || !subStatus.Byok.KeySaved {
		t.Fatalf("expected saved BYOK metadata retained, got %+v", subStatus.Byok)
	}
}

func TestModelSourceLocalApplySyncsDirectPiAndUnloadsOnSwitchToSubscription(t *testing.T) {
	fake := newFakeTool(t)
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
		"vision":         false,
		"efforts":        []string{"low", "medium", "high"},
		"default_effort": "medium",
	}
	fake.write("status.json", status(loaded))
	fake.script("unload", fakeScript{
		Lines:       []fakeLine{{Line: resultLine(testModel)}},
		StatusAfter: statusJSON(model(testModel, "idle")),
	})

	library := newLibrary(t, fake, &recorder{}, time.Second)
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: fake.state,
		Tool:           &fake.tool,
		Library:        library,
		Environment:    map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory:   filepath.Join(t.TempDir(), "jobs"),
		OnApplied: func(context.Context) map[string][]RuntimeModelOption {
			return map[string][]RuntimeModelOption{
				"pi": {{ID: "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B", IsDefault: true}},
			}
		},
	})
	defer ms.Close()

	localStatus, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", Runtime: "pi"})
	if err != nil {
		t.Fatalf("Apply local error: %v", err)
	}
	if localStatus.Mode != "local" || localStatus.Runtime != "pi" || localStatus.RuntimeModel != "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B" || localStatus.GatewayURL != "" {
		t.Fatalf("unexpected local status: %+v", localStatus)
	}
	overlay := ReadOverlay(fake.state)
	if overlay == nil || overlay.Environment["PI_CODING_AGENT_DIR"] != ManagedPiDir(fake.state) {
		t.Fatalf("overlay = %+v, want PI_CODING_AGENT_DIR=%q", overlay, ManagedPiDir(fake.state))
	}

	// Switching to subscription unloads the loaded local model automatically.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "subscription", Runtime: "claude"}); err != nil {
		t.Fatalf("Apply subscription error: %v", err)
	}
	if unloads := callsWithPrefix(fake, "unload "); len(unloads) != 1 {
		t.Fatalf("expected 1 unload when switching away from local mode, got %v", unloads)
	}
}

func TestByokAndLocalModelsCoexistInUnifiedPiProfile(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"deepseek/v4.1-flash","context_length":131072}]}`)
	}))
	defer upstream.Close()

	fake := newFakeTool(t)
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
		"vision":         false,
		"efforts":        []string{"low", "medium", "high"},
		"default_effort": "medium",
	}
	fake.write("status.json", status(loaded))

	library := newLibrary(t, fake, &recorder{}, time.Second)
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: fake.state,
		Tool:           &fake.tool,
		Library:        library,
		Environment:    map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory:   filepath.Join(t.TempDir(), "jobs"),
		HTTPClient:     upstream.Client(),
	})
	defer ms.Close()

	// 1. Apply local mode first.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", Runtime: "pi"}); err != nil {
		t.Fatalf("Apply local: %v", err)
	}

	// 2. Configure BYOK: must NOT unload local models and must keep both providers in models.json.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{
		Mode: "byok",
		Byok: &wire.ByokConfigInput{
			BaseURL:  upstream.URL,
			Path:     "/v1",
			Endpoint: "/chat/completions",
			Protocol: "openai-chat",
			APIKey:   "sk-coexist",
			ModelID:  "deepseek/v4.1-flash",
		},
	}); err != nil {
		t.Fatalf("Apply byok: %v", err)
	}
	if unloads := callsWithPrefix(fake, "unload "); len(unloads) != 0 {
		t.Fatalf("saving BYOK must not unload loaded local models, got %v", unloads)
	}

	readModels := func() piModelsFile {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(ManagedPiDir(fake.state), "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc piModelsFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	readSettings := func() piSettingsFile {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(ManagedPiDir(fake.state), "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc piSettingsFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}

	doc := readModels()
	if _, ok := doc.Providers[byokPiProviderID]; !ok {
		t.Fatalf("expected BYOK provider in unified models.json, got %+v", doc.Providers)
	}
	if _, ok := doc.Providers["localmodels-lib-qwen3-4b-q4-k-m"]; !ok {
		t.Fatalf("expected local model provider preserved alongside BYOK, got %+v", doc.Providers)
	}
	if settings := readSettings(); settings.DefaultProvider != byokPiProviderID || settings.DefaultModel != "deepseek/v4.1-flash" {
		t.Fatalf("expected BYOK default in settings.json, got %+v", settings)
	}

	// 3. Background Library.Refresh must preserve the BYOK provider and its default in settings.json.
	library.Refresh(t.Context())
	doc = readModels()
	if _, ok := doc.Providers[byokPiProviderID]; !ok {
		t.Fatalf("Library.Refresh wiped BYOK provider from models.json: %+v", doc.Providers)
	}
	if _, ok := doc.Providers["localmodels-lib-qwen3-4b-q4-k-m"]; !ok {
		t.Fatalf("Library.Refresh missing local model provider: %+v", doc.Providers)
	}
	if settings := readSettings(); settings.DefaultProvider != byokPiProviderID {
		t.Fatalf("Library.Refresh clobbered BYOK default in settings.json: %+v", settings)
	}

	// 4. Switching active default back to local preserves the BYOK provider in models.json.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", Runtime: "pi", LocalModelID: testModel}); err != nil {
		t.Fatalf("Apply local again: %v", err)
	}
	doc = readModels()
	if _, ok := doc.Providers[byokPiProviderID]; !ok {
		t.Fatalf("switching to local wiped BYOK provider from models.json: %+v", doc.Providers)
	}
	if _, ok := doc.Providers["localmodels-lib-qwen3-4b-q4-k-m"]; !ok {
		t.Fatalf("expected local model provider after switch back to local: %+v", doc.Providers)
	}
	if settings := readSettings(); settings.DefaultProvider != "localmodels-lib-qwen3-4b-q4-k-m" {
		t.Fatalf("expected local default in settings.json, got %+v", settings)
	}
}

func TestAgentRuntimeModelPrefersTargetThenCatalogDefault(t *testing.T) {
	catalog := []RuntimeModelOption{
		{ID: "opus", AllowedReasoningEffort: []string{"low", "max"}},
		{ID: "default", IsDefault: true, AllowedReasoningEffort: []string{"medium"}, DefaultReasoningEffort: "medium"},
		{ID: "localmodels-byok/gpt-4o"},
	}
	localCatalog := []RuntimeModelOption{
		{ID: "anthropic/claude-fable-5", IsDefault: true},
		{ID: "localmodels-byok/gpt-4o", IsDefault: true},
		{ID: "localmodels-lib-qwen3-8-27b/Qwen3.8-27B"},
	}
	for _, test := range []struct {
		name, mode, runtime, target string
		catalog                     []RuntimeModelOption
		explicitLocalTarget         bool
		model, effort               string
	}{
		{name: "target offered", mode: "byok", runtime: "pi", target: "localmodels-byok/gpt-4o", catalog: catalog, model: "localmodels-byok/gpt-4o"},
		{name: "byok with none defaults to none even without DefaultReasoningEffort", mode: "byok", runtime: "pi", target: "localmodels-byok/qwen4", catalog: []RuntimeModelOption{{ID: "localmodels-byok/qwen4", AllowedReasoningEffort: []string{"none", "low", "high", "xhigh"}}}, model: "localmodels-byok/qwen4", effort: "none"},
		{name: "byok with none honors explicit DefaultReasoningEffort none", mode: "byok", runtime: "pi", target: "localmodels-byok/qwen4", catalog: []RuntimeModelOption{{ID: "localmodels-byok/qwen4", AllowedReasoningEffort: []string{"none", "low", "high", "xhigh"}, DefaultReasoningEffort: "none"}}, model: "localmodels-byok/qwen4", effort: "none"},
		{name: "byok without none picks lowest preferred effort", mode: "byok", runtime: "pi", target: "localmodels-byok/qwen4", catalog: []RuntimeModelOption{{ID: "localmodels-byok/qwen4", AllowedReasoningEffort: []string{"low", "high", "xhigh"}}}, model: "localmodels-byok/qwen4", effort: "low"},
		{name: "target missing", mode: "byok", runtime: "pi", target: "gone", catalog: catalog, model: "default", effort: "medium"},
		{name: "no target", mode: "byok", runtime: "pi", catalog: catalog, model: "default", effort: "medium"},
		{name: "first allowed effort", mode: "byok", runtime: "pi", target: "opus", catalog: catalog, model: "opus", effort: "low"},
		{name: "no catalog keeps target", mode: "local", runtime: "pi", target: "localmodels-lib-qwen/qwen", model: "localmodels-lib-qwen/qwen"},
		{name: "no catalog no target", mode: "subscription", runtime: "codex", model: "codex-default"},
		{name: "local mode rejects stale byok target and picks direct local model", mode: "local", runtime: "pi", target: "localmodels-byok/gpt-4o", catalog: localCatalog, model: "localmodels-lib-qwen3-8-27b/Qwen3.8-27B"},
		{name: "local mode prefers local model over cloud default", mode: "local", runtime: "pi", target: "", catalog: localCatalog, model: "localmodels-lib-qwen3-8-27b/Qwen3.8-27B"},
		{name: "local mode never falls back to cloud model when no local candidate exists", mode: "local", runtime: "pi", target: "", catalog: []RuntimeModelOption{{ID: "anthropic/claude-fable-5", IsDefault: true}}, model: ""},
		{name: "local mode returns empty instead of pi-default when catalog and target are empty", mode: "local", runtime: "pi", target: "", catalog: nil, model: ""},
		{name: "local mode keeps non-byok local target when catalog only has cloud models", mode: "local", runtime: "pi", target: "localmodels/qwen", catalog: []RuntimeModelOption{{ID: "anthropic/claude-fable-5", IsDefault: true}}, model: "localmodels/qwen"},
		{name: "local mode drops non-local cloud target when catalog has no local model", mode: "local", runtime: "pi", target: "anthropic/claude-fable-5", catalog: []RuntimeModelOption{{ID: "anthropic/claude-fable-5", IsDefault: true}}, model: ""},
		{name: "explicit local target matches requested model in catalog", mode: "local", runtime: "pi", target: "localmodels-library/zeta-27b", catalog: []RuntimeModelOption{{ID: "localmodels-library/alpha-4b", IsDefault: true}, {ID: "localmodels-library/zeta-27b", AllowedReasoningEffort: []string{"low", "medium"}, DefaultReasoningEffort: "medium"}}, explicitLocalTarget: true, model: "localmodels-library/zeta-27b", effort: "medium"},
		{name: "explicit local target refuses fallback to default local model when missing", mode: "local", runtime: "pi", target: "localmodels-library/zeta-27b", catalog: []RuntimeModelOption{{ID: "localmodels-library/alpha-4b", IsDefault: true}}, explicitLocalTarget: true, model: ""},
		{name: "explicit local target refuses empty discovered catalog", mode: "local", runtime: "pi", target: "localmodels-library/zeta-27b", catalog: []RuntimeModelOption{}, explicitLocalTarget: true, model: ""},
		{name: "explicit local target refuses cloud-only discovered catalog", mode: "local", runtime: "pi", target: "localmodels-library/zeta-27b", catalog: []RuntimeModelOption{{ID: "anthropic/claude-fable-5", IsDefault: true}}, explicitLocalTarget: true, model: ""},
		{name: "explicit local target preserves valid target when discovery returned no catalog", mode: "local", runtime: "pi", target: "localmodels-library/zeta-27b", catalog: nil, explicitLocalTarget: true, model: "localmodels-library/zeta-27b"},
		{name: "subscription mode ignores stale byok entry", mode: "subscription", runtime: "claude", target: "localmodels-byok/gpt-4o", catalog: catalog, model: "default", effort: "medium"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, effort := agentRuntimeModel(test.mode, test.runtime, test.target, test.catalog, test.explicitLocalTarget)
			if model != test.model || effort != test.effort {
				t.Fatalf("agentRuntimeModel = %q, %q; want %q, %q", model, effort, test.model, test.effort)
			}
		})
	}
}

func TestGatewayRuntimeFollowsTheManagedProfile(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "runtime", "localmodels", "state")
	env := map[string]string{
		"CODEX_HOME":          filepath.Join(state, "byok-home", ".codex"),
		"CLAUDE_CONFIG_DIR":   filepath.Join(state, "byok-home", ".claude"),
		"PI_CODING_AGENT_DIR": ManagedPiDir(state),
	}
	// Only Pi uses a Daemon-managed profile; Codex, Claude, and Antigravity always return false.
	for runtimeType, want := range map[string]bool{"codex": false, "claude": false, "pi": true, "antigravity": false} {
		if got := GatewayRuntime(env, state, runtimeType); got != want {
			t.Fatalf("GatewayRuntime(%s) = %v, want %v", runtimeType, got, want)
		}
	}
	legacyByokPi := map[string]string{"PI_CODING_AGENT_DIR": filepath.Join(state, "byok-home", ".pi", "agent")}
	if !GatewayRuntime(legacyByokPi, state, "pi") {
		t.Fatalf("GatewayRuntime did not recognize legacy byok-home: %v", legacyByokPi)
	}
	legacyPi := map[string]string{
		"PI_CODING_AGENT_DIR": filepath.Join(root, "user-home", ".local", "share", "localmodels", "tools", "gateway-home", ".pi", "agent"),
	}
	if !GatewayRuntime(legacyPi, state, "pi") {
		t.Fatalf("GatewayRuntime did not recognize legacy gateway-home: %v", legacyPi)
	}
	if GatewayRuntime(env, "", "pi") {
		t.Fatal("empty stateDir has no managed Runtime")
	}
}

func TestModelSourceDefaultTimeoutsLeaveGatewayHeadroom(t *testing.T) {
	ms := NewModelSource(ModelSourceOptions{})
	if ms.statusTimeout >= 45*time.Second {
		t.Fatalf("statusTimeout=%v must leave headroom inside 45s Gateway timeout", ms.statusTimeout)
	}
	if ms.testTimeout >= 45*time.Second {
		t.Fatalf("testTimeout=%v must leave headroom inside 45s Gateway timeout", ms.testTimeout)
	}
	if ms.applyTimeout >= 180*time.Second {
		t.Fatalf("applyTimeout=%v must leave headroom inside 180s Gateway timeout", ms.applyTimeout)
	}

	// Verify onApplied context deadline is bounded inside Apply's total budget.
	stateDir := t.TempDir()
	var onAppliedDeadline time.Time
	started := time.Now()
	bounded := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		StatusTimeout:  40 * time.Second,
		ApplyTimeout:   2 * time.Second,
		OnApplied: func(ctx context.Context) map[string][]RuntimeModelOption {
			onAppliedDeadline, _ = ctx.Deadline()
			return map[string][]RuntimeModelOption{"claude": {{ID: "claude-sonnet-4-5", IsDefault: true}}}
		},
	})
	if _, err := bounded.Apply(t.Context(), ModelSourceApply{Mode: "subscription", Runtime: "claude"}); err != nil {
		t.Fatalf("bounded Apply failed: %v", err)
	}
	if onAppliedDeadline.IsZero() || onAppliedDeadline.After(started.Add(2500*time.Millisecond)) {
		t.Fatalf("onApplied deadline %v exceeded ApplyTimeout bound from %v", onAppliedDeadline, started)
	}
}

func writeTestExecutable(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOverlayRuntimePathsDiscoversHarnessToolsAndVersionOrder(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	piName := executableNames("pi")[0]

	writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "0.9.0", piName))
	piTen := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "0.10.0", piName))
	writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "staging", piName))
	if err := os.MkdirAll(filepath.Join(harness, "tools", "pi", "99.0.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		nonExecDir := filepath.Join(harness, "tools", "pi", "1.0.0")
		if err := os.MkdirAll(nonExecDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nonExecDir, piName), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got := OverlayRuntimePaths(nil, stateDir)
	if got["pi"] != piTen {
		t.Fatalf("OverlayRuntimePaths tools/pi = %q, want %q", got["pi"], piTen)
	}

	piOneOneRC := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.1.0-rc.1", piName))
	if got := OverlayRuntimePaths(nil, stateDir); got["pi"] != piOneOneRC {
		t.Fatalf("OverlayRuntimePaths prerelease = %q, want %q", got["pi"], piOneOneRC)
	}
	piOneOne := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.1.0", piName))
	if got := OverlayRuntimePaths(nil, stateDir); got["pi"] != piOneOne {
		t.Fatalf("OverlayRuntimePaths release = %q, want %q", got["pi"], piOneOne)
	}

	codexName := executableNames("codex")[0]
	writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "2.0.0", codexName))
	binCodex := writeTestExecutable(t, filepath.Join(harness, "bin", codexName))
	if got := OverlayRuntimePaths(nil, stateDir); got["codex"] != binCodex {
		t.Fatalf("OverlayRuntimePaths bin/codex = %q, want %q", got["codex"], binCodex)
	}

	customPi := writeTestExecutable(t, filepath.Join(t.TempDir(), piName))
	if got := OverlayRuntimePaths(map[string]string{"pi": customPi}, stateDir); got["pi"] != customPi {
		t.Fatalf("OverlayRuntimePaths overwrote existing configured pi: %q", got["pi"])
	}
	if got := OverlayRuntimePaths(map[string]string{"pi": filepath.Join(t.TempDir(), "missing", piName)}, stateDir); got["pi"] != piOneOne {
		t.Fatalf("OverlayRuntimePaths did not replace missing configured pi: %q, want %q", got["pi"], piOneOne)
	}
}

func TestResolveRuntimePathsWithBundledRespectsBundledPiVersion(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	piName := executableNames("pi")[0]

	legacyPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.2.0", piName))
	equalPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.5.2", piName))
	binHarnessPi := writeTestExecutable(t, filepath.Join(harness, "bin", piName))
	bundledWrapperPi := writeTestExecutable(t, filepath.Join(home, "runtime", "bundled-pi", "bin", piName))

	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": legacyPi},
	})
	got := ResolveRuntimePathsWithBundled(nil, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("legacy/equal harness pi resolved despite bundled 1.5.2: %+v", got)
	}
	for _, staleConfigured := range []string{legacyPi, equalPi, binHarnessPi, bundledWrapperPi} {
		got = ResolveRuntimePathsWithBundled(map[string]string{"pi": staleConfigured}, stateDir, "1.5.2")
		if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
			t.Fatalf("configured %q leaked into layers despite bundled 1.5.2: %+v", staleConfigured, got)
		}
	}

	appBundledPi := writeTestExecutable(t, filepath.Join(t.TempDir(), "resources", "cli", "computer-tools", "bin", piName))
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": appBundledPi},
	})
	got = ResolveRuntimePathsWithBundled(map[string]string{"pi": appBundledPi}, stateDir, "1.5.2", appBundledPi)
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("app-bundled pi leaked into layers despite bundledPiPaths: %+v", got)
	}

	userPi := writeTestExecutable(t, filepath.Join(t.TempDir(), piName))
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": userPi},
	})
	got = ResolveRuntimePathsWithBundled(nil, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != "" {
		t.Fatalf("user pi in model-source.json must be ignored, got %+v", got)
	}

	newerPi := writeTestExecutable(t, filepath.Join(harness, "tools", "pi", "1.6.0", piName))
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": legacyPi},
	})
	got = ResolveRuntimePathsWithBundled(nil, stateDir, "1.5.2")
	if got.Configured["pi"] != "" || got.Managed["pi"] != newerPi {
		t.Fatalf("newer harness pi = %+v, want Managed[pi]=%q", got, newerPi)
	}

	for _, tc := range []struct {
		exe, bundled, want string
	}{
		{"", "1.5.2", ""},
		{legacyPi, "1.5.2", ""},
		{equalPi, "1.5.2", ""},
		{binHarnessPi, "1.5.2", ""},
		{newerPi, "1.5.2", newerPi},
		{legacyPi, "", legacyPi},
		{userPi, "1.5.2", userPi},
	} {
		if filtered := FilterManagedPiPath(tc.exe, stateDir, tc.bundled); filtered != tc.want {
			t.Fatalf("FilterManagedPiPath(%q, stateDir, %q) = %q, want %q", tc.exe, tc.bundled, filtered, tc.want)
		}
	}
}

func TestResolveRuntimePathsPlacesHarnessSubscriptionRuntimesInManagedLayer(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := HarnessRoot(stateDir)
	codexName := executableNames("codex")[0]
	claudeName := executableNames("claude")[0]
	agyName := executableNames("agy")[0]

	nestedCodex := writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "0.171.0", "package", "vendor", "aarch64-apple-darwin", "bin", codexName))
	harnessClaude := writeTestExecutable(t, filepath.Join(harness, "tools", "claude", "2.1.326", claudeName))
	harnessAgy := writeTestExecutable(t, filepath.Join(harness, "tools", "antigravity", "1.5.20", agyName))

	layers := ResolveRuntimePathsWithBundled(nil, stateDir, "1.5.2")
	if layers.Configured["codex"] != "" || layers.Managed["codex"] != nestedCodex {
		t.Fatalf("codex layers = %+v, want Managed[codex]=%q and empty Configured", layers, nestedCodex)
	}
	if layers.Configured["claude"] != "" || layers.Managed["claude"] != harnessClaude {
		t.Fatalf("claude layers = %+v, want Managed[claude]=%q and empty Configured", layers, harnessClaude)
	}
	if layers.Configured["antigravity"] != "" || layers.Managed["antigravity"] != harnessAgy {
		t.Fatalf("antigravity layers = %+v, want Managed[antigravity]=%q and empty Configured", layers, harnessAgy)
	}

	// Harness paths passed via configured config are demoted to Managed so user PATH upgrades win.
	demoted := ResolveRuntimePathsWithBundled(map[string]string{
		"codex":       nestedCodex,
		"claude":      harnessClaude,
		"antigravity": harnessAgy,
	}, stateDir, "1.5.2")
	if demoted.Configured["codex"] != "" || demoted.Managed["codex"] != nestedCodex {
		t.Fatalf("demoted codex = %+v", demoted)
	}
	if demoted.Configured["antigravity"] != "" || demoted.Managed["antigravity"] != harnessAgy {
		t.Fatalf("demoted antigravity = %+v", demoted)
	}

	// Explicit user paths outside harness stay in Configured.
	customCodex := writeTestExecutable(t, filepath.Join(t.TempDir(), codexName))
	explicit := ResolveRuntimePathsWithBundled(map[string]string{"codex": customCodex}, stateDir, "1.5.2")
	if explicit.Configured["codex"] != customCodex || explicit.Managed["codex"] != nestedCodex {
		t.Fatalf("explicit codex layers = %+v", explicit)
	}

	// Upgrading a harness runtime installs a newer version directory while leaving
	// the older version executable on disk; persisted older harness paths in
	// computer.json or model-source.json must NOT pin the older version.
	upgradedCodex := writeTestExecutable(t, filepath.Join(harness, "tools", "codex", "0.172.0", "package", "vendor", "aarch64-apple-darwin", "bin", codexName))
	if err := WriteModelSourceState(stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "subscription",
		Runtime:      "codex",
		Environment:  map[string]string{},
		RuntimePaths: map[string]string{"codex": nestedCodex},
	}); err != nil {
		t.Fatal(err)
	}
	afterUpgrade := ResolveRuntimePathsWithBundled(map[string]string{"codex": nestedCodex}, stateDir, "1.5.2")
	if afterUpgrade.Configured["codex"] != "" || afterUpgrade.Managed["codex"] != upgradedCodex {
		t.Fatalf("after upgrade layers = %+v, want Managed[codex]=%q", afterUpgrade, upgradedCodex)
	}
}

func TestSanitizeModelSourceMessageRedactsSecretsAndURLQueryStrings(t *testing.T) {
	raw := "Could not reach https://api.example.com/v1/chat?key=opaque-secret-123&mode=test with custom-api-secret and Bearer supersecrettoken."
	got := sanitizeModelSourceMessage(raw, "fallback", "custom-api-secret")
	for _, leaked := range []string{"opaque-secret-123", "custom-api-secret", "supersecrettoken"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("sanitizeModelSourceMessage leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "https://api.example.com/v1/chat?[REDACTED]") {
		t.Fatalf("expected redacted query string in %q", got)
	}
}

func TestSanitizeModelSourceMessageBoundsUTF8BytesOnRuneBoundary(t *testing.T) {
	prefix := "https://api.example.com/v1/chat/completions returned HTTP 429: "
	raw := prefix + strings.Repeat("\u3042", 400)
	got := sanitizeModelSourceMessage(raw, "fallback", "")
	if !strings.HasPrefix(got, prefix) {
		t.Fatalf("got = %q, want prefix %q", got, prefix)
	}
	if len(got) > maxModelSourceMessageBytes {
		t.Fatalf("len(got) = %d bytes, want <= %d", len(got), maxModelSourceMessageBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("got is not valid UTF-8: %q", got)
	}
	if got == prefix {
		t.Fatalf("expected multi-byte detail after prefix, got %q", got)
	}
}

func TestModelSourceLocalModeFailsCleanlyWithoutTool(t *testing.T) {
	ms := NewModelSource(ModelSourceOptions{StateDirectory: t.TempDir()})
	_, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", Runtime: "pi"})
	var msErr *ModelSourceError
	if !errors.As(err, &msErr) || msErr.Code != CodeToolNotInstalled {
		t.Fatalf("Apply(local) without tool = %v, want %s", err, CodeToolNotInstalled)
	}
}

func TestModelSourceApplyVerifiesExplicitLocalModelTarget(t *testing.T) {
	snapshot := &wire.LocalModelsSnapshot{
		Available: true,
		Models: []wire.LocalModel{
			{ID: "alpha-4b:Q4_K_M", State: "loaded", PiModel: "localmodels-library/alpha-4b"},
			{ID: "zeta-27b:IQ3_S", State: "loaded", PiModel: "localmodels-library/zeta-27b"},
		},
	}

	writeLoadedLibrary := func(t *testing.T, ft *fakeTool, zetaPiModel string) {
		t.Helper()
		mAlpha := model("alpha-4b:Q4_K_M", "loaded")
		mAlpha["pi_model"] = "localmodels-library/alpha-4b"
		mAlpha["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18101/v1", "model": "alpha-4b"}
		mZeta := model("zeta-27b:IQ3_S", "loaded")
		mZeta["pi_model"] = zetaPiModel
		mZeta["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18102/v1", "model": "zeta-27b"}
		ft.write("status.json", status(mAlpha, mZeta))
		ft.write("load.json", fakeScript{Exit: 0})
	}

	t.Run("succeeds when applied runtime model matches requested library row and Pi catalog", func(t *testing.T) {
		ft := newFakeTool(t)
		writeLoadedLibrary(t, ft, "localmodels-library/zeta-27b")
		ms := NewModelSource(ModelSourceOptions{
			Tool:            &ft.tool,
			Environment:     map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
			JobDirectory:    filepath.Join(t.TempDir(), "jobs"),
			LibrarySnapshot: func() *wire.LocalModelsSnapshot { return snapshot },
			OnApplied: func(context.Context) map[string][]RuntimeModelOption {
				return map[string][]RuntimeModelOption{
					"pi": {
						{ID: "localmodels-library/alpha-4b", IsDefault: true},
						{ID: "localmodels-library/zeta-27b", AllowedReasoningEffort: []string{"low", "medium"}, DefaultReasoningEffort: "medium"},
					},
				}
			},
		})

		got, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", LocalModelID: "zeta-27b:IQ3_S"})
		if err != nil {
			t.Fatalf("Apply returned unexpected error: %v", err)
		}
		if got.RuntimeModel != "localmodels-library/zeta-27b" || got.ReasoningEffort != "medium" {
			t.Fatalf("Apply status = %+v, want runtime_model=localmodels-library/zeta-27b effort=medium", got)
		}
	})

	t.Run("refuses when applied runtime model disagrees with library snapshot", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		ft := newFakeTool(t)
		writeLoadedLibrary(t, ft, "localmodels-library/alpha-4b")
		ms := NewModelSource(ModelSourceOptions{
			Tool:            &ft.tool,
			Environment:     map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
			JobDirectory:    filepath.Join(t.TempDir(), "jobs"),
			LibrarySnapshot: func() *wire.LocalModelsSnapshot { return snapshot },
			OnApplied: func(context.Context) map[string][]RuntimeModelOption {
				return map[string][]RuntimeModelOption{
					"pi": {
						{ID: "localmodels-library/alpha-4b", IsDefault: true},
						{ID: "localmodels-library/zeta-27b"},
					},
				}
			},
		})

		_, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", LocalModelID: "zeta-27b:IQ3_S"})
		var sourceErr *ModelSourceError
		if !errors.As(err, &sourceErr) || sourceErr.Code != "MODEL_SOURCE_FAILED" || !sourceErr.Retryable {
			t.Fatalf("Apply err = %v (%+v), want retryable MODEL_SOURCE_FAILED", err, sourceErr)
		}
		logText := logs.String()
		for _, want := range []string{`"msg":"model_source.target_mismatch"`, `"requested_model":"zeta-27b:IQ3_S"`, `"expected_runtime_model":"localmodels-library/zeta-27b"`, `"returned_runtime_model":"localmodels-library/alpha-4b"`} {
			if !strings.Contains(logText, want) {
				t.Fatalf("logs missing %s:\n%s", want, logText)
			}
		}
	})

	t.Run("refuses when Pi catalog omits the requested model instead of falling back to default", func(t *testing.T) {
		ft := newFakeTool(t)
		writeLoadedLibrary(t, ft, "localmodels-library/zeta-27b")
		ms := NewModelSource(ModelSourceOptions{
			Tool:            &ft.tool,
			Environment:     map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
			JobDirectory:    filepath.Join(t.TempDir(), "jobs"),
			LibrarySnapshot: func() *wire.LocalModelsSnapshot { return snapshot },
			OnApplied: func(context.Context) map[string][]RuntimeModelOption {
				return map[string][]RuntimeModelOption{
					"pi": {
						{ID: "localmodels-library/alpha-4b", IsDefault: true},
					},
				}
			},
		})

		_, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", LocalModelID: "zeta-27b:IQ3_S"})
		var sourceErr *ModelSourceError
		if !errors.As(err, &sourceErr) || sourceErr.Code != "MODEL_SOURCE_FAILED" || !sourceErr.Retryable {
			t.Fatalf("Apply err = %v (%+v), want retryable MODEL_SOURCE_FAILED", err, sourceErr)
		}
	})

	t.Run("refuses when applied runtime model is non-local", func(t *testing.T) {
		for _, returned := range []string{"anthropic/claude-opus-4-6", "localmodels-byok/gpt-4o"} {
			ft := newFakeTool(t)
			writeLoadedLibrary(t, ft, returned)
			ms := NewModelSource(ModelSourceOptions{
				Tool:            &ft.tool,
				Environment:     map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
				JobDirectory:    filepath.Join(t.TempDir(), "jobs"),
				LibrarySnapshot: func() *wire.LocalModelsSnapshot { return snapshot },
			})

			_, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", LocalModelID: "zeta-27b:IQ3_S"})
			var sourceErr *ModelSourceError
			if !errors.As(err, &sourceErr) || sourceErr.Code != "MODEL_SOURCE_FAILED" {
				t.Fatalf("returned=%q: Apply err = %v (%+v), want MODEL_SOURCE_FAILED", returned, err, sourceErr)
			}
		}
	})
}

func TestPiProfileRepairs0644SettingsAndNormalizesLegacySpecs(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(piDir, "settings.json")
	// Simulate Pi writing settings.json with default 0644 permissions.
	if err := os.WriteFile(settingsPath, []byte(`{"compaction":{"modelOverrides":{"localmodels-lib-qwen3-4b/Qwen3-4B":{"reserveTokens":4096}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	snapshot := wire.LocalModelsSnapshot{
		Available: true,
		Models: []wire.LocalModel{
			{
				ID:            "qwen3-4b:Q4_K_M",
				Name:          "Qwen3 4B",
				State:         "loaded",
				PiModel:       "localmodels-library/localmodels-lib-qwen3-4b/Qwen3-4B",
				ContextTokens: 32768,
				Endpoint:      &wire.LocalModelEndpoint{BaseURL: "http://127.0.0.1:18101/v1"},
			},
			{
				ID:            "gemma3-4b:Q4_K_M",
				Name:          "Gemma 3 4B",
				State:         "loaded",
				PiModel:       "localmodels-library/localmodels-lib-gemma3-4b/Gemma3-4B",
				ContextTokens: 32768,
				Endpoint:      &wire.LocalModelEndpoint{BaseURL: "http://127.0.0.1:18102/v1"},
			},
		},
	}
	specs := specsFromSnapshot(stateDir, snapshot, nil)
	if len(specs) != 2 {
		t.Fatalf("specs count = %d, want 2: %+v", len(specs), specs)
	}
	if _, _, err := SyncLocalPiProfile(stateDir, specs, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile failed on 0644 settings.json: %v", err)
	}
	providers := readManagedPiModels(piDir)
	if _, legacyBad := providers["localmodels-library"]; legacyBad {
		t.Fatalf("models.json must not collapse legacy models under localmodels-library provider: %+v", providers)
	}
	if len(providers["localmodels-lib-qwen3-4b"].Models) != 1 || providers["localmodels-lib-qwen3-4b"].Models[0].ID != "Qwen3-4B" {
		t.Fatalf("qwen provider = %+v", providers["localmodels-lib-qwen3-4b"])
	}
	if len(providers["localmodels-lib-gemma3-4b"].Models) != 1 || providers["localmodels-lib-gemma3-4b"].Models[0].ID != "Gemma3-4B" {
		t.Fatalf("gemma provider = %+v", providers["localmodels-lib-gemma3-4b"])
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("settings.json perm = %o, want 0600", info.Mode().Perm())
		}
	}
	rawSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawSettings), "reserveTokens") {
		t.Fatalf("settings.json lost compaction overrides: %s", rawSettings)
	}
}

func TestOverlayEnvironmentAlwaysPinsManagedPiProfile(t *testing.T) {
	stateDir := t.TempDir()
	managedPi := ManagedPiDir(stateDir)

	// Even with a legacy subscription + pi overlay on disk, OverlayEnvironment
	// keeps PI_CODING_AGENT_DIR pinned to Linger's managed pi-home so Pi never
	// falls back to ~/.pi/agent.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "pi",
		"runtime_model": "",
		"gateway_url":   nil,
		"environment":   map[string]string{},
	})
	envPiSub := OverlayEnvironment(map[string]string{"HOME": "/Users/test", "PI_CODING_AGENT_DIR": "/Users/test/.pi/agent"}, stateDir)
	if envPiSub["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("legacy subscription+pi must still pin managed pi-home %q, got %v", managedPi, envPiSub)
	}
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "claude",
		"runtime_model": "",
		"gateway_url":   nil,
		"environment":   map[string]string{},
	})
	env := OverlayEnvironment(map[string]string{"HOME": "/Users/test"}, stateDir)
	if env["PI_CODING_AGENT_DIR"] != managedPi {
		t.Fatalf("subscription+claude should keep managed pi-home %q, got %v", managedPi, env)
	}
}

func TestWriteByokPiProfileDefaultsThinkingOffAndTightensPermissions(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	if err := os.MkdirAll(piDir, 0o775); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(piDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"compaction":{"modelOverrides":{"localmodels-byok/alpha":{"reserveTokens":2048}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	modelSourcePath := filepath.Join(stateDir, "model-source.json")
	if err := os.WriteFile(modelSourcePath, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stateDir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(piDir, 0o775); err != nil {
			t.Fatal(err)
		}
	}

	creds := ByokCredentials{
		Protocol: "openai-chat", BaseURL: "https://api.example.com", Path: "/v1", Endpoint: "/chat/completions",
		APIKey: "sk-test", ModelID: "alpha", ContextWindow: 128000,
	}
	if _, _, err := WriteByokPiProfile(stateDir, creds, "https://api.example.com/v1", "openai-completions"); err != nil {
		t.Fatalf("WriteByokPiProfile: %v", err)
	}
	if err := WriteModelSourceState(stateDir, storedModelSourceFile{
		Schema: modelSourceSchema, Mode: "byok", Runtime: "pi",
		RuntimeModel: "localmodels-byok/alpha",
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
	}); err != nil {
		t.Fatalf("WriteModelSourceState: %v", err)
	}

	assertThinkingOff := func(label string) {
		t.Helper()
		raw, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc piSettingsFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.DefaultThinkingLevel != "off" {
			t.Fatalf("%s: defaultThinkingLevel = %q, want off", label, doc.DefaultThinkingLevel)
		}
		if !strings.Contains(string(raw), "reserveTokens") {
			t.Fatalf("%s: lost compaction modelOverrides: %s", label, raw)
		}
	}
	assertThinkingOff("WriteByokPiProfile")

	if _, _, err := SyncLocalPiProfile(stateDir, nil, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile BYOK fallback: %v", err)
	}
	assertThinkingOff("SyncLocalPiProfile fallback")

	if runtime.GOOS != "windows" {
		for _, check := range []struct {
			path string
			want os.FileMode
		}{
			{stateDir, 0o700},
			{piDir, 0o700},
			{settingsPath, 0o600},
			{filepath.Join(piDir, "models.json"), 0o600},
			{modelSourcePath, 0o600},
		} {
			info, err := os.Stat(check.path)
			if err != nil {
				t.Fatalf("stat %s: %v", check.path, err)
			}
			if perm := info.Mode().Perm(); perm != check.want {
				t.Fatalf("%s perm = %04o, want %04o", check.path, perm, check.want)
			}
		}
	}
}

func TestRemoveProxyByokPiProviderClearsDanglingDefaultSettings(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	creds := ByokCredentials{
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/custom",
		Endpoint:      "/v2/chat",
		APIKey:        "sk-proxy",
		ModelID:       "gpt-4o",
		ContextWindow: 128000,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	if _, _, err := WriteByokPiProfile(stateDir, creds, "http://127.0.0.1:45123/v1", "openai-completions"); err != nil {
		t.Fatal(err)
	}
	// Seed compaction overrides to confirm clearing defaultProvider preserves them.
	settingsPath := filepath.Join(piDir, "settings.json")
	if err := writePrivateJSON(settingsPath, map[string]any{
		"defaultProvider":      byokPiProviderID,
		"defaultModel":         "gpt-4o",
		"defaultThinkingLevel": "off",
		"compaction":           map[string]any{"modelOverrides": map[string]any{"localmodels-byok/gpt-4o": map[string]any{"reserveTokens": 4096}}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := RemoveProxyByokPiProvider(stateDir); err != nil {
		t.Fatalf("RemoveProxyByokPiProvider: %v", err)
	}
	if providers := readManagedPiModels(piDir); len(providers) != 0 {
		t.Fatalf("expected proxy BYOK provider removed, got %+v", providers)
	}
	settings := readManagedPiSettings(piDir)
	if settings.DefaultProvider != "" || settings.DefaultModel != "" || settings.DefaultThinkingLevel != "" {
		t.Fatalf("expected dangling BYOK defaults cleared in settings.json, got %+v", settings)
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "reserveTokens") {
		t.Fatalf("settings.json lost compaction overrides: %s", raw)
	}
}

func TestOneShotApplyLocalSkipsRedundantLoadWhenAlreadyLoaded(t *testing.T) {
	fake := newFakeTool(t)
	loaded := model(testModel, "loaded")
	loaded["pi_model"] = "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B"
	loaded["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18499/v1"}
	fake.write("status.json", status(loaded))

	ms := NewModelSource(ModelSourceOptions{
		Tool:           &fake.tool,
		StateDirectory: fake.state,
		Environment:    map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory:   filepath.Join(t.TempDir(), "jobs"),
		OneShot:        true,
	})
	defer ms.Close()

	status, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "local", Runtime: "pi", LocalModelID: testModel})
	if err != nil {
		t.Fatalf("one-shot Apply local: %v", err)
	}
	if status.Mode != "local" || status.Runtime != "pi" || status.RuntimeModel != "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B" {
		t.Fatalf("status = %+v, want local/pi/localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B", status)
	}
	if loads := callsWithPrefix(fake, "load "); len(loads) != 0 {
		t.Fatalf("expected one-shot Apply local to skip redundant library load when already loaded, got %v", loads)
	}
}

func TestSyncLocalPiProfileDoesNotHijackLocalDefaultToByokOnUnload(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-lib-qwen-4b/Qwen-4B",
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	if _, _, err := WriteByokPiProfile(stateDir, ByokCredentials{
		Protocol: "openai-chat", BaseURL: "https://api.openai.com", Path: "/v1", Endpoint: "/chat/completions",
		APIKey: "sk-paid", ModelID: "gpt-5.4", ContextWindow: 128000,
	}, "https://api.openai.com/v1", "openai-completions"); err != nil {
		t.Fatal(err)
	}
	spec := DirectPiModelSpec{
		Provider: "localmodels-lib-qwen-4b", Model: "Qwen-4B",
		PiModel: "localmodels-lib-qwen-4b/Qwen-4B", BaseURL: "http://127.0.0.1:18100/v1", ContextTokens: 32768,
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, spec.PiModel); err != nil {
		t.Fatal(err)
	}
	// Unloading all local models while in local mode must NOT fall back default to paid BYOK.
	if _, defaultModel, err := SyncLocalPiProfile(stateDir, nil, ""); err != nil {
		t.Fatal(err)
	} else if defaultModel != "" {
		t.Fatalf("unloaded local mode defaultModel = %q, want empty", defaultModel)
	}
	settingsAfterUnload := readManagedPiSettings(piDir)
	if settingsAfterUnload.DefaultProvider == byokPiProviderID {
		t.Fatalf("local mode unload hijacked default provider to paid BYOK: %+v", settingsAfterUnload)
	}
	// Reloading the local model restores it as default, never leaving BYOK stuck as default.
	if _, defaultModel, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err != nil {
		t.Fatal(err)
	} else if defaultModel != spec.PiModel {
		t.Fatalf("reloaded local mode defaultModel = %q, want %q", defaultModel, spec.PiModel)
	}
	settingsAfterReload := readManagedPiSettings(piDir)
	if settingsAfterReload.DefaultProvider != spec.Provider || settingsAfterReload.DefaultModel != spec.Model {
		t.Fatalf("reloaded settings = %+v, want %s/%s", settingsAfterReload, spec.Provider, spec.Model)
	}
}

func TestSyncLocalPiProfileReturnsKeptNonFirstDefaultModel(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	specA := DirectPiModelSpec{
		Provider: "localmodels-lib-alpha", Model: "Alpha-4B",
		PiModel: "localmodels-lib-alpha/Alpha-4B", BaseURL: "http://127.0.0.1:18100/v1", ContextTokens: 32768,
	}
	specB := DirectPiModelSpec{
		Provider: "localmodels-lib-beta", Model: "Beta-8B",
		PiModel: "localmodels-lib-beta/Beta-8B", BaseURL: "http://127.0.0.1:18101/v1", ContextTokens: 32768,
	}
	if _, got, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{specA, specB}, specB.PiModel, false); err != nil {
		t.Fatal(err)
	} else if got != specB.PiModel {
		t.Fatalf("initial defaultPiModel = %q, want %q", got, specB.PiModel)
	}

	// Re-syncing without a preferred model must preserve B in settings.json AND
	// return B as defaultPiModel (never A at index 0).
	if _, got, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{specA, specB}, "", false); err != nil {
		t.Fatal(err)
	} else if got != specB.PiModel {
		t.Fatalf("kept defaultPiModel = %q, want %q", got, specB.PiModel)
	}
	settings := readManagedPiSettings(piDir)
	if settings.DefaultProvider != specB.Provider || settings.DefaultModel != specB.Model {
		t.Fatalf("settings = %+v, want %s/%s", settings, specB.Provider, specB.Model)
	}
}

func TestSyncByokProviderOnlyNeverHijacksSettingsDefaultWhenNoLocalLoaded(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	creds := ByokCredentials{
		Protocol: "openai-chat", BaseURL: "https://api.openai.com", Path: "/v1", Endpoint: "/chat/completions",
		APIKey: "sk-paid", ModelID: "gpt-5.4", ContextWindow: 128000,
	}
	// Even with empty models.json and no existing settings.json, SyncByokProviderOnly
	// must materialize the BYOK provider without setting defaultProvider to localmodels-byok.
	if _, _, err := SyncByokProviderOnly(stateDir, creds, "https://api.openai.com/v1", "openai-completions"); err != nil {
		t.Fatal(err)
	}
	providers := readManagedPiModels(piDir)
	if _, ok := providers[byokPiProviderID]; !ok {
		t.Fatalf("expected %s in models.json, got %+v", byokPiProviderID, providers)
	}
	settings := readManagedPiSettings(piDir)
	if settings.DefaultProvider == byokPiProviderID {
		t.Fatalf("SyncByokProviderOnly hijacked defaultProvider to paid BYOK: %+v", settings)
	}
}

func TestEnsureGatewayInLocalModeIgnoresCorruptByokCredentials(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "local",
		"runtime":       "pi",
		"runtime_model": "localmodels-lib-qwen-4b/Qwen-4B",
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	if err := os.WriteFile(filepath.Join(stateDir, byokCredentialsFileName), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway in local mode failed on corrupt secondary byok.json: %v", err)
	}
}

func TestWithPiSettingsSyncDrainsMissedSyncAfterApplyLock(t *testing.T) {
	fake := newFakeTool(t)
	loaded := model(testModel, "loaded")
	loaded["pi_model"] = "localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B"
	loaded["endpoint"] = map[string]any{"base_url": "http://127.0.0.1:18555/v1"}
	fake.write("status.json", status(loaded))

	lib := New(Options{
		Tool:         &fake.tool,
		Environment:  map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory: filepath.Join(t.TempDir(), "jobs"),
	})
	defer lib.Close()
	lib.Refresh(t.Context())

	ms := NewModelSource(ModelSourceOptions{
		Tool:           &fake.tool,
		Library:        lib,
		StateDirectory: fake.state,
		Environment:    map[string]string{"LOCALMODELS_FAKE_TOOL": "1"},
		JobDirectory:   filepath.Join(t.TempDir(), "jobs"),
	})
	defer ms.Close()

	// Simulate a Refresh calling WithPiSettingsSync while settingsSyncMu is held for write.
	_, err := ms.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		ranInline := false
		ms.WithPiSettingsSync(func() { ranInline = true })
		if ranInline {
			t.Fatal("expected WithPiSettingsSync to defer while write lock is held")
		}
		return wire.ModelSourceStatus{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	providers := readManagedPiModels(ManagedPiDir(fake.state))
	if _, ok := providers["localmodels-lib-qwen3-4b-q4-k-m"]; !ok {
		t.Fatalf("expected deferred SyncLocalPiProfile to materialize local provider after lock release, got %+v", providers)
	}
}

func TestModelSourceManagedPiDirForPureByokWithoutKit(t *testing.T) {
	stateDir := t.TempDir()
	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		JobDirectory:   t.TempDir(),
	})
	defer ms.Close()

	if got := ms.ManagedPiDirFor("localmodels-byok/vendor/model"); got != "" {
		t.Fatalf("without byok.json, ManagedPiDirFor = %q, want empty", got)
	}
	if err := SaveByokCredentials(stateDir, ByokCredentials{
		BaseURL:  "https://api.example.com",
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-test-byok",
		ModelID:  "vendor/model",
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := ms.ManagedPiDirFor("localmodels-byok/vendor/model"), ManagedPiDir(stateDir); got != want {
		t.Fatalf("ManagedPiDirFor(byok) = %q, want %q", got, want)
	}
	if got := ms.ManagedPiDirFor("localmodels-lib-qwen3-4b/Qwen3-4B"); got != "" {
		t.Fatalf("ManagedPiDirFor(local) on ModelSource = %q, want empty", got)
	}
}

func TestSyncLocalPiProfileQwen4ReasoningEffortsAndDefaults(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	qwen4 := DirectPiModelSpec{
		Provider:      "localmodels-lib-qwen4-35b-a3b",
		Model:         "Qwen4-35B-A3B",
		PiModel:       "localmodels-lib-qwen4-35b-a3b/Qwen4-35B-A3B",
		Name:          "Qwen4 35B A3B",
		BaseURL:       "http://127.0.0.1:18200/v1",
		ContextTokens: 65536,
		Efforts:       []string{"low", "high", "xhigh"},
		DefaultEffort: "",
	}
	other := DirectPiModelSpec{
		Provider:      "localmodels-lib-qwen3-6-35b",
		Model:         "Qwen3.6-35B",
		PiModel:       "localmodels-lib-qwen3-6-35b/Qwen3.6-35B",
		Name:          "Qwen3.6 35B",
		BaseURL:       "http://127.0.0.1:18201/v1",
		ContextTokens: 65536,
		Efforts:       []string{"low", "medium", "high"},
		DefaultEffort: "medium",
	}
	nonThinking := DirectPiModelSpec{
		Provider:      "localmodels-lib-lfm2-5-24b-a2b",
		Model:         "LFM2.5-24B-A2B",
		PiModel:       "localmodels-lib-lfm2-5-24b-a2b/LFM2.5-24B-A2B",
		Name:          "LFM2.5 24B A2B",
		BaseURL:       "http://127.0.0.1:18202/v1",
		ContextTokens: 32768,
	}
	legacyWithNone := DirectPiModelSpec{
		Provider:      "localmodels-lib-legacy-none",
		Model:         "Legacy-None",
		PiModel:       "localmodels-lib-legacy-none/Legacy-None",
		Name:          "Legacy None",
		BaseURL:       "http://127.0.0.1:18203/v1",
		ContextTokens: 65536,
		Efforts:       []string{"none", "low", "high", "xhigh"},
		DefaultEffort: "",
	}

	// Sync with Qwen4 preferred and omitted DefaultEffort: thinking-capable local
	// models without "none" must map "off": null, non-thinking models keep
	// reasoning=false without "off": null, and legacy specs declaring "none"
	// retain "off": "none".
	if _, gotDefault, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{other, qwen4, nonThinking, legacyWithNone}, qwen4.PiModel, false); err != nil {
		t.Fatalf("syncLocalPiProfileWithMode: %v", err)
	} else if gotDefault != qwen4.PiModel {
		t.Fatalf("defaultPiModel = %q, want %q", gotDefault, qwen4.PiModel)
	}

	providers := readManagedPiModels(piDir)
	qwenEntry := providers[qwen4.Provider]
	if len(qwenEntry.Models) != 1 || !qwenEntry.Models[0].Reasoning {
		t.Fatalf("qwen4 models.json entry = %+v", qwenEntry)
	}
	tmap := qwenEntry.Models[0].ThinkingLevelMap
	if offVal, hasOff := tmap["off"]; !hasOff || offVal != nil {
		t.Fatalf("qwen4 thinkingLevelMap[off] = (%v, present=%v), want explicit null", offVal, hasOff)
	}
	if tmap["medium"] != nil || tmap["minimal"] != nil || tmap["max"] != nil {
		t.Fatalf("qwen4 unsupported levels must be null, got %+v", tmap)
	}
	for _, supported := range []string{"low", "high", "xhigh"} {
		if tmap[supported] == nil || *tmap[supported] != supported {
			t.Fatalf("qwen4 thinkingLevelMap[%s] = %v, want %q", supported, tmap[supported], supported)
		}
	}

	// Standard [low, medium, high] thinking local model also disables "off": null
	// and keeps "medium" as its default.
	otherMap := providers[other.Provider].Models[0].ThinkingLevelMap
	if offVal, hasOff := otherMap["off"]; !hasOff || offVal != nil {
		t.Fatalf("other thinking model thinkingLevelMap[off] = (%v, present=%v), want explicit null", offVal, hasOff)
	}

	// Non-thinking local model stays reasoning=false and omits "off" from thinkingLevelMap.
	nonThinkingModel := providers[nonThinking.Provider].Models[0]
	if nonThinkingModel.Reasoning {
		t.Fatalf("non-thinking model reasoning = true, want false: %+v", nonThinkingModel)
	}
	if _, hasOff := nonThinkingModel.ThinkingLevelMap["off"]; hasOff {
		t.Fatalf("non-thinking model should not disable off in thinkingLevelMap: %+v", nonThinkingModel.ThinkingLevelMap)
	}

	// Legacy/custom local spec explicitly declaring "none" maps "off" -> "none".
	legacyMap := providers[legacyWithNone.Provider].Models[0].ThinkingLevelMap
	if legacyMap["off"] == nil || *legacyMap["off"] != "none" {
		t.Fatalf("legacy model thinkingLevelMap[off] = %v, want \"none\"", legacyMap["off"])
	}

	settings := readManagedPiSettings(piDir)
	if settings.DefaultThinkingLevel != "low" {
		t.Fatalf("defaultThinkingLevel = %q, want low", settings.DefaultThinkingLevel)
	}
	if settings.ModelThinkingLevels[qwen4.PiModel] != "low" ||
		settings.ModelThinkingLevels[other.PiModel] != "medium" ||
		settings.ModelThinkingLevels[legacyWithNone.PiModel] != "low" {
		t.Fatalf("modelThinkingLevels = %+v, want qwen4=low, other=medium, legacy=low", settings.ModelThinkingLevels)
	}
	if _, hasNonThinking := settings.ModelThinkingLevels[nonThinking.PiModel]; hasNonThinking {
		t.Fatalf("non-thinking model should not have a modelThinkingLevels entry: %+v", settings.ModelThinkingLevels)
	}

	// specAllowsThinkingLevel rejects "off" and "none" when "none" is omitted,
	// allows "off" (but never "none") when "none" is declared, and rejects all on
	// non-thinking specs.
	if specAllowsThinkingLevel(qwen4.Efforts, "off") || specAllowsThinkingLevel(qwen4.Efforts, "none") {
		t.Fatal("specAllowsThinkingLevel(qwen4, off/none) = true, want false")
	}
	if !specAllowsThinkingLevel(qwen4.Efforts, "low") || !specAllowsThinkingLevel(qwen4.Efforts, "high") || !specAllowsThinkingLevel(qwen4.Efforts, "xhigh") {
		t.Fatal("specAllowsThinkingLevel(qwen4) rejected a declared effort")
	}
	if !specAllowsThinkingLevel(legacyWithNone.Efforts, "off") || specAllowsThinkingLevel(legacyWithNone.Efforts, "none") {
		t.Fatal("specAllowsThinkingLevel(legacyWithNone) must allow Pi token off and reject none")
	}
	if specAllowsThinkingLevel(nonThinking.Efforts, "off") || specAllowsThinkingLevel(nonThinking.Efforts, "low") {
		t.Fatal("specAllowsThinkingLevel(nonThinking) = true, want false")
	}

	// Unsupported default_effort="medium", "off", or "none" on Qwen4 must resolve
	// to "low", and managedPiMatchesLocalSpec must detect stale persisted "off"
	// or "medium" in settings.json and repair them cleanly.
	for _, unsupportedDefault := range []string{"medium", "off", "none"} {
		qwen4Unsupported := qwen4
		qwen4Unsupported.DefaultEffort = unsupportedDefault
		if !managedPiMatchesLocalSpec(stateDir, qwen4Unsupported) {
			t.Fatalf("expected managedPiMatchesLocalSpec == true for unsupported default_effort=%q matching resolved low", unsupportedDefault)
		}
		if got := piDefaultThinkingLevel(qwen4Unsupported.Efforts, qwen4Unsupported.DefaultEffort); got != "low" {
			t.Fatalf("piDefaultThinkingLevel(qwen4, %q) = %q, want low", unsupportedDefault, got)
		}
	}
	for _, staleDefault := range []string{"medium", "off", "none"} {
		if err := writeManagedPiSettings(piDir, piSettingsFile{
			DefaultProvider:      qwen4.Provider,
			DefaultModel:         qwen4.Model,
			DefaultThinkingLevel: staleDefault,
			ModelThinkingLevels: map[string]string{
				"external/model": "high",
				qwen4.PiModel:    staleDefault,
			},
		}); err != nil {
			t.Fatal(err)
		}
		if managedPiMatchesLocalSpec(stateDir, qwen4) {
			t.Fatalf("expected managedPiMatchesLocalSpec == false when settings.json has stale %q default", staleDefault)
		}
		if _, _, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{other, qwen4}, "", false); err != nil {
			t.Fatal(err)
		}
		repaired := readManagedPiSettings(piDir)
		if repaired.DefaultThinkingLevel != "low" {
			t.Fatalf("repaired defaultThinkingLevel from %q = %q, want low", staleDefault, repaired.DefaultThinkingLevel)
		}
		if repaired.ModelThinkingLevels["external/model"] != "high" || repaired.ModelThinkingLevels[qwen4.PiModel] != "low" {
			t.Fatalf("repaired modelThinkingLevels = %+v, want external preserved and qwen4=low", repaired.ModelThinkingLevels)
		}
	}

	// Stale pre-upgrade models.json omitting "off": null on a thinking local model
	// must fail managedPiMatchesLocalSpec and rewrite with explicit "off": null.
	staleModels := readManagedPiModels(piDir)
	delete(staleModels[qwen4.Provider].Models[0].ThinkingLevelMap, "off")
	if err := writePrivateJSON(filepath.Join(piDir, "models.json"), piModelsFile{Providers: staleModels}); err != nil {
		t.Fatal(err)
	}
	if managedPiMatchesLocalSpec(stateDir, qwen4) {
		t.Fatal("expected managedPiMatchesLocalSpec == false when models.json omits off: null")
	}
	if _, _, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{other, qwen4}, "", false); err != nil {
		t.Fatal(err)
	}
	if !managedPiMatchesLocalSpec(stateDir, qwen4) {
		t.Fatal("expected managedPiMatchesLocalSpec == true after rewriting models.json with off: null")
	}
	if offVal, hasOff := readManagedPiModels(piDir)[qwen4.Provider].Models[0].ThinkingLevelMap["off"]; !hasOff || offVal != nil {
		t.Fatalf("upgraded qwen4 thinkingLevelMap[off] = (%v, present=%v), want explicit null", offVal, hasOff)
	}

	// Explicit default_effort="none" writes Pi token "off" only when "none" is declared.
	legacyNone := legacyWithNone
	legacyNone.DefaultEffort = "none"
	if _, _, err := syncLocalPiProfileWithMode(stateDir, []DirectPiModelSpec{legacyNone}, legacyNone.PiModel, false); err != nil {
		t.Fatal(err)
	}
	if got := readManagedPiSettings(piDir).DefaultThinkingLevel; got != "off" {
		t.Fatalf("explicit none on legacy spec defaultThinkingLevel = %q, want off", got)
	}

	// BYOK remains untouched: "off" is omitted from thinkingLevelMap and
	// defaultThinkingLevel remains "off".
	byokStateDir := t.TempDir()
	byokPiDir, _, err := WriteByokPiProfile(byokStateDir, ByokCredentials{
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-byok",
		ModelID:       "remote-model",
		ContextWindow: 131072,
	}, "https://api.example.com/v1", "openai-completions")
	if err != nil {
		t.Fatalf("WriteByokPiProfile: %v", err)
	}
	byokMap := readManagedPiModels(byokPiDir)[byokPiProviderID].Models[0].ThinkingLevelMap
	if _, hasOff := byokMap["off"]; hasOff {
		t.Fatalf("BYOK thinkingLevelMap unexpectedly set off: %+v", byokMap)
	}
	if got := readManagedPiSettings(byokPiDir).DefaultThinkingLevel; got != "off" {
		t.Fatalf("BYOK defaultThinkingLevel = %q, want off", got)
	}
}

func TestResolveLocalSpecAndAgentRuntimeModelQwen4Efforts(t *testing.T) {
	qwen4 := DirectPiModelSpec{
		Provider:      "localmodels-lib-qwen4-35b-a3b",
		Model:         "Qwen4-35B-A3B",
		PiModel:       "localmodels-lib-qwen4-35b-a3b/Qwen4-35B-A3B",
		Efforts:       []string{"low", "high", "xhigh"},
		DefaultEffort: "",
	}
	for requested, want := range map[string]string{
		"":        "low",
		"medium":  "low",
		"minimal": "low",
		"none":    "low",
		"off":     "low",
		"low":     "low",
		"high":    "high",
		"xhigh":   "xhigh",
		"max":     "xhigh",
	} {
		if got := ResolveLocalSpecThinkingLevel(qwen4, requested); got != want {
			t.Fatalf("ResolveLocalSpecThinkingLevel(qwen4, %q) = %q, want %q", requested, got, want)
		}
	}

	// Standard [low, medium, high] local model defaults to "medium" and clamps
	// unsupported "none"/"off" to nearest supported "low".
	standard := DirectPiModelSpec{
		Provider:      "localmodels-lib-qwen3-6-35b",
		Model:         "Qwen3.6-35B",
		PiModel:       "localmodels-lib-qwen3-6-35b/Qwen3.6-35B",
		Efforts:       []string{"low", "medium", "high"},
		DefaultEffort: "",
	}
	for requested, want := range map[string]string{
		"":       "medium",
		"none":   "low",
		"off":    "low",
		"low":    "low",
		"medium": "medium",
		"high":   "high",
		"xhigh":  "high",
	} {
		if got := ResolveLocalSpecThinkingLevel(standard, requested); got != want {
			t.Fatalf("ResolveLocalSpecThinkingLevel(standard, %q) = %q, want %q", requested, got, want)
		}
	}

	// Non-thinking local model leaves thinking level empty for every request.
	nonThinking := DirectPiModelSpec{
		Provider: "localmodels-lib-lfm2-5-24b-a2b",
		Model:    "LFM2.5-24B-A2B",
		PiModel:  "localmodels-lib-lfm2-5-24b-a2b/LFM2.5-24B-A2B",
	}
	for _, requested := range []string{"", "off", "none", "low", "high"} {
		if got := ResolveLocalSpecThinkingLevel(nonThinking, requested); got != "" {
			t.Fatalf("ResolveLocalSpecThinkingLevel(nonThinking, %q) = %q, want empty", requested, got)
		}
	}

	// Legacy/custom local spec declaring "none" preserves "none"/"off".
	legacyWithNone := DirectPiModelSpec{
		Provider:      "localmodels-lib-legacy",
		Model:         "Legacy-Model",
		PiModel:       "localmodels-lib-legacy/Legacy-Model",
		Efforts:       []string{"none", "low", "high", "xhigh"},
		DefaultEffort: "",
	}
	for requested, want := range map[string]string{
		"":       "low",
		"none":   "none",
		"off":    "none",
		"medium": "low",
		"high":   "high",
	} {
		if got := ResolveLocalSpecThinkingLevel(legacyWithNone, requested); got != want {
			t.Fatalf("ResolveLocalSpecThinkingLevel(legacyWithNone, %q) = %q, want %q", requested, got, want)
		}
	}

	// agentRuntimeModel selects "low" for Qwen4 ([low, high, xhigh]) and
	// "medium" for [low, medium, high] when DefaultReasoningEffort is omitted.
	model, effort := agentRuntimeModel("local", "pi", qwen4.PiModel, []RuntimeModelOption{
		{
			ID:                     qwen4.PiModel,
			AllowedReasoningEffort: []string{"low", "high", "xhigh"},
		},
	}, true)
	if model != qwen4.PiModel || effort != "low" {
		t.Fatalf("agentRuntimeModel(qwen4) = (%q, %q), want (%q, \"low\")", model, effort, qwen4.PiModel)
	}
	stdModel, stdEffort := agentRuntimeModel("local", "pi", standard.PiModel, []RuntimeModelOption{
		{
			ID:                     standard.PiModel,
			AllowedReasoningEffort: []string{"low", "medium", "high"},
		},
	}, true)
	if stdModel != standard.PiModel || stdEffort != "medium" {
		t.Fatalf("agentRuntimeModel(standard) = (%q, %q), want (%q, \"medium\")", stdModel, stdEffort, standard.PiModel)
	}

	// Disk fallback with catalog_entry.reasoning_efforts preserves Qwen4 efforts
	// without defaulting to unsupported "medium".
	raw := []byte(`{
		"schema": "localmodels.library.record/v1",
		"id": "qwen4-35b-a3b:Q4_K_M",
		"state": "loaded",
		"pi_model": "localmodels-lib-qwen4-35b-a3b/Qwen4-35B-A3B",
		"catalog_entry": {"reasoning_efforts": ["low", "high", "xhigh"]},
		"plan": {
			"endpoint": {"base_url": "http://127.0.0.1:18200/v1", "model": "Qwen4-35B-A3B"},
			"launch": {"window": 65536}
		}
	}`)
	rec, ok := parseDiskModelRecord(raw)
	if !ok {
		t.Fatal("parseDiskModelRecord failed")
	}
	diskSpec, ok := rec.toDirectPiSpec()
	if !ok {
		t.Fatal("toDirectPiSpec failed")
	}
	if !slices.Equal(diskSpec.Efforts, []string{"low", "high", "xhigh"}) || diskSpec.DefaultEffort != "low" {
		t.Fatalf("diskSpec efforts=%v default=%q, want [low high xhigh] / low", diskSpec.Efforts, diskSpec.DefaultEffort)
	}
}

func TestModelSourceApplyPersistsAndFiltersRuntimePaths(t *testing.T) {
	home := t.TempDir()
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeExec := func(rel ...string) string {
		t.Helper()
		p := filepath.Join(append([]string{home}, rel...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	customCodex := writeExec("custom", "codex")
	customPi := writeExec("custom", "pi")
	customClaude := writeExec("custom", "claude")
	harnessPi := writeExec("runtime", "harness", "tools", "pi", "1.0.0", "pi")
	bundledPi := writeExec("runtime", "bundled-pi", "bin", "pi")
	appBundledPi := writeExec("app", "resources", "cli", "computer-tools", "bin", "pi")

	// Pre-seed model-source.json with one valid non-harness path, one harness
	// path, and one missing path.
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "subscription",
		"runtime":       "claude",
		"runtime_model": "",
		"gateway_url":   nil,
		"environment":   map[string]string{},
		"runtime_paths": map[string]string{
			"codex":  customCodex,
			"pi":     harnessPi,
			"claude": filepath.Join(home, "deleted", "claude"),
		},
	})

	ms := NewModelSource(ModelSourceOptions{
		StateDirectory: stateDir,
		JobDirectory:   t.TempDir(),
	})
	defer ms.Close()

	// 1. Apply subscription with a valid custom claude path: keeps customCodex,
	// persists customClaude, drops harnessPi and missing claude.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{
		Mode:         "subscription",
		Runtime:      "claude",
		RuntimePaths: map[string]string{"claude": customClaude},
	}); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil {
		t.Fatal("expected overlay after Apply 1")
	}
	if overlay.RuntimePaths["codex"] != customCodex || overlay.RuntimePaths["claude"] != customClaude {
		t.Fatalf("unexpected runtime_paths after Apply 1: %+v", overlay.RuntimePaths)
	}
	if _, hasPi := overlay.RuntimePaths["pi"]; hasPi {
		t.Fatalf("harness pi must not be persisted, got %+v", overlay.RuntimePaths)
	}

	// 2. Subscription mode rejects Pi: Pi is only for local models and BYOK.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{
		Mode:         "subscription",
		Runtime:      "pi",
		RuntimePaths: map[string]string{"pi": customPi},
	}); err == nil {
		t.Fatal("expected subscription mode with pi runtime to be rejected")
	}

	// 3. Even when a caller supplies customPi, harnessPi, or bundled Pi paths,
	// runtime_paths["pi"] is never persisted into model-source.json.
	for _, excluded := range []struct {
		name    string
		piPath  string
		bundled []string
	}{
		{name: "custom pi", piPath: customPi},
		{name: "harness pi", piPath: harnessPi},
		{name: "home bundled-pi", piPath: bundledPi},
		{name: "explicit bundled pi", piPath: appBundledPi, bundled: []string{appBundledPi}},
	} {
		t.Run(excluded.name, func(t *testing.T) {
			if _, err := ms.Apply(t.Context(), ModelSourceApply{
				Mode:         "subscription",
				Runtime:      "claude",
				RuntimePaths: map[string]string{"pi": excluded.piPath},
			}); err != nil {
				t.Fatalf("Apply (%s): %v", excluded.name, err)
			}
			got := ReadOverlay(stateDir)
			if _, hasPi := got.RuntimePaths["pi"]; hasPi {
				t.Fatalf("expected %s excluded from runtime_paths, got %+v", excluded.name, got.RuntimePaths)
			}
		})
	}

	// 5. Removing remaining executables omits runtime_paths entirely on next apply.
	_ = os.Remove(customCodex)
	_ = os.Remove(customClaude)
	if _, err := ms.Apply(t.Context(), ModelSourceApply{
		Mode:    "subscription",
		Runtime: "claude",
	}); err != nil {
		t.Fatalf("Apply 5: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "model-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if _, exists := doc["runtime_paths"]; exists {
		t.Fatalf("expected runtime_paths omitted when empty, got %s", string(raw))
	}
}

func TestReadOverlayAndReconcileMigrateLegacySubscriptionPi(t *testing.T) {
	stateDir := t.TempDir()
	if err := WriteModelSourceState(stateDir, storedModelSourceFile{
		Schema:      modelSourceSchema,
		Mode:        "subscription",
		Runtime:     "pi",
		Environment: map[string]string{},
	}); err != nil {
		t.Fatalf("WriteModelSourceState: %v", err)
	}
	overlay := ReadOverlay(stateDir)
	if overlay == nil || overlay.Mode != "subscription" || overlay.Runtime != "claude" || !overlay.NeedsCleanup {
		t.Fatalf("ReadOverlay = %+v, want subscription/claude with NeedsCleanup=true", overlay)
	}
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	status, err := ms.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Mode != "subscription" || status.Runtime != "claude" {
		t.Fatalf("Status = %+v, want subscription/claude", status)
	}
	if !ms.ReconcileOnStartup(t.Context()) {
		t.Fatal("expected ReconcileOnStartup to rewrite legacy subscription+pi state")
	}
	after := ReadOverlay(stateDir)
	if after == nil || after.Mode != "subscription" || after.Runtime != "claude" || after.NeedsCleanup {
		t.Fatalf("after ReconcileOnStartup = %+v, want clean subscription/claude", after)
	}
}

func TestTestByokSkipsExtraBilledSchemaProbeOnPublicOpenAIChat(t *testing.T) {
	var chatCalls atomic.Int32
	var schemaProbeCalls atomic.Int32
	var propsCalls atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := func(status int, contentType, body string) *http.Response {
				h := make(http.Header)
				h.Set("Content-Type", contentType)
				return &http.Response{
					StatusCode: status,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}
			}
			switch r.URL.Path {
			case "/props":
				propsCalls.Add(1)
				return resp(http.StatusNotFound, "application/json", `{"error":"not found"}`), nil
			case "/v1/models":
				return resp(http.StatusOK, "application/json", `{"data":[{"id":"gpt-4o","context_length":128000}]}`), nil
			case "/v1/chat/completions":
				chatCalls.Add(1)
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if _, hasSchema := body["response_format"]; hasSchema {
					schemaProbeCalls.Add(1)
					sse := "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"}}]}\n\ndata: [DONE]\n\n"
					return resp(http.StatusOK, "text/event-stream", sse), nil
				}
				return resp(http.StatusOK, "application/json", `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`), nil
			default:
				return resp(http.StatusNotFound, "application/json", `{"error":"not found"}`), nil
			}
		}),
	}

	stateDir := t.TempDir()
	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir, HTTPClient: client})
	defer ms.Close()

	input := wire.ByokConfigInput{
		BaseURL:  "https://api.example.com",
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-public-billable",
		ModelID:  "gpt-4o",
	}

	// TestByok discards capability fields, so it must send only 1 chat request
	// and never send a second billed response_format probe (nor /props).
	res, err := ms.TestByok(t.Context(), input)
	if err != nil || !res.Ok || res.ModelID != "gpt-4o" || res.ContextWindow != 128000 {
		t.Fatalf("TestByok = (%+v, %v), want ok gpt-4o 128000", res, err)
	}
	if chatCalls.Load() != 1 || schemaProbeCalls.Load() != 0 || propsCalls.Load() != 0 {
		t.Fatalf("TestByok sent chat=%d schema=%d props=%d, want 1/0/0", chatCalls.Load(), schemaProbeCalls.Load(), propsCalls.Load())
	}

	// Apply persists capability records in byok.json, so it probes response_format
	// once and persists NativeJSONSchema while still skipping /props on public hosts.
	if _, err := ms.Apply(t.Context(), ModelSourceApply{Mode: "byok", Runtime: "pi", Byok: &input}); err != nil {
		t.Fatalf("Apply BYOK: %v", err)
	}
	if chatCalls.Load() != 3 || schemaProbeCalls.Load() != 1 || propsCalls.Load() != 0 {
		t.Fatalf("after Apply sent chat=%d schema=%d props=%d, want 3/1/0", chatCalls.Load(), schemaProbeCalls.Load(), propsCalls.Load())
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil || loaded == nil || loaded.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
		t.Fatalf("persisted BYOK credentials = %+v (err=%v), want NativeJSONSchema=%q", loaded, err, piNativeJSONSchemaSupportedStreaming)
	}
}

func TestModelSourceHotPathFileCacheHitAndInvalidation(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          "https://api.example.com",
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		APIKey:           "sk-cache-v1",
		ModelID:          "gpt-4o",
		ContextWindow:    128000,
		ThinkingControl:  piThinkingControlReasoningEffortNone,
		NativeJSONSchema: piNativeJSONSchemaSupportedStreaming,
		KeySaved:         true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	piDir, runtimeModel, err := WriteByokPiProfile(stateDir, creds, "https://api.example.com/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteModelSourceState(stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: runtimeModel,
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
	}); err != nil {
		t.Fatal(err)
	}

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()

	// Warm caches with one interactive BYOK turn.
	if err := ms.EnsureGatewayForModel(t.Context(), "pi", runtimeModel); err != nil {
		t.Fatalf("warm EnsureGatewayForModel: %v", err)
	}
	if ms.ManagedPiDirFor(runtimeModel) != piDir ||
		!ms.SupportsByokReasoningEffortControl(runtimeModel) ||
		!ms.SupportsByokNativeJSONSchema(runtimeModel, true) ||
		ms.GatewayMode("pi") != "byok" {
		t.Fatal("warm hot-path checks returned unexpected results")
	}

	byokLoadsBefore := byokCredentialsCache.loads.Load()
	overlayLoadsBefore := overlayFileCache.loads.Load()
	modelsLoadsBefore := managedPiModelsCache.loads.Load()

	// Repeated concurrent hot-path turns must hit cache with zero disk parses,
	// and mutating returned structs/maps must never race or corrupt the cache.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if err := ms.EnsureGatewayForModel(t.Context(), "pi", runtimeModel); err != nil {
					t.Errorf("EnsureGatewayForModel: %v", err)
				}
				if gotDir := ms.ManagedPiDirFor(runtimeModel); gotDir != piDir {
					t.Errorf("ManagedPiDirFor = %q, want %q", gotDir, piDir)
				}
				if !ms.SupportsByokReasoningEffortControl(runtimeModel) {
					t.Error("SupportsByokReasoningEffortControl = false, want true")
				}
				if !ms.SupportsByokNativeJSONSchema(runtimeModel, true) {
					t.Error("SupportsByokNativeJSONSchema = false, want true")
				}
				if gotMode := ms.GatewayMode("pi"); gotMode != "byok" {
					t.Errorf("GatewayMode = %q, want byok", gotMode)
				}
				c, loadErr := LoadByokCredentials(stateDir)
				if loadErr != nil || c == nil || c.APIKey != "sk-cache-v1" {
					t.Errorf("LoadByokCredentials = (%+v, %v)", c, loadErr)
				} else {
					c.APIKey = "mutated-by-caller"
				}
				ov := ReadOverlay(stateDir)
				if ov == nil || ov.Mode != "byok" {
					t.Errorf("ReadOverlay = %+v", ov)
				} else {
					ov.Environment["PI_CODING_AGENT_DIR"] = "/mutated"
				}
			}
		}()
	}
	wg.Wait()

	if runtime.GOOS != "windows" {
		if got := byokCredentialsCache.loads.Load() - byokLoadsBefore; got != 0 {
			t.Fatalf("hot path performed %d byok.json disk parses, want 0", got)
		}
	}
	if got := overlayFileCache.loads.Load() - overlayLoadsBefore; got != 0 {
		t.Fatalf("hot path performed %d model-source.json disk parses, want 0", got)
	}
	if got := managedPiModelsCache.loads.Load() - modelsLoadsBefore; got != 0 {
		t.Fatalf("hot path performed %d models.json disk parses, want 0", got)
	}

	// 1. In-process write via SaveByokCredentials invalidates immediately.
	creds.APIKey = "sk-cache-v2-updated"
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil || loaded == nil || loaded.APIKey != "sk-cache-v2-updated" {
		t.Fatalf("after SaveByokCredentials = (%+v, %v), want sk-cache-v2-updated", loaded, err)
	}

	// 2. In-process write via WriteModelSourceState invalidates immediately.
	if err := WriteModelSourceState(stateDir, storedModelSourceFile{
		Schema:      modelSourceSchema,
		Mode:        "subscription",
		Runtime:     "claude",
		Environment: map[string]string{},
	}); err != nil {
		t.Fatal(err)
	}
	if ov := ReadOverlay(stateDir); ov == nil || ov.Mode != "subscription" || ov.Runtime != "claude" {
		t.Fatalf("after WriteModelSourceState = %+v, want subscription/claude", ov)
	}

	// 3. External file modification invalidates via mtime+size check.
	byokPath := filepath.Join(stateDir, byokCredentialsFileName)
	extCreds := creds
	extCreds.APIKey = "sk-external-edit-longer-secret"
	rawExt, err := json.Marshal(extCreds)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(byokPath, rawExt, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(byokPath, future, future)
	loaded, err = LoadByokCredentials(stateDir)
	if err != nil || loaded == nil || loaded.APIKey != "sk-external-edit-longer-secret" {
		t.Fatalf("after external byok.json edit = (%+v, %v), want sk-external-edit-longer-secret", loaded, err)
	}

	overlayPath := filepath.Join(stateDir, "model-source.json")
	rawOverlay, err := json.Marshal(storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "local",
		Runtime:      "pi",
		RuntimeModel: "localmodels-lib-demo/demo",
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayPath, rawOverlay, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(overlayPath, future, future)
	if ov := ReadOverlay(stateDir); ov == nil || ov.Mode != "local" || ov.RuntimeModel != "localmodels-lib-demo/demo" {
		t.Fatalf("after external model-source.json edit = %+v, want local", ov)
	}

	// 4. External permission loosening on Unix invalidates and re-tightens to 0600.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(byokPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadByokCredentials(stateDir); err != nil {
			t.Fatalf("LoadByokCredentials after chmod 0644: %v", err)
		}
		info, err := os.Stat(byokPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("byok.json mode after cache invalidation = %#o, want 0600", info.Mode().Perm())
		}
	}

	// 5. External removal invalidates cleanly.
	if err := os.Remove(byokPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(overlayPath); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadByokCredentials(stateDir); err != nil || c != nil {
		t.Fatalf("after removing byok.json = (%+v, %v), want (nil, nil)", c, err)
	}
	if ov := ReadOverlay(stateDir); ov != nil {
		t.Fatalf("after removing model-source.json = %+v, want nil", ov)
	}
}
