package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/computerconfig"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/daemon"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/assignment"
	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/localtools"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/transport"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

// Extend the transient protocol failure regression through the real discovery
// and registration projection used by the daemon, including auth failures.
func TestRuntimeMonitorPreservesCodexRegistrationUntilFailureThreshold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX scripts and symlinks")
	}
	for _, failure := range []struct{ probe, status string }{{"protocol", "incompatible"}, {"auth", "error"}} {
		t.Run(failure.probe, func(t *testing.T) {
			root := t.TempDir()
			entry, original, replacement := filepath.Join(root, "codex"), filepath.Join(root, "codex-old"), filepath.Join(root, "codex-new")
			stateFile := filepath.Join(root, "probe-state")
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo 'codex-cli 0.171.0'; exit 0; fi
read probe_state < "$PROBE_STATE"
if [ "$probe_state" = "protocol" ]; then exit 2; fi
read initialize
echo '{"id":1,"result":{"userAgent":"test"}}'
if read initialized && read account; then
  case "$account" in
    *'"method":"model/list"'*) echo '{"id":2,"result":{"data":[{"id":"gpt-test"}],"nextCursor":null}}'; exit 0 ;;
  esac
  if [ "$probe_state" = "auth" ]; then exit 2; fi
  echo '{"id":2,"result":{"account":null,"requiresOpenaiAuth":false}}'
fi
`
			for _, executable := range []string{original, replacement} {
				if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(original, entry); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stateFile, []byte("ready\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			environment := map[string]string{"PATH": root, "HOME": root, "CODEX_HOME": root, "PROBE_STATE": stateFile}
			// The first shell fixture launch can include serialized process
			// startup under the full multi-package Computer gate. Warm both
			// candidate executables outside the one-second discovery budget;
			// this is fixture setup, not a retry or a production timeout change.
			for _, executable := range []string{original, replacement} {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				command := exec.CommandContext(ctx, executable, "--version")
				command.Env = make([]string, 0, len(environment))
				for key, value := range environment {
					command.Env = append(command.Env, key+"="+value)
				}
				output, err := command.CombinedOutput()
				cancel()
				if err != nil || strings.TrimSpace(string(output)) != "codex-cli 0.171.0" {
					t.Fatalf("prepare Codex fixture %s: %v, output=%q", executable, err, output)
				}
			}
			options := provider.DiscoveryOptions{
				ConfiguredPaths: map[string]string{"codex": entry}, Timeout: time.Second,
				Environment: environment,
			}
			published, err := provider.Discover(t.Context(), options)
			if err != nil || published.Diagnostics[0].Status != "ready" || published.Diagnostics[0].Error != nil {
				t.Fatalf("initial discovery was not verified ready: %+v, %v", published, err)
			}
			computer := computerconfig.Config{Owners: []computerconfig.Owner{{TenantID: "tenant", OwnerActorID: "owner"}}}
			revision := uint64(1)
			observations := runtimeObservations(computer, published.Diagnostics, revision)
			assertPublished := func(want string) {
				t.Helper()
				wantRegistration := "unavailable"
				if want == "ready" {
					wantRegistration = "online"
				}
				if published.Diagnostics[0].Status != want || observations[0].Status != wantRegistration || observations[0].Revision != revision {
					t.Fatalf("diagnostics/registration = %+v / %+v, want %s / %s at revision %d", published.Diagnostics[0], observations[0], want, wantRegistration, revision)
				}
				_, installed := published.Installations["codex"]
				if installed != (want == "ready") {
					t.Fatalf("Codex installation retained across %s: %+v", want, published.Installations)
				}
			}
			assertPublished("ready")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			completed := errors.New("sequence complete")
			calls := 0
			err = provider.MonitorRuntimeDiagnostics(ctx, provider.RuntimeMonitorOptions{
				Initial: published, Discovery: options, RefreshInterval: time.Millisecond, FullRefreshEveryTicks: 1,
				Discover: func(ctx context.Context, options provider.DiscoveryOptions) (provider.DiscoveryResult, error) {
					calls++
					if calls > 7 {
						t.Fatalf("replacement failure was not published: %+v", published)
					}
					// Failure, success, failure, failure, failure proves success resets
					// the counter and threshold requires three consecutive failures.
					// Recovery then executable replacement must fail at once.
					assertPublished([]string{"ready", "ready", "ready", "ready", "ready", failure.status, "ready"}[calls-1])
					state := failure.probe
					if calls == 2 || calls == 6 {
						state = "ready"
					}
					if calls == 7 {
						if err := os.Remove(entry); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(replacement, entry); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(stateFile, []byte(state+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return provider.Discover(ctx, options)
				},
				OnChanged: func(next provider.DiscoveryResult) error {
					if calls < 5 {
						t.Fatalf("transient failure revoked online registration at refresh %d: %+v", calls, next)
					}
					published = next
					revision++
					observations = runtimeObservations(computer, next.Diagnostics, revision)
					if calls == 5 && failure.status == "error" && len(published.Diagnostics[0].Models) == 0 {
						t.Fatalf("cached models were wiped on transient auth failure: %+v", published.Diagnostics[0])
					}
					if calls == 7 {
						assertPublished(failure.status)
						expected, err := filepath.EvalSymlinks(replacement)
						if err != nil || published.Diagnostics[0].ExecutablePath != expected {
							t.Fatalf("replacement borrowed old ready: %+v, %v", published, err)
						}
						if len(published.Diagnostics[0].Models) != 0 {
							t.Fatalf("replacement executable borrowed old cached models: %+v", published.Diagnostics[0])
						}
						return completed
					}
					return nil
				},
			})
			if !errors.Is(err, completed) || calls != 7 || revision != 4 {
				t.Fatalf("monitor sequence incomplete: calls=%d revision=%d err=%v", calls, revision, err)
			}
		})
	}
}

func TestPausedRunnerResultUsesLifecycleState(t *testing.T) {
	result := pausedRunnerResult(assignment.Record{
		RunnerID: "computer-1", TenantID: "tenant-1", AgentID: "agent-1", RunnerRevision: 3,
	})
	if result["state"] != "paused" || result["agent_id"] != "agent-1" || result["runner_revision"] != uint64(3) {
		t.Fatalf("paused Runner result = %#v", result)
	}
}

func TestRuntimeProviderEnvironmentUsesConfiguredCodexAuthHome(t *testing.T) {
	authHome := filepath.Join(t.TempDir(), ".codex")
	got := runtimeProviderEnvironment(map[string]string{
		"CODEX_HOME":           "/ambient/.codex",
		"LINGER_GATEWAY_TOKEN": "gateway-token",
	}, "gateway-token", filepath.Join(authHome, "auth.json"))
	if got["CODEX_HOME"] != authHome {
		t.Fatalf("CODEX_HOME = %q, want configured auth parent", got["CODEX_HOME"])
	}
	if _, exists := got["LINGER_GATEWAY_TOKEN"]; exists {
		t.Fatal("Gateway token reached Provider environment")
	}
}

func TestBoundComputerServiceCommandCannotSelectAnotherConfig(t *testing.T) {
	config := filepath.Join(t.TempDir(), "computer.json")
	bundle := t.TempDir()
	daemon := filepath.Join(bundle, "daemon", "linger-computer-daemon")
	cli := filepath.Join(bundle, "cli", "linger-computer")
	if runtime.GOOS == "windows" {
		cli += ".exe"
	}
	for _, file := range []string{daemon, cli} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stable := []string{cli, "--config", config}
	stableEncoded, _ := json.Marshal(stable)
	if got, err := boundServiceCommand(string(stableEncoded), config, daemon); err != nil || !slices.Equal(got, stable) {
		t.Fatalf("bound CLI: %v %v", got, err)
	}
	if _, err := boundServiceCommand(string(stableEncoded), config+".other", daemon); err == nil {
		t.Fatal("bound CLI accepted another Computer config")
	}
	// A handoff from an older release names a CLI this bundle does not ship.
	stale, _ := json.Marshal([]string{filepath.Join(bundle, "runtime", "bin", "node"), filepath.Join(bundle, "cli", "linger-computer.js"), "--config", config})
	if got, err := boundServiceCommand(string(stale), config, daemon); err != nil || !slices.Equal(got, stable) {
		t.Fatalf("stale handoff command was not rebound to the bundle CLI: %v %v", got, err)
	}
	if _, err := boundServiceCommand(string(stale), config, filepath.Join(t.TempDir(), "linger-computer-daemon")); err == nil {
		t.Fatal("missing program accepted outside an installed bundle")
	}
	if _, err := boundServiceCommand(`{"command":"evil"}`, config, daemon); err == nil {
		t.Fatal("invalid command accepted")
	}
}

func TestHostEnvironmentGuideByOS(t *testing.T) {
	if got := hostEnvironmentGuide("windows"); got != lingercontext.WindowsHostEnvironmentGuide {
		t.Fatalf("hostEnvironmentGuide(windows) = %q, want %q", got, lingercontext.WindowsHostEnvironmentGuide)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if got := hostEnvironmentGuide(goos); got != "" {
			t.Fatalf("hostEnvironmentGuide(%q) = %q, want empty", goos, got)
		}
	}
}

func TestProviderInstallationsPreserveTerminalExecutionPath(t *testing.T) {
	environment := map[string]string{"PATH": "daemon-path", "HOME": "/home/user"}
	discovered := provider.DiscoveryResult{Installations: map[string]provider.RuntimeDiagnostic{"pi": {Type: "pi", ExecutablePath: "/mise/pi", EntryPath: "/mise/latest/pi", ExecutionPath: "terminal-node:daemon-path"}}}
	installations, _ := providerInstallations(discovered, environment, "")
	if installations["pi"].Environment["PATH"] != "terminal-node:daemon-path" || environment["PATH"] != "daemon-path" {
		t.Fatalf("terminal execution environment was lost or caller mutated: %+v", installations["pi"])
	}
}

func TestProviderInstallationsKeepDiscoveredContextWindows(t *testing.T) {
	discovered := provider.DiscoveryResult{Installations: map[string]provider.RuntimeDiagnostic{"codex": {
		Type: "codex", ExecutablePath: "/bin/codex",
		Models: []provider.RuntimeModel{{ID: "local", ContextWindow: 64896}, {ID: "unknown"}},
	}}}
	installations, _ := providerInstallations(discovered, nil, "")
	if windows := installations["codex"].ContextWindows; len(windows) != 1 || windows["local"] != 64896 {
		t.Fatalf("context windows = %v", windows)
	}
	if installations["codex"].DefaultModel != "" {
		t.Fatalf("default model = %q from a catalog that marks none", installations["codex"].DefaultModel)
	}
}

func TestProviderInstallationsKeepTheCatalogDefaultModel(t *testing.T) {
	models := []provider.RuntimeModel{
		{ID: "gpt-other", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "low"},
		{ID: "gpt-account-default", AllowedReasoningEffort: []string{"none", "low", "high"}, DefaultReasoningEffort: "low", IsDefault: true},
	}
	discovered := provider.DiscoveryResult{Installations: map[string]provider.RuntimeDiagnostic{"codex": {
		Type: "codex", ExecutablePath: "/bin/codex",
		Models: models,
	}}}
	installations, _ := providerInstallations(discovered, nil, "")
	if model := installations["codex"].DefaultModel; model != "gpt-account-default" {
		t.Fatalf("default model = %q", model)
	}
	if !reflect.DeepEqual(installations["codex"].Models, models) {
		t.Fatalf("installation models = %+v, want %+v", installations["codex"].Models, models)
	}
}

func TestProviderInstallationsMarkTheAPILink(t *testing.T) {
	discovered := provider.DiscoveryResult{Installations: map[string]provider.RuntimeDiagnostic{
		"codex":  {Type: "codex", ExecutablePath: "/bin/codex", Models: []provider.RuntimeModel{{ID: "gpt", Link: "api"}}},
		"claude": {Type: "claude", ExecutablePath: "/bin/claude", Models: []provider.RuntimeModel{{ID: "opus", Link: "subscription"}}},
		"pi":     {Type: "pi", ExecutablePath: "/bin/pi", Models: []provider.RuntimeModel{{ID: "localmodels-byok/demo", Link: "subscription"}}},
	}}
	installations, _ := providerInstallations(discovered, nil, "")
	if !installations["codex"].APILink || installations["claude"].APILink {
		t.Fatalf("API links = codex %v, claude %v", installations["codex"].APILink, installations["claude"].APILink)
	}
	state := t.TempDir()
	gateway := map[string]string{
		"CLAUDE_CONFIG_DIR":   filepath.Join(state, "byok-home", ".claude"),
		"PI_CODING_AGENT_DIR": localmodels.ManagedPiDir(state),
	}
	installations, _ = providerInstallations(discovered, gateway, state)
	if pi := installations["pi"]; !pi.ModelGateway || !pi.APILink {
		t.Fatalf("managed Pi = %+v", pi)
	}
	if claude := installations["claude"]; claude.ModelGateway || claude.APILink {
		t.Fatalf("Claude must never be treated as a managed gateway runtime = %+v", claude)
	}
}

func TestByokRuntimeCatalogsShowTheEnteredModel(t *testing.T) {
	diagnostics := []provider.RuntimeDiagnostic{
		{Type: "pi", Models: []provider.RuntimeModel{
			{ID: "default", Label: "Default", IsDefault: true},
			{ID: "localmodels-byok/vendor/model", Label: "localmodels-byok"},
			{ID: "localmodels-lib-qwen3-4b/Qwen3-4B", Label: "Qwen3 4B", IsDefault: true},
		}},
		{Type: "claude", Models: []provider.RuntimeModel{
			{ID: "default", Label: "Default", IsDefault: true},
			{ID: "localmodels-byok/vendor/model", Label: "localmodels-byok"},
		}},
		{Type: "codex", Models: []provider.RuntimeModel{{ID: "gpt-5", Label: "gpt-5", IsDefault: true}}},
	}
	byok := &localmodels.OverlayState{Mode: "byok", Runtime: "pi", RuntimeModel: "localmodels-byok/vendor/model", ModelLabel: "vendor/model"}

	shaped := byokRuntimeCatalogs(diagnostics, byok, nil)
	wantPi := []provider.RuntimeModel{
		{ID: "localmodels-byok/vendor/model", Label: "vendor/model", IsDefault: true},
		{ID: "localmodels-lib-qwen3-4b/Qwen3-4B", Label: "Qwen3 4B", IsDefault: false},
	}
	if !reflect.DeepEqual(shaped[0].Models, wantPi) {
		t.Fatalf("Pi models = %+v, want %+v", shaped[0].Models, wantPi)
	}
	if !reflect.DeepEqual(shaped[1].Models, diagnostics[1].Models) {
		t.Fatalf("Claude subscription catalog must never be touched by BYOK: %+v", shaped[1].Models)
	}
	if !reflect.DeepEqual(shaped[2].Models, diagnostics[2].Models) {
		t.Fatalf("Codex subscription catalog must never be touched by BYOK: %+v", shaped[2].Models)
	}
	if len(diagnostics[0].Models) != 3 || diagnostics[0].Models[1].Label != "localmodels-byok" {
		t.Fatalf("input diagnostics were modified: %+v", diagnostics[0].Models)
	}
	for _, source := range []*localmodels.OverlayState{nil, {Mode: "local", RuntimeModel: "localmodels-byok/vendor/model", ModelLabel: "x"}} {
		if got := byokRuntimeCatalogs(diagnostics, source, nil); len(got[0].Models) != 3 {
			t.Fatalf("source %+v reshaped the catalog: %+v", source, got[0].Models)
		}
	}
}

func TestByokRuntimeCatalogsShapesCoexistingByokInLocalAndSubscriptionModes(t *testing.T) {
	diagnostics := []provider.RuntimeDiagnostic{{
		Type: "pi",
		Models: []provider.RuntimeModel{
			{ID: "localmodels-lib-qwen3-4b/Qwen3-4B", Label: "Qwen3 4B", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "high", IsDefault: true},
			{ID: "localmodels-byok/vendor/model", Label: "localmodels-byok", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "high"},
		},
	}}
	for _, tc := range []struct {
		name   string
		source *localmodels.OverlayState
	}{
		{"nil source", nil},
		{"local mode", &localmodels.OverlayState{Mode: "local", Runtime: "pi", RuntimeModel: "localmodels-lib-qwen3-4b/Qwen3-4B"}},
		{"subscription mode", &localmodels.OverlayState{Mode: "subscription", Runtime: "pi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := byokRuntimeCatalogs(diagnostics, tc.source, nil)
			if len(got[0].Models) != 2 {
				t.Fatalf("models count = %d, want 2: %+v", len(got[0].Models), got[0].Models)
			}
			localModel := got[0].Models[0]
			if !localModel.IsDefault || localModel.DefaultReasoningEffort != "high" {
				t.Fatalf("local model was unexpectedly altered: %+v", localModel)
			}
			byokModel := got[0].Models[1]
			if byokModel.IsDefault {
				t.Fatalf("coexisting BYOK model should not steal default in %s: %+v", tc.name, byokModel)
			}
			if byokModel.Label != "vendor/model" {
				t.Fatalf("BYOK label = %q, want vendor/model", byokModel.Label)
			}
			if byokModel.DefaultReasoningEffort != "none" || !reflect.DeepEqual(byokModel.AllowedReasoningEffort, []string{"none", "low", "high"}) {
				t.Fatalf("BYOK reasoning efforts = %v default %q, want [none low high] default none", byokModel.AllowedReasoningEffort, byokModel.DefaultReasoningEffort)
			}
			if diagnostics[0].Models[1].DefaultReasoningEffort != "high" {
				t.Fatalf("input diagnostics were mutated: %+v", diagnostics[0].Models[1])
			}
		})
	}
}

func TestResolveLocalModelsStateDirPrefersConfigThenEnvThenFallback(t *testing.T) {
	base := t.TempDir()
	configState := filepath.Join(base, "from-config")
	envState := filepath.Join(base, "from-env")
	daemonState := filepath.Join(base, "daemon-state")

	got := resolveLocalModelsStateDir(computerconfig.Config{
		StateDirectory: daemonState,
		LocalModels:    &computerconfig.LocalModels{StateDirectory: configState},
	}, map[string]string{"LINGER_LOCALMODELS_STATE": envState})
	if got != configState {
		t.Fatalf("with LocalModels config = %q, want %q", got, configState)
	}

	got = resolveLocalModelsStateDir(computerconfig.Config{
		StateDirectory: daemonState,
	}, map[string]string{"LINGER_LOCALMODELS_STATE": envState})
	if got != envState {
		t.Fatalf("without LocalModels config and absolute env = %q, want %q", got, envState)
	}

	got = resolveLocalModelsStateDir(computerconfig.Config{
		StateDirectory: daemonState,
	}, map[string]string{"LINGER_LOCALMODELS_STATE": "relative/path"})
	wantFallback := filepath.Join(daemonState, "model-source")
	if got != wantFallback {
		t.Fatalf("with relative env = %q, want %q", got, wantFallback)
	}
}

func TestPrefixWarmupPiInstallationInjectsManagedPiDir(t *testing.T) {
	stateDir := t.TempDir()
	originalEnv := map[string]string{"PATH": "/usr/bin"}
	catalog := lingercontext.NewProviderCatalog(map[string]lingercontext.ProviderInstallation{
		"pi": {
			Type:           "pi",
			ExecutablePath: "/opt/linger/pi",
			Environment:    originalEnv,
		},
	})

	install, ok := prefixWarmupPiInstallation(catalog, stateDir)
	if !ok {
		t.Fatal("prefixWarmupPiInstallation returned ok=false, want true")
	}
	wantPiDir := localmodels.ManagedPiDir(stateDir)
	if install.Environment["PI_CODING_AGENT_DIR"] != wantPiDir {
		t.Fatalf("PI_CODING_AGENT_DIR = %q, want %q", install.Environment["PI_CODING_AGENT_DIR"], wantPiDir)
	}
	if install.Environment["PATH"] != "/usr/bin" {
		t.Fatalf("PATH = %q, want /usr/bin", install.Environment["PATH"])
	}
	if _, mutated := originalEnv["PI_CODING_AGENT_DIR"]; mutated {
		t.Fatalf("original catalog environment was mutated: %v", originalEnv)
	}
}

func TestByokRuntimeCatalogsStartTheEnteredModelWithoutReasoning(t *testing.T) {
	byok := &localmodels.OverlayState{Mode: "byok", RuntimeModel: "localmodels/localmodels-byok", ModelLabel: "xai/grok-4.20-0309-reasoning"}
	piEfforts := []string{"none", "minimal", "low", "medium", "high"}
	diagnostics := []provider.RuntimeDiagnostic{{Type: "pi", Models: []provider.RuntimeModel{
		{ID: "localmodels/localmodels-byok", AllowedReasoningEffort: piEfforts, DefaultReasoningEffort: "medium", IsDefault: true},
	}}}

	model := byokRuntimeCatalogs(diagnostics, byok, nil)[0].Models[0]
	if model.DefaultReasoningEffort != "none" || !reflect.DeepEqual(model.AllowedReasoningEffort, piEfforts) {
		t.Fatalf("BYOK efforts = %v default %q, want %v default none", model.AllowedReasoningEffort, model.DefaultReasoningEffort, piEfforts)
	}
	if diagnostics[0].Models[0].DefaultReasoningEffort != "medium" {
		t.Fatalf("input diagnostics were modified: %+v", diagnostics[0].Models[0])
	}
	// The catalog a model-source switch reads starts the model at none and
	// still offers the levels a person can pick.
	catalog := runtimeModelCatalogs(byokRuntimeCatalogs(diagnostics, byok, nil))["pi"]
	if catalog[0].DefaultReasoningEffort != "none" || !slices.Contains(catalog[0].AllowedReasoningEffort, "medium") {
		t.Fatalf("switch catalog = %+v", catalog[0])
	}

	// A catalog without "none" gains it; one that offers no efforts stays so.
	withoutNone := []provider.RuntimeDiagnostic{{Type: "pi", Models: []provider.RuntimeModel{
		{ID: "localmodels/localmodels-byok", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "high"},
	}}}
	if got := byokRuntimeCatalogs(withoutNone, byok, nil)[0].Models[0]; got.DefaultReasoningEffort != "none" || !reflect.DeepEqual(got.AllowedReasoningEffort, []string{"none", "low", "high"}) {
		t.Fatalf("efforts without none = %v default %q", got.AllowedReasoningEffort, got.DefaultReasoningEffort)
	}
	if len(withoutNone[0].Models[0].AllowedReasoningEffort) != 2 {
		t.Fatalf("input efforts were modified: %v", withoutNone[0].Models[0].AllowedReasoningEffort)
	}
	noEfforts := []provider.RuntimeDiagnostic{{Type: "pi", Models: []provider.RuntimeModel{
		{ID: "localmodels/localmodels-byok", AllowedReasoningEffort: []string{}},
	}}}
	if got := byokRuntimeCatalogs(noEfforts, byok, nil)[0].Models[0]; got.DefaultReasoningEffort != "" || len(got.AllowedReasoningEffort) != 0 {
		t.Fatalf("a model without efforts gained one: %+v", got)
	}
}
func TestByokRuntimeCatalogsRepeatedShapingPreservesRouteAndDoesNotMutate(t *testing.T) {
	input := []provider.RuntimeDiagnostic{
		{
			Type: "pi", Status: "ready", ExecutablePath: "/bin/pi",
			Models: []provider.RuntimeModel{
				{ID: "localmodels/localmodels-byok", Label: "localmodels-byok", AllowedReasoningEffort: []string{"low", "high"}, DefaultReasoningEffort: "high", ContextWindow: 1_048_576, Link: "api", IsDefault: true},
				{ID: "builtin/model-001", Label: "Built-in 001", AllowedReasoningEffort: []string{}, Link: "subscription"},
			},
		},
		{
			Type: "codex", Status: "ready", ExecutablePath: "/bin/codex",
			Models: []provider.RuntimeModel{{ID: "gpt-5", Label: "gpt-5", AllowedReasoningEffort: []string{}, IsDefault: true}},
		},
	}
	snapshot := []provider.RuntimeDiagnostic{
		{
			Type: "pi", Status: "ready", ExecutablePath: "/bin/pi",
			Models: append([]provider.RuntimeModel(nil), input[0].Models...),
		},
		{
			Type: "codex", Status: "ready", ExecutablePath: "/bin/codex",
			Models: append([]provider.RuntimeModel(nil), input[1].Models...),
		},
	}
	overlay := &localmodels.OverlayState{
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: "localmodels/localmodels-byok",
		ModelLabel:   "vendor/custom-gateway-model",
	}
	wantPiModels := []provider.RuntimeModel{{
		ID:                     "localmodels/localmodels-byok",
		Label:                  "vendor/custom-gateway-model",
		AllowedReasoningEffort: []string{"none", "low", "high"},
		DefaultReasoningEffort: "none",
		ContextWindow:          1_048_576,
		Link:                   "api",
		IsDefault:              true,
	}}

	current := input
	for pass := range 3 {
		current = byokRuntimeCatalogs(current, overlay, nil)
		if !reflect.DeepEqual(current[0].Models, wantPiModels) {
			t.Fatalf("pass %d Pi models = %+v, want %+v", pass+1, current[0].Models, wantPiModels)
		}
		if !reflect.DeepEqual(current[1].Models, snapshot[1].Models) {
			t.Fatalf("pass %d non-BYOK runtime changed: %+v", pass+1, current[1].Models)
		}
		if !reflect.DeepEqual(input, snapshot) {
			t.Fatalf("pass %d mutated input diagnostics: %+v", pass+1, input)
		}
	}
}

func TestByokRuntimeCatalogsAttachesEffectiveConcurrencyOnlyToByokModels(t *testing.T) {
	diagnostics := []provider.RuntimeDiagnostic{{
		Type: "pi",
		Models: []provider.RuntimeModel{
			{ID: "localmodels-lib-qwen3-4b/Qwen3-4B", Label: "Qwen3 4B", IsDefault: true},
			{ID: "localmodels-byok/vendor/model", Label: "localmodels-byok"},
		},
	}}
	byok := &localmodels.OverlayState{
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: "localmodels-byok/vendor/model",
		ModelLabel:   "vendor/model",
	}

	// Manual concurrency takes precedence over probed_slots and never touches local models.
	manual := byokRuntimeCatalogs(diagnostics, byok, &localmodels.ByokCredentials{Concurrency: 6, ProbedSlots: 4})
	if manual[0].Models[0].Concurrency != 6 || manual[0].Models[1].Concurrency != 0 {
		t.Fatalf("manual concurrency models = %+v, want BYOK=6 local=0", manual[0].Models)
	}

	// Probed slots are used when manual concurrency is unset.
	probed := byokRuntimeCatalogs(diagnostics, byok, &localmodels.ByokCredentials{ProbedSlots: 4})
	if probed[0].Models[0].Concurrency != 4 || probed[0].Models[1].Concurrency != 0 {
		t.Fatalf("probed concurrency models = %+v, want BYOK=4 local=0", probed[0].Models)
	}

	// Coexisting BYOK in local mode receives concurrency only on the BYOK entry
	// and never keeps IsDefault=true.
	localOverlay := &localmodels.OverlayState{Mode: "local", Runtime: "pi", RuntimeModel: "localmodels-lib-qwen3-4b/Qwen3-4B"}
	localWithStaleByokDefault := []provider.RuntimeDiagnostic{{
		Type: "pi",
		Models: []provider.RuntimeModel{
			{ID: "localmodels-byok/vendor/model", Label: "localmodels-byok", IsDefault: true},
			{ID: "localmodels-lib-qwen3-4b/Qwen3-4B", Label: "Qwen3 4B", IsDefault: false},
		},
	}}
	coexisting := byokRuntimeCatalogs(localWithStaleByokDefault, localOverlay, &localmodels.ByokCredentials{Concurrency: 3})
	if coexisting[0].Models[0].Concurrency != 3 || coexisting[0].Models[0].IsDefault {
		t.Fatalf("coexisting BYOK model = %+v, want concurrency=3 is_default=false", coexisting[0].Models[0])
	}
	if coexisting[0].Models[1].Concurrency != 0 {
		t.Fatalf("coexisting local model = %+v, want concurrency=0", coexisting[0].Models[1])
	}

	// Probed multi-level >=64K BYOK defaults to "low"; <64K stays "none".
	effortsDiag := []provider.RuntimeDiagnostic{{
		Type: "pi",
		Models: []provider.RuntimeModel{{
			ID:                     "localmodels-byok/Qwen4-35B-A3B",
			Label:                  "Qwen4-35B-A3B",
			ContextWindow:          262144,
			AllowedReasoningEffort: []string{"none", "low", "medium", "high", "xhigh"},
			DefaultReasoningEffort: "none",
		}},
	}}
	byokQwen := &localmodels.OverlayState{
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: "localmodels-byok/Qwen4-35B-A3B",
		ModelLabel:   "Qwen4-35B-A3B",
	}
	largeByok := byokRuntimeCatalogs(effortsDiag, byokQwen, &localmodels.ByokCredentials{
		ContextWindow:    262144,
		SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
		ProbedSlots:      8,
	})
	if got := largeByok[0].Models[0]; got.DefaultReasoningEffort != "low" || got.Concurrency != 8 {
		t.Fatalf("256K multi-level BYOK model = %+v, want DefaultReasoningEffort=low Concurrency=8", got)
	}
	smallByok := byokRuntimeCatalogs(effortsDiag, byokQwen, &localmodels.ByokCredentials{
		ContextWindow:    32768,
		SupportedEfforts: []string{"none", "low", "medium", "high", "xhigh"},
	})
	if got := smallByok[0].Models[0]; got.DefaultReasoningEffort != "none" {
		t.Fatalf("32K constrained BYOK model = %+v, want DefaultReasoningEffort=none", got)
	}
}

func TestShapeDiscoveredResultReappliesByokOverlayAcrossPeriodicRefreshes(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "localmodels")
	piAgentDir := localmodels.ManagedPiDir(stateDir)
	if err := os.MkdirAll(piAgentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeByokOverlayFile(t, stateDir, "pi", "localmodels/localmodels-byok", "vendor/custom-gateway-model", "http://127.0.0.1:18080", piAgentDir)

	providerCatalog := lingercontext.NewProviderCatalog(nil)
	controller := &controlController{}
	inventory := &runtimeInventory{}
	env := localmodels.OverlayEnvironment(map[string]string{"HOME": root}, stateDir)

	wantModels := []provider.RuntimeModel{{
		ID:                     "localmodels/localmodels-byok",
		Label:                  "vendor/custom-gateway-model",
		AllowedReasoningEffort: []string{},
		ContextWindow:          1_048_576,
		Link:                   "api",
		IsDefault:              true,
	}}
	for refresh := range 3 {
		nativeModels := make([]provider.RuntimeModel, 0, 100)
		nativeModels = append(nativeModels, provider.RuntimeModel{
			ID:                     "localmodels/localmodels-byok",
			Label:                  "localmodels-byok",
			AllowedReasoningEffort: []string{},
			ContextWindow:          1_048_576,
			Link:                   "api",
			IsDefault:              true,
		})
		for i := 1; i < 100; i++ {
			nativeModels = append(nativeModels, provider.RuntimeModel{
				ID:                     fmt.Sprintf("builtin/model-%03d", i),
				Label:                  fmt.Sprintf("Built-in %03d", i),
				AllowedReasoningEffort: []string{},
				Link:                   "subscription",
			})
		}
		nativeSnapshot := append([]provider.RuntimeModel(nil), nativeModels...)
		unshaped := provider.DiscoveryResult{
			Diagnostics: []provider.RuntimeDiagnostic{{
				Type:           "pi",
				Status:         "ready",
				Protocol:       "rpc",
				ExecutablePath: filepath.Join(root, "pi"),
				Models:         nativeModels,
			}},
		}
		unshaped.Installations = provider.InstallationsFromDiagnostics(unshaped.Diagnostics)

		shaped := shapeDiscoveredResult(unshaped, stateDir, nil, nil)
		nextProviders, nextRuntimes := providerInstallations(shaped, env, stateDir)
		providerCatalog.Replace(nextProviders)
		controller.UpdateDiagnostics(shaped.Diagnostics)
		if _, err := inventory.publishIfChanged(t.Context(), nextRuntimes, shaped.Diagnostics); err != nil {
			t.Fatalf("refresh %d publish failed: %v", refresh+1, err)
		}
		if !reflect.DeepEqual(unshaped.Diagnostics[0].Models, nativeSnapshot) {
			t.Fatalf("refresh %d mutated caller diagnostics", refresh+1)
		}
		published, err := controller.Runtimes(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		controllerDiagnostics := published.([]provider.RuntimeDiagnostic)
		if !reflect.DeepEqual(controllerDiagnostics[0].Models, wantModels) {
			t.Fatalf("refresh %d controller models = %+v, want %+v", refresh+1, controllerDiagnostics[0].Models, wantModels)
		}
		if !reflect.DeepEqual(inventory.diagnostics[0].Models, wantModels) {
			t.Fatalf("refresh %d inventory models = %+v, want %+v", refresh+1, inventory.diagnostics[0].Models, wantModels)
		}
		installed, ok, err := providerCatalog.Lookup(t.Context(), "pi")
		if err != nil || !ok {
			t.Fatalf("refresh %d provider catalog lookup failed: ok=%v err=%v", refresh+1, ok, err)
		}
		if installed.DefaultModel != "localmodels/localmodels-byok" ||
			!installed.ModelGateway ||
			!installed.APILink ||
			!reflect.DeepEqual(installed.ContextWindows, map[string]int{"localmodels/localmodels-byok": 1_048_576}) {
			t.Fatalf("refresh %d provider installation = %+v", refresh+1, installed)
		}
	}
}

func TestPeriodicMonitorPreservesPersistedByokOverlayAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "localmodels")
	piAgentDir := localmodels.ManagedPiDir(stateDir)
	if err := os.MkdirAll(piAgentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var gatewayRequests atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gatewayRequests.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"localmodels-byok","context_window":1048576}]}`))
	}))
	defer gateway.Close()
	if err := os.WriteFile(filepath.Join(piAgentDir, "models.json"), []byte(fmt.Sprintf(`{"providers":{"localmodels":{"baseUrl":"%s/v1","apiKey":"test-key"}}}`, gateway.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	writeByokOverlayFile(t, stateDir, "pi", "localmodels/localmodels-byok", "vendor/custom-gateway-model", gateway.URL, piAgentDir)

	var modelsJSON strings.Builder
	modelsJSON.WriteString("[")
	for i := range 470 {
		if i > 0 {
			modelsJSON.WriteByte(',')
		}
		if i == 465 {
			modelsJSON.WriteString(`{"provider":"localmodels","id":"localmodels-byok","name":"localmodels-byok","contextWindow":1048576}`)
		} else {
			fmt.Fprintf(&modelsJSON, `{"provider":"builtin","id":"model-%03d","name":"Built-in %03d"}`, i+1, i+1)
		}
	}
	modelsJSON.WriteString("]")
	catalogFile := filepath.Join(root, "pi-models.json")
	if err := os.WriteFile(catalogFile, []byte(modelsJSON.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	authFile := filepath.Join(root, "pi-auth-status")
	authCountFile := filepath.Join(root, "pi-auth-count")
	piExecutable := filepath.Join(root, "pi")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo '1.2.0'; exit 0; fi
if [ "$1" = "auth" ]; then
  echo call >> "$PI_AUTH_COUNT_FILE"
  IFS= read -r status < "$PI_AUTH_STATUS_FILE"
  if [ "$status" = "ready" ]; then
    echo '{"status":"ready"}'
    exit 0
  fi
  echo '{"status":"not_ready"}'
  exit 1
fi
while IFS= read -r line; do
  case "$line" in
  *linger-probe*) echo '{"type":"response","id":"linger-probe","command":"get_state","success":true,"data":{"isStreaming":false}}' ;;
  *linger-state*) echo '{"type":"response","id":"linger-state","command":"get_state","success":true,"data":{"model":{"provider":"localmodels","id":"localmodels-byok"},"thinkingLevel":"off"}}' ;;
  *linger-models*)
    IFS= read -r models < "$PI_CATALOG_FILE"
    printf '{"type":"response","id":"linger-models","command":"get_available_models","success":true,"data":{"models":%s}}\n' "$models" ;;
  esac
done
`
	if err := os.WriteFile(piExecutable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), piExecutable, "--version").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "1.2.0" {
		t.Fatalf("warm Pi fixture: err=%v output=%q", err, out)
	}
	baseEnv := map[string]string{
		"HOME": root, "PATH": root,
		"PI_CATALOG_FILE":     catalogFile,
		"PI_AUTH_STATUS_FILE": authFile,
		"PI_AUTH_COUNT_FILE":  authCountFile,
	}
	currentEnv := func() map[string]string {
		return localmodels.OverlayEnvironment(baseEnv, stateDir)
	}
	currentOptions := func() provider.DiscoveryOptions {
		return provider.DiscoveryOptions{
			ConfiguredPaths: map[string]string{"pi": piExecutable},
			Runtimes:        []string{"pi"},
			Environment:     currentEnv(),
			Timeout:         10 * time.Second,
		}
	}
	shape := func(result provider.DiscoveryResult) provider.DiscoveryResult {
		return shapeDiscoveredResult(result, stateDir, nil, nil)
	}
	wantModels := []provider.RuntimeModel{{
		ID:                     "localmodels/localmodels-byok",
		Label:                  "vendor/custom-gateway-model",
		AllowedReasoningEffort: []string{},
		ContextWindow:          1_048_576,
		Link:                   "api",
		IsDefault:              true,
	}}

	t.Run("steady ready stays shaped across auth and full refreshes", func(t *testing.T) {
		gatewayRequests.Store(0)
		if err := os.WriteFile(authFile, []byte("ready\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(authCountFile)
		initial, err := provider.Discover(t.Context(), currentOptions())
		if err != nil {
			t.Fatal(err)
		}
		initial = shape(initial)
		if !reflect.DeepEqual(initial.Diagnostics[0].Models, wantModels) {
			t.Fatalf("initial shaped models = %+v, want %+v", initial.Diagnostics[0].Models, wantModels)
		}
		if !reflect.DeepEqual(initial.Installations["pi"].Models, wantModels) {
			t.Fatalf("initial installation models = %+v, want %+v", initial.Installations["pi"].Models, wantModels)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		fullRefreshes := 0
		onChangedCalls := 0
		err = provider.MonitorRuntimeDiagnostics(ctx, provider.RuntimeMonitorOptions{
			Initial:               initial,
			Discovery:             currentOptions(),
			ResolveDiscovery:      currentOptions,
			RefreshInterval:       5 * time.Millisecond,
			FullRefreshEveryTicks: 2,
			Discover: func(ctx context.Context, options provider.DiscoveryOptions) (provider.DiscoveryResult, error) {
				fullRefreshes++
				result, discoverErr := provider.Discover(ctx, options)
				if fullRefreshes >= 2 {
					cancel()
				}
				return result, discoverErr
			},
			Shape: shape,
			OnChanged: func(next provider.DiscoveryResult) error {
				onChangedCalls++
				t.Errorf("unexpected OnChanged during steady BYOK refresh: %+v", next.Diagnostics)
				return nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("monitor exited with %v, want context.Canceled", err)
		}
		if fullRefreshes < 2 || onChangedCalls != 0 {
			t.Fatalf("fullRefreshes=%d onChangedCalls=%d", fullRefreshes, onChangedCalls)
		}
		// Auth-only ticks ran between full refreshes; verify at least 4 total
		// auth checks happened (1 initial + auth tick 1 + full tick 2 + auth tick 3 + full tick 4).
		rawCount, err := os.ReadFile(authCountFile)
		if err != nil || strings.Count(string(rawCount), "call\n") < 4 {
			t.Fatalf("auth probes = %q err=%v, want at least 4 across initial, auth, and full ticks", rawCount, err)
		}
		if got := int(gatewayRequests.Load()); got != 1+fullRefreshes {
			t.Fatalf("gateway /v1/models requests = %d, want %d (1 initial + %d full refreshes)", got, 1+fullRefreshes, fullRefreshes)
		}
	})

	t.Run("recovers on periodic auth refresh without user intervention", func(t *testing.T) {
		if err := os.WriteFile(authFile, []byte("not_ready\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		initial, err := provider.Discover(t.Context(), currentOptions())
		if err != nil {
			t.Fatal(err)
		}
		initial = shape(initial)
		if initial.Diagnostics[0].Status != "authentication_required" {
			t.Fatalf("initial status = %+v, want authentication_required", initial.Diagnostics[0])
		}
		if err := os.WriteFile(authFile, []byte("ready\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		providerCatalog := lingercontext.NewProviderCatalog(nil)
		controller := &controlController{}
		inventory := &runtimeInventory{}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		recovered := errors.New("recovered")
		err = provider.MonitorRuntimeDiagnostics(ctx, provider.RuntimeMonitorOptions{
			Initial:               initial,
			Discovery:             currentOptions(),
			ResolveDiscovery:      currentOptions,
			RefreshInterval:       5 * time.Millisecond,
			FullRefreshEveryTicks: 100,
			Shape:                 shape,
			OnChanged: func(next provider.DiscoveryResult) error {
				nextProviders, nextRuntimes := providerInstallations(next, currentEnv(), stateDir)
				providerCatalog.Replace(nextProviders)
				controller.UpdateDiagnostics(next.Diagnostics)
				if _, pubErr := inventory.publishIfChanged(ctx, nextRuntimes, next.Diagnostics); pubErr != nil {
					return pubErr
				}
				return recovered
			},
		})
		if !errors.Is(err, recovered) {
			t.Fatalf("monitor exited with %v, want recovered", err)
		}
		published, err := controller.Runtimes(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		controllerDiagnostics := published.([]provider.RuntimeDiagnostic)
		if controllerDiagnostics[0].Status != "ready" || !reflect.DeepEqual(controllerDiagnostics[0].Models, wantModels) {
			t.Fatalf("recovered controller diagnostic = %+v, want ready with %+v", controllerDiagnostics[0], wantModels)
		}
		if !reflect.DeepEqual(inventory.diagnostics[0].Models, wantModels) {
			t.Fatalf("recovered inventory models = %+v, want %+v", inventory.diagnostics[0].Models, wantModels)
		}
		installed, ok, err := providerCatalog.Lookup(t.Context(), "pi")
		if err != nil || !ok {
			t.Fatalf("recovered provider catalog lookup failed: ok=%v err=%v", ok, err)
		}
		if installed.DefaultModel != "localmodels/localmodels-byok" ||
			!installed.ModelGateway ||
			!installed.APILink ||
			!reflect.DeepEqual(installed.ContextWindows, map[string]int{"localmodels/localmodels-byok": 1_048_576}) {
			t.Fatalf("recovered provider installation = %+v", installed)
		}
	})
}

func writeByokOverlayFile(t *testing.T, stateDir, runtimeType, runtimeModel, modelLabel, gatewayURL, piAgentDir string) {
	t.Helper()
	overlayDoc := map[string]any{
		"schema":        "localmodels.model-source/v1",
		"mode":          "byok",
		"runtime":       runtimeType,
		"runtime_model": runtimeModel,
		"model_label":   modelLabel,
		"gateway_url":   gatewayURL,
		"environment":   map[string]string{"PI_CODING_AGENT_DIR": piAgentDir},
	}
	encodedOverlay, err := json.Marshal(overlayDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "model-source.json"), encodedOverlay, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRefreshAllowedPausesInTerminalGatewayStates(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{state: "connecting", want: true},
		{state: "connected", want: true},
		{state: "upgrade-required", want: false},
		{state: "authentication-failed", want: false},
		{state: "identity-conflict", want: false},
	} {
		if got := runtimeRefreshAllowed(tc.state); got != tc.want {
			t.Fatalf("runtimeRefreshAllowed(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
}

// The first discovery runs before the Library exists; the hello it feeds
// still lists the local model a quit unloaded, from the remembered entries.
func TestTheFirstDiscoveryListsRememberedLocalModels(t *testing.T) {
	directory := t.TempDir()
	piModel := "localmodels-library/localmodels-lib-qwen3-4b-q4-k-m/Qwen3-4B-Q4_K_M"
	remembered := fmt.Sprintf(`{"schema":"linger.local-models-pi-catalog/v1","models":{%q:{"id":%q,"label":"Qwen3 4B","allowed_reasoning_effort":["high"],"default_reasoning_effort":"high"}}}`, piModel, piModel)
	if err := os.WriteFile(filepath.Join(directory, "pi-catalog.json"), []byte(remembered), 0o600); err != nil {
		t.Fatal(err)
	}
	raw := provider.DiscoveryResult{Diagnostics: []provider.RuntimeDiagnostic{{
		Type: "pi", Status: "authentication_required", Protocol: "rpc", ExecutablePath: filepath.Join(directory, "pi"),
		Models: []provider.RuntimeModel{}, Error: &provider.DiagnosticError{Code: "RUNTIME_AUTHENTICATION_REQUIRED", Message: "sign in"},
	}}}
	shaped := shapeDiscoveredResult(raw, t.TempDir(), localmodels.NewPiCatalog(directory), nil)
	pi := shaped.Diagnostics[0]
	if pi.Status != "ready" || pi.Error != nil || len(pi.Models) != 1 || pi.Models[0].ID != piModel || pi.Models[0].DefaultReasoningEffort != "high" {
		t.Fatalf("pi = %+v", pi)
	}
	if _, ok := shaped.Installations["pi"]; !ok {
		t.Fatalf("installations = %+v", shaped.Installations)
	}
	if raw.Diagnostics[0].Status != "authentication_required" {
		t.Fatal("shaping changed the raw result")
	}
}

func TestRuntimeCredentialFilesIncludesAntigravity(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	files := runtimeCredentialFiles(map[string]string{"HOME": home})
	want := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if files["antigravity"] != want {
		t.Fatalf("antigravity credential file = %q, want %q", files["antigravity"], want)
	}

	userProfile := filepath.Join(t.TempDir(), "profile")
	winFiles := runtimeCredentialFiles(map[string]string{"USERPROFILE": userProfile})
	wantWin := filepath.Join(userProfile, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if winFiles["antigravity"] != wantWin {
		t.Fatalf("antigravity USERPROFILE credential file = %q, want %q", winFiles["antigravity"], wantWin)
	}
	if wantCodex := filepath.Join(userProfile, ".codex", "auth.json"); winFiles["codex"] != wantCodex {
		t.Fatalf("codex USERPROFILE credential file = %q, want %q", winFiles["codex"], wantCodex)
	}
	if wantClaude := filepath.Join(userProfile, ".claude", ".credentials.json"); winFiles["claude"] != wantClaude {
		t.Fatalf("claude USERPROFILE credential file = %q, want %q", winFiles["claude"], wantClaude)
	}

	emptyFiles := runtimeCredentialFiles(map[string]string{})
	if len(emptyFiles) != 0 {
		t.Fatalf("unexpected credential files when home is empty: %+v", emptyFiles)
	}
}

func TestAntigravityExecutableTrackerDetectsPathChanges(t *testing.T) {
	discovery := func(path string) provider.DiscoveryResult {
		if path == "" {
			return provider.DiscoveryResult{}
		}
		return provider.DiscoveryResult{
			Installations: map[string]provider.RuntimeDiagnostic{
				"antigravity": {Type: "antigravity", ExecutablePath: path},
			},
		}
	}
	tracker := &antigravityExecutableTracker{path: "/usr/local/bin/agy"}
	if tracker.changed(discovery("/usr/local/bin/agy")) {
		t.Fatal("unchanged path reported changed")
	}
	if !tracker.changed(discovery("/opt/homebrew/bin/agy")) {
		t.Fatal("swapped path did not report changed")
	}
	if tracker.changed(discovery("/opt/homebrew/bin/agy")) {
		t.Fatal("repeated swapped path reported changed")
	}
	if !tracker.changed(discovery("")) {
		t.Fatal("removed executable did not report changed")
	}
	if tracker.changed(discovery("")) {
		t.Fatal("steady absent executable reported changed")
	}
	if !tracker.changed(discovery("/usr/local/bin/agy")) {
		t.Fatal("reinstalled executable did not report changed")
	}
}

type mainTestIdentityStore struct{ value transport.Identity }

func (s mainTestIdentityStore) LoadOrCreate(context.Context) (transport.Identity, error) {
	return s.value, nil
}

type mainTestResolver struct{}

func (mainTestResolver) Resolve(context.Context, protocol.Command, json.RawMessage) (provider.OperationSpec, error) {
	return provider.OperationSpec{}, errors.New("not implemented")
}

type mainTestStream struct {
	mu       sync.Mutex
	commands []protocol.Command
	events   []protocol.Event
	sendErr  error
	wait     <-chan struct{}
}

func (s *mainTestStream) Receive(ctx context.Context) (protocol.Command, error) {
	s.mu.Lock()
	if len(s.commands) > 0 {
		cmd := s.commands[0]
		s.commands = s.commands[1:]
		s.mu.Unlock()
		return cmd, nil
	}
	s.mu.Unlock()
	if s.wait != nil {
		select {
		case <-s.wait:
		case <-ctx.Done():
			return protocol.Command{}, ctx.Err()
		}
	}
	return protocol.Command{}, io.EOF
}

func (s *mainTestStream) Send(_ context.Context, event protocol.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	s.events = append(s.events, event)
	return nil
}

func (s *mainTestStream) setSendErr(err error) {
	s.mu.Lock()
	s.sendErr = err
	s.mu.Unlock()
}

func (s *mainTestStream) Close() error { return nil }

func (s *mainTestStream) eventCount(eventType string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, event := range s.events {
		if event.Type == eventType {
			count++
		}
	}
	return count
}

type mainTestControlPlane struct{ stream transport.Stream }

func (p mainTestControlPlane) Connect(context.Context, transport.Hello) (transport.Stream, error) {
	return p.stream, nil
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func inventoryRevision(inventory *runtimeInventory) uint64 {
	inventory.mu.Lock()
	defer inventory.mu.Unlock()
	return inventory.revision
}

func TestApplyRuntimeDiscoverySkipsGatewayPublishWhenOnlyExecutionPathOrCheckedAtChanges(t *testing.T) {
	var logBuf syncLogBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	identity, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var closeReleaseOnce sync.Once
	closeRelease := func() { closeReleaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	stream := &mainTestStream{
		commands: []protocol.Command{{Type: "runner.welcome", ConnectionEpoch: 1}},
		wait:     release,
	}

	codexBin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	codexCanonical, err := filepath.EvalSymlinks(codexBin)
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	initialResult := provider.DiscoveryResult{
		Diagnostics: []provider.RuntimeDiagnostic{
			{
				Type:           "codex",
				Status:         "ready",
				Protocol:       "app-server",
				CheckedAt:      t0,
				Version:        "codex-cli 0.171.0",
				Models:         []provider.RuntimeModel{{ID: "gpt-5", Label: "GPT-5", Link: "subscription", IsDefault: true}},
				ExecutablePath: codexCanonical,
				EntryPath:      codexBin,
				ExecutionPath:  "/v1/bin:/usr/bin",
			},
			{
				Type:   "antigravity",
				Status: "not_installed",
			},
		},
	}
	initialResult.Installations = provider.InstallationsFromDiagnostics(initialResult.Diagnostics)

	env := map[string]string{"HOME": t.TempDir(), "PATH": "/usr/bin"}
	initialProviders, initialRuntimes := providerInstallations(initialResult, env, "")
	providerCatalog := lingercontext.NewProviderCatalog(initialProviders)
	computer := computerconfig.Config{
		ComputerID: "comp-1",
		Owners:     []computerconfig.Owner{{TenantID: "tenant-1", OwnerActorID: "owner-1"}},
	}
	rejected := provider.NewRejectedModels(nil)
	initialDiagnosticsJSON, err := provider.DiagnosticsJSON(provider.GatewayDiagnostics(initialResult.Diagnostics))
	if err != nil {
		t.Fatal(err)
	}
	localDaemon, err := daemon.New(daemon.Options{
		ComputerID:          computer.ComputerID,
		ControlPlane:        mainTestControlPlane{stream: stream},
		IdentityStore:       mainTestIdentityStore{value: identity},
		OperationResolver:   mainTestResolver{},
		Ledger:              daemon.NewMemoryLedger(),
		Registrations:       registration.NewMemoryStore(),
		Assignments:         assignment.NewMemoryStore(),
		Runtimes:            initialRuntimes,
		RuntimeDiagnostics:  initialDiagnosticsJSON,
		RuntimeObservations: runtimeObservations(computer, provider.GatewayDiagnostics(initialResult.Diagnostics), 10),
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- localDaemon.Run(runCtx) }()
	deadline := time.Now().Add(5 * time.Second)
	for localDaemon.GatewayState() != "connected" {
		if time.Now().After(deadline) {
			t.Fatal("daemon did not reach connected state")
		}
		time.Sleep(10 * time.Millisecond)
	}

	controller := &controlController{daemon: localDaemon, diagnostics: initialResult.Diagnostics}
	inventory, err := newRuntimeInventory(computer, rejected, initialRuntimes, initialResult.Diagnostics, 10)
	if err != nil {
		t.Fatal(err)
	}
	inventory.start(runCtx, localDaemon)

	// Changing only ExecutionPath and CheckedAt must update providerCatalog and
	// controller, while skipping logRuntimeDiagnostics and gateway publish.
	pathOnly := provider.DiscoveryResult{
		Diagnostics: []provider.RuntimeDiagnostic{
			{
				Type:           "codex",
				Status:         "ready",
				Protocol:       "app-server",
				CheckedAt:      t0.Add(time.Minute),
				Version:        "codex-cli 0.171.0",
				Models:         []provider.RuntimeModel{{ID: "gpt-5", Label: "GPT-5", Link: "subscription", IsDefault: true}},
				ExecutablePath: codexCanonical,
				EntryPath:      codexBin,
				ExecutionPath:  "/v2/bin:/usr/bin",
			},
			{
				Type:   "antigravity",
				Status: "not_installed",
			},
		},
	}
	pathOnly.Installations = provider.InstallationsFromDiagnostics(pathOnly.Diagnostics)
	if err := applyRuntimeDiscovery(runCtx, pathOnly, env, "", providerCatalog, controller, inventory); err != nil {
		t.Fatalf("path-only discovery err=%v, want nil", err)
	}
	if got, ok, lookupErr := providerCatalog.Lookup(runCtx, "codex"); lookupErr != nil || !ok || got.Environment["PATH"] != "/v2/bin:/usr/bin" {
		t.Fatalf("providerCatalog PATH was not updated: ok=%v err=%v env=%v", ok, lookupErr, got.Environment)
	}
	ctrlDiagRaw, _ := controller.Runtimes(runCtx)
	ctrlDiags := ctrlDiagRaw.([]provider.RuntimeDiagnostic)
	if ctrlDiags[0].ExecutionPath != "/v2/bin:/usr/bin" || !ctrlDiags[0].CheckedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("controller diagnostics were not updated: %+v", ctrlDiags[0])
	}
	if rev := inventoryRevision(inventory); rev != 10 || stream.eventCount(protocol.EventRuntimeDiagnostics) != 0 {
		t.Fatalf("unexpected gateway publish: revision=%d events=%d", rev, stream.eventCount(protocol.EventRuntimeDiagnostics))
	}
	if strings.Contains(logBuf.String(), "runtime.diagnostic") {
		t.Fatalf("unexpected runtime.diagnostic log on path-only update:\n%s", logBuf.String())
	}

	// Changing a Gateway-visible field (Models) must log and publish.
	modelsChanged := provider.DiscoveryResult{
		Diagnostics: []provider.RuntimeDiagnostic{
			{
				Type:           "codex",
				Status:         "ready",
				Protocol:       "app-server",
				CheckedAt:      t0.Add(2 * time.Minute),
				Version:        "codex-cli 0.171.0",
				Models:         []provider.RuntimeModel{{ID: "gpt-6", Label: "GPT-6", Link: "subscription", IsDefault: true}},
				ExecutablePath: codexCanonical,
				EntryPath:      codexBin,
				ExecutionPath:  "/v2/bin:/usr/bin",
			},
		},
	}
	modelsChanged.Installations = provider.InstallationsFromDiagnostics(modelsChanged.Diagnostics)
	if err := applyRuntimeDiscovery(runCtx, modelsChanged, env, "", providerCatalog, controller, inventory); err != nil {
		t.Fatalf("models-changed discovery err=%v, want nil", err)
	}
	if rev := inventoryRevision(inventory); rev != 11 || stream.eventCount(protocol.EventRuntimeDiagnostics) != 1 {
		t.Fatalf("gateway publish did not run: revision=%d events=%d", rev, stream.eventCount(protocol.EventRuntimeDiagnostics))
	}
	if !strings.Contains(logBuf.String(), "runtime.diagnostic") {
		t.Fatalf("expected runtime.diagnostic log on model change")
	}

	// Model rejection still republishes.
	inventory.reject("codex", "gpt-6")
	deadline = time.Now().Add(5 * time.Second)
	for stream.eventCount(protocol.EventRuntimeDiagnostics) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("reject did not republish runtime inventory; revision=%d", inventoryRevision(inventory))
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelRun()
	closeRelease()
	<-runDone
}

func TestApplyRuntimeDiscoveryCommitsOnlyAfterGatewayPublishSucceeds(t *testing.T) {
	var logBuf syncLogBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	identity, err := transport.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var closeReleaseOnce sync.Once
	closeRelease := func() { closeReleaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	stream := &mainTestStream{
		commands: []protocol.Command{{Type: "runner.welcome", ConnectionEpoch: 1}},
		wait:     release,
	}

	codexBin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	codexCanonical, err := filepath.EvalSymlinks(codexBin)
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	initialResult := provider.DiscoveryResult{
		Diagnostics: []provider.RuntimeDiagnostic{{
			Type:           "codex",
			Status:         "ready",
			Protocol:       "app-server",
			CheckedAt:      t0,
			Version:        "codex-cli 0.171.0",
			Models:         []provider.RuntimeModel{{ID: "gpt-5", Label: "GPT-5", Link: "subscription", IsDefault: true}},
			ExecutablePath: codexCanonical,
			EntryPath:      codexBin,
			ExecutionPath:  "/v1/bin:/usr/bin",
		}},
	}
	initialResult.Installations = provider.InstallationsFromDiagnostics(initialResult.Diagnostics)

	env := map[string]string{"HOME": t.TempDir(), "PATH": "/usr/bin"}
	initialProviders, initialRuntimes := providerInstallations(initialResult, env, "")
	providerCatalog := lingercontext.NewProviderCatalog(initialProviders)
	computer := computerconfig.Config{
		ComputerID: "comp-1",
		Owners:     []computerconfig.Owner{{TenantID: "tenant-1", OwnerActorID: "owner-1"}},
	}
	initialDiagnosticsJSON, err := provider.DiagnosticsJSON(provider.GatewayDiagnostics(initialResult.Diagnostics))
	if err != nil {
		t.Fatal(err)
	}
	localDaemon, err := daemon.New(daemon.Options{
		ComputerID:          computer.ComputerID,
		ControlPlane:        mainTestControlPlane{stream: stream},
		IdentityStore:       mainTestIdentityStore{value: identity},
		OperationResolver:   mainTestResolver{},
		Ledger:              daemon.NewMemoryLedger(),
		Registrations:       registration.NewMemoryStore(),
		Assignments:         assignment.NewMemoryStore(),
		Runtimes:            initialRuntimes,
		RuntimeDiagnostics:  initialDiagnosticsJSON,
		RuntimeObservations: runtimeObservations(computer, provider.GatewayDiagnostics(initialResult.Diagnostics), 10),
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- localDaemon.Run(runCtx) }()
	deadline := time.Now().Add(5 * time.Second)
	for localDaemon.GatewayState() != "connected" {
		if time.Now().After(deadline) {
			t.Fatal("daemon did not reach connected state")
		}
		time.Sleep(10 * time.Millisecond)
	}

	controller := &controlController{daemon: localDaemon, diagnostics: initialResult.Diagnostics}
	inventory, err := newRuntimeInventory(computer, provider.NewRejectedModels(nil), initialRuntimes, initialResult.Diagnostics, 10)
	if err != nil {
		t.Fatal(err)
	}
	inventory.start(runCtx, localDaemon)

	modelsChanged := provider.DiscoveryResult{
		Diagnostics: []provider.RuntimeDiagnostic{{
			Type:           "codex",
			Status:         "ready",
			Protocol:       "app-server",
			CheckedAt:      t0.Add(time.Minute),
			Version:        "codex-cli 0.171.0",
			Models:         []provider.RuntimeModel{{ID: "gpt-6", Label: "GPT-6", Link: "subscription", IsDefault: true}},
			ExecutablePath: codexCanonical,
			EntryPath:      codexBin,
			ExecutionPath:  "/v2/bin:/usr/bin",
		}},
	}
	modelsChanged.Installations = provider.InstallationsFromDiagnostics(modelsChanged.Diagnostics)

	// Inject a transient Gateway send error: must return error, suppress
	// runtime.diagnostic log, and leave publishedGateway uncommitted.
	stream.setSendErr(errors.New("transient gateway send error"))
	if err := applyRuntimeDiscovery(runCtx, modelsChanged, env, "", providerCatalog, controller, inventory); err == nil {
		t.Fatal("expected failed publish on transient stream error")
	}
	if stream.eventCount(protocol.EventRuntimeDiagnostics) != 0 {
		t.Fatalf("unexpected gateway event on failed publish: events=%d", stream.eventCount(protocol.EventRuntimeDiagnostics))
	}
	if strings.Contains(logBuf.String(), "runtime.diagnostic") {
		t.Fatalf("logged runtime.diagnostic on failed gateway publish:\n%s", logBuf.String())
	}

	// Clear the transient error and retry: must commit and emit runtime.diagnostic once.
	stream.setSendErr(nil)
	if err := applyRuntimeDiscovery(runCtx, modelsChanged, env, "", providerCatalog, controller, inventory); err != nil {
		t.Fatalf("retry after transient error failed: err=%v", err)
	}
	if stream.eventCount(protocol.EventRuntimeDiagnostics) != 1 {
		t.Fatalf("gateway events = %d, want 1", stream.eventCount(protocol.EventRuntimeDiagnostics))
	}
	if got := strings.Count(logBuf.String(), "runtime.diagnostic"); got != 1 {
		t.Fatalf("runtime.diagnostic log count = %d, want 1:\n%s", got, logBuf.String())
	}

	cancelRun()
	closeRelease()
	<-runDone
}

func TestResidentProcessesRemainReusableAcrossMonitorTicksWithFnmAndShellTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX terminal and resident fixture")
	}
	root := t.TempDir()
	// Isolate macOS keychain lookups during Claude discovery/probes.
	if runtime.GOOS == "darwin" {
		secDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(secDir, "security"), []byte("#!/bin/sh\nexit 44\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", secDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Cleanup(func() {
		_, _ = native.StopAllParkedResidents()
		native.FlushTimings()
	})

	fnmInstall := filepath.Join(root, "fnm", "node-versions", "v22.0.0", "installation")
	nodeBin := filepath.Join(fnmInstall, "bin")
	multishellsDir := filepath.Join(root, "state", "fnm_multishells")
	workDir := filepath.Join(root, "workspace")
	runtimeHomeRoot := filepath.Join(root, "runtime-homes")
	tempBase := filepath.Join(root, "op-tmp")
	for _, dir := range []string{nodeBin, multishellsDir, workDir, runtimeHomeRoot, tempBase} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nodeBin, "fixture-node"), []byte("#!/bin/sh\nexec /bin/sh \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	sed, err := exec.LookPath("sed")
	if err != nil {
		t.Fatal(err)
	}
	codexTurnLog := filepath.Join(root, "codex-turns.log")
	claudeTurnLog := filepath.Join(root, "claude-turns.log")
	piTurnLog := filepath.Join(root, "pi-turns.log")

	codexScript := `#!/usr/bin/env fixture-node
if [ "$1" = "--version" ]; then echo "codex-cli 0.171.0"; exit 0; fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | "$LINGER_TEST_SED" -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | "$LINGER_TEST_SED" -n 's/.*"method":"\([^"]*\)".*/\1/p')
  [ -n "$id" ] || continue
  case "$method" in
  config/read) result='{"config":{"features":{"memories":false,"memory_tool":false}}}' ;;
  account/read) result='{"account":{"type":"chatgpt"},"requiresOpenaiAuth":true}' ;;
  model/list) result='{"data":[{"id":"gpt-test","isDefault":true}],"nextCursor":null}' ;;
  thread/start|thread/resume)
    result='{"thread":{"id":"thread-1"}}' ;;
  turn/start)
    echo "$$" >> "$CODEX_TURN_LOG"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-1"}}}\n' "$id"
    printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-1"}}}\n'
    printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}}\n'
    continue ;;
  *) result='{}' ;;
  esac
  printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done
`
	claudeScript := `#!/usr/bin/env fixture-node
if [ "$1" = "--version" ]; then echo "claude 2.1.284"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--effort <level> (low, medium, high)"; exit 0; fi
if [ "$1 $2 $3" = "auth status --json" ]; then echo '{"loggedIn":true}'; exit 0; fi
while IFS= read -r line; do
  case "$line" in
  *'"request_id":"linger-catalog"'*)
    printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"linger-catalog","response":{"models":[{"value":"claude-test","displayName":"Claude test"}]}}}' ;;
  *'"type":"control_request"'*)
    rid=$(printf '%s' "$line" | "$LINGER_TEST_SED" -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$rid" ;;
  *'"type":"user"'*)
    echo "$$" >> "$CLAUDE_TURN_LOG"
    uuid=$(printf '%s' "$line" | "$LINGER_TEST_SED" -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
    printf '{"type":"system","subtype":"init","session_id":"12345678-4321-4321-8321-123456789012"}\n'
    printf '{"type":"user","isReplay":true,"uuid":"%s","session_id":"12345678-4321-4321-8321-123456789012"}\n' "$uuid"
    printf '{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","result":"done","session_id":"12345678-4321-4321-8321-123456789012","user_message_uuid":"%s"}\n' "$uuid" ;;
  esac
done
`
	piScript := `#!/usr/bin/env fixture-node
if [ "$1" = "--version" ]; then echo "1.2.0"; exit 0; fi
if [ "$1" = "auth" ]; then echo '{"status":"ready"}'; exit 0; fi
session_dir=""
session_id=""
while [ $# -gt 0 ]; do
  case "$1" in
  --session-dir) session_dir="$2"; shift 2 ;;
  --session-id) session_id="$2"; shift 2 ;;
  *) shift ;;
  esac
done
while IFS= read -r line; do
  rid=$(printf '%s' "$line" | "$LINGER_TEST_SED" -n 's/.*"id":"\([^"]*\)".*/\1/p')
  case "$line" in
  *linger-probe*) printf '{"type":"response","id":"linger-probe","command":"get_state","success":true,"data":{"isStreaming":false}}\n' ;;
  *linger-state*) printf '{"type":"response","id":"linger-state","command":"get_state","success":true,"data":{"thinkingLevel":"off"}}\n' ;;
  *linger-models*) printf '{"type":"response","id":"linger-models","command":"get_available_models","success":true,"data":{"models":[{"provider":"localmodels-byok","id":"pi-test","name":"Pi test"}]}}\n' ;;
  *'"type":"get_state"'*)
    printf '{"type":"response","id":"%s","command":"get_state","success":true,"data":{"sessionId":"%s","isStreaming":false,"isCompacting":false,"pendingMessageCount":0,"model":{"provider":"localmodels-byok","id":"pi-test"}}}\n' "$rid" "$session_id" ;;
  *'"type":"prompt"'*)
    echo "$$" >> "$PI_TURN_LOG"
    printf '{"type":"session","id":"%s","cwd":"%s"}\n' "$session_id" "$PWD" > "$session_dir/fixture_${session_id}.jsonl"
    printf '{"type":"response","id":"%s","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$rid"
    printf '{"type":"agent_start"}\n'
    printf '{"type":"message_start","message":{"role":"assistant"}}\n'
    printf '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}\n'
    printf '{"type":"message_end","message":{"role":"assistant","model":"localmodels-byok/pi-test","stopReason":"stop","content":[{"type":"text","text":"done"}]}}\n'
    printf '{"type":"agent_end"}\n'
    printf '{"type":"agent_settled","aborted":false}\n' ;;
  esac
done
`
	for name, body := range map[string]string{"codex": codexScript, "claude": claudeScript, "pi": piScript} {
		if err := os.WriteFile(filepath.Join(nodeBin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	zshrc := filepath.Join(root, ".zshrc")
	if err := os.WriteFile(zshrc, []byte("# initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shellSeqFile := filepath.Join(root, "shell-seq")
	shellTimeoutGate := filepath.Join(root, "shell-timeout")
	shellTimeoutStarted := filepath.Join(root, "shell-timeout-started")
	shell := filepath.Join(root, "fnm-login-shell")
	shellScript := `#!/bin/sh
seq=0
if [ -f "$SHELL_SEQ_FILE" ]; then read seq < "$SHELL_SEQ_FILE"; fi
seq=$((seq + 1))
echo "$seq" > "$SHELL_SEQ_FILE"
link="$MULTISHELLS_DIR/shell_${seq}_$$"
ln -s "$FNM_INSTALL_DIR" "$link"
if [ -f "$SHELL_TIMEOUT_GATE" ]; then
  printf 'started\n' > "$SHELL_TIMEOUT_STARTED"
  sleep 8
  exit 0
fi
export FNM_MULTISHELL_PATH="$link"
export PATH="$link/bin:/usr/bin:/bin"
exec /bin/sh -c "$2"
`
	if err := os.WriteFile(shell, []byte(shellScript), 0o700); err != nil {
		t.Fatal(err)
	}

	baseEnv := map[string]string{
		"HOME":                  root,
		"SHELL":                 shell,
		"PATH":                  "/usr/bin:/bin",
		"PI_CODING_AGENT_DIR":   filepath.Join(root, "managed-pi"),
		"XDG_STATE_HOME":        filepath.Join(root, "state"),
		"LINGER_TEST_SED":       sed,
		"FNM_INSTALL_DIR":       fnmInstall,
		"MULTISHELLS_DIR":       multishellsDir,
		"SHELL_SEQ_FILE":        shellSeqFile,
		"SHELL_TIMEOUT_GATE":    shellTimeoutGate,
		"SHELL_TIMEOUT_STARTED": shellTimeoutStarted,
		"CODEX_TURN_LOG":        codexTurnLog,
		"CLAUDE_TURN_LOG":       claudeTurnLog,
		"PI_TURN_LOG":           piTurnLog,
	}
	currentOptions := func() provider.DiscoveryOptions {
		return provider.DiscoveryOptions{
			Runtimes:        []string{"codex", "claude", "pi"},
			BundledPaths:    map[string]string{"pi": filepath.Join(nodeBin, "pi")},
			RuntimeHomeRoot: runtimeHomeRoot,
			Environment:     maps.Clone(baseEnv),
			Timeout:         10 * time.Second,
		}
	}

	termCache := provider.NewTerminalEnvironmentCache()
	initial, err := termCache.Discover(t.Context(), currentOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []string{"codex", "claude", "pi"} {
		if _, ok := initial.Installations[rt]; !ok {
			t.Fatalf("%s was not discovered: %+v", rt, initial.Diagnostics)
		}
		if !strings.HasPrefix(initial.Installations[rt].ExecutionPath, nodeBin+":") {
			t.Fatalf("%s ExecutionPath=%q, want stabilized %q prefix", rt, initial.Installations[rt].ExecutionPath, nodeBin)
		}
	}
	if leftover, err := os.ReadDir(multishellsDir); err != nil || len(leftover) != 0 {
		t.Fatalf("fnm_multishells leaked symlinks after initial discover: entries=%v err=%v", leftover, err)
	}

	initialProviders, initialRuntimes := providerInstallations(initial, baseEnv, "")
	providerCatalog := lingercontext.NewProviderCatalog(initialProviders)
	inventory, err := newRuntimeInventory(computerconfig.Config{ComputerID: "comp-1"}, provider.NewRejectedModels(nil), initialRuntimes, initial.Diagnostics, 1)
	if err != nil {
		t.Fatal(err)
	}
	controller := &controlController{diagnostics: initial.Diagnostics}
	executor := provider.Executor{TempBase: tempBase, RuntimeHomeRoot: runtimeHomeRoot}

	runTurn := func(runtimeType, sessionID, resumeID string) provider.Result {
		t.Helper()
		installed, ok, lookupErr := providerCatalog.Lookup(t.Context(), runtimeType)
		if lookupErr != nil || !ok {
			t.Fatalf("lookup %s: ok=%v err=%v", runtimeType, ok, lookupErr)
		}
		execEnv := maps.Clone(installed.Environment)
		execEnv["TEAMHUB_CONFIG"] = filepath.Join(root, "teamhub.json")
		execEnv["TEAMHUB_PROFILE"] = "runtime"
		spec := provider.OperationSpec{
			OperationKind:    "run.start",
			Provider:         runtimeType,
			ExecutablePath:   installed.ExecutablePath,
			WorkingDirectory: workDir,
			Prompt:           "hello",
			Environment:      execEnv,
			Timeout:          15 * time.Second,
			CodexVersion:     "0.171.0",
			TenantID:         "tenant-1",
			OwnerActorID:     "owner-1",
			AgentID:          "agent-1",
			ScopeID:          "context-1",
		}
		if runtimeType == "codex" {
			spec.ResumeSessionID = resumeID
		} else if resumeID != "" {
			spec.ResumeSessionID = resumeID
		} else {
			spec.CreateProviderSessionID = sessionID
		}
		execution, startErr := executor.Start(t.Context(), spec, func(context.Context, protocol.Event) error { return nil })
		if startErr != nil {
			t.Fatalf("%s Start failed: %v", runtimeType, startErr)
		}
		result := <-execution.Result
		if result.Status != "completed" {
			t.Fatalf("%s turn failed: %+v", runtimeType, result)
		}
		return result
	}

	const claudeSession = "12345678-4321-4321-8321-123456789012"
	const piSession = "87654321-4321-4321-8321-123456789012"
	codexFirst := runTurn("codex", "", "")
	runTurn("claude", claudeSession, "")
	runTurn("pi", piSession, "")

	// Run MonitorRuntimeDiagnostics across:
	// 1) steady full ticks (no shell launch)
	// 2) .zshrc change creating a new fnm_multishells symlink (stabilized + cleaned up)
	// 3) .zshrc change with shell timeout (never degrades cached PATH)
	monitorCtx, cancelMonitor := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelMonitor()

	var fullRefreshCount atomic.Int32
	var phase atomic.Int32
	modTime := time.Now().Add(2 * time.Second)
	touchZshrc := func() {
		modTime = modTime.Add(time.Second)
		_ = os.WriteFile(zshrc, []byte(fmt.Sprintf("# edit %d\n", modTime.Unix())), 0o600)
		_ = os.Chtimes(zshrc, modTime, modTime)
	}

	concurrentUserTab := filepath.Join(multishellsDir, "concurrent_user_tab")
	concurrentDone := make(chan struct{})
	var concurrentStarted atomic.Bool
	var concurrentErr error
	t.Cleanup(func() {
		if concurrentStarted.Load() {
			<-concurrentDone
		}
	})

	assertPostTimeoutMultishells := func(tb testing.TB) {
		tb.Helper()
		if _, statErr := os.Lstat(concurrentUserTab); statErr != nil {
			tb.Errorf("concurrent fnm_multishells symlink %s was deleted: %v", concurrentUserTab, statErr)
		}
		entries, readErr := os.ReadDir(multishellsDir)
		if readErr != nil {
			tb.Errorf("read fnm_multishells: %v", readErr)
			return
		}
		var names []string
		hasTimeoutLink := false
		hasConcurrent := false
		for _, entry := range entries {
			name := entry.Name()
			names = append(names, name)
			switch {
			case name == "concurrent_user_tab":
				hasConcurrent = true
			case strings.HasPrefix(name, "shell_3_"):
				hasTimeoutLink = true
			case strings.HasPrefix(name, "shell_1_") || strings.HasPrefix(name, "shell_2_"):
				tb.Errorf("healthy tick symlink %s leaked after timeout: entries=%v", name, names)
			default:
				tb.Errorf("unexpected fnm_multishells entry %s after timeout: entries=%v", name, names)
			}
		}
		if !hasConcurrent || !hasTimeoutLink || len(entries) != 2 {
			tb.Errorf("fnm_multishells entries after timeout = %v, want concurrent_user_tab and one shell_3_*", names)
		}
	}

	monitorErr := provider.MonitorRuntimeDiagnostics(monitorCtx, provider.RuntimeMonitorOptions{
		Initial:               initial,
		Discovery:             currentOptions(),
		ResolveDiscovery:      currentOptions,
		TerminalEnvironment:   termCache,
		RefreshInterval:       10 * time.Millisecond,
		FullRefreshEveryTicks: 1,
		RefreshAllowed: func() bool {
			tick := fullRefreshCount.Add(1)
			switch {
			case tick == 3 && phase.CompareAndSwap(0, 1):
				// Verify steady ticks did not re-run the shell.
				seqData, _ := os.ReadFile(shellSeqFile)
				if strings.TrimSpace(string(seqData)) != "1" {
					t.Errorf("steady monitor ticks re-ran shell: seq=%q", string(seqData))
				}
				// Trigger a .zshrc reload with a brand-new fnm_multishells symlink.
				touchZshrc()
			case tick == 5 && phase.CompareAndSwap(1, 2):
				seqData, _ := os.ReadFile(shellSeqFile)
				if strings.TrimSpace(string(seqData)) != "2" {
					t.Errorf(".zshrc edit did not trigger shell re-capture: seq=%q", string(seqData))
				}
				if leftover, readErr := os.ReadDir(multishellsDir); readErr != nil || len(leftover) != 0 {
					t.Errorf("fnm_multishells leaked symlinks after healthy ticks: entries=%v err=%v", leftover, readErr)
				}
				// Trigger a .zshrc reload while the shell times out and a concurrent
				// user session creates a symlink in the shared fnm_multishells dir.
				_ = os.WriteFile(shellTimeoutGate, []byte("1\n"), 0o600)
				concurrentStarted.Store(true)
				go func() {
					defer close(concurrentDone)
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					for {
						if _, statErr := os.Stat(shellTimeoutStarted); statErr == nil {
							concurrentErr = os.Symlink(fnmInstall, concurrentUserTab)
							return
						}
						select {
						case <-monitorCtx.Done():
							concurrentErr = monitorCtx.Err()
							return
						case <-ticker.C:
						}
					}
				}()
				touchZshrc()
			case tick >= 8 && phase.Load() == 2:
				if concurrentStarted.Load() {
					select {
					case <-concurrentDone:
					case <-monitorCtx.Done():
					}
					if concurrentErr != nil {
						t.Errorf("failed to create concurrent fnm_multishells symlink during timeout: %v", concurrentErr)
					}
				}
				seqData, _ := os.ReadFile(shellSeqFile)
				if strings.TrimSpace(string(seqData)) != "3" {
					t.Errorf("shell timeout did not invoke once and back off across monitor ticks: seq=%q, want 3", string(seqData))
				}
				assertPostTimeoutMultishells(t)
				cancelMonitor()
				return false
			}
			return true
		},
		OnChanged: func(next provider.DiscoveryResult) error {
			return applyRuntimeDiscovery(monitorCtx, next, baseEnv, "", providerCatalog, controller, inventory)
		},
	})
	if !errors.Is(monitorErr, context.Canceled) {
		t.Fatalf("monitor exited with %v, want context.Canceled", monitorErr)
	}
	assertPostTimeoutMultishells(t)
	if rev := inventoryRevision(inventory); rev != 1 {
		t.Fatalf("Gateway inventory revision bumped unnecessarily: got %d, want 1", rev)
	}

	// Second turn for all 3 Runtimes must adopt the parked residents without recycling.
	runTurn("codex", "", codexFirst.SessionID)
	runTurn("claude", "", claudeSession)
	runTurn("pi", "", piSession)

	for _, pair := range []struct {
		name string
		log  string
	}{
		{"codex", codexTurnLog},
		{"claude", claudeTurnLog},
		{"pi", piTurnLog},
	} {
		data, readErr := os.ReadFile(pair.log)
		if readErr != nil {
			t.Fatalf("read %s turn log: %v", pair.name, readErr)
		}
		pids := strings.Fields(strings.TrimSpace(string(data)))
		if len(pids) != 2 || pids[0] != pids[1] {
			t.Fatalf("%s did not reuse resident process across monitor ticks: turn pids=%v", pair.name, pids)
		}
	}

	diagLogs, err := filepath.Glob(filepath.Join(runtimeHomeRoot, "*", "*", "runner-diagnostics.log"))
	if err != nil || len(diagLogs) == 0 {
		t.Fatalf("missing runner-diagnostics.log files: %v %v", diagLogs, err)
	}
	var combined strings.Builder
	for _, path := range diagLogs {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		combined.Write(data)
	}
	allLogs := combined.String()
	if strings.Contains(allLogs, "resident recycled") {
		t.Fatalf("unexpected resident recycle in diagnostics log:\n%s", allLogs)
	}
	if strings.Contains(allLogs, `"mismatch":"env"`) || strings.Contains(allLogs, `"mismatch":"config_args"`) {
		t.Fatalf("unexpected env/config_args mismatch in diagnostics log:\n%s", allLogs)
	}
	for _, reused := range []string{"codex resident reused", "claude resident reused", "pi resident reused"} {
		if !strings.Contains(allLogs, reused) {
			t.Fatalf("missing %q in diagnostics log:\n%s", reused, allLogs)
		}
	}
}

func TestDaemonPiDiscoveryPrecedence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell scripts")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(home, "runtime", "localmodels", "state")
	harness := localmodels.HarnessRoot(stateDir)
	userBin := filepath.Join(root, "user-bin")
	emptyBin := filepath.Join(root, "empty-bin")
	bundledBin := filepath.Join(root, "bundled-bin")
	explicitBin := filepath.Join(root, "explicit-bin")
	for _, dir := range []string{home, stateDir, userBin, emptyBin, bundledBin, explicitBin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	writeFakePi := func(path, version string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '%s'; exit 0; fi
if [ "$1" = "auth" ]; then echo '{"status":"ready"}'; exit 0; fi
while IFS= read -r line; do
  case "$line" in
    *linger-probe*) echo '{"type":"response","id":"linger-probe","command":"get_state","success":true,"data":{"isStreaming":false}}' ;;
    *linger-state*) echo '{"type":"response","id":"linger-state","command":"get_state","success":true,"data":{"model":null,"thinkingLevel":"off"}}' ;;
    *linger-models*) echo '{"type":"response","id":"linger-models","command":"get_available_models","success":true,"data":{"models":[]}}' ;;
  esac
done
`, version)
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	canonical := func(path string) string {
		t.Helper()
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatalf("EvalSymlinks(%q): %v", path, err)
		}
		return resolved
	}

	explicitPi := writeFakePi(filepath.Join(explicitBin, "pi"), "1.8.0")
	pathPi := writeFakePi(filepath.Join(userBin, "pi"), "1.6.0")
	bundledPi := writeFakePi(filepath.Join(bundledBin, "pi"), "1.5.2")
	harnessNewerPi := writeFakePi(filepath.Join(harness, "tools", "pi", "1.7.0", "pi"), "1.7.0")
	harnessEqualPi := writeFakePi(filepath.Join(harness, "tools", "pi", "1.5.2", "pi"), "1.5.2")
	harnessLegacyPi := writeFakePi(filepath.Join(harness, "tools", "pi", "1.2.0", "pi"), "1.2.0")
	bundledWrapperPi := writeFakePi(filepath.Join(home, "runtime", "bundled-pi", "bin", "pi"), "1.5.2")

	toolInstallation := &localtools.Installation{
		PiEntry:   bundledPi,
		PiVersion: "1.5.2",
	}

	discoverPi := func(configured map[string]string, searchPath string) provider.RuntimeDiagnostic {
		t.Helper()
		configuredPaths, managedPaths, bundledPaths := daemonDiscoveryPaths(configured, stateDir, toolInstallation)
		result, err := provider.Discover(t.Context(), provider.DiscoveryOptions{
			ConfiguredPaths:  configuredPaths,
			ManagedPaths:     managedPaths,
			BundledPaths:     bundledPaths,
			Runtimes:         []string{"pi"},
			SkipModelCatalog: true,
			Timeout:          5 * time.Second,
			Environment: map[string]string{
				"HOME":  home,
				"PATH":  searchPath,
				"SHELL": filepath.Join(root, "no-shell"),
			},
		})
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if len(result.Diagnostics) != 1 || result.Diagnostics[0].Type != "pi" {
			t.Fatalf("unexpected diagnostics: %+v", result.Diagnostics)
		}
		return result.Diagnostics[0]
	}

	// 1. Explicit SIMPLEX_PI_PATH (computer.RuntimePaths["pi"]) beats harness 1.7
	//    and bundled 1.5.2, and ignores user PATH 1.6.
	got := discoverPi(map[string]string{"pi": explicitPi}, userBin)
	if got.Version != "1.8.0" || got.ExecutablePath != canonical(explicitPi) {
		t.Fatalf("explicit pi precedence: got version=%q exe=%q, want 1.8.0 at %q", got.Version, got.ExecutablePath, canonical(explicitPi))
	}

	// 2. Strictly newer harness 1.7 beats bundled 1.5.2 even when user PATH has 1.6
	//    (user PATH Pi is never used by Linger).
	got = discoverPi(nil, userBin)
	if got.Version != "1.7.0" || got.ExecutablePath != canonical(harnessNewerPi) {
		t.Fatalf("harness 1.7 vs user PATH 1.6: got version=%q exe=%q, want 1.7.0 at %q", got.Version, got.ExecutablePath, canonical(harnessNewerPi))
	}
	_ = pathPi

	// 3. Strictly newer harness 1.7 beats bundled 1.5.2 when user PATH is empty.
	got = discoverPi(nil, emptyBin)
	if got.Version != "1.7.0" || got.ExecutablePath != canonical(harnessNewerPi) {
		t.Fatalf("harness 1.7 vs bundled 1.5.2: got version=%q exe=%q, want 1.7.0 at %q", got.Version, got.ExecutablePath, canonical(harnessNewerPi))
	}

	// 4. Legacy harness 1.2 and equal harness 1.5.2 lose to bundled 1.5.2 even
	//    when model-source.json names harness 1.2 or configured names the
	//    bundled-pi wrapper.
	if err := os.RemoveAll(filepath.Join(harness, "tools", "pi", "1.7.0")); err != nil {
		t.Fatal(err)
	}
	overlayDoc, err := json.Marshal(map[string]any{
		"schema":        "localmodels.model-source/v1",
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": harnessLegacyPi},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "model-source.json"), overlayDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	got = discoverPi(map[string]string{"pi": bundledWrapperPi}, emptyBin)
	if got.Version != "1.5.2" || got.ExecutablePath != canonical(bundledPi) {
		t.Fatalf("legacy/equal harness (%q, %q) vs bundled 1.5.2: got version=%q exe=%q, want 1.5.2 at %q",
			harnessLegacyPi, harnessEqualPi, got.Version, got.ExecutablePath, canonical(bundledPi))
	}

	// 5. A previously persisted app-bundled Pi path in model-source.json or
	//    configured resolves to bundled 1.5.2 and never falls back to user PATH 1.6.
	persistedBundledDoc, err := json.Marshal(map[string]any{
		"schema":        "localmodels.model-source/v1",
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": bundledPi},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "model-source.json"), persistedBundledDoc, 0o600); err != nil {
		t.Fatal(err)
	}
	got = discoverPi(map[string]string{"pi": bundledPi}, userBin)
	if got.Version != "1.5.2" || got.ExecutablePath != canonical(bundledPi) {
		t.Fatalf("persisted bundled pi with user PATH 1.6: got version=%q exe=%q, want 1.5.2 at %q",
			got.Version, got.ExecutablePath, canonical(bundledPi))
	}
}

func TestDaemonDiscoveryPathsStripsBundledPiEntry(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "runtime", "localmodels", "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bundledPi := filepath.Join(root, "resources", "cli", "computer-tools", "bin", "pi")
	if runtime.GOOS == "windows" {
		bundledPi += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(bundledPi), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundledPi, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	overlayDoc, err := json.Marshal(map[string]any{
		"schema":        "localmodels.model-source/v1",
		"mode":          "local",
		"runtime":       "pi",
		"runtime_paths": map[string]string{"pi": bundledPi},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "model-source.json"), overlayDoc, 0o600); err != nil {
		t.Fatal(err)
	}

	toolInstallation := &localtools.Installation{
		PiEntry:   bundledPi,
		PiVersion: "1.5.2",
	}
	configuredPaths, managedPaths, bundledPaths := daemonDiscoveryPaths(
		map[string]string{"pi": bundledPi},
		stateDir,
		toolInstallation,
	)
	if configuredPaths["pi"] != "" || managedPaths["pi"] != "" {
		t.Fatalf("bundled Pi leaked into configured/managed: configured=%+v managed=%+v", configuredPaths, managedPaths)
	}
	if bundledPaths["pi"] != bundledPi {
		t.Fatalf("bundledPaths[pi] = %q, want %q", bundledPaths["pi"], bundledPi)
	}
}

func TestStartupDiscoverySplit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		preferred    string
		enabled      []string
		wantInitial  []string
		wantBackfill []string
	}{
		{
			name:         "preferred pi with all runtimes enabled",
			preferred:    "pi",
			enabled:      nil,
			wantInitial:  []string{"pi"},
			wantBackfill: []string{"codex", "claude", "antigravity"},
		},
		{
			name:         "preferred pi with subset enabled",
			preferred:    "pi",
			enabled:      []string{"pi", "codex"},
			wantInitial:  []string{"pi"},
			wantBackfill: []string{"codex"},
		},
		{
			name:         "preferred pi as only enabled runtime",
			preferred:    "pi",
			enabled:      []string{"pi"},
			wantInitial:  []string{"pi"},
			wantBackfill: nil,
		},
		{
			name:         "no preferred runtime",
			preferred:    "",
			enabled:      nil,
			wantInitial:  nil,
			wantBackfill: nil,
		},
		{
			name:         "preferred outside enabled subset",
			preferred:    "claude",
			enabled:      []string{"pi"},
			wantInitial:  []string{"pi"},
			wantBackfill: nil,
		},
		{
			name:         "preferred outside multi-runtime enabled subset",
			preferred:    "claude",
			enabled:      []string{"pi", "codex"},
			wantInitial:  []string{"pi", "codex"},
			wantBackfill: nil,
		},
		{
			name:         "preferred codex with all runtimes enabled",
			preferred:    "codex",
			enabled:      nil,
			wantInitial:  []string{"codex"},
			wantBackfill: []string{"claude", "pi", "antigravity"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial, backfill := startupDiscoverySplit(tc.preferred, tc.enabled)
			if !reflect.DeepEqual(initial, tc.wantInitial) {
				t.Fatalf("initial = %v, want %v", initial, tc.wantInitial)
			}
			if !reflect.DeepEqual(backfill, tc.wantBackfill) {
				t.Fatalf("backfill = %v, want %v", backfill, tc.wantBackfill)
			}
		})
	}
}

func TestStartupPreferredRuntimeDiscoveryDoesNotWaitForSlowNonPreferredRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	binDir := filepath.Join(root, "bin")
	for _, dir := range []string{home, binDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	piPath := filepath.Join(binDir, "pi")
	piScript := `#!/bin/sh
if [ "$1" = "--version" ]; then echo '1.5.2'; exit 0; fi
if [ "$1" = "auth" ]; then echo '{"status":"ready"}'; exit 0; fi
while IFS= read -r line; do
  case "$line" in
    *linger-probe*) echo '{"type":"response","id":"linger-probe","command":"get_state","success":true,"data":{"isStreaming":false,"model":{"provider":"localmodels-byok","id":"fast"},"thinkingLevel":"off"}}' ;;
    *linger-models*) echo '{"type":"response","id":"linger-models","command":"get_available_models","success":true,"data":{"models":[{"provider":"localmodels-byok","id":"fast"}]}}' ;;
  esac
done
`
	if err := os.WriteFile(piPath, []byte(piScript), 0o700); err != nil {
		t.Fatal(err)
	}
	codexStarted := filepath.Join(root, "codex-started")
	releaseCodex := filepath.Join(root, "release-codex")
	codexPath := filepath.Join(binDir, "codex")
	codexScript := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo started > "$CODEX_STARTED"
  i=0
  while [ ! -f "$RELEASE_CODEX" ] && [ "$i" -lt 200 ]; do
    sleep 0.05
    i=$((i + 1))
  done
  echo 'codex-cli 0.171.0'
  exit 0
fi
read line
echo '{"jsonrpc":"2.0","id":1,"result":{"userAgent":"codex-test"}}'
if read initialized && read second; then
  case "$second" in
    *'"method":"model/list"'*)
      echo '{"id":2,"result":{"data":[{"id":"gpt-test","model":"gpt-test","displayName":"GPT Test","isDefault":true,"supportedReasoningEfforts":[]}]}}'
      exit 0 ;;
  esac
  echo '{"id":2,"result":{"account":{"type":"chatgpt"},"requiresOpenaiAuth":true}}'
fi
`
	if err := os.WriteFile(codexPath, []byte(codexScript), 0o700); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"HOME":                home,
		"PATH":                binDir + ":/usr/bin:/bin",
		"SHELL":               filepath.Join(root, "no-shell"),
		"CODEX_HOME":          filepath.Join(home, ".codex"),
		"PI_CODING_AGENT_DIR": filepath.Join(home, "managed-pi"),
		"CODEX_STARTED":       codexStarted,
		"RELEASE_CODEX":       releaseCodex,
	}
	fullOptions := provider.DiscoveryOptions{
		ConfiguredPaths:  map[string]string{"pi": piPath, "codex": codexPath},
		Runtimes:         []string{"pi", "codex"},
		PreferredRuntime: "pi",
		Timeout:          10 * time.Second,
		Environment:      env,
	}

	initialRuntimes, backfillRuntimes := startupDiscoverySplit("pi", []string{"pi", "codex"})
	initialOptions := fullOptions
	initialOptions.Runtimes = initialRuntimes

	terminalCache := provider.NewTerminalEnvironmentCache()
	rawDiscovered, err := terminalCache.Discover(t.Context(), initialOptions)
	if err != nil {
		t.Fatalf("Phase 1 Discover failed: %v", err)
	}
	if len(rawDiscovered.Diagnostics) != 1 || rawDiscovered.Diagnostics[0].Type != "pi" || rawDiscovered.Diagnostics[0].Status != "ready" || !rawDiscovered.Diagnostics[0].Preferred {
		t.Fatalf("Phase 1 diagnostics = %+v, want only preferred ready pi", rawDiscovered.Diagnostics)
	}
	if _, statErr := os.Stat(codexStarted); !os.IsNotExist(statErr) {
		t.Fatalf("slow non-preferred codex was invoked during Phase 1 discovery (stat err=%v)", statErr)
	}

	monitorCtx, cancelMonitor := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelMonitor()
	var published provider.DiscoveryResult
	monitorDone := make(chan error, 1)
	go func() {
		monitorDone <- provider.MonitorRuntimeDiagnostics(monitorCtx, provider.RuntimeMonitorOptions{
			Initial:               rawDiscovered,
			BackfillRuntimes:      backfillRuntimes,
			Discovery:             fullOptions,
			TerminalEnvironment:   terminalCache,
			RefreshInterval:       30 * time.Second,
			FullRefreshEveryTicks: 4,
			OnChanged: func(next provider.DiscoveryResult) error {
				published = next
				cancelMonitor()
				return nil
			},
		})
	}()

	waitDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, statErr := os.Stat(codexStarted); statErr == nil {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatal("Phase 2 backfill did not start probing codex asynchronously")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(releaseCodex, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := <-monitorDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("MonitorRuntimeDiagnostics exited with %v, want context.Canceled", err)
	}
	if len(published.Diagnostics) != 2 || published.Diagnostics[0].Type != "codex" || published.Diagnostics[0].Status != "ready" ||
		published.Diagnostics[1].Type != "pi" || published.Diagnostics[1].Status != "ready" || !published.Diagnostics[1].Preferred {
		t.Fatalf("Phase 2 published diagnostics = %+v, want [codex(ready), pi(ready,preferred)]", published.Diagnostics)
	}
	if _, ok := published.Installations["codex"]; !ok {
		t.Fatalf("Phase 2 installations missing codex: %+v", published.Installations)
	}
	if _, ok := published.Installations["pi"]; !ok {
		t.Fatalf("Phase 2 installations missing pi: %+v", published.Installations)
	}
}

func TestWithBundledPowerShellPath(t *testing.T) {
	pwshDir := filepath.Join(t.TempDir(), "runtime", "pwsh")
	pwshPath := filepath.Join(pwshDir, "pwsh.exe")

	env := map[string]string{"Path": `C:\Windows\System32;C:\Users\alice\bin`}
	updated := withBundledPowerShellPath(env, pwshPath, "windows")
	if got, want := updated["PATH"], `C:\Windows\System32;C:\Users\alice\bin;`+pwshDir; got != want {
		t.Fatalf("updated Windows PATH = %q, want %q", got, want)
	}
	if _, duplicate := updated["Path"]; duplicate {
		t.Fatalf("unexpected duplicate Path key: %+v", updated)
	}
	if env["Path"] != `C:\Windows\System32;C:\Users\alice\bin` || env["PATH"] != "" {
		t.Fatalf("caller environment map mutated: %+v", env)
	}

	existingEntry := strings.ToUpper(pwshDir) + `\`
	alreadyPresent := withBundledPowerShellPath(map[string]string{"PATH": `C:\Windows\System32;` + existingEntry}, pwshPath, "windows")
	if got, want := alreadyPresent["PATH"], `C:\Windows\System32;`+existingEntry; got != want {
		t.Fatalf("deduplicated Windows PATH = %q, want %q", got, want)
	}

	if got := withBundledPowerShellPath(env, pwshPath, "linux"); !reflect.DeepEqual(got, env) {
		t.Fatalf("non-Windows modified env: %+v", got)
	}
	if got := withBundledPowerShellPath(env, "", "windows"); !reflect.DeepEqual(got, env) {
		t.Fatalf("empty pwsh path modified env: %+v", got)
	}
}

func TestWithBundledGitBashPath(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "runtime", "git-bash", "bin")
	bashPath := filepath.Join(binDir, "bash.exe")

	env := map[string]string{"Path": `C:\Windows\System32;C:\Users\alice\bin`}
	updated := withBundledGitBashPath(env, bashPath, "windows")
	if got, want := updated["PATH"], `C:\Windows\System32;C:\Users\alice\bin;`+binDir; got != want {
		t.Fatalf("updated Windows PATH = %q, want %q", got, want)
	}
	if updated["MSYS_NO_PATHCONV"] != "1" || updated["MSYS2_ARG_CONV_EXCL"] != "*" {
		t.Fatalf("missing MSYS pathconv disable vars: %+v", updated)
	}
	if env["MSYS_NO_PATHCONV"] != "" {
		t.Fatalf("caller environment map mutated: %+v", env)
	}

	// Inherited lowercase variants are replaced case-insensitively on Windows.
	lowerEnv := map[string]string{
		"Path":                `C:\Windows\System32`,
		"msys_no_pathconv":    "0",
		"msys2_arg_conv_excl": "",
	}
	overridden := withBundledGitBashPath(lowerEnv, bashPath, "windows")
	if overridden["MSYS_NO_PATHCONV"] != "1" || overridden["MSYS2_ARG_CONV_EXCL"] != "*" {
		t.Fatalf("case-insensitive override failed: %+v", overridden)
	}
	if _, dup := overridden["msys_no_pathconv"]; dup {
		t.Fatalf("lowercase duplicate msys_no_pathconv survived: %+v", overridden)
	}
	if _, dup := overridden["msys2_arg_conv_excl"]; dup {
		t.Fatalf("lowercase duplicate msys2_arg_conv_excl survived: %+v", overridden)
	}

	if got := withBundledGitBashPath(env, bashPath, "linux"); !reflect.DeepEqual(got, env) {
		t.Fatalf("non-Windows modified env: %+v", got)
	}
	if got := withBundledGitBashPath(env, "", "windows"); !reflect.DeepEqual(got, env) {
		t.Fatalf("empty git-bash path modified env: %+v", got)
	}
}

func TestSyncManagedPiCompactionThresholdsUsesWithPiSettingsSync(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "localmodels", "state")
	agentDir := filepath.Join(stateDir, "gateway-home", ".pi", "agent")
	settingsPath := filepath.Join(agentDir, "settings.json")
	env := map[string]string{"PI_CODING_AGENT_DIR": agentDir}
	windows := map[string]int{"local-llama/qwen3.5": 16384}

	blockedCalls := 0
	syncManagedPiCompactionThresholds(env, windows, []string{stateDir}, func(fn func()) {
		blockedCalls++
	})
	if blockedCalls != 1 {
		t.Fatalf("blockedCalls = %d, want 1", blockedCalls)
	}
	if _, err := os.Stat(settingsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("settings.json created while sync gate dropped callback: err=%v", err)
	}

	syncManagedPiCompactionThresholds(env, windows, []string{stateDir}, func(fn func()) {
		fn()
	})
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read synced settings.json: %v", err)
	}
	var parsed struct {
		Compaction struct {
			ModelOverrides map[string]struct {
				ReserveTokens    int `json:"reserveTokens"`
				KeepRecentTokens int `json:"keepRecentTokens"`
			} `json:"modelOverrides"`
		} `json:"compaction"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode settings.json: %v", err)
	}
	got, ok := parsed.Compaction.ModelOverrides["local-llama/qwen3.5"]
	if !ok || got.ReserveTokens != 6144 || got.KeepRecentTokens != 2048 {
		t.Fatalf("override = (%+v, %v), want reserve=6144 keep=2048", got, ok)
	}
}
