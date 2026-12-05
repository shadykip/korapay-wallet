package guardrails

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

var (
	ErrKYCSingleTxExceeded     = errors.New("amount exceeds single-transaction limit for user KYC tier")
	ErrKYCDailyVelocityLimit   = errors.New("amount exceeds rolling 24h outbound velocity limit")
	ErrKYCDailyTxCountLimit    = errors.New("daily outbound transaction count limit reached")
	ErrRecipientBalanceCapHit  = errors.New("recipient wallet would exceed maximum KYC balance cap")
)

type TierPolicy struct {
	Tier                  string
	MaxSingleTxMinor      int64
	MaxDailyOutboundMinor int64
	MaxWalletBalanceMinor int64
	MaxDailyTxCount       int
}

// slidingWindowScript atomically prunes expired 24h entries, sums active outbound
// volume + count, and reserves the new transfer if within tier limits.
// KEYS[1] = velocity zset key (korapay:vel:24h:{userID})
// ARGV[1] = nowMs
// ARGV[2] = windowMs (86400000)
// ARGV[3] = amountMinor
// ARGV[4] = maxDailyOutboundMinor
// ARGV[5] = maxDailyTxCount
// ARGV[6] = uniqueMember ("<reservationID>:<amountMinor>")
var slidingWindowScript = redis.NewScript(`
local key = KEYS[1]
local now_ms = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local amount = tonumber(ARGV[3])
local max_daily_amount = tonumber(ARGV[4])
local max_daily_count = tonumber(ARGV[5])
local member = ARGV[6]

local cutoff = now_ms - window_ms
redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff)

local entries = redis.call('ZRANGE', key, 0, -1)
local total_amount = 0
local total_count = #entries

for i = 1, total_count do
    local sep = string.find(entries[i], ':', 1, true)
    if sep then
        local entry_amt = tonumber(string.sub(entries[i], sep + 1))
        if entry_amt then
            total_amount = total_amount + entry_amt
        end
    end
end

if (total_count + 1) > max_daily_count then
    return {0, 'COUNT_LIMIT', tostring(total_amount), tostring(total_count)}
end

if (total_amount + amount) > max_daily_amount then
    return {0, 'VOLUME_LIMIT', tostring(total_amount), tostring(total_count)}
end

redis.call('ZADD', key, now_ms, member)
redis.call('PEXPIRE', key, window_ms + 60000)
return {1, 'OK', tostring(total_amount + amount), tostring(total_count + 1)}
`)

type Guardrails struct {
	pool *pgxpool.Pool
	rdb  *redis.Client
}

func New(pool *pgxpool.Pool, rdb *redis.Client) *Guardrails {
	return &Guardrails{pool: pool, rdb: rdb}
}

func (g *Guardrails) GetUserPolicy(ctx context.Context, userID uuid.UUID) (TierPolicy, int64, error) {
	var p TierPolicy
	var availableBal int64
	err := g.pool.QueryRow(ctx, `
		SELECT l.tier, l.max_single_tx_minor, l.max_daily_outbound_minor,
		       l.max_wallet_balance_minor, l.max_daily_tx_count,
		       COALESCE(sa.balance_minor, 0)
		FROM users u
		JOIN kyc_tier_limits l ON l.tier = u.kyc_tier
		LEFT JOIN sub_accounts sa
		       ON sa.user_id = u.id AND sa.bucket = 'AVAILABLE' AND sa.currency = 'KES'
		WHERE u.id = $1
	`, userID).Scan(
		&p.Tier,
		&p.MaxSingleTxMinor,
		&p.MaxDailyOutboundMinor,
		&p.MaxWalletBalanceMinor,
		&p.MaxDailyTxCount,
		&availableBal,
	)
	return p, availableBal, err
}

func (g *Guardrails) UpdateUserKYCTier(ctx context.Context, userID uuid.UUID, tier string) error {
	ct, err := g.pool.Exec(ctx, `UPDATE users SET kyc_tier = $2 WHERE id = $1`, userID, tier)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("user not found")
	}
	return nil
}

// CheckAndReserveTransfer enforces sender single-tx & 24h sliding-window limits and recipient balance cap.
// Returns a releaseFunc that rolls back the Redis velocity reservation if the DB ledger post fails.
func (g *Guardrails) CheckAndReserveTransfer(
	ctx context.Context,
	senderID, recipientID uuid.UUID,
	amountMinor int64,
	reservationID string,
) (func(), error) {
	senderPolicy, _, err := g.GetUserPolicy(ctx, senderID)
	if err != nil {
		return nil, fmt.Errorf("load sender KYC policy: %w", err)
	}
	if amountMinor > senderPolicy.MaxSingleTxMinor {
		return nil, fmt.Errorf("%w: %d > %d (%s)", ErrKYCSingleTxExceeded, amountMinor, senderPolicy.MaxSingleTxMinor, senderPolicy.Tier)
	}

	recipPolicy, recipAvail, err := g.GetUserPolicy(ctx, recipientID)
	if err != nil {
		return nil, fmt.Errorf("load recipient KYC policy: %w", err)
	}
	if recipAvail+amountMinor > recipPolicy.MaxWalletBalanceMinor {
		return nil, fmt.Errorf("%w: %d + %d > %d (%s)", ErrRecipientBalanceCapHit, recipAvail, amountMinor, recipPolicy.MaxWalletBalanceMinor, recipPolicy.Tier)
	}

	key := fmt.Sprintf("korapay:vel:24h:%s", senderID.String())
	member := fmt.Sprintf("%s:%d", reservationID, amountMinor)
	nowMs := time.Now().UnixMilli()
	const windowMs = int64(24 * time.Hour / time.Millisecond)

	res, err := slidingWindowScript.Run(ctx, g.rdb, []string{key},
		strconv.FormatInt(nowMs, 10),
		strconv.FormatInt(windowMs, 10),
		strconv.FormatInt(amountMinor, 10),
		strconv.FormatInt(senderPolicy.MaxDailyOutboundMinor, 10),
		strconv.Itoa(senderPolicy.MaxDailyTxCount),
		member,
	).Slice()
	if err != nil {
		return nil, fmt.Errorf("redis velocity script: %w", err)
	}

	allowed, _ := res[0].(int64)
	reason, _ := res[1].(string)
	if allowed != 1 {
		if reason == "COUNT_LIMIT" {
			return nil, fmt.Errorf("%w: tier=%s max=%d", ErrKYCDailyTxCountLimit, senderPolicy.Tier, senderPolicy.MaxDailyTxCount)
		}
		return nil, fmt.Errorf("%w: tier=%s max=%d", ErrKYCDailyVelocityLimit, senderPolicy.Tier, senderPolicy.MaxDailyOutboundMinor)
	}

	release := func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = g.rdb.ZRem(relCtx, key, member).Err()
	}
	return release, nil
}
