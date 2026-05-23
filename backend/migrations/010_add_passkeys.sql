CREATE TABLE IF NOT EXISTS webauthn_users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rpid VARCHAR(512) NOT NULL,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    handle BYTEA NOT NULL CHECK (octet_length(handle) BETWEEN 1 AND 64),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (rpid, user_id),
    UNIQUE (rpid, handle)
);

CREATE TABLE IF NOT EXISTS webauthn_credentials (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rpid VARCHAR(512) NOT NULL,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id BYTEA NOT NULL CHECK (octet_length(credential_id) > 0),
    name VARCHAR(255) NOT NULL DEFAULT 'Passkey',
    credential BYTEA NOT NULL CHECK (octet_length(credential) > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at TIMESTAMPTZ,
    UNIQUE (rpid, credential_id)
);

CREATE INDEX IF NOT EXISTS idx_webauthn_credentials_user_id
ON webauthn_credentials (rpid, user_id);

CREATE TABLE IF NOT EXISTS webauthn_sessions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    rpid VARCHAR(512) NOT NULL,
    purpose VARCHAR(32) NOT NULL CHECK (purpose IN ('registration', 'login')),
    user_id UUID REFERENCES users(id) ON DELETE CASCADE,
    session_data BYTEA NOT NULL CHECK (octet_length(session_data) > 0),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_webauthn_sessions_expires_at
ON webauthn_sessions (expires_at);
