package googleauth

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// AuthModeBYO identifies deployment-configured Bring-Your-Own OAuth client
	// credentials.
	AuthModeBYO = "byo"
	// AuthModeBroker identifies broker-managed Google OAuth credentials.
	AuthModeBroker = "broker"
	// AuthModeDesktop identifies desktop-managed Google OAuth credentials.
	AuthModeDesktop = "desktop"

	// AuthConfigIDBYO is the external_connection_upstreams.auth_config_id value
	// recorded for native BYO Google OAuth upstreams.
	AuthConfigIDBYO = "google-byo"

	// CallbackPath is the TeamHub public callback route path for native Google
	// OAuth redirects.
	CallbackPath = "/v0/oauth/google/callback"

	// DefaultAuthURL is Google's OAuth 2.0 authorization endpoint.
	DefaultAuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	// DefaultTokenURL is Google's OAuth 2.0 token exchange and refresh endpoint.
	DefaultTokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: public OAuth token endpoint URL, not a credential
	// DefaultRevokeURL is Google's OAuth 2.0 token revocation endpoint.
	DefaultRevokeURL = "https://oauth2.googleapis.com/revoke"

	// ScopeCalendarListReadonly grants read-only access to the user's calendar
	// list and primary calendar metadata.
	ScopeCalendarListReadonly = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
	// ScopeCalendarEvents grants read and write access to calendar events.
	ScopeCalendarEvents = "https://www.googleapis.com/auth/calendar.events"
	// ScopeCalendarFreeBusy grants access to calendar free/busy queries.
	ScopeCalendarFreeBusy = "https://www.googleapis.com/auth/calendar.freebusy"
)

// CalendarScopes returns a fresh slice of the Google Calendar OAuth scopes
// requested for native calendar connections.
func CalendarScopes() []string {
	return []string{
		ScopeCalendarListReadonly,
		ScopeCalendarEvents,
		ScopeCalendarFreeBusy,
	}
}

// StartAuthInput carries the caller-supplied parameters for initiating a native
// Google OAuth authorization flow.
type StartAuthInput struct {
	AccountID           string
	UpstreamID          string
	Scopes              []string
	PostAuthRedirectURL string
}

// StartAuthResult holds the Google authorization URL and state expiration time
// produced by StartAuthTx.
type StartAuthResult struct {
	AuthURL   string
	ExpiresAt time.Time
}

// CallbackResult identifies the upstream resolved from a Google OAuth callback
// along with any post-auth redirect target or provider error outcome.
type CallbackResult struct {
	AccountID           string
	UpstreamID          string
	PostAuthRedirectURL string
	AccessDenied        bool
	ErrorCode           string
}

// UpstreamState reports the normalized lifecycle state of a native Google OAuth
// upstream.
type UpstreamState int

const (
	// UpstreamStatePending indicates an authorization attempt is open or being
	// finalized.
	UpstreamStatePending UpstreamState = iota + 1
	// UpstreamStateActive indicates non-revoked credentials are persisted.
	UpstreamStateActive
	// UpstreamStateExpired indicates the latest authorization state expired
	// before completion.
	UpstreamStateExpired
	// UpstreamStateFailed indicates authorization failed, was denied, or has no
	// recorded state.
	UpstreamStateFailed
	// UpstreamStateRevoked indicates the upstream credentials have been revoked
	// or marked for revocation.
	UpstreamStateRevoked
)

// String returns the canonical lowercase name of the upstream state.
func (s UpstreamState) String() string {
	switch s {
	case UpstreamStatePending:
		return "pending"
	case UpstreamStateActive:
		return "active"
	case UpstreamStateExpired:
		return "expired"
	case UpstreamStateFailed:
		return "failed"
	case UpstreamStateRevoked:
		return "revoked"
	default:
		return "unknown"
	}
}

// TokenSource abstracts native Google OAuth lifecycle operations and access
// token minting for an upstream connection.
type TokenSource interface {
	Configured() bool
	AuthConfigID() string
	OwnsUpstream(ctx context.Context, upstreamID string) (bool, error)
	StartAuthTx(ctx context.Context, tx pgx.Tx, input StartAuthInput) (StartAuthResult, error)
	CompleteCallback(ctx context.Context, state, code, oauthError string) (CallbackResult, error)
	AccessToken(ctx context.Context, upstreamID string) (string, error)
	ForceRefresh(ctx context.Context, upstreamID, failedToken string) (string, error)
	InspectUpstream(ctx context.Context, upstreamID string) (UpstreamState, error)
	Revoke(ctx context.Context, upstreamID string) error
}
