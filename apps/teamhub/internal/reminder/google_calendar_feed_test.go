package reminder

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
)

type gcalFeedFunc func(ctx context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error)

func (f gcalFeedFunc) ListGoogleCalendarChanges(ctx context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
	return f(ctx, upstreamID, calendarID, updatedMin, pageToken)
}

func TestGoogleCalendarFeedBootstrapIncrementalPaginationAndInvalidToken(t *testing.T) {
	spec := ListenerSpec{Type: ListenerGCal, Events: []string{"created", "updated", "cancelled"}}

	t.Run("bootstrap_sets_cursor_without_emitting_events", func(t *testing.T) {
		called := false
		svc := &Service{}
		svc.SetGoogleCalendarFeed(gcalFeedFunc(func(context.Context, string, string, time.Time, string) ([]composio.GoogleCalendarChange, string, error) {
			called = true
			return nil, "", nil
		}))

		read, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{})
		if err != nil {
			t.Fatalf("bootstrap error: %v", err)
		}
		if called {
			t.Fatal("bootstrap must not call GoogleCalendarFeed")
		}
		if read.cursor.V == "" || len(read.events) != 0 || read.nextPoll != 0 {
			t.Fatalf("bootstrap read = %+v, want cursor.V set and no events", read)
		}
	})

	t.Run("incremental_emits_created_updated_and_cancelled", func(t *testing.T) {
		base := time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC)
		createdAt := base.Add(2 * time.Minute)
		updatedAt := base.Add(5 * time.Minute)
		cancelledAt := base.Add(8 * time.Minute)

		var seenUpstream, seenCalendar string
		var seenUpdatedMin time.Time
		svc := &Service{}
		svc.SetGoogleCalendarFeed(gcalFeedFunc(func(_ context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
			seenUpstream, seenCalendar, seenUpdatedMin = upstreamID, calendarID, updatedMin
			if pageToken != "" {
				t.Errorf("unexpected pageToken %q", pageToken)
			}
			return []composio.GoogleCalendarChange{
				{
					ID:        "evt_created",
					Status:    "confirmed",
					Summary:   "Kickoff",
					Start:     "2026-10-20T10:00:00Z",
					End:       "2026-10-20T10:30:00Z",
					Organizer: "alice@example.test",
					Created:   createdAt,
					Updated:   createdAt,
				},
				{
					ID:        "evt_updated",
					Status:    "confirmed",
					Summary:   "Design Review",
					Start:     "2026-10-20T14:00:00Z",
					End:       "2026-10-20T15:00:00Z",
					Location:  "Room 3",
					Organizer: "bob@example.test",
					Created:   base.Add(-24 * time.Hour),
					Updated:   updatedAt,
				},
				{
					ID:      "evt_cancelled",
					Status:  "cancelled",
					Summary: "Old Sync",
					Start:   "2026-10-20T16:00:00Z",
					Updated: cancelledAt,
				},
			}, "", nil
		}))

		read, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{V: base.Format(time.RFC3339Nano)})
		if err != nil {
			t.Fatalf("incremental error: %v", err)
		}
		if seenUpstream != "google_upstream_1" || seenCalendar != "primary" || !seenUpdatedMin.Equal(base) {
			t.Fatalf("feed args = (%q, %q, %v)", seenUpstream, seenCalendar, seenUpdatedMin)
		}
		if len(read.events) != 3 {
			t.Fatalf("events = %+v, want 3", read.events)
		}
		if read.events[0].EventKind != "created" || read.events[0].Summary != "Kickoff" ||
			read.events[1].EventKind != "updated" || read.events[1].Location != "Room 3" ||
			read.events[2].EventKind != "cancelled" || read.events[2].MessageID != "evt_cancelled" {
			t.Fatalf("unexpected events: %+v", read.events)
		}
		if read.cursor.V != cancelledAt.Format(time.RFC3339Nano) || read.cursor.Newest != "" || read.cursor.PageToken != "" || read.nextPoll != 0 {
			t.Fatalf("cursor = %+v nextPoll=%v", read.cursor, read.nextPoll)
		}
	})

	t.Run("multipage_persists_page_token_and_advances_cursor_only_on_last_page", func(t *testing.T) {
		base := time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC)
		t1 := base.Add(10 * time.Minute)
		t2 := base.Add(4 * time.Minute)

		svc := &Service{}
		svc.SetGoogleCalendarFeed(gcalFeedFunc(func(_ context.Context, _, _ string, _ time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
			if pageToken == "" {
				return []composio.GoogleCalendarChange{{ID: "evt_1", Status: "confirmed", Summary: "Page 1", Created: t1, Updated: t1}}, "page_2", nil
			}
			if pageToken == "page_2" {
				return []composio.GoogleCalendarChange{{ID: "evt_2", Status: "confirmed", Summary: "Page 2", Created: t2, Updated: t2}}, "", nil
			}
			t.Fatalf("unexpected pageToken %q", pageToken)
			return nil, "", nil
		}))

		// Page 1 must NOT advance cursor.V yet; it saves PageToken + Newest and schedules 1m poll.
		read1, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{V: base.Format(time.RFC3339Nano)})
		if err != nil {
			t.Fatalf("page 1 error: %v", err)
		}
		if read1.cursor.V != base.Format(time.RFC3339Nano) || read1.cursor.PageToken != "page_2" ||
			read1.cursor.Newest != t1.Format(time.RFC3339Nano) || read1.nextPoll != time.Minute {
			t.Fatalf("page 1 cursor = %+v nextPoll=%v", read1.cursor, read1.nextPoll)
		}

		// Page 2 is the last page: advances cursor.V to max(t1, t2) == t1 and clears PageToken + Newest.
		read2, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, read1.cursor)
		if err != nil {
			t.Fatalf("page 2 error: %v", err)
		}
		if read2.cursor.V != t1.Format(time.RFC3339Nano) || read2.cursor.PageToken != "" ||
			read2.cursor.Newest != "" || read2.nextPoll != 0 {
			t.Fatalf("page 2 cursor = %+v nextPoll=%v", read2.cursor, read2.nextPoll)
		}
	})

	t.Run("invalid_page_token_resets_pagination_and_retries_in_one_minute", func(t *testing.T) {
		checkpoint := "2026-10-19T10:00:00Z"
		svc := &Service{}
		svc.SetGoogleCalendarFeed(gcalFeedFunc(func(context.Context, string, string, time.Time, string) ([]composio.GoogleCalendarChange, string, error) {
			return nil, "", composio.ErrCalendarPageTokenInvalid
		}))

		read, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{
			V:         checkpoint,
			PageToken: "stale_token",
			Newest:    "2026-10-19T10:05:00Z",
		})
		if err != nil {
			t.Fatalf("invalid token error: %v", err)
		}
		if read.cursor.V != checkpoint || read.cursor.PageToken != "" || read.cursor.Newest != "" || read.nextPoll != time.Minute {
			t.Fatalf("reset cursor = %+v nextPoll=%v", read.cursor, read.nextPoll)
		}
	})
}

type reminderGoogleTokenSource struct{}

func (reminderGoogleTokenSource) Configured() bool     { return true }
func (reminderGoogleTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (reminderGoogleTokenSource) OwnsUpstream(context.Context, string) (bool, error) {
	return true, nil
}
func (reminderGoogleTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{}, nil
}
func (reminderGoogleTokenSource) CompleteCallback(context.Context, string, string, string) (googleauth.CallbackResult, error) {
	return googleauth.CallbackResult{}, nil
}
func (reminderGoogleTokenSource) AccessToken(context.Context, string) (string, error) {
	return "native-token", nil
}
func (reminderGoogleTokenSource) ForceRefresh(context.Context, string, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (reminderGoogleTokenSource) InspectUpstream(context.Context, string) (googleauth.UpstreamState, error) {
	return googleauth.UpstreamStateActive, nil
}
func (reminderGoogleTokenSource) Revoke(context.Context, string) error { return nil }

type nativeCalendarClientFeed struct{ client *googlecalendar.Client }

func (f nativeCalendarClientFeed) ListGoogleCalendarChanges(ctx context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
	return f.client.ListChanges(ctx, upstreamID, calendarID, updatedMin, pageToken)
}

func TestGoogleCalendarFeedWithNativeHTTPClientWithoutComposio(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/calendars/primary/events" || r.Header.Get("Authorization") != "Bearer native-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("pageToken") == "expired_token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Invalid pageToken"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"evt_native_1","status":"confirmed","summary":"Native Sync","created":"2026-10-19T10:05:00Z","updated":"2026-10-19T10:05:00Z","start":{"dateTime":"2026-10-20T09:00:00Z"},"end":{"dateTime":"2026-10-20T09:30:00Z"}}]}`))
	}))
	defer server.Close()

	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     reminderGoogleTokenSource{},
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	svc := &Service{}
	svc.SetGoogleCalendarFeed(nativeCalendarClientFeed{client: calClient})
	spec := ListenerSpec{Type: ListenerGCal, Events: []string{"created", "updated", "cancelled"}}

	read, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{V: "2026-10-19T10:00:00Z"})
	if err != nil || len(read.events) != 1 || read.events[0].EventKind != "created" || read.events[0].Summary != "Native Sync" {
		t.Fatalf("native poll = (%+v, %v)", read, err)
	}

	// HTTP 400 with non-empty pageToken maps through googlecalendar.Client to ErrCalendarPageTokenInvalid.
	reset, err := svc.fetchListenerPoll(t.Context(), nil, "google_upstream_1", spec, pollCursor{
		V: "2026-10-19T10:00:00Z", PageToken: "expired_token", Newest: "2026-10-19T10:05:00Z",
	})
	if err != nil || reset.cursor.PageToken != "" || reset.cursor.Newest != "" || reset.nextPoll != time.Minute {
		t.Fatalf("expired page reset = (%+v, %v)", reset, err)
	}
}

func TestPollFailureDelayHonorsGoogleRateLimitRetryAfter(t *testing.T) {
	interval := 10 * time.Minute
	if got := pollFailureDelay(interval, &googleauth.RateLimitError{Operation: "list events", RetryAfter: 3 * time.Minute}); got != 3*time.Minute {
		t.Fatalf("pollFailureDelay(3m) = %v, want 3m", got)
	}
	if got := pollFailureDelay(interval, &googleauth.RateLimitError{Operation: "list events", RetryAfter: 15 * time.Second}); got != time.Minute {
		t.Fatalf("pollFailureDelay(15s) = %v, want 1m floor", got)
	}
}
