ALTER TABLE merchants
    ADD COLUMN IF NOT EXISTS webhook_url    TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS webhook_secret VARCHAR(128) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS merchant_webhook_deliveries (
    id            UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id      VARCHAR(64)  NOT NULL,
    merchant_id   UUID         NOT NULL REFERENCES merchants(id) ON DELETE RESTRICT,
    tx_id         UUID         NOT NULL,
    event_type    VARCHAR(40)  NOT NULL,
    target_url    TEXT         NOT NULL,
    request_body  JSONB        NOT NULL,
    signature     VARCHAR(128) NOT NULL,
    http_status   INT          NOT NULL DEFAULT 0,
    status        VARCHAR(20)  NOT NULL CHECK (status IN ('DELIVERED', 'FAILED', 'SKIPPED')),
    attempts      INT          NOT NULL DEFAULT 1,
    last_error    TEXT         NOT NULL DEFAULT '',
    delivered_at  TIMESTAMPTZ,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    UNIQUE (event_id, merchant_id)
);

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_merchant
    ON merchant_webhook_deliveries (merchant_id, created_at DESC);
