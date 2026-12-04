CREATE EXTENSION IF NOT EXISTS "pgcrypto";

-- 1. Users & KYC Tier Registry
CREATE TABLE users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    phone_e164 VARCHAR(20) NOT NULL UNIQUE,
    full_name VARCHAR(120) NOT NULL,
    kyc_tier SMALLINT NOT NULL DEFAULT 1 CHECK (kyc_tier BETWEEN 1 AND 3),
    status VARCHAR(20) NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'FROZEN', 'CLOSED')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Sub-Accounts (System Clearing/Revenue + User AVAILABLE/HELD/SAVINGS buckets)
CREATE TABLE sub_accounts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE RESTRICT, -- NULL for system accounts
    owner_type VARCHAR(20) NOT NULL CHECK (owner_type IN ('USER', 'SYSTEM')),
    bucket VARCHAR(30) NOT NULL CHECK (bucket IN (
        'AVAILABLE',
        'HELD',
        'SAVINGS',
        'MPESA_CLEARING',
        'PLATFORM_REVENUE'
    )),
    currency CHAR(3) NOT NULL DEFAULT 'KES',
    balance_minor BIGINT NOT NULL DEFAULT 0,
    version BIGINT NOT NULL DEFAULT 1,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- User accounts cannot go negative; SYSTEM clearing accounts can hold negative float offsets
    CONSTRAINT chk_user_non_negative_balance CHECK (
        owner_type = 'SYSTEM' OR balance_minor >= 0
    ),
    UNIQUE (user_id, bucket, currency)
);

-- Seed System Accounts for KES
INSERT INTO sub_accounts (user_id, owner_type, bucket, currency, balance_minor)
VALUES
    (NULL, 'SYSTEM', 'MPESA_CLEARING', 'KES', 0),
    (NULL, 'SYSTEM', 'PLATFORM_REVENUE', 'KES', 0);

-- 3. Immutable Ledger Transactions (Hash-Chained)
CREATE TABLE ledger_transactions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    idempotency_key VARCHAR(128) NOT NULL UNIQUE,
    tx_type VARCHAR(32) NOT NULL CHECK (tx_type IN (
        'TOPUP_MPESA',
        'P2P_TRANSFER',
        'HOLD_ENCUMBRANCE',
        'HOLD_CAPTURE',
        'HOLD_RELEASE',
        'SAVINGS_SWEEP'
    )),
    reference VARCHAR(128) NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    prev_hash CHAR(64) NOT NULL,
    tx_hash CHAR(64) NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 4. Double-Entry Postings (DEBIT / CREDIT legs)
CREATE TABLE ledger_entries (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transaction_id UUID NOT NULL REFERENCES ledger_transactions(id) ON DELETE RESTRICT,
    sub_account_id UUID NOT NULL REFERENCES sub_accounts(id) ON DELETE RESTRICT,
    direction VARCHAR(6) NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
    currency CHAR(3) NOT NULL DEFAULT 'KES',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_ledger_entries_account_created ON ledger_entries (sub_account_id, created_at DESC);
CREATE INDEX idx_ledger_entries_tx ON ledger_entries (transaction_id);

-- 5. Deferred Commit Trigger: Enforces SUM(DEBIT) == SUM(CREDIT) per Transaction & Currency
CREATE OR REPLACE FUNCTION enforce_balanced_ledger_tx()
RETURNS TRIGGER AS $$
DECLARE
    unbalanced_count INT;
BEGIN
    SELECT COUNT(*) INTO unbalanced_count
    FROM (
        SELECT currency,
               SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE 0 END) AS total_debit,
               SUM(CASE WHEN direction = 'CREDIT' THEN amount_minor ELSE 0 END) AS total_credit
        FROM ledger_entries
        WHERE transaction_id = COALESCE(NEW.transaction_id, OLD.transaction_id)
        GROUP BY currency
        HAVING SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE 0 END)
            <> SUM(CASE WHEN direction = 'CREDIT' THEN amount_minor ELSE 0 END)
            OR COUNT(*) < 2
    ) violations;

    IF unbalanced_count > 0 THEN
        RAISE EXCEPTION 'Double-entry invariant violated for transaction %', COALESCE(NEW.transaction_id, OLD.transaction_id);
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER trg_enforce_balanced_ledger_tx
AFTER INSERT OR UPDATE OR DELETE ON ledger_entries
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION enforce_balanced_ledger_tx();
