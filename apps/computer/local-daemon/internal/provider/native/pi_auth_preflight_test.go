package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPiModelAuthPreflightBlocksMissingCredentials(t *testing.T) {
	t.Run("not_ready", func(t *testing.T) {
		commands := t.TempDir() + "/auth-check"
		h := piNewHarness(t, "finish", map[string]string{
			piFakeAuthEnv:   commands,
			piFakeStatusEnv: "not_ready",
		})

		run, authErr := h.runtime.Start(t.Context(), "go", RunSpec{Model: "localmodels-byok/fixture", Dir: h.dir})
		if !errors.Is(authErr, ErrPiModelAuthenticationRequired) {
			t.Fatalf("start error = %v, want ErrPiModelAuthenticationRequired", authErr)
		}
		if run != nil {
			t.Fatal("blocked start returned a run")
		}
		argv, err := os.ReadFile(commands)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.TrimSpace(string(argv)), "auth\ncheck\n--model\nlocalmodels-byok/fixture\n--json\n--no-refresh"; got != want {
			t.Fatalf("auth argv = %q, want %q", got, want)
		}
		if !strings.Contains(fmt.Sprint(authErr), "Settings > Models") {
			t.Fatalf("error %v omits the recovery hint", authErr)
		}
	})

	t.Run("rejects_unmanaged_provider_without_running_pi", func(t *testing.T) {
		commands := t.TempDir() + "/auth-check"
		h := piNewHarness(t, "finish", map[string]string{
			piFakeAuthEnv:   commands,
			piFakeStatusEnv: "ready",
		})

		run, authErr := h.runtime.Start(t.Context(), "go", RunSpec{Model: "anthropic/claude-sonnet-4-5", Dir: h.dir})
		if !errors.Is(authErr, ErrPiModelAuthenticationRequired) {
			t.Fatalf("start error = %v, want ErrPiModelAuthenticationRequired", authErr)
		}
		if run != nil {
			t.Fatal("blocked unmanaged model returned a run")
		}
		if _, err := os.Stat(commands); !os.IsNotExist(err) {
			t.Fatalf("unmanaged model unexpectedly ran pi auth check: %v", err)
		}
	})
}

func TestPiModelAuthPreflightReadyStarts(t *testing.T) {
	commands := t.TempDir() + "/auth-check"
	h := piNewHarness(t, "finish", map[string]string{
		piFakeAuthEnv:              commands,
		piFakeStatusEnv:            "ready",
		"PI_AUTH_PREFLIGHT_MARKER": "child",
	})

	run := h.start(t.Context(), "go", RunSpec{Model: "localmodels-byok/deepseek-chat"})
	events, outcome := piCollect(t, run)
	if outcome.Status != statusCompleted || outcome.Output != "done" {
		t.Fatalf("outcome = %+v", outcome)
	}
	argv, err := os.ReadFile(commands)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(argv); !strings.Contains(got, "localmodels-byok/deepseek-chat") {
		t.Fatalf("auth argv = %q, want the selected model", got)
	}
	marker, err := os.ReadFile(commands + ".child_env")
	if err != nil {
		t.Fatal(err)
	}
	if string(marker) != "child" {
		t.Fatalf("auth child marker = %q, want the profile environment", marker)
	}
	var text Event
	for _, candidate := range events {
		if candidate.Kind == EventText {
			text = candidate
			break
		}
	}
	if text.Body != "done" {
		t.Fatalf("text events = %+v", events)
	}
}

func TestPiModelAuthPreflightSkipsDefaultAndEmptyModels(t *testing.T) {
	commands := t.TempDir() + "/auth-check"
	h := piNewHarness(t, "finish", map[string]string{
		piFakeAuthEnv:   commands,
		piFakeStatusEnv: "not-json",
	})

	for _, spec := range []RunSpec{
		{Model: piDefaultModel},
		{Model: ""},
		{Model: "localmodels-byok/default", DefaultModel: "localmodels-byok/default"},
	} {
		if _, outcome := piCollect(t, h.start(t.Context(), "go", spec)); outcome.Status != statusCompleted {
			t.Fatalf("spec %+v outcome = %+v", spec, outcome)
		}
	}
	if _, err := os.Stat(commands); !os.IsNotExist(err) {
		t.Fatalf("default or empty model ran an auth check: %v", err)
	}

	// A different explicit model still runs the pre-flight even when DefaultModel is set.
	if _, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{
		Model:        "localmodels-lib-qwen/fixture",
		DefaultModel: "localmodels-byok/default",
	})); outcome.Status != statusCompleted {
		t.Fatalf("explicit model outcome = %+v", outcome)
	}
	argv, err := os.ReadFile(commands)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(argv), "check"); got != 1 {
		t.Fatalf("auth checks = %d, want 1\nargv:\n%s", got, argv)
	}
}

// An inconclusive check never blocks: `invalid` is Pi's own bad-state verdict
// (exit 2), a non-JSON answer is a probe failure, and `provider_not_found`
// means Pi cannot resolve the provider so the Run must surface the real error.
func TestPiModelAuthPreflightInconclusiveStillStarts(t *testing.T) {
	for _, status := range []string{"invalid", "not-json", "provider_not_found"} {
		t.Run(status, func(t *testing.T) {
			h := piNewHarness(t, "finish", map[string]string{
				piFakeStatusEnv: status,
			})

			run := h.start(t.Context(), "go", RunSpec{Model: "localmodels-byok/fixture"})
			if _, outcome := piCollect(t, run); outcome.Status != statusCompleted {
				t.Fatalf("outcome = %+v", outcome)
			}
		})
	}
}

// A caller that cancels the Operation must get the cancellation back, never
// an advisory pass that would launch Pi on a dead Operation.
func TestPiModelAuthPreflightCallerCancelStops(t *testing.T) {
	h := piNewHarness(t, "sleep", nil)
	ctx, cancel := context.WithCancel(t.Context())
	// Cancel while the probe is still hanging, before its own budget expires.
	time.AfterFunc(20*time.Millisecond, cancel)

	run, err := h.runtime.Start(ctx, "go", RunSpec{Model: "localmodels-byok/fixture", Dir: h.dir})
	if !errors.Is(err, context.Canceled) || run != nil {
		t.Fatalf("start = %+v, %v, want context.Canceled and no run", run, err)
	}
}

// The probe's own budget expiring is advisory: the caller is still live, so
// the Run must start and complete normally.
func TestPiModelAuthPreflightTimeoutStillStarts(t *testing.T) {
	previous := piAuthCheckTimeout
	piAuthCheckTimeout = 50 * time.Millisecond
	t.Cleanup(func() { piAuthCheckTimeout = previous })

	h := piNewHarness(t, "finish", map[string]string{"PI_FAKE_AUTH_HANG": "1"})
	run, err := h.runtime.Start(t.Context(), "go", RunSpec{Model: "localmodels-byok/fixture", Dir: h.dir})
	if err != nil || run == nil {
		t.Fatalf("start = %+v, %v, want a run after an inconclusive auth check", run, err)
	}
	if errors.Is(err, ErrPiModelAuthenticationRequired) {
		t.Fatal("inconclusive auth check blocked the run")
	}
	if _, outcome := piCollect(t, run); outcome.Status != statusCompleted {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// A Run that adopts a warm resident must not pay for an auth check: the
// process passed the check when it was launched, and the fake reports every
// auth invocation to the commands file, so one write means one check.
func TestPiModelAuthPreflightSkippedOnResidentAdopt(t *testing.T) {
	commands := t.TempDir() + "/auth-check"
	h := piNewResidentHome(t, map[string]string{
		piFakeAuthEnv:   commands,
		piFakeStatusEnv: "ready",
	})
	h.createParked("adopt-session", RunSpec{Model: "localmodels-byok/fixture"})

	if _, outcome := h.turn("again", RunSpec{Model: "localmodels-byok/fixture", ResumeID: "adopt-session"}); outcome.Status != statusCompleted {
		t.Fatalf("adopt turn = %+v", outcome)
	}
	argv, err := os.ReadFile(commands)
	if err != nil {
		t.Fatal(err)
	}
	// Exactly one check: the create turn's. The adopt turn must skip it.
	if got := strings.Count(string(argv), "check"); got != 1 {
		t.Fatalf("auth checks = %d, want 1 (create only; adopt must skip)\nargv:\n%s", got, argv)
	}
}

func TestPiModelAuthPreflightPrestartBlocksMissingCredentials(t *testing.T) {
	commands := t.TempDir() + "/auth-check"
	h := piNewResidentHome(t, map[string]string{
		piFakeAuthEnv:   commands,
		piFakeStatusEnv: "not_ready",
	})

	run, err := h.runtime().Start(t.Context(), "", RunSpec{
		Dir:             h.dir,
		PrepareOnly:     true,
		AssignSessionID: "prestart-blocked",
		Model:           "localmodels-byok/fixture",
	})
	if !errors.Is(err, ErrPiModelAuthenticationRequired) {
		t.Fatalf("prestart error = %v, want ErrPiModelAuthenticationRequired", err)
	}
	if run != nil {
		t.Fatal("blocked prestart returned a run")
	}
	if holdsPrestart() {
		t.Fatal("blocked prestart left a parked resident")
	}
}

func TestPiModelAuthPreflightPrestartAndAdoptChecksOnce(t *testing.T) {
	commands := t.TempDir() + "/auth-check"
	h := piNewResidentHome(t, map[string]string{
		piFakeAuthEnv:   commands,
		piFakeStatusEnv: "ready",
	})

	pre := h.prestart(RunSpec{
		AssignSessionID: "prestart-auth-once",
		Model:           "localmodels-byok/fixture",
	})
	if pre.Status != statusCompleted || !pre.Parked {
		t.Fatalf("prestart = %+v, want completed & parked", pre)
	}
	if _, outcome := h.turn("go", RunSpec{
		AssignSessionID: "prestart-auth-once",
		Model:           "localmodels-byok/fixture",
	}); outcome.Status != statusCompleted {
		t.Fatalf("adopt turn = %+v", outcome)
	}
	argv, err := os.ReadFile(commands)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(argv), "check"); got != 1 {
		t.Fatalf("auth checks = %d, want 1 (prestart only; adopt must skip)\nargv:\n%s", got, argv)
	}
}

// The pre-flight and the runtime probe share one classifier, so the same Pi
// answer can never make the Runtime show "needs login" while Runs start, or
// the reverse.
func TestPiAuthCheckClassifierAgreesWithProbe(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		exit   error
		want   PiAuthCheckStatus
	}{
		{"ready", `{"status":"ready"}`, nil, PiAuthReady},
		{"ready with nonzero exit", `{"status":"ready"}`, errors.New("exit 1"), PiAuthInconclusive},
		{"not_ready", `{"status":"not_ready"}`, errors.New("exit 1"), PiAuthCredentialsMissing},
		{"credentials_not_configured", `{"status":"not_ready","reason":"credentials_not_configured"}`, errors.New("exit 1"), PiAuthCredentialsMissing},
		{"provider_not_found is inconclusive", `{"status":"not_ready","reason":"provider_not_found"}`, errors.New("exit 1"), PiAuthInconclusive},
		{"invalid", `{"status":"invalid"}`, errors.New("exit 2"), PiAuthInvalid},
		{"invalid_state", `{"status":"invalid","reason":"invalid_state"}`, errors.New("exit 2"), PiAuthInvalid},
		{"unparseable", `not json`, errors.New("exit 7"), PiAuthInconclusive},
		{"empty", ``, nil, PiAuthInconclusive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyPiAuthCheck(tc.stdout, tc.exit).Status; got != tc.want {
				t.Fatalf("ClassifyPiAuthCheck(%q, %v) = %v, want %v", tc.stdout, tc.exit, got, tc.want)
			}
		})
	}
}

func TestPiDefaultModelRunAndPrestartRejectAmbientProvider(t *testing.T) {
	for _, providerName := range []string{"anthropic", ""} {
		label := providerName
		if label == "" {
			label = "empty"
		}
		t.Run("run_"+label, func(t *testing.T) {
			h := piNewHarness(t, "finish", map[string]string{
				"PI_FAKE_STATE_PROVIDER": providerName,
			})
			run, err := h.runtime.Start(t.Context(), "go", RunSpec{Model: piDefaultModel, Dir: h.dir})
			if err != nil {
				if !errors.Is(err, ErrPiModelAuthenticationRequired) {
					t.Fatalf("start err = %v, want ErrPiModelAuthenticationRequired", err)
				}
				return
			}
			_, outcome := piCollect(t, run)
			if outcome.Status != statusFailed || outcome.FailureCode != "authentication_required" {
				t.Fatalf("outcome = %+v, want failed/authentication_required", outcome)
			}
		})
		t.Run("prestart_"+label, func(t *testing.T) {
			h := piNewResidentHome(t, map[string]string{
				"PI_FAKE_STATE_PROVIDER": providerName,
			})
			run, err := h.runtime().Start(t.Context(), "", RunSpec{
				Dir:             h.dir,
				PrepareOnly:     true,
				AssignSessionID: "prestart-ambient-" + label,
				Model:           piDefaultModel,
			})
			if !errors.Is(err, ErrPiModelAuthenticationRequired) {
				t.Fatalf("prestart err = %v, want ErrPiModelAuthenticationRequired", err)
			}
			if run != nil {
				t.Fatal("blocked prestart returned a run")
			}
		})
	}
}

func TestPiModelAuthPreflightSkipsManagedModelsConfiguredInProfile(t *testing.T) {
	agentDir := t.TempDir()
	modelsJSON := `{
		"providers": {
			"localmodels-byok": {
				"baseUrl": "http://127.0.0.1:8000/v1",
				"api": "openai-completions",
				"apiKey": "sk-managed",
				"models": [{"id": "Qwen4-35B-A3B"}]
			},
			"localmodels-lib-qwen": {
				"baseUrl": "http://127.0.0.1:18100/v1",
				"api": "openai-completions",
				"apiKey": "localmodels-direct",
				"models": [{"id": "Qwen4"}]
			}
		}
	}`
	if err := os.WriteFile(agentDir+"/models.json", []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	commands := t.TempDir() + "/auth-check"
	h := piNewHarness(t, "finish", map[string]string{
		"PI_CODING_AGENT_DIR": agentDir,
		piFakeAuthEnv:         commands,
		piFakeStatusEnv:       "not_ready",
	})
	for _, model := range []string{"localmodels-byok/Qwen4-35B-A3B", "localmodels-lib-qwen/Qwen4"} {
		if _, outcome := piCollect(t, h.start(t.Context(), "go", RunSpec{Model: model})); outcome.Status != statusCompleted {
			t.Fatalf("model %s outcome = %+v, want completed", model, outcome)
		}
	}
	if _, err := os.Stat(commands); !os.IsNotExist(err) {
		t.Fatalf("managed models configured in models.json unexpectedly ran pi auth check: %v", err)
	}

	// Dynamic $ENV_VAR or !cmd API keys in models.json MUST still run pi auth check.
	for _, tc := range []struct {
		name   string
		apiKey string
	}{
		{name: "env_var", apiKey: "$OPENAI_API_KEY"},
		{name: "shell_cmd", apiKey: "!op read op://vault/key"},
		{name: "embedded_env_var", apiKey: "sk-$TOKEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dynDir := t.TempDir()
			dynJSON := fmt.Sprintf(`{
				"providers": {
					"localmodels-byok": {
						"baseUrl": "http://127.0.0.1:8000/v1",
						"api": "openai-completions",
						"apiKey": %q,
						"models": [{"id": "Qwen4-35B-A3B"}]
					}
				}
			}`, tc.apiKey)
			if err := os.WriteFile(dynDir+"/models.json", []byte(dynJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			dynCommands := t.TempDir() + "/auth-check"
			dh := piNewHarness(t, "finish", map[string]string{
				"PI_CODING_AGENT_DIR": dynDir,
				piFakeAuthEnv:         dynCommands,
				piFakeStatusEnv:       "not_ready",
			})
			_, authErr := dh.runtime.Start(t.Context(), "go", RunSpec{Model: "localmodels-byok/Qwen4-35B-A3B", Dir: dh.dir})
			if !errors.Is(authErr, ErrPiModelAuthenticationRequired) {
				t.Fatalf("apiKey=%q start err = %v, want ErrPiModelAuthenticationRequired via pi auth check", tc.apiKey, authErr)
			}
			if _, err := os.Stat(dynCommands); err != nil {
				t.Fatalf("apiKey=%q failed to run pi auth check: %v", tc.apiKey, err)
			}
		})
	}
}
