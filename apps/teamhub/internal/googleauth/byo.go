package googleauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/secretbox"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

const (
	defaultHTTPTimeout       = 20 * time.Second
	oauthStateTTL            = 15 * time.Minute
	accessTokenRefreshMargin = 60 * time.Second
	refreshLeaderTimeout     = 20 * time.Second
	callbackRevokeTimeout    = 5 * time.Second
	maxOAuthResponseBytes    = 1 << 20
	randomTokenBytes         = 32

	scopeCalendarFull           = "https://www.googleapis.com/auth/calendar"
	scopeCalendarReadonly       = "https://www.googleapis.com/auth/calendar.readonly"
	scopeCalendarEventsReadonly = "https://www.googleapis.com/auth/calendar.events.readonly"
	scopeCalendarEventsFreeBusy = "https://www.googleapis.com/auth/calendar.events.freebusy"
)

// BYOConfig configures a Bring-Your-Own Google OAuth TokenSource.
type BYOConfig struct {
	Pool          *pgxpool.Pool
	Box           *secretbox.Box
	ClientID      string
	ClientSecret  string
	PublicWebURL  string
	AuthURL       string
	TokenURL      string
	RevokeURL     string
	HTTPClient    *http.Client
	Logger        *slog.Logger
	MaxRetryAfter time.Duration
	Now           func() time.Time
}

type refreshFlight struct {
	done  chan struct{}
	token string
	err   error
}

// BYOSource implements TokenSource for Bring-Your-Own Google OAuth client
// credentials with secretbox-encrypted token storage and per-upstream
// singleflight refresh deduplication.
type BYOSource struct {
	store         credentialStore
	box           *secretbox.Box
	clientID      string
	clientSecret  string
	publicWebURL  string
	authURL       string
	tokenURL      string
	revokeURL     string
	httpClient    *http.Client
	logger        *slog.Logger
	maxRetryAfter time.Duration
	now           func() time.Time

	mu       sync.Mutex
	inFlight map[string]*refreshFlight
}

var _ TokenSource = (*BYOSource)(nil)

// NewBYOSource constructs a BYOSource backed by cfg.Pool.
func NewBYOSource(cfg BYOConfig) *BYOSource {
	var st credentialStore
	if cfg.Pool != nil {
		st = pgCredentialStore{pool: cfg.Pool}
	}
	return newBYOSourceWithStore(cfg, st)
}

func newBYOSourceWithStore(cfg BYOConfig, st credentialStore) *BYOSource {
	authURL := strings.TrimSpace(cfg.AuthURL)
	if authURL == "" {
		authURL = DefaultAuthURL
	}
	tokenURL := strings.TrimSpace(cfg.TokenURL)
	if tokenURL == "" {
		tokenURL = DefaultTokenURL
	}
	revokeURL := strings.TrimSpace(cfg.RevokeURL)
	if revokeURL == "" {
		revokeURL = DefaultRevokeURL
	}
	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	// Disable redirects on token and revocation POSTs so secrets cannot be
	// forwarded to an unexpected host.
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
	return &BYOSource{
		store:         st,
		box:           cfg.Box,
		clientID:      strings.TrimSpace(cfg.ClientID),
		clientSecret:  strings.TrimSpace(cfg.ClientSecret),
		publicWebURL:  strings.TrimRight(strings.TrimSpace(cfg.PublicWebURL), "/"),
		authURL:       authURL,
		tokenURL:      tokenURL,
		revokeURL:     revokeURL,
		httpClient:    httpClient,
		logger:        logger,
		maxRetryAfter: cfg.MaxRetryAfter,
		now:           nowFn,
		inFlight:      make(map[string]*refreshFlight),
	}
}

// Configured reports whether BYO Google OAuth has all required credentials,
// encryption storage, public callback origin, and database store configured.
func (s *BYOSource) Configured() bool {
	return s != nil &&
		s.clientID != "" &&
		s.clientSecret != "" &&
		s.box != nil &&
		s.publicWebURL != "" &&
		s.store != nil
}

// AuthConfigID returns the auth_config_id stored for BYO Google upstreams.
func (s *BYOSource) AuthConfigID() string {
	return AuthConfigIDBYO
}

// OwnsUpstream reports whether upstreamID belongs to native Google OAuth rather
// than another connector provider.
func (s *BYOSource) OwnsUpstream(ctx context.Context, upstreamID string) (bool, error) {
	if s == nil || s.store == nil || strings.TrimSpace(upstreamID) == "" {
		return false, nil
	}
	return s.store.OwnsGoogleUpstream(ctx, upstreamID)
}

// StartAuthTx persists a short-lived PKCE OAuth state row in tx and returns
// Google's consent URL and expiration timestamp.
func (s *BYOSource) StartAuthTx(ctx context.Context, tx pgx.Tx, input StartAuthInput) (StartAuthResult, error) {
	if !s.Configured() {
		return StartAuthResult{}, ErrNotConfigured
	}
	accountID := strings.TrimSpace(input.AccountID)
	upstreamID := strings.TrimSpace(input.UpstreamID)
	if accountID == "" || upstreamID == "" {
		return StartAuthResult{}, errors.New("google OAuth account ID and upstream ID are required")
	}
	scopes := normalizeScopes(input.Scopes)
	if len(scopes) == 0 {
		scopes = CalendarScopes()
	}
	parsedAuthURL, err := url.Parse(s.authURL)
	if err != nil || parsedAuthURL.Scheme == "" || parsedAuthURL.Host == "" {
		return StartAuthResult{}, errors.New("google OAuth authorization URL is invalid")
	}

	if err := s.store.DeleteExpiredGoogleOAuthStatesTx(ctx, tx); err != nil {
		return StartAuthResult{}, err
	}

	stateToken, err := generateRandomBase64URL(randomTokenBytes)
	if err != nil {
		return StartAuthResult{}, fmt.Errorf("google OAuth failed to generate state: %w", err)
	}
	stateHash := sha256.Sum256([]byte(stateToken))

	verifier, err := generateRandomBase64URL(randomTokenBytes)
	if err != nil {
		return StartAuthResult{}, fmt.Errorf("google OAuth failed to generate PKCE verifier: %w", err)
	}
	challengeSum := sha256.Sum256([]byte(verifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])

	sealedVerifier, err := s.box.Seal([]byte(verifier))
	if err != nil {
		return StartAuthResult{}, fmt.Errorf("google OAuth failed to seal PKCE verifier: %w", err)
	}

	redirectURI := s.publicWebURL + CallbackPath
	expiresAt := s.now().UTC().Add(oauthStateTTL).Truncate(time.Second)

	var postAuthRedirect pgtype.Text
	if trimmed := strings.TrimSpace(input.PostAuthRedirectURL); trimmed != "" {
		postAuthRedirect = pgtype.Text{String: trimmed, Valid: true}
	}

	err = s.store.InsertGoogleOAuthStateTx(ctx, tx, store.InsertGoogleOAuthStateParams{
		StateHash:              stateHash[:],
		UpstreamID:             upstreamID,
		AccountID:              accountID,
		PkceVerifierCiphertext: sealedVerifier,
		RedirectUri:            redirectURI,
		PostAuthRedirectUrl:    postAuthRedirect,
		RequestedScopes:        scopes,
		ExpiresAt:              pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return StartAuthResult{}, err
	}

	query := parsedAuthURL.Query()
	query.Set("client_id", s.clientID)
	query.Set("redirect_uri", redirectURI)
	query.Set("response_type", "code")
	query.Set("scope", strings.Join(scopes, " "))
	query.Set("state", stateToken)
	query.Set("code_challenge", codeChallenge)
	query.Set("code_challenge_method", "S256")
	query.Set("access_type", "offline")
	query.Set("prompt", "consent")
	query.Set("include_granted_scopes", "true")
	parsedAuthURL.RawQuery = query.Encode()

	return StartAuthResult{
		AuthURL:   parsedAuthURL.String(),
		ExpiresAt: expiresAt,
	}, nil
}

// CompleteCallback atomically consumes state, exchanges code with Google using
// the stored PKCE verifier, validates granted scopes, and persists the sealed
// credential payload.
func (s *BYOSource) CompleteCallback(ctx context.Context, state, code, oauthError string) (CallbackResult, error) {
	if !s.Configured() {
		return CallbackResult{}, ErrNotConfigured
	}
	if strings.TrimSpace(state) == "" {
		return CallbackResult{}, ErrStateInvalid
	}
	stateHash := sha256.Sum256([]byte(state))

	consumed, err := s.store.ConsumeGoogleOAuthState(ctx, stateHash[:])
	if errors.Is(err, pgx.ErrNoRows) {
		existing, lookupErr := s.store.GetGoogleOAuthStateByHash(ctx, stateHash[:])
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			return CallbackResult{}, ErrStateInvalid
		}
		if lookupErr != nil {
			return CallbackResult{}, lookupErr
		}
		if existing.ConsumedAt.Valid {
			return CallbackResult{}, ErrStateConsumed
		}
		return CallbackResult{}, ErrStateExpired
	}
	if err != nil {
		return CallbackResult{}, err
	}

	result := CallbackResult{
		AccountID:           consumed.AccountID,
		UpstreamID:          consumed.UpstreamID,
		PostAuthRedirectURL: consumed.PostAuthRedirectUrl.String,
	}

	// Refuse callbacks for upstreams whose revocation was already requested
	// before exchanging the authorization code with Google.
	meta, metaErr := s.store.GetGoogleUpstreamMeta(ctx, consumed.UpstreamID)
	if errors.Is(metaErr, pgx.ErrNoRows) || (metaErr == nil && meta.RevokeRequestedAt.Valid) {
		result.ErrorCode = "revoked"
		s.markStateFailed(ctx, stateHash[:], "revoked")
		return result, ErrStateExpired
	}
	if metaErr != nil {
		result.ErrorCode = "upstream_lookup_failed"
		s.markStateFailed(ctx, stateHash[:], "upstream_lookup_failed")
		return result, metaErr
	}

	if strings.TrimSpace(oauthError) != "" {
		errCode := sanitizeOAuthErrorCode(oauthError)
		if errCode == "" {
			errCode = "oauth_error"
		}
		result.AccessDenied = errCode == "access_denied"
		result.ErrorCode = errCode
		s.markStateFailed(ctx, stateHash[:], errCode)
		if result.AccessDenied {
			return result, ErrAccessDenied
		}
		return result, &APIError{
			Operation:  "authorization callback",
			StatusCode: http.StatusBadRequest,
			OAuthError: errCode,
			Err:        ErrAuthFailed,
		}
	}

	if strings.TrimSpace(code) == "" {
		result.ErrorCode = "missing_code"
		s.markStateFailed(ctx, stateHash[:], "missing_code")
		return result, fmt.Errorf("%w: missing authorization code", ErrAuthFailed)
	}

	verifierBytes, err := s.box.Open(consumed.PkceVerifierCiphertext)
	if err != nil {
		result.ErrorCode = "pkce_unseal_failed"
		s.markStateFailed(ctx, stateHash[:], "pkce_unseal_failed")
		return result, fmt.Errorf("google OAuth failed to unseal PKCE verifier: %w", err)
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("client_id", s.clientID)
	form.Set("client_secret", s.clientSecret)
	form.Set("redirect_uri", consumed.RedirectUri)
	form.Set("code_verifier", string(verifierBytes))

	tokenResp, err := s.postTokenForm(ctx, form, "exchange authorization code")
	if err != nil {
		result.ErrorCode = "token_exchange_failed"
		s.markStateFailed(ctx, stateHash[:], "token_exchange_failed")
		return result, err
	}
	if tokenResp.AccessToken == "" || tokenResp.ExpiresIn <= 0 {
		result.ErrorCode = "invalid_token_response"
		s.markStateFailed(ctx, stateHash[:], "invalid_token_response")
		return result, fmt.Errorf("%w: invalid token response", ErrAuthFailed)
	}

	refreshToken := strings.TrimSpace(tokenResp.RefreshToken)
	if refreshToken == "" {
		// Preserve an existing non-revoked refresh token if Google omitted it on
		// re-consent for the same upstream.
		existing, getErr := s.store.GetGoogleOAuthCredential(ctx, consumed.UpstreamID)
		if getErr == nil && !existing.RevokedAt.Valid && len(existing.TokenCiphertext) > 0 {
			if prev, openErr := s.unsealTokenPayload(existing.TokenCiphertext); openErr == nil && prev.RefreshToken != "" {
				refreshToken = prev.RefreshToken
			}
		}
	}
	if refreshToken == "" {
		result.ErrorCode = "missing_refresh_token"
		s.markStateFailed(ctx, stateHash[:], "missing_refresh_token")
		return result, ErrMissingRefreshToken
	}

	grantedScopes := parseScopeList(tokenResp.Scope)
	if len(grantedScopes) > 0 {
		if !scopesCover(grantedScopes, consumed.RequestedScopes) {
			result.ErrorCode = "insufficient_scopes"
			s.markStateFailed(ctx, stateHash[:], "insufficient_scopes")
			return result, ErrInsufficientScopes
		}
	} else {
		grantedScopes = append([]string(nil), consumed.RequestedScopes...)
	}

	tokenType := strings.TrimSpace(tokenResp.TokenType)
	if tokenType == "" {
		tokenType = "Bearer"
	}
	payload := sealedTokenPayload{
		RefreshToken:         refreshToken,
		AccessToken:          tokenResp.AccessToken,
		AccessTokenExpiresAt: s.now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second),
		TokenType:            tokenType,
	}
	sealed, err := s.sealTokenPayload(payload)
	if err != nil {
		result.ErrorCode = "seal_failed"
		s.markStateFailed(ctx, stateHash[:], "seal_failed")
		return result, err
	}

	rows, err := s.store.UpsertGoogleOAuthCredential(ctx, store.UpsertGoogleOAuthCredentialParams{
		UpstreamID:      consumed.UpstreamID,
		AccountID:       consumed.AccountID,
		AuthMode:        AuthModeBYO,
		GrantedScopes:   grantedScopes,
		TokenCiphertext: sealed,
	})
	if err != nil {
		result.ErrorCode = "credential_store_failed"
		s.markStateFailed(ctx, stateHash[:], "credential_store_failed")
		return result, err
	}
	if rows == 0 {
		result.ErrorCode = "revoked"
		s.markStateFailed(ctx, stateHash[:], "revoked")
		// Disconnect won the race while token exchange was in flight; best-effort
		// revoke the newly issued token so Google does not keep an orphaned grant.
		tokenToRevoke := refreshToken
		if tokenToRevoke == "" {
			tokenToRevoke = strings.TrimSpace(tokenResp.AccessToken)
		}
		if tokenToRevoke != "" {
			revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callbackRevokeTimeout)
			defer cancel()
			if revokeErr := s.revokeRemoteToken(revokeCtx, tokenToRevoke); revokeErr != nil {
				s.logger.Warn("google_oauth.callback_orphan_revoke_failed",
					"upstream_id", consumed.UpstreamID,
				)
			}
		}
		return result, ErrStateExpired
	}

	return result, nil
}

// AccessToken returns a valid Google OAuth access token for upstreamID,
// transparently refreshing and deduplicating concurrent refreshes when the
// stored access token is expired or within the refresh margin.
func (s *BYOSource) AccessToken(ctx context.Context, upstreamID string) (string, error) {
	if !s.Configured() {
		return "", ErrNotConfigured
	}
	cred, err := s.store.GetGoogleOAuthCredential(ctx, upstreamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrAuthFailed
	}
	if err != nil {
		return "", err
	}
	if cred.RevokedAt.Valid || len(cred.TokenCiphertext) == 0 {
		return "", ErrAuthFailed
	}
	payload, err := s.unsealTokenPayload(cred.TokenCiphertext)
	if err != nil {
		return "", fmt.Errorf("%w: failed to unseal stored token", ErrAuthFailed)
	}
	if s.isAccessTokenFresh(payload) {
		return payload.AccessToken, nil
	}
	return s.refreshSingleflight(ctx, upstreamID, false, "")
}

// ForceRefresh refreshes the access token for upstreamID after a caller
// observed an upstream 401 with failedToken, deduplicating concurrent refreshes
// and skipping a redundant Google call if another refresh already replaced
// failedToken.
func (s *BYOSource) ForceRefresh(ctx context.Context, upstreamID, failedToken string) (string, error) {
	if !s.Configured() {
		return "", ErrNotConfigured
	}
	return s.refreshSingleflight(ctx, upstreamID, true, failedToken)
}

func (s *BYOSource) refreshSingleflight(ctx context.Context, upstreamID string, forced bool, failedToken string) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		s.mu.Lock()
		flight, exists := s.inFlight[upstreamID]
		isLeader := !exists
		if isLeader {
			flight = &refreshFlight{done: make(chan struct{})}
			s.inFlight[upstreamID] = flight
		}
		s.mu.Unlock()

		if isLeader {
			// Detach from a single caller's cancellation so other concurrent
			// waiters still receive the refreshed token and rotated refresh
			// tokens are persisted cleanly.
			go func(f *refreshFlight) {
				defer func() {
					s.mu.Lock()
					if s.inFlight[upstreamID] == f {
						delete(s.inFlight, upstreamID)
					}
					s.mu.Unlock()
					close(f.done)
				}()
				refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshLeaderTimeout)
				defer cancel()
				f.token, f.err = s.executeRefresh(refreshCtx, upstreamID, forced, failedToken)
			}(flight)
		}

		select {
		case <-flight.done:
			// If a forced caller joined an in-flight non-forced call that
			// returned the same rejected token, run one forced refresh pass.
			if forced && !isLeader && flight.err == nil && failedToken != "" && flight.token == failedToken {
				continue
			}
			return flight.token, flight.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "", ErrAuthFailed
}

func (s *BYOSource) executeRefresh(ctx context.Context, upstreamID string, forced bool, failedToken string) (string, error) {
	cred, err := s.store.GetGoogleOAuthCredential(ctx, upstreamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrAuthFailed
	}
	if err != nil {
		return "", err
	}
	if cred.RevokedAt.Valid || len(cred.TokenCiphertext) == 0 {
		return "", ErrAuthFailed
	}
	payload, err := s.unsealTokenPayload(cred.TokenCiphertext)
	if err != nil {
		return "", fmt.Errorf("%w: failed to unseal stored token", ErrAuthFailed)
	}

	fresh := s.isAccessTokenFresh(payload)
	if !forced && fresh {
		return payload.AccessToken, nil
	}
	if forced && failedToken != "" && payload.AccessToken != failedToken && fresh {
		return payload.AccessToken, nil
	}
	if strings.TrimSpace(payload.RefreshToken) == "" {
		return "", ErrMissingRefreshToken
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", payload.RefreshToken)
	form.Set("client_id", s.clientID)
	form.Set("client_secret", s.clientSecret)

	tokenResp, err := s.postTokenForm(ctx, form, "refresh token")
	if err != nil {
		return "", err
	}
	if tokenResp.AccessToken == "" || tokenResp.ExpiresIn <= 0 {
		return "", errors.New("google OAuth refresh token returned an invalid response")
	}

	nextRefresh := payload.RefreshToken
	if rotated := strings.TrimSpace(tokenResp.RefreshToken); rotated != "" {
		nextRefresh = rotated
	}
	tokenType := strings.TrimSpace(tokenResp.TokenType)
	if tokenType == "" {
		tokenType = payload.TokenType
	}
	if tokenType == "" {
		tokenType = "Bearer"
	}

	updated := sealedTokenPayload{
		RefreshToken:         nextRefresh,
		AccessToken:          tokenResp.AccessToken,
		AccessTokenExpiresAt: s.now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second),
		TokenType:            tokenType,
	}
	sealed, err := s.sealTokenPayload(updated)
	if err != nil {
		return "", err
	}

	// Guard against resurrecting a credential revoked while refresh was in flight.
	rows, err := s.store.UpdateGoogleOAuthCredentialToken(ctx, store.UpdateGoogleOAuthCredentialTokenParams{
		TokenCiphertext: sealed,
		UpstreamID:      upstreamID,
	})
	if err != nil {
		return "", err
	}
	if rows == 0 {
		return "", ErrAuthFailed
	}
	return updated.AccessToken, nil
}

// InspectUpstream resolves the current lifecycle state of a native Google OAuth
// upstream from persisted credentials, upstream metadata, and OAuth states.
func (s *BYOSource) InspectUpstream(ctx context.Context, upstreamID string) (UpstreamState, error) {
	if s == nil || s.store == nil {
		return 0, ErrNotConfigured
	}
	cred, err := s.store.GetGoogleOAuthCredential(ctx, upstreamID)
	if err == nil {
		if cred.RevokedAt.Valid || len(cred.TokenCiphertext) == 0 {
			return UpstreamStateRevoked, nil
		}
		return UpstreamStateActive, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}

	meta, err := s.store.GetGoogleUpstreamMeta(ctx, upstreamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrUpstreamGone
	}
	if err != nil {
		return 0, err
	}
	if meta.RevokeRequestedAt.Valid {
		return UpstreamStateRevoked, nil
	}

	state, err := s.store.GetLatestGoogleOAuthStateForUpstream(ctx, upstreamID)
	if errors.Is(err, pgx.ErrNoRows) {
		return UpstreamStateFailed, nil
	}
	if err != nil {
		return 0, err
	}
	if state.FailedAt.Valid {
		return UpstreamStateFailed, nil
	}
	if !state.ExpiresAt.Time.After(s.now().UTC()) {
		return UpstreamStateExpired, nil
	}
	return UpstreamStatePending, nil
}

// Revoke revokes the stored Google OAuth token at Google's revocation endpoint
// and wipes local token ciphertext idempotently. Transient Google errors leave
// ciphertext intact so background cleanup can retry.
func (s *BYOSource) Revoke(ctx context.Context, upstreamID string) error {
	if s == nil || s.store == nil {
		return ErrNotConfigured
	}
	cred, err := s.store.GetGoogleOAuthCredential(ctx, upstreamID)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, metaErr := s.store.GetGoogleUpstreamMeta(ctx, upstreamID); errors.Is(metaErr, pgx.ErrNoRows) {
			return ErrUpstreamGone
		} else if metaErr != nil {
			return metaErr
		}
		return s.store.ExpireOpenGoogleOAuthStatesForUpstream(ctx, upstreamID)
	}
	if err != nil {
		return err
	}

	if cred.RevokedAt.Valid {
		if len(cred.TokenCiphertext) > 0 {
			if err := s.store.MarkGoogleOAuthCredentialRevoked(ctx, upstreamID); err != nil {
				return err
			}
		}
		return nil
	}

	if len(cred.TokenCiphertext) > 0 {
		if s.box == nil {
			return ErrNotConfigured
		}
		payload, err := s.unsealTokenPayload(cred.TokenCiphertext)
		if err != nil {
			return fmt.Errorf("google OAuth failed to unseal token for revocation: %w", err)
		}
		token := strings.TrimSpace(payload.RefreshToken)
		if token == "" {
			token = strings.TrimSpace(payload.AccessToken)
		}
		if token != "" {
			if err := s.revokeRemoteToken(ctx, token); err != nil {
				return err
			}
		}
	}

	if err := s.store.MarkGoogleOAuthCredentialRevoked(ctx, upstreamID); err != nil {
		return err
	}
	return s.store.ExpireOpenGoogleOAuthStatesForUpstream(ctx, upstreamID)
}

func (s *BYOSource) revokeRemoteToken(ctx context.Context, token string) error {
	form := url.Values{}
	form.Set("token", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.logger.Warn("google_oauth.revoke_request_failed")
		return errors.New("google OAuth revoke token request failed")
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxOAuthResponseBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("google OAuth revoke token response read failed")
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{
			Operation:  "revoke token",
			RetryAfter: parseRetryAfter(s.now().UTC(), resp.Header.Get("Retry-After"), s.maxRetryAfter),
		}
	}
	oauthErr := parseOAuthErrorCode(body)
	if resp.StatusCode == http.StatusBadRequest && oauthErr == "invalid_token" {
		return nil
	}
	s.logger.Warn("google_oauth.revoke_http_error", "status_code", resp.StatusCode, "oauth_error", oauthErr)
	return &APIError{
		Operation:  "revoke token",
		StatusCode: resp.StatusCode,
		OAuthError: oauthErr,
	}
}

type tokenEndpointResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

func (s *BYOSource) postTokenForm(ctx context.Context, form url.Values, operation string) (tokenEndpointResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenEndpointResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return tokenEndpointResponse{}, ctx.Err()
		}
		s.logger.Warn("google_oauth.token_request_failed", "operation", operation)
		return tokenEndpointResponse{}, fmt.Errorf("google OAuth %s request failed", operation)
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, maxOAuthResponseBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return tokenEndpointResponse{}, err
		}
		if ctx.Err() != nil {
			return tokenEndpointResponse{}, ctx.Err()
		}
		return tokenEndpointResponse{}, fmt.Errorf("google OAuth %s response read failed", operation)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return tokenEndpointResponse{}, &RateLimitError{
			Operation:  operation,
			RetryAfter: parseRetryAfter(s.now().UTC(), resp.Header.Get("Retry-After"), s.maxRetryAfter),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		oauthErr := parseOAuthErrorCode(body)
		apiErr := &APIError{
			Operation:  operation,
			StatusCode: resp.StatusCode,
			OAuthError: oauthErr,
		}
		if isOAuthTerminalAuthError(oauthErr) {
			apiErr.Err = ErrAuthFailed
		}
		s.logger.Warn("google_oauth.token_http_error",
			"operation", operation,
			"status_code", resp.StatusCode,
			"oauth_error", oauthErr,
		)
		return tokenEndpointResponse{}, apiErr
	}

	var parsed tokenEndpointResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return tokenEndpointResponse{}, fmt.Errorf("google OAuth %s returned an invalid response", operation)
	}
	return parsed, nil
}

type sealedTokenPayload struct {
	RefreshToken         string    `json:"refresh_token"`
	AccessToken          string    `json:"access_token"`
	AccessTokenExpiresAt time.Time `json:"access_token_expires_at"`
	TokenType            string    `json:"token_type"`
}

func (s *BYOSource) sealTokenPayload(payload sealedTokenPayload) ([]byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return s.box.Seal(encoded)
}

func (s *BYOSource) unsealTokenPayload(ciphertext []byte) (sealedTokenPayload, error) {
	plaintext, err := s.box.Open(ciphertext)
	if err != nil {
		return sealedTokenPayload{}, err
	}
	var payload sealedTokenPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return sealedTokenPayload{}, err
	}
	return payload, nil
}

func (s *BYOSource) isAccessTokenFresh(payload sealedTokenPayload) bool {
	return payload.AccessToken != "" && s.now().UTC().Add(accessTokenRefreshMargin).Before(payload.AccessTokenExpiresAt)
}

func (s *BYOSource) markStateFailed(ctx context.Context, stateHash []byte, errorCode string) {
	if err := s.store.MarkGoogleOAuthStateFailed(ctx, store.MarkGoogleOAuthStateFailedParams{
		ErrorCode: errorCode,
		StateHash: stateHash,
	}); err != nil {
		s.logger.Warn("google_oauth.mark_state_failed_error", "error_code", errorCode)
	}
}

func generateRandomBase64URL(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func normalizeScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		trimmed := strings.TrimSpace(scope)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func parseScopeList(raw string) []string {
	return normalizeScopes(strings.Fields(raw))
}

func scopesCover(granted, requested []string) bool {
	if len(requested) == 0 {
		return true
	}
	grantedSet := make(map[string]struct{}, len(granted))
	for _, scope := range granted {
		if trimmed := strings.TrimSpace(scope); trimmed != "" {
			grantedSet[trimmed] = struct{}{}
		}
	}
	for _, req := range requested {
		req = strings.TrimSpace(req)
		if req == "" {
			continue
		}
		if !scopeCoveredBySet(grantedSet, req) {
			return false
		}
	}
	return true
}

func scopeCoveredBySet(granted map[string]struct{}, required string) bool {
	if _, ok := granted[required]; ok {
		return true
	}
	if _, hasFull := granted[scopeCalendarFull]; hasFull {
		if required == scopeCalendarFull || strings.HasPrefix(required, scopeCalendarFull+".") {
			return true
		}
	}
	if _, hasReadonly := granted[scopeCalendarReadonly]; hasReadonly {
		switch required {
		case ScopeCalendarListReadonly, ScopeCalendarFreeBusy, scopeCalendarEventsReadonly:
			return true
		}
	}
	if _, hasEventsFreeBusy := granted[scopeCalendarEventsFreeBusy]; hasEventsFreeBusy {
		if required == ScopeCalendarFreeBusy {
			return true
		}
	}
	return false
}

func readBoundedBody(reader io.Reader, limit int64) ([]byte, error) {
	bounded := io.LimitReader(reader, limit+1)
	data, err := io.ReadAll(bounded)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

func parseOAuthErrorCode(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	return sanitizeOAuthErrorCode(payload.Error)
}

func sanitizeOAuthErrorCode(raw string) string {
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
	return strings.ToLower(b.String())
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
