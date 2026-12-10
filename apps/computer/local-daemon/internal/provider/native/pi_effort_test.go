package native

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

func TestNormalizeReasoningEffort(t *testing.T) {
	tests := []struct {
		name          string
		requested     string
		allowed       []string
		defaultEffort string
		want          string
	}{
		{
			name:          "spark medium clamps to declared high default",
			requested:     "medium",
			allowed:       []string{"low", "high"},
			defaultEffort: "high",
			want:          "high",
		},
		{
			name:          "spark medium clamps to declared low default on tie",
			requested:     "medium",
			allowed:       []string{"low", "high"},
			defaultEffort: "low",
			want:          "low",
		},
		{
			name:          "spark medium without default clamps downward to low",
			requested:     "medium",
			allowed:       []string{"low", "high"},
			defaultEffort: "",
			want:          "low",
		},
		{
			name:          "qwen4 medium without default clamps downward to low",
			requested:     "medium",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "",
			want:          "low",
		},
		{
			name:          "qwen4 medium with low default clamps downward to low",
			requested:     "medium",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "low",
		},
		{
			name:          "qwen4 preserves none",
			requested:     "none",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "none",
		},
		{
			name:          "qwen4 preserves low",
			requested:     "low",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "low",
		},
		{
			name:          "qwen4 preserves high",
			requested:     "high",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "high",
		},
		{
			name:          "qwen4 preserves xhigh",
			requested:     "xhigh",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "xhigh",
		},
		{
			name:          "qwen4 clamps minimal to nearest low",
			requested:     "minimal",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "low",
		},
		{
			name:          "qwen4 clamps max to nearest xhigh",
			requested:     "max",
			allowed:       []string{"none", "low", "high", "xhigh"},
			defaultEffort: "low",
			want:          "xhigh",
		},
		{
			name:          "binary none/high clamps low downward to none on tie",
			requested:     "low",
			allowed:       []string{"none", "high"},
			defaultEffort: "",
			want:          "none",
		},
		{
			name:          "spark preserves allowed low",
			requested:     "low",
			allowed:       []string{"low", "high"},
			defaultEffort: "high",
			want:          "low",
		},
		{
			name:          "spark preserves allowed high",
			requested:     "high",
			allowed:       []string{"low", "high"},
			defaultEffort: "low",
			want:          "high",
		},
		{
			name:          "spark clamps minimal to nearest low",
			requested:     "minimal",
			allowed:       []string{"low", "high"},
			defaultEffort: "high",
			want:          "low",
		},
		{
			name:          "spark clamps xhigh to nearest high",
			requested:     "xhigh",
			allowed:       []string{"low", "high"},
			defaultEffort: "low",
			want:          "high",
		},
		{
			name:          "none alias matches off in allowed",
			requested:     "none",
			allowed:       []string{"off", "low", "high"},
			defaultEffort: "high",
			want:          "off",
		},
		{
			name:          "off alias matches none in allowed",
			requested:     "off",
			allowed:       []string{"none", "low", "high"},
			defaultEffort: "high",
			want:          "none",
		},
		{
			name:          "single allowed option wins",
			requested:     "low",
			allowed:       []string{"high"},
			defaultEffort: "",
			want:          "high",
		},
		{
			name:          "empty allowed leaves requested unchanged",
			requested:     "medium",
			allowed:       nil,
			defaultEffort: "",
			want:          "medium",
		},
		{
			name:          "empty requested stays empty",
			requested:     "",
			allowed:       []string{"low", "high"},
			defaultEffort: "high",
			want:          "",
		},
		{
			name:          "unknown requested falls back to default",
			requested:     "custom",
			allowed:       []string{"low", "high"},
			defaultEffort: "high",
			want:          "high",
		},
		{
			name:          "case insensitive and trimmed matching",
			requested:     " Medium ",
			allowed:       []string{"none", "low", "high"},
			defaultEffort: " LOW ",
			want:          "low",
		},
		{
			name:          "case insensitive direct match",
			requested:     "HIGH",
			allowed:       []string{"none", "low", "high"},
			defaultEffort: "low",
			want:          "high",
		},
		{
			name:          "case insensitive off alias",
			requested:     " OFF ",
			allowed:       []string{"none", "low", "high"},
			defaultEffort: "high",
			want:          "none",
		},
		{
			name:          "none-only model clamps medium to none",
			requested:     "medium",
			allowed:       []string{"none"},
			defaultEffort: "",
			want:          "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeReasoningEffort(tc.requested, tc.allowed, tc.defaultEffort)
			if got != tc.want {
				t.Fatalf("NormalizeReasoningEffort(%q, %v, %q) = %q; want %q",
					tc.requested, tc.allowed, tc.defaultEffort, got, tc.want)
			}
		})
	}
}

func TestPiCatalogBifrostRealisticThinkingLevelMaps(t *testing.T) {
	// Realistic localmodels bifrost_models.py outputs omit "off" from
	// thinkingLevelMap so Pi keeps "off" -> "none" alongside mapped levels.
	state := piCatalogState{
		Model:         piCatalogModel{Provider: "localmodels", ID: "Spark-X2.6-4B-Q8_0"},
		ThinkingLevel: "medium",
	}
	list, err := piCatalogList(state, []json.RawMessage{
		json.RawMessage(`{
			"provider": "localmodels",
			"id": "Spark-X2.6-4B-Q8_0",
			"reasoning": true,
			"thinkingLevelMap": {"minimal": null, "low": "low", "medium": null, "high": "high"}
		}`),
		json.RawMessage(`{
			"provider": "localmodels",
			"id": "Spark-No-Off",
			"reasoning": true,
			"thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": null, "high": "high"}
		}`),
		json.RawMessage(`{
			"provider": "localmodels",
			"id": "None-Only-Model",
			"reasoning": true,
			"thinkingLevelMap": {"minimal": null, "low": null, "medium": null, "high": null}
		}`),
		json.RawMessage(`{
			"provider": "localmodels-lib-qwen4",
			"id": "Qwen4-35B-A3B",
			"reasoning": true,
			"thinkingLevelMap": {"off": "none", "minimal": null, "low": "low", "medium": null, "high": "high", "xhigh": "xhigh", "max": null}
		}`),
		json.RawMessage(`{
			"provider": "localmodels-lib-qwen4-no-off",
			"id": "Qwen4-35B-A3B-NoOff",
			"reasoning": true,
			"thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": null, "high": "high", "xhigh": "xhigh", "max": null}
		}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Models) != 5 {
		t.Fatalf("models = %+v", list.Models)
	}
	effortValues := func(m ModelOption) []string {
		if m.Effort == nil {
			return nil
		}
		values := make([]string, len(m.Effort.Options))
		for i, opt := range m.Effort.Options {
			values[i] = opt.Value
		}
		return values
	}
	if got := effortValues(list.Models[0]); !slices.Equal(got, []string{"none", "low", "high"}) {
		t.Fatalf("bifrost spark efforts = %v; want [none low high]", got)
	}
	if list.Models[0].Effort.Default != "low" {
		t.Fatalf("bifrost spark default = %q; want low", list.Models[0].Effort.Default)
	}
	if got := effortValues(list.Models[1]); !slices.Equal(got, []string{"low", "high"}) {
		t.Fatalf("no-off spark efforts = %v; want [low high]", got)
	}
	if got := effortValues(list.Models[2]); !slices.Equal(got, []string{"none"}) {
		t.Fatalf("none-only model efforts = %v; want [none]", got)
	}
	if got := effortValues(list.Models[3]); !slices.Equal(got, []string{"none", "low", "high", "xhigh"}) {
		t.Fatalf("qwen4 model efforts = %v; want [none low high xhigh]", got)
	}
	if got := effortValues(list.Models[4]); !slices.Equal(got, []string{"low", "high", "xhigh"}) {
		t.Fatalf("qwen4 no-off model efforts = %v; want [low high xhigh]", got)
	}
	// Verify piStateThinkingLevel clamps unsupported medium on Qwen4 downward to low
	// even if Pi itself reported high after its own upward clamp.
	qwen4State := piCatalogState{
		Model: piCatalogModel{
			Provider:  "localmodels-lib-qwen4",
			ID:        "Qwen4-35B-A3B",
			Reasoning: true,
			ThinkingLevelMap: map[string]json.RawMessage{
				"off":     json.RawMessage(`"none"`),
				"minimal": json.RawMessage(`null`),
				"low":     json.RawMessage(`"low"`),
				"medium":  json.RawMessage(`null`),
				"high":    json.RawMessage(`"high"`),
				"xhigh":   json.RawMessage(`"xhigh"`),
				"max":     json.RawMessage(`null`),
			},
		},
		ThinkingLevel: "high",
	}
	if clamped, needSet := piStateThinkingLevel(qwen4State, "medium"); !needSet || clamped != "low" {
		t.Fatalf("piStateThinkingLevel(qwen4, medium) = (%q, %v); want (low, true)", clamped, needSet)
	}
	for _, level := range []string{"off", "low", "high", "xhigh"} {
		s := qwen4State
		s.ThinkingLevel = level
		if clamped, needSet := piStateThinkingLevel(s, level); needSet {
			t.Fatalf("piStateThinkingLevel(qwen4, %s) = (%q, %v); want no change", level, clamped, needSet)
		}
	}
	// When thinkingLevelMap sets "off": null, piStateThinkingLevel clamps "off"
	// upward to "low" and keeps "medium" clamping downward to "low".
	qwen4NoOffState := piCatalogState{
		Model: piCatalogModel{
			Provider:  "localmodels-lib-qwen4-no-off",
			ID:        "Qwen4-35B-A3B-NoOff",
			Reasoning: true,
			ThinkingLevelMap: map[string]json.RawMessage{
				"off":     json.RawMessage(`null`),
				"minimal": json.RawMessage(`null`),
				"low":     json.RawMessage(`"low"`),
				"medium":  json.RawMessage(`null`),
				"high":    json.RawMessage(`"high"`),
				"xhigh":   json.RawMessage(`"xhigh"`),
				"max":     json.RawMessage(`null`),
			},
		},
		ThinkingLevel: "off",
	}
	if clamped, needSet := piStateThinkingLevel(qwen4NoOffState, "off"); !needSet || clamped != "low" {
		t.Fatalf("piStateThinkingLevel(qwen4-no-off, off) = (%q, %v); want (low, true)", clamped, needSet)
	}
	if clamped, needSet := piStateThinkingLevel(qwen4NoOffState, "medium"); !needSet || clamped != "low" {
		t.Fatalf("piStateThinkingLevel(qwen4-no-off, medium) = (%q, %v); want (low, true)", clamped, needSet)
	}
}

func TestPiRuntimeClampsRegularTurnViaGetState(t *testing.T) {
	t.Run("clamps empty spec effort via set_thinking_level on fresh startup", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		h := piNewHarness(t, "clamp-state", map[string]string{piFakeLogEnv: commandsFile})
		_, outcome := piCollect(t, h.start(t.Context(), "hello", RunSpec{Effort: ""}))
		if outcome.Status != statusCompleted || outcome.Output != "effort:low" {
			t.Fatalf("outcome = %+v; want completed with effort:low", outcome)
		}
		commands, _ := os.ReadFile(commandsFile)
		if !strings.Contains(string(commands), "set_thinking_level:low\n") {
			t.Fatalf("commands = %q; want set_thinking_level:low", commands)
		}
	})

	t.Run("clamps unsupported medium effort via set_thinking_level", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		h := piNewHarness(t, "clamp-state", map[string]string{piFakeLogEnv: commandsFile})
		_, outcome := piCollect(t, h.start(t.Context(), "hello", RunSpec{Effort: "medium"}))
		if outcome.Status != statusCompleted || outcome.Output != "effort:low" {
			t.Fatalf("outcome = %+v; want completed with effort:low", outcome)
		}
		commands, _ := os.ReadFile(commandsFile)
		if !strings.Contains(string(commands), "set_thinking_level:low\n") {
			t.Fatalf("commands = %q; want set_thinking_level:low", commands)
		}
	})

	t.Run("skips set_thinking_level on happy path when requested effort is supported", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		h := piNewHarness(t, "clamp-state", map[string]string{piFakeLogEnv: commandsFile})
		_, outcome := piCollect(t, h.start(t.Context(), "hello", RunSpec{Effort: "low"}))
		if outcome.Status != statusCompleted || outcome.Output != "effort:low" {
			t.Fatalf("outcome = %+v; want completed with effort:low", outcome)
		}
		commands, _ := os.ReadFile(commandsFile)
		if strings.Contains(string(commands), "set_thinking_level") {
			t.Fatalf("unexpected set_thinking_level RPC on happy path: %q", commands)
		}
	})
}

func TestInvokePiModelClampsViaRPCState(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("clamps unsupported medium via set_thinking_level", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		outcome, model, err := InvokePiModel(t.Context(), Profile{
			Program: program,
			Env: map[string]string{
				piFakeEnv:    "invoke-clamp",
				piFakeLogEnv: commandsFile,
			},
		}, t.TempDir(), t.TempDir(), "", "", "hello", "medium")
		if err != nil || outcome.Status != statusCompleted || model != "localmodels/Spark-X2.6-4B-Q8_0" {
			t.Fatalf("InvokePiModel = %+v, %q, %v", outcome, model, err)
		}
		if !strings.Contains(outcome.Output, `"effort":"low"`) {
			t.Fatalf("output = %q; want clamped low effort", outcome.Output)
		}
		commands, _ := os.ReadFile(commandsFile)
		if !strings.Contains(string(commands), "set_thinking_level:low\n") {
			t.Fatalf("commands = %q; want set_thinking_level:low before prompt", commands)
		}
	})

	t.Run("skips set_thinking_level when requested effort is already allowed", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		outcome, model, err := InvokePiModel(t.Context(), Profile{
			Program: program,
			Env: map[string]string{
				piFakeEnv:    "invoke-clamp",
				piFakeLogEnv: commandsFile,
			},
		}, t.TempDir(), t.TempDir(), "", "", "hello", "low")
		if err != nil || outcome.Status != statusCompleted || model != "localmodels/Spark-X2.6-4B-Q8_0" {
			t.Fatalf("InvokePiModel = %+v, %q, %v", outcome, model, err)
		}
		if !strings.Contains(outcome.Output, `"effort":"low"`) {
			t.Fatalf("output = %q; want low effort", outcome.Output)
		}
		commands, _ := os.ReadFile(commandsFile)
		if strings.Contains(string(commands), "set_thinking_level") {
			t.Fatalf("unexpected set_thinking_level RPC when effort already allowed: %q", commands)
		}
	})

	t.Run("keeps none as off when supported", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		argvFile := filepath.Join(t.TempDir(), "argv")
		outcome, model, err := InvokePiModel(t.Context(), Profile{
			Program: program,
			Env: map[string]string{
				piFakeEnv:     "invoke-clamp",
				piFakeLogEnv:  commandsFile,
				piFakeArgvEnv: argvFile,
			},
		}, t.TempDir(), t.TempDir(), "", "", "hello", "none")
		if err != nil || outcome.Status != statusCompleted || model != "localmodels/Spark-X2.6-4B-Q8_0" {
			t.Fatalf("InvokePiModel = %+v, %q, %v", outcome, model, err)
		}
		if !strings.Contains(outcome.Output, `"effort":"off"`) {
			t.Fatalf("output = %q; want off effort", outcome.Output)
		}
		argv, _ := os.ReadFile(argvFile)
		if !strings.Contains(string(argv), "--thinking\noff") {
			t.Fatalf("argv = %q; want --thinking off", argv)
		}
		commands, _ := os.ReadFile(commandsFile)
		if strings.Contains(string(commands), "set_thinking_level") {
			t.Fatalf("unexpected set_thinking_level RPC when off is supported: %q", commands)
		}
	})

	t.Run("clamps none to low via set_thinking_level when off is disabled", func(t *testing.T) {
		commandsFile := filepath.Join(t.TempDir(), "commands")
		outcome, model, err := InvokePiModel(t.Context(), Profile{
			Program: program,
			Env: map[string]string{
				piFakeEnv:             "invoke-clamp",
				piFakeLogEnv:          commandsFile,
				"PI_FAKE_DISABLE_OFF": "1",
			},
		}, t.TempDir(), t.TempDir(), "", "", "hello", "none")
		if err != nil || outcome.Status != statusCompleted || model != "localmodels/Spark-X2.6-4B-Q8_0" {
			t.Fatalf("InvokePiModel = %+v, %q, %v", outcome, model, err)
		}
		if !strings.Contains(outcome.Output, `"effort":"low"`) {
			t.Fatalf("output = %q; want clamped low effort", outcome.Output)
		}
		commands, _ := os.ReadFile(commandsFile)
		if !strings.Contains(string(commands), "set_thinking_level:low\n") {
			t.Fatalf("commands = %q; want set_thinking_level:low before prompt", commands)
		}
	})
}

func TestInvokePiModelExitConfirmationAndTempLease(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("deferred stop clears unconfirmed flag and releases temp lease", func(t *testing.T) {
		var checks atomic.Int32
		check := func(*exec.Cmd, time.Duration) bool {
			// piTurn.finish invokes stopTree (two piTreeGone calls); let that
			// first stop report unconfirmed, then confirm on InvokePiModel's
			// deferred retry.
			return checks.Add(1) > 2
		}
		previous := piTreeCheck.Swap(&check)
		t.Cleanup(func() { piTreeCheck.Store(previous) })

		var released atomic.Int32
		scratchDir := t.TempDir()
		outcome, _, err := InvokePiModel(t.Context(), Profile{
			Program: program,
			Env:     map[string]string{piFakeEnv: "invoke-clamp"},
			RetainProcessTemp: func() (func() error, error) {
				return func() error {
					released.Add(1)
					return nil
				}, nil
			},
		}, t.TempDir(), scratchDir, "", "", "hello", "low")
		if err != nil {
			t.Fatalf("InvokePiModel err = %v", err)
		}
		if outcome.Status != statusCompleted || !outcome.ExitConfirmed || outcome.ExitUnconfirmed {
			t.Fatalf("outcome = %+v, want confirmed exit with ExitUnconfirmed=false", outcome)
		}
		if released.Load() != 1 {
			t.Fatalf("released = %d, want 1", released.Load())
		}
		if _, _, held := residentEntryOf(piResidents, scratchDir); held {
			t.Fatalf("piResidents still holds %q after confirmed deferred stop", scratchDir)
		}
	})

	t.Run("unconfirmed exit retains OperationTemp across GC and prune until stopped", func(t *testing.T) {
		var allowConfirm atomic.Bool
		check := func(*exec.Cmd, time.Duration) bool {
			return allowConfirm.Load()
		}
		previous := piTreeCheck.Swap(&check)
		t.Cleanup(func() {
			allowConfirm.Store(true)
			_, _ = StopAllParkedResidents()
			piTreeCheck.Store(previous)
		})

		tempBase := t.TempDir()
		outcome, opPath := func() (Outcome, string) {
			opTemp, err := localworkspace.PrepareOperationTemp(tempBase)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = opTemp.Close() }()
			scratchDir := filepath.Join(opTemp.Path, "tmp")
			if err := os.Mkdir(scratchDir, 0o700); err != nil {
				t.Fatal(err)
			}
			out, _, err := InvokePiModel(t.Context(), Profile{
				Program:           program,
				Env:               map[string]string{piFakeEnv: "invoke-clamp"},
				RetainProcessTemp: opTemp.Retain,
			}, t.TempDir(), scratchDir, "", "", "hello", "low")
			if err != nil {
				t.Fatalf("InvokePiModel err = %v", err)
			}
			return out, opTemp.Path
		}()

		if !outcome.ExitUnconfirmed || outcome.ExitConfirmed {
			t.Fatalf("outcome = %+v, want ExitUnconfirmed=true", outcome)
		}
		runtime.GC()
		if removed, _ := localworkspace.PruneTaskTempDirs(tempBase, nil); removed != 0 {
			t.Fatalf("PruneTaskTempDirs removed %d retained dirs", removed)
		}
		if _, err := os.Stat(opPath); err != nil {
			t.Fatalf("retained OperationTemp %s was removed prematurely: %v", opPath, err)
		}

		allowConfirm.Store(true)
		if _, err := StopAllParkedResidents(); err != nil {
			t.Fatalf("StopAllParkedResidents: %v", err)
		}
		if _, err := os.Stat(opPath); !os.IsNotExist(err) {
			t.Fatalf("OperationTemp %s still exists after confirmed stop: %v", opPath, err)
		}
	})
}

func TestInvokePiModelWithExtensionInjectsManagedNodePath(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	toolsRoot := t.TempDir()
	mcpExt := filepath.Join(toolsRoot, "tools", "pi-mcp.mjs")
	wantNodeModules := filepath.Join(toolsRoot, "node_modules")
	scratch := t.TempDir()
	extFile, err := WritePiStructuredOutputExtension(scratch, json.RawMessage(`{"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}
	argvFile := filepath.Join(t.TempDir(), "argv.txt")
	outcome, _, err := InvokePiModelWithExtension(t.Context(), Profile{
		Program:             program,
		ManagedMCPExtension: mcpExt,
		Env: map[string]string{
			piFakeEnv:     "invoke-clamp",
			piFakeArgvEnv: argvFile,
		},
	}, t.TempDir(), scratch, "", extFile, "", "hello", "low")
	if err != nil || outcome.Status != statusCompleted {
		t.Fatalf("InvokePiModelWithExtension = %+v, err=%v", outcome, err)
	}
	nodePathRaw, err := os.ReadFile(argvFile + ".node_path")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nodePathRaw), wantNodeModules) {
		t.Fatalf("NODE_PATH = %q, want entry containing %q", string(nodePathRaw), wantNodeModules)
	}
}

func TestPiCatalogByokDefaultsToNoneEvenWhenNotDefaultModel(t *testing.T) {
	state := piCatalogState{
		Model:         piCatalogModel{Provider: "localmodels-lib-other", ID: "Other-Model"},
		ThinkingLevel: "low",
	}
	list, err := piCatalogList(state, []json.RawMessage{
		json.RawMessage(`{
			"provider": "localmodels-lib-other",
			"id": "Other-Model",
			"reasoning": true,
			"thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": null, "high": "high"}
		}`),
		json.RawMessage(`{
			"provider": "localmodels-byok",
			"id": "Qwen4-35B-A3B",
			"reasoning": true,
			"thinkingLevelMap": {"off": "none", "minimal": null, "low": "low", "medium": null, "high": "high", "xhigh": "xhigh", "max": null}
		}`),
		json.RawMessage(`{
			"provider": "localmodels-byok-nooff",
			"id": "NoOff",
			"reasoning": true,
			"thinkingLevelMap": {"off": null, "minimal": null, "low": "low", "medium": null, "high": "high"}
		}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ModelOption{}
	for _, m := range list.Models {
		byID[m.ID] = m
	}
	byokQwen := byID["localmodels-byok/Qwen4-35B-A3B"]
	if byokQwen.Default {
		t.Fatal("expected localmodels-byok/Qwen4-35B-A3B not to be default model")
	}
	if byokQwen.Effort == nil || byokQwen.Effort.Default != "none" {
		t.Fatalf("non-default BYOK Effort = %+v, want Default=\"none\"", byokQwen.Effort)
	}
	noOff := byID["localmodels-byok-nooff/NoOff"]
	if noOff.Effort == nil || noOff.Effort.Default != "" {
		t.Fatalf("BYOK with off:null Effort = %+v, want empty Default", noOff.Effort)
	}
}
