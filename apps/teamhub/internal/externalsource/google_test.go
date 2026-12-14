package externalsource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
)

type fakeGoogleTokenSource struct {
	configured     bool
	ownedUpstreams map[string]bool
	states         map[string]googleauth.UpstreamState
	inspectErr     error
	accessToken    string
	accessTokenErr error
	revokeErr      error
	revoked        []string
	callbackResult googleauth.CallbackResult
	callbackErr    error
}

func (f *fakeGoogleTokenSource) Configured() bool     { return f.configured }
func (f *fakeGoogleTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (f *fakeGoogleTokenSource) OwnsUpstream(_ context.Context, upstreamID string) (bool, error) {
	return f.ownedUpstreams[upstreamID], nil
}
func (f *fakeGoogleTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{
		AuthURL:   "https://accounts.google.com/o/oauth2/v2/auth?state=test",
		ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
	}, nil
}
func (f *fakeGoogleTokenSource) CompleteCallback(context.Context, string, string, string) (googleauth.CallbackResult, error) {
	return f.callbackResult, f.callbackErr
}
func (f *fakeGoogleTokenSource) AccessToken(context.Context, string) (string, error) {
	if f.accessTokenErr != nil {
		return "", f.accessTokenErr
	}
	if f.accessToken != "" {
		return f.accessToken, nil
	}
	return "google-access-token", nil
}
func (f *fakeGoogleTokenSource) ForceRefresh(context.Context, string, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (f *fakeGoogleTokenSource) InspectUpstream(_ context.Context, upstreamID string) (googleauth.UpstreamState, error) {
	if f.inspectErr != nil {
		return 0, f.inspectErr
	}
	if state, ok := f.states[upstreamID]; ok {
		return state, nil
	}
	return googleauth.UpstreamStateActive, nil
}
func (f *fakeGoogleTokenSource) Revoke(_ context.Context, upstreamID string) error {
	f.revoked = append(f.revoked, upstreamID)
	return f.revokeErr
}

func TestGoogleCalendarCatalogAvailableWithoutComposio(t *testing.T) {
	tokens := &fakeGoogleTokenSource{configured: true}
	calClient := googlecalendar.New(googlecalendar.Config{Tokens: tokens})

	service := New(nil, nil)
	service.ConfigureGoogle(tokens, calClient, "https://linger.example")

	if !service.GoogleConfigured() || !service.GoogleAppConfigured(GoogleCalendarAppKey) {
		t.Fatal("expected native Google Calendar to be configured")
	}
	if !service.NativeAppConfigured(GoogleCalendarAppKey) || service.NativeAppConfigured("gmail") {
		t.Fatal("NativeAppConfigured did not match configured native apps")
	}
	if !service.ConnectionProvidersConfigured() || service.ProviderConfigured() {
		t.Fatal("native Google alone must configure ConnectionProvidersConfigured without ProviderConfigured")
	}

	app, ok := service.catalogApp(GoogleCalendarAppKey)
	if !ok {
		t.Fatal("missing google_calendar in catalog")
	}
	if app.Availability != AppAvailabilityAvailable {
		t.Fatalf("availability = %q, want %q", app.Availability, AppAvailabilityAvailable)
	}
	if !app.SupportsReauthorization {
		t.Fatal("google_calendar should support reauthorization")
	}
	if wantLogo := composioLogoBase + googleCalendarToolkit; app.LogoURL != wantLogo {
		t.Fatalf("logo = %q, want %q", app.LogoURL, wantLogo)
	}
	for _, capName := range []string{"connect", "personal_wiki_import", "agent_tools", "proactive_reminders"} {
		if !slices.Contains(app.Capabilities, capName) {
			t.Errorf("google_calendar missing capability %q: %+v", capName, app.Capabilities)
		}
	}
	if !service.SupportsAgentTools(GoogleCalendarAppKey) {
		t.Fatal("google_calendar should support agent tools")
	}

	gmail, ok := service.catalogApp("gmail")
	if !ok || gmail.Availability != AppAvailabilityUnavailable || len(gmail.Capabilities) != 0 {
		t.Fatalf("gmail without Composio = %+v, want unavailable", gmail)
	}
	if service.SupportsAgentTools("gmail") {
		t.Fatal("gmail must not support agent tools without Composio")
	}
}

func TestGoogleCalendarDegradesSafelyWithoutEncryptionKey(t *testing.T) {
	byo := googleauth.NewBYOSource(googleauth.BYOConfig{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		PublicWebURL: "https://linger.example",
		Box:          nil,
	})
	if byo.Configured() {
		t.Fatal("BYOSource must report Configured() == false when Box is nil")
	}
	calClient := googlecalendar.New(googlecalendar.Config{Tokens: byo})

	service := New(nil, nil)
	service.ConfigureGoogle(byo, calClient, "https://linger.example")

	if service.GoogleConfigured() || service.ConnectionProvidersConfigured() {
		t.Fatal("service must keep native Google disabled when Box is nil")
	}
	app, _ := service.catalogApp(GoogleCalendarAppKey)
	if app.Availability != AppAvailabilityUnavailable || len(app.Capabilities) != 0 || app.SupportsReauthorization {
		t.Fatalf("google_calendar without Box = %+v, want unavailable", app)
	}
}

func TestDualTrackConnectionAdapterRoutingAndLifecycle(t *testing.T) {
	googleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/users/me/calendarList/primary" {
			_, _ = w.Write([]byte(`{"id":"alice@example.test","summary":"Alice Calendar","timeZone":"UTC","primary":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer googleServer.Close()

	tokens := &fakeGoogleTokenSource{
		configured:     true,
		ownedUpstreams: map[string]bool{"google_upstream_1": true},
		states: map[string]googleauth.UpstreamState{
			"google_upstream_pending": googleauth.UpstreamStatePending,
			"google_upstream_failed":  googleauth.UpstreamStateFailed,
			"google_upstream_expired": googleauth.UpstreamStateExpired,
			"google_upstream_revoked": googleauth.UpstreamStateRevoked,
			"google_upstream_1":       googleauth.UpstreamStateActive,
		},
	}
	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     tokens,
		BaseURL:    googleServer.URL,
		HTTPClient: googleServer.Client(),
	})

	service := New(nil, &composio.Client{})
	service.managed = configuredManagedCatalog(t)
	service.ConfigureGoogle(tokens, calClient, "https://linger.example")

	nativeAdapter, err := service.connectionAdapterForUpstream(context.Background(), GoogleCalendarAppKey, "google_upstream_1")
	if err != nil {
		t.Fatalf("native adapter error: %v", err)
	}
	if _, ok := nativeAdapter.(googleConnection); !ok {
		t.Fatalf("native upstream adapter = %T, want googleConnection", nativeAdapter)
	}

	legacyAdapter, err := service.connectionAdapterForUpstream(context.Background(), GoogleCalendarAppKey, "ca_legacy_composio")
	if err != nil {
		t.Fatalf("legacy adapter error: %v", err)
	}
	if _, ok := legacyAdapter.(composioConnection); !ok {
		t.Fatalf("legacy upstream adapter = %T, want composioConnection", legacyAdapter)
	}

	// Verify googleConnection.Status mappings.
	for upstreamID, want := range map[string]composio.ConnectionStatusReport{
		"google_upstream_pending": {Status: composio.ConnectionPending, Reason: composio.ConnectionStatusReasonPending},
		"google_upstream_failed":  {Status: composio.ConnectionFailed, Reason: composio.ConnectionStatusReasonFailed},
		"google_upstream_expired": {Status: composio.ConnectionExpired, Reason: composio.ConnectionStatusReasonExpired},
		"google_upstream_revoked": {Status: composio.ConnectionExpired, Reason: composio.ConnectionStatusReasonRevoked},
		"google_upstream_1":       {Status: composio.ConnectionActive, Reason: composio.ConnectionStatusReasonActive},
	} {
		got, err := nativeAdapter.Status(context.Background(), upstreamID)
		if err != nil || got != want {
			t.Errorf("Status(%q) = (%+v, %v), want (%+v, nil)", upstreamID, got, err, want)
		}
	}

	// Active upstream whose token refresh fails with auth error reports expired.
	tokens.accessTokenErr = googleauth.ErrAuthFailed
	report, err := nativeAdapter.Status(context.Background(), "google_upstream_1")
	if err != nil || report.Status != composio.ConnectionExpired || report.Reason != composio.ConnectionStatusReasonExpired {
		t.Fatalf("active with auth failure = (%+v, %v), want expired", report, err)
	}

	// Active upstream with transient rate limit propagates retryable error.
	tokens.accessTokenErr = &googleauth.RateLimitError{Operation: "refresh token", RetryAfter: 90 * time.Second}
	if _, err := nativeAdapter.Status(context.Background(), "google_upstream_1"); err == nil {
		t.Fatal("expected rate limit error to propagate from Status")
	}
	tokens.accessTokenErr = nil

	// Identify active native upstream.
	identity, err := nativeAdapter.Identify(context.Background(), "google_upstream_1", composio.ConnectionActive)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if identity.Label != "Alice Calendar" || identity.PrincipalKey != "google_calendar:alice@example.test" {
		t.Fatalf("unexpected identity: %+v", identity)
	}

	// Revoke delegates to TokenSource.
	if err := nativeAdapter.Revoke(context.Background(), "google_upstream_1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if !slices.Equal(tokens.revoked, []string{"google_upstream_1"}) {
		t.Fatalf("revoked = %v, want [google_upstream_1]", tokens.revoked)
	}
}

func TestGoogleErrorPoliciesAndSnooze(t *testing.T) {
	rateErr := &googleauth.RateLimitError{Operation: "list events", RetryAfter: 2 * time.Minute}
	authErr := &googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusBadRequest, OAuthError: "invalid_grant", Err: googleauth.ErrAuthFailed}

	if code, retry, fail := connectionStatusFailurePolicy(rateErr, false); code != "provider_rate_limited" || retry != 2*time.Minute || fail {
		t.Fatalf("status rate limit policy = (%q, %s, %v)", code, retry, fail)
	}
	if code, _, fail := connectionStatusFailurePolicy(authErr, false); code != "provider_auth_failed" || !fail {
		t.Fatalf("status auth policy = (%q, %v)", code, fail)
	}
	if code, _, fail := connectionStatusFailurePolicy(googleauth.ErrUpstreamGone, false); code != "provider_auth_failed" || !fail {
		t.Fatalf("status upstream gone policy = (%q, %v)", code, fail)
	}
	if code, _, fail := connectionStatusFailurePolicy(googleauth.ErrUpstreamGone, true); code != "provider_status_unavailable" || fail {
		t.Fatalf("status firstAttempt upstream gone policy = (%q, %v)", code, fail)
	}
	if !upstreamGone(googleauth.ErrUpstreamGone) {
		t.Fatal("upstreamGone must recognize googleauth.ErrUpstreamGone")
	}

	if code, retry, fail := connectionIdentityFailurePolicy(GoogleCalendarAppKey, rateErr); code != "provider_rate_limited" || retry != 2*time.Minute || fail {
		t.Fatalf("identity rate limit policy = (%q, %s, %v)", code, retry, fail)
	}
	if code, _, fail := connectionIdentityFailurePolicy(GoogleCalendarAppKey, authErr); code != "provider_auth_failed" || !fail {
		t.Fatalf("identity auth policy = (%q, %v)", code, fail)
	}

	if got := connectionCheckErrorClass(rateErr); got != "http_429" {
		t.Fatalf("rate limit class = %q, want http_429", got)
	}
	if got := connectionCheckErrorClass(authErr); got != "http_400" {
		t.Fatalf("APIError class = %q, want http_400", got)
	}
	if got := connectionCheckErrorClass(googleauth.ErrNotConfigured); got != "provider_not_configured" {
		t.Fatalf("ErrNotConfigured class = %q", got)
	}
	if got := connectionCheckErrorClass(googleauth.ErrResponseTooLarge); got != "response_too_large" {
		t.Fatalf("ErrResponseTooLarge class = %q", got)
	}
	if got := connectionCheckErrorClass(googleauth.ErrUpstreamGone); got != "upstream_gone" {
		t.Fatalf("ErrUpstreamGone class = %q", got)
	}
	if got := connectionCheckErrorClass(googleauth.ErrAuthFailed); got != "google_auth_failed" {
		t.Fatalf("ErrAuthFailed class = %q", got)
	}

	if code, terminal := importRetryPolicy(authErr); code != "provider_auth_failed" || !terminal {
		t.Fatalf("import auth policy = (%q, %v)", code, terminal)
	}
	if code, terminal := importRetryPolicy(rateErr); code != "provider_rate_limited" || terminal {
		t.Fatalf("import rate limit policy = (%q, %v)", code, terminal)
	}

	wrapped := connectionCheckResult(rateErr, &connectionCheckFailure{
		connectionID: "conn_1", phase: "identity_refresh", code: "provider_rate_limited",
		retryDelay: time.Minute, cause: rateErr,
	})
	var snooze *rivertype.JobSnoozeError
	if !errors.As(connectionReconcileWorkResult(wrapped), &snooze) || snooze.Duration != 2*time.Minute {
		t.Fatalf("reconcile snooze = %+v, want 2m", snooze)
	}
}

func TestListGoogleCalendarChangesDualTrackRouting(t *testing.T) {
	var nativeHits atomic.Int32
	nativeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeHits.Add(1)
		_, _ = w.Write([]byte(`{"items":[{"id":"native_evt_1","status":"confirmed","summary":"Native Event","updated":"2026-08-01T12:00:00Z","start":{"dateTime":"2026-08-01T15:00:00Z"}}]}`))
	}))
	defer nativeServer.Close()

	var composioHits atomic.Int32
	composioServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		composioHits.Add(1)
		_, _ = w.Write([]byte(`{"status":200,"data":{"items":[{"id":"composio_evt_1","status":"confirmed","summary":"Composio Event","updated":"2026-08-01T12:00:00Z","start":{"dateTime":"2026-08-01T16:00:00Z"}}]}}`))
	}))
	defer composioServer.Close()

	composioClient, err := composio.New(composio.Config{
		BaseURL:        composioServer.URL,
		APIKey:         "test-key",
		EnvironmentKey: "test",
		HTTPClient:     composioServer.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	composioClient.SetConnectionAuthority(func(context.Context, string) (composio.ConnectionBinding, error) {
		return composio.ConnectionBinding{UserID: "linger:test:account:acc_1", ToolkitSlug: "googlecalendar", AuthConfigID: "ac_1"}, nil
	})

	tokens := &fakeGoogleTokenSource{
		configured:     true,
		ownedUpstreams: map[string]bool{"google_upstream_1": true},
	}
	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     tokens,
		BaseURL:    nativeServer.URL,
		HTTPClient: nativeServer.Client(),
	})

	service := New(nil, composioClient)
	service.managed = &managedCatalog{client: composioClient}
	service.ConfigureGoogle(tokens, calClient, "https://linger.example")

	nativeChanges, _, err := service.ListGoogleCalendarChanges(context.Background(), "google_upstream_1", "primary", time.Time{}, "")
	if err != nil {
		t.Fatalf("native ListGoogleCalendarChanges: %v", err)
	}
	if len(nativeChanges) != 1 || nativeChanges[0].ID != "native_evt_1" {
		t.Fatalf("unexpected native changes: %+v", nativeChanges)
	}

	legacyChanges, _, err := service.ListGoogleCalendarChanges(context.Background(), "ca_legacy_1", "primary", time.Time{}, "")
	if err != nil {
		t.Fatalf("legacy ListGoogleCalendarChanges: %v", err)
	}
	if len(legacyChanges) != 1 || legacyChanges[0].ID != "composio_evt_1" {
		t.Fatalf("unexpected legacy changes: %+v", legacyChanges)
	}

	if nativeHits.Load() != 1 || composioHits.Load() != 1 {
		t.Fatalf("hits native=%d composio=%d, want 1 and 1", nativeHits.Load(), composioHits.Load())
	}
}
