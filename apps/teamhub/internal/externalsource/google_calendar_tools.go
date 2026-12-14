package externalsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
	idgen "github.com/simplexai-labs/linger/apps/teamhub/internal/ids"
)

// GoogleCalendarToolVersion is the pinned version TeamHub serves for native
// Google Calendar tools, matching teamhub-cli and voicelive connector pins.
const GoogleCalendarToolVersion = "20261010_00"

// Native Google Calendar tool slugs served directly against Google Calendar v3.
const (
	GoogleCalendarListCalendars = "GOOGLECALENDAR_LIST_CALENDARS"
	GoogleCalendarGetCalendar   = "GOOGLECALENDAR_GET_CALENDAR"
	GoogleCalendarEventsList    = "GOOGLECALENDAR_EVENTS_LIST"
	GoogleCalendarEventsGet     = "GOOGLECALENDAR_EVENTS_GET"
	GoogleCalendarFreeBusyQuery = "GOOGLECALENDAR_FREE_BUSY_QUERY"
	GoogleCalendarCreateEvent   = "GOOGLECALENDAR_CREATE_EVENT"
	GoogleCalendarPatchEvent    = "GOOGLECALENDAR_PATCH_EVENT"
	GoogleCalendarDeleteEvent   = "GOOGLECALENDAR_DELETE_EVENT"
	GoogleCalendarBatchEvents   = "GOOGLECALENDAR_BATCH_EVENTS"
)

const maxGoogleCalendarBatchOps = 50

type googleCalendarToolDef struct {
	slug        string
	name        string
	description string
	readOnly    bool
	destructive bool
	parameters  map[string]any
}

func googleBoolPtr(v bool) *bool { return &v }

var (
	gcalCalendarIDSchema = map[string]any{"type": "string", "minLength": 1, "maxLength": 1024}
	gcalEventIDSchema    = map[string]any{"type": "string", "minLength": 1, "maxLength": 1024}
	gcalSendUpdatesProp  = map[string]any{"type": "string", "enum": []any{"all", "externalOnly", "none"}}
	gcalEventTimeSchema  = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"dateTime": map[string]any{"type": "string", "minLength": 1},
			"date":     map[string]any{"type": "string", "minLength": 1},
			"timeZone": map[string]any{"type": "string", "minLength": 1},
		},
	}
	gcalAttendeesSchema = map[string]any{
		"type":     "array",
		"maxItems": 100,
		"items": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string", "minLength": 3, "maxLength": 320},
				map[string]any{
					"type":     "object",
					"required": []string{"email"},
					"properties": map[string]any{
						"email":          map[string]any{"type": "string", "minLength": 3, "maxLength": 320},
						"displayName":    map[string]any{"type": "string"},
						"optional":       map[string]any{"type": "boolean"},
						"responseStatus": map[string]any{"type": "string"},
					},
				},
			},
		},
	}
	gcalBatchOpSchema = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"method"},
		"properties": map[string]any{
			"op_id": map[string]any{"type": "string", "maxLength": 128},
			"method": map[string]any{
				"type": "string",
				"enum": []any{"GET", "POST", "PUT", "PATCH", "DELETE", "get", "post", "put", "patch", "delete"},
			},
			"calendar_id":  gcalCalendarIDSchema,
			"calendarId":   gcalCalendarIDSchema,
			"event_id":     gcalEventIDSchema,
			"eventId":      gcalEventIDSchema,
			"query_params": map[string]any{"type": "object"},
			"body":         map[string]any{"type": "object"},
		},
	}
)

var googleCalendarToolDefs = []googleCalendarToolDef{
	{
		slug:        GoogleCalendarEventsList,
		name:        "List Google Calendar events",
		description: "List or search events on a Google Calendar within a time range.",
		readOnly:    true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"calendarId":    gcalCalendarIDSchema,
				"calendar_id":   gcalCalendarIDSchema,
				"maxResults":    map[string]any{"type": "integer", "minimum": 1, "maximum": 2500},
				"max_results":   map[string]any{"type": "integer", "minimum": 1, "maximum": 2500},
				"pageToken":     map[string]any{"type": "string", "minLength": 1},
				"page_token":    map[string]any{"type": "string", "minLength": 1},
				"timeMin":       map[string]any{"type": "string", "minLength": 1},
				"time_min":      map[string]any{"type": "string", "minLength": 1},
				"timeMax":       map[string]any{"type": "string", "minLength": 1},
				"time_max":      map[string]any{"type": "string", "minLength": 1},
				"query":         map[string]any{"type": "string", "maxLength": 1000},
				"q":             map[string]any{"type": "string", "maxLength": 1000},
				"singleEvents":  map[string]any{"type": "boolean"},
				"single_events": map[string]any{"type": "boolean"},
				"orderBy":       map[string]any{"type": "string", "enum": []any{"startTime", "updated"}},
				"order_by":      map[string]any{"type": "string", "enum": []any{"startTime", "updated"}},
				"showDeleted":   map[string]any{"type": "boolean"},
				"show_deleted":  map[string]any{"type": "boolean"},
				"updatedMin":    map[string]any{"type": "string", "minLength": 1},
				"updated_min":   map[string]any{"type": "string", "minLength": 1},
				"timeZone":      map[string]any{"type": "string", "minLength": 1},
				"time_zone":     map[string]any{"type": "string", "minLength": 1},
			},
		},
	},
	{
		slug:        GoogleCalendarEventsGet,
		name:        "Get Google Calendar event",
		description: "Retrieve full details, attendees, and meeting link for one Google Calendar event.",
		readOnly:    true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"anyOf": []any{
				map[string]any{"required": []string{"event_id"}},
				map[string]any{"required": []string{"eventId"}},
			},
			"properties": map[string]any{
				"calendar_id":   gcalCalendarIDSchema,
				"calendarId":    gcalCalendarIDSchema,
				"event_id":      gcalEventIDSchema,
				"eventId":       gcalEventIDSchema,
				"time_zone":     map[string]any{"type": "string", "minLength": 1},
				"timeZone":      map[string]any{"type": "string", "minLength": 1},
				"max_attendees": map[string]any{"type": "integer", "minimum": 1},
				"maxAttendees":  map[string]any{"type": "integer", "minimum": 1},
			},
		},
	},
	{
		slug:        GoogleCalendarFreeBusyQuery,
		name:        "Query Google Calendar free/busy",
		description: "Check free and busy availability across one or more Google Calendars.",
		readOnly:    true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"allOf": []any{
				map[string]any{"anyOf": []any{
					map[string]any{"required": []string{"timeMin"}},
					map[string]any{"required": []string{"time_min"}},
				}},
				map[string]any{"anyOf": []any{
					map[string]any{"required": []string{"timeMax"}},
					map[string]any{"required": []string{"time_max"}},
				}},
				map[string]any{"required": []string{"items"}},
			},
			"properties": map[string]any{
				"timeMin":  map[string]any{"type": "string", "minLength": 1},
				"time_min": map[string]any{"type": "string", "minLength": 1},
				"timeMax":  map[string]any{"type": "string", "minLength": 1},
				"time_max": map[string]any{"type": "string", "minLength": 1},
				"items": map[string]any{
					"type":     "array",
					"minItems": 1,
					"maxItems": 50,
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"id"},
						"properties": map[string]any{
							"id": gcalCalendarIDSchema,
						},
					},
				},
				"timeZone":               map[string]any{"type": "string", "minLength": 1},
				"time_zone":              map[string]any{"type": "string", "minLength": 1},
				"calendarExpansionMax":   map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				"calendar_expansion_max": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				"groupExpansionMax":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"group_expansion_max":    map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
			},
		},
	},
	{
		slug:        GoogleCalendarListCalendars,
		name:        "List Google Calendars",
		description: "List calendars available in the connected Google Calendar account.",
		readOnly:    true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"max_results":     map[string]any{"type": "integer", "minimum": 1, "maximum": 250},
				"maxResults":      map[string]any{"type": "integer", "minimum": 1, "maximum": 250},
				"page_token":      map[string]any{"type": "string", "minLength": 1},
				"pageToken":       map[string]any{"type": "string", "minLength": 1},
				"show_deleted":    map[string]any{"type": "boolean"},
				"showDeleted":     map[string]any{"type": "boolean"},
				"show_hidden":     map[string]any{"type": "boolean"},
				"showHidden":      map[string]any{"type": "boolean"},
				"min_access_role": map[string]any{"type": "string", "enum": []any{"freeBusyReader", "owner", "reader", "writer"}},
				"minAccessRole":   map[string]any{"type": "string", "enum": []any{"freeBusyReader", "owner", "reader", "writer"}},
			},
		},
	},
	{
		slug:        GoogleCalendarGetCalendar,
		name:        "Get Google Calendar",
		description: "Retrieve metadata and time zone for a Google Calendar.",
		readOnly:    true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"calendar_id": gcalCalendarIDSchema,
				"calendarId":  gcalCalendarIDSchema,
			},
		},
	},
	{
		slug:        GoogleCalendarCreateEvent,
		name:        "Create Google Calendar event",
		description: "Create a new event or meeting on a Google Calendar with optional attendees and Google Meet link.",
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"allOf": []any{
				map[string]any{"anyOf": []any{
					map[string]any{"required": []string{"start_datetime"}},
					map[string]any{"required": []string{"start"}},
				}},
				map[string]any{"anyOf": []any{
					map[string]any{"required": []string{"end_datetime"}},
					map[string]any{"required": []string{"end"}},
				}},
			},
			"properties": map[string]any{
				"calendar_id":                 gcalCalendarIDSchema,
				"calendarId":                  gcalCalendarIDSchema,
				"summary":                     map[string]any{"type": "string", "maxLength": 1024},
				"start_datetime":              map[string]any{"type": "string", "minLength": 1},
				"end_datetime":                map[string]any{"type": "string", "minLength": 1},
				"start":                       gcalEventTimeSchema,
				"end":                         gcalEventTimeSchema,
				"timezone":                    map[string]any{"type": "string", "minLength": 1},
				"time_zone":                   map[string]any{"type": "string", "minLength": 1},
				"timeZone":                    map[string]any{"type": "string", "minLength": 1},
				"attendees":                   gcalAttendeesSchema,
				"description":                 map[string]any{"type": "string"},
				"location":                    map[string]any{"type": "string", "maxLength": 1024},
				"create_meeting_room":         map[string]any{"type": "boolean"},
				"send_updates":                gcalSendUpdatesProp,
				"sendUpdates":                 gcalSendUpdatesProp,
				"exclude_organizer":           map[string]any{"type": "boolean"},
				"transparency":                map[string]any{"type": "string", "enum": []any{"opaque", "transparent"}},
				"visibility":                  map[string]any{"type": "string", "enum": []any{"default", "public", "private", "confidential"}},
				"recurrence":                  map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}},
				"guests_can_invite_others":    map[string]any{"type": "boolean"},
				"guestsCanInviteOthers":       map[string]any{"type": "boolean"},
				"guests_can_modify":           map[string]any{"type": "boolean"},
				"guestsCanModify":             map[string]any{"type": "boolean"},
				"guests_can_see_other_guests": map[string]any{"type": "boolean"},
				"guestsCanSeeOtherGuests":     map[string]any{"type": "boolean"},
			},
		},
	},
	{
		slug:        GoogleCalendarPatchEvent,
		name:        "Update Google Calendar event",
		description: "Partially update fields such as title, time, location, description, or attendees on a Google Calendar event.",
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"anyOf": []any{
				map[string]any{"required": []string{"event_id"}},
				map[string]any{"required": []string{"eventId"}},
			},
			"properties": map[string]any{
				"calendar_id":                 gcalCalendarIDSchema,
				"calendarId":                  gcalCalendarIDSchema,
				"event_id":                    gcalEventIDSchema,
				"eventId":                     gcalEventIDSchema,
				"summary":                     map[string]any{"type": "string", "maxLength": 1024},
				"location":                    map[string]any{"type": "string", "maxLength": 1024},
				"description":                 map[string]any{"type": "string"},
				"start_time":                  map[string]any{"type": "string", "minLength": 1},
				"start_datetime":              map[string]any{"type": "string", "minLength": 1},
				"start":                       gcalEventTimeSchema,
				"end_time":                    map[string]any{"type": "string", "minLength": 1},
				"end_datetime":                map[string]any{"type": "string", "minLength": 1},
				"end":                         gcalEventTimeSchema,
				"timezone":                    map[string]any{"type": "string", "minLength": 1},
				"time_zone":                   map[string]any{"type": "string", "minLength": 1},
				"timeZone":                    map[string]any{"type": "string", "minLength": 1},
				"attendees":                   gcalAttendeesSchema,
				"send_updates":                gcalSendUpdatesProp,
				"sendUpdates":                 gcalSendUpdatesProp,
				"transparency":                map[string]any{"type": "string", "enum": []any{"opaque", "transparent"}},
				"visibility":                  map[string]any{"type": "string", "enum": []any{"default", "public", "private", "confidential"}},
				"recurrence":                  map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}},
				"guests_can_invite_others":    map[string]any{"type": "boolean"},
				"guestsCanInviteOthers":       map[string]any{"type": "boolean"},
				"guests_can_modify":           map[string]any{"type": "boolean"},
				"guestsCanModify":             map[string]any{"type": "boolean"},
				"guests_can_see_other_guests": map[string]any{"type": "boolean"},
				"guestsCanSeeOtherGuests":     map[string]any{"type": "boolean"},
			},
		},
	},
	{
		slug:        GoogleCalendarDeleteEvent,
		name:        "Delete Google Calendar event",
		description: "Delete or cancel an event on a Google Calendar.",
		destructive: true,
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"anyOf": []any{
				map[string]any{"required": []string{"event_id"}},
				map[string]any{"required": []string{"eventId"}},
			},
			"properties": map[string]any{
				"calendar_id":  gcalCalendarIDSchema,
				"calendarId":   gcalCalendarIDSchema,
				"event_id":     gcalEventIDSchema,
				"eventId":      gcalEventIDSchema,
				"send_updates": gcalSendUpdatesProp,
				"sendUpdates":  gcalSendUpdatesProp,
			},
		},
	},
	{
		slug:        GoogleCalendarBatchEvents,
		name:        "Batch Google Calendar events",
		description: "Execute a batch of Google Calendar event operations (GET, POST, PUT, PATCH, DELETE).",
		parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"anyOf": []any{
				map[string]any{"required": []string{"operations"}},
				map[string]any{"required": []string{"requests"}},
			},
			"properties": map[string]any{
				"operations": map[string]any{"type": "array", "minItems": 1, "maxItems": maxGoogleCalendarBatchOps, "items": gcalBatchOpSchema},
				"requests":   map[string]any{"type": "array", "minItems": 1, "maxItems": maxGoogleCalendarBatchOps, "items": gcalBatchOpSchema},
				"fail_fast":  map[string]any{"type": "boolean"},
			},
		},
	},
}

var googleCalendarToolsBySlug = func() map[string]googleCalendarToolDef {
	index := make(map[string]googleCalendarToolDef, len(googleCalendarToolDefs))
	for _, def := range googleCalendarToolDefs {
		index[def.slug] = def
	}
	return index
}()

func (d googleCalendarToolDef) composioTool() composio.Tool {
	tool := composio.Tool{
		Slug:            d.slug,
		Name:            d.name,
		Description:     d.description,
		InputParameters: d.parameters,
		Version:         GoogleCalendarToolVersion,
		Annotations: &composio.ToolAnnotations{
			ReadOnlyHint:    googleBoolPtr(d.readOnly),
			DestructiveHint: googleBoolPtr(d.destructive),
		},
	}
	tool.Toolkit.Slug = googleCalendarToolkit
	return tool
}

// GoogleCalendarTools serves native Google Calendar tools to Agents through the
// same admission, confirmation, and audit flow as Composio tools.
type GoogleCalendarTools struct {
	service *Service
}

// GoogleCalendarTools returns the native Google Calendar tool provider.
func (s *Service) GoogleCalendarTools() GoogleCalendarTools {
	return GoogleCalendarTools{service: s}
}

// Toolkit returns the toolkit slug Google Calendar connections record.
func (GoogleCalendarTools) Toolkit() string { return googleCalendarToolkit }

// Owns reports whether slug is one of the native Google Calendar tools.
func (GoogleCalendarTools) Owns(slug string) bool {
	_, ok := googleCalendarToolsBySlug[slug]
	return ok
}

// OwnsUpstream reports whether upstreamID belongs to a native Google OAuth
// connection rather than a legacy Composio connection.
func (t GoogleCalendarTools) OwnsUpstream(ctx context.Context, upstreamID string) (bool, error) {
	if t.service == nil {
		return false, nil
	}
	return t.service.isNativeGoogleUpstream(ctx, upstreamID)
}

// GetTool describes one native Google Calendar tool at its pinned version.
func (GoogleCalendarTools) GetTool(_ context.Context, slug, _ string) (composio.Tool, error) {
	def, ok := googleCalendarToolsBySlug[slug]
	if !ok {
		return composio.Tool{}, ErrNotFound
	}
	return def.composioTool(), nil
}

// SearchTools returns native Google Calendar tools matching req.Query in
// deterministic order, ranked by token matches.
func (t GoogleCalendarTools) SearchTools(_ context.Context, req composio.ToolSearchRequest) ([]composio.Tool, error) {
	if !t.service.GoogleConfigured() {
		return nil, ErrUnavailable
	}
	tokens := tokenizeToolQuery(req.Query)
	type scoredTool struct {
		tool  composio.Tool
		score int
	}
	matched := make([]scoredTool, 0, len(googleCalendarToolDefs))
	for _, def := range googleCalendarToolDefs {
		if len(tokens) == 0 {
			matched = append(matched, scoredTool{tool: def.composioTool(), score: 1})
			continue
		}
		haystack := strings.ToLower(def.slug + " " + strings.ReplaceAll(def.slug, "_", " ") + " " + def.name + " " + def.description)
		score := 0
		for _, token := range tokens {
			if strings.Contains(haystack, token) {
				score++
			}
		}
		if score > 0 {
			matched = append(matched, scoredTool{tool: def.composioTool(), score: score})
		}
	}
	if len(tokens) > 0 {
		sort.SliceStable(matched, func(i, j int) bool {
			return matched[i].score > matched[j].score
		})
	}
	limit := len(matched)
	if req.Limit > 0 && req.Limit < limit {
		limit = req.Limit
	}
	tools := make([]composio.Tool, 0, limit)
	for _, item := range matched[:limit] {
		tools = append(tools, item.tool)
	}
	return tools, nil
}

// ConnectionStatus reports the live status of a native Google Calendar upstream.
func (t GoogleCalendarTools) ConnectionStatus(ctx context.Context, upstreamID string) (composio.ConnectionStatus, error) {
	report, err := googleConnection{service: t.service, appKey: GoogleCalendarAppKey}.Status(ctx, upstreamID)
	return report.Status, err
}

// ExecuteTool validates arguments and executes one native Google Calendar tool
// directly against Google Calendar v3.
func (t GoogleCalendarTools) ExecuteTool(ctx context.Context, upstreamID, slug, version string, arguments map[string]any) (composio.ToolExecution, error) {
	if !t.Owns(slug) || version != GoogleCalendarToolVersion {
		return composio.ToolExecution{}, ErrNotFound
	}
	if !t.service.GoogleConfigured() {
		return composio.ToolExecution{}, ErrUnavailable
	}
	call := googleCalendarCall{
		client:     t.service.google.calendar,
		upstreamID: upstreamID,
		args:       arguments,
	}
	data, err := call.run(ctx, slug)
	var apiErr *googleauth.APIError
	switch {
	case err == nil:
		return composio.ToolExecution{Successful: true, Data: data}, nil
	case errors.Is(err, ErrInvalid):
		return composio.ToolExecution{}, err
	case googleauth.IsAuthFailure(err):
		return composio.ToolExecution{}, errors.Join(ErrNotActive, err)
	case errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 &&
		apiErr.StatusCode != http.StatusUnauthorized && apiErr.StatusCode != http.StatusTooManyRequests:
		return refusal(googleCalendarRefusalMessage(apiErr)), nil
	default:
		return composio.ToolExecution{}, err
	}
}

func googleCalendarRefusalMessage(apiErr *googleauth.APIError) string {
	if apiErr.Message != "" {
		return fmt.Sprintf("Google Calendar refused the call (HTTP %d): %s", apiErr.StatusCode, apiErr.Message)
	}
	return fmt.Sprintf("Google Calendar refused the call (HTTP %d)", apiErr.StatusCode)
}

func tokenizeToolQuery(query string) []string {
	raw := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(query)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, token := range raw {
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		tokens = append(tokens, token)
	}
	return tokens
}

type googleCalendarCall struct {
	client     *googlecalendar.Client
	upstreamID string
	args       map[string]any
}

func (c googleCalendarCall) run(ctx context.Context, slug string) (map[string]any, error) {
	switch slug {
	case GoogleCalendarListCalendars:
		return c.listCalendars(ctx)
	case GoogleCalendarGetCalendar:
		return c.getCalendar(ctx)
	case GoogleCalendarEventsList:
		return c.listEvents(ctx)
	case GoogleCalendarEventsGet:
		return c.getEvent(ctx)
	case GoogleCalendarFreeBusyQuery:
		return c.freeBusyQuery(ctx)
	case GoogleCalendarCreateEvent:
		return c.createEvent(ctx)
	case GoogleCalendarPatchEvent:
		return c.patchEvent(ctx)
	case GoogleCalendarDeleteEvent:
		return c.deleteEvent(ctx)
	case GoogleCalendarBatchEvents:
		return c.batchEvents(ctx)
	default:
		return nil, ErrNotFound
	}
}

func (c googleCalendarCall) calendarID() (string, error) {
	id, present, err := optionalStringArg(c.args, "calendar_id", "calendarId")
	if err != nil {
		return "", err
	}
	if !present || id == "" {
		return "primary", nil
	}
	if err := googlecalendar.ValidatePathSegment(id); err != nil {
		return "", errors.Join(ErrInvalid, err)
	}
	return strings.TrimSpace(id), nil
}

func (c googleCalendarCall) requiredEventID() (string, error) {
	id, present, err := optionalStringArg(c.args, "event_id", "eventId")
	if err != nil {
		return "", err
	}
	if !present || strings.TrimSpace(id) == "" {
		return "", errors.Join(ErrInvalid, errors.New("event_id is required"))
	}
	if err := googlecalendar.ValidatePathSegment(id); err != nil {
		return "", errors.Join(ErrInvalid, err)
	}
	return strings.TrimSpace(id), nil
}

func (c googleCalendarCall) sendUpdatesQuery() (url.Values, error) {
	query := url.Values{}
	updates, present, err := optionalStringArg(c.args, "send_updates", "sendUpdates")
	if err != nil {
		return nil, err
	}
	if present {
		updates = strings.TrimSpace(updates)
		if updates != "" {
			switch updates {
			case "all", "externalOnly", "none":
				query.Set("sendUpdates", updates)
			default:
				return nil, errors.Join(ErrInvalid, errors.New("invalid send_updates value"))
			}
		}
	}
	return query, nil
}

func (c googleCalendarCall) listCalendars(ctx context.Context) (map[string]any, error) {
	query := url.Values{}
	if maxResults, ok, err := optionalIntArg(c.args, "max_results", "maxResults"); err != nil {
		return nil, err
	} else if ok {
		if maxResults < 1 || maxResults > 250 {
			return nil, errors.Join(ErrInvalid, errors.New("max_results must be between 1 and 250"))
		}
		query.Set("maxResults", strconv.Itoa(maxResults))
	}
	if token, ok, err := optionalStringArg(c.args, "page_token", "pageToken"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(token) != "" {
		query.Set("pageToken", strings.TrimSpace(token))
	}
	if showDeleted, ok, err := optionalBoolArg(c.args, "show_deleted", "showDeleted"); err != nil {
		return nil, err
	} else if ok {
		query.Set("showDeleted", strconv.FormatBool(showDeleted))
	}
	if showHidden, ok, err := optionalBoolArg(c.args, "show_hidden", "showHidden"); err != nil {
		return nil, err
	} else if ok {
		query.Set("showHidden", strconv.FormatBool(showHidden))
	}
	if role, ok, err := optionalStringArg(c.args, "min_access_role", "minAccessRole"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(role) != "" {
		role = strings.TrimSpace(role)
		switch role {
		case "freeBusyReader", "owner", "reader", "writer":
			query.Set("minAccessRole", role)
		default:
			return nil, errors.Join(ErrInvalid, errors.New("invalid min_access_role value"))
		}
	}
	return c.client.ListCalendarsRaw(ctx, c.upstreamID, query)
}

func (c googleCalendarCall) getCalendar(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	return c.client.GetCalendarRaw(ctx, c.upstreamID, calendarID)
}

func (c googleCalendarCall) listEvents(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if maxResults, ok, err := optionalIntArg(c.args, "maxResults", "max_results"); err != nil {
		return nil, err
	} else if ok {
		if maxResults < 1 || maxResults > 2500 {
			return nil, errors.Join(ErrInvalid, errors.New("maxResults must be between 1 and 2500"))
		}
		query.Set("maxResults", strconv.Itoa(maxResults))
	}
	for _, pair := range []struct {
		param string
		keys  []string
	}{
		{"pageToken", []string{"pageToken", "page_token"}},
		{"timeMin", []string{"timeMin", "time_min"}},
		{"timeMax", []string{"timeMax", "time_max"}},
		{"q", []string{"query", "q"}},
		{"updatedMin", []string{"updatedMin", "updated_min"}},
		{"timeZone", []string{"timeZone", "time_zone"}},
	} {
		if val, ok, err := optionalStringArg(c.args, pair.keys...); err != nil {
			return nil, err
		} else if ok && strings.TrimSpace(val) != "" {
			query.Set(pair.param, strings.TrimSpace(val))
		}
	}
	if singleEvents, ok, err := optionalBoolArg(c.args, "singleEvents", "single_events"); err != nil {
		return nil, err
	} else if ok {
		query.Set("singleEvents", strconv.FormatBool(singleEvents))
	}
	if orderBy, ok, err := optionalStringArg(c.args, "orderBy", "order_by"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(orderBy) != "" {
		orderBy = strings.TrimSpace(orderBy)
		switch orderBy {
		case "startTime", "updated":
			query.Set("orderBy", orderBy)
		default:
			return nil, errors.Join(ErrInvalid, errors.New("invalid orderBy value"))
		}
	}
	if showDeleted, ok, err := optionalBoolArg(c.args, "showDeleted", "show_deleted"); err != nil {
		return nil, err
	} else if ok {
		query.Set("showDeleted", strconv.FormatBool(showDeleted))
	}
	return c.client.ListEventsRaw(ctx, c.upstreamID, calendarID, query)
}

func (c googleCalendarCall) getEvent(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	eventID, err := c.requiredEventID()
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if tz, ok, err := optionalStringArg(c.args, "time_zone", "timeZone"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(tz) != "" {
		query.Set("timeZone", strings.TrimSpace(tz))
	}
	if maxAttendees, ok, err := optionalIntArg(c.args, "max_attendees", "maxAttendees"); err != nil {
		return nil, err
	} else if ok {
		if maxAttendees < 1 {
			return nil, errors.Join(ErrInvalid, errors.New("max_attendees must be at least 1"))
		}
		query.Set("maxAttendees", strconv.Itoa(maxAttendees))
	}
	return c.client.GetEventRaw(ctx, c.upstreamID, calendarID, eventID, query)
}

func (c googleCalendarCall) freeBusyQuery(ctx context.Context) (map[string]any, error) {
	timeMin, okMin, err := optionalStringArg(c.args, "timeMin", "time_min")
	if err != nil {
		return nil, err
	}
	timeMax, okMax, err := optionalStringArg(c.args, "timeMax", "time_max")
	if err != nil {
		return nil, err
	}
	timeMin, timeMax = strings.TrimSpace(timeMin), strings.TrimSpace(timeMax)
	if !okMin || timeMin == "" || !okMax || timeMax == "" {
		return nil, errors.Join(ErrInvalid, errors.New("timeMin and timeMax are required"))
	}
	items, err := parseFreeBusyItems(c.args["items"])
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"timeMin": timeMin,
		"timeMax": timeMax,
		"items":   items,
	}
	if tz, ok, err := optionalStringArg(c.args, "timeZone", "time_zone"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(tz) != "" {
		payload["timeZone"] = strings.TrimSpace(tz)
	}
	if calMax, ok, err := optionalIntArg(c.args, "calendarExpansionMax", "calendar_expansion_max"); err != nil {
		return nil, err
	} else if ok {
		if calMax < 1 || calMax > 50 {
			return nil, errors.Join(ErrInvalid, errors.New("calendarExpansionMax must be between 1 and 50"))
		}
		payload["calendarExpansionMax"] = calMax
	}
	if groupMax, ok, err := optionalIntArg(c.args, "groupExpansionMax", "group_expansion_max"); err != nil {
		return nil, err
	} else if ok {
		if groupMax < 1 || groupMax > 100 {
			return nil, errors.Join(ErrInvalid, errors.New("groupExpansionMax must be between 1 and 100"))
		}
		payload["groupExpansionMax"] = groupMax
	}
	return c.client.FreeBusyQueryRaw(ctx, c.upstreamID, payload)
}

func (c googleCalendarCall) createEvent(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	query, err := c.sendUpdatesQuery()
	if err != nil {
		return nil, err
	}
	tz, _, err := optionalStringArg(c.args, "timezone", "time_zone", "timeZone")
	if err != nil {
		return nil, err
	}
	tz = strings.TrimSpace(tz)

	start, hasStart, err := parseCalendarEventTime(c.args, "start", []string{"start_datetime"}, tz)
	if err != nil {
		return nil, err
	}
	end, hasEnd, err := parseCalendarEventTime(c.args, "end", []string{"end_datetime"}, tz)
	if err != nil {
		return nil, err
	}
	if !hasStart || !hasEnd {
		return nil, errors.Join(ErrInvalid, errors.New("start and end times are required"))
	}
	body := map[string]any{
		"start": start,
		"end":   end,
	}
	if err := c.applyOptionalEventFields(body, false); err != nil {
		return nil, err
	}
	if _, _, err := optionalBoolArg(c.args, "exclude_organizer"); err != nil {
		return nil, err
	}
	if createMeet, ok, err := optionalBoolArg(c.args, "create_meeting_room"); err != nil {
		return nil, err
	} else if ok && createMeet {
		query.Set("conferenceDataVersion", "1")
		body["conferenceData"] = map[string]any{
			"createRequest": map[string]any{
				"requestId": idgen.New("gcal_meet"),
				"conferenceSolutionKey": map[string]any{
					"type": "hangoutsMeet",
				},
			},
		}
	}
	return c.client.CreateEventRaw(ctx, c.upstreamID, calendarID, query, body)
}

func (c googleCalendarCall) patchEvent(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	eventID, err := c.requiredEventID()
	if err != nil {
		return nil, err
	}
	query, err := c.sendUpdatesQuery()
	if err != nil {
		return nil, err
	}
	tz, _, err := optionalStringArg(c.args, "timezone", "time_zone", "timeZone")
	if err != nil {
		return nil, err
	}
	tz = strings.TrimSpace(tz)

	body := map[string]any{}
	if start, ok, err := parseCalendarEventTime(c.args, "start", []string{"start_time", "start_datetime"}, tz); err != nil {
		return nil, err
	} else if ok {
		body["start"] = start
	}
	if end, ok, err := parseCalendarEventTime(c.args, "end", []string{"end_time", "end_datetime"}, tz); err != nil {
		return nil, err
	} else if ok {
		body["end"] = end
	}
	if err := c.applyOptionalEventFields(body, true); err != nil {
		return nil, err
	}
	return c.client.PatchEventRaw(ctx, c.upstreamID, calendarID, eventID, query, body)
}

func (c googleCalendarCall) applyOptionalEventFields(body map[string]any, includeEmptyAttendees bool) error {
	for _, field := range []string{"summary", "description", "location"} {
		if val, ok, err := optionalStringArg(c.args, field); err != nil {
			return err
		} else if ok {
			body[field] = val
		}
	}
	if rawAttendees, exists := c.args["attendees"]; exists && rawAttendees != nil {
		attendees, err := parseCalendarAttendees(rawAttendees)
		if err != nil {
			return err
		}
		if len(attendees) > 0 || includeEmptyAttendees {
			body["attendees"] = attendees
		}
	}
	if transparency, ok, err := optionalStringArg(c.args, "transparency"); err != nil {
		return err
	} else if ok && strings.TrimSpace(transparency) != "" {
		transparency = strings.TrimSpace(transparency)
		switch transparency {
		case "opaque", "transparent":
			body["transparency"] = transparency
		default:
			return errors.Join(ErrInvalid, errors.New("invalid transparency value"))
		}
	}
	if visibility, ok, err := optionalStringArg(c.args, "visibility"); err != nil {
		return err
	} else if ok && strings.TrimSpace(visibility) != "" {
		visibility = strings.TrimSpace(visibility)
		switch visibility {
		case "default", "public", "private", "confidential":
			body["visibility"] = visibility
		default:
			return errors.Join(ErrInvalid, errors.New("invalid visibility value"))
		}
	}
	if rawRecurrence, exists := c.args["recurrence"]; exists && rawRecurrence != nil {
		rules, err := parseStringSliceArg(rawRecurrence)
		if err != nil {
			return err
		}
		body["recurrence"] = rules
	}
	for _, flag := range []struct {
		bodyKey string
		keys    []string
	}{
		{"guestsCanInviteOthers", []string{"guests_can_invite_others", "guestsCanInviteOthers"}},
		{"guestsCanModify", []string{"guests_can_modify", "guestsCanModify"}},
		{"guestsCanSeeOtherGuests", []string{"guests_can_see_other_guests", "guestsCanSeeOtherGuests"}},
	} {
		if val, ok, err := optionalBoolArg(c.args, flag.keys...); err != nil {
			return err
		} else if ok {
			body[flag.bodyKey] = val
		}
	}
	return nil
}

func (c googleCalendarCall) deleteEvent(ctx context.Context) (map[string]any, error) {
	calendarID, err := c.calendarID()
	if err != nil {
		return nil, err
	}
	eventID, err := c.requiredEventID()
	if err != nil {
		return nil, err
	}
	query, err := c.sendUpdatesQuery()
	if err != nil {
		return nil, err
	}
	if err := c.client.DeleteEventRaw(ctx, c.upstreamID, calendarID, eventID, query); err != nil {
		return nil, err
	}
	return map[string]any{
		"deleted":     true,
		"calendar_id": calendarID,
		"event_id":    eventID,
	}, nil
}

type batchCalendarOp struct {
	opID       string
	method     string
	calendarID string
	eventID    string
	query      url.Values
	body       map[string]any
}

func (c googleCalendarCall) batchEvents(ctx context.Context) (map[string]any, error) {
	failFast, _, err := optionalBoolArg(c.args, "fail_fast")
	if err != nil {
		return nil, err
	}
	rawOps, exists := c.args["operations"]
	if !exists {
		rawOps, exists = c.args["requests"]
	}
	if !exists || rawOps == nil {
		return nil, errors.Join(ErrInvalid, errors.New("operations are required"))
	}
	ops, err := parseBatchCalendarOps(rawOps)
	if err != nil {
		return nil, err
	}

	results := make([]any, 0, len(ops))
	for _, op := range ops {
		statusCode, parsed, err := c.client.DoEventRequestRaw(ctx, c.upstreamID, op.method, op.calendarID, op.eventID, op.query, op.body)
		if err == nil {
			entry := map[string]any{
				"op_id":       op.opID,
				"http_status": statusCode,
			}
			if parsed != nil {
				entry["event"] = parsed
			}
			results = append(results, entry)
			continue
		}
		if googleauth.IsAuthFailure(err) {
			if len(results) == 0 {
				return nil, err
			}
			status := http.StatusUnauthorized
			if code, ok := googleauth.ErrorStatus(err); ok {
				status = code
			}
			results = append(results, map[string]any{
				"op_id":       op.opID,
				"http_status": status,
				"error":       googleCalendarBatchErrorMessage(err, "Google Calendar authorization failed"),
			})
			if failFast {
				break
			}
			continue
		}
		var apiErr *googleauth.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode > 0 {
			msg := apiErr.Message
			if msg == "" {
				msg = apiErr.Error()
			}
			results = append(results, map[string]any{
				"op_id":       op.opID,
				"http_status": apiErr.StatusCode,
				"error":       msg,
			})
			if failFast {
				break
			}
			continue
		}
		if len(results) == 0 {
			return nil, err
		}
		status, _ := googleauth.ErrorStatus(err)
		results = append(results, map[string]any{
			"op_id":       op.opID,
			"http_status": status,
			"error":       err.Error(),
		})
		if failFast {
			break
		}
	}
	return map[string]any{"results": results}, nil
}

func googleCalendarBatchErrorMessage(err error, fallback string) string {
	var apiErr *googleauth.APIError
	if errors.As(err, &apiErr) && apiErr.Message != "" {
		return apiErr.Message
	}
	return fallback
}

func parseBatchCalendarOps(raw any) ([]batchCalendarOp, error) {
	var items []map[string]any
	switch typed := raw.(type) {
	case []any:
		items = make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			item, ok := entry.(map[string]any)
			if !ok {
				return nil, errors.Join(ErrInvalid, errors.New("each batch operation must be an object"))
			}
			items = append(items, item)
		}
	case []map[string]any:
		items = typed
	default:
		return nil, errors.Join(ErrInvalid, errors.New("operations must be an array"))
	}
	if len(items) == 0 || len(items) > maxGoogleCalendarBatchOps {
		return nil, errors.Join(ErrInvalid, errors.New("operations must contain between 1 and 50 items"))
	}

	ops := make([]batchCalendarOp, 0, len(items))
	for _, item := range items {
		method, ok, err := optionalStringArg(item, "method")
		if err != nil || !ok {
			return nil, errors.Join(ErrInvalid, errors.New("batch operation method is required"))
		}
		method = strings.ToUpper(strings.TrimSpace(method))
		switch method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return nil, errors.Join(ErrInvalid, errors.New("unsupported batch operation method"))
		}
		calendarID, hasCal, err := optionalStringArg(item, "calendar_id", "calendarId")
		if err != nil {
			return nil, err
		}
		if !hasCal || calendarID == "" {
			calendarID = "primary"
		} else {
			if err := googlecalendar.ValidatePathSegment(calendarID); err != nil {
				return nil, errors.Join(ErrInvalid, err)
			}
			calendarID = strings.TrimSpace(calendarID)
		}
		eventID, hasEvent, err := optionalStringArg(item, "event_id", "eventId")
		if err != nil {
			return nil, err
		}
		if hasEvent && eventID != "" {
			if err := googlecalendar.ValidatePathSegment(eventID); err != nil {
				return nil, errors.Join(ErrInvalid, err)
			}
			eventID = strings.TrimSpace(eventID)
		} else {
			eventID = ""
		}
		if method == http.MethodPost && eventID != "" {
			return nil, errors.Join(ErrInvalid, errors.New("batch operation event_id is not allowed for POST"))
		}
		if (method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete) && eventID == "" {
			return nil, errors.Join(ErrInvalid, errors.New("batch operation event_id is required for PUT, PATCH, and DELETE"))
		}
		opID, _, err := optionalStringArg(item, "op_id")
		if err != nil {
			return nil, err
		}
		query, err := parseQueryParamsArg(item["query_params"])
		if err != nil {
			return nil, err
		}
		var body map[string]any
		if rawBody, hasBody := item["body"]; hasBody && rawBody != nil {
			typedBody, ok := rawBody.(map[string]any)
			if !ok {
				return nil, errors.Join(ErrInvalid, errors.New("batch operation body must be an object"))
			}
			if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
				body = typedBody
			}
		}
		ops = append(ops, batchCalendarOp{
			opID:       opID,
			method:     method,
			calendarID: calendarID,
			eventID:    eventID,
			query:      query,
			body:       body,
		})
	}
	return ops, nil
}

func parseQueryParamsArg(raw any) (url.Values, error) {
	if raw == nil {
		return nil, nil
	}
	values := url.Values{}
	switch typed := raw.(type) {
	case map[string]string:
		for key, value := range typed {
			values.Set(key, value)
		}
		return values, nil
	case map[string]any:
		for key, value := range typed {
			if value == nil {
				continue
			}
			switch v := value.(type) {
			case string:
				values.Set(key, v)
			case bool:
				values.Set(key, strconv.FormatBool(v))
			case int:
				values.Set(key, strconv.Itoa(v))
			case int32:
				values.Set(key, strconv.FormatInt(int64(v), 10))
			case int64:
				values.Set(key, strconv.FormatInt(v, 10))
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return nil, errors.Join(ErrInvalid, errors.New("query_params number is invalid"))
				}
				values.Set(key, strconv.FormatFloat(v, 'f', -1, 64))
			case json.Number:
				values.Set(key, v.String())
			case []string:
				for _, elem := range v {
					values.Add(key, elem)
				}
			case []any:
				for _, elem := range v {
					text, ok := elem.(string)
					if !ok {
						return nil, errors.Join(ErrInvalid, errors.New("query_params array items must be strings"))
					}
					values.Add(key, text)
				}
			default:
				return nil, errors.Join(ErrInvalid, errors.New("query_params value has unsupported type"))
			}
		}
		return values, nil
	default:
		return nil, errors.Join(ErrInvalid, errors.New("query_params must be an object"))
	}
}

func parseFreeBusyItems(raw any) ([]map[string]any, error) {
	if raw == nil {
		return nil, errors.Join(ErrInvalid, errors.New("items are required"))
	}
	var out []map[string]any
	addID := func(id string) error {
		id = strings.TrimSpace(id)
		if id == "" {
			return errors.Join(ErrInvalid, errors.New("freebusy item id is required"))
		}
		out = append(out, map[string]any{"id": id})
		return nil
	}
	switch typed := raw.(type) {
	case []map[string]string:
		out = make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if err := addID(item["id"]); err != nil {
				return nil, err
			}
		}
	case []map[string]any:
		out = make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			id, ok := item["id"].(string)
			if !ok {
				return nil, errors.Join(ErrInvalid, errors.New("freebusy item id must be a string"))
			}
			if err := addID(id); err != nil {
				return nil, err
			}
		}
	case []any:
		out = make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			switch item := entry.(type) {
			case map[string]any:
				id, ok := item["id"].(string)
				if !ok {
					return nil, errors.Join(ErrInvalid, errors.New("freebusy item id must be a string"))
				}
				if err := addID(id); err != nil {
					return nil, err
				}
			case map[string]string:
				if err := addID(item["id"]); err != nil {
					return nil, err
				}
			default:
				return nil, errors.Join(ErrInvalid, errors.New("freebusy item must be an object"))
			}
		}
	default:
		return nil, errors.Join(ErrInvalid, errors.New("items must be an array"))
	}
	if len(out) == 0 {
		return nil, errors.Join(ErrInvalid, errors.New("items must not be empty"))
	}
	return out, nil
}

func parseCalendarEventTime(args map[string]any, objKey string, strKeys []string, tz string) (map[string]any, bool, error) {
	if rawObj, exists := args[objKey]; exists && rawObj != nil {
		result := map[string]any{}
		switch typed := rawObj.(type) {
		case map[string]any:
			maps.Copy(result, typed)
		case map[string]string:
			for k, v := range typed {
				result[k] = v
			}
		default:
			return nil, true, errors.Join(ErrInvalid, errors.New("event time object is invalid"))
		}
		dateTime, hasDT, err := optionalStringArg(result, "dateTime")
		if err != nil {
			return nil, true, err
		}
		dateOnly, hasDate, err := optionalStringArg(result, "date")
		if err != nil {
			return nil, true, err
		}
		if (!hasDT || strings.TrimSpace(dateTime) == "") && (!hasDate || strings.TrimSpace(dateOnly) == "") {
			return nil, true, errors.Join(ErrInvalid, errors.New("event time requires dateTime or date"))
		}
		if tz != "" && hasDT && strings.TrimSpace(dateTime) != "" {
			if existingTZ, ok, err := optionalStringArg(result, "timeZone"); err != nil {
				return nil, true, err
			} else if !ok || strings.TrimSpace(existingTZ) == "" {
				result["timeZone"] = tz
			}
		}
		return result, true, nil
	}
	rawStr, present, err := optionalStringArg(args, strKeys...)
	if err != nil || !present {
		return nil, present, err
	}
	trimmed := strings.TrimSpace(rawStr)
	if trimmed == "" {
		return nil, true, errors.Join(ErrInvalid, errors.New("event time must not be empty"))
	}
	if len(trimmed) == len("2006-01-02") {
		if _, err := time.Parse("2006-01-02", trimmed); err == nil {
			return map[string]any{"date": trimmed}, true, nil
		}
	}
	obj := map[string]any{"dateTime": trimmed}
	if tz != "" {
		obj["timeZone"] = tz
	}
	return obj, true, nil
}

func parseCalendarAttendees(raw any) ([]map[string]any, error) {
	normalizeMap := func(entry map[string]any) (map[string]any, error) {
		email, ok := entry["email"].(string)
		email = strings.TrimSpace(email)
		if !ok || email == "" {
			return nil, errors.Join(ErrInvalid, errors.New("attendee email is required"))
		}
		cloned := make(map[string]any, len(entry))
		maps.Copy(cloned, entry)
		cloned["email"] = email
		return cloned, nil
	}
	switch typed := raw.(type) {
	case []string:
		out := make([]map[string]any, 0, len(typed))
		for _, email := range typed {
			email = strings.TrimSpace(email)
			if email == "" {
				return nil, errors.Join(ErrInvalid, errors.New("attendee email must not be empty"))
			}
			out = append(out, map[string]any{"email": email})
		}
		return out, nil
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			normalized, err := normalizeMap(entry)
			if err != nil {
				return nil, err
			}
			out = append(out, normalized)
		}
		return out, nil
	case []map[string]string:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			asAny := make(map[string]any, len(entry))
			for k, v := range entry {
				asAny[k] = v
			}
			normalized, err := normalizeMap(asAny)
			if err != nil {
				return nil, err
			}
			out = append(out, normalized)
		}
		return out, nil
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			switch item := entry.(type) {
			case string:
				email := strings.TrimSpace(item)
				if email == "" {
					return nil, errors.Join(ErrInvalid, errors.New("attendee email must not be empty"))
				}
				out = append(out, map[string]any{"email": email})
			case map[string]any:
				normalized, err := normalizeMap(item)
				if err != nil {
					return nil, err
				}
				out = append(out, normalized)
			case map[string]string:
				asAny := make(map[string]any, len(item))
				for k, v := range item {
					asAny[k] = v
				}
				normalized, err := normalizeMap(asAny)
				if err != nil {
					return nil, err
				}
				out = append(out, normalized)
			default:
				return nil, errors.Join(ErrInvalid, errors.New("attendee must be an email string or object"))
			}
		}
		return out, nil
	default:
		return nil, errors.Join(ErrInvalid, errors.New("attendees must be an array"))
	}
}

func parseStringSliceArg(raw any) ([]string, error) {
	switch typed := raw.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if strings.TrimSpace(item) == "" {
				return nil, errors.Join(ErrInvalid, errors.New("list item must not be empty"))
			}
			out = append(out, item)
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, entry := range typed {
			text, ok := entry.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil, errors.Join(ErrInvalid, errors.New("list item must be a non-empty string"))
			}
			out = append(out, text)
		}
		return out, nil
	default:
		return nil, errors.Join(ErrInvalid, errors.New("expected an array of strings"))
	}
}

func optionalStringArg(args map[string]any, keys ...string) (string, bool, error) {
	for _, key := range keys {
		raw, exists := args[key]
		if !exists || raw == nil {
			continue
		}
		val, ok := raw.(string)
		if !ok {
			return "", true, errors.Join(ErrInvalid, fmt.Errorf("%s must be a string", key))
		}
		return val, true, nil
	}
	return "", false, nil
}

func optionalBoolArg(args map[string]any, keys ...string) (bool, bool, error) {
	for _, key := range keys {
		raw, exists := args[key]
		if !exists || raw == nil {
			continue
		}
		val, ok := raw.(bool)
		if !ok {
			return false, true, errors.Join(ErrInvalid, fmt.Errorf("%s must be a boolean", key))
		}
		return val, true, nil
	}
	return false, false, nil
}

func optionalIntArg(args map[string]any, keys ...string) (int, bool, error) {
	for _, key := range keys {
		raw, exists := args[key]
		if !exists || raw == nil {
			continue
		}
		switch value := raw.(type) {
		case int:
			return value, true, nil
		case int32:
			return int(value), true, nil
		case int64:
			return int(value), true, nil
		case float64:
			if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value {
				return 0, true, errors.Join(ErrInvalid, fmt.Errorf("%s must be an integer", key))
			}
			return int(value), true, nil
		case json.Number:
			parsed, err := value.Int64()
			if err != nil {
				return 0, true, errors.Join(ErrInvalid, fmt.Errorf("%s must be an integer", key))
			}
			return int(parsed), true, nil
		default:
			return 0, true, errors.Join(ErrInvalid, fmt.Errorf("%s must be an integer", key))
		}
	}
	return 0, false, nil
}
