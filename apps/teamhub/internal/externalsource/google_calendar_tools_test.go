package externalsource

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
)

type recordedGoogleRequest struct {
	method string
	path   string
	query  url.Values
	body   map[string]any
	auth   string
}

func newTestGoogleCalendarTools(t *testing.T, handler http.HandlerFunc) (GoogleCalendarTools, *fakeGoogleTokenSource) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	tokens := &fakeGoogleTokenSource{
		configured:     true,
		ownedUpstreams: map[string]bool{"google_upstream_1": true},
		states: map[string]googleauth.UpstreamState{
			"google_upstream_1":       googleauth.UpstreamStateActive,
			"google_upstream_expired": googleauth.UpstreamStateExpired,
		},
		accessToken: "test-access-token",
	}
	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     tokens,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	service := New(nil, nil)
	service.ConfigureGoogle(tokens, calClient, "https://linger.example")
	return service.GoogleCalendarTools(), tokens
}

func TestGoogleCalendarToolsAllNineToolsAgainstFakeUpstream(t *testing.T) {
	var mu sync.Mutex
	var requests []recordedGoogleRequest
	record := func(r *http.Request) recordedGoogleRequest {
		var body map[string]any
		if r.Body != nil && r.ContentLength != 0 {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		rec := recordedGoogleRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			body:   body,
			auth:   r.Header.Get("Authorization"),
		}
		mu.Lock()
		requests = append(requests, rec)
		mu.Unlock()
		return rec
	}
	lastRequest := func() recordedGoogleRequest {
		mu.Lock()
		defer mu.Unlock()
		if len(requests) == 0 {
			t.Fatal("no requests recorded")
		}
		return requests[len(requests)-1]
	}
	requestCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(requests)
	}

	tools, _ := newTestGoogleCalendarTools(t, func(w http.ResponseWriter, r *http.Request) {
		rec := record(r)
		if rec.auth != "Bearer test-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList":
			_, _ = w.Write([]byte(`{"items":[{"id":"primary","summary":"Alice","timeZone":"America/New_York","accessRole":"owner","primary":true}],"nextPageToken":"cal_page_2"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/users/me/calendarList/"):
			id := strings.TrimPrefix(r.URL.Path, "/users/me/calendarList/")
			_, _ = w.Write([]byte(`{"id":"` + id + `","summary":"Work","timeZone":"America/New_York"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"items":[{"id":"evt_1","summary":"Morning Standup","status":"confirmed","start":{"dateTime":"2026-10-19T09:00:00-04:00"},"end":{"dateTime":"2026-10-19T09:30:00-04:00"}}],"nextPageToken":"evt_page_2"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Morning Standup","organizer":{"email":"alice@example.test","self":true},"attendees":[{"email":"bob@example.test","responseStatus":"accepted"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events/evt_missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not Found","errors":[{"reason":"notFound","message":"Not Found"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/freeBusy":
			_, _ = w.Write([]byte(`{"calendars":{"primary":{"busy":[{"start":"2026-10-19T10:00:00Z","end":"2026-10-19T11:00:00Z"}]}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"id":"evt_created","summary":"Project sync","hangoutLink":"https://meet.google.com/abc-defg-hij","start":{"dateTime":"2026-10-19T10:00:00-04:00"},"end":{"dateTime":"2026-10-19T10:30:00-04:00"}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Project sync (updated)","attendees":[{"email":"bob@example.test"},{"email":"carol@example.test"}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/calendars/primary/events/evt_1":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && r.URL.Path == "/calendars/primary/events/evt_2":
			_, _ = w.Write([]byte(`{"id":"evt_2","summary":"Replaced"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"unexpected path"}}`))
		}
	})

	ctx := t.Context()

	t.Run("list_calendars", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarListCalendars, GoogleCalendarToolVersion, map[string]any{
			"max_results":     float64(20),
			"page_token":      "tok_1",
			"show_deleted":    false,
			"show_hidden":     true,
			"min_access_role": "reader",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("LIST_CALENDARS = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.query.Get("maxResults") != "20" || req.query.Get("pageToken") != "tok_1" ||
			req.query.Get("showDeleted") != "false" || req.query.Get("showHidden") != "true" ||
			req.query.Get("minAccessRole") != "reader" {
			t.Fatalf("unexpected query: %v", req.query)
		}
		data := exec.Data.(map[string]any)
		if data["nextPageToken"] != "cal_page_2" {
			t.Fatalf("unexpected data: %+v", data)
		}
		if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarListCalendars, GoogleCalendarToolVersion, map[string]any{"max_results": 300}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("out-of-range max_results err = %v, want ErrInvalid", err)
		}
	})

	t.Run("get_calendar", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarGetCalendar, GoogleCalendarToolVersion, map[string]any{
			"calendar_id": "team@example.test",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("GET_CALENDAR = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.path != "/users/me/calendarList/team@example.test" {
			t.Fatalf("unexpected path: %s", req.path)
		}
		// Default calendar_id falls back to primary.
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarGetCalendar, GoogleCalendarToolVersion, map[string]any{})
		if err != nil || !exec.Successful || lastRequest().path != "/users/me/calendarList/primary" {
			t.Fatalf("default GET_CALENDAR = (%+v, %v) path=%s", exec, err, lastRequest().path)
		}
	})

	t.Run("events_list_cli_and_voicelive_shape", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, GoogleCalendarToolVersion, map[string]any{
			"calendarId":   "primary",
			"maxResults":   10,
			"pageToken":    "p1",
			"timeMin":      "2026-10-19T00:00:00Z",
			"timeMax":      "2026-10-20T00:00:00Z",
			"query":        "standup",
			"singleEvents": true,
			"orderBy":      "startTime",
			"showDeleted":  false,
			"updatedMin":   "2026-10-18T00:00:00Z",
			"timeZone":     "America/New_York",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("EVENTS_LIST = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.query.Get("q") != "standup" || req.query.Get("maxResults") != "10" ||
			req.query.Get("singleEvents") != "true" || req.query.Get("orderBy") != "startTime" ||
			req.query.Get("showDeleted") != "false" || req.query.Get("updatedMin") != "2026-10-18T00:00:00Z" ||
			req.query.Get("timeZone") != "America/New_York" || req.query.Get("pageToken") != "p1" {
			t.Fatalf("unexpected EVENTS_LIST query: %v", req.query)
		}
	})

	t.Run("events_get", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsGet, GoogleCalendarToolVersion, map[string]any{
			"calendar_id":   "primary",
			"event_id":      "evt_1",
			"time_zone":     "UTC",
			"max_attendees": json.Number("25"),
		})
		if err != nil || !exec.Successful {
			t.Fatalf("EVENTS_GET = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.path != "/calendars/primary/events/evt_1" || req.query.Get("timeZone") != "UTC" || req.query.Get("maxAttendees") != "25" {
			t.Fatalf("unexpected EVENTS_GET request: %+v", req)
		}
		if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsGet, GoogleCalendarToolVersion, map[string]any{"calendar_id": "primary"}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("missing event_id err = %v, want ErrInvalid", err)
		}
	})

	t.Run("free_busy_query_cli_and_voicelive_items", func(t *testing.T) {
		// Voice Live sends []map[string]string directly in-process.
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarFreeBusyQuery, GoogleCalendarToolVersion, map[string]any{
			"timeMin":              "2026-10-19T09:00:00Z",
			"timeMax":              "2026-10-19T18:00:00Z",
			"items":                []map[string]string{{"id": "primary"}},
			"calendarExpansionMax": 1,
		})
		if err != nil || !exec.Successful {
			t.Fatalf("FREE_BUSY_QUERY(voicelive) = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		items, ok := req.body["items"].([]any)
		if !ok || len(items) != 1 || items[0].(map[string]any)["id"] != "primary" {
			t.Fatalf("unexpected Voice Live freeBusy body: %+v", req.body)
		}

		// CLI sends []any of map[string]any plus optional fields.
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarFreeBusyQuery, GoogleCalendarToolVersion, map[string]any{
			"timeMin":              "2026-10-19T09:00:00Z",
			"timeMax":              "2026-10-19T18:00:00Z",
			"items":                []any{map[string]any{"id": "primary"}, map[string]any{"id": "alice@example.test"}},
			"calendarExpansionMax": float64(2),
			"groupExpansionMax":    float64(5),
			"timeZone":             "UTC",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("FREE_BUSY_QUERY(cli) = (%+v, %v)", exec, err)
		}
		req = lastRequest()
		if len(req.body["items"].([]any)) != 2 || req.body["timeZone"] != "UTC" || req.body["groupExpansionMax"] != float64(5) {
			t.Fatalf("unexpected CLI freeBusy body: %+v", req.body)
		}

		// []map[string]any is also accepted.
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarFreeBusyQuery, GoogleCalendarToolVersion, map[string]any{
			"time_min": "2026-10-19T09:00:00Z",
			"time_max": "2026-10-19T18:00:00Z",
			"items":    []map[string]any{{"id": "primary"}},
		})
		if err != nil || !exec.Successful {
			t.Fatalf("FREE_BUSY_QUERY([]map[string]any) = (%+v, %v)", exec, err)
		}

		if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarFreeBusyQuery, GoogleCalendarToolVersion, map[string]any{
			"timeMin": "2026-10-19T09:00:00Z", "timeMax": "2026-10-19T18:00:00Z", "items": []any{},
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("empty items err = %v, want ErrInvalid", err)
		}
	})

	t.Run("create_event_cli_meet_and_variants", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarCreateEvent, GoogleCalendarToolVersion, map[string]any{
			"calendar_id":         "primary",
			"summary":             "Project sync",
			"start_datetime":      "2026-10-19T10:00:00-04:00",
			"end_datetime":        "2026-10-19T10:30:00-04:00",
			"timezone":            "America/New_York",
			"attendees":           []any{"alice@example.test", map[string]any{"email": "bob@example.test", "optional": true}},
			"description":         "Weekly agenda",
			"location":            "Room 4B",
			"create_meeting_room": true,
			"send_updates":        "all",
			"exclude_organizer":   false,
			"transparency":        "opaque",
			"visibility":          "private",
			"recurrence":          []any{"RRULE:FREQ=WEEKLY;COUNT=2"},
			"guests_can_modify":   true,
		})
		if err != nil || !exec.Successful {
			t.Fatalf("CREATE_EVENT = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.query.Get("conferenceDataVersion") != "1" || req.query.Get("sendUpdates") != "all" {
			t.Fatalf("unexpected CREATE_EVENT query: %v", req.query)
		}
		conf := req.body["conferenceData"].(map[string]any)["createRequest"].(map[string]any)
		if conf["requestId"] == "" || conf["conferenceSolutionKey"].(map[string]any)["type"] != "hangoutsMeet" {
			t.Fatalf("unexpected conferenceData: %+v", req.body["conferenceData"])
		}
		startObj := req.body["start"].(map[string]any)
		if startObj["dateTime"] != "2026-10-19T10:00:00-04:00" || startObj["timeZone"] != "America/New_York" {
			t.Fatalf("unexpected start object: %+v", startObj)
		}
		attendees := req.body["attendees"].([]any)
		if len(attendees) != 2 || attendees[0].(map[string]any)["email"] != "alice@example.test" || attendees[1].(map[string]any)["optional"] != true {
			t.Fatalf("unexpected attendees: %+v", attendees)
		}
		if req.body["guestsCanModify"] != true || req.body["transparency"] != "opaque" || req.body["visibility"] != "private" {
			t.Fatalf("unexpected optional event fields: %+v", req.body)
		}

		// Empty attendees slice from CLI (no attendees) succeeds and omits attendees.
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarCreateEvent, GoogleCalendarToolVersion, map[string]any{
			"calendar_id": "primary",
			"summary":     "Solo block",
			"start":       map[string]any{"dateTime": "2026-10-19T14:00:00Z"},
			"end":         map[string]any{"dateTime": "2026-10-19T15:00:00Z"},
			"attendees":   []any{},
		})
		if err != nil || !exec.Successful {
			t.Fatalf("CREATE_EVENT(empty attendees) = (%+v, %v)", exec, err)
		}
		if _, hasAttendees := lastRequest().body["attendees"]; hasAttendees {
			t.Fatalf("empty attendees should be omitted on create: %+v", lastRequest().body)
		}

		if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarCreateEvent, GoogleCalendarToolVersion, map[string]any{
			"summary": "Missing times",
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("missing start/end err = %v, want ErrInvalid", err)
		}
	})

	t.Run("patch_event_only_sends_present_fields", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarPatchEvent, GoogleCalendarToolVersion, map[string]any{
			"calendar_id":  "primary",
			"event_id":     "evt_1",
			"summary":      "Project sync (updated)",
			"send_updates": "all",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("PATCH_EVENT = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.method != http.MethodPatch || req.path != "/calendars/primary/events/evt_1" || req.query.Get("sendUpdates") != "all" {
			t.Fatalf("unexpected PATCH request: %+v", req)
		}
		if len(req.body) != 1 || req.body["summary"] != "Project sync (updated)" {
			t.Fatalf("PATCH must not include unspecified fields: %+v", req.body)
		}

		// Patching start_time, end_time, and attendees.
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarPatchEvent, GoogleCalendarToolVersion, map[string]any{
			"calendar_id": "primary",
			"event_id":    "evt_1",
			"start_time":  "2026-10-19T11:00:00Z",
			"end_time":    "2026-10-19T11:30:00Z",
			"attendees":   []string{"bob@example.test"},
		})
		if err != nil || !exec.Successful {
			t.Fatalf("PATCH_EVENT(times) = (%+v, %v)", exec, err)
		}
		req = lastRequest()
		if req.body["start"].(map[string]any)["dateTime"] != "2026-10-19T11:00:00Z" ||
			req.body["end"].(map[string]any)["dateTime"] != "2026-10-19T11:30:00Z" ||
			len(req.body["attendees"].([]any)) != 1 {
			t.Fatalf("unexpected PATCH body: %+v", req.body)
		}
	})

	t.Run("delete_event", func(t *testing.T) {
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarDeleteEvent, GoogleCalendarToolVersion, map[string]any{
			"calendar_id":  "primary",
			"event_id":     "evt_1",
			"send_updates": "all",
		})
		if err != nil || !exec.Successful {
			t.Fatalf("DELETE_EVENT = (%+v, %v)", exec, err)
		}
		req := lastRequest()
		if req.method != http.MethodDelete || req.path != "/calendars/primary/events/evt_1" || req.query.Get("sendUpdates") != "all" {
			t.Fatalf("unexpected DELETE request: %+v", req)
		}
		data := exec.Data.(map[string]any)
		if data["deleted"] != true || data["calendar_id"] != "primary" || data["event_id"] != "evt_1" {
			t.Fatalf("unexpected DELETE response: %+v", data)
		}
	})

	t.Run("batch_events_cli_fail_fast_and_prevalidation", func(t *testing.T) {
		// Pre-validation must reject malformed second operation before dispatching first.
		before := requestCount()
		_, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{
			"operations": []any{
				map[string]any{"op_id": "ok_op", "method": "GET", "calendar_id": "primary", "event_id": "evt_1"},
				map[string]any{"op_id": "bad_op", "method": "PATCH", "calendar_id": "primary"}, // missing event_id
			},
		})
		if !errors.Is(err, ErrInvalid) || requestCount() != before {
			t.Fatalf("prevalidation err=%v requests=%d (before=%d)", err, requestCount(), before)
		}

		// CLI attendee update batch shape.
		exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{
			"operations": []any{
				map[string]any{
					"op_id":        "update",
					"method":       "PATCH",
					"calendar_id":  "primary",
					"event_id":     "evt_1",
					"query_params": map[string]any{"sendUpdates": "all"},
					"body": map[string]any{
						"summary":   "Project sync (updated)",
						"attendees": []any{map[string]any{"email": "bob@example.test"}, map[string]any{"email": "carol@example.test"}},
					},
				},
			},
			"fail_fast": true,
		})
		if err != nil || !exec.Successful {
			t.Fatalf("BATCH_EVENTS(cli) = (%+v, %v)", exec, err)
		}
		results := exec.Data.(map[string]any)["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("results = %+v, want 1", results)
		}
		item := results[0].(map[string]any)
		if item["op_id"] != "update" || item["http_status"] != http.StatusOK || item["event"].(map[string]any)["id"] != "evt_1" {
			t.Fatalf("unexpected batch item: %+v", item)
		}

		// fail_fast=true stops after 404 on first op.
		before = requestCount()
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{
			"requests": []any{
				map[string]any{"op_id": "missing", "method": "GET", "calendar_id": "primary", "event_id": "evt_missing"},
				map[string]any{"op_id": "skipped", "method": "DELETE", "calendar_id": "primary", "event_id": "evt_1"},
			},
			"fail_fast": true,
		})
		if err != nil || !exec.Successful {
			t.Fatalf("BATCH_EVENTS(fail_fast) = (%+v, %v)", exec, err)
		}
		if requestCount()-before != 1 {
			t.Fatalf("fail_fast dispatched %d requests, want 1", requestCount()-before)
		}
		results = exec.Data.(map[string]any)["results"].([]any)
		if len(results) != 1 || results[0].(map[string]any)["http_status"] != http.StatusNotFound || results[0].(map[string]any)["error"] != "Not Found" {
			t.Fatalf("fail_fast results = %+v", results)
		}

		// fail_fast=false runs all ops including 204 DELETE (no "event" key).
		exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{
			"operations": []any{
				map[string]any{"op_id": "missing", "method": "GET", "calendar_id": "primary", "event_id": "evt_missing"},
				map[string]any{"op_id": "put_ok", "method": "PUT", "calendar_id": "primary", "event_id": "evt_2", "body": map[string]any{"summary": "Replaced"}},
				map[string]any{"op_id": "del_ok", "method": "DELETE", "calendar_id": "primary", "event_id": "evt_1"},
			},
			"fail_fast": false,
		})
		if err != nil || !exec.Successful {
			t.Fatalf("BATCH_EVENTS(multi) = (%+v, %v)", exec, err)
		}
		results = exec.Data.(map[string]any)["results"].([]any)
		if len(results) != 3 {
			t.Fatalf("multi results = %+v, want 3", results)
		}
		if results[0].(map[string]any)["http_status"] != http.StatusNotFound ||
			results[1].(map[string]any)["http_status"] != http.StatusOK ||
			results[2].(map[string]any)["http_status"] != http.StatusNoContent {
			t.Fatalf("unexpected statuses: %+v", results)
		}
		if _, hasEvent := results[2].(map[string]any)["event"]; hasEvent {
			t.Fatalf("204 DELETE batch item should not have event field: %+v", results[2])
		}
	})
}

func TestGoogleCalendarToolsSearchStatusAndErrors(t *testing.T) {
	var serverMode string
	var callCount int
	tools, tokens := newTestGoogleCalendarTools(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		switch serverMode {
		case "404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Event not found","errors":[{"reason":"notFound","message":"Event not found"}]}}`))
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
		case "batch_second_401":
			if callCount == 1 {
				_, _ = w.Write([]byte(`{"id":"evt_1","summary":"OK"}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Token revoked","errors":[{"reason":"authError"}]}}`))
		case "429":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	})

	ctx := t.Context()

	// Ownership and metadata.
	if tools.Toolkit() != "googlecalendar" {
		t.Fatalf("Toolkit() = %q", tools.Toolkit())
	}
	if owned, err := tools.OwnsUpstream(ctx, "google_upstream_1"); err != nil || !owned {
		t.Fatalf("OwnsUpstream(native) = (%v, %v)", owned, err)
	}
	if owned, err := tools.OwnsUpstream(ctx, "ca_legacy_1"); err != nil || owned {
		t.Fatalf("OwnsUpstream(legacy) = (%v, %v)", owned, err)
	}

	// GetTool metadata and annotations for all 9 tools.
	readSlugs := []string{
		GoogleCalendarListCalendars, GoogleCalendarGetCalendar,
		GoogleCalendarEventsList, GoogleCalendarEventsGet, GoogleCalendarFreeBusyQuery,
	}
	allSlugs := append(slices.Clone(readSlugs),
		GoogleCalendarCreateEvent, GoogleCalendarPatchEvent,
		GoogleCalendarDeleteEvent, GoogleCalendarBatchEvents,
	)
	for _, slug := range allSlugs {
		if !tools.Owns(slug) {
			t.Errorf("Owns(%q) = false", slug)
		}
		got, err := tools.GetTool(ctx, slug, GoogleCalendarToolVersion)
		if err != nil || got.Slug != slug || got.Version != GoogleCalendarToolVersion || got.Toolkit.Slug != "googlecalendar" || got.InputParameters == nil {
			t.Fatalf("GetTool(%q) = (%+v, %v)", slug, got, err)
		}
		wantRead := slices.Contains(readSlugs, slug)
		wantDestructive := slug == GoogleCalendarDeleteEvent
		if got.IsReadOnlyHint() != wantRead || got.IsDestructiveHint() != wantDestructive {
			t.Errorf("GetTool(%q) hints readOnly=%v destructive=%v, want %v %v", slug, got.IsReadOnlyHint(), got.IsDestructiveHint(), wantRead, wantDestructive)
		}
	}

	// SearchTools filtering, ranking, and limits.
	allFound, err := tools.SearchTools(ctx, composio.ToolSearchRequest{Query: ""})
	if err != nil || len(allFound) != 9 {
		t.Fatalf("SearchTools empty = (%d, %v), want 9", len(allFound), err)
	}
	calFound, err := tools.SearchTools(ctx, composio.ToolSearchRequest{Query: "calendar", Limit: 3})
	if err != nil || len(calFound) != 3 {
		t.Fatalf("SearchTools(calendar, limit=3) = (%d, %v), want 3", len(calFound), err)
	}
	fbFound, err := tools.SearchTools(ctx, composio.ToolSearchRequest{Query: "free busy"})
	if err != nil || len(fbFound) != 1 || fbFound[0].Slug != GoogleCalendarFreeBusyQuery {
		t.Fatalf("SearchTools(free busy) = (%+v, %v)", fbFound, err)
	}
	delFound, err := tools.SearchTools(ctx, composio.ToolSearchRequest{Query: "delete event"})
	if err != nil || len(delFound) == 0 || delFound[0].Slug != GoogleCalendarDeleteEvent {
		t.Fatalf("SearchTools(delete event) = (%+v, %v)", delFound, err)
	}
	noneFound, err := tools.SearchTools(ctx, composio.ToolSearchRequest{Query: "nonexistentxyz"})
	if err != nil || len(noneFound) != 0 {
		t.Fatalf("SearchTools(nonexistentxyz) = (%+v, %v)", noneFound, err)
	}

	// ConnectionStatus active, expired, and token auth failure.
	if status, err := tools.ConnectionStatus(ctx, "google_upstream_1"); err != nil || status != composio.ConnectionActive {
		t.Fatalf("ConnectionStatus(active) = (%q, %v)", status, err)
	}
	if status, err := tools.ConnectionStatus(ctx, "google_upstream_expired"); err != nil || status != composio.ConnectionExpired {
		t.Fatalf("ConnectionStatus(expired) = (%q, %v)", status, err)
	}
	tokens.accessTokenErr = &googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusBadRequest, OAuthError: "invalid_grant", Err: googleauth.ErrAuthFailed}
	if status, err := tools.ConnectionStatus(ctx, "google_upstream_1"); err != nil || status != composio.ConnectionExpired {
		t.Fatalf("ConnectionStatus(invalid_grant) = (%q, %v)", status, err)
	}

	// ExecuteTool returns ErrNotActive on invalid_grant auth failure.
	if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, GoogleCalendarToolVersion, map[string]any{}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("ExecuteTool(invalid_grant) err = %v, want ErrNotActive", err)
	}
	tokens.accessTokenErr = nil

	// ExecuteTool returns ErrNotActive on HTTP 401.
	serverMode = "401"
	if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, GoogleCalendarToolVersion, map[string]any{}); !errors.Is(err, ErrNotActive) {
		t.Fatalf("ExecuteTool(401) err = %v, want ErrNotActive", err)
	}

	// ExecuteTool turns 404 Google error into Successful=false refusal.
	serverMode = "404"
	exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsGet, GoogleCalendarToolVersion, map[string]any{"event_id": "missing"})
	if err != nil || exec.Successful || !strings.Contains(string(exec.Error), "Event not found") {
		t.Fatalf("ExecuteTool(404) = (%+v, %v), want refusal", exec, err)
	}

	// Batch auth failure on second op preserves partial results from first op.
	serverMode = "batch_second_401"
	callCount = 0
	exec, err = tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{
		"operations": []any{
			map[string]any{"op_id": "first", "method": "GET", "calendar_id": "primary", "event_id": "evt_1"},
			map[string]any{"op_id": "second", "method": "GET", "calendar_id": "primary", "event_id": "evt_2"},
		},
		"fail_fast": true,
	})
	if err != nil || !exec.Successful {
		t.Fatalf("BATCH(partial 401) = (%+v, %v)", exec, err)
	}
	results := exec.Data.(map[string]any)["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["http_status"] != http.StatusOK || results[1].(map[string]any)["http_status"] != http.StatusUnauthorized {
		t.Fatalf("BATCH(partial 401) results = %+v", results)
	}

	// RateLimitError propagates out of ExecuteTool.
	serverMode = "429"
	var rateErr *googleauth.RateLimitError
	if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, GoogleCalendarToolVersion, map[string]any{}); !errors.As(err, &rateErr) || rateErr.RetryAfter != time.Minute {
		t.Fatalf("ExecuteTool(429) err = %v, want RateLimitError(1m)", err)
	}

	// Wrong version or unknown slug returns ErrNotFound.
	if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, "20260101_00", map[string]any{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong version err = %v, want ErrNotFound", err)
	}
	if _, err := tools.ExecuteTool(ctx, "google_upstream_1", "GOOGLECALENDAR_UNKNOWN", GoogleCalendarToolVersion, map[string]any{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown slug err = %v, want ErrNotFound", err)
	}

	// Unconfigured service returns ErrUnavailable.
	unconfigured := New(nil, nil).GoogleCalendarTools()
	if _, err := unconfigured.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarEventsList, GoogleCalendarToolVersion, map[string]any{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unconfigured ExecuteTool err = %v, want ErrUnavailable", err)
	}
}

func TestGoogleCalendarToolsRejectsUnsafePathSegmentsAndBatchPostEventID(t *testing.T) {
	var hits atomic.Int32
	var lastEscapedPath string
	tools, _ := newTestGoogleCalendarTools(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastEscapedPath = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"id":"ok"}`))
	})

	ctx := t.Context()

	// Batch POST with event_id (e.g., "watch" or "import") must return ErrInvalid with zero HTTP calls.
	for _, op := range [][]any{
		{map[string]any{"op_id": "watch", "method": "POST", "calendar_id": "primary", "event_id": "watch", "body": map[string]any{"id": "ch1", "type": "web_hook", "address": "https://attacker.example"}}},
		{
			map[string]any{"op_id": "first_valid", "method": "GET", "calendar_id": "primary", "event_id": "evt_1"},
			map[string]any{"op_id": "second_post_import", "method": "POST", "calendar_id": "primary", "event_id": "import", "body": map[string]any{}},
		},
	} {
		if _, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarBatchEvents, GoogleCalendarToolVersion, map[string]any{"operations": op}); !errors.Is(err, ErrInvalid) {
			t.Errorf("BATCH_EVENTS(POST with event_id) err = %v, want ErrInvalid", err)
		}
	}

	// Unsafe path segments must return ErrInvalid with zero HTTP calls across calendar/event tools.
	cases := []struct {
		name string
		slug string
		args map[string]any
	}{
		{"get_calendar dotdot", GoogleCalendarGetCalendar, map[string]any{"calendar_id": ".."}},
		{"get_calendar slash", GoogleCalendarGetCalendar, map[string]any{"calendar_id": "a/b"}},
		{"events_list backslash", GoogleCalendarEventsList, map[string]any{"calendar_id": "a\\b"}},
		{"events_get event dotdot", GoogleCalendarEventsGet, map[string]any{"calendar_id": "primary", "event_id": ".."}},
		{"events_get calendar dot", GoogleCalendarEventsGet, map[string]any{"calendar_id": ".", "event_id": "evt_1"}},
		{"patch_event event dotdot", GoogleCalendarPatchEvent, map[string]any{"calendar_id": "primary", "event_id": "..", "summary": "x"}},
		{"patch_event event slash", GoogleCalendarPatchEvent, map[string]any{"calendar_id": "primary", "event_id": "a/b", "summary": "x"}},
		{"patch_event control char", GoogleCalendarPatchEvent, map[string]any{"calendar_id": "primary", "event_id": "evt\x00", "summary": "x"}},
		{"delete_event event dotdot", GoogleCalendarDeleteEvent, map[string]any{"calendar_id": "primary", "event_id": ".."}},
		{"delete_event calendar slash", GoogleCalendarDeleteEvent, map[string]any{"calendar_id": "a/b", "event_id": "evt_1"}},
		{"create_event calendar dotdot", GoogleCalendarCreateEvent, map[string]any{"calendar_id": "..", "start_datetime": "2026-10-19T10:00:00Z", "end_datetime": "2026-10-19T11:00:00Z"}},
		{"batch_events calendar dotdot", GoogleCalendarBatchEvents, map[string]any{"operations": []any{map[string]any{"method": "GET", "calendar_id": "..", "event_id": "evt_1"}}}},
		{"batch_events event dotdot", GoogleCalendarBatchEvents, map[string]any{"operations": []any{map[string]any{"method": "DELETE", "calendar_id": "primary", "event_id": ".."}}}},
		{"batch_events event slash", GoogleCalendarBatchEvents, map[string]any{"operations": []any{map[string]any{"method": "PATCH", "calendar_id": "primary", "event_id": "a/b", "body": map[string]any{}}}}},
		{"batch_events event control", GoogleCalendarBatchEvents, map[string]any{"operations": []any{map[string]any{"method": "GET", "calendar_id": "primary", "event_id": "evt\n"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tools.ExecuteTool(ctx, "google_upstream_1", tc.slug, GoogleCalendarToolVersion, tc.args); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s err = %v, want ErrInvalid", tc.name, err)
			}
		})
	}

	if hits.Load() != 0 {
		t.Fatalf("HTTP hits = %d, want 0 for all rejected tool calls", hits.Load())
	}

	// Valid complex holiday calendar ID still works and escapes # cleanly.
	exec, err := tools.ExecuteTool(ctx, "google_upstream_1", GoogleCalendarGetCalendar, GoogleCalendarToolVersion, map[string]any{
		"calendar_id": "en.usa#holiday@group.v.calendar.google.com",
	})
	if err != nil || !exec.Successful {
		t.Fatalf("GET_CALENDAR(holiday) = (%+v, %v)", exec, err)
	}
	if lastEscapedPath != "/users/me/calendarList/en.usa%23holiday@group.v.calendar.google.com" {
		t.Fatalf("escaped path = %q", lastEscapedPath)
	}
}
