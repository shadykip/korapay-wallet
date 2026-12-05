CREATE TABLE IF NOT EXISTS kyc_tier_limits (
    tier                    VARCHAR(30) PRIMARY KEY,
    max_single_tx_minor     BIGINT      NOT NULL CHECK (max_single_tx_minor > 0),
    max_daily_outbound_minor BIGINT     NOT NULL CHECK (max_daily_outbound_minor > 0),
    max_wallet_balance_minor BIGINT     NOT NULL CHECK (max_wallet_balance_minor > 0),
    max_daily_tx_count      INT         NOT NULL CHECK (max_daily_tx_count > 0),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO kyc_tier_limits (tier, max_single_tx_minor, max_daily_outbound_minor, max_wallet_balance_minor, max_daily_tx_count)
VALUES
    ('TIER_0_UNVERIFIED',    500_000,   1_000_000,   2_000_000,  5),   -- KES 5k/tx, 10k/day, 20k max bal, 5 tx/day
    ('TIER_1_BASIC_ID',    7_000_000,  15_000_000,  30_000_000, 25),   -- KES 70k/tx, 150k/day, 300k max bal, 25 tx/day
    ('TIER_2_FULL_KYC',   25_000_000,  50_000_000, 100_000_000, 100),  -- KES 250k/tx, 500k/day, 1M max bal, 100 tx/day
    ('TIER_3_MERCHANT',  100_000_000, 500_000_000, 500_000_000, 1000)  -- KES 1M/tx, 5M/day, 5M max bal, 1000 tx/day
ON CONFLICT (tier) DO NOTHING;

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS kyc_tier VARCHAR(30) NOT NULL DEFAULT 'TIER_1_BASIC_ID'
    REFERENCES kyc_tier_limits(tier);
