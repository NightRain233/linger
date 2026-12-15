package localmodels

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func TestValidateByokURLPolicy(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		wantOK  bool
		private bool
	}{
		{"https://api.openai.com/", true, false},
		{"https://api.anthropic.com", true, false},
		{"http://127.0.0.1:8000", true, true},
		{"http://localhost:11434", true, true},
		{"http://192.168.1.50:8080", true, true},
		{"http://100.80.1.2:8080", true, true},
		{"http://mybox.local:8080", true, true},
		{"http://api.openai.com", false, false},
		{"http://0.0.0.0:8080", false, false},
		{"http://169.254.169.254", false, false},
		{"https://metadata.google.internal", false, false},
		{"https://user:pass@api.example.com", false, false},
		{"https://api.example.com?key=123", false, false},
		{"https://api.example.com#frag", false, false},
		{"ftp://api.example.com", false, false},
	} {
		cleaned, private, err := ValidateByokURL(tc.raw)
		if (err == nil) != tc.wantOK {
			t.Fatalf("ValidateByokURL(%q) err=%v, wantOK=%v", tc.raw, err, tc.wantOK)
		}
		if tc.wantOK && (private != tc.private || strings.HasSuffix(cleaned, "/")) {
			t.Fatalf("ValidateByokURL(%q) = (%q, %v), want private=%v without trailing slash", tc.raw, cleaned, private, tc.private)
		}
	}
}

func TestDirectPiByokTargetMapping(t *testing.T) {
	for _, tc := range []struct {
		name       string
		creds      ByokCredentials
		wantDirect bool
		wantBase   string
		wantAPI    string
	}{
		{
			name:       "openai chat standard",
			creds:      ByokCredentials{Protocol: "openai-chat", BaseURL: "https://api.openai.com", Path: "/v1", Endpoint: "/chat/completions"},
			wantDirect: true, wantBase: "https://api.openai.com/v1", wantAPI: "openai-completions",
		},
		{
			name:       "openai responses standard",
			creds:      ByokCredentials{Protocol: "openai-responses", BaseURL: "https://api.openai.com", Path: "/v1", Endpoint: "/responses"},
			wantDirect: true, wantBase: "https://api.openai.com/v1", wantAPI: "openai-responses",
		},
		{
			name:       "anthropic standard /v1/messages",
			creds:      ByokCredentials{Protocol: "anthropic", BaseURL: "https://api.anthropic.com", Path: "/v1", Endpoint: "/messages"},
			wantDirect: true, wantBase: "https://api.anthropic.com", wantAPI: "anthropic-messages",
		},
		{
			name:       "anthropic nested /anthropic/v1/messages",
			creds:      ByokCredentials{Protocol: "anthropic", BaseURL: "https://proxy.example.com", Path: "/anthropic/v1", Endpoint: "/messages"},
			wantDirect: true, wantBase: "https://proxy.example.com/anthropic", wantAPI: "anthropic-messages",
		},
		{
			name:       "anthropic without /v1 requires path proxy",
			creds:      ByokCredentials{Protocol: "anthropic", BaseURL: "https://proxy.example.com", Path: "", Endpoint: "/messages"},
			wantDirect: false, wantAPI: "anthropic-messages",
		},
		{
			name:       "custom openai chat path requires path proxy",
			creds:      ByokCredentials{Protocol: "openai-chat", BaseURL: "https://proxy.example.com", Path: "/v2", Endpoint: "/custom-chat"},
			wantDirect: false, wantAPI: "openai-completions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, api, direct := DirectPiByokTarget(tc.creds)
			if direct != tc.wantDirect || base != tc.wantBase || api != tc.wantAPI {
				t.Fatalf("DirectPiByokTarget = (%q, %q, %v), want (%q, %q, %v)", base, api, direct, tc.wantBase, tc.wantAPI, tc.wantDirect)
			}
		})
	}
}

func TestByokCredentialsV1MigrationAndSummaryRedaction(t *testing.T) {
	stateDir := t.TempDir()
	if err := privatefs.EnsureDir(stateDir); err != nil {
		t.Fatal(err)
	}
	v1 := `{"schema":"localmodels.byok-credentials/v1","protocol":"anthropic","upstream_url":"https://api.anthropic.com","api_key":"sk-ant-secret","model_id":"claude-sonnet-4-5","context_window":200000,"key_saved":true}`
	if err := privatefs.WriteFile(filepath.Join(stateDir, "byok.json"), []byte(v1), false); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials v1 error: %v", err)
	}
	if creds.Schema != byokCredentialsSchema || creds.BaseURL != "https://api.anthropic.com" || creds.Path != "/v1" || creds.Endpoint != "/messages" || creds.APIKey != "sk-ant-secret" {
		t.Fatalf("migrated v1 creds = %+v", creds)
	}
	summary := ByokSummaryFrom(creds)
	encoded, _ := json.Marshal(summary)
	if strings.Contains(string(encoded), "sk-ant-secret") {
		t.Fatalf("ByokSummary leaked API key: %s", encoded)
	}
	if !summary.Configured || !summary.KeySaved || summary.ModelID != "claude-sonnet-4-5" || summary.Path != "/v1" || summary.Endpoint != "/messages" {
		t.Fatalf("unexpected ByokSummary: %+v", summary)
	}
}

func TestProbeByokUpstreamAndListModelsProtocols(t *testing.T) {
	var bodiesMu sync.Mutex
	receivedBodies := make(map[string]map[string]any)
	receivedBody := func(path string) map[string]any {
		bodiesMu.Lock()
		defer bodiesMu.Unlock()
		return receivedBodies[path]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			bodiesMu.Lock()
			if _, seen := receivedBodies[r.URL.Path]; !seen {
				receivedBodies[r.URL.Path] = body
			}
			bodiesMu.Unlock()
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer sk-good" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/responses":
			if r.Header.Get("Authorization") != "Bearer sk-good" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, `{"output":[{"type":"message"}]}`)
		case "/v1/messages":
			if r.Header.Get("x-api-key") != "sk-ant" || r.Header.Get("anthropic-version") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"OK"}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"zeta","name":"Zeta","context_length":262144},{"id":"alpha","context_window":131072}]}`)
		case "/v1/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	for _, tc := range []struct {
		protocol, endpoint, key, model string
		wantWindow                     uint64
	}{
		{"openai-chat", "/chat/completions", "sk-good", "alpha", 131072},
		{"openai-responses", "/responses", "sk-good", "zeta", 262144},
		{"anthropic", "/messages", "sk-ant", "vendor/zeta", 262144},
	} {
		ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
			BaseURL: srv.URL, Path: "/v1", Endpoint: tc.endpoint, Protocol: tc.protocol, APIKey: tc.key, ModelID: tc.model,
		}, true, true)
		if err != nil {
			t.Fatalf("%s ResolveByokEndpoint error: %v", tc.protocol, err)
		}
		creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
		if err != nil {
			t.Fatalf("%s ProbeByokUpstream error: %v", tc.protocol, err)
		}
		if creds.ContextWindow != tc.wantWindow {
			t.Fatalf("%s ContextWindow = %d, want %d", tc.protocol, creds.ContextWindow, tc.wantWindow)
		}
	}

	if chatBody := receivedBody("/v1/chat/completions"); chatBody == nil {
		t.Fatal("missing /v1/chat/completions probe body")
	} else {
		if _, has := chatBody["max_tokens"]; has {
			t.Fatalf("openai-chat probe must omit max_tokens, got %v", chatBody)
		}
		if _, has := chatBody["max_completion_tokens"]; has {
			t.Fatalf("openai-chat probe must omit max_completion_tokens, got %v", chatBody)
		}
		if stream, ok := chatBody["stream"].(bool); !ok || stream {
			t.Fatalf("openai-chat probe stream = %v, want false", chatBody["stream"])
		}
	}
	if respBody := receivedBody("/v1/responses"); respBody == nil {
		t.Fatal("missing /v1/responses probe body")
	} else {
		if _, has := respBody["max_output_tokens"]; has {
			t.Fatalf("openai-responses probe must omit max_output_tokens, got %v", respBody)
		}
		if stream, ok := respBody["stream"].(bool); !ok || stream {
			t.Fatalf("openai-responses probe stream = %v, want false", respBody["stream"])
		}
	}
	if antBody := receivedBody("/v1/messages"); antBody == nil {
		t.Fatal("missing /v1/messages probe body")
	} else if got, ok := antBody["max_tokens"].(float64); !ok || got != 16 {
		t.Fatalf("anthropic probe max_tokens = %v, want 16", antBody["max_tokens"])
	}

	// Auth failure -> BYOK_AUTH_FAILED without leaking key.
	badAuthEp, _ := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", APIKey: "sk-wrong-secret", ModelID: "alpha",
	}, true, true)
	_, err := ProbeByokUpstream(t.Context(), srv.Client(), badAuthEp)
	var msErr *ModelSourceError
	if !errors.As(err, &msErr) || msErr.Code != "BYOK_AUTH_FAILED" || strings.Contains(msErr.Message, "sk-wrong-secret") {
		t.Fatalf("bad auth error = %+v (%v)", msErr, err)
	}

	// 404 -> BYOK_NOT_FOUND.
	missingEp, _ := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/missing", Protocol: "openai-chat", APIKey: "sk-good", ModelID: "alpha",
	}, true, true)
	_, err = ProbeByokUpstream(t.Context(), srv.Client(), missingEp)
	if !errors.As(err, &msErr) || msErr.Code != "BYOK_NOT_FOUND" {
		t.Fatalf("404 error = %+v (%v), want BYOK_NOT_FOUND", msErr, err)
	}

	// ListByokModels returns sorted models with context windows.
	listEp, _ := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", APIKey: "sk-good",
	}, true, false)
	list, err := ListByokModels(t.Context(), srv.Client(), listEp)
	if err != nil || len(list.Models) != 2 || list.Models[0].ID != "alpha" || list.Models[1].ID != "zeta" || list.Models[1].Name != "Zeta" {
		t.Fatalf("ListByokModels = %+v, %v", list, err)
	}
}

func TestProbeByokUpstreamSurfacesSanitizedUpstreamErrorDetail(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		apiKey         string
		wantCode       string
		wantContain    string
		wantNotContain string
	}{
		{
			name:        "429 insufficient quota JSON error",
			status:      http.StatusTooManyRequests,
			body:        `{"error":{"message":"You have no credits remaining.","type":"insufficient_quota"}}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_UPSTREAM_REJECTED",
			wantContain: "returned HTTP 429: You have no credits remaining.",
		},
		{
			name:        "400 unsupported parameter JSON error",
			status:      http.StatusBadRequest,
			body:        `{"error":{"message":"Unsupported parameter: 'max_tokens'"}}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_UPSTREAM_REJECTED",
			wantContain: "returned HTTP 400: Unsupported parameter: 'max_tokens'",
		},
		{
			name:        "400 string error field",
			status:      http.StatusBadRequest,
			body:        `{"error":"model not loaded"}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_UPSTREAM_REJECTED",
			wantContain: "returned HTTP 400: model not loaded",
		},
		{
			name:        "400 top-level detail field",
			status:      http.StatusBadRequest,
			body:        `{"detail":"invalid request payload"}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_UPSTREAM_REJECTED",
			wantContain: "returned HTTP 400: invalid request payload",
		},
		{
			name:           "401 echoes submitted api key and gets redacted",
			status:         http.StatusUnauthorized,
			body:           `{"error":{"message":"Incorrect API key provided: sk-secret-echo-12345."}}`,
			apiKey:         "sk-secret-echo-12345",
			wantCode:       "BYOK_AUTH_FAILED",
			wantContain:    "rejected the API key (HTTP 401): Incorrect API key provided:",
			wantNotContain: "sk-secret-echo-12345",
		},
		{
			name:        "404 with upstream message replaces generic fallback",
			status:      http.StatusNotFound,
			body:        `{"error":{"message":"The model 'gpt-nope' does not exist"}}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_NOT_FOUND",
			wantContain: "returned HTTP 404: The model 'gpt-nope' does not exist",
		},
		{
			name:        "404 with empty body keeps generic fallback",
			status:      http.StatusNotFound,
			body:        "",
			apiKey:      "sk-good",
			wantCode:    "BYOK_NOT_FOUND",
			wantContain: "returned HTTP 404: the address or the model was not found.",
		},
		{
			name:           "502 HTML body is ignored",
			status:         http.StatusBadGateway,
			body:           "<html><body>502 Bad Gateway</body></html>",
			apiKey:         "sk-good",
			wantCode:       "BYOK_UPSTREAM_REJECTED",
			wantContain:    "returned HTTP 502.",
			wantNotContain: "<html>",
		},
		{
			name:        "long multi-byte upstream JSON error stays within TeamHub byte limit",
			status:      http.StatusTooManyRequests,
			body:        `{"error":{"message":"` + strings.Repeat("\u3042", 400) + `"}}`,
			apiKey:      "sk-good",
			wantCode:    "BYOK_UPSTREAM_REJECTED",
			wantContain: "returned HTTP 429: \u3042\u3042",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			ep, err := ResolveByokEndpoint(t.TempDir(), &wire.ByokConfigInput{
				BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", APIKey: tc.apiKey, ModelID: "alpha",
			}, true, true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ProbeByokUpstream(t.Context(), srv.Client(), ep)
			var msErr *ModelSourceError
			if !errors.As(err, &msErr) {
				t.Fatalf("err = %v, want *ModelSourceError", err)
			}
			if msErr.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (message=%q)", msErr.Code, tc.wantCode, msErr.Message)
			}
			if !strings.Contains(msErr.Message, tc.wantContain) {
				t.Fatalf("message = %q, want substring %q", msErr.Message, tc.wantContain)
			}
			if tc.wantNotContain != "" && strings.Contains(msErr.Message, tc.wantNotContain) {
				t.Fatalf("message = %q, must not contain %q", msErr.Message, tc.wantNotContain)
			}
			if len(msErr.Message) > maxModelSourceMessageBytes || !utf8.ValidString(msErr.Message) {
				t.Fatalf("message len=%d validUTF8=%v, want <= %d valid UTF-8", len(msErr.Message), utf8.ValidString(msErr.Message), maxModelSourceMessageBytes)
			}
		})
	}
}

func TestEscapePiConfigLiteralPreventsCommandAndEnvExpansion(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"sk-plain-123", "sk-plain-123"},
		{"!rm -rf /", "$!rm -rf /"},
		{"sk-$HOME-${USER}", "sk-$$HOME-$${USER}"},
		{"!a$b", "$!a$$b"},
	} {
		if got := escapePiConfigLiteral(tc.in); got != tc.want {
			t.Fatalf("escapePiConfigLiteral(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	stateDir := t.TempDir()
	piDir, selector, err := WriteByokPiProfile(stateDir, ByokCredentials{
		Protocol: "anthropic", BaseURL: "https://api.anthropic.com", Path: "/v1", Endpoint: "/messages",
		APIKey: "!evil$KEY", ModelID: "claude-sonnet-4-5", ContextWindow: 200000,
	}, "https://api.anthropic.com", "anthropic-messages")
	if err != nil {
		t.Fatal(err)
	}
	if selector != "localmodels-byok/claude-sonnet-4-5" {
		t.Fatalf("selector = %q", selector)
	}
	raw, err := os.ReadFile(filepath.Join(piDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Providers[byokPiProviderID].APIKey; got != "$!evil$$KEY" {
		t.Fatalf("models.json apiKey = %q, want $!evil$$KEY", got)
	}
}

func TestResolveByokAPIKeyEnforcesSameOriginEvenWithReuseSavedKey(t *testing.T) {
	stateDir := t.TempDir()
	if err := SaveByokCredentials(stateDir, ByokCredentials{
		Schema:        byokCredentialsSchema,
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-saved-secret",
		ModelID:       "alpha",
		ContextWindow: 65536,
		KeySaved:      true,
	}); err != nil {
		t.Fatal(err)
	}
	reuse := true
	_, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:       "https://attacker.example",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		Protocol:      "openai-chat",
		ModelID:       "alpha",
		ReuseSavedKey: &reuse,
	}, true, true)
	var msErr *ModelSourceError
	if !errors.As(err, &msErr) || msErr.Code != "BYOK_INVALID_CONFIG" {
		t.Fatalf("cross-origin reuse_saved_key err = %v, want BYOK_INVALID_CONFIG", err)
	}

	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		Protocol:      "openai-chat",
		ModelID:       "beta",
		ReuseSavedKey: &reuse,
	}, true, true)
	if err != nil {
		t.Fatalf("same-origin reuse_saved_key err = %v", err)
	}
	if ep.APIKey != "sk-saved-secret" {
		t.Fatalf("same-origin APIKey = %q, want sk-saved-secret", ep.APIKey)
	}
	if ep.ContextWindow == 65536 || ep.ExplicitContextWindow {
		t.Fatalf("switching model must not inherit old ContextWindow 65536, got %d (explicit=%v)", ep.ContextWindow, ep.ExplicitContextWindow)
	}
}

func TestValidateByokDialAddrBlocksMetadataAndPlainHTTPPublicIP(t *testing.T) {
	for _, tc := range []struct {
		addr           string
		requirePrivate bool
		wantOK         bool
	}{
		{"169.254.169.254", false, false},
		{"169.254.169.254", true, false},
		{"fe80::1", false, false},
		{"0.0.0.0", false, false},
		{"8.8.8.8", false, true},
		{"8.8.8.8", true, false},
		{"127.0.0.1", true, true},
		{"192.168.1.10", true, true},
	} {
		err := validateByokDialAddr(netip.MustParseAddr(tc.addr), tc.requirePrivate)
		if (err == nil) != tc.wantOK {
			t.Fatalf("validateByokDialAddr(%q, requirePrivate=%v) err = %v, wantOK=%v", tc.addr, tc.requirePrivate, err, tc.wantOK)
		}
	}
}

func TestProbeByokUpstreamPreservesExplicitContextWindow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"alpha","context_length":262144}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	explicit := uint64(32768)
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:       srv.URL,
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		Protocol:      "openai-chat",
		APIKey:        "sk-good",
		ModelID:       "alpha",
		ContextWindow: &explicit,
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatal(err)
	}
	if creds.ContextWindow != 32768 {
		t.Fatalf("ContextWindow = %d, want explicit 32768 (not overwritten by /models)", creds.ContextWindow)
	}
}

func TestSaveByokCredentialsTightensGroupWritableStateDir(t *testing.T) {
	stateDir := t.TempDir()
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stateDir, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveByokCredentials(stateDir, ByokCredentials{
		Protocol:      "openai-chat",
		BaseURL:       "https://api.example.com",
		Path:          "/v1",
		Endpoint:      "/chat/completions",
		APIKey:        "sk-umask-0002",
		ModelID:       "alpha",
		ContextWindow: 65536,
	}); err != nil {
		t.Fatalf("SaveByokCredentials failed on 0775 stateDir: %v", err)
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Fatalf("stateDir perm = %04o, want 0700", perm)
		}
		fileInfo, err := os.Stat(filepath.Join(stateDir, byokCredentialsFileName))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("byok.json perm = %04o, want 0600", perm)
		}
	}
}

func TestFilterByokDialAddrsAllowsDualStackMdnsLocalHost(t *testing.T) {
	// Dual-stack mDNS .local host returning both fe80:: link-local and 192.168.x.x private IPv4.
	allowed, err := filterByokDialAddrs([]netip.Addr{
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("192.168.1.50"),
	}, true)
	if err != nil {
		t.Fatalf("filterByokDialAddrs dual-stack .local err = %v, want nil", err)
	}
	if len(allowed) != 1 || allowed[0] != netip.MustParseAddr("192.168.1.50") {
		t.Fatalf("allowed = %v, want [192.168.1.50]", allowed)
	}

	// Plain HTTP with only link-local and public IPs must still be rejected.
	if _, err := filterByokDialAddrs([]netip.Addr{
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("8.8.8.8"),
	}, true); err == nil {
		t.Fatal("filterByokDialAddrs allowed plain HTTP to link-local/public IPs")
	}

	// HTTPS rejects lookups whose records are all link-local/metadata.
	if _, err := filterByokDialAddrs([]netip.Addr{
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("169.254.169.254"),
	}, false); err == nil {
		t.Fatal("filterByokDialAddrs allowed metadata/link-local only lookup")
	}

	// HTTPS filters out link-local records while keeping reachable unicast IP.
	allowedHTTPS, err := filterByokDialAddrs([]netip.Addr{
		netip.MustParseAddr("fe80::1"),
		netip.MustParseAddr("93.184.216.34"),
	}, false)
	if err != nil {
		t.Fatalf("filterByokDialAddrs HTTPS err = %v", err)
	}
	if len(allowedHTTPS) != 1 || allowedHTTPS[0] != netip.MustParseAddr("93.184.216.34") {
		t.Fatalf("allowedHTTPS = %v, want [93.184.216.34]", allowedHTTPS)
	}
}

func TestByokCredentialsV1MigrationSplitsExistingUpstreamPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		upstreamURL string
		wantBase    string
		wantPath    string
		wantReqURL  string
	}{
		{
			name:        "upstream already includes /v1",
			upstreamURL: "https://api.openai.com/v1",
			wantBase:    "https://api.openai.com",
			wantPath:    "/v1",
			wantReqURL:  "https://api.openai.com/v1/chat/completions",
		},
		{
			name:        "upstream includes nested custom prefix with trailing slash",
			upstreamURL: "https://gw.example.com/openai/v1/",
			wantBase:    "https://gw.example.com",
			wantPath:    "/openai/v1",
			wantReqURL:  "https://gw.example.com/openai/v1/chat/completions",
		},
		{
			name:        "bare origin defaults path to /v1",
			upstreamURL: "https://api.openai.com",
			wantBase:    "https://api.openai.com",
			wantPath:    "/v1",
			wantReqURL:  "https://api.openai.com/v1/chat/completions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			if err := privatefs.EnsureDir(stateDir); err != nil {
				t.Fatal(err)
			}
			v1 := `{"schema":"localmodels.byok-credentials/v1","protocol":"openai-chat","upstream_url":"` + tc.upstreamURL + `","api_key":"sk-v1","model_id":"gpt-4o","context_window":128000,"key_saved":true}`
			if err := privatefs.WriteFile(filepath.Join(stateDir, "byok.json"), []byte(v1), false); err != nil {
				t.Fatal(err)
			}
			creds, err := LoadByokCredentials(stateDir)
			if err != nil {
				t.Fatalf("LoadByokCredentials: %v", err)
			}
			if creds.BaseURL != tc.wantBase || creds.Path != tc.wantPath || creds.RequestURL() != tc.wantReqURL {
				t.Fatalf("migrated = (base=%q path=%q req=%q), want (%q, %q, %q)", creds.BaseURL, creds.Path, creds.RequestURL(), tc.wantBase, tc.wantPath, tc.wantReqURL)
			}
		})
	}
}

func TestValidateByokURLRejectsIMDSAndMalformedDelimiters(t *testing.T) {
	for _, bad := range []string{
		"http://100.100.100.200/latest",
		"http://[fd00:ec2::254]/latest",
		"https://metadata.goog",
		"https://instance-data.ec2.internal",
		"http://0.1.2.3:8080",
		"http://255.255.255.255:8080",
		"https://api.example.com?",
		"https://api.example.com#",
		"https://api.example.com:",
	} {
		if _, _, err := ValidateByokURL(bad); err == nil {
			t.Fatalf("ValidateByokURL(%q) succeeded, want rejection", bad)
		}
	}
}

func TestByokCredentialsProtectLegacyPermissionsAndRecoverFromCorruptFile(t *testing.T) {
	stateDir := t.TempDir()
	if err := privatefs.EnsureDir(stateDir); err != nil {
		t.Fatal(err)
	}
	byokPath := filepath.Join(stateDir, byokCredentialsFileName)
	validJSON := `{"schema":"localmodels.byok-credentials/v2","protocol":"openai-chat","base_url":"https://api.openai.com","path":"/v1","endpoint":"/chat/completions","api_key":"sk-legacy-perm","model_id":"gpt-4o","context_window":128000,"key_saved":true}`
	if err := os.WriteFile(byokPath, []byte(validJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatalf("LoadByokCredentials should tighten 0644 file: %v", err)
	}
	if creds == nil || creds.APIKey != "sk-legacy-perm" {
		t.Fatalf("loaded creds = %+v", creds)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(byokPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("byok.json mode = %#o, want 0600", info.Mode().Perm())
		}
	}

	// Corrupt byok.json must not block overwriting with explicit fresh BYOK input.
	if err := os.WriteFile(byokPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:  "https://api.openai.com",
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-fresh",
		ModelID:  "gpt-4o",
	}, false, true)
	if err != nil || ep.APIKey != "sk-fresh" {
		t.Fatalf("ResolveByokEndpoint with fresh input over corrupt file = (%+v, %v)", ep, err)
	}
}

func TestByokPathProxyGuardsHostOriginMethodAndUpstreamRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-chat" {
			http.Redirect(w, r, "http://169.254.169.254/latest", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	proxy, err := startByokPathProxy(ByokCredentials{
		Protocol: "openai-chat",
		BaseURL:  upstream.URL,
		Path:     "",
		Endpoint: "/redirect-chat",
	}, nil)
	if err != nil {
		t.Fatalf("startByokPathProxy: %v", err)
	}
	defer proxy.Close()

	// Non-loopback Host header (DNS rebinding) is rejected.
	reqBadHost, _ := http.NewRequest(http.MethodPost, proxy.GatewayURL()+"/v1/chat/completions", nil)
	reqBadHost.Host = "evil.example.com"
	respBadHost, err := http.DefaultClient.Do(reqBadHost)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBadHost.Body.Close()
	if respBadHost.StatusCode != http.StatusForbidden {
		t.Fatalf("rebound host status = %d, want 403", respBadHost.StatusCode)
	}

	// Browser Origin header is rejected.
	reqOrigin, _ := http.NewRequest(http.MethodPost, proxy.GatewayURL()+"/v1/chat/completions", nil)
	reqOrigin.Header.Set("Origin", "https://evil.example.com")
	respOrigin, err := http.DefaultClient.Do(reqOrigin)
	if err != nil {
		t.Fatal(err)
	}
	_ = respOrigin.Body.Close()
	if respOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", respOrigin.StatusCode)
	}

	// Disallowed HTTP method is rejected.
	reqDelete, _ := http.NewRequest(http.MethodDelete, proxy.GatewayURL()+"/v1/chat/completions", nil)
	respDelete, err := http.DefaultClient.Do(reqDelete)
	if err != nil {
		t.Fatal(err)
	}
	_ = respDelete.Body.Close()
	if respDelete.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status = %d, want 405", respDelete.StatusCode)
	}

	// Upstream 3xx redirect is blocked with 502 instead of forwarded to Pi.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	respRedirect, err := client.Post(proxy.GatewayURL()+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = respRedirect.Body.Close()
	if respRedirect.StatusCode != http.StatusBadGateway {
		t.Fatalf("upstream 3xx status = %d, want 502", respRedirect.StatusCode)
	}
}

func TestResolveByokEndpointConcurrencyValidationAndRoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	u64 := func(v uint64) *uint64 { return &v }

	for _, bad := range []uint64{0, 65, 100} {
		_, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
			BaseURL:     "http://127.0.0.1:8080",
			Path:        "/v1",
			Endpoint:    "/chat/completions",
			Protocol:    "openai-chat",
			APIKey:      "sk-test",
			ModelID:     "demo",
			Concurrency: u64(bad),
		}, true, true)
		var msErr *ModelSourceError
		if !errors.As(err, &msErr) || msErr.Code != "BYOK_INVALID_CONFIG" {
			t.Fatalf("concurrency=%d error = %+v (%v), want BYOK_INVALID_CONFIG", bad, msErr, err)
		}
	}

	ep64, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:     "http://127.0.0.1:8080",
		Path:        "/v1",
		Endpoint:    "/chat/completions",
		Protocol:    "openai-chat",
		APIKey:      "sk-test",
		ModelID:     "demo",
		Concurrency: u64(64),
	}, true, true)
	if err != nil || ep64.Concurrency != 64 {
		t.Fatalf("ResolveByokEndpoint(64) = (%+v, %v), want concurrency=64", ep64, err)
	}

	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:     "http://127.0.0.1:8080",
		Path:        "/v1",
		Endpoint:    "/chat/completions",
		Protocol:    "openai-chat",
		APIKey:      "sk-test",
		ModelID:     "demo",
		Concurrency: u64(4),
	}, true, true)
	if err != nil {
		t.Fatalf("ResolveByokEndpoint valid concurrency error: %v", err)
	}
	if ep.Concurrency != 4 {
		t.Fatalf("ep.Concurrency = %d, want 4", ep.Concurrency)
	}

	creds := ByokCredentials{
		BaseURL:     ep.BaseURL,
		Path:        ep.Path,
		Endpoint:    ep.Endpoint,
		Protocol:    ep.Protocol,
		APIKey:      ep.APIKey,
		ModelID:     ep.ModelID,
		Concurrency: ep.Concurrency,
		KeySaved:    true,
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatalf("SaveByokCredentials: %v", err)
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil || loaded == nil {
		t.Fatalf("LoadByokCredentials = %+v, %v", loaded, err)
	}
	if loaded.Concurrency != 4 || loaded.EffectiveConcurrency() != 4 {
		t.Fatalf("loaded concurrency = (%d, effective=%d), want (4, 4)", loaded.Concurrency, loaded.EffectiveConcurrency())
	}
	summary := ByokSummaryFrom(loaded)
	if summary.Concurrency == nil || *summary.Concurrency != 4 {
		t.Fatalf("ByokSummary.Concurrency = %v, want 4", summary.Concurrency)
	}

	// Omitting Concurrency resets it back to auto (0).
	clearedEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:  "http://127.0.0.1:8080",
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		ModelID:  "demo",
	}, true, true)
	if err != nil {
		t.Fatalf("ResolveByokEndpoint clear concurrency error: %v", err)
	}
	if clearedEp.Concurrency != 0 {
		t.Fatalf("clearedEp.Concurrency = %d, want 0", clearedEp.Concurrency)
	}
}

func TestProbeByokUpstreamPrivatePropsSlots(t *testing.T) {
	var propsHits int
	propsBody := `{"total_slots":4,"default_generation_settings":{"n_ctx":8192}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"demo","context_length":32768}]}`)
		case "/props":
			propsHits++
			_, _ = io.WriteString(w, propsBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()

	// 1. Private endpoint without manual concurrency probes llama.cpp /props.
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:  srv.URL,
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-private",
		ModelID:  "demo",
	}, true, true)
	if err != nil {
		t.Fatalf("ResolveByokEndpoint: %v", err)
	}
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream: %v", err)
	}
	if propsHits != 1 {
		t.Fatalf("propsHits = %d, want 1", propsHits)
	}
	if creds.Concurrency != 0 || creds.ProbedSlots != 4 || creds.EffectiveConcurrency() != 4 {
		t.Fatalf("creds concurrency=(%d, probed=%d, effective=%d), want (0, 4, 4)", creds.Concurrency, creds.ProbedSlots, creds.EffectiveConcurrency())
	}
	// Summary exposes only manual overrides, never probed_slots.
	if summary := ByokSummaryFrom(&creds); summary.Concurrency != nil {
		t.Fatalf("ByokSummary.Concurrency = %d, want nil for probed-only slots", *summary.Concurrency)
	}

	// 2. Non-llama.cpp /props payload without discriminator keys is ignored.
	propsBody = `{"total_slots":4,"service":"other"}`
	creds, err = ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream non-llama: %v", err)
	}
	if creds.ProbedSlots != 0 || creds.EffectiveConcurrency() != 0 {
		t.Fatalf("non-llama /props should be ignored, got probed=%d", creds.ProbedSlots)
	}

	// 3. Out-of-range total_slots is ignored.
	propsBody = `{"total_slots":65,"default_generation_settings":{}}`
	creds, err = ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream out-of-range: %v", err)
	}
	if creds.ProbedSlots != 0 {
		t.Fatalf("out-of-range total_slots should be ignored, got probed=%d", creds.ProbedSlots)
	}

	// 4. Manual concurrency takes precedence over probed slots (and non-chat skips /props).
	propsBody = `{"total_slots":4,"default_generation_settings":{}}`
	manual := uint64(2)
	manualEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:     srv.URL,
		Path:        "/v1",
		Endpoint:    "/chat/completions",
		Protocol:    "openai-chat",
		APIKey:      "sk-private",
		ModelID:     "demo",
		Concurrency: &manual,
	}, true, true)
	if err != nil {
		t.Fatalf("ResolveByokEndpoint manual: %v", err)
	}
	creds, err = ProbeByokUpstream(t.Context(), srv.Client(), manualEp)
	if err != nil {
		t.Fatalf("ProbeByokUpstream manual: %v", err)
	}
	if creds.Concurrency != 2 || creds.ProbedSlots != 0 || creds.EffectiveConcurrency() != 2 {
		t.Fatalf("manual creds = (%d, probed=%d, effective=%d), want (2, 0, 2)", creds.Concurrency, creds.ProbedSlots, creds.EffectiveConcurrency())
	}

	// 5. Public endpoint never probes /props.
	hitsBeforePublic := propsHits
	publicEp := ep
	publicEp.Private = false
	creds, err = ProbeByokUpstream(t.Context(), srv.Client(), publicEp)
	if err != nil {
		t.Fatalf("ProbeByokUpstream public: %v", err)
	}
	if propsHits != hitsBeforePublic {
		t.Fatalf("public endpoint must not probe /props, hits %d -> %d", hitsBeforePublic, propsHits)
	}
	if creds.ProbedSlots != 0 {
		t.Fatalf("public endpoint ProbedSlots = %d, want 0", creds.ProbedSlots)
	}
	if creds.ThinkingControl != piThinkingControlNone {
		t.Fatalf("public endpoint ThinkingControl = %q, want %q", creds.ThinkingControl, piThinkingControlNone)
	}
}

func TestProbeByokUpstreamDetectsLlamaThinkingControl(t *testing.T) {
	for _, tc := range []struct {
		name              string
		protocol          string
		endpoint          string
		manualConcurrency uint64
		propsStatus       int
		propsBody         string
		wantControl       string
		wantPropsCalls    int
	}{
		{
			name:           "reasoning_effort template maps to reasoning_effort_none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusOK,
			propsBody:      `{"chat_template":"{%- set eff = reasoning_effort if reasoning_effort is defined else 0.9 -%}"}`,
			wantControl:    piThinkingControlReasoningEffortNone,
			wantPropsCalls: 1,
		},
		{
			name:           "enable_thinking template maps to qwen_chat_template",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusOK,
			propsBody:      `{"chat_template":"{%- if enable_thinking is defined and enable_thinking is false -%}"}`,
			wantControl:    piThinkingControlQwenChatTemplate,
			wantPropsCalls: 1,
		},
		{
			name:           "non-llama 404 props maps to none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusNotFound,
			propsBody:      `{"error":"not found"}`,
			wantControl:    piThinkingControlNone,
			wantPropsCalls: 1,
		},
		{
			name:           "non-llama 501 props maps to none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusNotImplemented,
			propsBody:      `{"error":"not implemented"}`,
			wantControl:    piThinkingControlNone,
			wantPropsCalls: 1,
		},
		{
			name:           "transient 503 props while loading model does not persist none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusServiceUnavailable,
			propsBody:      `{"error":{"message":"Loading model"}}`,
			wantControl:    "",
			wantPropsCalls: 1,
		},
		{
			name:           "transient 502 props does not persist none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusBadGateway,
			propsBody:      `{"error":"bad gateway"}`,
			wantControl:    "",
			wantPropsCalls: 1,
		},
		{
			name:           "transient 429 props does not persist none",
			protocol:       "openai-chat",
			endpoint:       "/chat/completions",
			propsStatus:    http.StatusTooManyRequests,
			propsBody:      `{"error":"rate limited"}`,
			wantControl:    "",
			wantPropsCalls: 1,
		},
		{
			name:           "openai-responses skips thinking control even when /props runs for slots",
			protocol:       "openai-responses",
			endpoint:       "/responses",
			propsStatus:    http.StatusOK,
			propsBody:      `{"chat_template":"{%- set eff = reasoning_effort -%}"}`,
			wantControl:    "",
			wantPropsCalls: 1,
		},
		{
			name:              "openai-responses with manual concurrency skips /props probe",
			protocol:          "openai-responses",
			endpoint:          "/responses",
			manualConcurrency: 2,
			propsStatus:       http.StatusOK,
			propsBody:         `{"chat_template":"{%- set eff = reasoning_effort -%}"}`,
			wantControl:       "",
			wantPropsCalls:    0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			propsCalls := 0
			var seenPropsAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/chat/completions":
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
				case "/v1/responses":
					_, _ = io.WriteString(w, `{"output":[{"type":"message"}]}`)
				case "/v1/models":
					_, _ = io.WriteString(w, `{"data":[{"id":"demo-model","context_length":65536}]}`)
				case "/props":
					propsCalls++
					seenPropsAuth = r.Header.Get("Authorization")
					w.WriteHeader(tc.propsStatus)
					_, _ = io.WriteString(w, tc.propsBody)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			stateDir := t.TempDir()
			input := &wire.ByokConfigInput{
				BaseURL:  srv.URL,
				Path:     "/v1",
				Endpoint: tc.endpoint,
				Protocol: tc.protocol,
				APIKey:   "sk-llama",
				ModelID:  "demo-model",
			}
			if tc.manualConcurrency > 0 {
				c := tc.manualConcurrency
				input.Concurrency = &c
			}
			ep, err := ResolveByokEndpoint(stateDir, input, true, true)
			if err != nil {
				t.Fatalf("ResolveByokEndpoint: %v", err)
			}
			creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
			if err != nil {
				t.Fatalf("ProbeByokUpstream: %v", err)
			}
			if creds.ThinkingControl != tc.wantControl {
				t.Fatalf("ThinkingControl = %q, want %q", creds.ThinkingControl, tc.wantControl)
			}
			if propsCalls != tc.wantPropsCalls {
				t.Fatalf("/props calls = %d, want %d", propsCalls, tc.wantPropsCalls)
			}
			if tc.wantPropsCalls > 0 && seenPropsAuth != "Bearer sk-llama" {
				t.Fatalf("/props Authorization = %q, want Bearer sk-llama", seenPropsAuth)
			}
			if err := SaveByokCredentials(stateDir, creds); err != nil {
				t.Fatalf("SaveByokCredentials: %v", err)
			}
			loaded, err := LoadByokCredentials(stateDir)
			if err != nil {
				t.Fatalf("LoadByokCredentials: %v", err)
			}
			if loaded.ThinkingControl != tc.wantControl {
				t.Fatalf("loaded ThinkingControl = %q, want %q", loaded.ThinkingControl, tc.wantControl)
			}
		})
	}
}

func TestProbeByokUpstreamDetectsNativeJSONSchema(t *testing.T) {
	sseStreaming := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"{\"ok\":"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"true}"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	sseStreamingFalse := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"{\"ok\":"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"false}"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	sseBufferedSingleChunk := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"{\"ok\":true}"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	ssePlainText := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"OK"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	sseLeakedThink := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"<think>plan</think>"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"{\"ok\":true}"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	sseSingleChunkMessage := strings.Join([]string{
		`data: {"choices":[{"message":{"content":"{\"ok\":true}"}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	for _, tc := range []struct {
		name              string
		protocol          string
		endpoint          string
		propsBody         string
		schemaStatus      int
		schemaContentType string
		schemaBody        string
		wantNativeSchema  string
		wantSchemaCalls   int
		wantThinkingField string
	}{
		{
			name:              "enforced streaming SSE json_schema maps to supported_streaming and forwards reasoning_effort none",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			propsBody:         `{"chat_template":"{%- set eff = reasoning_effort if reasoning_effort is defined else 0.9 -%}"}`,
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        sseStreaming,
			wantNativeSchema:  piNativeJSONSchemaSupportedStreaming,
			wantSchemaCalls:   1,
			wantThinkingField: "reasoning_effort",
		},
		{
			name:              "enforced streaming SSE json_schema forwards qwen chat_template_kwargs enable_thinking false",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			propsBody:         `{"chat_template":"{%- if enable_thinking is defined -%}"}`,
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        sseStreamingFalse,
			wantNativeSchema:  piNativeJSONSchemaSupportedStreaming,
			wantSchemaCalls:   1,
			wantThinkingField: "chat_template_kwargs",
		},
		{
			name:              "enforced single-chunk SSE delta json_schema maps to supported_streaming",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        sseBufferedSingleChunk,
			wantNativeSchema:  piNativeJSONSchemaSupportedStreaming,
			wantSchemaCalls:   1,
		},
		{
			name:              "enforced SSE keep-alive comment with single delta chunk maps to supported_streaming",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "application/octet-stream",
			schemaBody:        ": keep-alive\n\n" + sseBufferedSingleChunk,
			wantNativeSchema:  piNativeJSONSchemaSupportedStreaming,
			wantSchemaCalls:   1,
		},
		{
			name:              "enforced SSE message-only json_schema maps to supported_buffered",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        sseSingleChunkMessage,
			wantNativeSchema:  piNativeJSONSchemaSupportedBuffered,
			wantSchemaCalls:   1,
		},
		{
			name:              "enforced non-SSE JSON body maps to supported_buffered",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "application/json",
			schemaBody:        `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"}}]}`,
			wantNativeSchema:  piNativeJSONSchemaSupportedBuffered,
			wantSchemaCalls:   1,
		},
		{
			name:              "ignored response_format returning plain SSE text maps to unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        ssePlainText,
			wantNativeSchema:  piNativeJSONSchemaUnsupported,
			wantSchemaCalls:   1,
		},
		{
			name:              "leaked think tags around json maps to unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "text/event-stream",
			schemaBody:        sseLeakedThink,
			wantNativeSchema:  piNativeJSONSchemaUnsupported,
			wantSchemaCalls:   1,
		},
		{
			name:              "extra property or wrong value type maps to unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusOK,
			schemaContentType: "application/json",
			schemaBody:        `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":\"yes\"}"}}]}`,
			wantNativeSchema:  piNativeJSONSchemaUnsupported,
			wantSchemaCalls:   1,
		},
		{
			name:              "HTTP 400 rejecting response_format maps to unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusBadRequest,
			schemaContentType: "application/json",
			schemaBody:        `{"error":{"message":"response_format json_schema is not supported"}}`,
			wantNativeSchema:  piNativeJSONSchemaUnsupported,
			wantSchemaCalls:   1,
		},
		{
			name:              "HTTP 501 rejecting response_format maps to unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusNotImplemented,
			schemaContentType: "application/json",
			schemaBody:        `{"error":"not implemented"}`,
			wantNativeSchema:  piNativeJSONSchemaUnsupported,
			wantSchemaCalls:   1,
		},
		{
			name:              "transient HTTP 503 does not persist unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusServiceUnavailable,
			schemaContentType: "application/json",
			schemaBody:        `{"error":{"message":"Loading model"}}`,
			wantNativeSchema:  "",
			wantSchemaCalls:   1,
		},
		{
			name:              "transient HTTP 429 does not persist unsupported",
			protocol:          "openai-chat",
			endpoint:          "/chat/completions",
			schemaStatus:      http.StatusTooManyRequests,
			schemaContentType: "application/json",
			schemaBody:        `{"error":"rate limited"}`,
			wantNativeSchema:  "",
			wantSchemaCalls:   1,
		},
		{
			name:             "openai-responses skips chat json_schema probe",
			protocol:         "openai-responses",
			endpoint:         "/responses",
			schemaStatus:     http.StatusOK,
			schemaBody:       `{"output":[{"type":"message"}]}`,
			wantNativeSchema: "",
			wantSchemaCalls:  0,
		},
		{
			name:             "anthropic skips chat json_schema probe",
			protocol:         "anthropic",
			endpoint:         "/messages",
			schemaStatus:     http.StatusOK,
			schemaBody:       `{"content":[{"type":"text","text":"OK"}]}`,
			wantNativeSchema: "",
			wantSchemaCalls:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schemaCalls := 0
			var lastSchemaPayload map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/chat/completions":
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if _, hasSchema := body["response_format"]; hasSchema {
						schemaCalls++
						lastSchemaPayload = body
						if tc.schemaContentType != "" {
							w.Header().Set("Content-Type", tc.schemaContentType)
						}
						w.WriteHeader(tc.schemaStatus)
						_, _ = io.WriteString(w, tc.schemaBody)
						return
					}
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
				case "/v1/responses":
					_, _ = io.WriteString(w, `{"output":[{"type":"message"}]}`)
				case "/v1/messages":
					_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"OK"}]}`)
				case "/v1/models":
					_, _ = io.WriteString(w, `{"data":[{"id":"demo-model","context_length":65536}]}`)
				case "/props":
					if tc.propsBody != "" {
						_, _ = io.WriteString(w, tc.propsBody)
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			stateDir := t.TempDir()
			ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
				BaseURL:  srv.URL,
				Path:     "/v1",
				Endpoint: tc.endpoint,
				Protocol: tc.protocol,
				APIKey:   "sk-schema",
				ModelID:  "demo-model",
			}, true, true)
			if err != nil {
				t.Fatalf("ResolveByokEndpoint: %v", err)
			}
			creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
			if err != nil {
				t.Fatalf("ProbeByokUpstream: %v", err)
			}
			if creds.NativeJSONSchema != tc.wantNativeSchema {
				t.Fatalf("NativeJSONSchema = %q, want %q", creds.NativeJSONSchema, tc.wantNativeSchema)
			}
			if schemaCalls != tc.wantSchemaCalls {
				t.Fatalf("schema probe calls = %d, want %d", schemaCalls, tc.wantSchemaCalls)
			}
			if tc.wantThinkingField != "" {
				if _, ok := lastSchemaPayload[tc.wantThinkingField]; !ok {
					t.Fatalf("schema probe payload missing %q: %+v", tc.wantThinkingField, lastSchemaPayload)
				}
			}
			if tc.wantSchemaCalls > 0 {
				if stream, ok := lastSchemaPayload["stream"].(bool); !ok || !stream {
					t.Fatalf("schema probe stream = %#v, want true", lastSchemaPayload["stream"])
				}
				if _, has := lastSchemaPayload["max_tokens"]; has {
					t.Fatalf("schema probe must omit max_tokens: %+v", lastSchemaPayload)
				}
				if _, has := lastSchemaPayload["max_completion_tokens"]; has {
					t.Fatalf("schema probe must omit max_completion_tokens: %+v", lastSchemaPayload)
				}
			}
			if err := SaveByokCredentials(stateDir, creds); err != nil {
				t.Fatalf("SaveByokCredentials: %v", err)
			}
			loaded, err := LoadByokCredentials(stateDir)
			if err != nil {
				t.Fatalf("LoadByokCredentials: %v", err)
			}
			if loaded.NativeJSONSchema != tc.wantNativeSchema {
				t.Fatalf("loaded NativeJSONSchema = %q, want %q", loaded.NativeJSONSchema, tc.wantNativeSchema)
			}
		})
	}
}

func TestExtractByokModelRowsMaxModelLenFallbackAndPrecedence(t *testing.T) {
	doc := map[string]any{
		"data": []any{
			map[string]any{"id": "vllm-only", "max_model_len": float64(131072)},
			map[string]any{"id": "prefer-context-length", "context_length": float64(262144), "max_model_len": float64(65536)},
			map[string]any{"id": "prefer-context-window", "context_window": float64(200000), "max_model_len": float64(65536)},
			map[string]any{"id": "prefer-max-input", "max_input_tokens": float64(98304), "max_model_len": float64(65536)},
			map[string]any{"id": "zero-context-falls-back", "context_length": float64(0), "max_model_len": float64(49152)},
			map[string]any{"id": "invalid-max-model-len", "max_model_len": float64(0)},
		},
	}
	listed := extractByokListedModels(doc)
	got := make(map[string]*uint64, len(listed))
	for _, entry := range listed {
		got[entry.Item.ID] = entry.Item.ContextWindow
	}
	for id, want := range map[string]uint64{
		"vllm-only":               131072,
		"prefer-context-length":   262144,
		"prefer-context-window":   200000,
		"prefer-max-input":        98304,
		"zero-context-falls-back": 49152,
	} {
		if got[id] == nil || *got[id] != want {
			t.Fatalf("model %q ContextWindow = %v, want %d", id, got[id], want)
		}
	}
	if got["invalid-max-model-len"] != nil {
		t.Fatalf("invalid-max-model-len ContextWindow = %v, want nil", *got["invalid-max-model-len"])
	}
}

func TestProbeByokUpstreamDiscoversSupportedEffortsAndPersistsProfile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[
				{"id":"qwen4","max_model_len":131072,"supported_reasoning_efforts":["none","low","high","xhigh"]},
				{"id":"alt-field","max_model_len":65536,"reasoning_efforts":["low","high"]}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()

	// Without explicit ContextWindow: discovers both max_model_len and supported_reasoning_efforts.
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "qwen4",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatal(err)
	}
	wantEfforts := []string{"none", "low", "high", "xhigh"}
	if creds.ContextWindow != 131072 {
		t.Fatalf("ContextWindow = %d, want 131072", creds.ContextWindow)
	}
	if !slices.Equal(creds.SupportedEfforts, wantEfforts) {
		t.Fatalf("SupportedEfforts = %v, want %v", creds.SupportedEfforts, wantEfforts)
	}

	// Persist and reload via SaveByokCredentials / LoadByokCredentials.
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(loaded.SupportedEfforts, wantEfforts) {
		t.Fatalf("loaded SupportedEfforts = %v, want %v", loaded.SupportedEfforts, wantEfforts)
	}

	// WriteByokPiProfile writes "off": "none" and "medium": null into models.json.
	piDir, _, err := WriteByokPiProfile(stateDir, *loaded, srv.URL+"/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	model := readRawPiModelJSON(t, piDir, byokPiProviderID)
	if reasoning, ok := model["reasoning"].(bool); !ok || !reasoning {
		t.Fatalf("models.json reasoning = %#v, want true", model["reasoning"])
	}
	levelMap, ok := model["thinkingLevelMap"].(map[string]any)
	if !ok {
		t.Fatalf("models.json thinkingLevelMap = %#v, want object", model["thinkingLevelMap"])
	}
	if got, ok := levelMap["off"].(string); !ok || got != "none" {
		t.Fatalf("thinkingLevelMap[off] = %#v, want \"none\"", levelMap["off"])
	}
	for _, wantSet := range []string{"low", "high", "xhigh"} {
		if got, ok := levelMap[wantSet].(string); !ok || got != wantSet {
			t.Fatalf("thinkingLevelMap[%q] = %#v, want %q", wantSet, levelMap[wantSet], wantSet)
		}
	}
	for _, wantNull := range []string{"minimal", "medium", "max"} {
		val, present := levelMap[wantNull]
		if !present || val != nil {
			t.Fatalf("thinkingLevelMap[%q] = (%#v, present=%v), want (nil, true)", wantNull, val, present)
		}
	}

	// With explicit ContextWindow: preserves explicit window while still discovering SupportedEfforts.
	explicit := uint64(32768)
	explicitEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "qwen4", ContextWindow: &explicit,
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	explicitCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), explicitEp)
	if err != nil {
		t.Fatal(err)
	}
	if explicitCreds.ContextWindow != 32768 {
		t.Fatalf("explicit ContextWindow = %d, want 32768", explicitCreds.ContextWindow)
	}
	if !slices.Equal(explicitCreds.SupportedEfforts, wantEfforts) {
		t.Fatalf("explicit SupportedEfforts = %v, want %v", explicitCreds.SupportedEfforts, wantEfforts)
	}

	// Alternate reasoning_efforts field name is also recognized.
	altEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "alt-field",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	altCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), altEp)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(altCreds.SupportedEfforts, []string{"low", "high"}) {
		t.Fatalf("alt-field SupportedEfforts = %v, want [low high]", altCreds.SupportedEfforts)
	}
}

func TestProbeByokUpstreamOmittingEffortsPreservesLegacyThinkingLevelMap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-legacy","context_length":128000}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "gpt-legacy",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatal(err)
	}
	if creds.SupportedEfforts != nil {
		t.Fatalf("SupportedEfforts = %v, want nil", creds.SupportedEfforts)
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	rawByok, err := os.ReadFile(filepath.Join(stateDir, byokCredentialsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawByok), "supported_efforts") {
		t.Fatalf("byok.json should omit empty supported_efforts, got %s", rawByok)
	}

	piDir, _, err := WriteByokPiProfile(stateDir, creds, srv.URL+"/v1", "openai-completions")
	if err != nil {
		t.Fatal(err)
	}
	model := readRawPiModelJSON(t, piDir, byokPiProviderID)
	if reasoning, ok := model["reasoning"].(bool); !ok || !reasoning {
		t.Fatalf("models.json reasoning = %#v, want true", model["reasoning"])
	}
	levelMap, ok := model["thinkingLevelMap"].(map[string]any)
	if !ok {
		t.Fatalf("models.json thinkingLevelMap = %#v, want object", model["thinkingLevelMap"])
	}
	if _, hasOff := levelMap["off"]; hasOff {
		t.Fatalf("legacy thinkingLevelMap must omit \"off\", got %#v", levelMap)
	}
	for _, wantSet := range []string{"low", "medium", "high"} {
		if got, ok := levelMap[wantSet].(string); !ok || got != wantSet {
			t.Fatalf("legacy thinkingLevelMap[%q] = %#v, want %q", wantSet, levelMap[wantSet], wantSet)
		}
	}
	for _, wantNull := range []string{"minimal", "xhigh", "max"} {
		val, present := levelMap[wantNull]
		if !present || val != nil {
			t.Fatalf("legacy thinkingLevelMap[%q] = (%#v, present=%v), want (nil, true)", wantNull, val, present)
		}
	}
}

func TestByokSupportedEffortsSanitizesHostileInputsOnProbeAndLoad(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[
				{"id":"non-array","supported_reasoning_efforts":"high"},
				{"id":"unknown-only","supported_reasoning_efforts":["bogus","ultra",123,null]},
				{"id":"mixed","supported_reasoning_efforts":[42,true," OFF ","LOW","low","unknown","High","none","XHIGH"]}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		modelID string
		want    []string
	}{
		{"non-array", nil},
		{"unknown-only", nil},
		{"mixed", []string{"none", "low", "high", "xhigh"}},
	} {
		t.Run("probe_"+tc.modelID, func(t *testing.T) {
			ep, err := ResolveByokEndpoint(t.TempDir(), &wire.ByokConfigInput{
				BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: tc.modelID,
			}, true, true)
			if err != nil {
				t.Fatal(err)
			}
			creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
			if err != nil {
				t.Fatalf("ProbeByokUpstream failed on hostile input: %v", err)
			}
			if !slices.Equal(creds.SupportedEfforts, tc.want) {
				t.Fatalf("SupportedEfforts = %v, want %v", creds.SupportedEfforts, tc.want)
			}
		})
	}

	// Best-effort: /models failure never fails ProbeByokUpstream even with explicit ContextWindow.
	failingModelsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer failingModelsSrv.Close()
	explicit := uint64(65536)
	failEp, err := ResolveByokEndpoint(t.TempDir(), &wire.ByokConfigInput{
		BaseURL: failingModelsSrv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "alpha", ContextWindow: &explicit,
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	failCreds, err := ProbeByokUpstream(t.Context(), failingModelsSrv.Client(), failEp)
	if err != nil {
		t.Fatalf("ProbeByokUpstream failed when /models returned 500: %v", err)
	}
	if failCreds.ContextWindow != 65536 || failCreds.SupportedEfforts != nil {
		t.Fatalf("got (window=%d, efforts=%v), want (65536, nil)", failCreds.ContextWindow, failCreds.SupportedEfforts)
	}

	// Hostile/malformed supported_efforts in persisted byok.json must sanitize without failing load.
	for _, tc := range []struct {
		name     string
		rawField string
		want     []string
	}{
		{"non-array string", `"high"`, nil},
		{"non-array object", `{"low":true}`, nil},
		{"unknown tokens only", `["bogus","ultra",99]`, nil},
		{"mixed with off alias and duplicates", `[123," OFF ","LOW","low","bogus","High","none"]`, []string{"none", "low", "high"}},
	} {
		t.Run("load_"+tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			if err := privatefs.EnsureDir(stateDir); err != nil {
				t.Fatal(err)
			}
			raw := `{"schema":"localmodels.byok-credentials/v2","protocol":"openai-chat","base_url":"https://api.example.com","path":"/v1","endpoint":"/chat/completions","api_key":"sk-test","model_id":"alpha","context_window":131072,"supported_efforts":` + tc.rawField + `,"key_saved":true}`
			if err := privatefs.WriteFile(filepath.Join(stateDir, byokCredentialsFileName), []byte(raw), false); err != nil {
				t.Fatal(err)
			}
			creds, err := LoadByokCredentials(stateDir)
			if err != nil {
				t.Fatalf("LoadByokCredentials failed: %v", err)
			}
			if !slices.Equal(creds.SupportedEfforts, tc.want) {
				t.Fatalf("loaded SupportedEfforts = %v, want %v", creds.SupportedEfforts, tc.want)
			}
		})
	}
}

func TestProbeByokUpstreamReapplyPreservesOrClearsSavedEfforts(t *testing.T) {
	var modelsMu sync.Mutex
	modelsStatus := http.StatusInternalServerError
	modelsBody := ""
	setModels := func(status int, body string) {
		modelsMu.Lock()
		modelsStatus = status
		modelsBody = body
		modelsMu.Unlock()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			modelsMu.Lock()
			st, body := modelsStatus, modelsBody
			modelsMu.Unlock()
			w.WriteHeader(st)
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	savedEfforts := []string{"none", "low", "high", "xhigh"}
	if err := SaveByokCredentials(stateDir, ByokCredentials{
		Protocol:         "openai-chat",
		BaseURL:          srv.URL,
		Path:             "/v1",
		Endpoint:         "/chat/completions",
		ModelID:          "qwen4",
		ContextWindow:    131072,
		SupportedEfforts: savedEfforts,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Re-apply with nil input while /models returns 500 preserves saved SupportedEfforts.
	epNil, err := ResolveByokEndpoint(stateDir, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	credsNil, err := ProbeByokUpstream(t.Context(), srv.Client(), epNil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(credsNil.SupportedEfforts, savedEfforts) {
		t.Fatalf("re-apply (nil input, /models 500) SupportedEfforts = %v, want %v", credsNil.SupportedEfforts, savedEfforts)
	}

	// 2. Re-apply same origin + same model with explicit input while /models returns 500 preserves saved SupportedEfforts.
	epSame, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "qwen4",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	credsSame, err := ProbeByokUpstream(t.Context(), srv.Client(), epSame)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(credsSame.SupportedEfforts, savedEfforts) {
		t.Fatalf("re-apply (same model, /models 500) SupportedEfforts = %v, want %v", credsSame.SupportedEfforts, savedEfforts)
	}

	// 3. Switching to a different model while /models returns 500 must NOT inherit old SupportedEfforts.
	epOther, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "other-model",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	credsOther, err := ProbeByokUpstream(t.Context(), srv.Client(), epOther)
	if err != nil {
		t.Fatal(err)
	}
	if credsOther.SupportedEfforts != nil {
		t.Fatalf("switching model (/models 500) SupportedEfforts = %v, want nil", credsOther.SupportedEfforts)
	}

	// 4. Re-apply same model when /models returns 200 without supported_reasoning_efforts clears old SupportedEfforts.
	setModels(http.StatusOK, `{"data":[{"id":"qwen4","max_model_len":131072}]}`)
	credsCleared, err := ProbeByokUpstream(t.Context(), srv.Client(), epSame)
	if err != nil {
		t.Fatal(err)
	}
	if credsCleared.SupportedEfforts != nil {
		t.Fatalf("re-apply (/models 200 without efforts) SupportedEfforts = %v, want nil", credsCleared.SupportedEfforts)
	}

	// 5. Re-apply same model when /models returns 200 with updated efforts replaces saved SupportedEfforts.
	setModels(http.StatusOK, `{"data":[{"id":"qwen4","max_model_len":131072,"supported_reasoning_efforts":["low","high"]}]}`)
	credsUpdated, err := ProbeByokUpstream(t.Context(), srv.Client(), epSame)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(credsUpdated.SupportedEfforts, []string{"low", "high"}) {
		t.Fatalf("re-apply (/models 200 updated) SupportedEfforts = %v, want [low high]", credsUpdated.SupportedEfforts)
	}
}

func TestProbeByokUpstreamPassesReasoningEffortNoneWhenAdvertised(t *testing.T) {
	var mu sync.Mutex
	var chatBody map[string]any
	var responsesBody map[string]any
	var plainChatBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[
				{"id":"qwen4","max_model_len":24576,"supported_reasoning_efforts":["none","low","high","xhigh"]},
				{"id":"plain","max_model_len":131072}
			]}`)
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if body["model"] == "qwen4" {
				chatBody = body
			} else {
				plainChatBody = body
			}
			mu.Unlock()
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		case "/v1/responses":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			responsesBody = body
			mu.Unlock()
			_, _ = io.WriteString(w, `{"output":[{"type":"message"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	chatEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "qwen4",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), chatEp)
	if err != nil {
		t.Fatal(err)
	}
	if creds.ContextWindow != 24576 || !slices.Equal(creds.SupportedEfforts, []string{"none", "low", "high", "xhigh"}) {
		t.Fatalf("creds = %+v", creds)
	}
	mu.Lock()
	gotChatEffort := chatBody["reasoning_effort"]
	mu.Unlock()
	if gotChatEffort != "none" {
		t.Fatalf("openai-chat probe reasoning_effort = %#v, want \"none\"", gotChatEffort)
	}

	respEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/responses", Protocol: "openai-responses", ModelID: "qwen4",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeByokUpstream(t.Context(), srv.Client(), respEp); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotRespReasoning, _ := responsesBody["reasoning"].(map[string]any)
	mu.Unlock()
	if gotRespReasoning["effort"] != "none" {
		t.Fatalf("openai-responses probe reasoning = %#v, want {effort:none}", gotRespReasoning)
	}

	// Model without supported_reasoning_efforts omits reasoning_effort on probe.
	plainEp, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL: srv.URL, Path: "/v1", Endpoint: "/chat/completions", Protocol: "openai-chat", ModelID: "plain",
	}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeByokUpstream(t.Context(), srv.Client(), plainEp); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	_, hasPlainEffort := plainChatBody["reasoning_effort"]
	mu.Unlock()
	if hasPlainEffort {
		t.Fatalf("plain model probe unexpectedly sent reasoning_effort: %#v", plainChatBody)
	}
}

func TestProbeByokUpstreamPolyStrataStatus(t *testing.T) {
	var (
		statusHits atomic.Int32
		propsHits  atomic.Int32
		chatHits   atomic.Int32
		schemaHits atomic.Int32
		statusBody atomic.Value
		statusCode atomic.Int32
	)
	statusCode.Store(http.StatusOK)
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 8, "requested": 8},
		"structured_output": {
			"formats": ["json_object", "json_schema"],
			"method": "prompt_and_validate",
			"constrained_decoding": false,
			"stream_buffered": true
		}
	}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/status":
			statusHits.Add(1)
			code := int(statusCode.Load())
			w.WriteHeader(code)
			if code == http.StatusOK {
				_, _ = io.WriteString(w, statusBody.Load().(string))
			}
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"Qwen4-35B-A3B","context_window":262144,"supported_reasoning_efforts":["none","low","medium","high","xhigh"]}]}`)
		case "/props":
			propsHits.Add(1)
			_, _ = io.WriteString(w, `{"total_slots":2,"default_generation_settings":{"n_ctx":8192}}`)
		case "/v1/chat/completions":
			bodyBytes, _ := io.ReadAll(r.Body)
			if strings.Contains(string(bodyBytes), "response_format") {
				schemaHits.Add(1)
			}
			chatHits.Add(1)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	ep, err := ResolveByokEndpoint(stateDir, &wire.ByokConfigInput{
		BaseURL:  srv.URL,
		Path:     "/v1",
		Endpoint: "/chat/completions",
		Protocol: "openai-chat",
		APIKey:   "sk-strata",
		ModelID:  "Qwen4-35B-A3B",
	}, true, true)
	if err != nil {
		t.Fatalf("ResolveByokEndpoint: %v", err)
	}

	// 1. PolyStrata /v1/status provides concurrency.serving, engine="polystrata",
	// and marks native_json_schema="unsupported" without running a chat schema probe.
	creds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream: %v", err)
	}
	if statusHits.Load() != 1 {
		t.Fatalf("statusHits = %d, want 1", statusHits.Load())
	}
	if creds.ProbedSlots != 8 || creds.EffectiveConcurrency() != 8 {
		t.Fatalf("ProbedSlots/Effective = (%d, %d), want (8, 8)", creds.ProbedSlots, creds.EffectiveConcurrency())
	}
	if creds.Engine != "polystrata" {
		t.Fatalf("Engine = %q, want polystrata", creds.Engine)
	}
	if creds.NativeJSONSchema != piNativeJSONSchemaUnsupported {
		t.Fatalf("NativeJSONSchema = %q, want %q", creds.NativeJSONSchema, piNativeJSONSchemaUnsupported)
	}
	if creds.ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("ThinkingControl = %q, want %q", creds.ThinkingControl, piThinkingControlReasoningEffortNone)
	}
	if propsHits.Load() != 0 {
		t.Fatalf("expected zero /props probes when PolyStrata /v1/status supplies slots and thinking control, got %d", propsHits.Load())
	}
	if schemaHits.Load() != 0 {
		t.Fatalf("expected zero native json_schema chat probes when /v1/status reports stream_buffered=true, got %d", schemaHits.Load())
	}
	if err := SaveByokCredentials(stateDir, creds); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadByokCredentials(stateDir)
	if err != nil || loaded == nil || loaded.Engine != "polystrata" || loaded.ProbedSlots != 8 || loaded.NativeJSONSchema != piNativeJSONSchemaUnsupported || loaded.ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("reloaded creds = %+v, %v", loaded, err)
	}

	// 1b. Upgraded PolyStrata with XGrammar streaming skips both /props and dummy chat schema probe.
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"structured_output": {
			"formats": ["json_object", "json_schema"],
			"method": "xgrammar",
			"constrained_decoding": true,
			"stream_buffered": false
		}
	}`)
	upgradedCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream(upgraded PolyStrata): %v", err)
	}
	if upgradedCreds.NativeJSONSchema != piNativeJSONSchemaSupportedStreaming {
		t.Fatalf("upgraded NativeJSONSchema = %q, want %q", upgradedCreds.NativeJSONSchema, piNativeJSONSchemaSupportedStreaming)
	}
	if upgradedCreds.ThinkingControl != piThinkingControlReasoningEffortNone {
		t.Fatalf("upgraded ThinkingControl = %q, want %q", upgradedCreds.ThinkingControl, piThinkingControlReasoningEffortNone)
	}
	if propsHits.Load() != 0 || schemaHits.Load() != 0 {
		t.Fatalf("upgraded PolyStrata probed props=%d schema=%d, want 0/0", propsHits.Load(), schemaHits.Load())
	}

	// 1c. Constrained decoding with buffered streaming maps to supported_buffered and explicit thinking_control is preserved.
	statusBody.Store(`{
		"service": "strata",
		"loaded": true,
		"concurrency": {"serving": 4, "requested": 4},
		"thinking_control": "qwen_chat_template",
		"structured_output": {
			"constrained_decoding": true,
			"stream_buffered": true
		}
	}`)
	bufferedCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream(buffered PolyStrata): %v", err)
	}
	if bufferedCreds.NativeJSONSchema != piNativeJSONSchemaSupportedBuffered {
		t.Fatalf("buffered NativeJSONSchema = %q, want %q", bufferedCreds.NativeJSONSchema, piNativeJSONSchemaSupportedBuffered)
	}
	if bufferedCreds.ThinkingControl != piThinkingControlQwenChatTemplate {
		t.Fatalf("buffered ThinkingControl = %q, want %q", bufferedCreds.ThinkingControl, piThinkingControlQwenChatTemplate)
	}
	if schemaHits.Load() != 0 {
		t.Fatalf("buffered PolyStrata ran dummy schema probe %d times, want 0", schemaHits.Load())
	}

	// 2. Fail-open when /v1/status returns 404: falls back cleanly to /props total_slots.
	statusCode.Store(http.StatusNotFound)
	fallbackCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream(404 /v1/status): %v", err)
	}
	if fallbackCreds.Engine != "" {
		t.Fatalf("fallback Engine = %q, want empty", fallbackCreds.Engine)
	}
	if fallbackCreds.ProbedSlots != 2 {
		t.Fatalf("fallback ProbedSlots = %d, want 2 from /props", fallbackCreds.ProbedSlots)
	}

	// 3. Fail-open when /v1/status returns non-JSON.
	statusCode.Store(http.StatusOK)
	statusBody.Store(`not-json`)
	nonJSONCreds, err := ProbeByokUpstream(t.Context(), srv.Client(), ep)
	if err != nil {
		t.Fatalf("ProbeByokUpstream(non-json /v1/status): %v", err)
	}
	if nonJSONCreds.Engine != "" || nonJSONCreds.ProbedSlots != 2 {
		t.Fatalf("non-json fallback = (engine=%q, slots=%d), want (\"\", 2)", nonJSONCreds.Engine, nonJSONCreds.ProbedSlots)
	}

	// 4. Private-only HTTP client enforces requirePrivate=true even over port 443 (blocks public IPs).
	privateClient := byokHTTPClient(nil, true, true)
	defer privateClient.CloseIdleConnections()
	tr, ok := privateClient.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("byokHTTPClient(nil, true, true) missing DialContext")
	}
	if _, dialErr := tr.DialContext(t.Context(), "tcp", "93.184.216.34:443"); dialErr == nil {
		t.Fatal("byokHTTPClient(nil, true, true) dialed a public IP on port 443; requirePrivate=true must block it")
	}
}
