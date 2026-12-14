// Package googlecalendar provides a native Google Calendar v3 HTTP client
// backed by googleauth.TokenSource.
package googlecalendar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
)

const (
	// DefaultBaseURL is Google's Calendar v3 REST API base URL.
	DefaultBaseURL = "https://www.googleapis.com/calendar/v3"

	defaultHTTPTimeout      = 20 * time.Second
	defaultMaxResponseBytes = 10 << 20
	maxErrorMessageRunes    = 256
)

// Config configures a native Google Calendar v3 API client.
type Config struct {
	Tokens        googleauth.TokenSource
	BaseURL       string
	HTTPClient    *http.Client
	Logger        *slog.Logger
	MaxRetryAfter time.Duration
	Now           func() time.Time
}

// Client calls Google Calendar v3 REST endpoints directly with bearer tokens
// minted by a googleauth.TokenSource.
type Client struct {
	tokens           googleauth.TokenSource
	baseURL          string
	httpClient       *http.Client
	logger           *slog.Logger
	maxRetryAfter    time.Duration
	maxResponseBytes int64
	now              func() time.Time
}

// New constructs a Google Calendar v3 Client from cfg.
func New(cfg Config) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	// Disable redirects so bearer tokens cannot leak to an unexpected host.
	httpClient := &http.Client{
		Transport: baseClient.Transport,
		Timeout:   baseClient.Timeout,
		Jar:       baseClient.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		tokens:           cfg.Tokens,
		baseURL:          baseURL,
		httpClient:       httpClient,
		logger:           logger,
		maxRetryAfter:    cfg.MaxRetryAfter,
		maxResponseBytes: defaultMaxResponseBytes,
		now:              nowFn,
	}
}

// ValidatePathSegment verifies that value is safe to interpolate as a single
// REST path segment (such as a Google Calendar ID or event ID), rejecting
// empty values, RFC 3986 dot segments, path separators, and ASCII control
// characters while allowing valid IDs containing characters such as @, #, +,
// ., -, _, and :.
func ValidatePathSegment(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return errors.New("google calendar path segment is required")
	}
	if trimmed == "." || trimmed == ".." {
		return errors.New("google calendar path segment must not be a dot segment")
	}
	for _, r := range value {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return errors.New("google calendar path segment contains forbidden characters")
		}
	}
	return nil
}

// Identify fetches the connected account's primary Google Calendar metadata.
func (c *Client) Identify(ctx context.Context, upstreamID string) (composio.GoogleCalendarIdentity, error) {
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, "/users/me/calendarList/primary", nil, nil, "identify Google Calendar account")
	if err != nil {
		return composio.GoogleCalendarIdentity{}, err
	}
	return composio.DecodeGoogleCalendarIdentity(body)
}

// ListCalendars lists readable Google Calendars for upstreamID.
func (c *Client) ListCalendars(ctx context.Context, upstreamID, pageToken string, limit int) (composio.GoogleCalendarPage, error) {
	if limit < 1 || limit > 250 {
		return composio.GoogleCalendarPage{}, errors.New("invalid Google Calendar list request")
	}
	query := url.Values{}
	query.Set("maxResults", strconv.Itoa(limit))
	query.Set("minAccessRole", "reader")
	query.Set("showDeleted", "false")
	query.Set("showHidden", "false")
	if pageToken != "" {
		query.Set("pageToken", pageToken)
	}
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, "/users/me/calendarList", query, nil, "list Google calendars")
	if err != nil {
		return composio.GoogleCalendarPage{}, err
	}
	return composio.DecodeGoogleCalendarList(body)
}

// ListEvents lists expanded Google Calendar events in [start, end).
func (c *Client) ListEvents(ctx context.Context, upstreamID, calendarID, pageToken string, start, end time.Time, limit int) (composio.GoogleCalendarEventPage, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return composio.GoogleCalendarEventPage{}, err
	}
	if limit < 1 || limit > 2500 || !start.Before(end) {
		return composio.GoogleCalendarEventPage{}, errors.New("invalid Google Calendar event request")
	}
	query := url.Values{}
	query.Set("maxResults", strconv.Itoa(limit))
	query.Set("timeMin", start.UTC().Format(time.RFC3339))
	query.Set("timeMax", end.UTC().Format(time.RFC3339))
	query.Set("singleEvents", "true")
	query.Set("showDeleted", "true")
	query.Set("orderBy", "startTime")
	if pageToken != "" {
		query.Set("pageToken", pageToken)
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events"
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, endpoint, query, nil, "list Google Calendar events")
	if err != nil {
		return composio.GoogleCalendarEventPage{}, err
	}
	return composio.DecodeGoogleCalendarEvents(body)
}

// ListChanges reads one incremental page of Google Calendar event changes since
// updatedMin. An HTTP 400 response with a non-empty pageToken returns
// composio.ErrCalendarPageTokenInvalid.
func (c *Client) ListChanges(ctx context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, "", err
	}
	query := url.Values{}
	query.Set("maxResults", "50")
	query.Set("singleEvents", "true")
	query.Set("showDeleted", "true")
	if !updatedMin.IsZero() {
		query.Set("updatedMin", updatedMin.UTC().Format(time.RFC3339))
	}
	if pageToken != "" {
		query.Set("pageToken", pageToken)
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events"
	status, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, endpoint, query, nil, "list Google Calendar changes")
	if err != nil {
		if pageToken != "" && status == http.StatusBadRequest {
			return nil, "", composio.ErrCalendarPageTokenInvalid
		}
		return nil, "", err
	}
	return composio.DecodeGoogleCalendarChanges(body, pageToken)
}

// ListCalendarsRaw calls GET /users/me/calendarList and returns the decoded
// JSON object with an empty slice for "items" when Google omits it.
func (c *Client) ListCalendarsRaw(ctx context.Context, upstreamID string, query url.Values) (map[string]any, error) {
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, "/users/me/calendarList", query, nil, "list Google calendars")
	if err != nil {
		return nil, err
	}
	parsed, err := decodeJSONObject(body, "list Google calendars")
	if err != nil {
		return nil, err
	}
	if parsed["items"] == nil {
		parsed["items"] = []any{}
	}
	return parsed, nil
}

// GetCalendarRaw calls GET /users/me/calendarList/{calendarID} and returns the
// decoded JSON object.
func (c *Client) GetCalendarRaw(ctx context.Context, upstreamID, calendarID string) (map[string]any, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, err
	}
	endpoint := "/users/me/calendarList/" + url.PathEscape(calendarID)
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, endpoint, nil, nil, "get Google calendar")
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(body, "get Google calendar")
}

// ListEventsRaw calls GET /calendars/{calendarID}/events and returns the
// decoded JSON object with an empty slice for "items" when Google omits it.
func (c *Client) ListEventsRaw(ctx context.Context, upstreamID, calendarID string, query url.Values) (map[string]any, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, err
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events"
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, endpoint, query, nil, "list Google Calendar events")
	if err != nil {
		return nil, err
	}
	parsed, err := decodeJSONObject(body, "list Google Calendar events")
	if err != nil {
		return nil, err
	}
	if parsed["items"] == nil {
		parsed["items"] = []any{}
	}
	return parsed, nil
}

// GetEventRaw calls GET /calendars/{calendarID}/events/{eventID} and returns
// the decoded JSON object.
func (c *Client) GetEventRaw(ctx context.Context, upstreamID, calendarID, eventID string, query url.Values) (map[string]any, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, err
	}
	if err := ValidatePathSegment(eventID); err != nil {
		return nil, err
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID)
	_, body, err := c.doRaw(ctx, upstreamID, http.MethodGet, endpoint, query, nil, "get Google Calendar event")
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(body, "get Google Calendar event")
}

// FreeBusyQueryRaw calls POST /freeBusy and returns the decoded JSON object.
func (c *Client) FreeBusyQueryRaw(ctx context.Context, upstreamID string, body map[string]any) (map[string]any, error) {
	_, rawBody, err := c.doRaw(ctx, upstreamID, http.MethodPost, "/freeBusy", nil, body, "query Google Calendar freebusy")
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(rawBody, "query Google Calendar freebusy")
}

// CreateEventRaw calls POST /calendars/{calendarID}/events and returns the
// decoded JSON object.
func (c *Client) CreateEventRaw(ctx context.Context, upstreamID, calendarID string, query url.Values, body map[string]any) (map[string]any, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, err
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events"
	_, rawBody, err := c.doRaw(ctx, upstreamID, http.MethodPost, endpoint, query, body, "create Google Calendar event")
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(rawBody, "create Google Calendar event")
}

// PatchEventRaw calls PATCH /calendars/{calendarID}/events/{eventID} and
// returns the decoded JSON object.
func (c *Client) PatchEventRaw(ctx context.Context, upstreamID, calendarID, eventID string, query url.Values, body map[string]any) (map[string]any, error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return nil, err
	}
	if err := ValidatePathSegment(eventID); err != nil {
		return nil, err
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID)
	_, rawBody, err := c.doRaw(ctx, upstreamID, http.MethodPatch, endpoint, query, body, "patch Google Calendar event")
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(rawBody, "patch Google Calendar event")
}

// DeleteEventRaw calls DELETE /calendars/{calendarID}/events/{eventID},
// accepting HTTP 200 or 204 responses.
func (c *Client) DeleteEventRaw(ctx context.Context, upstreamID, calendarID, eventID string, query url.Values) error {
	if err := ValidatePathSegment(calendarID); err != nil {
		return err
	}
	if err := ValidatePathSegment(eventID); err != nil {
		return err
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events/" + url.PathEscape(eventID)
	_, _, err := c.doRaw(ctx, upstreamID, http.MethodDelete, endpoint, query, nil, "delete Google Calendar event")
	return err
}

// DoEventRequestRaw executes one Google Calendar event REST request (GET, POST,
// PUT, PATCH, or DELETE) and returns its HTTP status code, parsed JSON object
// on 2xx (nil for 204/empty bodies), and any error.
func (c *Client) DoEventRequestRaw(ctx context.Context, upstreamID, method, calendarID, eventID string, query url.Values, body map[string]any) (statusCode int, parsed map[string]any, err error) {
	if err := ValidatePathSegment(calendarID); err != nil {
		return 0, nil, err
	}
	normalizedMethod := strings.ToUpper(strings.TrimSpace(method))
	switch normalizedMethod {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return 0, nil, fmt.Errorf("unsupported Google Calendar event method %q", method)
	}
	endpoint := "/calendars/" + url.PathEscape(calendarID) + "/events"
	if eventID != "" {
		if normalizedMethod == http.MethodPost {
			return 0, nil, errors.New("google calendar event ID is not allowed for POST")
		}
		if err := ValidatePathSegment(eventID); err != nil {
			return 0, nil, err
		}
		endpoint += "/" + url.PathEscape(eventID)
	} else if normalizedMethod == http.MethodPut || normalizedMethod == http.MethodPatch || normalizedMethod == http.MethodDelete {
		return 0, nil, errors.New("google calendar event ID is required")
	}
	status, rawBody, err := c.doRaw(ctx, upstreamID, normalizedMethod, endpoint, query, body, "execute Google Calendar event request")
	if err != nil {
		return status, nil, err
	}
	if status == http.StatusNoContent || len(bytes.TrimSpace(rawBody)) == 0 {
		return status, nil, nil
	}
	parsed, err = decodeJSONObject(rawBody, "execute Google Calendar event request")
	if err != nil {
		return status, nil, err
	}
	return status, parsed, nil
}

func (c *Client) doRaw(ctx context.Context, upstreamID, method, endpoint string, query url.Values, body map[string]any, operation string) (int, []byte, error) {
	if c == nil || c.tokens == nil || !c.tokens.Configured() {
		return 0, nil, googleauth.ErrNotConfigured
	}
	var encodedBody []byte
	if body != nil {
		var err error
		encodedBody, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	requestURL := c.baseURL + endpoint
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}

	if err := composio.AuthorizeRequest(ctx); err != nil {
		return 0, nil, err
	}
	token, err := c.tokens.AccessToken(ctx, upstreamID)
	if err != nil {
		return 0, nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := composio.AuthorizeRequest(ctx); err != nil {
				return 0, nil, err
			}
		}
		var bodyReader io.Reader
		if encodedBody != nil {
			bodyReader = bytes.NewReader(encodedBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, requestURL, bodyReader)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		if encodedBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			c.logger.Warn("google_calendar.request_failed", "operation", operation)
			return 0, nil, fmt.Errorf("google calendar %s request failed", operation)
		}
		respBody, readErr := readBoundedBody(resp.Body, c.maxResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			if errors.Is(readErr, googleauth.ErrResponseTooLarge) {
				return resp.StatusCode, nil, googleauth.ErrResponseTooLarge
			}
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return resp.StatusCode, nil, fmt.Errorf("google calendar %s response read failed", operation)
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			refreshed, refreshErr := c.tokens.ForceRefresh(ctx, upstreamID, token)
			if refreshErr == nil && refreshed != "" {
				// HTTP 401 rejected authentication before side effects ran, so
				// a single transparent retry with a fresh token is safe.
				token = refreshed
				continue
			}
			if refreshErr != nil {
				if ctx.Err() != nil {
					return 0, nil, ctx.Err()
				}
				var rateErr *googleauth.RateLimitError
				if errors.As(refreshErr, &rateErr) {
					return http.StatusTooManyRequests, nil, rateErr
				}
				if !googleauth.IsAuthFailure(refreshErr) {
					// Preserve transient refresh outages (5xx, transport, DB,
					// oversized response) so callers retry rather than expiring
					// a healthy connection.
					status, _ := googleauth.ErrorStatus(refreshErr)
					return status, nil, refreshErr
				}
			}
			reason, msg := parseGoogleAPIError(respBody)
			c.logger.Warn("google_calendar.auth_failed", "operation", operation, "status_code", resp.StatusCode, "reason", reason)
			return http.StatusUnauthorized, nil, &googleauth.APIError{
				Operation:  operation,
				StatusCode: http.StatusUnauthorized,
				OAuthError: reason,
				Message:    msg,
				Err:        googleauth.ErrAuthFailed,
			}
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.StatusCode, respBody, nil
		}

		return resp.StatusCode, nil, c.classifyHTTPError(resp.StatusCode, resp.Header.Get("Retry-After"), respBody, operation)
	}

	return http.StatusUnauthorized, nil, &googleauth.APIError{
		Operation:  operation,
		StatusCode: http.StatusUnauthorized,
		Err:        googleauth.ErrAuthFailed,
	}
}

func (c *Client) classifyHTTPError(statusCode int, retryAfterHeader string, body []byte, operation string) error {
	reason, msg := parseGoogleAPIError(body)
	if statusCode == http.StatusTooManyRequests {
		return &googleauth.RateLimitError{
			Operation:  operation,
			RetryAfter: parseRetryAfter(c.now().UTC(), retryAfterHeader, c.maxRetryAfter),
		}
	}
	if statusCode == http.StatusForbidden && (reason == "rateLimitExceeded" || reason == "userRateLimitExceeded") {
		return &googleauth.RateLimitError{
			Operation:  operation,
			RetryAfter: parseRetryAfter(c.now().UTC(), retryAfterHeader, c.maxRetryAfter),
		}
	}
	apiErr := &googleauth.APIError{
		Operation:  operation,
		StatusCode: statusCode,
		OAuthError: reason,
		Message:    msg,
	}
	if statusCode == http.StatusUnauthorized || (statusCode == http.StatusForbidden && reason == "insufficientPermissions") {
		apiErr.Err = googleauth.ErrAuthFailed
	}
	c.logger.Warn("google_calendar.http_error",
		"operation", operation,
		"status_code", statusCode,
		"reason", reason,
	)
	return apiErr
}

func decodeJSONObject(body []byte, operation string) (map[string]any, error) {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return nil, fmt.Errorf("google calendar %s returned an invalid response", operation)
	}
	return parsed, nil
}

func readBoundedBody(reader io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = defaultMaxResponseBytes
	}
	bounded := io.LimitReader(reader, limit+1)
	data, err := io.ReadAll(bounded)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, googleauth.ErrResponseTooLarge
	}
	return data, nil
}

func parseGoogleAPIError(body []byte) (reason, message string) {
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", ""
	}
	for _, entry := range payload.Error.Errors {
		if sanitized := sanitizeReason(entry.Reason); sanitized != "" {
			reason = sanitized
			break
		}
	}
	rawMessage := payload.Error.Message
	if rawMessage == "" && len(payload.Error.Errors) > 0 {
		rawMessage = payload.Error.Errors[0].Message
	}
	return reason, sanitizeMessage(rawMessage)
}

func sanitizeReason(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
			if b.Len() >= 64 {
				break
			}
		}
	}
	return b.String()
}

func sanitizeMessage(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		count++
		if count >= maxErrorMessageRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func parseRetryAfter(now time.Time, value string, maximum time.Duration) time.Duration {
	limit := func(d time.Duration) time.Duration {
		if maximum <= 0 {
			return d
		}
		return min(d, maximum)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return limit(time.Second)
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		return limit(time.Duration(seconds) * time.Second)
	}
	if retryAt, err := http.ParseTime(value); err == nil {
		if !retryAt.After(now) {
			return 0
		}
		return limit(retryAt.Sub(now))
	}
	return limit(time.Second)
}
