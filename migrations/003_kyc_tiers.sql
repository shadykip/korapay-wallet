ALTER TABLE users DROP CONSTRAINT IF EXISTS users_kyc_tier_fkey;
ALTER TABLE users DROP CONSTRAINT IF EXISTS users_kyc_tier_check;

DROP TABLE IF EXISTS kyc_tier_limits CASCADE;

CREATE TABLE kyc_tier_limits (
    tier                     SMALLINT    PRIMARY KEY,
    tier_name                VARCHAR(30) NOT NULL UNIQUE,
    max_single_tx_minor      BIGINT      NOT NULL CHECK (max_single_tx_minor > 0),
    max_daily_outbound_minor BIGINT      NOT NULL CHECK (max_daily_outbound_minor > 0),
    max_wallet_balance_minor BIGINT      NOT NULL CHECK (max_wallet_balance_minor > 0),
    max_daily_tx_count       INT         NOT NULL CHECK (max_daily_tx_count > 0),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO kyc_tier_limits (tier, tier_name, max_single_tx_minor, max_daily_outbound_minor, max_wallet_balance_minor, max_daily_tx_count)
VALUES
    (1, 'TIER_1_UNVERIFIED',    500_000,   1_000_000,   2_000_000,    5), -- KES 5k/tx, 10k/day, 20k max bal, 5 tx/day
    (2, 'TIER_2_BASIC_ID',    7_000_000,  15_000_000,  30_000_000,   25), -- KES 70k/tx, 150k/day, 300k max bal, 25 tx/day
    (3, 'TIER_3_FULL_KYC',   25_000_000,  50_000_000, 100_000_000,  100), -- KES 250k/tx, 500k/day, 1M max bal, 100 tx/day
    (4, 'TIER_4_MERCHANT',  100_000_000, 500_000_000, 500_000_000, 1000); -- KES 1M/tx, 5M/day, 5M max bal, 1000 tx/day

ALTER TABLE users
    ADD CONSTRAINT users_kyc_tier_check CHECK (kyc_tier BETWEEN 1 AND 4),
    ADD CONSTRAINT users_kyc_tier_fkey FOREIGN KEY (kyc_tier) REFERENCES kyc_tier_limits(tier);
