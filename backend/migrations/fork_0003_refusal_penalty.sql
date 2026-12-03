SET LOCAL lock_timeout = '5s';

CREATE TABLE refusal_events (
    id BIGSERIAL PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    user_id BIGINT NOT NULL,
    api_key_id BIGINT NOT NULL,
    group_id BIGINT,
    channel_id BIGINT,
    platform TEXT NOT NULL DEFAULT '',
    account_id BIGINT,
    model TEXT NOT NULL DEFAULT '',
    request_id TEXT NOT NULL,
    category TEXT NOT NULL DEFAULT 'unknown',
    explanation TEXT,
    inbound_endpoint TEXT NOT NULL DEFAULT '',
    client_ip TEXT NOT NULL DEFAULT '',
    user_agent TEXT NOT NULL DEFAULT '',
    counted BOOLEAN NOT NULL DEFAULT FALSE,
    strike_no INTEGER,
    action TEXT NOT NULL DEFAULT 'none',
    penalty_id BIGINT,
    not_counted_reason TEXT,
    UNIQUE (request_id, api_key_id)
);

CREATE INDEX refusal_events_user_created_idx ON refusal_events (user_id, created_at DESC);
CREATE INDEX refusal_events_created_idx ON refusal_events (created_at DESC);

CREATE TABLE refusal_penalties (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('block', 'disable')),
    scope_type TEXT NOT NULL CHECK (scope_type IN ('group', 'channel', 'platform', 'all')),
    scope_id BIGINT,
    scope_platform TEXT,
    strike_no INTEGER NOT NULL,
    starts_at TIMESTAMPTZ NOT NULL,
    ends_at TIMESTAMPTZ NOT NULL,
    lifted_at TIMESTAMPTZ,
    lifted_by BIGINT,
    lift_note TEXT,
    overridden_at TIMESTAMPTZ,
    trigger_event_id BIGINT REFERENCES refusal_events(id)
);

CREATE INDEX refusal_penalties_active_idx ON refusal_penalties (user_id, ends_at)
    WHERE lifted_at IS NULL AND overridden_at IS NULL;

CREATE TABLE refusal_user_state (
    user_id BIGINT PRIMARY KEY,
    strikes INTEGER NOT NULL DEFAULT 0,
    strike_reset_at TIMESTAMPTZ,
    count_after TIMESTAMPTZ,
    disabled_by_penalty_id BIGINT REFERENCES refusal_penalties(id)
);

INSERT INTO settings (key, value, updated_at)
VALUES ('refusal_penalty_config', '{"enabled":true,"block_scope":"channel","block_durations_minutes":[5,10,15,30,60],"disable_after_strikes":5,"disable_hours":24,"count_window_hours":24,"categories":{"frontier_llm":true,"reasoning_extraction":true,"cyber":true,"bio":true,"general_harms":true,"unknown":true},"exempt_user_ids":[]}', NOW())
ON CONFLICT (key) DO NOTHING;
