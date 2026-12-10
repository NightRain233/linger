package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PiAuthCheckStatus classifies `pi auth check --json` output for both the
// runtime probe (which reports Runtime readiness to TeamHub) and the pre-launch
// pre-flight (which decides whether a Run may start). Keeping one classifier
// means the two never disagree about the same Pi answer.
type PiAuthCheckStatus int

const (
	// PiAuthReady is Pi's definitive "credentials exist" verdict.
	PiAuthReady PiAuthCheckStatus = iota
	// PiAuthCredentialsMissing is Pi's definitive "this provider has no
	// credentials" verdict (`not_ready` for reasons other than
	// `provider_not_found`). The user must configure a key or log in.
	PiAuthCredentialsMissing
	// PiAuthInvalid is Pi's `invalid` verdict (exit 2), such as
	// `reason: "invalid_state"` when OAuth refresh fails or an unknown-model
	// error under `--no-refresh`. The runtime probe (without `--no-refresh`)
	// treats it as authentication_required, whereas the `--no-refresh`
	// pre-flight treats it as advisory so the Run can surface the real error.
	PiAuthInvalid
	// PiAuthInconclusive covers everything that says nothing about the
	// user's credentials: the provider is unknown (`provider_not_found`),
	// the output did not parse, or the command failed in a way that is not
	// a verdict.
	PiAuthInconclusive
)

// PiAuthCheckVerdict is the parsed `pi auth check --json` result.
type PiAuthCheckVerdict struct {
	Status PiAuthCheckStatus
	Reason string
}

// ClassifyPiAuthCheck turns raw `pi auth check` stdout plus its exit error into
// a verdict. exitErr is the command's exit error, or nil. Pi exits 0 for ready,
// 1 for not_ready and 2 for invalid; the payload is authoritative when it
// parses, and the exit code only breaks a tie for `ready`.
func ClassifyPiAuthCheck(stdout string, exitErr error) PiAuthCheckVerdict {
	var payload struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &payload) != nil {
		return PiAuthCheckVerdict{Status: PiAuthInconclusive}
	}
	switch payload.Status {
	case "ready":
		if exitErr == nil {
			return PiAuthCheckVerdict{Status: PiAuthReady}
		}
	case "not_ready":
		if payload.Reason == "provider_not_found" {
			// Pi does not know this provider, so nothing can be said about
			// credentials. Let the Run surface the real model error itself.
			return PiAuthCheckVerdict{Status: PiAuthInconclusive, Reason: payload.Reason}
		}
		// credentials_not_configured / credential_not_available / invalid_state
		// are all "this provider has no usable credential" from Pi's view.
		return PiAuthCheckVerdict{Status: PiAuthCredentialsMissing, Reason: payload.Reason}
	case "invalid":
		// In Pi 1.5.2, `invalid` (exit 2) reports OAuth refresh failure
		// (`invalid_state`) or an invalid/unknown model state under
		// `--no-refresh`. Keep it distinct from `not_ready` and `inconclusive`
		// so the probe and pre-flight can each apply their own policy.
		return PiAuthCheckVerdict{Status: PiAuthInvalid, Reason: payload.Reason}
	}
	return PiAuthCheckVerdict{Status: PiAuthInconclusive, Reason: payload.Reason}
}

// checkModelAuthentication asks Pi whether this Run's selected model has
// credentials. The runtime-level probe can only validate its catalog default,
// while an explicit model can select another provider. A probe that cannot
// produce a definitive missing-credential answer is advisory only.
func (p *piRuntime) checkModelAuthentication(ctx context.Context, plan piLaunchPlan) error {
	model := plan.spec.Model
	if model == "" || model == piDefaultModel {
		return nil
	}
	if !IsManagedPiModel(model) {
		return fmt.Errorf("%w: Pi only runs Linger-managed local models and BYOK providers (%q); configure a local model or BYOK in Settings > Models", ErrPiModelAuthenticationRequired, model)
	}
	if plan.spec.DefaultModel != "" && model == plan.spec.DefaultModel {
		return nil
	}
	if piManagedModelConfiguredInProfile(piAgentDirFromEnv(childEnvironment(p.profile.Env)), model) {
		return nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, piAuthCheckTimeout)
	defer cancel()
	// --no-refresh keeps the Run pre-flight offline so Pi can still refresh
	// expired OAuth tokens on launch instead of blocking healthy users.
	command := ownedCommand(
		checkCtx,
		profileInvocation(plan.program, nil, p.profile.Env),
		"auth", "check", "--model", model, "--json", "--no-refresh",
	)
	command.Dir = plan.spec.Dir
	// The helper output is the credential verdict; discard stderr so a
	// provider's diagnostic text cannot leak credentials into Daemon logs.
	command.Stderr = io.Discard
	stdout, runErr := runOutput(checkCtx, command)
	if ctx.Err() != nil {
		// The caller cancelled the Operation. That is not an inconclusive
		// credential verdict, so it must not be swallowed as advisory.
		return ctx.Err()
	}
	if runErr != nil && checkCtx.Err() != nil {
		// The probe's own budget ran out while the caller is still live. It
		// made no definitive claim about the credentials, even if it emitted
		// partial output before it stopped.
		p.profile.Logger.Warn("pi.auth_check_unavailable", "model", model, "error", runErr)
		return nil
	}
	verdict := ClassifyPiAuthCheck(string(stdout), runErr)
	switch verdict.Status {
	case PiAuthReady:
		return nil
	case PiAuthCredentialsMissing:
		return fmt.Errorf("%w: Pi model %q has no credentials on this Computer: configure a local model or BYOK provider in Settings > Models", ErrPiModelAuthenticationRequired, model)
	}
	p.profile.Logger.Warn("pi.auth_check_unavailable", "model", model, "status", verdict.Status, "reason", verdict.Reason, "error", runErr)
	return nil
}

// piManagedModelConfiguredInProfile reports whether model (<provider>/<id>) is
// already configured with a non-empty baseUrl and apiKey inside the Daemon's
// managed Pi models.json, allowing pre-flight to skip spawning `pi auth check`.
func piManagedModelConfiguredInProfile(agentDir, model string) bool {
	agentDir = strings.TrimSpace(agentDir)
	if agentDir == "" {
		return false
	}
	providerID, modelID, ok := strings.Cut(strings.TrimSpace(model), "/")
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if !ok || providerID == "" || modelID == "" || !IsManagedPiProvider(providerID) {
		return false
	}
	file, err := os.Open(filepath.Join(agentDir, "models.json"))
	if err != nil {
		return false
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, piModelsConfigReadBudget+1))
	if err != nil || len(raw) > piModelsConfigReadBudget {
		return false
	}
	var doc struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			APIKey  string `json:"apiKey"`
			Models  []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	entry, exists := doc.Providers[providerID]
	if !exists || strings.TrimSpace(entry.BaseURL) == "" || !isValidPiConfigLiteral(entry.APIKey) {
		return false
	}
	for _, m := range entry.Models {
		if strings.TrimSpace(m.ID) == modelID {
			return true
		}
	}
	return false
}

// isValidPiConfigLiteral reports whether raw is a non-empty literal Pi config
// value rather than a shell command ("!cmd") or environment variable reference
// ("$ENV_VAR") that must be resolved by `pi auth check`.
func isValidPiConfigLiteral(raw string) bool {
	if raw == "" || strings.HasPrefix(raw, "!") {
		return false
	}
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '$' {
			out.WriteByte(raw[i])
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		switch {
		case raw[i+1] == '$':
			out.WriteByte('$')
			i++
		case raw[i+1] == '!' && i == 0:
			out.WriteByte('!')
			i++
		default:
			return false
		}
	}
	return strings.TrimSpace(out.String()) != ""
}
