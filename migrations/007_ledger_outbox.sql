CREATE TABLE IF NOT EXISTS ledger_outbox (
    id              UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tx_id           UUID         NOT NULL UNIQUE REFERENCES ledger_transactions(id) ON DELETE RESTRICT,
    seq_num         BIGINT       NOT NULL,
    tx_type         VARCHAR(40)  NOT NULL,
    reference       VARCHAR(120) NOT NULL DEFAULT '',
    payload         JSONB        NOT NULL,
    status          VARCHAR(20)  NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'PUBLISHED', 'DEAD_LETTER')),
    attempts        INT          NOT NULL DEFAULT 0,
    last_error      TEXT         NOT NULL DEFAULT '',
    next_attempt_at TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    published_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ledger_outbox_poll
    ON ledger_outbox (status, next_attempt_at, seq_num)
    WHERE status = 'PENDING';
