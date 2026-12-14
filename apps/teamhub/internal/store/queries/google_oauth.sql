-- name: InsertGoogleOAuthState :exec
INSERT INTO google_oauth_states (
    state_hash,
    upstream_id,
    account_id,
    pkce_verifier_ciphertext,
    redirect_uri,
    post_auth_redirect_url,
    requested_scopes,
    expires_at
)
VALUES (
    sqlc.arg(state_hash)::bytea,
    sqlc.arg(upstream_id)::text,
    sqlc.arg(account_id)::text,
    sqlc.arg(pkce_verifier_ciphertext)::bytea,
    sqlc.arg(redirect_uri)::text,
    sqlc.narg(post_auth_redirect_url)::text,
    sqlc.arg(requested_scopes)::text[],
    sqlc.arg(expires_at)::timestamptz
);

-- name: DeleteExpiredGoogleOAuthStates :exec
DELETE FROM google_oauth_states
WHERE expires_at < now() - interval '1 day';

-- name: ConsumeGoogleOAuthState :one
UPDATE google_oauth_states
SET consumed_at = now()
WHERE state_hash = sqlc.arg(state_hash)::bytea
  AND consumed_at IS NULL
  AND expires_at > now()
RETURNING state_hash, upstream_id, account_id, pkce_verifier_ciphertext,
          redirect_uri, post_auth_redirect_url, requested_scopes,
          expires_at, consumed_at, failed_at, error_code, created_at;

-- name: GetGoogleOAuthStateByHash :one
SELECT state_hash, upstream_id, account_id, pkce_verifier_ciphertext,
       redirect_uri, post_auth_redirect_url, requested_scopes,
       expires_at, consumed_at, failed_at, error_code, created_at
FROM google_oauth_states
WHERE state_hash = sqlc.arg(state_hash)::bytea;

-- name: MarkGoogleOAuthStateFailed :exec
UPDATE google_oauth_states
SET failed_at = now(),
    error_code = sqlc.arg(error_code)::text
WHERE state_hash = sqlc.arg(state_hash)::bytea;

-- name: GetLatestGoogleOAuthStateForUpstream :one
SELECT state_hash, upstream_id, account_id, pkce_verifier_ciphertext,
       redirect_uri, post_auth_redirect_url, requested_scopes,
       expires_at, consumed_at, failed_at, error_code, created_at
FROM google_oauth_states
WHERE upstream_id = sqlc.arg(upstream_id)::text
ORDER BY created_at DESC
LIMIT 1;

-- name: UpsertGoogleOAuthCredential :execrows
WITH active_upstream AS MATERIALIZED (
    SELECT upstream_id
    FROM external_connection_upstreams
    WHERE upstream_id = sqlc.arg(upstream_id)::text
      AND revoke_requested_at IS NULL
    FOR SHARE
)
INSERT INTO google_oauth_credentials (
    upstream_id,
    account_id,
    auth_mode,
    granted_scopes,
    token_ciphertext,
    google_sub,
    email
)
SELECT
    active_upstream.upstream_id,
    sqlc.arg(account_id)::text,
    sqlc.arg(auth_mode)::text,
    sqlc.arg(granted_scopes)::text[],
    sqlc.arg(token_ciphertext)::bytea,
    sqlc.narg(google_sub)::text,
    sqlc.narg(email)::text
FROM active_upstream
ON CONFLICT (upstream_id) DO UPDATE SET
    account_id = EXCLUDED.account_id,
    auth_mode = EXCLUDED.auth_mode,
    granted_scopes = EXCLUDED.granted_scopes,
    token_ciphertext = EXCLUDED.token_ciphertext,
    google_sub = COALESCE(EXCLUDED.google_sub, google_oauth_credentials.google_sub),
    email = COALESCE(EXCLUDED.email, google_oauth_credentials.email),
    updated_at = now()
WHERE google_oauth_credentials.revoked_at IS NULL;

-- name: GetGoogleOAuthCredential :one
SELECT upstream_id, account_id, auth_mode, granted_scopes, token_ciphertext,
       google_sub, email, revoked_at, created_at, updated_at
FROM google_oauth_credentials
WHERE upstream_id = sqlc.arg(upstream_id)::text;

-- name: UpdateGoogleOAuthCredentialToken :execrows
UPDATE google_oauth_credentials
SET token_ciphertext = sqlc.arg(token_ciphertext)::bytea,
    updated_at = now()
WHERE upstream_id = sqlc.arg(upstream_id)::text
  AND revoked_at IS NULL;

-- name: MarkGoogleOAuthCredentialRevoked :exec
UPDATE google_oauth_credentials
SET token_ciphertext = '\x'::bytea,
    revoked_at = COALESCE(revoked_at, now()),
    updated_at = now()
WHERE upstream_id = sqlc.arg(upstream_id)::text;

-- name: OwnsGoogleUpstream :one
SELECT (
    EXISTS (SELECT 1 FROM google_oauth_credentials WHERE upstream_id = sqlc.arg(upstream_id)::text)
    OR EXISTS (
        SELECT 1
        FROM external_connection_upstreams
        WHERE upstream_id = sqlc.arg(upstream_id)::text
          AND auth_config_id IN ('google-byo', 'google-broker', 'google-desktop')
    )
)::boolean AS owned;

-- name: GetGoogleUpstreamMeta :one
SELECT upstream_id, account_id, auth_config_id, revoke_requested_at
FROM external_connection_upstreams
WHERE upstream_id = sqlc.arg(upstream_id)::text;

-- name: ExpireOpenGoogleOAuthStatesForUpstream :exec
UPDATE google_oauth_states
SET consumed_at = COALESCE(consumed_at, now()),
    failed_at = COALESCE(failed_at, now()),
    error_code = COALESCE(error_code, 'revoked')
WHERE upstream_id = sqlc.arg(upstream_id)::text
  AND consumed_at IS NULL;
