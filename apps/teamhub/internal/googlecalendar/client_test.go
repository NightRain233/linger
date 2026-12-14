package googlecalendar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
)

type fakeTokenSource struct {
	configured     bool
	accessTokenFn  func(ctx context.Context, upstreamID string) (string, error)
	forceRefreshFn func(ctx context.Context, upstreamID, failedToken string) (string, error)
}

func (f *fakeTokenSource) Configured() bool     { return f.configured }
func (f *fakeTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (f *fakeTokenSource) OwnsUpstream(context.Context, string) (bool, error) {
	return true, nil
}
func (f *fakeTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{}, nil
}
func (f *fakeTokenSource) CompleteCallback(context.Context, string, string, string) (googleauth.CallbackResult, error) {
	return googleauth.CallbackResult{}, nil
}
func (f *fakeTokenSource) AccessToken(ctx context.Context, upstreamID string) (string, error) {
	if f.accessTokenFn != nil {
		return f.accessTokenFn(ctx, upstreamID)
	}
	return "token-1", nil
}
func (f *fakeTokenSource) ForceRefresh(ctx context.Context, upstreamID, failedToken string) (string, error) {
	if f.forceRefreshFn != nil {
		return f.forceRefreshFn(ctx, upstreamID, failedToken)
	}
	return "", googleauth.ErrAuthFailed
}
func (f *fakeTokenSource) InspectUpstream(context.Context, string) (googleauth.UpstreamState, error) {
	return googleauth.UpstreamStateActive, nil
}
func (f *fakeTokenSource) Revoke(context.Context, string) error {
	return nil
}

func TestTypedMethodsIdentifyListCalendarsEventsAndChanges(t *testing.T) {
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	updatedMin := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token-1" {
			t.Errorf("Authorization = %q, want Bearer token-1", got)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList/primary":
			_, _ = w.Write([]byte(`{"id":"alice@example.test","summary":"Alice Primary","timeZone":"UTC","primary":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList":
			q := r.URL.Query()
			if q.Get("maxResults") != "50" || q.Get("minAccessRole") != "reader" || q.Get("showDeleted") != "false" || q.Get("showHidden") != "false" || q.Get("pageToken") != "cal-page-1" {
				t.Errorf("unexpected calendarList query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"alice@example.test","summary":"Alice Primary","timeZone":"UTC","accessRole":"owner","primary":true,"selected":true}],"nextPageToken":"cal-page-2"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/team@example.test/events" && r.URL.Query().Get("orderBy") == "startTime":
			q := r.URL.Query()
			if q.Get("maxResults") != "100" || q.Get("timeMin") != start.Format(time.RFC3339) || q.Get("timeMax") != end.Format(time.RFC3339) || q.Get("singleEvents") != "true" || q.Get("showDeleted") != "true" || q.Get("pageToken") != "evt-page-1" {
				t.Errorf("unexpected events query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"evt_1","status":"confirmed","summary":"Standup","start":{"dateTime":"2026-08-01T10:00:00Z"},"end":{"dateTime":"2026-08-01T10:30:00Z"}}],"nextPageToken":"evt-page-2"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events" && r.URL.Query().Get("pageToken") == "stale-token":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Invalid page token","errors":[{"reason":"invalid"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events":
			q := r.URL.Query()
			if q.Get("maxResults") != "50" || q.Get("singleEvents") != "true" || q.Get("showDeleted") != "true" || q.Get("updatedMin") != updatedMin.Format(time.RFC3339) {
				t.Errorf("unexpected changes query: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"evt_2","status":"confirmed","summary":"Design Review","updated":"2026-08-01T12:05:00Z","start":{"dateTime":"2026-08-01T15:00:00Z"},"end":{"dateTime":"2026-08-01T16:00:00Z"}}],"nextPageToken":"chg-page-2"}`))
		default:
			t.Errorf("unexpected request %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	identity, err := client.Identify(context.Background(), "google_upstream_1")
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if identity.CalendarID != "alice@example.test" || identity.Label != "Alice Primary" || identity.TimeZone != "UTC" {
		t.Fatalf("unexpected identity: %+v", identity)
	}

	calPage, err := client.ListCalendars(context.Background(), "google_upstream_1", "cal-page-1", 50)
	if err != nil {
		t.Fatalf("ListCalendars: %v", err)
	}
	if len(calPage.Calendars) != 1 || calPage.Calendars[0].ID != "alice@example.test" || calPage.NextPageToken != "cal-page-2" {
		t.Fatalf("unexpected calendar page: %+v", calPage)
	}

	evtPage, err := client.ListEvents(context.Background(), "google_upstream_1", "team@example.test", "evt-page-1", start, end, 100)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evtPage.Events) != 1 || evtPage.Events[0].ID != "evt_1" || evtPage.NextPageToken != "evt-page-2" {
		t.Fatalf("unexpected event page: %+v", evtPage)
	}

	changes, next, err := client.ListChanges(context.Background(), "google_upstream_1", "primary", updatedMin, "")
	if err != nil {
		t.Fatalf("ListChanges: %v", err)
	}
	if len(changes) != 1 || changes[0].ID != "evt_2" || next != "chg-page-2" {
		t.Fatalf("unexpected changes=%+v next=%q", changes, next)
	}

	_, _, err = client.ListChanges(context.Background(), "google_upstream_1", "primary", updatedMin, "stale-token")
	if !errors.Is(err, composio.ErrCalendarPageTokenInvalid) {
		t.Fatalf("stale pageToken err = %v, want ErrCalendarPageTokenInvalid", err)
	}

	if _, err := client.ListCalendars(context.Background(), "google_upstream_1", "", 0); err == nil {
		t.Fatal("expected error for limit=0")
	}
	if _, err := client.ListEvents(context.Background(), "google_upstream_1", "", "", start, end, 10); err == nil {
		t.Fatal("expected error for empty calendarID")
	}
	if _, err := client.ListEvents(context.Background(), "google_upstream_1", "primary", "", end, start, 10); err == nil {
		t.Fatal("expected error for start >= end")
	}
}

func TestUnauthorizedTriggersSingleRefreshAndRetry(t *testing.T) {
	var attempts atomic.Int32
	var refreshes atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("attempt %d decode body: %v", n, err)
		}
		if body["summary"] != "Lunch" {
			t.Errorf("attempt %d lost request body: %+v", n, body)
		}
		if r.Header.Get("Authorization") == "Bearer expired-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer refreshed-token" {
			t.Errorf("unexpected bearer token: %s", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"id":"evt_created","summary":"Lunch"}`))
	}))
	defer server.Close()

	tokens := &fakeTokenSource{
		configured: true,
		accessTokenFn: func(context.Context, string) (string, error) {
			return "expired-token", nil
		},
		forceRefreshFn: func(_ context.Context, upstreamID, failedToken string) (string, error) {
			refreshes.Add(1)
			if upstreamID != "google_upstream_1" || failedToken != "expired-token" {
				t.Errorf("ForceRefresh(%q, %q) unexpected", upstreamID, failedToken)
			}
			return "refreshed-token", nil
		},
	}

	client := New(Config{
		Tokens:     tokens,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	created, err := client.CreateEventRaw(context.Background(), "google_upstream_1", "primary", nil, map[string]any{"summary": "Lunch"})
	if err != nil {
		t.Fatalf("CreateEventRaw: %v", err)
	}
	if created["id"] != "evt_created" {
		t.Fatalf("unexpected created event: %+v", created)
	}
	if attempts.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("attempts=%d refreshes=%d, want 2 and 1", attempts.Load(), refreshes.Load())
	}
}

func TestPersistentUnauthorizedAndInvalidGrantAreAuthFailures(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
	}))
	defer server.Close()

	// Case 1: ForceRefresh returns a new token, but retry still returns 401.
	tokens := &fakeTokenSource{
		configured: true,
		forceRefreshFn: func(context.Context, string, string) (string, error) {
			return "token-2", nil
		},
	}
	client := New(Config{Tokens: tokens, BaseURL: server.URL, HTTPClient: server.Client()})
	_, err := client.Identify(context.Background(), "google_upstream_1")
	if err == nil || !googleauth.IsAuthFailure(err) {
		t.Fatalf("persistent 401 err = %v, want IsAuthFailure", err)
	}
	if status, ok := googleauth.ErrorStatus(err); !ok || status != http.StatusUnauthorized {
		t.Fatalf("status = (%d,%v), want (401,true)", status, ok)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (no infinite retry)", attempts.Load())
	}

	// Case 2: ForceRefresh fails with invalid_grant.
	attempts.Store(0)
	tokens.forceRefreshFn = func(context.Context, string, string) (string, error) {
		return "", &googleauth.APIError{
			Operation:  "refresh token",
			StatusCode: http.StatusBadRequest,
			OAuthError: "invalid_grant",
			Err:        googleauth.ErrAuthFailed,
		}
	}
	_, err = client.Identify(context.Background(), "google_upstream_1")
	if err == nil || !googleauth.IsAuthFailure(err) {
		t.Fatalf("invalid_grant err = %v, want IsAuthFailure", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 when refresh fails", attempts.Load())
	}
}

func TestUnauthorizedWithTransientRefreshErrorIsNotAuthFailure(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
	}))
	defer server.Close()

	// Case 1: ForceRefresh hits a transient 503 from Google's token endpoint.
	tokens := &fakeTokenSource{
		configured: true,
		forceRefreshFn: func(context.Context, string, string) (string, error) {
			return "", &googleauth.APIError{
				Operation:  "refresh token",
				StatusCode: http.StatusServiceUnavailable,
			}
		},
	}
	client := New(Config{Tokens: tokens, BaseURL: server.URL, HTTPClient: server.Client()})
	_, err := client.Identify(context.Background(), "google_upstream_1")
	if err == nil {
		t.Fatal("expected error on transient 503 refresh failure")
	}
	if googleauth.IsAuthFailure(err) {
		t.Fatalf("transient 503 refresh err = %v, must not be IsAuthFailure", err)
	}
	if status, ok := googleauth.ErrorStatus(err); !ok || status != http.StatusServiceUnavailable {
		t.Fatalf("status = (%d,%v), want (503,true)", status, ok)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}

	// DoEventRequestRaw propagates the 503 status and non-auth-failure error.
	attempts.Store(0)
	status, parsed, err := client.DoEventRequestRaw(context.Background(), "google_upstream_1", http.MethodGet, "primary", "evt_1", nil, nil)
	if err == nil || googleauth.IsAuthFailure(err) || status != http.StatusServiceUnavailable || parsed != nil {
		t.Fatalf("DoEventRequestRaw = (%d, %+v, %v), want (503, nil, non-auth err)", status, parsed, err)
	}

	// Case 2: ForceRefresh fails with a transient network/database error.
	attempts.Store(0)
	networkErr := errors.New("dial tcp: connection reset by peer")
	tokens.forceRefreshFn = func(context.Context, string, string) (string, error) {
		return "", networkErr
	}
	_, err = client.Identify(context.Background(), "google_upstream_1")
	if !errors.Is(err, networkErr) {
		t.Fatalf("network refresh err = %v, want %v", err, networkErr)
	}
	if googleauth.IsAuthFailure(err) {
		t.Fatalf("network refresh err = %v, must not be IsAuthFailure", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1", attempts.Load())
	}
}

func TestRateLimitAndForbiddenClassification(t *testing.T) {
	now := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/me/calendarList/rate-429":
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Too many requests"}}`))
		case "/users/me/calendarList/rate-403":
			w.Header().Set("Retry-After", now.Add(20*time.Second).Format(http.TimeFormat))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Rate Limit Exceeded","errors":[{"reason":"userRateLimitExceeded"}]}}`))
		case "/users/me/calendarList/insufficient":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Insufficient Permission","errors":[{"reason":"insufficientPermissions"}]}}`))
		case "/users/me/calendarList/forbidden-item":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Forbidden","errors":[{"reason":"forbidden"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New(Config{
		Tokens:        &fakeTokenSource{configured: true},
		BaseURL:       server.URL,
		HTTPClient:    server.Client(),
		MaxRetryAfter: 30 * time.Second,
		Now:           func() time.Time { return now },
	})

	_, err := client.GetCalendarRaw(context.Background(), "up_1", "rate-429")
	var rateErr *googleauth.RateLimitError
	if !errors.As(err, &rateErr) || rateErr.RetryAfter != 30*time.Second {
		t.Fatalf("429 err = %#v, want RateLimitError capped at 30s", err)
	}

	_, err = client.GetCalendarRaw(context.Background(), "up_1", "rate-403")
	rateErr = nil
	if !errors.As(err, &rateErr) || rateErr.RetryAfter != 20*time.Second {
		t.Fatalf("403 rateLimitExceeded err = %#v, want RateLimitError 20s", err)
	}

	_, err = client.GetCalendarRaw(context.Background(), "up_1", "insufficient")
	if !googleauth.IsAuthFailure(err) {
		t.Fatalf("insufficientPermissions err = %v, want IsAuthFailure", err)
	}

	_, err = client.GetCalendarRaw(context.Background(), "up_1", "forbidden-item")
	if googleauth.IsAuthFailure(err) {
		t.Fatalf("item-level 403 err = %v, must not be IsAuthFailure", err)
	}
	if status, ok := googleauth.ErrorStatus(err); !ok || status != http.StatusForbidden {
		t.Fatalf("status = (%d,%v), want (403,true)", status, ok)
	}
}

func TestRequestAuthorizationBlocksNetworkCall(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	revokedErr := errors.New("listener grant revoked")
	ctx := composio.WithRequestAuthorization(context.Background(), func(context.Context) error {
		return revokedErr
	})

	_, err := client.Identify(ctx, "google_upstream_1")
	if !errors.Is(err, revokedErr) {
		t.Fatalf("err = %v, want %v", err, revokedErr)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0", hits.Load())
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    origin.URL,
		HTTPClient: origin.Client(),
	})

	_, err := client.Identify(context.Background(), "google_upstream_1")
	if err == nil {
		t.Fatal("expected error on 302 redirect")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
	}
}

func TestResponseTooLargeIsRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":["` + strings.Repeat("a", 256) + `"]}`))
	}))
	defer server.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	client.maxResponseBytes = 64

	_, err := client.ListCalendarsRaw(context.Background(), "google_upstream_1", nil)
	if !errors.Is(err, googleauth.ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
}

func TestRawMethodsAndEmptyItemsNormalization(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList":
			_, _ = w.Write([]byte(`{"kind":"calendar#calendarList"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"kind":"calendar#events","items":null}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Meeting"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/freeBusy":
			_, _ = w.Write([]byte(`{"calendars":{"primary":{"busy":[]}}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Updated"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/calendars/primary/events/evt_1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/calendars/primary/events/evt_missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not Found","errors":[{"reason":"notFound"}]}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	cals, err := client.ListCalendarsRaw(context.Background(), "up_1", url.Values{"minAccessRole": {"reader"}})
	if err != nil {
		t.Fatalf("ListCalendarsRaw: %v", err)
	}
	if items, ok := cals["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("ListCalendarsRaw items = %#v, want empty []any", cals["items"])
	}

	evts, err := client.ListEventsRaw(context.Background(), "up_1", "primary", nil)
	if err != nil {
		t.Fatalf("ListEventsRaw: %v", err)
	}
	if items, ok := evts["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("ListEventsRaw items = %#v, want empty []any", evts["items"])
	}

	gotEvt, err := client.GetEventRaw(context.Background(), "up_1", "primary", "evt_1", nil)
	if err != nil || gotEvt["summary"] != "Meeting" {
		t.Fatalf("GetEventRaw = %+v, %v", gotEvt, err)
	}

	fb, err := client.FreeBusyQueryRaw(context.Background(), "up_1", map[string]any{"timeMin": "2026-08-01T00:00:00Z"})
	if err != nil || fb["calendars"] == nil {
		t.Fatalf("FreeBusyQueryRaw = %+v, %v", fb, err)
	}

	patched, err := client.PatchEventRaw(context.Background(), "up_1", "primary", "evt_1", nil, map[string]any{"summary": "Updated"})
	if err != nil || patched["summary"] != "Updated" {
		t.Fatalf("PatchEventRaw = %+v, %v", patched, err)
	}

	if err := client.DeleteEventRaw(context.Background(), "up_1", "primary", "evt_1", nil); err != nil {
		t.Fatalf("DeleteEventRaw: %v", err)
	}

	status, parsed, err := client.DoEventRequestRaw(context.Background(), "up_1", http.MethodDelete, "primary", "evt_1", nil, nil)
	if err != nil || status != http.StatusNoContent || parsed != nil {
		t.Fatalf("DoEventRequestRaw 204 = (%d, %+v, %v)", status, parsed, err)
	}

	status, parsed, err = client.DoEventRequestRaw(context.Background(), "up_1", http.MethodDelete, "primary", "evt_missing", nil, nil)
	if err == nil || status != http.StatusNotFound || parsed != nil {
		t.Fatalf("DoEventRequestRaw 404 = (%d, %+v, %v)", status, parsed, err)
	}
}

func TestPathSegmentValidationAndPostEventIDRejection(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})

	ctx := context.Background()
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)

	// POST with any non-empty eventID (such as "watch" or "import") must be rejected before HTTP.
	for _, forbiddenEventID := range []string{"watch", "import", "quickAdd", " "} {
		if status, parsed, err := client.DoEventRequestRaw(ctx, "up_1", http.MethodPost, "primary", forbiddenEventID, nil, map[string]any{"address": "https://attacker.example"}); err == nil || status != 0 || parsed != nil {
			t.Errorf("DoEventRequestRaw(POST, eventID=%q) = (%d, %+v, %v), want error without HTTP call", forbiddenEventID, status, parsed, err)
		}
	}

	// Unsafe path segments must be rejected across every calendarID/eventID method before HTTP.
	unsafeSegments := []string{"", "   ", ".", "..", " .. ", "foo/bar", "foo\\bar", "cal\x00id", "cal\nid", "cal\x7fid"}
	for _, bad := range unsafeSegments {
		if _, err := client.ListEvents(ctx, "up_1", bad, "", start, end, 10); err == nil {
			t.Errorf("ListEvents(calendarID=%q) succeeded, want error", bad)
		}
		if _, _, err := client.ListChanges(ctx, "up_1", bad, start, ""); err == nil {
			t.Errorf("ListChanges(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.GetCalendarRaw(ctx, "up_1", bad); err == nil {
			t.Errorf("GetCalendarRaw(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.ListEventsRaw(ctx, "up_1", bad, nil); err == nil {
			t.Errorf("ListEventsRaw(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.GetEventRaw(ctx, "up_1", bad, "evt_1", nil); err == nil {
			t.Errorf("GetEventRaw(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.GetEventRaw(ctx, "up_1", "primary", bad, nil); err == nil {
			t.Errorf("GetEventRaw(eventID=%q) succeeded, want error", bad)
		}
		if _, err := client.CreateEventRaw(ctx, "up_1", bad, nil, map[string]any{"summary": "x"}); err == nil {
			t.Errorf("CreateEventRaw(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.PatchEventRaw(ctx, "up_1", bad, "evt_1", nil, map[string]any{"summary": "x"}); err == nil {
			t.Errorf("PatchEventRaw(calendarID=%q) succeeded, want error", bad)
		}
		if _, err := client.PatchEventRaw(ctx, "up_1", "primary", bad, nil, map[string]any{"summary": "x"}); err == nil {
			t.Errorf("PatchEventRaw(eventID=%q) succeeded, want error", bad)
		}
		if err := client.DeleteEventRaw(ctx, "up_1", bad, "evt_1", nil); err == nil {
			t.Errorf("DeleteEventRaw(calendarID=%q) succeeded, want error", bad)
		}
		if err := client.DeleteEventRaw(ctx, "up_1", "primary", bad, nil); err == nil {
			t.Errorf("DeleteEventRaw(eventID=%q) succeeded, want error", bad)
		}
		if _, _, err := client.DoEventRequestRaw(ctx, "up_1", http.MethodGet, bad, "evt_1", nil, nil); err == nil {
			t.Errorf("DoEventRequestRaw(GET, calendarID=%q) succeeded, want error", bad)
		}
		if bad != "" {
			if _, _, err := client.DoEventRequestRaw(ctx, "up_1", http.MethodGet, "primary", bad, nil, nil); err == nil {
				t.Errorf("DoEventRequestRaw(GET, eventID=%q) succeeded, want error", bad)
			}
			if _, _, err := client.DoEventRequestRaw(ctx, "up_1", http.MethodPatch, "primary", bad, nil, map[string]any{}); err == nil {
				t.Errorf("DoEventRequestRaw(PATCH, eventID=%q) succeeded, want error", bad)
			}
			if _, _, err := client.DoEventRequestRaw(ctx, "up_1", http.MethodDelete, "primary", bad, nil, nil); err == nil {
				t.Errorf("DoEventRequestRaw(DELETE, eventID=%q) succeeded, want error", bad)
			}
		}
	}

	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0 for all rejected calls", hits.Load())
	}

	// Valid complex Google Calendar IDs and event IDs continue to work and escape # cleanly.
	var escapedPaths []string
	validServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escapedPaths = append(escapedPaths, r.URL.EscapedPath())
		_, _ = w.Write([]byte(`{"id":"ok","items":[]}`))
	}))
	defer validServer.Close()

	validClient := New(Config{
		Tokens:     &fakeTokenSource{configured: true},
		BaseURL:    validServer.URL,
		HTTPClient: validServer.Client(),
	})

	holidayCalID := "en.usa#holiday@group.v.calendar.google.com"
	dottedCalID := "alice.smith+work@example.com"
	recurringEventID := "evt_123_20260801T100000Z:part-1"

	if _, err := validClient.GetCalendarRaw(ctx, "up_1", holidayCalID); err != nil {
		t.Fatalf("GetCalendarRaw(holiday) err = %v", err)
	}
	if _, err := validClient.GetEventRaw(ctx, "up_1", dottedCalID, recurringEventID, nil); err != nil {
		t.Fatalf("GetEventRaw(complex) err = %v", err)
	}

	wantPaths := []string{
		"/users/me/calendarList/en.usa%23holiday@group.v.calendar.google.com",
		"/calendars/alice.smith+work@example.com/events/evt_123_20260801T100000Z:part-1",
	}
	if len(escapedPaths) != len(wantPaths) {
		t.Fatalf("escapedPaths = %v, want %v", escapedPaths, wantPaths)
	}
	for i, want := range wantPaths {
		if escapedPaths[i] != want {
			t.Errorf("escapedPaths[%d] = %q, want %q", i, escapedPaths[i], want)
		}
	}
}
