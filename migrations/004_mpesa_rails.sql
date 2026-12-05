CREATE TABLE IF NOT EXISTS mpesa_rail_requests (
    id                      UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key         VARCHAR(128) NOT NULL UNIQUE,
    rail_type               VARCHAR(20)  NOT NULL CHECK (rail_type IN ('STK_DEPOSIT', 'B2C_WITHDRAWAL')),
    user_id                 UUID         NOT NULL REFERENCES users(id),
    phone_e164              VARCHAR(20)  NOT NULL,
    amount_minor            BIGINT       NOT NULL CHECK (amount_minor > 0),
    currency                CHAR(3)      NOT NULL DEFAULT 'KES',
    merchant_request_id     VARCHAR(80)  NOT NULL,
    checkout_request_id     VARCHAR(80)  NOT NULL UNIQUE, -- Daraja CheckoutRequestID (STK) or ConversationID (B2C)
    status                  VARCHAR(20)  NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'SUCCEEDED', 'FAILED')),
    mpesa_receipt_number    VARCHAR(40),
    result_code             INT,
    result_desc             TEXT,
    hold_ledger_tx_id       UUID         REFERENCES ledger_transactions(id),
    settlement_ledger_tx_id UUID         REFERENCES ledger_transactions(id),
    raw_callback            JSONB,
    created_at              TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    settled_at              TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_mpesa_rail_user_created ON mpesa_rail_requests (user_id, created_at DESC);
