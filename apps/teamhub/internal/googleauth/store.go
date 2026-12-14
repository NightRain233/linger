package googleauth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

type credentialStore interface {
	OwnsGoogleUpstream(ctx context.Context, upstreamID string) (bool, error)
	DeleteExpiredGoogleOAuthStatesTx(ctx context.Context, tx pgx.Tx) error
	InsertGoogleOAuthStateTx(ctx context.Context, tx pgx.Tx, arg store.InsertGoogleOAuthStateParams) error
	ConsumeGoogleOAuthState(ctx context.Context, stateHash []byte) (store.GoogleOauthState, error)
	GetGoogleOAuthStateByHash(ctx context.Context, stateHash []byte) (store.GoogleOauthState, error)
	MarkGoogleOAuthStateFailed(ctx context.Context, arg store.MarkGoogleOAuthStateFailedParams) error
	GetLatestGoogleOAuthStateForUpstream(ctx context.Context, upstreamID string) (store.GoogleOauthState, error)
	UpsertGoogleOAuthCredential(ctx context.Context, arg store.UpsertGoogleOAuthCredentialParams) (int64, error)
	GetGoogleOAuthCredential(ctx context.Context, upstreamID string) (store.GoogleOauthCredential, error)
	UpdateGoogleOAuthCredentialToken(ctx context.Context, arg store.UpdateGoogleOAuthCredentialTokenParams) (int64, error)
	MarkGoogleOAuthCredentialRevoked(ctx context.Context, upstreamID string) error
	GetGoogleUpstreamMeta(ctx context.Context, upstreamID string) (store.GetGoogleUpstreamMetaRow, error)
	ExpireOpenGoogleOAuthStatesForUpstream(ctx context.Context, upstreamID string) error
}

type pgCredentialStore struct {
	pool *pgxpool.Pool
}

func (s pgCredentialStore) OwnsGoogleUpstream(ctx context.Context, upstreamID string) (bool, error) {
	return store.New(s.pool).OwnsGoogleUpstream(ctx, upstreamID)
}

func (s pgCredentialStore) DeleteExpiredGoogleOAuthStatesTx(ctx context.Context, tx pgx.Tx) error {
	if tx == nil {
		return errors.New("google OAuth transaction is required")
	}
	return store.New(tx).DeleteExpiredGoogleOAuthStates(ctx)
}

func (s pgCredentialStore) InsertGoogleOAuthStateTx(ctx context.Context, tx pgx.Tx, arg store.InsertGoogleOAuthStateParams) error {
	if tx == nil {
		return errors.New("google OAuth transaction is required")
	}
	return store.New(tx).InsertGoogleOAuthState(ctx, arg)
}

func (s pgCredentialStore) ConsumeGoogleOAuthState(ctx context.Context, stateHash []byte) (store.GoogleOauthState, error) {
	return store.New(s.pool).ConsumeGoogleOAuthState(ctx, stateHash)
}

func (s pgCredentialStore) GetGoogleOAuthStateByHash(ctx context.Context, stateHash []byte) (store.GoogleOauthState, error) {
	return store.New(s.pool).GetGoogleOAuthStateByHash(ctx, stateHash)
}

func (s pgCredentialStore) MarkGoogleOAuthStateFailed(ctx context.Context, arg store.MarkGoogleOAuthStateFailedParams) error {
	return store.New(s.pool).MarkGoogleOAuthStateFailed(ctx, arg)
}

func (s pgCredentialStore) GetLatestGoogleOAuthStateForUpstream(ctx context.Context, upstreamID string) (store.GoogleOauthState, error) {
	return store.New(s.pool).GetLatestGoogleOAuthStateForUpstream(ctx, upstreamID)
}

func (s pgCredentialStore) UpsertGoogleOAuthCredential(ctx context.Context, arg store.UpsertGoogleOAuthCredentialParams) (int64, error) {
	return store.New(s.pool).UpsertGoogleOAuthCredential(ctx, arg)
}

func (s pgCredentialStore) GetGoogleOAuthCredential(ctx context.Context, upstreamID string) (store.GoogleOauthCredential, error) {
	return store.New(s.pool).GetGoogleOAuthCredential(ctx, upstreamID)
}

func (s pgCredentialStore) UpdateGoogleOAuthCredentialToken(ctx context.Context, arg store.UpdateGoogleOAuthCredentialTokenParams) (int64, error) {
	return store.New(s.pool).UpdateGoogleOAuthCredentialToken(ctx, arg)
}

func (s pgCredentialStore) MarkGoogleOAuthCredentialRevoked(ctx context.Context, upstreamID string) error {
	return store.New(s.pool).MarkGoogleOAuthCredentialRevoked(ctx, upstreamID)
}

func (s pgCredentialStore) GetGoogleUpstreamMeta(ctx context.Context, upstreamID string) (store.GetGoogleUpstreamMetaRow, error) {
	return store.New(s.pool).GetGoogleUpstreamMeta(ctx, upstreamID)
}

func (s pgCredentialStore) ExpireOpenGoogleOAuthStatesForUpstream(ctx context.Context, upstreamID string) error {
	return store.New(s.pool).ExpireOpenGoogleOAuthStatesForUpstream(ctx, upstreamID)
}
