CREATE TABLE auth_session_revocations (
    session_id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX auth_session_revocations_expires_at_idx
    ON auth_session_revocations (expires_at);

CREATE TABLE auth_user_token_cutoffs (
    user_id BIGINT PRIMARY KEY,
    valid_after_ms BIGINT NOT NULL,
    except_session_id TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX auth_user_token_cutoffs_expires_at_idx
    ON auth_user_token_cutoffs (expires_at);
