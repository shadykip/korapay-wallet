-- 1. Goal-Based Savings Pots (Backed by User SAVINGS Sub-Account)
CREATE TABLE IF NOT EXISTS savings_pots (
    id              UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID         NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    name            VARCHAR(100) NOT NULL,
    target_minor    BIGINT       NOT NULL CHECK (target_minor > 0),
    current_minor   BIGINT       NOT NULL DEFAULT 0 CHECK (current_minor >= 0),
    currency        CHAR(3)      NOT NULL DEFAULT 'KES',
    lock_until      TIMESTAMPTZ,
    break_fee_bps   INT          NOT NULL DEFAULT 250 CHECK (break_fee_bps >= 0 AND break_fee_bps <= 2000),
    status          VARCHAR(20)  NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'COMPLETED', 'CLOSED')),
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, name)
);

CREATE INDEX IF NOT EXISTS idx_savings_pots_user ON savings_pots (user_id, created_at DESC);

-- 2. Trial-Balance & Hash-Chain Reconciliation Audit Log
CREATE TABLE IF NOT EXISTS reconciliation_runs (
    id                      UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    status                  VARCHAR(20)  NOT NULL CHECK (status IN ('HEALTHY', 'DISCREPANCY')),
    global_trial_sum_minor  BIGINT       NOT NULL,
    accounts_checked        INT          NOT NULL,
    mismatched_accounts     INT          NOT NULL,
    transactions_verified   INT          NOT NULL,
    hash_chain_valid        BOOLEAN      NOT NULL,
    head_hash               CHAR(64)     NOT NULL,
    notes                   TEXT         NOT NULL DEFAULT '',
    created_at              TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

-- 3. Allow SAVINGS_WITHDRAWAL in ledger_transactions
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
        'SAVINGS_SWEEP',
        'SAVINGS_WITHDRAWAL'
    )
);
