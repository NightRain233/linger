-- +goose Up
-- Native Google OAuth credentials and short-lived PKCE authorization states.
-- Token payloads and PKCE verifiers are sealed with secretbox; only the
-- SHA-256 digest of the state token is stored in google_oauth_states.
CREATE TABLE google_oauth_credentials (
    upstream_id text PRIMARY KEY REFERENCES external_connection_upstreams(upstream_id) ON DELETE CASCADE,
    account_id text NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    auth_mode text NOT NULL CHECK (auth_mode IN ('byo', 'broker', 'desktop')),
    granted_scopes text[] NOT NULL DEFAULT '{}',
    token_ciphertext bytea NOT NULL,
    google_sub text,
    email text,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_google_oauth_credentials_account_id
    ON google_oauth_credentials (account_id);

CREATE TABLE google_oauth_states (
    state_hash bytea PRIMARY KEY,
    upstream_id text NOT NULL REFERENCES external_connection_upstreams(upstream_id) ON DELETE CASCADE,
    account_id text NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    pkce_verifier_ciphertext bytea NOT NULL,
    redirect_uri text NOT NULL,
    post_auth_redirect_url text,
    requested_scopes text[] NOT NULL DEFAULT '{}',
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    failed_at timestamp with time zone,
    error_code text,
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_google_oauth_states_upstream_id
    ON google_oauth_states (upstream_id, created_at DESC);

CREATE INDEX idx_google_oauth_states_expires_at
    ON google_oauth_states (expires_at);

-- +goose Down
DROP TABLE google_oauth_states;
DROP TABLE google_oauth_credentials;
