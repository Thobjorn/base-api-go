-- Server-side sessions (internal/auth/sessionpg).
CREATE TABLE auth_sessions (
    -- SHA-256 of the session identifier: the identifier itself is never stored.
    id_hash    BYTEA       PRIMARY KEY,
    -- Actor identifier (sub claim), to revoke every session of a user.
    subject    TEXT        NOT NULL,
    -- Session encrypted with AES-256-GCM (actor and tokens).
    data       BYTEA       NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX auth_sessions_expires_at_idx ON auth_sessions (expires_at);
CREATE INDEX auth_sessions_subject_idx ON auth_sessions (subject);