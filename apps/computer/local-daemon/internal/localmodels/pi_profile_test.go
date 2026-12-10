package localmodels

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readRawPiModelJSON(t *testing.T, piDir, providerID string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(piDir, "models.json"))
	if err != nil {
		t.Fatalf("read models.json: %v", err)
	}
	var doc struct {
		Providers map[string]struct {
			Models []map[string]any `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal models.json: %v", err)
	}
	provider, ok := doc.Providers[providerID]
	if !ok || len(provider.Models) == 0 {
		t.Fatalf("provider %q missing or empty in models.json: %s", providerID, raw)
	}
	return provider.Models[0]
}

func assertRawCompatSupportsDeveloperRole(t *testing.T, model map[string]any, wantCompat bool, wantSupportsDeveloperRole bool) {
	t.Helper()
	rawCompat, hasCompat := model["compat"]
	if !wantCompat {
		if hasCompat {
			t.Fatalf("model compat = %#v, want omitted", rawCompat)
		}
		return
	}
	if !hasCompat {
		t.Fatalf("model compat omitted, want supportsDeveloperRole=%v", wantSupportsDeveloperRole)
	}
	compatMap, ok := rawCompat.(map[string]any)
	if !ok {
		t.Fatalf("model compat = %T (%#v), want JSON object", rawCompat, rawCompat)
	}
	got, ok := compatMap["supportsDeveloperRole"].(bool)
	if !ok || got != wantSupportsDeveloperRole {
		t.Fatalf("model compat.supportsDeveloperRole = %#v, want %v", compatMap["supportsDeveloperRole"], wantSupportsDeveloperRole)
	}
	if len(compatMap) != 1 {
		t.Fatalf("model compat = %#v, want only supportsDeveloperRole", compatMap)
	}
}

func TestWriteByokPiProfileCompat(t *testing.T) {
	for _, tc := range []struct {
		name       string
		protocol   string
		baseURL    string
		path       string
		endpoint   string
		piBaseURL  string
		piAPI      string
		modelID    string
		wantCompat bool
	}{
		{
			name:       "alibaba bailian openai-completions disables developer role",
			protocol:   "openai-chat",
			baseURL:    "https://dashscope.aliyuncs.com",
			path:       "/compatible-mode/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://dashscope.aliyuncs.com/compatible-mode/v1",
			piAPI:      "openai-completions",
			modelID:    "qwen4-35b-a3b",
			wantCompat: true,
		},
		{
			name:       "third-party openai-compatible provider disables developer role",
			protocol:   "openai-chat",
			baseURL:    "https://api.siliconflow.cn",
			path:       "/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://api.siliconflow.cn/v1",
			piAPI:      "openai-completions",
			modelID:    "Qwen/Qwen3-32B",
			wantCompat: true,
		},
		{
			name:       "loopback self-hosted or path-proxied openai-completions disables developer role",
			protocol:   "openai-chat",
			baseURL:    "http://127.0.0.1:8000",
			path:       "/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "http://127.0.0.1:8000/v1",
			piAPI:      "openai-completions",
			modelID:    "local-qwen",
			wantCompat: true,
		},
		{
			name:       "host spoof containing api.openai.com as prefix disables developer role",
			protocol:   "openai-chat",
			baseURL:    "https://api.openai.com.example.com",
			path:       "/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://api.openai.com.example.com/v1",
			piAPI:      "openai-completions",
			modelID:    "proxy-model",
			wantCompat: true,
		},
		{
			name:       "path containing api.openai.com on third-party host disables developer role",
			protocol:   "openai-chat",
			baseURL:    "https://gateway.example.com",
			path:       "/api.openai.com/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://gateway.example.com/api.openai.com/v1",
			piAPI:      "openai-completions",
			modelID:    "proxy-model",
			wantCompat: true,
		},
		{
			name:       "official openai preserves built-in compat",
			protocol:   "openai-chat",
			baseURL:    "https://api.openai.com",
			path:       "/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://api.openai.com/v1",
			piAPI:      "openai-completions",
			modelID:    "gpt-5",
			wantCompat: false,
		},
		{
			name:       "official openai uppercase with port and trailing dot preserves built-in compat",
			protocol:   "openai-chat",
			baseURL:    "https://API.OPENAI.COM.:443",
			path:       "/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://API.OPENAI.COM.:443/v1",
			piAPI:      "openai-completions",
			modelID:    "o3",
			wantCompat: false,
		},
		{
			name:       "openrouter preserves pi built-in per-model compat",
			protocol:   "openai-chat",
			baseURL:    "https://openrouter.ai",
			path:       "/api/v1",
			endpoint:   "/chat/completions",
			piBaseURL:  "https://openrouter.ai/api/v1",
			piAPI:      "openai-completions",
			modelID:    "openai/o3",
			wantCompat: false,
		},
		{
			name:       "openai-responses omits compat even for third-party host",
			protocol:   "openai-responses",
			baseURL:    "https://dashscope.aliyuncs.com",
			path:       "/compatible-mode/v1",
			endpoint:   "/responses",
			piBaseURL:  "https://dashscope.aliyuncs.com/compatible-mode/v1",
			piAPI:      "openai-responses",
			modelID:    "qwen4-max",
			wantCompat: false,
		},
		{
			name:       "anthropic-messages omits compat",
			protocol:   "anthropic",
			baseURL:    "https://proxy.example.com",
			path:       "/v1",
			endpoint:   "/messages",
			piBaseURL:  "https://proxy.example.com",
			piAPI:      "anthropic-messages",
			modelID:    "claude-sonnet-4-5",
			wantCompat: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			piDir, _, err := WriteByokPiProfile(stateDir, ByokCredentials{
				Protocol:      tc.protocol,
				BaseURL:       tc.baseURL,
				Path:          tc.path,
				Endpoint:      tc.endpoint,
				APIKey:        "sk-test",
				ModelID:       tc.modelID,
				ContextWindow: 131072,
			}, tc.piBaseURL, tc.piAPI)
			if err != nil {
				t.Fatalf("WriteByokPiProfile: %v", err)
			}
			model := readRawPiModelJSON(t, piDir, byokPiProviderID)
			assertRawCompatSupportsDeveloperRole(t, model, tc.wantCompat, false)
		})
	}
}

func TestSyncLocalPiProfileCompatAndByokPreservation(t *testing.T) {
	stateDir := t.TempDir()
	byokCreds := ByokCredentials{
		Protocol:      "openai-chat",
		BaseURL:       "https://dashscope.aliyuncs.com",
		Path:          "/compatible-mode/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-bailian",
		ModelID:       "qwen4-35b-a3b",
		ContextWindow: 131072,
	}
	if _, _, err := WriteByokPiProfile(stateDir, byokCreds, "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai-completions"); err != nil {
		t.Fatalf("WriteByokPiProfile: %v", err)
	}

	specs := []DirectPiModelSpec{
		{
			Provider:      "localmodels-lib-qwen",
			Model:         "qwen3-8b",
			PiModel:       "localmodels-lib-qwen/qwen3-8b",
			Name:          "Qwen3 8B",
			API:           "openai-completions",
			BaseURL:       "http://127.0.0.1:18080/v1",
			ContextTokens: 65536,
			Efforts:       []string{"low", "medium", "high"},
			DefaultEffort: "medium",
		},
		{
			Provider:      "localmodels-lib-default-api",
			Model:         "llama-8b",
			PiModel:       "localmodels-lib-default-api/llama-8b",
			Name:          "Llama 8B",
			BaseURL:       "http://127.0.0.1:18081/v1",
			ContextTokens: 32768,
		},
		{
			Provider:      "localmodels-lib-responses",
			Model:         "resp-model",
			PiModel:       "localmodels-lib-responses/resp-model",
			Name:          "Responses Model",
			API:           "openai-responses",
			BaseURL:       "http://127.0.0.1:18082/v1",
			ContextTokens: 32768,
		},
	}

	piDir, _, err := SyncLocalPiProfile(stateDir, specs, "")
	if err != nil {
		t.Fatalf("SyncLocalPiProfile: %v", err)
	}

	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, "localmodels-lib-qwen"), true, false)
	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, "localmodels-lib-default-api"), true, false)
	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, "localmodels-lib-responses"), false, false)
	// Existing BYOK compat must survive SyncLocalPiProfile round-trip.
	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, byokPiProviderID), true, false)
}

func TestEnsureGatewayRewritesStaleModelsJSONMissingCompat(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://dashscope.aliyuncs.com",
		Path:          "/compatible-mode/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-bailian",
		ModelID:       "qwen4-35b-a3b",
		ContextWindow: 131072,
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
		"runtime_model": "localmodels-byok/qwen4-35b-a3b",
		"model_label":   "qwen4-35b-a3b",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	// Simulate an existing pre-fix models.json entry lacking compat.
	staleEntry := buildByokProviderEntry(creds, "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai-completions")
	staleEntry.Models[0].Compat = nil
	if err := writePrivateJSON(filepath.Join(piDir, "models.json"), piModelsFile{
		Providers: map[string]piProviderEntry{byokPiProviderID: staleEntry},
	}); err != nil {
		t.Fatal(err)
	}

	if managedPiMatchesByok(stateDir, creds, "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai-completions") {
		t.Fatal("managedPiMatchesByok = true for stale models.json missing compat, want false")
	}

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway: %v", err)
	}

	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, byokPiProviderID), true, false)
	if !managedPiMatchesByok(stateDir, creds, "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai-completions") {
		t.Fatal("managedPiMatchesByok = false after EnsureGateway rewrite, want true")
	}
}

func TestManagedPiMatchesLocalSpecDetectsMissingCompat(t *testing.T) {
	stateDir := t.TempDir()
	spec := DirectPiModelSpec{
		Provider:      "localmodels-lib-qwen",
		Model:         "qwen3-8b",
		PiModel:       "localmodels-lib-qwen/qwen3-8b",
		Name:          "Qwen3 8B",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18080/v1",
		ContextTokens: 65536,
		Efforts:       []string{"low", "medium", "high"},
	}
	piDir := ManagedPiDir(stateDir)
	if err := writePrivateJSON(filepath.Join(piDir, "models.json"), piModelsFile{
		Providers: map[string]piProviderEntry{
			spec.Provider: {
				BaseURL: spec.BaseURL,
				API:     spec.API,
				APIKey:  defaultDirectAPIKey,
				Models: []piModelEntry{
					{ID: spec.Model, Name: spec.Name, Reasoning: true},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if managedPiMatchesLocalSpec(stateDir, spec) {
		t.Fatal("managedPiMatchesLocalSpec = true for stale local models.json missing compat, want false")
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile: %v", err)
	}
	assertRawCompatSupportsDeveloperRole(t, readRawPiModelJSON(t, piDir, spec.Provider), true, false)
	if !managedPiMatchesLocalSpec(stateDir, spec) {
		t.Fatal("managedPiMatchesLocalSpec = false after SyncLocalPiProfile, want true")
	}
}

func TestPiMaxTokensDefaultAndTinyContextClamp(t *testing.T) {
	for _, tc := range []struct {
		contextWindow uint64
		want          uint64
	}{
		{contextWindow: 0, want: 16384},
		{contextWindow: 1, want: 1},
		{contextWindow: 1024, want: 512},
		{contextWindow: 4096, want: 2048},
		{contextWindow: 8192, want: 4096},
		{contextWindow: 12288, want: 6144},
		{contextWindow: 16384, want: 8192},
		{contextWindow: 24576, want: 8192},
		{contextWindow: 32768, want: 8192},
		{contextWindow: 65536, want: 16384},
		{contextWindow: 131072, want: 32768},
		{contextWindow: 196608, want: 49152},
		{contextWindow: 262144, want: 65536},
		{contextWindow: 524288, want: 65536},
	} {
		got := piMaxTokens(tc.contextWindow)
		if got != tc.want {
			t.Fatalf("piMaxTokens(%d) = %d, want %d", tc.contextWindow, got, tc.want)
		}
		if tc.contextWindow >= 2 && got > tc.contextWindow/2 {
			t.Fatalf("piMaxTokens(%d) = %d exceeds half of contextWindow", tc.contextWindow, got)
		}
	}
}

func TestManagedPiProfileUpgradesLegacyMaxTokensAndPreservesOverridesAndByok(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")

	spec24k := DirectPiModelSpec{
		Provider:      "localmodels-lib-inkling",
		Model:         "Inkling-2-Mini-UD-Q4_K_M",
		PiModel:       "localmodels-lib-inkling/Inkling-2-Mini-UD-Q4_K_M",
		Name:          "Inkling 2 Mini",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18199/v1",
		ContextTokens: 24576,
		Vision:        true,
		Efforts:       []string{"low", "medium", "high"},
		DefaultEffort: "medium",
	}
	specManual := DirectPiModelSpec{
		Provider:      "localmodels-lib-custom-cap",
		Model:         "qwen-custom",
		PiModel:       "localmodels-lib-custom-cap/qwen-custom",
		Name:          "Qwen Custom",
		API:           "openai-completions",
		BaseURL:       "http://127.0.0.1:18200/v1",
		ContextTokens: 24576,
		Efforts:       []string{"low", "medium"},
		DefaultEffort: "low",
	}

	seedJSON := `{
  "providers": {
    "localmodels-lib-inkling": {
      "baseUrl": "http://127.0.0.1:18199/v1",
      "api": "openai-completions",
      "apiKey": "localmodels-direct",
      "headers": {"Connection": "close", "X-User-Header": "keep-header"},
      "modelOverrides": {"Inkling-2-Mini-UD-Q4_K_M": {"samplingParams": {"temperature": 0.2}}},
      "models": [{
        "id": "Inkling-2-Mini-UD-Q4_K_M",
        "name": "Inkling 2 Mini",
        "reasoning": true,
        "thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": "medium", "high": "high", "xhigh": null, "max": null},
        "input": ["text", "image"],
        "contextWindow": 24576,
        "maxTokens": 4096,
        "customModelNote": "keep-model-note",
        "compat": {"supportsDeveloperRole": false}
      }]
    },
    "localmodels-lib-custom-cap": {
      "baseUrl": "http://127.0.0.1:18200/v1",
      "api": "openai-completions",
      "apiKey": "localmodels-direct",
      "headers": {"Connection": "close"},
      "models": [{
        "id": "qwen-custom",
        "name": "Qwen Custom",
        "reasoning": true,
        "thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": "medium", "high": null, "xhigh": null, "max": null},
        "input": ["text"],
        "contextWindow": 24576,
        "maxTokens": 5120,
        "compat": {"supportsDeveloperRole": false}
      }]
    },
    "localmodels-byok": {
      "baseUrl": "https://api.example.com/v1",
      "api": "openai-completions",
      "apiKey": "sk-remote",
      "modelOverrides": {"remote-24k": {"samplingParams": {"top_p": 0.95}}},
      "models": [{
        "id": "remote-24k",
        "name": "remote-24k",
        "reasoning": true,
        "input": ["text", "image"],
        "contextWindow": 24576,
        "maxTokens": 6144,
        "compat": {"supportsDeveloperRole": false}
      }]
    },
    "ollama-user": {
      "baseUrl": "http://127.0.0.1:11434/v1",
      "api": "openai-completions",
      "apiKey": "ollama",
      "customTag": "keep-me",
      "models": [{"id": "llama3.2", "contextWindow": 16384, "maxTokens": 2048}]
    }
  }
}`
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, []byte(seedJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedPiSettings(piDir, piSettingsFile{
		DefaultProvider:      spec24k.Provider,
		DefaultModel:         spec24k.Model,
		DefaultThinkingLevel: "medium",
		ModelThinkingLevels: map[string]string{
			spec24k.PiModel:    "medium",
			specManual.PiModel: "low",
		},
	}); err != nil {
		t.Fatal(err)
	}

	if managedPiMatchesLocalSpec(stateDir, spec24k) {
		t.Fatal("managedPiMatchesLocalSpec = true on stale maxTokens=4096 entry, want false")
	}
	if !managedPiMatchesLocalSpec(stateDir, specManual) {
		t.Fatal("managedPiMatchesLocalSpec = false on valid manual maxTokens=5120 override, want true")
	}

	// Increase specManual contextWindow from 24576 to 32768; manual maxTokens=5120 must survive.
	specManual32k := specManual
	specManual32k.ContextTokens = 32768
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec24k, specManual32k}, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile: %v", err)
	}

	inklingModel := readRawPiModelJSON(t, piDir, spec24k.Provider)
	if got := inklingModel["maxTokens"]; got != float64(8192) {
		t.Fatalf("upgraded Inkling maxTokens = %v, want 8192", got)
	}
	if got := inklingModel["customModelNote"]; got != "keep-model-note" {
		t.Fatalf("custom model field lost during upgrade: %#v", inklingModel)
	}
	manualModel := readRawPiModelJSON(t, piDir, specManual32k.Provider)
	if got := manualModel["maxTokens"]; got != float64(5120) {
		t.Fatalf("manual maxTokens=5120 reset across contextWindow 24576->32768: got %v, want 5120", got)
	}
	if got := manualModel["contextWindow"]; got != float64(32768) {
		t.Fatalf("manual model contextWindow = %v, want 32768", got)
	}
	// Remote BYOK model maxTokens=6144 must NOT be touched by local sync.
	byokModel := readRawPiModelJSON(t, piDir, byokPiProviderID)
	if got := byokModel["maxTokens"]; got != float64(6144) {
		t.Fatalf("remote BYOK maxTokens mutated by local sync: got %v, want 6144", got)
	}

	rawAfter, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	var rawDoc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(rawAfter, &rawDoc); err != nil {
		t.Fatal(err)
	}
	overrides, ok := rawDoc.Providers[spec24k.Provider]["modelOverrides"].(map[string]any)
	inklingOverride, _ := overrides["Inkling-2-Mini-UD-Q4_K_M"].(map[string]any)
	samplingOverride, _ := inklingOverride["samplingParams"].(map[string]any)
	if !ok || samplingOverride["temperature"] != float64(0.2) {
		t.Fatalf("managed provider lost modelOverrides: %#v", rawDoc.Providers[spec24k.Provider])
	}
	if headers, ok := rawDoc.Providers[spec24k.Provider]["headers"].(map[string]any); !ok || headers["X-User-Header"] != "keep-header" {
		t.Fatalf("managed provider headers lost user header: %#v", rawDoc.Providers[spec24k.Provider]["headers"])
	} else if _, hasConn := headers["Connection"]; hasConn {
		t.Fatalf("managed provider unexpectedly forced Connection header: %#v", headers)
	}
	if gotTag := rawDoc.Providers["ollama-user"]["customTag"]; gotTag != "keep-me" {
		t.Fatalf("custom user provider lost customTag: %#v", rawDoc.Providers["ollama-user"])
	}

	// WriteByokPiProfile must keep BYOK 24k default at 6144 while preserving BYOK modelOverrides.
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-remote",
		ModelID:       "remote-24k",
		ContextWindow: 24576,
		KeySaved:      true,
	}
	if _, _, err := WriteByokPiProfile(stateDir, creds, "https://api.example.com/v1", "openai-completions"); err != nil {
		t.Fatalf("WriteByokPiProfile: %v", err)
	}
	if got := readRawPiModelJSON(t, piDir, byokPiProviderID)["maxTokens"]; got != float64(6144) {
		t.Fatalf("BYOK 24k maxTokens = %v, want 6144", got)
	}
	if !managedPiMatchesByok(stateDir, creds, "https://api.example.com/v1", "openai-completions") {
		t.Fatal("managedPiMatchesByok = false after WriteByokPiProfile")
	}
	rawAfterByok, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	var byokRawDoc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(rawAfterByok, &byokRawDoc); err != nil {
		t.Fatal(err)
	}
	byokOverrides, _ := byokRawDoc.Providers[byokPiProviderID]["modelOverrides"].(map[string]any)
	remoteOverride, _ := byokOverrides["remote-24k"].(map[string]any)
	remoteSampling, _ := remoteOverride["samplingParams"].(map[string]any)
	if remoteSampling["top_p"] != float64(0.95) {
		t.Fatalf("BYOK modelOverrides lost after WriteByokPiProfile: %#v", byokRawDoc.Providers[byokPiProviderID])
	}
}

func TestSyncLocalPiProfilePreservesOversizedAndCorruptedModelsJSON(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := DirectPiModelSpec{
		Provider:      "localmodels-lib-inkling",
		Model:         "Inkling-2-Mini-UD-Q4_K_M",
		PiModel:       "localmodels-lib-inkling/Inkling-2-Mini-UD-Q4_K_M",
		BaseURL:       "http://127.0.0.1:18199/v1",
		ContextTokens: 24576,
	}
	creds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-test",
		ModelID:       "byok-24k",
		ContextWindow: 24576,
		KeySaved:      true,
	}

	// 1. Valid >512 KiB models.json (513 KiB) must not be truncated or overwritten.
	padding := strings.Repeat("a", 513*1024)
	oversized := `{"providers":{"custom-user":{"baseUrl":"http://127.0.0.1:11434/v1","api":"openai-completions","apiKey":"ollama","pad":"` + padding + `","models":[{"id":"m1"}]}}}`
	if err := os.WriteFile(modelsPath, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err == nil {
		t.Fatal("SyncLocalPiProfile succeeded on >512 KiB models.json, want error")
	}
	if _, _, err := WriteByokPiProfile(stateDir, creds, "https://api.example.com/v1", "openai-completions"); err == nil {
		t.Fatal("WriteByokPiProfile succeeded on >512 KiB models.json, want error")
	}
	if err := RemoveProxyByokPiProvider(stateDir); err == nil {
		t.Fatal("RemoveProxyByokPiProvider succeeded on >512 KiB models.json, want error")
	}
	gotOversized, err := os.ReadFile(modelsPath)
	if err != nil || string(gotOversized) != oversized {
		t.Fatalf("oversized models.json was modified (len=%d, want %d)", len(gotOversized), len(oversized))
	}

	// 2. Corrupted JSON must fail closed and preserve exact original bytes.
	corrupted := `{"providers":{"custom-user":{"models":[`
	if err := os.WriteFile(modelsPath, []byte(corrupted), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err == nil {
		t.Fatal("SyncLocalPiProfile succeeded on corrupted models.json, want error")
	}
	gotCorrupted, err := os.ReadFile(modelsPath)
	if err != nil || string(gotCorrupted) != corrupted {
		t.Fatalf("corrupted models.json was overwritten: %q", string(gotCorrupted))
	}
}

func TestEnsureDiskPiProfileSyncedConcurrentUpsertPreservesOtherLoadedModels(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}

	specA := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-a",
		Model:         "model-a",
		PiModel:       "localmodels-lib-model-a/model-a",
		BaseURL:       "http://127.0.0.1:18101/v1",
		ContextTokens: 24576,
		Efforts:       []string{"low", "medium"},
		DefaultEffort: "low",
	}
	specB := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-b",
		Model:         "model-b",
		PiModel:       "localmodels-lib-model-b/model-b",
		BaseURL:       "http://127.0.0.1:18102/v1",
		ContextTokens: 32768,
		Efforts:       []string{"low", "high"},
		DefaultEffort: "high",
	}

	// Seed models.json with stale maxTokens=4096 for model A so EnsureLoaded(A) triggers an upgrade.
	staleSeed := `{
  "providers": {
    "localmodels-lib-model-a": {
      "baseUrl": "http://127.0.0.1:18101/v1",
      "api": "openai-completions",
      "apiKey": "localmodels-direct",
      "headers": {"Connection": "close"},
      "models": [{
        "id": "model-a",
        "name": "model-a",
        "reasoning": true,
        "thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": "medium", "high": null, "xhigh": null, "max": null},
        "input": ["text"],
        "contextWindow": 24576,
        "maxTokens": 4096,
        "compat": {"supportsDeveloperRole": false}
      }]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(staleSeed), 0o600); err != nil {
		t.Fatal(err)
	}

	enteredSync := make(chan struct{})
	releaseSync := make(chan struct{})
	lib := &Library{
		toolHandle:  NewToolHandle(&Tool{StateDirectory: stateDir}),
		diskEngines: make(map[string]string),
		healthURLs:  make(map[string]cachedHealthEndpoint),
		withPiSettingsSync: func(fn func()) {
			close(enteredSync)
			<-releaseSync
			fn()
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, gen := lib.stopState()
		lib.ensureDiskPiProfileSynced(nil, specA, gen)
	}()

	<-enteredSync
	// While EnsureLoaded(A) is paused holding only {A}, another sync records {A, B}.
	lib.mu.Lock()
	lib.specs = []DirectPiModelSpec{specA, specB}
	lib.specGen++
	lib.mu.Unlock()
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{specA, specB}, specB.PiModel); err != nil {
		t.Fatalf("concurrent SyncLocalPiProfile({A,B}): %v", err)
	}
	close(releaseSync)
	<-done

	providers := readManagedPiModels(piDir)
	if _, hasA := providers[specA.Provider]; !hasA {
		t.Fatalf("provider A missing after concurrent upsert: %+v", providers)
	}
	if _, hasB := providers[specB.Provider]; !hasB {
		t.Fatalf("provider B deleted by stale EnsureLoaded(A) upsert: %+v", providers)
	}
	if gotA := providers[specA.Provider].Models[0].MaxTokens; gotA != 8192 {
		t.Fatalf("model A maxTokens = %d, want 8192", gotA)
	}
	if gotB := providers[specB.Provider].Models[0].MaxTokens; gotB != 8192 {
		t.Fatalf("model B maxTokens = %d, want 8192", gotB)
	}
	settings := readManagedPiSettings(piDir)
	if settings.ModelThinkingLevels[specB.PiModel] != "high" {
		t.Fatalf("model B thinking level lost during concurrent A upsert: %+v", settings.ModelThinkingLevels)
	}
}

func TestWriteByokPiProfileIsolatesHeadersAcrossEndpointSwitch(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}

	seedOldEndpoint := `{
  "providers": {
    "localmodels-byok": {
      "baseUrl": "https://old.example.com/v1",
      "api": "openai-completions",
      "apiKey": "sk-old",
      "authHeader": false,
      "headers": {
        "Authorization": "Bearer old-endpoint-token",
        "X-Custom-Auth": "old-gateway-secret"
      },
      "modelOverrides": {
        "byok-model": {
          "headers": {"X-Override-Secret": "old-override-token"},
          "samplingParams": {"temperature": 0.1}
        }
      },
      "models": [{
        "id": "byok-model",
        "name": "byok-model",
        "baseUrl": "https://old.example.com/v1",
        "headers": {"X-Model-Secret": "old-model-token"},
        "input": ["text"],
        "contextWindow": 65536,
        "maxTokens": 16384
      }]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(seedOldEndpoint), 0o600); err != nil {
		t.Fatal(err)
	}

	newCreds := ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://new.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-new",
		ModelID:       "byok-model",
		ContextWindow: 65536,
		KeySaved:      true,
	}
	if _, _, err := WriteByokPiProfile(stateDir, newCreds, "https://new.example.com/v1", "openai-completions"); err != nil {
		t.Fatalf("WriteByokPiProfile switch endpoint: %v", err)
	}

	rawSwitched, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	switchedText := string(rawSwitched)
	for _, leaked := range []string{"old-endpoint-token", "old-gateway-secret", "old-override-token", "old-model-token", "old.example.com", "authHeader"} {
		if strings.Contains(switchedText, leaked) {
			t.Fatalf("endpoint switch leaked %q into new models.json:\n%s", leaked, switchedText)
		}
	}

	var doc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(rawSwitched, &doc); err != nil {
		t.Fatal(err)
	}
	byokProv := doc.Providers[byokPiProviderID]
	if _, hasHeaders := byokProv["headers"]; hasHeaders {
		t.Fatalf("expected provider headers cleared on endpoint switch, got %#v", byokProv["headers"])
	}
	ov, _ := byokProv["modelOverrides"].(map[string]any)
	modelOv, _ := ov["byok-model"].(map[string]any)
	sampling, _ := modelOv["samplingParams"].(map[string]any)
	if sampling["temperature"] != float64(0.1) {
		t.Fatalf("non-auth modelOverrides lost on endpoint switch: %#v", byokProv["modelOverrides"])
	}

	// Same-endpoint updates (including trailing-slash normalization) preserve custom headers on that endpoint.
	byokProv["headers"] = map[string]any{"X-Same-Endpoint": "keep-same-header"}
	docBytes, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, docBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	newCreds.APIKey = "sk-rotated"
	if _, _, err := WriteByokPiProfile(stateDir, newCreds, "https://new.example.com/v1/", "openai-completions"); err != nil {
		t.Fatalf("WriteByokPiProfile same endpoint: %v", err)
	}
	rawSame, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawSame), "keep-same-header") {
		t.Fatalf("same-endpoint custom header dropped: %s", string(rawSame))
	}
}

func TestEnsureDiskPiProfileSyncedSkipsStalePortAfterReload(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}

	specOldPort := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-a",
		Model:         "model-a",
		PiModel:       "localmodels-lib-model-a/model-a",
		BaseURL:       "http://127.0.0.1:18101/v1",
		ContextTokens: 24576,
	}
	specNewPort := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-a",
		Model:         "model-a",
		PiModel:       "localmodels-lib-model-a/model-a",
		BaseURL:       "http://127.0.0.1:18199/v1",
		ContextTokens: 24576,
	}

	staleSeed := `{
  "providers": {
    "localmodels-lib-model-a": {
      "baseUrl": "http://127.0.0.1:18101/v1",
      "api": "openai-completions",
      "apiKey": "localmodels-direct",
      "models": [{
        "id": "model-a",
        "name": "model-a",
        "input": ["text"],
        "contextWindow": 24576,
        "maxTokens": 4096
      }]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(staleSeed), 0o600); err != nil {
		t.Fatal(err)
	}

	enteredSync := make(chan struct{})
	releaseSync := make(chan struct{})
	lib := &Library{
		toolHandle:  NewToolHandle(&Tool{StateDirectory: stateDir}),
		diskEngines: make(map[string]string),
		healthURLs:  make(map[string]cachedHealthEndpoint),
		withPiSettingsSync: func(fn func()) {
			close(enteredSync)
			<-releaseSync
			fn()
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, gen := lib.stopState()
		lib.ensureDiskPiProfileSynced(nil, specOldPort, gen)
	}()

	<-enteredSync
	// Same model reloads on port 18199 while the 18101 profile sync is waiting.
	lib.mu.Lock()
	lib.specs = []DirectPiModelSpec{specNewPort}
	lib.specGen++
	lib.mu.Unlock()
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{specNewPort}, specNewPort.PiModel); err != nil {
		t.Fatalf("SyncLocalPiProfile(newPort): %v", err)
	}
	close(releaseSync)
	<-done

	providers := readManagedPiModels(piDir)
	if gotBase := providers[specNewPort.Provider].BaseURL; gotBase != "http://127.0.0.1:18199/v1" {
		t.Fatalf("stale EnsureLoaded overwrote reloaded port: baseUrl = %q, want http://127.0.0.1:18199/v1", gotBase)
	}
}

func TestSyncLocalPiProfilePreservesExact64BitIntegers(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}

	seed := `{
  "customRevision": 9007199254740993,
  "providers": {
    "ollama-user": {
      "baseUrl": "http://127.0.0.1:11434/v1",
      "api": "openai-completions",
      "apiKey": "ollama",
      "exactProviderTag": 9007199254740993,
      "models": [{"id": "llama3.2", "exactModelTag": 9007199254740993}]
    },
    "localmodels-lib-inkling": {
      "baseUrl": "http://127.0.0.1:18199/v1",
      "api": "openai-completions",
      "apiKey": "localmodels-direct",
      "exactManagedTag": 9007199254740993,
      "models": [{
        "id": "Inkling-2-Mini-UD-Q4_K_M",
        "exactInnerTag": 9007199254740993,
        "input": ["text"],
        "contextWindow": 24576,
        "maxTokens": 4096
      }]
    }
  }
}`
	if err := os.WriteFile(modelsPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := DirectPiModelSpec{
		Provider:      "localmodels-lib-inkling",
		Model:         "Inkling-2-Mini-UD-Q4_K_M",
		PiModel:       "localmodels-lib-inkling/Inkling-2-Mini-UD-Q4_K_M",
		BaseURL:       "http://127.0.0.1:18199/v1",
		ContextTokens: 24576,
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err != nil {
		t.Fatalf("SyncLocalPiProfile: %v", err)
	}

	rawAfter, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	afterText := string(rawAfter)
	if strings.Contains(afterText, "9007199254740992") {
		t.Fatalf("64-bit integer lost precision via float64 rounding:\n%s", afterText)
	}
	if got := strings.Count(afterText, "9007199254740993"); got != 5 {
		t.Fatalf("expected all 5 exact integer occurrences preserved, got %d:\n%s", got, afterText)
	}
}

func TestSyncLocalPiProfileWriterNeverExceedsReaderSizeLimit(t *testing.T) {
	stateDir := t.TempDir()
	piDir := ManagedPiDir(stateDir)
	modelsPath := filepath.Join(piDir, "models.json")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Build a compact models.json (~100 KiB) whose pretty-printed indentation alone exceeds 512 KiB.
	elems := strings.Repeat("0,", 49900) + "0"
	compactSeed := `{"providers":{"ollama-user":{"baseUrl":"http://127.0.0.1:11434/v1","api":"openai-completions","apiKey":"ollama","customWeights":[` + elems + `],"models":[{"id":"llama3.2"}]}}}`
	if len(compactSeed) > 120*1024 {
		t.Fatalf("compactSeed unexpectedly large: %d bytes", len(compactSeed))
	}
	var checkAny map[string]any
	if err := json.Unmarshal([]byte(compactSeed), &checkAny); err != nil {
		t.Fatal(err)
	}
	indentedCheck, err := json.MarshalIndent(checkAny, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(indentedCheck)) <= maxPiModelsFileBytes {
		t.Fatalf("test fixture indented size = %d, expected > %d", len(indentedCheck), maxPiModelsFileBytes)
	}

	if err := os.WriteFile(modelsPath, []byte(compactSeed), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := DirectPiModelSpec{
		Provider:      "localmodels-lib-inkling",
		Model:         "Inkling-2-Mini-UD-Q4_K_M",
		PiModel:       "localmodels-lib-inkling/Inkling-2-Mini-UD-Q4_K_M",
		BaseURL:       "http://127.0.0.1:18199/v1",
		ContextTokens: 24576,
	}
	// Two consecutive syncs verify the first write produces a file the second sync can still read.
	for round := 1; round <= 2; round++ {
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile round %d failed: %v", round, err)
		}
	}
	written, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(written)) > maxPiModelsFileBytes {
		t.Fatalf("written models.json = %d bytes, exceeds reader limit %d", len(written), maxPiModelsFileBytes)
	}
	if !strings.Contains(string(written), `"ollama-user"`) || !strings.Contains(string(written), `"localmodels-lib-inkling"`) {
		t.Fatalf("written compact models.json missing expected providers")
	}
}

func TestRefreshPiProfileSyncNotCanceledByEnsureLoadedAndFencedByStopAll(t *testing.T) {
	// 1. Concurrent ensureDiskPiProfileSynced(A) during Refresh must neither cancel
	// Refresh's SyncLocalPiProfile (which prunes unloaded B) nor resurrect B into l.specs.
	fake := newFakeTool(t)
	stateDir := fake.tool.StateDirectory
	piDir := ManagedPiDir(stateDir)

	specA := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-a",
		Model:         "model-a",
		PiModel:       "localmodels-lib-model-a/model-a",
		BaseURL:       "http://127.0.0.1:18101/v1",
		ContextTokens: 24576,
	}
	specB := DirectPiModelSpec{
		Provider:      "localmodels-lib-model-b",
		Model:         "model-b",
		PiModel:       "localmodels-lib-model-b/model-b",
		BaseURL:       "http://127.0.0.1:18102/v1",
		ContextTokens: 24576,
	}
	if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{specA, specB}, specA.PiModel); err != nil {
		t.Fatal(err)
	}

	loadedRowA := model("model-a:Q4_K_M", "loaded")
	loadedRowA["pi_model"] = specA.PiModel
	loadedRowA["endpoint"] = map[string]any{
		"base_url": specA.BaseURL,
		"model":    specA.Model,
		"api":      "openai-completions",
	}
	idleRowB := model("model-b:Q4_K_M", "idle")
	idleRowB["pi_model"] = specB.PiModel
	fake.write("status.json", status(loadedRowA, idleRowB))

	refreshEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var pauseOnce bool
	lib := New(Options{
		Tool:             &fake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs"),
		ProgressInterval: time.Second,
		WithPiSettingsSync: func(fn func()) {
			if !pauseOnce {
				pauseOnce = true
				close(refreshEntered)
				<-releaseRefresh
			}
			fn()
		},
	})
	t.Cleanup(lib.Close)

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		lib.Refresh(context.Background())
	}()

	<-refreshEntered
	// Simulate concurrent EnsureLoaded(A) carrying a pre-unload disk scan that still listed B.
	staleRecords := []diskModelRecord{
		{ID: "model-a:Q4_K_M", State: "loaded", PiModel: specA.PiModel, ServedModel: "model-a", BaseURL: specA.BaseURL, ContextTokens: 24576, PiSpec: &specA},
		{ID: "model-b:Q4_K_M", State: "loaded", PiModel: specB.PiModel, ServedModel: "model-b", BaseURL: specB.BaseURL, ContextTokens: 24576, PiSpec: &specB},
	}
	_, gen := lib.stopState()
	lib.ensureDiskPiProfileSynced(staleRecords, specA, gen)
	close(releaseRefresh)
	<-refreshDone

	providers := readManagedPiModels(piDir)
	if _, hasA := providers[specA.Provider]; !hasA {
		t.Fatalf("expected loaded model A in models.json, got %+v", providers)
	}
	if _, hasB := providers[specB.Provider]; hasB {
		t.Fatalf("unloaded model B survived Refresh because ensureDiskPiProfileSynced bumped specGen: %+v", providers)
	}
	for _, s := range lib.Specs() {
		if s.Provider == specB.Provider {
			t.Fatalf("stale disk record resurrected unloaded model B in Library.Specs(): %+v", lib.Specs())
		}
	}

	// 2. StopAll (stopGen++ and resetStateAfterStop) while Refresh is paused must fence Refresh from re-writing stopped models.
	stopFake := newFakeTool(t)
	stopStateDir := stopFake.tool.StateDirectory
	stopPiDir := ManagedPiDir(stopStateDir)
	stopFake.write("status.json", status(loadedRowA))

	stopRefreshEntered := make(chan struct{})
	releaseStopRefresh := make(chan struct{})
	var pausedStop bool
	stopLib := New(Options{
		Tool:             &stopFake.tool,
		Environment:      map[string]string{"LOCALMODELS_FAKE_TOOL": "1", "PYTHONHOME": "/elsewhere", "PATH": os.Getenv("PATH")},
		JobDirectory:     filepath.Join(t.TempDir(), "jobs2"),
		ProgressInterval: time.Second,
		WithPiSettingsSync: func(fn func()) {
			if !pausedStop {
				pausedStop = true
				close(stopRefreshEntered)
				<-releaseStopRefresh
			}
			fn()
		},
	})
	t.Cleanup(stopLib.Close)

	stopRefreshDone := make(chan struct{})
	go func() {
		defer close(stopRefreshDone)
		stopLib.Refresh(context.Background())
	}()

	<-stopRefreshEntered
	// Simulate StopAll completing (bumping stopGen, returning stoppingCount to 0, and clearing state).
	stopLib.mu.Lock()
	stopLib.stopGen++
	stopLib.stoppingCount = 0
	stopLib.mu.Unlock()
	stopLib.resetStateAfterStop(stopStateDir)
	close(releaseStopRefresh)
	<-stopRefreshDone

	afterStopProviders := readManagedPiModels(stopPiDir)
	if _, hasA := afterStopProviders[specA.Provider]; hasA {
		t.Fatalf("Refresh overwrote StopAll and restored stopped model A in models.json: %+v", afterStopProviders)
	}
	if gotSpecs := stopLib.Specs(); len(gotSpecs) != 0 {
		t.Fatalf("Refresh restored stopped specs after StopAll: %+v", gotSpecs)
	}
}

func TestWriteByokPiProfileThinkingControl(t *testing.T) {
	t.Run("reasoning_effort_none sets thinkingLevelMap.off without extra compat", func(t *testing.T) {
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Protocol:        "openai-chat",
			BaseURL:         "http://192.168.10.118:18100",
			Path:            "/v1",
			Endpoint:        "/chat/completions",
			APIKey:          "sk-local",
			ModelID:         "inkling-2-mini",
			ContextWindow:   65536,
			ThinkingControl: piThinkingControlReasoningEffortNone,
		}
		piDir, _, err := WriteByokPiProfile(stateDir, creds, "http://192.168.10.118:18100/v1", "openai-completions")
		if err != nil {
			t.Fatalf("WriteByokPiProfile: %v", err)
		}
		model := readRawPiModelJSON(t, piDir, byokPiProviderID)
		assertRawCompatSupportsDeveloperRole(t, model, true, false)
		levelMap, ok := model["thinkingLevelMap"].(map[string]any)
		if !ok {
			t.Fatalf("thinkingLevelMap = %#v, want object", model["thinkingLevelMap"])
		}
		if got, ok := levelMap["off"].(string); !ok || got != "none" {
			t.Fatalf("thinkingLevelMap.off = %#v, want \"none\"", levelMap["off"])
		}
		if got, ok := levelMap["high"].(string); !ok || got != "high" {
			t.Fatalf("thinkingLevelMap.high = %#v, want \"high\"", levelMap["high"])
		}
		if !managedPiMatchesByok(stateDir, creds, "http://192.168.10.118:18100/v1", "openai-completions") {
			t.Fatal("managedPiMatchesByok = false after WriteByokPiProfile, want true")
		}
		// Missing thinking_control on disk must not match once off="none" is expected.
		staleCreds := creds
		staleCreds.ThinkingControl = piThinkingControlNone
		if managedPiMatchesByok(stateDir, staleCreds, "http://192.168.10.118:18100/v1", "openai-completions") {
			t.Fatal("managedPiMatchesByok = true when ThinkingControl differs, want false")
		}
	})

	t.Run("qwen_chat_template sets compat.thinkingFormat and disables supportsReasoningEffort", func(t *testing.T) {
		stateDir := t.TempDir()
		creds := ByokCredentials{
			Protocol:        "openai-chat",
			BaseURL:         "http://192.168.10.118:18101",
			Path:            "/v1",
			Endpoint:        "/chat/completions",
			APIKey:          "sk-local",
			ModelID:         "qwen3-8b",
			ContextWindow:   65536,
			ThinkingControl: piThinkingControlQwenChatTemplate,
		}
		piDir, _, err := WriteByokPiProfile(stateDir, creds, "http://192.168.10.118:18101/v1", "openai-completions")
		if err != nil {
			t.Fatalf("WriteByokPiProfile: %v", err)
		}
		model := readRawPiModelJSON(t, piDir, byokPiProviderID)
		compatMap, ok := model["compat"].(map[string]any)
		if !ok {
			t.Fatalf("compat = %#v, want object", model["compat"])
		}
		if got, _ := compatMap["supportsDeveloperRole"].(bool); got {
			t.Fatalf("compat.supportsDeveloperRole = %#v, want false", compatMap["supportsDeveloperRole"])
		}
		if got, ok := compatMap["supportsReasoningEffort"].(bool); !ok || got {
			t.Fatalf("compat.supportsReasoningEffort = %#v, want false", compatMap["supportsReasoningEffort"])
		}
		if got, _ := compatMap["thinkingFormat"].(string); got != "qwen-chat-template" {
			t.Fatalf("compat.thinkingFormat = %#v, want qwen-chat-template", compatMap["thinkingFormat"])
		}
		levelMap, _ := model["thinkingLevelMap"].(map[string]any)
		if _, hasOff := levelMap["off"]; hasOff {
			t.Fatalf("thinkingLevelMap.off = %#v, want omitted for qwen-chat-template", levelMap["off"])
		}
		if !managedPiMatchesByok(stateDir, creds, "http://192.168.10.118:18101/v1", "openai-completions") {
			t.Fatal("managedPiMatchesByok = false after WriteByokPiProfile, want true")
		}

		// Preserve an unmanaged user compat key while clearing managed qwen-chat-template keys
		// when ThinkingControl transitions from qwen_chat_template to none.
		modelsPath := filepath.Join(piDir, "models.json")
		rawDoc, err := os.ReadFile(modelsPath)
		if err != nil {
			t.Fatalf("read models.json: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(rawDoc, &doc); err != nil {
			t.Fatalf("unmarshal models.json: %v", err)
		}
		providersMap := doc["providers"].(map[string]any)
		byokProv := providersMap[byokPiProviderID].(map[string]any)
		byokModel := byokProv["models"].([]any)[0].(map[string]any)
		byokModel["compat"].(map[string]any)["maxTokensField"] = "max_tokens"
		updatedRaw, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatalf("marshal models.json: %v", err)
		}
		if err := os.WriteFile(modelsPath, updatedRaw, 0o600); err != nil {
			t.Fatalf("write models.json: %v", err)
		}

		noneCreds := creds
		noneCreds.ThinkingControl = piThinkingControlNone
		if managedPiMatchesByok(stateDir, noneCreds, "http://192.168.10.118:18101/v1", "openai-completions") {
			t.Fatal("managedPiMatchesByok = true when ThinkingControl transitioned from qwen_chat_template to none")
		}
		if _, _, err := WriteByokPiProfile(stateDir, noneCreds, "http://192.168.10.118:18101/v1", "openai-completions"); err != nil {
			t.Fatalf("WriteByokPiProfile(none): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, byokPiProviderID)
		compatMap, ok = model["compat"].(map[string]any)
		if !ok {
			t.Fatalf("compat after none = %#v, want object", model["compat"])
		}
		if got, _ := compatMap["supportsDeveloperRole"].(bool); got {
			t.Fatalf("compat.supportsDeveloperRole = %#v, want false", compatMap["supportsDeveloperRole"])
		}
		if _, hasEffort := compatMap["supportsReasoningEffort"]; hasEffort {
			t.Fatalf("compat.supportsReasoningEffort = %#v, want cleared after transition to none", compatMap["supportsReasoningEffort"])
		}
		if _, hasFormat := compatMap["thinkingFormat"]; hasFormat {
			t.Fatalf("compat.thinkingFormat = %#v, want cleared after transition to none", compatMap["thinkingFormat"])
		}
		if got, _ := compatMap["maxTokensField"].(string); got != "max_tokens" {
			t.Fatalf("unmanaged compat.maxTokensField = %#v, want preserved \"max_tokens\"", compatMap["maxTokensField"])
		}
		if !managedPiMatchesByok(stateDir, noneCreds, "http://192.168.10.118:18101/v1", "openai-completions") {
			t.Fatal("managedPiMatchesByok = false after WriteByokPiProfile(none), want true")
		}
	})
}

func TestSyncLocalPiProfileThinkingControlAndPreservation(t *testing.T) {
	t.Run("local_without_none_keeps_off_disabled_and_preserves_qwen_template", func(t *testing.T) {
		stateDir := t.TempDir()
		spec := DirectPiModelSpec{
			Provider:        "localmodels-lib-inkling",
			Model:           "inkling-2-mini",
			PiModel:         "localmodels-lib-inkling/inkling-2-mini",
			Name:            "Inkling 2 Mini",
			API:             "openai-completions",
			BaseURL:         "http://127.0.0.1:18080/v1",
			ContextTokens:   65536,
			Efforts:         []string{"low", "medium", "high"},
			ThinkingControl: piThinkingControlReasoningEffortNone,
		}
		piDir, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, "")
		if err != nil {
			t.Fatalf("SyncLocalPiProfile: %v", err)
		}
		model := readRawPiModelJSON(t, piDir, spec.Provider)
		levelMap, _ := model["thinkingLevelMap"].(map[string]any)
		if off, hasOff := levelMap["off"]; !hasOff || off != nil {
			t.Fatalf("thinkingLevelMap.off = %#v (present=%v), want null when local efforts omit none", off, hasOff)
		}
		if !managedPiMatchesLocalSpec(stateDir, spec) {
			t.Fatal("managedPiMatchesLocalSpec = false after SyncLocalPiProfile, want true")
		}

		// Qwen chat-template thinking control is preserved across unknown ("") resyncs
		// and cleared on explicit ThinkingControl="none", while off remains null.
		qwenSpec := spec
		qwenSpec.ThinkingControl = piThinkingControlQwenChatTemplate
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{qwenSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(qwen): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		compatMap, _ := model["compat"].(map[string]any)
		if got, _ := compatMap["thinkingFormat"].(string); got != "qwen-chat-template" {
			t.Fatalf("compat.thinkingFormat = %#v, want qwen-chat-template", compatMap["thinkingFormat"])
		}
		levelMap, _ = model["thinkingLevelMap"].(map[string]any)
		if off, hasOff := levelMap["off"]; !hasOff || off != nil {
			t.Fatalf("thinkingLevelMap.off = %#v (present=%v), want null when local efforts omit none", off, hasOff)
		}

		unknownSpec := spec
		unknownSpec.ThinkingControl = ""
		if !managedPiMatchesLocalSpec(stateDir, unknownSpec) {
			t.Fatal("managedPiMatchesLocalSpec = false for unknown ThinkingControl matching existing qwen-chat-template, want true")
		}
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{unknownSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(unknown): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		compatMap, _ = model["compat"].(map[string]any)
		if got, _ := compatMap["thinkingFormat"].(string); got != "qwen-chat-template" {
			t.Fatalf("compat.thinkingFormat lost on empty ThinkingControl resync: %#v", compatMap["thinkingFormat"])
		}

		noneSpec := spec
		noneSpec.ThinkingControl = piThinkingControlNone
		if managedPiMatchesLocalSpec(stateDir, noneSpec) {
			t.Fatal("managedPiMatchesLocalSpec = true when explicit ThinkingControl=none differs from qwen-chat-template, want false")
		}
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{noneSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(none): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		compatMap, _ = model["compat"].(map[string]any)
		if _, hasFormat := compatMap["thinkingFormat"]; hasFormat {
			t.Fatalf("compat.thinkingFormat = %#v, want cleared after explicit ThinkingControl=none", compatMap["thinkingFormat"])
		}
		levelMap, _ = model["thinkingLevelMap"].(map[string]any)
		if off, hasOff := levelMap["off"]; !hasOff || off != nil {
			t.Fatalf("thinkingLevelMap.off = %#v (present=%v), want null after explicit ThinkingControl=none", off, hasOff)
		}
	})

	t.Run("local_with_explicit_none_honors_thinking_control", func(t *testing.T) {
		stateDir := t.TempDir()
		spec := DirectPiModelSpec{
			Provider:        "localmodels-lib-legacy",
			Model:           "legacy-none",
			PiModel:         "localmodels-lib-legacy/legacy-none",
			Name:            "Legacy None",
			API:             "openai-completions",
			BaseURL:         "http://127.0.0.1:18081/v1",
			ContextTokens:   65536,
			Efforts:         []string{"none", "low", "medium", "high"},
			ThinkingControl: piThinkingControlReasoningEffortNone,
		}
		piDir, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{spec}, "")
		if err != nil {
			t.Fatalf("SyncLocalPiProfile: %v", err)
		}
		model := readRawPiModelJSON(t, piDir, spec.Provider)
		levelMap, _ := model["thinkingLevelMap"].(map[string]any)
		if got, _ := levelMap["off"].(string); got != "none" {
			t.Fatalf("thinkingLevelMap.off = %#v, want \"none\"", levelMap["off"])
		}

		qwenSpec := spec
		qwenSpec.ThinkingControl = piThinkingControlQwenChatTemplate
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{qwenSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(qwen): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		levelMap, _ = model["thinkingLevelMap"].(map[string]any)
		if _, hasOff := levelMap["off"]; hasOff {
			t.Fatalf("thinkingLevelMap.off = %#v, want omitted for qwen-chat-template", levelMap["off"])
		}

		unknownSpec := spec
		unknownSpec.ThinkingControl = ""
		if !managedPiMatchesLocalSpec(stateDir, unknownSpec) {
			t.Fatal("managedPiMatchesLocalSpec = false for unknown ThinkingControl matching existing qwen-chat-template, want true")
		}
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{unknownSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(unknown): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		levelMap, _ = model["thinkingLevelMap"].(map[string]any)
		if _, hasOff := levelMap["off"]; hasOff {
			t.Fatalf("thinkingLevelMap.off appeared after unknown resync: %#v", levelMap["off"])
		}

		noneSpec := spec
		noneSpec.ThinkingControl = piThinkingControlNone
		if _, _, err := SyncLocalPiProfile(stateDir, []DirectPiModelSpec{noneSpec}, ""); err != nil {
			t.Fatalf("SyncLocalPiProfile(none): %v", err)
		}
		model = readRawPiModelJSON(t, piDir, spec.Provider)
		levelMap, _ = model["thinkingLevelMap"].(map[string]any)
		if got, _ := levelMap["off"].(string); got != "none" {
			t.Fatalf("thinkingLevelMap.off = %#v, want \"none\" when efforts explicitly declares none", levelMap["off"])
		}
	})
}

func TestWriteByokPiProfileNoneOnlyDisablesReasoningAndOmitsThinkingLevelMap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		efforts []string
	}{
		{"none only", []string{"none"}},
		{"off alias only", []string{"off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			piDir, _, err := WriteByokPiProfile(stateDir, ByokCredentials{
				Protocol:         "openai-chat",
				BaseURL:          "http://127.0.0.1:8000",
				Path:             "/v1",
				Endpoint:         "/chat/completions",
				ModelID:          "non-reasoning-model",
				ContextWindow:    65536,
				SupportedEfforts: tc.efforts,
			}, "http://127.0.0.1:8000/v1", "openai-completions")
			if err != nil {
				t.Fatalf("WriteByokPiProfile: %v", err)
			}
			model := readRawPiModelJSON(t, piDir, byokPiProviderID)
			if reasoning, ok := model["reasoning"].(bool); !ok || reasoning {
				t.Fatalf("models.json reasoning = %#v, want false", model["reasoning"])
			}
			if rawMap, hasMap := model["thinkingLevelMap"]; hasMap {
				t.Fatalf("models.json thinkingLevelMap = %#v, want omitted", rawMap)
			}
		})
	}
}

func TestEnsureGatewayRewritesStaleByokThinkingLevelMap(t *testing.T) {
	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          "http://127.0.0.1:8000",
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		ModelID:          "qwen4",
		ContextWindow:    131072,
		SupportedEfforts: []string{"none", "low", "high", "xhigh"},
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	piDir := ManagedPiDir(stateDir)
	writeModelSourceJSON(t, stateDir, map[string]any{
		"schema":        modelSourceSchema,
		"mode":          "byok",
		"runtime":       "pi",
		"runtime_model": "localmodels-byok/qwen4",
		"model_label":   "qwen4",
		"gateway_url":   nil,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piDir},
	})
	// Simulate a pre-discovery models.json built without SupportedEfforts.
	legacyCreds := creds
	legacyCreds.SupportedEfforts = nil
	staleEntry := buildByokProviderEntry(legacyCreds, "http://127.0.0.1:8000/v1", "openai-completions")
	if err := writePrivateJSON(filepath.Join(piDir, "models.json"), piModelsFile{
		Providers: map[string]piProviderEntry{byokPiProviderID: staleEntry},
	}); err != nil {
		t.Fatal(err)
	}

	if managedPiMatchesByok(stateDir, creds, "http://127.0.0.1:8000/v1", "openai-completions") {
		t.Fatal("managedPiMatchesByok = true for stale models.json missing supported efforts, want false")
	}

	ms := NewModelSource(ModelSourceOptions{StateDirectory: stateDir})
	defer ms.Close()
	if err := ms.EnsureGateway(t.Context(), "pi"); err != nil {
		t.Fatalf("EnsureGateway: %v", err)
	}

	model := readRawPiModelJSON(t, piDir, byokPiProviderID)
	levelMap, ok := model["thinkingLevelMap"].(map[string]any)
	if !ok || levelMap["off"] != "none" || levelMap["medium"] != nil || levelMap["xhigh"] != "xhigh" {
		t.Fatalf("rewritten thinkingLevelMap = %#v, want off=none, medium=nil, xhigh=xhigh", model["thinkingLevelMap"])
	}
	if !managedPiMatchesByok(stateDir, creds, "http://127.0.0.1:8000/v1", "openai-completions") {
		t.Fatal("managedPiMatchesByok = false after EnsureGateway rewrite, want true")
	}
}

func TestBuildByokProviderEntrySupportedEffortsAndThinkingControlInterplay(t *testing.T) {
	// PolyStrata advertises ["none","low","high"] on /v1/models while returning
	// 404 on /props (ThinkingControl="none"): thinkingLevelMap must still emit
	// "off":"none" so reasoning_effort="none" is sent on the wire.
	polyEntry := buildByokProviderEntry(ByokCredentials{
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    24576,
		SupportedEfforts: []string{"none", "low", "high"},
		ThinkingControl:  piThinkingControlNone,
	}, "http://127.0.0.1:8000/v1", "openai-completions")
	if got := polyEntry.Models[0].ThinkingLevelMap["off"]; got == nil || *got != "none" {
		t.Fatalf("PolyStrata thinkingLevelMap[off] = %#v, want \"none\"", got)
	}

	// llama.cpp /props qwen_chat_template defers thinking-off to
	// chat_template_kwargs even when SupportedEfforts includes "none".
	llamaEntry := buildByokProviderEntry(ByokCredentials{
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    24576,
		SupportedEfforts: []string{"none", "low", "high"},
		ThinkingControl:  piThinkingControlQwenChatTemplate,
	}, "http://127.0.0.1:8000/v1", "openai-completions")
	if _, hasOff := llamaEntry.Models[0].ThinkingLevelMap["off"]; hasOff {
		t.Fatalf("llama.cpp qwen_chat_template thinkingLevelMap[off] present = %#v, want omitted", llamaEntry.Models[0].ThinkingLevelMap["off"])
	}
	if llamaEntry.Models[0].Compat == nil || llamaEntry.Models[0].Compat.ThinkingFormat != "qwen-chat-template" {
		t.Fatalf("llama.cpp compat = %+v, want ThinkingFormat=qwen-chat-template", llamaEntry.Models[0].Compat)
	}

	// Cached LoadByokCredentials must clone SupportedEfforts so mutating a
	// returned slice cannot corrupt subsequent cached reads.
	stateDir := t.TempDir()
	if err := SaveByokCredentials(stateDir, ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          "http://127.0.0.1:8000",
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    24576,
		SupportedEfforts: []string{"none", "low", "high"},
	}); err != nil {
		t.Fatal(err)
	}
	first, err := LoadByokCredentials(stateDir)
	if err != nil || first == nil || len(first.SupportedEfforts) != 3 {
		t.Fatalf("first LoadByokCredentials = %+v, %v", first, err)
	}
	first.SupportedEfforts[0] = "mutated"
	second, err := LoadByokCredentials(stateDir)
	if err != nil || second == nil || len(second.SupportedEfforts) != 3 || second.SupportedEfforts[0] != "none" {
		t.Fatalf("second LoadByokCredentials corrupted by caller mutation: %+v, %v", second, err)
	}
}

func TestByokDefaultReasoningEffortAndLargeContextMaxTokensUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name    string
		efforts []string
		ctx     uint64
		want    string
	}{
		{name: "unprobed_stays_none", efforts: nil, ctx: 262144, want: "none"},
		{name: "small_ctx_stays_none", efforts: []string{"none", "low", "medium", "high", "xhigh"}, ctx: 32768, want: "none"},
		{name: "64k_multi_level_defaults_low", efforts: []string{"none", "low", "medium", "high", "xhigh"}, ctx: 65536, want: "low"},
		{name: "256k_multi_level_defaults_low", efforts: []string{"none", "low", "high", "xhigh"}, ctx: 262144, want: "low"},
		{name: "256k_without_low_defaults_next_lowest", efforts: []string{"none", "high", "xhigh"}, ctx: 262144, want: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ByokDefaultReasoningEffort(tc.efforts, tc.ctx); got != tc.want {
				t.Fatalf("ByokDefaultReasoningEffort(%v, %d) = %q, want %q", tc.efforts, tc.ctx, got, tc.want)
			}
		})
	}

	stateDir := t.TempDir()
	creds := ByokCredentials{
		Schema:           byokCredentialsSchema,
		Protocol:         "openai-chat",
		BaseURL:          "http://127.0.0.1:8000",
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		APIKey:           "sk-strata",
		ModelID:          "Qwen4-35B-A3B",
		ContextWindow:    262144,
		SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
		KeySaved:         true,
	}
	piDir, _, err := WriteByokPiProfile(stateDir, creds, "http://127.0.0.1:8000/v1", "openai-completions")
	if err != nil {
		t.Fatalf("WriteByokPiProfile: %v", err)
	}
	if got := readManagedPiSettings(piDir).DefaultThinkingLevel; got != "low" {
		t.Fatalf("defaultThinkingLevel = %q, want low", got)
	}
	byokModel := readManagedPiModels(piDir)[byokPiProviderID].Models[0]
	if byokModel.MaxTokens != 65536 {
		t.Fatalf("256K BYOK maxTokens = %d, want 65536", byokModel.MaxTokens)
	}
	if byokModel.ThinkingLevelMap["medium"] == nil || *byokModel.ThinkingLevelMap["medium"] != "medium" ||
		byokModel.ThinkingLevelMap["xhigh"] == nil || *byokModel.ThinkingLevelMap["xhigh"] != "xhigh" {
		t.Fatalf("ThinkingLevelMap missing medium/xhigh: %+v", byokModel.ThinkingLevelMap)
	}

	// Legacy 32768 auto maxTokens on a 256K model upgrades to 65536, while a manual 20000 override stays pinned.
	if got := resolveByokPiMaxTokens(262144, &piModelEntry{ContextWindow: 262144, MaxTokens: 32768}); got != 65536 {
		t.Fatalf("resolveByokPiMaxTokens(legacy 32768) = %d, want 65536", got)
	}
	if got := resolveByokPiMaxTokens(262144, &piModelEntry{ContextWindow: 262144, MaxTokens: 20000}); got != 20000 {
		t.Fatalf("resolveByokPiMaxTokens(manual 20000) = %d, want 20000", got)
	}

	// Connection: close stays active only for Windows non-PolyStrata (llama.cpp) servers.
	for _, tc := range []struct {
		goos      string
		engine    string
		wantClose bool
	}{
		{goos: "windows", engine: "llama.cpp", wantClose: true},
		{goos: "windows", engine: "", wantClose: true},
		{goos: "windows", engine: "polystrata", wantClose: false},
		{goos: "windows", engine: "strata", wantClose: false},
		{goos: "darwin", engine: "llama.cpp", wantClose: false},
		{goos: "linux", engine: "llama.cpp", wantClose: false},
	} {
		hdrs := localPiProviderHeaders(tc.goos, tc.engine)
		gotClose := hdrs["Connection"] == "close"
		if gotClose != tc.wantClose {
			t.Fatalf("localPiProviderHeaders(%q, %q) = %+v, wantClose=%v", tc.goos, tc.engine, hdrs, tc.wantClose)
		}
	}
}
