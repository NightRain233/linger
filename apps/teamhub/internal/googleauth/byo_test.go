package googleauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/secretbox"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type memoryStore struct {
	mu                 sync.Mutex
	clock              *fakeClock
	upstreams          map[string]store.GetGoogleUpstreamMetaRow
	states             map[string]store.GoogleOauthState
	creds              map[string]store.GoogleOauthCredential
	getUpstreamMetaErr error
}

func newMemoryStore(clock *fakeClock) *memoryStore {
	return &memoryStore{
		clock:     clock,
		upstreams: make(map[string]store.GetGoogleUpstreamMetaRow),
		states:    make(map[string]store.GoogleOauthState),
		creds:     make(map[string]store.GoogleOauthCredential),
	}
}

func (m *memoryStore) addUpstream(upstreamID, accountID, authConfigID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.upstreams[upstreamID] = store.GetGoogleUpstreamMetaRow{
		UpstreamID:   upstreamID,
		AccountID:    accountID,
		AuthConfigID: authConfigID,
	}
}

func (m *memoryStore) markUpstreamRevokeRequested(upstreamID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.upstreams[upstreamID]
	row.RevokeRequestedAt = pgtype.Timestamptz{Time: m.clock.Now(), Valid: true}
	m.upstreams[upstreamID] = row
}

func (m *memoryStore) OwnsGoogleUpstream(_ context.Context, upstreamID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.creds[upstreamID]; ok {
		return true, nil
	}
	if meta, ok := m.upstreams[upstreamID]; ok {
		switch meta.AuthConfigID {
		case "google-byo", "google-broker", "google-desktop":
			return true, nil
		}
	}
	return false, nil
}

func (m *memoryStore) DeleteExpiredGoogleOAuthStatesTx(_ context.Context, _ pgx.Tx) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := m.clock.Now().Add(-24 * time.Hour)
	for key, row := range m.states {
		if row.ExpiresAt.Time.Before(cutoff) {
			delete(m.states, key)
		}
	}
	return nil
}

func (m *memoryStore) InsertGoogleOAuthStateTx(_ context.Context, _ pgx.Tx, arg store.InsertGoogleOAuthStateParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	hashCopy := append([]byte(nil), arg.StateHash...)
	cipherCopy := append([]byte(nil), arg.PkceVerifierCiphertext...)
	scopesCopy := append([]string(nil), arg.RequestedScopes...)
	m.states[hex.EncodeToString(hashCopy)] = store.GoogleOauthState{
		StateHash:              hashCopy,
		UpstreamID:             arg.UpstreamID,
		AccountID:              arg.AccountID,
		PkceVerifierCiphertext: cipherCopy,
		RedirectUri:            arg.RedirectUri,
		PostAuthRedirectUrl:    arg.PostAuthRedirectUrl,
		RequestedScopes:        scopesCopy,
		ExpiresAt:              arg.ExpiresAt,
		CreatedAt:              pgtype.Timestamptz{Time: now, Valid: true},
	}
	return nil
}

func (m *memoryStore) ConsumeGoogleOAuthState(_ context.Context, stateHash []byte) (store.GoogleOauthState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := hex.EncodeToString(stateHash)
	row, ok := m.states[key]
	if !ok {
		return store.GoogleOauthState{}, pgx.ErrNoRows
	}
	now := m.clock.Now()
	if row.ConsumedAt.Valid || !row.ExpiresAt.Time.After(now) {
		return store.GoogleOauthState{}, pgx.ErrNoRows
	}
	row.ConsumedAt = pgtype.Timestamptz{Time: now, Valid: true}
	m.states[key] = row
	return cloneState(row), nil
}

func (m *memoryStore) GetGoogleOAuthStateByHash(_ context.Context, stateHash []byte) (store.GoogleOauthState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.states[hex.EncodeToString(stateHash)]
	if !ok {
		return store.GoogleOauthState{}, pgx.ErrNoRows
	}
	return cloneState(row), nil
}

func (m *memoryStore) MarkGoogleOAuthStateFailed(_ context.Context, arg store.MarkGoogleOAuthStateFailedParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := hex.EncodeToString(arg.StateHash)
	row, ok := m.states[key]
	if !ok {
		return nil
	}
	row.FailedAt = pgtype.Timestamptz{Time: m.clock.Now(), Valid: true}
	row.ErrorCode = pgtype.Text{String: arg.ErrorCode, Valid: true}
	m.states[key] = row
	return nil
}

func (m *memoryStore) GetLatestGoogleOAuthStateForUpstream(_ context.Context, upstreamID string) (store.GoogleOauthState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var latest store.GoogleOauthState
	found := false
	for _, row := range m.states {
		if row.UpstreamID != upstreamID {
			continue
		}
		if !found || row.CreatedAt.Time.After(latest.CreatedAt.Time) {
			latest = row
			found = true
		}
	}
	if !found {
		return store.GoogleOauthState{}, pgx.ErrNoRows
	}
	return cloneState(latest), nil
}

func (m *memoryStore) UpsertGoogleOAuthCredential(_ context.Context, arg store.UpsertGoogleOAuthCredentialParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta, ok := m.upstreams[arg.UpstreamID]
	if !ok || meta.RevokeRequestedAt.Valid {
		return 0, nil
	}
	prev, exists := m.creds[arg.UpstreamID]
	if exists && prev.RevokedAt.Valid {
		return 0, nil
	}
	now := m.clock.Now()
	googleSub := arg.GoogleSub
	if !googleSub.Valid && exists {
		googleSub = prev.GoogleSub
	}
	email := arg.Email
	if !email.Valid && exists {
		email = prev.Email
	}
	createdAt := pgtype.Timestamptz{Time: now, Valid: true}
	if exists {
		createdAt = prev.CreatedAt
	}
	m.creds[arg.UpstreamID] = store.GoogleOauthCredential{
		UpstreamID:      arg.UpstreamID,
		AccountID:       arg.AccountID,
		AuthMode:        arg.AuthMode,
		GrantedScopes:   append([]string(nil), arg.GrantedScopes...),
		TokenCiphertext: append([]byte(nil), arg.TokenCiphertext...),
		GoogleSub:       googleSub,
		Email:           email,
		RevokedAt:       pgtype.Timestamptz{},
		CreatedAt:       createdAt,
		UpdatedAt:       pgtype.Timestamptz{Time: now, Valid: true},
	}
	return 1, nil
}

func (m *memoryStore) GetGoogleOAuthCredential(_ context.Context, upstreamID string) (store.GoogleOauthCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cred, ok := m.creds[upstreamID]
	if !ok {
		return store.GoogleOauthCredential{}, pgx.ErrNoRows
	}
	return cloneCred(cred), nil
}

func (m *memoryStore) UpdateGoogleOAuthCredentialToken(_ context.Context, arg store.UpdateGoogleOAuthCredentialTokenParams) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cred, ok := m.creds[arg.UpstreamID]
	if !ok || cred.RevokedAt.Valid {
		return 0, nil
	}
	cred.TokenCiphertext = append([]byte(nil), arg.TokenCiphertext...)
	cred.UpdatedAt = pgtype.Timestamptz{Time: m.clock.Now(), Valid: true}
	m.creds[arg.UpstreamID] = cred
	return 1, nil
}

func (m *memoryStore) MarkGoogleOAuthCredentialRevoked(_ context.Context, upstreamID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cred, ok := m.creds[upstreamID]
	if !ok {
		return nil
	}
	cred.TokenCiphertext = []byte{}
	if !cred.RevokedAt.Valid {
		cred.RevokedAt = pgtype.Timestamptz{Time: m.clock.Now(), Valid: true}
	}
	cred.UpdatedAt = pgtype.Timestamptz{Time: m.clock.Now(), Valid: true}
	m.creds[upstreamID] = cred
	return nil
}

func (m *memoryStore) setGetUpstreamMetaErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getUpstreamMetaErr = err
}

func (m *memoryStore) GetGoogleUpstreamMeta(_ context.Context, upstreamID string) (store.GetGoogleUpstreamMetaRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getUpstreamMetaErr != nil {
		return store.GetGoogleUpstreamMetaRow{}, m.getUpstreamMetaErr
	}
	meta, ok := m.upstreams[upstreamID]
	if !ok {
		return store.GetGoogleUpstreamMetaRow{}, pgx.ErrNoRows
	}
	return meta, nil
}

func (m *memoryStore) ExpireOpenGoogleOAuthStatesForUpstream(_ context.Context, upstreamID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()
	for key, row := range m.states {
		if row.UpstreamID != upstreamID || row.ConsumedAt.Valid {
			continue
		}
		row.ConsumedAt = pgtype.Timestamptz{Time: now, Valid: true}
		if !row.FailedAt.Valid {
			row.FailedAt = pgtype.Timestamptz{Time: now, Valid: true}
		}
		if !row.ErrorCode.Valid {
			row.ErrorCode = pgtype.Text{String: "revoked", Valid: true}
		}
		m.states[key] = row
	}
	return nil
}

func cloneState(s store.GoogleOauthState) store.GoogleOauthState {
	s.StateHash = append([]byte(nil), s.StateHash...)
	s.PkceVerifierCiphertext = append([]byte(nil), s.PkceVerifierCiphertext...)
	s.RequestedScopes = append([]string(nil), s.RequestedScopes...)
	return s
}

func cloneCred(c store.GoogleOauthCredential) store.GoogleOauthCredential {
	c.GrantedScopes = append([]string(nil), c.GrantedScopes...)
	c.TokenCiphertext = append([]byte(nil), c.TokenCiphertext...)
	return c
}

func newTestBox(t *testing.T) *secretbox.Box {
	t.Helper()
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestBYOSourceConfiguredRequiresSecretsAndBox(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	box := newTestBox(t)

	cases := []struct {
		name string
		cfg  BYOConfig
		st   credentialStore
		want bool
	}{
		{
			name: "missing secretbox",
			cfg:  BYOConfig{ClientID: "cid", ClientSecret: "csec", PublicWebURL: "https://app.example.test"},
			st:   st,
			want: false,
		},
		{
			name: "missing client id",
			cfg:  BYOConfig{Box: box, ClientSecret: "csec", PublicWebURL: "https://app.example.test"},
			st:   st,
			want: false,
		},
		{
			name: "missing client secret",
			cfg:  BYOConfig{Box: box, ClientID: "cid", PublicWebURL: "https://app.example.test"},
			st:   st,
			want: false,
		},
		{
			name: "missing public web url",
			cfg:  BYOConfig{Box: box, ClientID: "cid", ClientSecret: "csec"},
			st:   st,
			want: false,
		},
		{
			name: "missing store",
			cfg:  BYOConfig{Box: box, ClientID: "cid", ClientSecret: "csec", PublicWebURL: "https://app.example.test"},
			st:   nil,
			want: false,
		},
		{
			name: "fully configured",
			cfg:  BYOConfig{Box: box, ClientID: "cid", ClientSecret: "csec", PublicWebURL: "https://app.example.test"},
			st:   st,
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := newBYOSourceWithStore(tc.cfg, tc.st)
			if got := src.Configured(); got != tc.want {
				t.Fatalf("Configured() = %v, want %v", got, tc.want)
			}
			if !tc.want {
				if _, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_1"}); !errors.Is(err, ErrNotConfigured) {
					t.Fatalf("StartAuthTx() error = %v, want ErrNotConfigured", err)
				}
			}
		})
	}
}

func TestStartAuthAndCompleteCallbackHappyPathAndReplayProtection(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_1", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var tokenCalls atomic.Int32
	var receivedForm url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		tokenCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receivedForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.fresh-access-token",
			"refresh_token": "1//fresh-refresh-token",
			"expires_in":    3600,
			"token_type":    "Bearer",
			"scope":         strings.Join(CalendarScopes(), " "),
		})
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "client-123",
		ClientSecret: "secret-456",
		PublicWebURL: "https://app.example.test/",
		TokenURL:     server.URL + "/token",
		RevokeURL:    server.URL + "/revoke",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	started, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{
		AccountID:           "acct_1",
		UpstreamID:          "up_1",
		PostAuthRedirectURL: "https://app.example.test/oauth/done",
	})
	if err != nil {
		t.Fatalf("StartAuthTx() error = %v", err)
	}
	if !started.ExpiresAt.Equal(clock.Now().Add(15 * time.Minute)) {
		t.Fatalf("ExpiresAt = %v, want %v", started.ExpiresAt, clock.Now().Add(15*time.Minute))
	}

	parsedURL, err := url.Parse(started.AuthURL)
	if err != nil {
		t.Fatalf("url.Parse(AuthURL): %v", err)
	}
	q := parsedURL.Query()
	rawState := q.Get("state")
	challenge := q.Get("code_challenge")
	if rawState == "" || challenge == "" {
		t.Fatalf("missing state or code_challenge in %q", started.AuthURL)
	}
	if q.Get("client_id") != "client-123" ||
		q.Get("redirect_uri") != "https://app.example.test"+CallbackPath ||
		q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("access_type") != "offline" ||
		q.Get("prompt") != "consent" ||
		q.Get("include_granted_scopes") != "true" {
		t.Fatalf("unexpected auth URL query params: %v", q)
	}
	if q.Get("scope") != strings.Join(CalendarScopes(), " ") {
		t.Fatalf("scope = %q, want %q", q.Get("scope"), strings.Join(CalendarScopes(), " "))
	}

	// Verify state is hashed in storage and PKCE verifier is sealed, not plaintext.
	stateSum := sha256.Sum256([]byte(rawState))
	storedState, err := st.GetGoogleOAuthStateByHash(t.Context(), stateSum[:])
	if err != nil {
		t.Fatalf("GetGoogleOAuthStateByHash: %v", err)
	}
	if bytes.Contains(storedState.StateHash, []byte(rawState)) {
		t.Fatal("raw state token appeared in stored state hash")
	}
	plainVerifier, err := box.Open(storedState.PkceVerifierCiphertext)
	if err != nil {
		t.Fatalf("failed to open sealed PKCE verifier: %v", err)
	}
	if bytes.Contains(storedState.PkceVerifierCiphertext, plainVerifier) {
		t.Fatal("plaintext PKCE verifier leaked into ciphertext")
	}
	verifierSum := sha256.Sum256(plainVerifier)
	if gotChallenge := base64.RawURLEncoding.EncodeToString(verifierSum[:]); gotChallenge != challenge {
		t.Fatalf("S256 challenge mismatch: got %q want %q", gotChallenge, challenge)
	}

	// Before callback completes, upstream must inspect as pending.
	state, err := src.InspectUpstream(t.Context(), "up_1")
	if err != nil || state != UpstreamStatePending {
		t.Fatalf("InspectUpstream() = (%v, %v), want (pending, nil)", state, err)
	}

	// Complete callback happy path.
	cbRes, err := src.CompleteCallback(t.Context(), rawState, "auth-code-xyz", "")
	if err != nil {
		t.Fatalf("CompleteCallback() error = %v", err)
	}
	if cbRes.AccountID != "acct_1" || cbRes.UpstreamID != "up_1" || cbRes.PostAuthRedirectURL != "https://app.example.test/oauth/done" {
		t.Fatalf("unexpected CallbackResult: %+v", cbRes)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", tokenCalls.Load())
	}
	if receivedForm.Get("grant_type") != "authorization_code" ||
		receivedForm.Get("code") != "auth-code-xyz" ||
		receivedForm.Get("client_id") != "client-123" ||
		receivedForm.Get("client_secret") != "secret-456" ||
		receivedForm.Get("redirect_uri") != "https://app.example.test"+CallbackPath ||
		receivedForm.Get("code_verifier") != string(plainVerifier) {
		t.Fatalf("unexpected token exchange form: %v", receivedForm)
	}

	// Stored credential must be encrypted without leaking plaintext tokens.
	cred, err := st.GetGoogleOAuthCredential(t.Context(), "up_1")
	if err != nil {
		t.Fatalf("GetGoogleOAuthCredential: %v", err)
	}
	if bytes.Contains(cred.TokenCiphertext, []byte("ya29.fresh-access-token")) ||
		bytes.Contains(cred.TokenCiphertext, []byte("1//fresh-refresh-token")) {
		t.Fatal("plaintext token leaked into token_ciphertext")
	}
	if cred.AuthMode != AuthModeBYO {
		t.Fatalf("AuthMode = %q, want %q", cred.AuthMode, AuthModeBYO)
	}

	// Upstream is now active and AccessToken returns cached token without hitting Google.
	state, err = src.InspectUpstream(t.Context(), "up_1")
	if err != nil || state != UpstreamStateActive {
		t.Fatalf("InspectUpstream() = (%v, %v), want (active, nil)", state, err)
	}
	tok, err := src.AccessToken(t.Context(), "up_1")
	if err != nil || tok != "ya29.fresh-access-token" {
		t.Fatalf("AccessToken() = (%q, %v), want cached token", tok, err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("cached AccessToken hit token endpoint: calls=%d", tokenCalls.Load())
	}

	// Replaying the same state must fail with ErrStateConsumed and make ZERO extra HTTP calls.
	if _, err := src.CompleteCallback(t.Context(), rawState, "auth-code-xyz", ""); !errors.Is(err, ErrStateConsumed) {
		t.Fatalf("replay CompleteCallback() error = %v, want ErrStateConsumed", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("replay triggered token endpoint call: calls=%d", tokenCalls.Load())
	}
}

func TestCompleteCallbackStateErrorsAndAccessDenied(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_expired", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_denied", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		Now:          clock.Now,
	}, st)

	// Unknown and empty states return ErrStateInvalid.
	if _, err := src.CompleteCallback(t.Context(), "", "code", ""); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("empty state error = %v, want ErrStateInvalid", err)
	}
	if _, err := src.CompleteCallback(t.Context(), "nonexistent-state", "code", ""); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("unknown state error = %v, want ErrStateInvalid", err)
	}

	// Expired state returns ErrStateExpired and InspectUpstream reports expired.
	expStart, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_expired"})
	if err != nil {
		t.Fatal(err)
	}
	expParsed, _ := url.Parse(expStart.AuthURL)
	expState := expParsed.Query().Get("state")

	clock.Advance(16 * time.Minute)
	if _, err := src.CompleteCallback(t.Context(), expState, "code", ""); !errors.Is(err, ErrStateExpired) {
		t.Fatalf("expired state error = %v, want ErrStateExpired", err)
	}
	if inspect, err := src.InspectUpstream(t.Context(), "up_expired"); err != nil || inspect != UpstreamStateExpired {
		t.Fatalf("InspectUpstream(expired) = (%v, %v), want (expired, nil)", inspect, err)
	}

	// Access denied marks state failed and InspectUpstream reports failed.
	denStart, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{
		AccountID:           "acct_1",
		UpstreamID:          "up_denied",
		PostAuthRedirectURL: "https://app.example.test/back",
	})
	if err != nil {
		t.Fatal(err)
	}
	denParsed, _ := url.Parse(denStart.AuthURL)
	denState := denParsed.Query().Get("state")

	res, err := src.CompleteCallback(t.Context(), denState, "", "access_denied")
	if !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("access_denied error = %v, want ErrAccessDenied", err)
	}
	if !res.AccessDenied || res.ErrorCode != "access_denied" || res.UpstreamID != "up_denied" || res.PostAuthRedirectURL != "https://app.example.test/back" {
		t.Fatalf("unexpected access_denied CallbackResult: %+v", res)
	}
	if inspect, err := src.InspectUpstream(t.Context(), "up_denied"); err != nil || inspect != UpstreamStateFailed {
		t.Fatalf("InspectUpstream(denied) = (%v, %v), want (failed, nil)", inspect, err)
	}
}

func TestCompleteCallbackMissingRefreshTokenAndInsufficientScopes(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_norefresh", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_scopes", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_superset", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var responseBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(responseBody)
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		TokenURL:     server.URL + "/token",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	// Missing refresh token on initial grant -> ErrMissingRefreshToken.
	responseBody = map[string]any{
		"access_token": "ya29.only-access",
		"expires_in":   3600,
		"token_type":   "Bearer",
		"scope":        strings.Join(CalendarScopes(), " "),
	}
	s1, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_norefresh"})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := url.Parse(s1.AuthURL)
	if _, err := src.CompleteCallback(t.Context(), u1.Query().Get("state"), "code1", ""); !errors.Is(err, ErrMissingRefreshToken) || !IsAuthFailure(err) {
		t.Fatalf("missing refresh token error = %v, want ErrMissingRefreshToken", err)
	}

	// Insufficient granted scopes -> ErrInsufficientScopes.
	responseBody = map[string]any{
		"access_token":  "ya29.partial-scope",
		"refresh_token": "1//refresh-partial",
		"expires_in":    3600,
		"token_type":    "Bearer",
		"scope":         ScopeCalendarListReadonly,
	}
	s2, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_scopes"})
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(s2.AuthURL)
	if _, err := src.CompleteCallback(t.Context(), u2.Query().Get("state"), "code2", ""); !errors.Is(err, ErrInsufficientScopes) || !IsAuthFailure(err) {
		t.Fatalf("insufficient scopes error = %v, want ErrInsufficientScopes", err)
	}
	if inspect, err := src.InspectUpstream(t.Context(), "up_scopes"); err != nil || inspect != UpstreamStateFailed {
		t.Fatalf("InspectUpstream(insufficient_scopes) = (%v, %v), want (failed, nil)", inspect, err)
	}

	// Superset scope https://www.googleapis.com/auth/calendar covers all calendar scopes.
	responseBody = map[string]any{
		"access_token":  "ya29.full-calendar",
		"refresh_token": "1//refresh-full",
		"expires_in":    3600,
		"token_type":    "Bearer",
		"scope":         "https://www.googleapis.com/auth/calendar",
	}
	s3, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_superset"})
	if err != nil {
		t.Fatal(err)
	}
	u3, _ := url.Parse(s3.AuthURL)
	if _, err := src.CompleteCallback(t.Context(), u3.Query().Get("state"), "code3", ""); err != nil {
		t.Fatalf("superset scope CompleteCallback() error = %v", err)
	}
}

func TestAccessTokenConcurrentRefreshSingleflight(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_sf", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var refreshCalls atomic.Int32
	gate := make(chan struct{})
	inHandler := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		select {
		case inHandler <- struct{}{}:
		default:
		}
		<-gate
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("refresh_token") != "1//initial-refresh" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "ya29.refreshed-once",
			"expires_in":   3600,
			"token_type":   "Bearer",
		})
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		TokenURL:     server.URL + "/token",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	// Seed an expired access token.
	sealed, err := src.sealTokenPayload(sealedTokenPayload{
		RefreshToken:         "1//initial-refresh",
		AccessToken:          "ya29.expired",
		AccessTokenExpiresAt: clock.Now().Add(-5 * time.Minute),
		TokenType:            "Bearer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := st.UpsertGoogleOAuthCredential(t.Context(), store.UpsertGoogleOAuthCredentialParams{
		UpstreamID:      "up_sf",
		AccountID:       "acct_1",
		AuthMode:        AuthModeBYO,
		GrantedScopes:   CalendarScopes(),
		TokenCiphertext: sealed,
	}); err != nil || rows != 1 {
		t.Fatalf("seed upsert = (%d, %v)", rows, err)
	}

	const workers = 16
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = src.AccessToken(t.Context(), "up_sf")
		}(i)
	}
	close(start)

	// Wait until the single leader reaches Google, give peers a moment to join, then release.
	<-inHandler
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls := refreshCalls.Load(); calls != 1 {
		t.Fatalf("refresh endpoint calls = %d, want 1", calls)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error = %v", i, errs[i])
		}
		if results[i] != "ya29.refreshed-once" {
			t.Fatalf("worker %d token = %q, want %q", i, results[i], "ya29.refreshed-once")
		}
	}

	// Verify updated ciphertext was persisted and subsequent AccessToken hits cache.
	cred, err := st.GetGoogleOAuthCredential(t.Context(), "up_sf")
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := src.unsealTokenPayload(cred.TokenCiphertext)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.AccessToken != "ya29.refreshed-once" || persisted.RefreshToken != "1//initial-refresh" {
		t.Fatalf("unexpected persisted token payload: %+v", persisted)
	}
	tok, err := src.AccessToken(t.Context(), "up_sf")
	if err != nil || tok != "ya29.refreshed-once" || refreshCalls.Load() != 1 {
		t.Fatalf("subsequent AccessToken = (%q, %v) calls=%d", tok, err, refreshCalls.Load())
	}
}

func TestAccessTokenRefreshErrorClassification(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	box := newTestBox(t)

	cases := []struct {
		name           string
		status         int
		headers        map[string]string
		body           string
		wantAuthFail   bool
		wantRateLimit  bool
		wantRetryAfter time.Duration
		wantStatus     int
	}{
		{
			name:         "invalid_grant is auth failure",
			status:       http.StatusBadRequest,
			body:         `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`,
			wantAuthFail: true,
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "401 invalid_client is not user auth failure",
			status:       http.StatusUnauthorized,
			body:         `{"error":"invalid_client","error_description":"Unauthorized"}`,
			wantAuthFail: false,
			wantStatus:   http.StatusUnauthorized,
		},
		{
			name:         "400 invalid_client is not user auth failure",
			status:       http.StatusBadRequest,
			body:         `{"error":"invalid_client"}`,
			wantAuthFail: false,
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "400 unauthorized_client is not user auth failure",
			status:       http.StatusBadRequest,
			body:         `{"error":"unauthorized_client"}`,
			wantAuthFail: false,
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "bare 401 without user-grant oauth error is not user auth failure",
			status:       http.StatusUnauthorized,
			body:         `unauthorized`,
			wantAuthFail: false,
			wantStatus:   http.StatusUnauthorized,
		},
		{
			name:           "429 with Retry-After returns RateLimitError",
			status:         http.StatusTooManyRequests,
			headers:        map[string]string{"Retry-After": "45"},
			body:           `{"error":"rate_limit_exceeded"}`,
			wantAuthFail:   false,
			wantRateLimit:  true,
			wantRetryAfter: 45 * time.Second,
			wantStatus:     http.StatusTooManyRequests,
		},
		{
			name:         "503 is transient and not auth failure",
			status:       http.StatusServiceUnavailable,
			body:         `service unavailable`,
			wantAuthFail: false,
			wantStatus:   http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemoryStore(clock)
			st.addUpstream("up_err", "acct_1", AuthConfigIDBYO)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			src := newBYOSourceWithStore(BYOConfig{
				Box:          box,
				ClientID:     "cid",
				ClientSecret: "csec",
				PublicWebURL: "https://app.example.test",
				TokenURL:     server.URL + "/token",
				HTTPClient:   server.Client(),
				Now:          clock.Now,
			}, st)

			sealed, err := src.sealTokenPayload(sealedTokenPayload{
				RefreshToken:         "1//refresh",
				AccessToken:          "ya29.expired",
				AccessTokenExpiresAt: clock.Now().Add(-time.Minute),
				TokenType:            "Bearer",
			})
			if err != nil {
				t.Fatal(err)
			}
			if rows, err := st.UpsertGoogleOAuthCredential(t.Context(), store.UpsertGoogleOAuthCredentialParams{
				UpstreamID:      "up_err",
				AccountID:       "acct_1",
				AuthMode:        AuthModeBYO,
				GrantedScopes:   CalendarScopes(),
				TokenCiphertext: sealed,
			}); err != nil || rows != 1 {
				t.Fatalf("seed upsert = (%d, %v)", rows, err)
			}

			_, err = src.AccessToken(t.Context(), "up_err")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := IsAuthFailure(err); got != tc.wantAuthFail {
				t.Fatalf("IsAuthFailure(%v) = %v, want %v", err, got, tc.wantAuthFail)
			}
			status, ok := ErrorStatus(err)
			if !ok || status != tc.wantStatus {
				t.Fatalf("ErrorStatus(%v) = (%d, %v), want (%d, true)", err, status, ok, tc.wantStatus)
			}
			var rl *RateLimitError
			if errors.As(err, &rl) != tc.wantRateLimit {
				t.Fatalf("RateLimitError match = %v, want %v (err=%v)", errors.As(err, &rl), tc.wantRateLimit, err)
			}
			if tc.wantRateLimit && rl.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("RetryAfter = %v, want %v", rl.RetryAfter, tc.wantRetryAfter)
			}
		})
	}
}

func TestForceRefreshDeduplicatesAndNeverResurrectsRevokedCredential(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_force", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_revoked_race", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var calls atomic.Int32
	var revokeDuringCall atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if revokeDuringCall.Load() {
			// Simulate concurrent revocation committing while refresh is in flight.
			_ = st.MarkGoogleOAuthCredentialRevoked(r.Context(), "up_revoked_race")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "ya29.forced-new",
			"expires_in":   3600,
			"token_type":   "Bearer",
		})
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		TokenURL:     server.URL + "/token",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	seed := func(upstreamID, accessToken string) {
		sealed, err := src.sealTokenPayload(sealedTokenPayload{
			RefreshToken:         "1//refresh",
			AccessToken:          accessToken,
			AccessTokenExpiresAt: clock.Now().Add(30 * time.Minute),
			TokenType:            "Bearer",
		})
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := st.UpsertGoogleOAuthCredential(t.Context(), store.UpsertGoogleOAuthCredentialParams{
			UpstreamID:      upstreamID,
			AccountID:       "acct_1",
			AuthMode:        AuthModeBYO,
			GrantedScopes:   CalendarScopes(),
			TokenCiphertext: sealed,
		}); err != nil || rows != 1 {
			t.Fatalf("seed upsert = (%d, %v)", rows, err)
		}
	}

	// 1. ForceRefresh replaces rejected token once; a second ForceRefresh with
	// the same stale failedToken returns the already-refreshed token without
	// calling Google again.
	seed("up_force", "ya29.stale-rejected")
	tok1, err := src.ForceRefresh(t.Context(), "up_force", "ya29.stale-rejected")
	if err != nil || tok1 != "ya29.forced-new" {
		t.Fatalf("first ForceRefresh = (%q, %v), want ya29.forced-new", tok1, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after first ForceRefresh = %d, want 1", calls.Load())
	}
	tok2, err := src.ForceRefresh(t.Context(), "up_force", "ya29.stale-rejected")
	if err != nil || tok2 != "ya29.forced-new" {
		t.Fatalf("second ForceRefresh = (%q, %v), want ya29.forced-new", tok2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("redundant Google call made on stale ForceRefresh: calls=%d", calls.Load())
	}

	// 2. Concurrent revocation during refresh must fail with ErrAuthFailed and
	// leave ciphertext wiped (never resurrecting the revoked credential).
	seed("up_revoked_race", "ya29.about-to-revoke")
	revokeDuringCall.Store(true)
	if _, err := src.ForceRefresh(t.Context(), "up_revoked_race", "ya29.about-to-revoke"); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("ForceRefresh during revoke error = %v, want ErrAuthFailed", err)
	}
	cred, err := st.GetGoogleOAuthCredential(t.Context(), "up_revoked_race")
	if err != nil {
		t.Fatal(err)
	}
	if !cred.RevokedAt.Valid || len(cred.TokenCiphertext) != 0 {
		t.Fatalf("revoked credential was resurrected: revoked=%v ciphertextLen=%d", cred.RevokedAt.Valid, len(cred.TokenCiphertext))
	}
}

func TestRevokeLifecycleIdempotencyAndRetryOnTransientFailure(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_ok", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_invalid_token", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_retry", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_never_completed", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var revokeCalls atomic.Int32
	var mode atomic.Int32 // 0=200, 1=400 invalid_token, 2=503
	var lastToken atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revokeCalls.Add(1)
		_ = r.ParseForm()
		lastToken.Store(r.PostForm.Get("token"))
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusOK)
		case 1:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		RevokeURL:    server.URL + "/revoke",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	seedCred := func(upstreamID, refreshToken string) {
		sealed, err := src.sealTokenPayload(sealedTokenPayload{
			RefreshToken:         refreshToken,
			AccessToken:          "ya29.access",
			AccessTokenExpiresAt: clock.Now().Add(time.Hour),
			TokenType:            "Bearer",
		})
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := st.UpsertGoogleOAuthCredential(t.Context(), store.UpsertGoogleOAuthCredentialParams{
			UpstreamID:      upstreamID,
			AccountID:       "acct_1",
			AuthMode:        AuthModeBYO,
			GrantedScopes:   CalendarScopes(),
			TokenCiphertext: sealed,
		}); err != nil || rows != 1 {
			t.Fatalf("seed upsert = (%d, %v)", rows, err)
		}
	}

	// 1. Happy path revoke: calls /revoke with refresh token, wipes ciphertext, stamps revoked_at.
	seedCred("up_ok", "1//refresh-ok")
	mode.Store(0)
	if err := src.Revoke(t.Context(), "up_ok"); err != nil {
		t.Fatalf("Revoke(up_ok) error = %v", err)
	}
	if got, _ := lastToken.Load().(string); got != "1//refresh-ok" {
		t.Fatalf("revoked token = %q, want 1//refresh-ok", got)
	}
	cred, err := st.GetGoogleOAuthCredential(t.Context(), "up_ok")
	if err != nil {
		t.Fatal(err)
	}
	if !cred.RevokedAt.Valid || len(cred.TokenCiphertext) != 0 {
		t.Fatalf("expected revoked credential with wiped ciphertext: revoked=%v len=%d", cred.RevokedAt.Valid, len(cred.TokenCiphertext))
	}
	if state, err := src.InspectUpstream(t.Context(), "up_ok"); err != nil || state != UpstreamStateRevoked {
		t.Fatalf("InspectUpstream(up_ok) = (%v, %v), want (revoked, nil)", state, err)
	}

	// Second Revoke is an idempotent no-op with ZERO extra HTTP calls.
	callsBefore := revokeCalls.Load()
	if err := src.Revoke(t.Context(), "up_ok"); err != nil {
		t.Fatalf("second Revoke(up_ok) error = %v", err)
	}
	if revokeCalls.Load() != callsBefore {
		t.Fatalf("second Revoke made an HTTP call: before=%d after=%d", callsBefore, revokeCalls.Load())
	}

	// 2. HTTP 400 invalid_token is treated as idempotent success and wipes ciphertext.
	seedCred("up_invalid_token", "1//already-revoked")
	mode.Store(1)
	if err := src.Revoke(t.Context(), "up_invalid_token"); err != nil {
		t.Fatalf("Revoke(up_invalid_token) error = %v", err)
	}
	cred, err = st.GetGoogleOAuthCredential(t.Context(), "up_invalid_token")
	if err != nil {
		t.Fatal(err)
	}
	if !cred.RevokedAt.Valid || len(cred.TokenCiphertext) != 0 {
		t.Fatalf("invalid_token revoke did not wipe ciphertext: revoked=%v len=%d", cred.RevokedAt.Valid, len(cred.TokenCiphertext))
	}

	// 3. Transient HTTP 503 returns error AND preserves ciphertext so retry succeeds.
	seedCred("up_retry", "1//retry-me")
	mode.Store(2)
	if err := src.Revoke(t.Context(), "up_retry"); err == nil {
		t.Fatal("Revoke on 503 unexpectedly succeeded")
	}
	cred, err = st.GetGoogleOAuthCredential(t.Context(), "up_retry")
	if err != nil {
		t.Fatal(err)
	}
	if cred.RevokedAt.Valid || len(cred.TokenCiphertext) == 0 {
		t.Fatalf("503 revoke prematurely wiped ciphertext: revoked=%v len=%d", cred.RevokedAt.Valid, len(cred.TokenCiphertext))
	}
	mode.Store(0)
	if err := src.Revoke(t.Context(), "up_retry"); err != nil {
		t.Fatalf("retry Revoke(up_retry) error = %v", err)
	}
	cred, err = st.GetGoogleOAuthCredential(t.Context(), "up_retry")
	if err != nil {
		t.Fatal(err)
	}
	if !cred.RevokedAt.Valid || len(cred.TokenCiphertext) != 0 {
		t.Fatalf("retry Revoke did not wipe ciphertext: revoked=%v len=%d", cred.RevokedAt.Valid, len(cred.TokenCiphertext))
	}

	// 4. Revoke on never-completed upstream expires open states cleanly.
	started, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{AccountID: "acct_1", UpstreamID: "up_never_completed"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(started.AuthURL)
	if err := src.Revoke(t.Context(), "up_never_completed"); err != nil {
		t.Fatalf("Revoke(up_never_completed) error = %v", err)
	}
	if _, err := src.CompleteCallback(t.Context(), parsed.Query().Get("state"), "late-code", ""); !errors.Is(err, ErrStateConsumed) {
		t.Fatalf("callback after revoke error = %v, want ErrStateConsumed", err)
	}

	// 5. Revoke and InspectUpstream on unknown upstream return ErrUpstreamGone.
	if err := src.Revoke(t.Context(), "up_missing"); !errors.Is(err, ErrUpstreamGone) {
		t.Fatalf("Revoke(up_missing) error = %v, want ErrUpstreamGone", err)
	}
	if _, err := src.InspectUpstream(t.Context(), "up_missing"); !errors.Is(err, ErrUpstreamGone) {
		t.Fatalf("InspectUpstream(up_missing) error = %v, want ErrUpstreamGone", err)
	}

	// 6. OwnsUpstream distinguishes native Google upstreams from Composio upstreams.
	st.addUpstream("up_composio", "acct_1", "ac_composio_123")
	if owned, err := src.OwnsUpstream(t.Context(), "up_ok"); err != nil || !owned {
		t.Fatalf("OwnsUpstream(up_ok) = (%v, %v), want (true, nil)", owned, err)
	}
	if owned, err := src.OwnsUpstream(t.Context(), "up_composio"); err != nil || owned {
		t.Fatalf("OwnsUpstream(up_composio) = (%v, %v), want (false, nil)", owned, err)
	}

	// 7. InspectUpstream returns revoked when external_connection_upstreams.revoke_requested_at is set.
	st.addUpstream("up_revoking", "acct_1", AuthConfigIDBYO)
	st.markUpstreamRevokeRequested("up_revoking")
	if state, err := src.InspectUpstream(t.Context(), "up_revoking"); err != nil || state != UpstreamStateRevoked {
		t.Fatalf("InspectUpstream(up_revoking) = (%v, %v), want (revoked, nil)", state, err)
	}
}

func TestCompleteCallbackDisconnectRacePreventsPersistingRevokedUpstream(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_revoked_before", "acct_1", AuthConfigIDBYO)
	st.addUpstream("up_revoked_during", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var tokenCalls atomic.Int32
	var revokeCalls atomic.Int32
	var revokedToken atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			// Simulate disconnect committing revoke_requested_at while token exchange is in flight.
			st.markUpstreamRevokeRequested("up_revoked_during")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.raced-access",
				"refresh_token": "1//raced-refresh",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"scope":         strings.Join(CalendarScopes(), " "),
			})
		case "/revoke":
			revokeCalls.Add(1)
			_ = r.ParseForm()
			revokedToken.Store(r.PostForm.Get("token"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		TokenURL:     server.URL + "/token",
		RevokeURL:    server.URL + "/revoke",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	// 1. Revoke requested before CompleteCallback short-circuits before Google token exchange.
	beforeStart, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{
		AccountID:           "acct_1",
		UpstreamID:          "up_revoked_before",
		PostAuthRedirectURL: "https://app.example.test/done",
	})
	if err != nil {
		t.Fatal(err)
	}
	beforeURL, _ := url.Parse(beforeStart.AuthURL)
	st.markUpstreamRevokeRequested("up_revoked_before")

	beforeRes, err := src.CompleteCallback(t.Context(), beforeURL.Query().Get("state"), "code-before", "")
	if !errors.Is(err, ErrStateExpired) {
		t.Fatalf("pre-revoked CompleteCallback() error = %v, want ErrStateExpired", err)
	}
	if beforeRes.ErrorCode != "revoked" || beforeRes.UpstreamID != "up_revoked_before" {
		t.Fatalf("unexpected pre-revoked CallbackResult: %+v", beforeRes)
	}
	if tokenCalls.Load() != 0 {
		t.Fatalf("pre-revoked callback still called token endpoint: calls=%d", tokenCalls.Load())
	}
	if _, err := st.GetGoogleOAuthCredential(t.Context(), "up_revoked_before"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("pre-revoked callback persisted credential: err=%v", err)
	}

	// 2. Revoke requested mid-token-exchange rejects persistence and best-effort revokes the orphaned token.
	duringStart, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{
		AccountID:           "acct_1",
		UpstreamID:          "up_revoked_during",
		PostAuthRedirectURL: "https://app.example.test/done",
	})
	if err != nil {
		t.Fatal(err)
	}
	duringURL, _ := url.Parse(duringStart.AuthURL)

	duringRes, err := src.CompleteCallback(t.Context(), duringURL.Query().Get("state"), "code-during", "")
	if !errors.Is(err, ErrStateExpired) {
		t.Fatalf("mid-exchange revoked CompleteCallback() error = %v, want ErrStateExpired", err)
	}
	if duringRes.ErrorCode != "revoked" || duringRes.UpstreamID != "up_revoked_during" {
		t.Fatalf("unexpected mid-exchange CallbackResult: %+v", duringRes)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("tokenCalls = %d, want 1", tokenCalls.Load())
	}
	if revokeCalls.Load() != 1 {
		t.Fatalf("revokeCalls = %d, want 1", revokeCalls.Load())
	}
	if got, _ := revokedToken.Load().(string); got != "1//raced-refresh" {
		t.Fatalf("revoked orphan token = %q, want %q", got, "1//raced-refresh")
	}
	if _, err := st.GetGoogleOAuthCredential(t.Context(), "up_revoked_during"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("mid-exchange revoked callback persisted credential: err=%v", err)
	}
	if state, err := src.InspectUpstream(t.Context(), "up_revoked_during"); err != nil || state != UpstreamStateRevoked {
		t.Fatalf("InspectUpstream(up_revoked_during) = (%v, %v), want (revoked, nil)", state, err)
	}
}

func TestCompleteCallbackMarksStateFailedOnUpstreamLookupError(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := newMemoryStore(clock)
	st.addUpstream("up_meta_err", "acct_1", AuthConfigIDBYO)
	box := newTestBox(t)

	var tokenCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	src := newBYOSourceWithStore(BYOConfig{
		Box:          box,
		ClientID:     "cid",
		ClientSecret: "csec",
		PublicWebURL: "https://app.example.test",
		TokenURL:     server.URL + "/token",
		HTTPClient:   server.Client(),
		Now:          clock.Now,
	}, st)

	started, err := src.StartAuthTx(t.Context(), nil, StartAuthInput{
		AccountID:           "acct_1",
		UpstreamID:          "up_meta_err",
		PostAuthRedirectURL: "https://app.example.test/done",
	})
	if err != nil {
		t.Fatal(err)
	}
	parsedURL, _ := url.Parse(started.AuthURL)

	dbErr := errors.New("temporary database outage")
	st.setGetUpstreamMetaErr(dbErr)

	res, err := src.CompleteCallback(t.Context(), parsedURL.Query().Get("state"), "code-123", "")
	if !errors.Is(err, dbErr) {
		t.Fatalf("CompleteCallback() error = %v, want %v", err, dbErr)
	}
	if res.ErrorCode != "upstream_lookup_failed" || res.UpstreamID != "up_meta_err" {
		t.Fatalf("unexpected CallbackResult: %+v", res)
	}
	if tokenCalls.Load() != 0 {
		t.Fatalf("token endpoint called despite upstream lookup error: calls=%d", tokenCalls.Load())
	}

	// Once the database recovers, InspectUpstream must observe failed rather than
	// leaving the connection stuck in pending until state TTL expires.
	st.setGetUpstreamMetaErr(nil)
	state, err := src.InspectUpstream(t.Context(), "up_meta_err")
	if err != nil || state != UpstreamStateFailed {
		t.Fatalf("InspectUpstream(up_meta_err) = (%v, %v), want (failed, nil)", state, err)
	}
}
