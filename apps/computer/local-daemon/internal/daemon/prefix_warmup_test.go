package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/clicredential"
	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func TestPrefixWarmupRunnerPrerequisitesAndUnsupported(t *testing.T) {
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token-a/static-prefixes/v1" {
			fetches.Add(1)
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	contentURL := ""
	piInstall := lingercontext.ProviderInstallation{}
	piReady := false
	var invoked atomic.Int32

	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return contentURL },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return piInstall, piReady
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		HTTPClient:          server.Client(),
		RunWarmup: func(context.Context, native.Profile, string, string, string, native.StrataPinSpec, json.RawMessage) error {
			invoked.Add(1)
			return nil
		},
	}

	target := localmodels.PrefixWarmupTarget{
		ModelID:       "qwen3-4b",
		PiModel:       "localmodels/qwen3-4b",
		Engine:        "polystrata",
		ContextTokens: 65536,
	}

	done, err := runner.Warmup(t.Context(), target)
	if err != nil || done {
		t.Fatalf("missing ContentURL: Warmup = (%t, %v), want (false, nil)", done, err)
	}

	contentURL = server.URL + "/token-a"
	done, err = runner.Warmup(t.Context(), target)
	if err != nil || done {
		t.Fatalf("missing Pi: Warmup = (%t, %v), want (false, nil)", done, err)
	}

	piReady = true
	piInstall = lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}
	done, err = runner.Warmup(t.Context(), target)
	if err != nil || !done {
		t.Fatalf("404 bundle: Warmup = (%t, %v), want (true, nil)", done, err)
	}
	done, err = runner.Warmup(t.Context(), target)
	if err != nil || !done {
		t.Fatalf("second 404 bundle: Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if fetches.Load() != 2 {
		t.Fatalf("404 fetch count = %d, want 2 (uncached)", fetches.Load())
	}
	if invoked.Load() != 0 {
		t.Fatalf("invoked = %d, want 0 when unsupported", invoked.Load())
	}
}

func TestPrefixWarmupRunnerRejectsInvalidV1Bundle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "non_positive_compact_threshold",
			payload: map[string]any{
				"version":                    1,
				"marker":                     lingercontext.StaticPrefixEndMarker,
				"compact_max_context_tokens": 0,
				"prefixes": map[string]any{
					"meta":      map[string]any{"full": "META", "compact": "META"},
					"alter_ego": map[string]any{"full": "ALTER", "compact": "ALTER"},
				},
			},
		},
		{
			name: "empty_marker",
			payload: map[string]any{
				"version":                    1,
				"marker":                     "   ",
				"compact_max_context_tokens": 128 * 1024,
				"prefixes": map[string]any{
					"meta":      map[string]any{"full": "META", "compact": "META"},
					"alter_ego": map[string]any{"full": "ALTER", "compact": "ALTER"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/conn/static-prefixes/v1" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tc.payload)
			}))
			defer server.Close()

			var invoked atomic.Int32
			runner := &PrefixWarmupRunner{
				ContentURL: func() string { return server.URL + "/conn" },
				PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
					return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
				},
				ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
				HTTPClient:          server.Client(),
				RunWarmup: func(context.Context, native.Profile, string, string, string, native.StrataPinSpec, json.RawMessage) error {
					invoked.Add(1)
					return nil
				},
			}

			done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
				ModelID:       "qwen3-4b",
				PiModel:       "localmodels/qwen3-4b",
				Engine:        "polystrata",
				ContextTokens: 65536,
			})
			if err == nil || done {
				t.Fatalf("Warmup = (%t, %v), want (false, non-nil error)", done, err)
			}
			if invoked.Load() != 0 {
				t.Fatalf("invoked = %d, want 0 for invalid bundle", invoked.Load())
			}
		})
	}
}

func TestPrefixWarmupRunnerSelectsVariantAndCleansTempDir(t *testing.T) {
	var fetchesA atomic.Int32
	var fetchesB atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conn-a/static-prefixes/v1":
			fetchesA.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":                    1,
				"marker":                     lingercontext.StaticPrefixEndMarker,
				"compact_max_context_tokens": 128 * 1024,
				"prefixes": map[string]any{
					"meta":      map[string]any{"full": "META-FULL-A", "compact": "META-COMPACT-A"},
					"alter_ego": map[string]any{"full": "ALTER-FULL-A", "compact": "ALTER-COMPACT-A"},
				},
			})
		case "/conn-b/static-prefixes/v1":
			fetchesB.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":                    1,
				"marker":                     lingercontext.StaticPrefixEndMarker,
				"compact_max_context_tokens": 128 * 1024,
				"prefixes": map[string]any{
					"meta":      map[string]any{"full": "META-FULL-B", "compact": "META-COMPACT-B"},
					"alter_ego": map[string]any{"full": "ALTER-FULL-B", "compact": "ALTER-COMPACT-B"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	type recordedCall struct {
		profile      native.Profile
		dir          string
		instructions string
		model        string
		pin          native.StrataPinSpec
		mcpConfig    json.RawMessage
	}
	var calls []recordedCall
	tempBase := filepath.Join(t.TempDir(), "op-tmp")
	contentURL := server.URL + "/conn-a"
	serviceCommand := []string{"/opt/bin/linger-computer", "--config", "/etc/c.json"}
	const toolGuide = "ToolGuide"
	const hostGuide = "HostEnvironmentGuide"

	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return contentURL },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{
				ExecutablePath: "/usr/local/bin/pi",
				Environment:    map[string]string{"FOO": "bar"},
			}, true
		},
		ManagedMCPExtension:  "/opt/tools/pi-mcp.mjs",
		ServiceCommand:       serviceCommand,
		ToolGuide:            toolGuide,
		HostEnvironmentGuide: hostGuide,
		TeamHubCLI:           true,
		TempBase:             tempBase,
		HTTPClient:           server.Client(),
		RunWarmup: func(_ context.Context, profile native.Profile, dir, instructionsFile, model string, pin native.StrataPinSpec, mcpConfig json.RawMessage) error {
			content, err := os.ReadFile(instructionsFile)
			if err != nil {
				t.Fatal(err)
			}
			calls = append(calls, recordedCall{
				profile:      profile,
				dir:          dir,
				instructions: string(content),
				model:        model,
				pin:          pin,
				mcpConfig:    append(json.RawMessage(nil), mcpConfig...),
			})
			return nil
		},
	}

	guides := lingercontext.PiDaemonStaticGuides(serviceCommand, toolGuide, hostGuide, true, true, true, false)

	// <= 128K selects compact variants.
	done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "model-compact",
		PiModel:       "localmodels/model-compact",
		Engine:        "polystrata",
		ContextTokens: 128 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("compact Warmup = (%t, %v)", done, err)
	}
	if len(calls) != 2 {
		t.Fatalf("compact calls = %d, want 2", len(calls))
	}
	if calls[0].pin != (native.StrataPinSpec{Name: "linger-meta", PrefillOnly: true, Resident: "ram", Anchor: lingercontext.StaticPrefixEndMarker}) {
		t.Fatalf("unexpected meta pin: %+v", calls[0].pin)
	}
	if calls[1].pin != (native.StrataPinSpec{Name: "linger-alter-ego", PrefillOnly: true, Resident: "ram", Anchor: lingercontext.StaticPrefixEndMarker}) {
		t.Fatalf("unexpected alter-ego pin: %+v", calls[1].pin)
	}
	wantMetaCompact := lingercontext.AssembleWarmupSystemPrompt("META-COMPACT-A", guides)
	wantAlterCompact := lingercontext.AssembleWarmupSystemPrompt("ALTER-COMPACT-A", guides)
	if calls[0].instructions != wantMetaCompact || calls[1].instructions != wantAlterCompact {
		t.Fatalf("compact instructions mismatch:\ngot[0]=%q\nwant[0]=%q\ngot[1]=%q\nwant[1]=%q",
			calls[0].instructions, wantMetaCompact, calls[1].instructions, wantAlterCompact)
	}
	if calls[0].profile.Env["FOO"] != "bar" || calls[0].profile.ManagedMCPExtension != "/opt/tools/pi-mcp.mjs" {
		t.Fatalf("unexpected profile: %+v", calls[0].profile)
	}
	// Temp workDir must be removed once Warmup finishes.
	if _, err := os.Stat(calls[0].dir); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %s removed, stat err = %v", calls[0].dir, err)
	}

	// Second call fetches fresh bundle; > 128K uses full variants.
	calls = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "model-full",
		PiModel:       "localmodels/model-full",
		Engine:        "strata",
		ContextTokens: 256 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("full Warmup = (%t, %v)", done, err)
	}
	if fetchesA.Load() != 2 {
		t.Fatalf("fetchesA = %d, want 2 (uncached)", fetchesA.Load())
	}
	if calls[0].instructions != lingercontext.AssembleWarmupSystemPrompt("META-FULL-A", guides) ||
		calls[1].instructions != lingercontext.AssembleWarmupSystemPrompt("ALTER-FULL-A", guides) {
		t.Fatalf("full instructions mismatch: %#v", calls)
	}

	// New ContentURL fetches fresh bundle.
	contentURL = server.URL + "/conn-b"
	calls = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "model-b",
		PiModel:       "localmodels/model-b",
		Engine:        "polystrata",
		ContextTokens: 0,
	})
	if err != nil || !done || fetchesB.Load() != 1 {
		t.Fatalf("reconnect Warmup = (%t, %v, fetchesB=%d)", done, err, fetchesB.Load())
	}
	if !strings.HasPrefix(calls[0].instructions, "META-FULL-B") {
		t.Fatalf("expected conn-b bundle after URL change, got %q", calls[0].instructions)
	}
}

func TestPrefixWarmupRunnerSelectsMinimalVariantWithCompactFallback(t *testing.T) {
	includeMinimal := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		meta := map[string]any{"full": "META-FULL", "compact": "META-COMPACT"}
		alter := map[string]any{"full": "ALTER-FULL", "compact": "ALTER-COMPACT"}
		payload := map[string]any{
			"version":                    1,
			"marker":                     lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens": 128 * 1024,
			"prefixes": map[string]any{
				"meta":      meta,
				"alter_ego": alter,
			},
		}
		if includeMinimal {
			meta["minimal"] = "META-MINIMAL"
			alter["minimal"] = "ALTER-MINIMAL"
			payload["minimal_max_context_tokens"] = 16 * 1024
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer server.Close()

	var instructions []string
	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ToolGuide:           "ToolGuide",
		TeamHubCLI:          true,
		HTTPClient:          server.Client(),
		RunWarmup: func(_ context.Context, _ native.Profile, _ string, instructionsFile, _ string, _ native.StrataPinSpec, _ json.RawMessage) error {
			data, err := os.ReadFile(instructionsFile)
			if err != nil {
				return err
			}
			instructions = append(instructions, string(data))
			return nil
		},
	}

	guides := lingercontext.PiDaemonStaticGuides(nil, "ToolGuide", "", true, true, true, false)
	done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "model-16k",
		PiModel:       "localmodels/model-16k",
		Engine:        "polystrata",
		ContextTokens: 16 * 1024,
	})
	if err != nil || !done || len(instructions) != 2 {
		t.Fatalf("minimal Warmup = (%t, %v, len=%d)", done, err, len(instructions))
	}
	if instructions[0] != lingercontext.AssembleWarmupSystemPrompt("META-MINIMAL", guides) ||
		instructions[1] != lingercontext.AssembleWarmupSystemPrompt("ALTER-MINIMAL", guides) {
		t.Fatalf("expected minimal prefixes, got %#v", instructions)
	}

	// Older Agent Service omits minimal variants: daemon safely falls back to compact.
	includeMinimal = false
	instructions = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "model-16k",
		PiModel:       "localmodels/model-16k",
		Engine:        "polystrata",
		ContextTokens: 16 * 1024,
	})
	if err != nil || !done || len(instructions) != 2 {
		t.Fatalf("fallback Warmup = (%t, %v, len=%d)", done, err, len(instructions))
	}
	if instructions[0] != lingercontext.AssembleWarmupSystemPrompt("META-COMPACT", guides) ||
		instructions[1] != lingercontext.AssembleWarmupSystemPrompt("ALTER-COMPACT", guides) {
		t.Fatalf("expected compact fallback, got %#v", instructions)
	}
}

func TestPrefixWarmupRunnerOpensAndClosesMCPServersOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                    1,
			"marker":                     lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens": 128 * 1024,
			"prefixes": map[string]any{
				"meta":      map[string]any{"full": "META", "compact": "META"},
				"alter_ego": map[string]any{"full": "ALTER", "compact": "ALTER"},
			},
		})
	}))
	defer server.Close()

	var opens atomic.Int32
	var closes atomic.Int32
	wantMCP := json.RawMessage(`{"mcpServers":{"computer":{"type":"http","url":"http://127.0.0.1:4321/mcp/warmup","tool_timeout_sec":600}}}`)
	var seenPins []string
	var seenConfigs []string

	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		HTTPClient:          server.Client(),
		WarmupMCPServers: func(context.Context) (json.RawMessage, func(), error) {
			opens.Add(1)
			return wantMCP, func() { closes.Add(1) }, nil
		},
		RunWarmup: func(_ context.Context, _ native.Profile, _ string, _ string, _ string, pin native.StrataPinSpec, mcpConfig json.RawMessage) error {
			if closes.Load() != 0 {
				t.Fatalf("MCP server closed before warm-up pin %s completed", pin.Name)
			}
			seenPins = append(seenPins, pin.Name)
			seenConfigs = append(seenConfigs, string(mcpConfig))
			return nil
		},
	}

	done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID: "qwen3-4b",
		PiModel: "localmodels/qwen3-4b",
		Engine:  "polystrata",
	})
	if err != nil || !done {
		t.Fatalf("Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if opens.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("WarmupMCPServers opens=%d closes=%d, want 1/1", opens.Load(), closes.Load())
	}
	if strings.Join(seenPins, ",") != "linger-meta,linger-alter-ego" {
		t.Fatalf("pins = %v", seenPins)
	}
	if len(seenConfigs) != 2 || seenConfigs[0] != string(wantMCP) || seenConfigs[1] != string(wantMCP) {
		t.Fatalf("mcpConfigs = %q, want %s for both pins", seenConfigs, wantMCP)
	}
}

func TestPrefixWarmupRunnerPassesWindowsGitBashQueryParamWhenNegotiated(t *testing.T) {
	var seenQueries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		seenQueries = append(seenQueries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                    1,
			"marker":                     lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens": 128 * 1024,
			"prefixes": map[string]any{
				"meta":      map[string]any{"full": "META", "compact": "META"},
				"alter_ego": map[string]any{"full": "ALTER", "compact": "ALTER"},
			},
		})
	}))
	defer server.Close()

	var report *bool
	var seenBashPaths []string
	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension:  "/opt/tools/pi-mcp.mjs",
		WindowsGitBashPath:   `C:\Linger\resources\runtime\git-bash\bin\bash.exe`,
		WindowsGitBashReport: func() *bool { return report },
		HTTPClient:           server.Client(),
		RunWarmup: func(_ context.Context, profile native.Profile, _ string, _ string, _ string, _ native.StrataPinSpec, _ json.RawMessage) error {
			seenBashPaths = append(seenBashPaths, profile.WindowsGitBashPath)
			return nil
		},
	}

	if done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{ModelID: "m1", PiModel: "localmodels/m1", Engine: "polystrata"}); err != nil || !done {
		t.Fatalf("unnegotiated Warmup = (%t, %v)", done, err)
	}
	disabled := false
	report = &disabled
	if done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{ModelID: "m1", PiModel: "localmodels/m1", Engine: "polystrata"}); err != nil || !done {
		t.Fatalf("windows_git_bash=0 Warmup = (%t, %v)", done, err)
	}
	enabled := true
	report = &enabled
	if done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{ModelID: "m1", PiModel: "localmodels/m1", Engine: "polystrata"}); err != nil || !done {
		t.Fatalf("windows_git_bash=1 Warmup = (%t, %v)", done, err)
	}

	wantQueries := []string{
		"shared_prefix_slot=1",
		"shared_prefix_slot=1&windows_git_bash=0",
		"shared_prefix_slot=1&windows_git_bash=1",
	}
	if !reflect.DeepEqual(seenQueries, wantQueries) {
		t.Fatalf("queries = %q, want %q", seenQueries, wantQueries)
	}
	if len(seenBashPaths) != 6 || seenBashPaths[0] != "" || seenBashPaths[2] != "" || seenBashPaths[4] != runner.WindowsGitBashPath {
		t.Fatalf("profile WindowsGitBashPaths = %q", seenBashPaths)
	}
}

func TestPrefixWarmupRunnerLocalMinimalThresholdMetaOnlyAndEffort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                          1,
			"marker":                           lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens":       128 * 1024,
			"minimal_max_context_tokens":       16 * 1024,
			"local_minimal_max_context_tokens": 64 * 1024,
			"prefixes": map[string]any{
				"meta":      map[string]any{"full": "META-FULL", "compact": "META-COMPACT", "minimal": "META-MINIMAL"},
				"alter_ego": map[string]any{"full": "ALTER-FULL", "compact": "ALTER-COMPACT", "minimal": "ALTER-MINIMAL"},
			},
		})
	}))
	defer server.Close()

	type call struct {
		pinName      string
		model        string
		effort       string
		instructions string
		hasDeadline  bool
	}
	var calls []call
	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ToolGuide:           "ToolGuide",
		TeamHubCLI:          true,
		HTTPClient:          server.Client(),
		RunWarmupWithEffort: func(ctx context.Context, _ native.Profile, _ string, instructionsFile, model, effort string, pin native.StrataPinSpec, _ json.RawMessage) error {
			data, err := os.ReadFile(instructionsFile)
			if err != nil {
				return err
			}
			_, hasDeadline := ctx.Deadline()
			calls = append(calls, call{
				pinName:      pin.Name,
				model:        model,
				effort:       effort,
				instructions: string(data),
				hasDeadline:  hasDeadline,
			})
			return nil
		},
	}

	guides := lingercontext.PiDaemonStaticGuides(nil, "ToolGuide", "", true, true, true, false)
	done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "localmodels-byok:Qwen4-35B-A3B",
		PiModel:       "localmodels-byok/Qwen4-35B-A3B",
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
		Effort:        "none",
		MetaOnly:      true,
		Timeout:       30 * time.Second,
	})
	if err != nil || !done {
		t.Fatalf("BYOK 24K Warmup = (%t, %v)", done, err)
	}
	if len(calls) != 1 {
		t.Fatalf("MetaOnly calls = %d, want 1", len(calls))
	}
	if calls[0].pinName != "linger-meta" || calls[0].effort != "none" || !calls[0].hasDeadline ||
		calls[0].instructions != lingercontext.AssembleWarmupSystemPrompt("META-MINIMAL", guides) {
		t.Fatalf("unexpected BYOK warmup call: %+v", calls[0])
	}

	// 128K BYOK stays compact.
	calls = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "localmodels-byok:gpt-4o",
		PiModel:       "localmodels-byok/gpt-4o",
		Engine:        "polystrata",
		ContextTokens: 128 * 1024,
		MetaOnly:      true,
	})
	if err != nil || !done || len(calls) != 1 {
		t.Fatalf("BYOK 128K Warmup = (%t, %v, len=%d)", done, err, len(calls))
	}
	if calls[0].instructions != lingercontext.AssembleWarmupSystemPrompt("META-COMPACT", guides) {
		t.Fatalf("expected compact prefix for 128K BYOK, got %q", calls[0].instructions)
	}
}

func writeWarmupSkillFixture(t *testing.T, workspaceDir, name, description string) {
	t.Helper()
	skillDir := filepath.Join(workspaceDir, ".agents", "skills", name)
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: %q\n---\n# %s\n", name, description, name)
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrefixWarmupRunnerPinsCommonMinimalSkills(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                          1,
			"marker":                           lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens":       128 * 1024,
			"minimal_max_context_tokens":       32 * 1024,
			"local_minimal_max_context_tokens": 64 * 1024,
			"prefixes": map[string]any{
				"meta":      map[string]any{"full": "META-FULL", "compact": "META-COMPACT", "minimal": "META-MINIMAL"},
				"alter_ego": map[string]any{"full": "ALTER-FULL", "compact": "ALTER-COMPACT", "minimal": "ALTER-MINIMAL"},
			},
		})
	}))
	defer server.Close()

	contextViewsDir := t.TempDir()
	universal := make([]native.PiSkillEntry, 13)
	for i := range universal {
		name := fmt.Sprintf("skill-%02d", i+1)
		universal[i] = native.PiSkillEntry{Name: name, Hint: "Hint for " + name}
	}
	for _, entry := range universal {
		writeWarmupSkillFixture(t, filepath.Join(contextViewsDir, "view-general", "workspace"), entry.Name, entry.Hint+".")
		writeWarmupSkillFixture(t, filepath.Join(contextViewsDir, "view-anotherme", "workspace"), entry.Name, entry.Hint+".")
	}
	for _, extra := range []string{"extra-1", "extra-2", "extra-3"} {
		writeWarmupSkillFixture(t, filepath.Join(contextViewsDir, "view-anotherme", "workspace"), extra, "Extra "+extra+".")
	}
	writeWarmupSkillFixture(t, filepath.Join(contextViewsDir, "view-outlier", "workspace"), "skill-01", "Hint for skill-01.")

	const model24K = "localmodels-lib-qwen4/Qwen4-24K"
	cache := native.NewPinnedMinimalSkillsCache()
	// Pre-populate stale pin to verify Warmup clears before executing and overwrites on success.
	cache.Set(model24K, []native.PiSkillEntry{{Name: "stale", Hint: "Stale"}})

	var seenInstructions []string
	var failSecond bool
	runner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ToolGuide:           "ToolGuide",
		TeamHubCLI:          true,
		ContextViewsDir:     contextViewsDir,
		PinnedSkills:        cache,
		HTTPClient:          server.Client(),
		RunWarmupWithEffort: func(_ context.Context, _ native.Profile, _ string, instructionsFile, model, _ string, _ native.StrataPinSpec, _ json.RawMessage) error {
			// Pin must be cleared before warmup completes so no Run observes an unconfirmed pin.
			if got := cache.Get(model); got != nil {
				t.Fatalf("cache should be cleared during warmup, got %#v", got)
			}
			data, err := os.ReadFile(instructionsFile)
			if err != nil {
				return err
			}
			seenInstructions = append(seenInstructions, string(data))
			if failSecond && len(seenInstructions) == 2 {
				return errors.New("polystrata prefill failed")
			}
			return nil
		},
	}

	baseGuides := lingercontext.PiDaemonStaticGuides(nil, "ToolGuide", "", true, true, true, false)
	wantSkillBlock := native.FormatPiMinimalSkillIndex(universal)
	wantGuidesWithSkills := append(append([]string(nil), baseGuides...), wantSkillBlock)

	// 1. Minimal local 24K warmup pins the 13 common skills before StaticPrefixEndMarker
	// in both linger-meta and linger-alter-ego, and publishes them only after success.
	done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4-24k",
		PiModel:       model24K,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("24K Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if len(seenInstructions) != 2 {
		t.Fatalf("24K warmup calls = %d, want 2", len(seenInstructions))
	}
	wantMeta := lingercontext.AssembleWarmupSystemPrompt("META-MINIMAL", wantGuidesWithSkills)
	wantAlter := lingercontext.AssembleWarmupSystemPrompt("ALTER-MINIMAL", wantGuidesWithSkills)
	if seenInstructions[0] != wantMeta || seenInstructions[1] != wantAlter {
		t.Fatalf("24K instructions mismatch:\ngot[0]=%q\nwant[0]=%q\ngot[1]=%q\nwant[1]=%q",
			seenInstructions[0], wantMeta, seenInstructions[1], wantAlter)
	}
	if got := cache.Get(model24K); !reflect.DeepEqual(got, universal) {
		t.Fatalf("published pinned skills = %#v, want %#v", got, universal)
	}

	// 2. Warmup error clears PinnedSkills and leaves it cleared.
	seenInstructions = nil
	failSecond = true
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4-24k",
		PiModel:       model24K,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
	})
	if err == nil || done {
		t.Fatalf("failing Warmup = (%t, %v), want (false, error)", done, err)
	}
	if got := cache.Get(model24K); got != nil {
		t.Fatalf("cache after failed warmup = %#v, want nil", got)
	}
	failSecond = false

	// 3. Early failure (missing bundle / 404 or missing Pi) clears stale pins immediately.
	cache.Set(model24K, universal)
	earlyFailRunner := *runner
	earlyFailRunner.ContentURL = func() string { return server.URL + "/missing" }
	done, err = earlyFailRunner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4-24k",
		PiModel:       model24K,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("404 Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if got := cache.Get(model24K); got != nil {
		t.Fatalf("cache after 404 unsupported warmup = %#v, want nil", got)
	}

	// 4. Compact/Full models (> 64K) do NOT include <skills> and clear any prior pin.
	const model128K = "localmodels-lib-qwen4/Qwen4-128K"
	cache.Set(model128K, universal)
	seenInstructions = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4-128k",
		PiModel:       model128K,
		Engine:        "polystrata",
		ContextTokens: 128 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("128K Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if len(seenInstructions) != 2 ||
		seenInstructions[0] != lingercontext.AssembleWarmupSystemPrompt("META-COMPACT", baseGuides) ||
		seenInstructions[1] != lingercontext.AssembleWarmupSystemPrompt("ALTER-COMPACT", baseGuides) {
		t.Fatalf("128K warmup unexpectedly included skills: %#v", seenInstructions)
	}
	if got := cache.Get(model128K); got != nil {
		t.Fatalf("128K cache = %#v, want nil", got)
	}

	// 5. DisableMicroPrefix=true on 24K omits <skills> and clears pin.
	cache.Set(model24K, universal)
	runner.DisableMicroPrefix = true
	seenInstructions = nil
	done, err = runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4-24k",
		PiModel:       model24K,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
	})
	if err != nil || !done {
		t.Fatalf("DisableMicroPrefix Warmup = (%t, %v), want (true, nil)", done, err)
	}
	if len(seenInstructions) != 2 ||
		seenInstructions[0] != lingercontext.AssembleWarmupSystemPrompt("META-MINIMAL", baseGuides) ||
		seenInstructions[1] != lingercontext.AssembleWarmupSystemPrompt("ALTER-MINIMAL", baseGuides) {
		t.Fatalf("DisableMicroPrefix warmup unexpectedly included skills: %#v", seenInstructions)
	}
	if got := cache.Get(model24K); got != nil {
		t.Fatalf("DisableMicroPrefix cache = %#v, want nil", got)
	}
}

func TestPrefixWarmupRunnerFencesSupersededAndCanceledWarmups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/conn/static-prefixes/v1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":                          1,
			"marker":                           lingercontext.StaticPrefixEndMarker,
			"compact_max_context_tokens":       128 * 1024,
			"minimal_max_context_tokens":       32 * 1024,
			"local_minimal_max_context_tokens": 64 * 1024,
			"prefixes": map[string]any{
				"meta":      map[string]any{"full": "META-FULL", "compact": "META-COMPACT", "minimal": "META-MINIMAL"},
				"alter_ego": map[string]any{"full": "ALTER-FULL", "compact": "ALTER-COMPACT", "minimal": "ALTER-MINIMAL"},
			},
		})
	}))
	defer server.Close()

	oldViews := t.TempDir()
	writeWarmupSkillFixture(t, filepath.Join(oldViews, "view-1", "workspace"), "old-skill", "Old skill.")
	newViews := t.TempDir()
	writeWarmupSkillFixture(t, filepath.Join(newViews, "view-1", "workspace"), "new-skill", "New skill.")

	const model = "localmodels-lib-qwen4/Qwen4-24K"
	cache := native.NewPinnedMinimalSkillsCache()
	inFirstRun := make(chan struct{})
	releaseFirstRun := make(chan struct{})

	firstRunner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ContextViewsDir:     oldViews,
		PinnedSkills:        cache,
		HTTPClient:          server.Client(),
		RunWarmupWithEffort: func(context.Context, native.Profile, string, string, string, string, native.StrataPinSpec, json.RawMessage) error {
			select {
			case <-inFirstRun:
			default:
				close(inFirstRun)
			}
			<-releaseFirstRun
			return nil
		},
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := firstRunner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
			ModelID:       "qwen4",
			PiModel:       model,
			Engine:        "polystrata",
			ContextTokens: 24 * 1024,
			MetaOnly:      true,
		})
		firstDone <- err
	}()
	<-inFirstRun

	// Superseding warmup completes with new-skill before the first finishes.
	secondRunner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ContextViewsDir:     newViews,
		PinnedSkills:        cache,
		HTTPClient:          server.Client(),
		RunWarmupWithEffort: func(context.Context, native.Profile, string, string, string, string, native.StrataPinSpec, json.RawMessage) error {
			return nil
		},
	}
	if done, err := secondRunner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4",
		PiModel:       model,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
		MetaOnly:      true,
	}); err != nil || !done {
		t.Fatalf("second Warmup = (%t, %v)", done, err)
	}

	// Release first warmup; its stale Commit must not overwrite second warmup's pin.
	close(releaseFirstRun)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Warmup err = %v", err)
	}
	wantNew := []native.PiSkillEntry{{Name: "new-skill", Hint: "New skill"}}
	if got := cache.Get(model); !reflect.DeepEqual(got, wantNew) {
		t.Fatalf("superseded warmup overwrote newer pin: got %#v, want %#v", got, wantNew)
	}

	// A warmup whose ctx is canceled while RunWarmupWithEffort returns nil must NOT commit.
	canceledCtx, cancel := context.WithCancel(t.Context())
	canceledRunner := &PrefixWarmupRunner{
		ContentURL: func() string { return server.URL + "/conn" },
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
		},
		ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
		ContextViewsDir:     oldViews,
		PinnedSkills:        cache,
		HTTPClient:          server.Client(),
		RunWarmupWithEffort: func(context.Context, native.Profile, string, string, string, string, native.StrataPinSpec, json.RawMessage) error {
			cancel()
			return nil
		},
	}
	done, err := canceledRunner.Warmup(canceledCtx, localmodels.PrefixWarmupTarget{
		ModelID:       "qwen4",
		PiModel:       model,
		Engine:        "polystrata",
		ContextTokens: 24 * 1024,
		MetaOnly:      true,
	})
	if done || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Warmup = (%t, %v), want (false, context.Canceled)", done, err)
	}
	if got := cache.Get(model); got != nil {
		t.Fatalf("canceled warmup committed pin: %#v", got)
	}
}

type pinnedSkillsTestViews struct{ root string }

func (v pinnedSkillsTestViews) ValidatedView(context.Context, string, json.RawMessage) (lingercontext.ViewRecord, error) {
	return lingercontext.ViewRecord{WorkspacePath: v.root}, nil
}

type pinnedSkillsFakeCLI struct{}

func (pinnedSkillsFakeCLI) Lookup(string, string) (clicredential.Installation, error) {
	return clicredential.Installation{}, nil
}

type pinnedSkillsLocalModels struct {
	*fakeLocalModels
	effectiveWindow int
	managedPiDir    string
}

func (m *pinnedSkillsLocalModels) PiModelEffectiveContextWindow(piModel string) int {
	if localmodels.NormalizeLocalPiModel(piModel) == "localmodels-lib-qwen4/Qwen4-24K" {
		return m.effectiveWindow
	}
	return 0
}

func (m *pinnedSkillsLocalModels) ManagedPiDirFor(piModel string) string {
	if localmodels.NormalizeLocalPiModel(piModel) == "localmodels-lib-qwen4/Qwen4-24K" {
		return m.managedPiDir
	}
	return ""
}

func TestDaemonApplyPinnedMinimalSkills(t *testing.T) {
	serviceCommand := []string{"/opt/linger/bin/linger-computer", "--config", "/etc/linger/config.json"}
	const (
		toolGuide   = "StaticToolGuide"
		teamHubBin  = "/opt/linger/cli"
		staticPart  = "StaticCoreMinimal"
		directModel = "localmodels-lib-qwen4/Qwen4-24K"
		legacyModel = "localmodels-library/localmodels-lib-qwen4/Qwen4-24K"
	)

	pinned := []native.PiSkillEntry{
		{Name: "alpha", Hint: "Alpha workflow"},
		{Name: "beta", Hint: "Beta workflow"},
		{Name: "gamma", Hint: "Gamma workflow"},
	}
	skillBlock := native.FormatPiMinimalSkillIndex(pinned)

	exactWS := t.TempDir()
	for _, entry := range pinned {
		writeWarmupSkillFixture(t, exactWS, entry.Name, entry.Hint+".")
	}
	supersetWS := t.TempDir()
	for _, entry := range pinned {
		writeWarmupSkillFixture(t, supersetWS, entry.Name, entry.Hint+".")
	}
	extraEntries := []native.PiSkillEntry{
		{Name: "extra-1", Hint: "Extra skill one"},
		{Name: "extra-2", Hint: "Extra skill two"},
	}
	for _, entry := range extraEntries {
		writeWarmupSkillFixture(t, supersetWS, entry.Name, entry.Hint+".")
	}
	wantExtraBlock := native.FormatPiAdditionalSkillIndex(extraEntries)

	missingWS := t.TempDir()
	for _, entry := range pinned[1:] {
		writeWarmupSkillFixture(t, missingWS, entry.Name, entry.Hint+".")
	}

	cache := native.NewPinnedMinimalSkillsCache()
	cache.Set(directModel, pinned)

	newResolver := func(workspace string, discoveredWindow int) lingercontext.ExecutionResolver {
		return lingercontext.ExecutionResolver{
			ServiceCommand: serviceCommand,
			TeamHubCLIBin:  teamHubBin,
			ToolGuide:      toolGuide,
			CLICredentials: pinnedSkillsFakeCLI{},
			Providers: map[string]lingercontext.ProviderInstallation{
				"pi": {
					Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true,
					DefaultModel: directModel,
					ContextWindows: map[string]int{
						directModel: discoveredWindow,
						legacyModel: discoveredWindow,
					},
				},
			},
			WorkspaceGrants: map[string]lingercontext.WorkspaceGrant{
				"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: workspace},
			},
			Views: pinnedSkillsTestViews{root: workspace},
			Registrations: map[string]lingercontext.RegistrationBinding{
				"reg-pi": {RegistrationID: "reg-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
			},
		}
	}

	guides := append(lingercontext.PiDaemonStaticGuides(serviceCommand, toolGuide, "", true, true, true, false), skillBlock)
	warmup := lingercontext.AssembleWarmupSystemPrompt(staticPart, guides)
	warmupBeforeAnchor := strings.TrimSuffix(warmup, lingercontext.StaticPrefixEndMarker)

	piCmd := protocol.Command{
		TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "reg-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	metaReq := func(model string) json.RawMessage {
		return json.RawMessage(`{
			"kind":"run.start",
			"runtime":{"type":"pi","model":"` + model + `"},
			"session_options":{"thread_name":"Meta","base_instructions":"Agent Persona","developer_instructions":"` + staticPart + `\n\n` + lingercontext.StaticPrefixEndMarker + `\n\nDynamicMeta"},
			"session":{},
			"input":{"type":"text","text":"Hi"}
		}`)
	}
	alterReq := func(model string) json.RawMessage {
		return json.RawMessage(`{
			"kind":"run.start",
			"runtime":{"type":"pi","model":"` + model + `"},
			"session_options":{"thread_name":"AlterEgo","base_instructions":"` + staticPart + `\n\n` + lingercontext.StaticPrefixEndMarker + `\n\nDynamicAlterEgo"},
			"session":{},
			"input":{"type":"text","text":"Hi"}
		}`)
	}

	d := &Daemon{
		pinnedMinimalSkills: cache,
		localModels: &pinnedSkillsLocalModels{
			fakeLocalModels: &fakeLocalModels{},
			effectiveWindow: 24 * 1024,
			managedPiDir:    "/tmp/pi-agent",
		},
	}

	// 1. Meta + AlterEgo exact byte-for-byte prefix alignment with warmup.
	for _, tc := range []struct {
		name string
		req  json.RawMessage
	}{
		{"meta_direct", metaReq(directModel)},
		{"alter_ego_direct", alterReq(directModel)},
		{"meta_legacy_selector", metaReq(legacyModel)},
		{"meta_pi_default", metaReq("pi-default")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := newResolver(exactWS, 24*1024).Resolve(t.Context(), piCmd, tc.req)
			if err != nil {
				t.Fatal(err)
			}
			d.applyLocalModelPiProfile(&spec)
			spec.ContextWindow = d.resolveLocalModelContextWindow(spec.Provider, spec.Model, spec.ContextWindow)
			d.applyPinnedMinimalSkills(&spec)
			if !spec.SkillsIndexed {
				t.Fatalf("%s: SkillsIndexed = false, want true", tc.name)
			}
			if !strings.HasPrefix(spec.SystemPrompt, warmupBeforeAnchor) {
				t.Fatalf("%s warmup prefix mismatch:\nwarmupBeforeAnchor=%q\nsystemPrompt=%q", tc.name, warmupBeforeAnchor, spec.SystemPrompt)
			}
			if strings.Contains(spec.SystemPrompt, "<additional-skills>") {
				t.Fatalf("%s unexpectedly added <additional-skills>:\n%s", tc.name, spec.SystemPrompt)
			}
		})
	}

	// 2. Superset agent matches exact warmup prefix and appends <additional-skills> after dynamic tail.
	supersetSpec, err := newResolver(supersetWS, 24*1024).Resolve(t.Context(), piCmd, metaReq(directModel))
	if err != nil {
		t.Fatal(err)
	}
	d.applyLocalModelPiProfile(&supersetSpec)
	supersetSpec.ContextWindow = d.resolveLocalModelContextWindow(supersetSpec.Provider, supersetSpec.Model, supersetSpec.ContextWindow)
	d.applyPinnedMinimalSkills(&supersetSpec)
	if !supersetSpec.SkillsIndexed || !strings.HasPrefix(supersetSpec.SystemPrompt, warmupBeforeAnchor) ||
		!strings.HasSuffix(supersetSpec.SystemPrompt, "\n\nDynamicMeta\n\n"+wantExtraBlock) {
		t.Fatalf("superset mismatch: SkillsIndexed=%t prompt=%q", supersetSpec.SkillsIndexed, supersetSpec.SystemPrompt)
	}

	// 3. Live effective posture reloaded at 128K (while stale discovered ContextWindows is 24K):
	// must NOT inject <skills> or set SkillsIndexed=true (prevents duplicate --skill + <skills>).
	reloaded128K := &Daemon{
		pinnedMinimalSkills: cache,
		localModels: &pinnedSkillsLocalModels{
			fakeLocalModels: &fakeLocalModels{},
			effectiveWindow: 128 * 1024,
			managedPiDir:    "/tmp/pi-agent",
		},
	}
	spec128K, err := newResolver(exactWS, 24*1024).Resolve(t.Context(), piCmd, metaReq(directModel))
	if err != nil {
		t.Fatal(err)
	}
	reloaded128K.applyLocalModelPiProfile(&spec128K)
	spec128K.ContextWindow = reloaded128K.resolveLocalModelContextWindow(spec128K.Provider, spec128K.Model, spec128K.ContextWindow)
	reloaded128K.applyPinnedMinimalSkills(&spec128K)
	if spec128K.ContextWindow != 128*1024 || spec128K.SkillsIndexed || strings.Contains(spec128K.SystemPrompt, "<skills>") {
		t.Fatalf("128K live posture should not inject minimal skills: ContextWindow=%d SkillsIndexed=%t prompt=%q",
			spec128K.ContextWindow, spec128K.SkillsIndexed, spec128K.SystemPrompt)
	}

	// 4. Missing skill falls back cleanly without setting SkillsIndexed.
	missingSpec, err := newResolver(missingWS, 24*1024).Resolve(t.Context(), piCmd, metaReq(directModel))
	if err != nil {
		t.Fatal(err)
	}
	d.applyLocalModelPiProfile(&missingSpec)
	missingSpec.ContextWindow = d.resolveLocalModelContextWindow(missingSpec.Provider, missingSpec.Model, missingSpec.ContextWindow)
	d.applyPinnedMinimalSkills(&missingSpec)
	if missingSpec.SkillsIndexed || strings.Contains(missingSpec.SystemPrompt, "<skills>") {
		t.Fatalf("missing skill should fall back: SkillsIndexed=%t prompt=%q", missingSpec.SkillsIndexed, missingSpec.SystemPrompt)
	}

	// 5. Concurrent warmup updating PinnedMinimalSkillsCache while authorityRevision
	// bumps during MCP preparation never trips operationPreparationFingerprint.
	resolver := newResolver(exactWS, 24*1024)
	cache.InvalidateAll()
	initialSpec, err := resolver.Resolve(t.Context(), piCmd, metaReq(legacyModel))
	if err != nil {
		t.Fatal(err)
	}
	// Warmup finishes concurrently while MCP preparation is pending.
	cache.Set(directModel, pinned)
	// Authority re-check re-runs Resolve and compares fingerprints.
	recheckedSpec, err := resolver.Resolve(t.Context(), piCmd, metaReq(legacyModel))
	if err != nil {
		t.Fatal(err)
	}
	wantSpec := bindOperationSpec(piCmd, initialSpec)
	d.applyLocalModelPiProfile(&wantSpec)
	gotSpec := bindOperationSpec(piCmd, recheckedSpec)
	d.applyLocalModelPiProfile(&gotSpec)
	wantFP, err := operationPreparationFingerprint(wantSpec)
	if err != nil {
		t.Fatal(err)
	}
	gotFP, err := operationPreparationFingerprint(gotSpec)
	if err != nil {
		t.Fatal(err)
	}
	if wantFP != gotFP {
		t.Fatalf("concurrent warmup changed preparation fingerprint: want=%s got=%s", wantFP, gotFP)
	}
	// After fingerprint check succeeds, applying pinned skills aligns the prompt.
	wantSpec.ContextWindow = d.resolveLocalModelContextWindow(wantSpec.Provider, wantSpec.Model, wantSpec.ContextWindow)
	d.applyPinnedMinimalSkills(&wantSpec)
	if !wantSpec.SkillsIndexed || !strings.HasPrefix(wantSpec.SystemPrompt, warmupBeforeAnchor) {
		t.Fatalf("post-fingerprint applyPinnedMinimalSkills failed: SkillsIndexed=%t prompt=%q", wantSpec.SkillsIndexed, wantSpec.SystemPrompt)
	}
}

func TestPrefixWarmupRunnerWarmupEphemeralSystemPrompt(t *testing.T) {
	tempBase := filepath.Join(t.TempDir(), "op-tmp")
	roomWorkDir := t.TempDir()
	roomSkillsDir := filepath.Join(roomWorkDir, ".agents", "skills")
	if err := os.MkdirAll(roomSkillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const wantPrompt = "Static Layer-1 prefix\n\n<identity>Agent A</identity>\n\n## Current context\nRoom 1\n"
	wantMCP := json.RawMessage(`{"mcpServers":{"computer":{"type":"http","url":"http://127.0.0.1:4321/mcp/warmup"}}}`)

	var (
		opens          atomic.Int32
		closes         atomic.Int32
		seenOpts       native.PiPrefixWarmupOptions
		seenPromptPath string
		seenPrompt     string
		seenProfile    native.Profile
		seenModel      string
		seenEffort     string
		seenPin        native.StrataPinSpec
		seenMCP        string
		runCalls       atomic.Int32
		returnTokens   = 5120
		gitBashEnabled = true
		gitBashReport  = &gitBashEnabled
	)

	runner := &PrefixWarmupRunner{
		PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
			return lingercontext.ProviderInstallation{
				ExecutablePath: "/usr/local/bin/pi",
				Environment:    map[string]string{"PI_CODING_AGENT_DIR": "/tmp/pi-agent"},
			}, true
		},
		ManagedMCPExtension:  "/opt/tools/pi-mcp.mjs",
		WindowsGitBashPath:   `C:\Linger\git-bash\bin\bash.exe`,
		WindowsGitBashReport: func() *bool { return gitBashReport },
		TempBase:             tempBase,
		WarmupMCPServers: func(context.Context) (json.RawMessage, func(), error) {
			opens.Add(1)
			return wantMCP, func() { closes.Add(1) }, nil
		},
		RunWarmupWithResult: func(_ context.Context, profile native.Profile, opts native.PiPrefixWarmupOptions, instructionsFile, model, effort string, pin native.StrataPinSpec, mcpConfig json.RawMessage) (int, error) {
			runCalls.Add(1)
			if closes.Load() != opens.Load()-1 {
				t.Fatalf("MCP server closed before WarmupEphemeralSystemPrompt finished (opens=%d closes=%d)", opens.Load(), closes.Load())
			}
			raw, err := os.ReadFile(instructionsFile)
			if err != nil {
				return 0, err
			}
			seenOpts = opts
			seenPromptPath = instructionsFile
			seenPrompt = string(raw)
			seenProfile = profile
			seenModel = model
			seenEffort = effort
			seenPin = pin
			seenMCP = string(mcpConfig)
			return returnTokens, nil
		},
	}

	req := RoomPrefixWarmupRequest{
		Model:        "localmodels-lib-qwen4/Qwen4-24K",
		Effort:       "none",
		Engine:       "polystrata",
		WorkingDir:   roomWorkDir,
		SkillsDir:    roomSkillsDir,
		SystemPrompt: wantPrompt,
	}
	gotTokens, err := runner.WarmupEphemeralSystemPrompt(t.Context(), req)
	if err != nil {
		t.Fatalf("WarmupEphemeralSystemPrompt: %v", err)
	}
	if gotTokens != 5120 {
		t.Fatalf("tokens = %d, want 5120", gotTokens)
	}
	if opens.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("WarmupMCPServers opens=%d closes=%d, want 1/1", opens.Load(), closes.Load())
	}
	if filepath.Base(seenPromptPath) != "linger-room-warm.md" || filepath.Dir(seenPromptPath) != seenOpts.ScratchDir {
		t.Fatalf("instructions path = %q, want linger-room-warm.md inside scratchDir %q", seenPromptPath, seenOpts.ScratchDir)
	}
	if seenPrompt != wantPrompt {
		t.Fatalf("instructions = %q, want verbatim %q", seenPrompt, wantPrompt)
	}
	if seenOpts.WorkDir != roomWorkDir || seenOpts.WorkDir == seenOpts.ScratchDir {
		t.Fatalf("opts = %+v, want WorkDir=%q distinct from ScratchDir", seenOpts, roomWorkDir)
	}
	if seenOpts.SkillsDir != roomSkillsDir {
		t.Fatalf("SkillsDir = %q, want %q", seenOpts.SkillsDir, roomSkillsDir)
	}
	if seenModel != "localmodels-lib-qwen4/Qwen4-24K" || seenEffort != "none" {
		t.Fatalf("model/effort = (%q, %q)", seenModel, seenEffort)
	}
	wantPin := native.StrataPinSpec{
		Name:        "linger-room-warm",
		PrefillOnly: true,
		Resident:    "cache",
	}
	if seenPin != wantPin {
		t.Fatalf("pin = %+v, want %+v", seenPin, wantPin)
	}
	if seenMCP != string(wantMCP) {
		t.Fatalf("mcpConfig = %q, want %q", seenMCP, wantMCP)
	}
	if seenProfile.Program != "/usr/local/bin/pi" ||
		seenProfile.ManagedMCPExtension != "/opt/tools/pi-mcp.mjs" ||
		seenProfile.LocalEngine != "polystrata" ||
		seenProfile.WindowsGitBashPath != runner.WindowsGitBashPath ||
		seenProfile.Env["PI_CODING_AGENT_DIR"] != "/tmp/pi-agent" {
		t.Fatalf("unexpected profile: %+v", seenProfile)
	}
	if !strings.HasPrefix(filepath.Base(seenOpts.ScratchDir), "prefix-room-warm-") {
		t.Fatalf("scratchDir = %q, want prefix-room-warm-*", seenOpts.ScratchDir)
	}
	if _, err := os.Stat(seenOpts.ScratchDir); !os.IsNotExist(err) {
		t.Fatalf("expected scratch temp dir %s removed, stat err = %v", seenOpts.ScratchDir, err)
	}
	// Room workspace must still exist and stay untouched.
	if info, err := os.Stat(roomWorkDir); err != nil || !info.IsDir() {
		t.Fatalf("roomWorkDir should stay intact, stat err = %v", err)
	}

	// Skipped (0 tokens) propagates (0, nil) and honors disabled Git Bash report.
	returnTokens = 0
	gitBashDisabled := false
	gitBashReport = &gitBashDisabled
	req.Effort = ""
	gotTokens, err = runner.WarmupEphemeralSystemPrompt(t.Context(), req)
	if err != nil || gotTokens != 0 {
		t.Fatalf("skipped WarmupEphemeralSystemPrompt = (%d, %v), want (0, nil)", gotTokens, err)
	}
	if seenProfile.WindowsGitBashPath != "" {
		t.Fatalf("WindowsGitBashPath = %q, want empty when report=false", seenProfile.WindowsGitBashPath)
	}

	// Validation errors fail fast without opening MCP servers or launching Pi.
	opensBefore := opens.Load()
	runsBefore := runCalls.Load()
	var nilRunner *PrefixWarmupRunner
	if _, err := nilRunner.WarmupEphemeralSystemPrompt(t.Context(), req); err == nil {
		t.Fatal("nil runner should fail validation")
	}
	missingExt := *runner
	missingExt.ManagedMCPExtension = ""
	if _, err := missingExt.WarmupEphemeralSystemPrompt(t.Context(), req); err == nil {
		t.Fatal("empty ManagedMCPExtension should fail validation")
	}
	emptyModelReq := req
	emptyModelReq.Model = ""
	if _, err := runner.WarmupEphemeralSystemPrompt(t.Context(), emptyModelReq); err == nil {
		t.Fatal("empty model should fail validation")
	}
	emptyPromptReq := req
	emptyPromptReq.SystemPrompt = "   "
	if _, err := runner.WarmupEphemeralSystemPrompt(t.Context(), emptyPromptReq); err == nil {
		t.Fatal("empty systemPrompt should fail validation")
	}
	emptyWorkDirReq := req
	emptyWorkDirReq.WorkingDir = ""
	if _, err := runner.WarmupEphemeralSystemPrompt(t.Context(), emptyWorkDirReq); err == nil {
		t.Fatal("empty WorkingDir should fail validation")
	}
	missingWorkDirReq := req
	missingWorkDirReq.WorkingDir = filepath.Join(roomWorkDir, "does-not-exist")
	if _, err := runner.WarmupEphemeralSystemPrompt(t.Context(), missingWorkDirReq); err == nil {
		t.Fatal("nonexistent WorkingDir should fail validation")
	}
	unreadyPi := *runner
	unreadyPi.PiInstallation = func() (lingercontext.ProviderInstallation, bool) {
		return lingercontext.ProviderInstallation{}, false
	}
	if _, err := unreadyPi.WarmupEphemeralSystemPrompt(t.Context(), req); err == nil {
		t.Fatal("unready Pi installation should fail validation")
	}
	if opens.Load() != opensBefore || runCalls.Load() != runsBefore {
		t.Fatalf("validation failures invoked MCP or Pi: opens=%d/%d runs=%d/%d", opens.Load(), opensBefore, runCalls.Load(), runsBefore)
	}
}

func TestPrefixWarmupAndApplyPinnedMinimalSkillsParity(t *testing.T) {
	const (
		toolGuide  = "StaticToolGuide"
		teamHubBin = "/opt/linger/cli"
		model24K   = "localmodels-lib-qwen4/Qwen4-24K"
		sharedCore = "SharedStaticCore"
		metaRole   = "MetaRoleInstructions"
		alterRole  = "AlterEgoRoleInstructions"
	)
	warmupServiceCmd := []string{"/opt/dev/linger-computer", "--config", "/tmp/dev.json"}
	runServiceCmd := []string{"/Applications/Linger.app/Contents/MacOS/linger-computer-daemon", "--config", "/Users/u/prod.json"}

	contextViewsDir := t.TempDir()
	universal := []native.PiSkillEntry{
		{Name: "alpha", Hint: "Alpha workflow"},
		{Name: "beta", Hint: "Beta workflow"},
		{Name: "gamma", Hint: "Gamma workflow"},
	}
	exactWS := filepath.Join(contextViewsDir, "view-general", "workspace")
	supersetWS := filepath.Join(contextViewsDir, "view-anotherme", "workspace")
	for _, entry := range universal {
		writeWarmupSkillFixture(t, exactWS, entry.Name, entry.Hint+".")
		writeWarmupSkillFixture(t, supersetWS, entry.Name, entry.Hint+".")
	}
	extraEntries := []native.PiSkillEntry{
		{Name: "extra-1", Hint: "Extra skill one"},
		{Name: "extra-2", Hint: "Extra skill two"},
	}
	for _, entry := range extraEntries {
		writeWarmupSkillFixture(t, supersetWS, entry.Name, entry.Hint+".")
	}
	wantExtraBlock := native.FormatPiAdditionalSkillIndex(extraEntries)

	for _, tc := range []struct {
		name           string
		withSharedSlot bool
		metaStatic     string
		alterStatic    string
	}{
		{
			name:           "legacy_without_shared_slot",
			withSharedSlot: false,
			metaStatic:     "MetaStaticCore",
			alterStatic:    "AlterEgoStaticCore",
		},
		{
			name:           "with_leading_shared_slot_marker",
			withSharedSlot: true,
			metaStatic:     lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + metaRole,
			alterStatic:    lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + alterRole,
		},
		{
			name:           "with_mid_shared_slot_marker",
			withSharedSlot: true,
			metaStatic:     sharedCore + "\n\n" + lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + metaRole,
			alterStatic:    sharedCore + "\n\n" + lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + alterRole,
		},
	} {
		name := tc.name
		withSharedSlot := tc.withSharedSlot
		metaStatic := tc.metaStatic
		alterStatic := tc.alterStatic

		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/conn/static-prefixes/v1" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version":                          1,
					"marker":                           lingercontext.StaticPrefixEndMarker,
					"compact_max_context_tokens":       128 * 1024,
					"minimal_max_context_tokens":       32 * 1024,
					"local_minimal_max_context_tokens": 64 * 1024,
					"prefixes": map[string]any{
						"meta":      map[string]any{"full": metaStatic, "compact": metaStatic, "minimal": metaStatic},
						"alter_ego": map[string]any{"full": alterStatic, "compact": alterStatic, "minimal": alterStatic},
					},
				})
			}))
			defer server.Close()

			cache := native.NewPinnedMinimalSkillsCache()
			warmedByPin := make(map[string]string)
			runner := &PrefixWarmupRunner{
				ContentURL: func() string { return server.URL + "/conn" },
				PiInstallation: func() (lingercontext.ProviderInstallation, bool) {
					return lingercontext.ProviderInstallation{ExecutablePath: "/usr/local/bin/pi"}, true
				},
				ManagedMCPExtension: "/opt/tools/pi-mcp.mjs",
				ServiceCommand:      warmupServiceCmd,
				ToolGuide:           toolGuide,
				TeamHubCLI:          true,
				ContextViewsDir:     contextViewsDir,
				PinnedSkills:        cache,
				HTTPClient:          server.Client(),
				RunWarmupWithEffort: func(_ context.Context, _ native.Profile, _ string, instructionsFile, _, _ string, pin native.StrataPinSpec, _ json.RawMessage) error {
					raw, err := os.ReadFile(instructionsFile)
					if err != nil {
						return err
					}
					warmedByPin[pin.Name] = string(raw)
					return nil
				},
			}

			done, err := runner.Warmup(t.Context(), localmodels.PrefixWarmupTarget{
				ModelID:       "qwen4-24k",
				PiModel:       model24K,
				Engine:        "polystrata",
				ContextTokens: 24 * 1024,
			})
			if err != nil || !done {
				t.Fatalf("Warmup = (%t, %v), want (true, nil)", done, err)
			}

			wantMetaPrefix := strings.TrimSuffix(warmedByPin["linger-meta"], "\n\n"+lingercontext.StaticPrefixEndMarker)
			wantAlterPrefix := strings.TrimSuffix(warmedByPin["linger-alter-ego"], "\n\n"+lingercontext.StaticPrefixEndMarker)
			if strings.Contains(wantMetaPrefix, lingercontext.StaticPrefixSharedSlotMarker) ||
				strings.Contains(wantAlterPrefix, lingercontext.StaticPrefixSharedSlotMarker) {
				t.Fatalf("shared slot marker leaked into warmup prompt")
			}

			d := &Daemon{
				pinnedMinimalSkills: cache,
				localModels: &pinnedSkillsLocalModels{
					fakeLocalModels: &fakeLocalModels{},
					effectiveWindow: 24 * 1024,
					managedPiDir:    "/tmp/pi-agent",
				},
			}

			resolveAndApply := func(workspace, devInstr, baseInstr string) (string, int, int, bool) {
				t.Helper()
				resolver := lingercontext.ExecutionResolver{
					ServiceCommand: runServiceCmd,
					TeamHubCLIBin:  teamHubBin,
					ToolGuide:      toolGuide,
					CLICredentials: pinnedSkillsFakeCLI{},
					Providers: map[string]lingercontext.ProviderInstallation{
						"pi": {
							Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true,
							DefaultModel:   model24K,
							ContextWindows: map[string]int{model24K: 24 * 1024},
						},
					},
					WorkspaceGrants: map[string]lingercontext.WorkspaceGrant{
						"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: workspace},
					},
					Views: pinnedSkillsTestViews{root: workspace},
					Registrations: map[string]lingercontext.RegistrationBinding{
						"reg-pi": {RegistrationID: "reg-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
					},
				}
				cmd := protocol.Command{
					TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "reg-pi", AssignmentRevision: 1,
					WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
					ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
				}
				reqBytes, err := json.Marshal(map[string]any{
					"kind":    "run.start",
					"runtime": map[string]any{"type": "pi", "model": model24K},
					"session_options": map[string]any{
						"thread_name":            "Test",
						"base_instructions":      baseInstr,
						"developer_instructions": devInstr,
					},
					"session": map[string]any{},
					"input":   map[string]any{"type": "text", "text": "Hi"},
				})
				if err != nil {
					t.Fatal(err)
				}
				spec, err := resolver.Resolve(t.Context(), cmd, reqBytes)
				if err != nil {
					t.Fatal(err)
				}
				d.applyLocalModelPiProfile(&spec)
				spec.ContextWindow = d.resolveLocalModelContextWindow(spec.Provider, spec.Model, spec.ContextWindow)
				d.applyPinnedMinimalSkills(&spec)
				return spec.SystemPrompt, spec.StaticPrefixBytes, spec.SkillsInsertBytes, spec.SkillsIndexed
			}

			metaPrompt, metaStaticBytes, metaSkillsInsert, metaIndexed := resolveAndApply(
				exactWS,
				metaStatic+"\n\n"+lingercontext.StaticPrefixEndMarker+"\n\nDynamicMeta",
				"Agent Persona",
			)
			if !metaIndexed {
				t.Fatal("meta SkillsIndexed = false, want true")
			}
			if metaPrompt[:metaStaticBytes] != wantMetaPrefix {
				t.Fatalf("meta static prefix parity mismatch:\nresolve=%q\nwarmup =%q", metaPrompt[:metaStaticBytes], wantMetaPrefix)
			}
			if !strings.Contains(metaPrompt[metaStaticBytes:], "/Applications/Linger.app/Contents/MacOS/linger-computer-daemon") {
				t.Fatalf("runServiceCmd missing from meta dynamic tail: %q", metaPrompt[metaStaticBytes:])
			}

			alterPrompt, alterStaticBytes, alterSkillsInsert, alterIndexed := resolveAndApply(
				exactWS,
				"",
				alterStatic+"\n\n"+lingercontext.StaticPrefixEndMarker+"\n\nDynamicAlterEgo",
			)
			if !alterIndexed {
				t.Fatal("alter_ego SkillsIndexed = false, want true")
			}
			if alterPrompt[:alterStaticBytes] != wantAlterPrefix {
				t.Fatalf("alter_ego static prefix parity mismatch:\nresolve=%q\nwarmup =%q", alterPrompt[:alterStaticBytes], wantAlterPrefix)
			}

			if withSharedSlot {
				if metaSkillsInsert != alterSkillsInsert || metaPrompt[:metaSkillsInsert] != alterPrompt[:alterSkillsInsert] {
					t.Fatalf("Meta and AlterEgo diverged inside shared slot:\nmeta (%d)=%q\nalter(%d)=%q",
						metaSkillsInsert, metaPrompt[:metaSkillsInsert], alterSkillsInsert, alterPrompt[:alterSkillsInsert])
				}
				if !strings.Contains(metaPrompt[:metaSkillsInsert], "<skills>\n") {
					t.Fatalf("shared slot prefix missing embedded <skills>: %q", metaPrompt[:metaSkillsInsert])
				}
				if !strings.HasSuffix(metaPrompt[:metaStaticBytes], "\n\n"+metaRole) ||
					!strings.HasSuffix(alterPrompt[:alterStaticBytes], "\n\n"+alterRole) {
					t.Fatalf("role-specific static suffix not preserved after skills:\nmeta=%q\nalter=%q",
						metaPrompt[:metaStaticBytes], alterPrompt[:alterStaticBytes])
				}
			}

			// Superset workspace still matches Warmup() static prefix byte-for-byte and puts extras at the tail.
			supersetPrompt, supersetStaticBytes, _, supersetIndexed := resolveAndApply(
				supersetWS,
				metaStatic+"\n\n"+lingercontext.StaticPrefixEndMarker+"\n\nDynamicMeta",
				"Agent Persona",
			)
			if !supersetIndexed || supersetPrompt[:supersetStaticBytes] != wantMetaPrefix ||
				!strings.HasSuffix(supersetPrompt, "\n\nDynamicMeta\n\n"+wantExtraBlock) {
				t.Fatalf("superset parity mismatch: indexed=%t staticMatch=%t prompt=%q",
					supersetIndexed, supersetPrompt[:supersetStaticBytes] == wantMetaPrefix, supersetPrompt)
			}
		})
	}
}

func TestDaemonApplyPinnedMinimalSkillsRestartPersistenceAndZeroSkillPin(t *testing.T) {
	const (
		toolGuide  = "StaticToolGuide"
		teamHubBin = "/opt/linger/cli"
		model24K   = "localmodels-lib-qwen4/Qwen4-24K"
		sharedCore = "SharedStaticCore"
		metaRole   = "MetaRoleInstructions"
	)

	stateDir := t.TempDir()
	contextViewsDir := filepath.Join(stateDir, "context-views")
	universal := []native.PiSkillEntry{
		{Name: "alpha", Hint: "Alpha workflow"},
		{Name: "beta", Hint: "Beta workflow"},
	}
	generalWS := filepath.Join(contextViewsDir, "view-general", "workspace")
	anotherWS := filepath.Join(contextViewsDir, "view-another", "workspace")
	for _, entry := range universal {
		writeWarmupSkillFixture(t, generalWS, entry.Name, entry.Hint+".")
		writeWarmupSkillFixture(t, anotherWS, entry.Name, entry.Hint+".")
	}
	writeWarmupSkillFixture(t, anotherWS, "extra", "Extra workflow.")

	metaStatic := sharedCore + "\n\n" + lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + metaRole
	guides := lingercontext.PiDaemonStaticGuides(nil, toolGuide, "", true, true, true, false)
	wantStaticPrefix := strings.TrimSuffix(
		lingercontext.AssembleWarmupSystemPromptWithSkills(metaStatic, guides, native.FormatPiMinimalSkillIndex(universal)),
		"\n\n"+lingercontext.StaticPrefixEndMarker,
	)

	resolveMeta := func(t *testing.T, workspace, staticPrefix, hostAccess, tool string, withCLI bool) (protocol.Command, lingercontext.ExecutionResolver, json.RawMessage) {
		t.Helper()
		resolver := lingercontext.ExecutionResolver{
			ToolGuide: tool,
			Providers: map[string]lingercontext.ProviderInstallation{
				"pi": {
					Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true,
					DefaultModel:   model24K,
					ContextWindows: map[string]int{model24K: 24 * 1024},
				},
			},
			WorkspaceGrants: map[string]lingercontext.WorkspaceGrant{
				"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: workspace},
			},
			Views: pinnedSkillsTestViews{root: workspace},
			Registrations: map[string]lingercontext.RegistrationBinding{
				"reg-pi": {RegistrationID: "reg-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
			},
		}
		if withCLI {
			resolver.TeamHubCLIBin = teamHubBin
			resolver.CLICredentials = pinnedSkillsFakeCLI{}
		}
		cmd := protocol.Command{
			TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "reg-pi", AssignmentRevision: 1,
			WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: hostAccess,
			ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
		}
		req, err := json.Marshal(map[string]any{
			"kind":    "run.start",
			"runtime": map[string]any{"type": "pi", "model": model24K},
			"session_options": map[string]any{
				"thread_name":            "Meta",
				"base_instructions":      "Agent Persona",
				"developer_instructions": staticPrefix + "\n\n" + lingercontext.StaticPrefixEndMarker + "\n\nDynamicMeta",
			},
			"session": map[string]any{},
			"input":   map[string]any{"type": "text", "text": "Hi"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return cmd, resolver, req
	}

	t.Run("persisted_cache_survives_daemon_restart", func(t *testing.T) {
		cachePath := filepath.Join(stateDir, "pinned-minimal-skills.json")
		beforeRestart := native.NewPinnedMinimalSkillsCacheWithPath(cachePath)
		gen := beforeRestart.Begin(model24K)
		if !beforeRestart.Commit(model24K, gen, universal) {
			t.Fatal("Commit failed")
		}

		// Simulate Daemon restart with fresh cache instance loaded from disk and NO new warmup yet.
		afterRestart := native.NewPinnedMinimalSkillsCacheWithPath(cachePath)
		d := &Daemon{pinnedMinimalSkills: afterRestart}
		cmd, resolver, req := resolveMeta(t, generalWS, metaStatic, "trusted", toolGuide, true)
		spec, err := resolver.Resolve(t.Context(), cmd, req)
		if err != nil {
			t.Fatal(err)
		}
		d.applyPinnedMinimalSkills(&spec)
		if !spec.SkillsIndexed || spec.SystemPrompt[:spec.StaticPrefixBytes] != wantStaticPrefix {
			t.Fatalf("restart recovery failed: indexed=%t\ngot =%q\nwant=%q",
				spec.SkillsIndexed, spec.SystemPrompt[:spec.StaticPrefixBytes], wantStaticPrefix)
		}
	})

	t.Run("empty_cache_and_zero_skill_pin_do_not_walk_views_or_mutate_prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			prep func(*native.PinnedMinimalSkillsCache)
		}{
			{
				name: "empty_cache_non_polystrata_or_unwarmed",
				prep: func(*native.PinnedMinimalSkillsCache) {},
			},
			{
				name: "polystrata_zero_skill_pin_commit",
				prep: func(c *native.PinnedMinimalSkillsCache) {
					g := c.Begin(model24K)
					c.Commit(model24K, g, nil)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cache := native.NewPinnedMinimalSkillsCache()
				tc.prep(cache)
				d := &Daemon{
					pinnedMinimalSkills: cache,
					stateDirectory:      stateDir,
				}
				cmd, resolver, req := resolveMeta(t, anotherWS, metaStatic, "trusted", toolGuide, true)
				spec, err := resolver.Resolve(t.Context(), cmd, req)
				if err != nil {
					t.Fatal(err)
				}
				beforePrompt := spec.SystemPrompt
				beforeStatic := spec.StaticPrefixBytes
				beforeInsert := spec.SkillsInsertBytes

				d.applyPinnedMinimalSkills(&spec)
				if spec.SkillsIndexed || spec.SystemPrompt != beforePrompt ||
					spec.StaticPrefixBytes != beforeStatic || spec.SkillsInsertBytes != beforeInsert {
					t.Fatalf("empty/0-skill cache mutated spec: indexed=%t static=%d/%d insert=%d/%d prompt=%q",
						spec.SkillsIndexed, spec.StaticPrefixBytes, beforeStatic, spec.SkillsInsertBytes, beforeInsert, spec.SystemPrompt)
				}
			})
		}
	})

	t.Run("leading_shared_slot_with_empty_static_guides_inserts_at_byte_zero", func(t *testing.T) {
		leadingStatic := lingercontext.StaticPrefixSharedSlotMarker + "\n\n" + metaRole
		skillBlock := native.FormatPiMinimalSkillIndex(universal)
		wantWarmupPrefix := strings.TrimSuffix(
			lingercontext.AssembleWarmupSystemPromptWithSkills(leadingStatic, nil, skillBlock),
			"\n\n"+lingercontext.StaticPrefixEndMarker,
		)
		if wantWarmupPrefix != skillBlock+"\n\n"+metaRole {
			t.Fatalf("unexpected warmup prefix: %q", wantWarmupPrefix)
		}

		cache := native.NewPinnedMinimalSkillsCache()
		cache.Set(model24K, universal)
		d := &Daemon{pinnedMinimalSkills: cache}

		// Exact workspace: HostAccess="", ToolGuide="", no CLI => 0 static guides => SkillsInsertBytes=0, HasSkillsInsertOffset=true.
		cmd, resolver, req := resolveMeta(t, generalWS, leadingStatic, "", "", false)
		spec, err := resolver.Resolve(t.Context(), cmd, req)
		if err != nil {
			t.Fatal(err)
		}
		if !spec.HasSkillsInsertOffset || spec.SkillsInsertBytes != 0 {
			t.Fatalf("Resolve offsets = (HasSkillsInsertOffset=%t, SkillsInsertBytes=%d), want (true, 0)",
				spec.HasSkillsInsertOffset, spec.SkillsInsertBytes)
		}
		d.applyPinnedMinimalSkills(&spec)
		if !spec.SkillsIndexed {
			t.Fatal("SkillsIndexed = false, want true")
		}
		if spec.SystemPrompt[:spec.StaticPrefixBytes] != wantWarmupPrefix {
			t.Fatalf("byte-0 insert parity mismatch:\nresolve=%q\nwarmup =%q",
				spec.SystemPrompt[:spec.StaticPrefixBytes], wantWarmupPrefix)
		}
		if strings.HasPrefix(spec.SystemPrompt, "\n\n") {
			t.Fatalf("byte-0 insert produced leading separator: %q", spec.SystemPrompt)
		}
		if spec.SkillsInsertBytes != len(skillBlock) || spec.StaticPrefixBytes != len(wantWarmupPrefix) {
			t.Fatalf("post-insert offsets = (StaticPrefixBytes=%d, SkillsInsertBytes=%d), want (%d, %d)",
				spec.StaticPrefixBytes, spec.SkillsInsertBytes, len(wantWarmupPrefix), len(skillBlock))
		}
		if spec.SystemPrompt[spec.StaticPrefixBytes:] != "\n\nAgent Persona\n\nDynamicMeta" {
			t.Fatalf("dynamic tail = %q, want %q", spec.SystemPrompt[spec.StaticPrefixBytes:], "\n\nAgent Persona\n\nDynamicMeta")
		}

		// Superset workspace also aligns byte-0 prefix and appends <additional-skills> at the tail.
		supCmd, supResolver, supReq := resolveMeta(t, anotherWS, leadingStatic, "", "", false)
		supSpec, err := supResolver.Resolve(t.Context(), supCmd, supReq)
		if err != nil {
			t.Fatal(err)
		}
		d.applyPinnedMinimalSkills(&supSpec)
		wantExtra := native.FormatPiAdditionalSkillIndex([]native.PiSkillEntry{{Name: "extra", Hint: "Extra workflow"}})
		if !supSpec.SkillsIndexed || supSpec.SystemPrompt[:supSpec.StaticPrefixBytes] != wantWarmupPrefix ||
			!strings.HasSuffix(supSpec.SystemPrompt, "\n\nDynamicMeta\n\n"+wantExtra) {
			t.Fatalf("byte-0 superset mismatch: indexed=%t prompt=%q", supSpec.SkillsIndexed, supSpec.SystemPrompt)
		}
	})
}
