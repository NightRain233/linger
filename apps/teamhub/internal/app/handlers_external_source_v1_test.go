package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/externalsource"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/mobilegateway"
)

type stubGoogleTokenSource struct {
	configured bool
	callbackFn func(ctx context.Context, state, code, oauthError string) (googleauth.CallbackResult, error)
}

func (s *stubGoogleTokenSource) Configured() bool     { return s.configured }
func (s *stubGoogleTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (s *stubGoogleTokenSource) OwnsUpstream(context.Context, string) (bool, error) {
	return false, nil
}
func (s *stubGoogleTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{}, nil
}
func (s *stubGoogleTokenSource) CompleteCallback(ctx context.Context, state, code, oauthError string) (googleauth.CallbackResult, error) {
	if s.callbackFn != nil {
		return s.callbackFn(ctx, state, code, oauthError)
	}
	return googleauth.CallbackResult{}, nil
}
func (s *stubGoogleTokenSource) AccessToken(context.Context, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (s *stubGoogleTokenSource) ForceRefresh(context.Context, string, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (s *stubGoogleTokenSource) InspectUpstream(context.Context, string) (googleauth.UpstreamState, error) {
	return googleauth.UpstreamStateFailed, nil
}
func (s *stubGoogleTokenSource) Revoke(context.Context, string) error { return nil }

func TestExternalConnectionAuthContextOmitsLoopbackCallbackForPhone(t *testing.T) {
	got := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		got <- body
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"connected_account_id":"ca_1","redirect_url":"https://connect.example/link","expires_at":"2026-08-05T12:00:00Z"}`))
	}))
	defer server.Close()

	client, err := composio.New(composio.Config{
		BaseURL:        server.URL,
		APIKey:         "restricted-key",
		EnvironmentKey: "test",
		CallbackURL:    composio.OAuthCallbackURL("http://localhost:3100"),
		HTTPClient:     server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	phoneCtx, err := externalConnectionAuthContext(mobilegateway.WithPhoneSession(context.Background(), []byte("digest")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateConnectionLink(phoneCtx, "gmail-auth", "account_1"); err != nil {
		t.Fatal(err)
	}
	if body := <-got; body["callback_url"] != nil {
		t.Fatalf("phone callback_url = %v, want omitted", body["callback_url"])
	}

	webCtx, err := externalConnectionAuthContext(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateConnectionLink(webCtx, "gmail-auth", "account_1"); err != nil {
		t.Fatal(err)
	}
	if body := <-got; body["callback_url"] != "http://localhost:3100/oauth/composio-complete" {
		t.Fatalf("web callback_url = %v, want http://localhost:3100/oauth/composio-complete", body["callback_url"])
	}
}

func TestCompleteGoogleOAuthCallbackOutcomes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newTestRouter := func(tokens *stubGoogleTokenSource) *gin.Engine {
		sources := externalsource.New(nil, nil)
		if tokens != nil {
			cal := googlecalendar.New(googlecalendar.Config{Tokens: tokens})
			sources.ConfigureGoogle(tokens, cal, "https://workspace.example.com")
		}
		a := &App{
			cfg:             config.Config{PublicWebURL: "https://workspace.example.com"},
			externalSources: sources,
		}
		return newPublicContractTestEngine(a)
	}

	assertSecurityHeaders := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("Referrer-Policy = %q, want no-referrer", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
	}

	t.Run("success redirects with connected_account_id", func(t *testing.T) {
		var gotState, gotCode, gotErr string
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(_ context.Context, state, code, oauthError string) (googleauth.CallbackResult, error) {
				gotState, gotCode, gotErr = state, code, oauthError
				return googleauth.CallbackResult{
					AccountID:           "acc_1",
					UpstreamID:          "google_upstream_1",
					PostAuthRedirectURL: "https://workspace.example.com/oauth/composio-complete",
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&code=cd_1", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if gotState != "st_1" || gotCode != "cd_1" || gotErr != "" {
			t.Fatalf("callback args = (%q, %q, %q)", gotState, gotCode, gotErr)
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		wantLoc := "https://workspace.example.com/oauth/composio-complete?connected_account_id=google_upstream_1"
		if got := rec.Header().Get("Location"); got != wantLoc {
			t.Fatalf("Location = %q, want %q", got, wantLoc)
		}
	})

	t.Run("success desktop loopback callback redirects with connected_account_id", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:           "acc_1",
					UpstreamID:          "google_upstream_desktop",
					PostAuthRedirectURL: "http://127.0.0.1:41234/oauth/connector/0123456789abcdef0123456789abcdef0123456789abcdef",
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_desk&code=cd_desk", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		wantLoc := "http://127.0.0.1:41234/oauth/connector/0123456789abcdef0123456789abcdef0123456789abcdef?connected_account_id=google_upstream_desktop"
		if got := rec.Header().Get("Location"); got != wantLoc {
			t.Fatalf("Location = %q, want %q", got, wantLoc)
		}
	})

	t.Run("untrusted external redirect URL falls back to safe static HTML", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:           "acc_1",
					UpstreamID:          "google_upstream_evil",
					PostAuthRedirectURL: "https://evil.example/phish",
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_evil&code=cd_evil", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "" {
			t.Fatalf("Location = %q, want empty", got)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
			t.Fatalf("CSP = %q, want default-src 'none'", got)
		}
		if !strings.Contains(rec.Body.String(), "Return to Linger") {
			t.Fatalf("body = %q, want static completion copy", rec.Body.String())
		}
	})

	t.Run("paired phone renders static completion page", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:           "acc_1",
					UpstreamID:          "google_upstream_phone",
					PostAuthRedirectURL: "",
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_phone&code=cd_phone", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
			t.Fatalf("CSP = %q, want default-src 'none'", got)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("Content-Type = %q, want text/html", rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Body.String(), "Return to Linger") {
			t.Fatalf("body = %q, want completion copy", rec.Body.String())
		}
	})

	t.Run("unconfigured returns 503 static page", func(t *testing.T) {
		router := newTestRouter(nil)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&code=cd_1", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
			t.Fatalf("CSP = %q", got)
		}
	})

	t.Run("replayed state returns 409", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{}, googleauth.ErrStateConsumed
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=replayed&code=cd_1", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "already been used") {
			t.Fatalf("body = %q", rec.Body.String())
		}
	})

	for name, stateErr := range map[string]error{
		"invalid state": googleauth.ErrStateInvalid,
		"expired state": googleauth.ErrStateExpired,
	} {
		t.Run(name+" returns 400", func(t *testing.T) {
			router := newTestRouter(&stubGoogleTokenSource{
				configured: true,
				callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
					return googleauth.CallbackResult{}, stateErr
				},
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=bad", nil)
			router.ServeHTTP(rec, req)

			assertSecurityHeaders(t, rec)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "invalid or has expired") {
				t.Fatalf("body = %q", rec.Body.String())
			}
		})
	}

	t.Run("access denied with redirect returns 302", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:           "acc_1",
					UpstreamID:          "google_upstream_denied",
					PostAuthRedirectURL: "http://127.0.0.1:41234/oauth/connector/0123456789abcdef0123456789abcdef0123456789abcdef",
					AccessDenied:        true,
					ErrorCode:           "access_denied",
				}, googleauth.ErrAccessDenied
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&error=access_denied", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		wantLoc := "http://127.0.0.1:41234/oauth/connector/0123456789abcdef0123456789abcdef0123456789abcdef?connected_account_id=google_upstream_denied"
		if got := rec.Header().Get("Location"); got != wantLoc {
			t.Fatalf("Location = %q, want %q", got, wantLoc)
		}
	})

	t.Run("access denied without redirect returns 200 static page", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:    "acc_1",
					UpstreamID:   "google_upstream_denied",
					AccessDenied: true,
					ErrorCode:    "access_denied",
				}, googleauth.ErrAccessDenied
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&error=access_denied", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Authorization was canceled") {
			t.Fatalf("body = %q", rec.Body.String())
		}
	})

	t.Run("insufficient scopes returns 400", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:  "acc_1",
					UpstreamID: "google_upstream_1",
					ErrorCode:  "insufficient_scopes",
				}, googleauth.ErrInsufficientScopes
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&code=cd_1", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("upstream token exchange error returns 502 without leaking upstream text", func(t *testing.T) {
		router := newTestRouter(&stubGoogleTokenSource{
			configured: true,
			callbackFn: func(context.Context, string, string, string) (googleauth.CallbackResult, error) {
				return googleauth.CallbackResult{
					AccountID:  "acc_1",
					UpstreamID: "google_upstream_1",
					ErrorCode:  "token_exchange_failed",
				}, &googleauth.APIError{Operation: "exchange", StatusCode: http.StatusInternalServerError, Message: "raw-upstream-secret-detail"}
			},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v0/oauth/google/callback?state=st_1&code=cd_1", nil)
		router.ServeHTTP(rec, req)

		assertSecurityHeaders(t, rec)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "raw-upstream-secret-detail") {
			t.Fatalf("body leaked upstream detail: %q", rec.Body.String())
		}
	})
}
