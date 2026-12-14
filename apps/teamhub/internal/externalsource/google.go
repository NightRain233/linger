package externalsource

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
	idgen "github.com/simplexai-labs/linger/apps/teamhub/internal/ids"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// GoogleCalendarAppKey is the catalog key of Google Calendar.
const GoogleCalendarAppKey = "google_calendar"

// googleCalendarToolkit is the toolkit slug Google Calendar upstreams and
// connections record.
const googleCalendarToolkit = "googlecalendar"

type googleCatalog struct {
	tokens       googleauth.TokenSource
	calendar     *googlecalendar.Client
	publicWebURL string
}

// ConfigureGoogle enables native Google OAuth connections when tokens is
// configured and calendar is non-nil.
func (s *Service) ConfigureGoogle(tokens googleauth.TokenSource, calendar *googlecalendar.Client, publicWebURL string) {
	if tokens == nil || !tokens.Configured() || calendar == nil {
		s.google = nil
		return
	}
	s.google = &googleCatalog{
		tokens:       tokens,
		calendar:     calendar,
		publicWebURL: strings.TrimRight(strings.TrimSpace(publicWebURL), "/"),
	}
}

// GoogleConfigured reports whether native Google OAuth is configured.
func (s *Service) GoogleConfigured() bool {
	return s != nil && s.google != nil && s.google.tokens != nil && s.google.tokens.Configured() && s.google.calendar != nil
}

// GoogleAppConfigured reports whether appKey uses a configured native Google
// OAuth connection flow.
func (s *Service) GoogleAppConfigured(appKey string) bool {
	return appKey == GoogleCalendarAppKey && s.GoogleConfigured()
}

// NativeAppConfigured reports whether appKey is backed by a configured
// TeamHub-native connector rather than Composio.
func (s *Service) NativeAppConfigured(appKey string) bool {
	return (appKey == FeishuMailAppKey && s.FeishuConfigured()) || s.GoogleAppConfigured(appKey)
}

func (s *Service) usesNativeConnectionCreation(appKey string) bool {
	return isFeishuApp(appKey) || s.GoogleAppConfigured(appKey)
}

func (s *Service) isNativeGoogleUpstream(ctx context.Context, upstreamID string) (bool, error) {
	if upstreamID == "" {
		return false, nil
	}
	if s.google != nil && s.google.tokens != nil {
		return s.google.tokens.OwnsUpstream(ctx, upstreamID)
	}
	if s.pool != nil {
		return store.New(s.pool).OwnsGoogleUpstream(ctx, upstreamID)
	}
	return false, nil
}

func googleScopesForApp(appKey string) []string {
	switch appKey {
	case GoogleCalendarAppKey:
		return googleauth.CalendarScopes()
	default:
		return nil
	}
}

func (s *Service) createGoogleLinkInTx(ctx context.Context, tx pgx.Tx, accountID, appKey string) (composio.Link, error) {
	if !s.GoogleAppConfigured(appKey) {
		return composio.Link{}, ErrUnavailable
	}
	upstreamID := idgen.New("google_upstream")
	postAuthRedirectURL := ""
	if s.google.publicWebURL != "" {
		postAuthRedirectURL = composio.OAuthCallbackURL(s.google.publicWebURL)
	}
	if desktop, ok := composio.DesktopOAuthCallback(ctx); ok {
		postAuthRedirectURL = desktop
	}
	if composio.OmitLoopbackOAuthCallback(ctx) && composio.IsLoopbackCallbackURL(postAuthRedirectURL) {
		postAuthRedirectURL = ""
	}
	authConfigID := s.google.tokens.AuthConfigID()
	if _, err := tx.Exec(
		ctx,
		`INSERT INTO external_connection_upstreams(upstream_id,account_id,user_id,toolkit_slug,auth_config_id) VALUES($1,$2,$2,$3,$4)`,
		upstreamID, accountID, toolkitForApp(appKey), authConfigID,
	); err != nil {
		return composio.Link{}, err
	}
	started, err := s.google.tokens.StartAuthTx(ctx, tx, googleauth.StartAuthInput{
		AccountID:           accountID,
		UpstreamID:          upstreamID,
		Scopes:              googleScopesForApp(appKey),
		PostAuthRedirectURL: postAuthRedirectURL,
	})
	if err != nil {
		return composio.Link{}, err
	}
	return composio.Link{
		AuthConfigID:       authConfigID,
		ConnectedAccountID: upstreamID,
		RedirectURL:        started.AuthURL,
		ExpiresAt:          started.ExpiresAt,
	}, nil
}

// CompleteGoogleOAuthCallback completes a native Google OAuth callback via the
// configured TokenSource and wakes connection reconciliation immediately for
// both successful and failed callbacks once state has been consumed.
func (s *Service) CompleteGoogleOAuthCallback(ctx context.Context, state, code, oauthError string) (googleauth.CallbackResult, error) {
	if !s.GoogleConfigured() {
		return googleauth.CallbackResult{}, ErrUnavailable
	}
	result, err := s.google.tokens.CompleteCallback(ctx, state, code, oauthError)
	if result.AccountID != "" && result.UpstreamID != "" && s.pool != nil {
		if wakeErr := s.CompleteConnectionAuthorization(ctx, result.AccountID, result.UpstreamID); wakeErr != nil && !errors.Is(wakeErr, ErrNotFound) {
			s.logger.Warn("google_oauth.wake_reconcile_failed",
				"account_id", result.AccountID,
				"upstream_id", result.UpstreamID,
				"error", wakeErr,
			)
		}
	}
	return result, err
}

// googleConnection implements connectionAdapter for native Google OAuth
// upstreams.
type googleConnection struct {
	service *Service
	appKey  string
}

func (c googleConnection) Status(ctx context.Context, upstreamID string) (composio.ConnectionStatusReport, error) {
	if !c.service.GoogleConfigured() {
		return composio.ConnectionStatusReport{}, ErrUnavailable
	}
	state, err := c.service.google.tokens.InspectUpstream(ctx, upstreamID)
	if err != nil {
		return composio.ConnectionStatusReport{}, err
	}
	switch state {
	case googleauth.UpstreamStatePending:
		return composio.ConnectionStatusReport{Status: composio.ConnectionPending, Reason: composio.ConnectionStatusReasonPending}, nil
	case googleauth.UpstreamStateFailed:
		return composio.ConnectionStatusReport{Status: composio.ConnectionFailed, Reason: composio.ConnectionStatusReasonFailed}, nil
	case googleauth.UpstreamStateExpired:
		return composio.ConnectionStatusReport{Status: composio.ConnectionExpired, Reason: composio.ConnectionStatusReasonExpired}, nil
	case googleauth.UpstreamStateRevoked:
		return composio.ConnectionStatusReport{Status: composio.ConnectionExpired, Reason: composio.ConnectionStatusReasonRevoked}, nil
	case googleauth.UpstreamStateActive:
		if _, err := c.service.google.tokens.AccessToken(ctx, upstreamID); err != nil {
			if googleauth.IsAuthFailure(err) {
				return composio.ConnectionStatusReport{Status: composio.ConnectionExpired, Reason: composio.ConnectionStatusReasonExpired}, nil
			}
			return composio.ConnectionStatusReport{}, err
		}
		return composio.ConnectionStatusReport{Status: composio.ConnectionActive, Reason: composio.ConnectionStatusReasonActive}, nil
	default:
		return composio.ConnectionStatusReport{Status: composio.ConnectionFailed, Reason: composio.ConnectionStatusReasonUnknown}, nil
	}
}

func (c googleConnection) Identify(ctx context.Context, upstreamID string, status composio.ConnectionStatus) (connectionIdentity, error) {
	if status != composio.ConnectionActive {
		return connectionIdentity{}, nil
	}
	if !c.service.GoogleConfigured() {
		return connectionIdentity{}, ErrUnavailable
	}
	identity, err := c.service.google.calendar.Identify(ctx, upstreamID)
	if err != nil {
		return connectionIdentity{}, err
	}
	if identity.CalendarID == "" || strings.TrimSpace(identity.Label) == "" {
		return connectionIdentity{}, ErrInvalid
	}
	return connectionIdentity{
		Label:        strings.TrimSpace(identity.Label),
		PrincipalKey: GoogleCalendarAppKey + ":" + identity.CalendarID,
	}, nil
}

func (c googleConnection) Revoke(ctx context.Context, upstreamID string) error {
	if !c.service.GoogleConfigured() {
		return ErrUnavailable
	}
	return c.service.google.tokens.Revoke(ctx, upstreamID)
}

// ListGoogleCalendarChanges reads one incremental page of Google Calendar
// event changes, routing native Google upstreams to the native Google Calendar
// client and legacy Composio upstreams to Composio.
func (s *Service) ListGoogleCalendarChanges(ctx context.Context, upstreamID, calendarID string, updatedMin time.Time, pageToken string) ([]composio.GoogleCalendarChange, string, error) {
	native, err := s.isNativeGoogleUpstream(ctx, upstreamID)
	if err != nil {
		return nil, "", err
	}
	if native {
		if !s.GoogleConfigured() {
			return nil, "", ErrUnavailable
		}
		return s.google.calendar.ListChanges(ctx, upstreamID, calendarID, updatedMin, pageToken)
	}
	if s.managed == nil || s.managed.client == nil || !s.managed.client.Configured() {
		return nil, "", ErrUnavailable
	}
	return s.managed.client.ListGoogleCalendarChanges(ctx, upstreamID, calendarID, updatedMin, pageToken)
}
