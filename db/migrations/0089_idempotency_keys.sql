-- 0089: answers to record writes sent with an Idempotency-Key, so a write sent
-- twice runs once (FLEET_REPEAT_PROTECTION). Copied from platform-go's
-- idempotency.MigrationSQL. Rows are removed after 30 days by the nightly job.
--
-- Additive only and re-runnable. Never edit this file once applied; add a new one.

CREATE TABLE IF NOT EXISTS idempotency_keys (
    scope            TEXT        NOT NULL,
    key              TEXT        NOT NULL,
    request_hash     TEXT        NOT NULL,
    status           TEXT        NOT NULL CHECK (status IN ('in_progress', 'completed')),
    response_code    INT,
    response_body    BYTEA,
    content_type     TEXT,
    response_headers JSONB,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at     TIMESTAMPTZ,
    PRIMARY KEY (scope, key)
);
CREATE INDEX IF NOT EXISTS idempotency_keys_created_at_idx ON idempotency_keys (created_at);
