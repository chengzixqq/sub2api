SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS usage_billing_retry_queue (
    id BIGSERIAL PRIMARY KEY,
    request_id VARCHAR(255) NOT NULL,
    api_key_id BIGINT NOT NULL,
    user_id BIGINT NOT NULL,
    account_id BIGINT NOT NULL,
    request_fingerprint VARCHAR(64) NOT NULL,
    actual_cost NUMERIC(20,8) NOT NULL,
    payload_version SMALLINT NOT NULL,
    payload JSONB NOT NULL,
    state SMALLINT NOT NULL DEFAULT 0 CHECK (state IN (0,1,2)),
    error_class VARCHAR(32) NOT NULL,
    last_error TEXT,
    degraded VARCHAR(32),
    non_connection_since TIMESTAMPTZ,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    origin_instance TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    available_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claimed_at TIMESTAMPTZ,
    claimed_by TEXT,
    resolved_at TIMESTAMPTZ,
    resolved_by TEXT,
    resolution_note TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_ubrq_req ON usage_billing_retry_queue (request_id, api_key_id);
CREATE INDEX IF NOT EXISTS idx_ubrq_ready ON usage_billing_retry_queue (available_at, id) WHERE state = 0;
CREATE INDEX IF NOT EXISTS idx_ubrq_dead ON usage_billing_retry_queue (created_at) WHERE state = 1;

-- A committed charge can be replayed after a lost acknowledgement or spool import.
-- Record its separate platform-quota effect only for recovered, limited requests.
CREATE TABLE IF NOT EXISTS usage_billing_retry_platform_receipts (
    request_id VARCHAR(255) NOT NULL,
    api_key_id BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (request_id, api_key_id)
);
-- Billing dedup retention removes old receipts after both the usage row and
-- the active dedup key are gone. A replay can repair a log for an active key.
CREATE INDEX IF NOT EXISTS idx_ubrp_created ON usage_billing_retry_platform_receipts (created_at);
