-- 1. Merchant Till / Paybill Registry
CREATE TABLE IF NOT EXISTS merchants (
    id                  UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_user_id       UUID         NOT NULL UNIQUE REFERENCES users(id) ON DELETE RESTRICT,
    business_name       VARCHAR(160) NOT NULL,
    till_number         VARCHAR(20)  NOT NULL UNIQUE,
    paybill_number      VARCHAR(20)  UNIQUE,
    require_account_ref BOOLEAN      NOT NULL DEFAULT FALSE,
    mdr_bps             INT          NOT NULL DEFAULT 150 CHECK (mdr_bps >= 0 AND mdr_bps <= 2500),
    escrow_enabled      BOOLEAN      NOT NULL DEFAULT TRUE,
    status              VARCHAR(20)  NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'SUSPENDED')),
    created_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

-- 2. Merchant Checkout & Escrow Orders
CREATE TABLE IF NOT EXISTS merchant_orders (
    id                    UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key       VARCHAR(128) NOT NULL UNIQUE,
    merchant_id           UUID         NOT NULL REFERENCES merchants(id) ON DELETE RESTRICT,
    customer_user_id      UUID         NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    rail_channel          VARCHAR(16)  NOT NULL CHECK (rail_channel IN ('TILL', 'PAYBILL')),
    account_reference     VARCHAR(64)  NOT NULL DEFAULT '',
    gross_amount_minor    BIGINT       NOT NULL CHECK (gross_amount_minor > 0),
    fee_amount_minor      BIGINT       NOT NULL CHECK (fee_amount_minor >= 0),
    net_amount_minor      BIGINT       NOT NULL CHECK (net_amount_minor >= 0),
    currency              CHAR(3)      NOT NULL DEFAULT 'KES',
    escrow_mode           BOOLEAN      NOT NULL DEFAULT FALSE,
    status                VARCHAR(20)  NOT NULL CHECK (status IN ('SETTLED', 'HELD', 'DISPUTED', 'RELEASED', 'REFUNDED')),
    dispute_reason        TEXT,
    hold_ledger_tx_id     UUID         REFERENCES ledger_transactions(id),
    settle_ledger_tx_id   UUID         REFERENCES ledger_transactions(id),
    created_at            TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    resolved_at           TIMESTAMPTZ,
    CONSTRAINT chk_merchant_order_split CHECK (gross_amount_minor = fee_amount_minor + net_amount_minor)
);

CREATE INDEX IF NOT EXISTS idx_merchant_orders_merchant ON merchant_orders (merchant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_merchant_orders_customer ON merchant_orders (customer_user_id, created_at DESC);

-- 3. Expand ledger_transactions tx_type check constraint for Merchant & Escrow flows
ALTER TABLE ledger_transactions DROP CONSTRAINT IF EXISTS ledger_transactions_tx_type_check;
ALTER TABLE ledger_transactions ADD CONSTRAINT ledger_transactions_tx_type_check CHECK (
    tx_type IN (
        'TOPUP_MPESA',
        'WITHDRAWAL_MPESA',
        'B2C_HOLD',
        'B2C_HOLD_REVERSAL',
        'P2P_TRANSFER',
        'MERCHANT_CHECKOUT',
        'ESCROW_HOLD',
        'ESCROW_RELEASE',
        'ESCROW_REFUND',
        'HOLD_ENCUMBRANCE',
        'HOLD_CAPTURE',
        'HOLD_RELEASE',
        'SAVINGS_SWEEP'
    )
);
