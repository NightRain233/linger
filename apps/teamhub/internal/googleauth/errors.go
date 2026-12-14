// Package googleauth manages native Google OAuth authorization flows,
// secretbox-sealed token persistence, singleflight token refresh, and
// revocation.
package googleauth

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	// ErrNotConfigured is returned when BYO Google OAuth credentials or secret
	// encryption storage are unavailable.
	ErrNotConfigured = errors.New("google OAuth is not configured")
	// ErrAuthFailed is returned when stored credentials are revoked, missing, or
	// rejected by Google and require reauthorization.
	ErrAuthFailed = errors.New("google OAuth authorization failed")
	// ErrUpstreamGone is returned when the referenced external_connection_upstreams
	// row no longer exists.
	ErrUpstreamGone = errors.New("google OAuth upstream does not exist")
	// ErrStateInvalid is returned when a callback state parameter is missing or
	// does not match any known authorization attempt.
	ErrStateInvalid = errors.New("google OAuth state is invalid")
	// ErrStateConsumed is returned when a callback state token has already been
	// used or closed.
	ErrStateConsumed = errors.New("google OAuth state was already consumed")
	// ErrStateExpired is returned when a callback state token has passed its
	// expiration time.
	ErrStateExpired = errors.New("google OAuth state has expired")
	// ErrAccessDenied is returned when the user declines the Google OAuth consent
	// screen.
	ErrAccessDenied = errors.New("google OAuth access was denied")
	// ErrMissingRefreshToken is returned when Google omits a refresh token and no
	// existing non-revoked refresh token is stored for the upstream.
	ErrMissingRefreshToken = errors.New("google OAuth did not return a refresh token")
	// ErrInsufficientScopes is returned when Google grants fewer scopes than the
	// authorization request required.
	ErrInsufficientScopes = errors.New("google OAuth granted insufficient scopes")
	// ErrResponseTooLarge is returned when a Google OAuth endpoint response
	// exceeds the read limit.
	ErrResponseTooLarge = errors.New("google OAuth response exceeds the read limit")
)

// RateLimitError reports an HTTP 429 response from a Google OAuth endpoint.
type RateLimitError struct {
	Operation  string
	RetryAfter time.Duration
}

// Error returns a secret-free description of the rate limit failure.
func (e *RateLimitError) Error() string {
	return "google OAuth " + e.Operation + " was rate limited"
}

// APIError reports a non-2xx HTTP or OAuth error from a Google OAuth endpoint.
type APIError struct {
	Operation  string
	StatusCode int
	OAuthError string
	Message    string
	Err        error
}

// Error returns a concise, secret-free summary of the OAuth failure.
func (e *APIError) Error() string {
	if e.OAuthError != "" {
		return fmt.Sprintf("google OAuth %s failed with status %d (%s)", e.Operation, e.StatusCode, e.OAuthError)
	}
	if e.Message != "" {
		return fmt.Sprintf("google OAuth %s failed with status %d: %s", e.Operation, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("google OAuth %s failed with status %d", e.Operation, e.StatusCode)
}

// Unwrap returns the wrapped sentinel error, if any.
func (e *APIError) Unwrap() error {
	return e.Err
}

// IsAuthFailure reports whether err is a terminal authorization or credential
// failure that requires user reauthorization rather than retrying.
func IsAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrMissingRefreshToken) || errors.Is(err, ErrInsufficientScopes) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return isOAuthTerminalAuthError(apiErr.OAuthError)
	}
	return false
}

// ErrorStatus extracts the HTTP status code from an APIError or RateLimitError.
func ErrorStatus(err error) (int, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode > 0 {
		return apiErr.StatusCode, true
	}
	var rateErr *RateLimitError
	if errors.As(err, &rateErr) {
		return http.StatusTooManyRequests, true
	}
	return 0, false
}

// isOAuthTerminalAuthError identifies OAuth error codes indicating the user's
// grant itself is revoked, invalid, or denied. Client-configuration errors
// (invalid_client, unauthorized_client) and bare HTTP 401s from the token
// endpoint are excluded so a deployment credential rotation does not expire
// healthy user connections.
func isOAuthTerminalAuthError(oauthError string) bool {
	switch oauthError {
	case "invalid_grant", "invalid_token", "access_denied", "insufficient_scope":
		return true
	default:
		return false
	}
}
