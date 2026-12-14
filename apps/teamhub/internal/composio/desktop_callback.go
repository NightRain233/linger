package composio

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type desktopCallbackKey struct{}
type omitLoopbackCallbackKey struct{}

var desktopCallbackPattern = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})/oauth/connector/[a-f0-9]{48}$`)

// WithDesktopOAuthCallback accepts only the desktop's one-time loopback URL.
// The hosted browser follows the URL; TeamHub never connects to it.
func WithDesktopOAuthCallback(ctx context.Context, callback *string) (context.Context, error) {
	if callback == nil {
		return ctx, nil
	}
	match := desktopCallbackPattern.FindStringSubmatch(*callback)
	if len(match) == 2 {
		if _, err := strconv.ParseUint(match[1], 10, 16); err == nil {
			return context.WithValue(ctx, desktopCallbackKey{}, *callback), nil
		}
	}
	return nil, errors.New("invalid desktop OAuth callback")
}

// WithoutLoopbackOAuthCallback prevents CreateConnectionLink from sending a
// loopback callback_url to Composio. Remote clients such as a paired phone open
// the Connect Link in their own browser where localhost refers to the phone
// rather than the host; omitting callback_url lets Composio render its own
// completion page instead of redirecting to an unreachable loopback address.
func WithoutLoopbackOAuthCallback(ctx context.Context) context.Context {
	return context.WithValue(ctx, omitLoopbackCallbackKey{}, true)
}

// DesktopOAuthCallback returns the validated one-time desktop loopback callback
// URL attached by WithDesktopOAuthCallback, if any.
func DesktopOAuthCallback(ctx context.Context) (string, bool) {
	callback, ok := ctx.Value(desktopCallbackKey{}).(string)
	return callback, ok && callback != ""
}

// OmitLoopbackOAuthCallback reports whether loopback OAuth callbacks should be
// omitted for this request.
func OmitLoopbackOAuthCallback(ctx context.Context) bool {
	omit, _ := ctx.Value(omitLoopbackCallbackKey{}).(bool)
	return omit
}

// IsLoopbackCallbackURL reports whether raw is a URL whose host is a loopback
// address or localhost.
func IsLoopbackCallbackURL(raw string) bool {
	return isLoopbackCallbackURL(raw)
}

func isLoopbackCallbackURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSpace(parsed.Hostname())
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}
