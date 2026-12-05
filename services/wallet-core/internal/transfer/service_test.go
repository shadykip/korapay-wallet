package transfer_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func setupTestEnv(t *testing.T) (context.Context, *pgxpool.Pool, *redis.Client, *ledger.Engine, *transfer.Service) {
	t.Helper()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6385"
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect redis: %v", err)
	}

	_, err = pool.Exec(ctx, `
		TRUNCATE TABLE ledger_entries, ledger_transactions, users RESTART IDENTITY CASCADE;
		DELETE FROM sub_accounts WHERE owner_type = 'USER';
		UPDATE sub_accounts SET balance_minor = 0, version = 1 WHERE owner_type = 'SYSTEM';
	`)
	if err != nil {
		t.Fatalf("reset tables: %v", err)
	}
	if err := rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush redis: %v", err)
	}

	t.Cleanup(func() {
		rdb.Close()
		pool.Close()
	})

	engine := ledger.NewEngine(pool)
	guards := guardrails.New(pool, rdb)
	svc := transfer.NewService(pool, engine, guards)
	return ctx, pool, rdb, engine, svc
}

func TestBidirectionalP2PConcurrencyAndHashChain(t *testing.T) {
	ctx, pool, _, engine, svc := setupTestEnv(t)

	const initialEach int64 = 500_000
	alice, err := svc.CreateUserWithBuckets(ctx, "+254700000001", "Alice Wanjiku", initialEach)
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := svc.CreateUserWithBuckets(ctx, "+254700000002", "Bob Otieno", initialEach)
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// Upgrade to TIER_2_FULL_KYC (100 tx/day) so 50 outbound tx/user aren't capped by TIER_1's 25 tx/day limit
	if _, err := svc.UpdateKYCTier(ctx, alice.UserID, guardrails.TierFullKYC); err != nil {
		t.Fatalf("upgrade alice kyc: %v", err)
	}
	if _, err := svc.UpdateKYCTier(ctx, bob.UserID, guardrails.TierFullKYC); err != nil {
		t.Fatalf("upgrade bob kyc: %v", err)
	}

	idemKey := "idem-replay-" + uuid.NewString()
	firstTx, err := svc.TransferP2P(ctx, idemKey, alice.UserID, bob.UserID, 10_000, "idempotency check")
	if err != nil {
		t.Fatalf("first transfer failed: %v", err)
	}
	replayTx, err := svc.TransferP2P(ctx, idemKey, alice.UserID, bob.UserID, 10_000, "idempotency check")
	if err != nil {
		t.Fatalf("replay transfer failed: %v", err)
	}
	if !replayTx.Replayed || replayTx.ID != firstTx.ID {
		t.Fatalf("expected replayed tx %s, got %+v", firstTx.ID, replayTx)
	}

	const workers = 100
	var wg sync.WaitGroup
	var succeeded atomic.Int64
	errCh := make(chan error, workers)

	startBarrier := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier

			sender, receiver := alice.UserID, bob.UserID
			amount := int64(2_500)
			if idx%2 == 1 {
				sender, receiver = bob.UserID, alice.UserID
				amount = int64(1_500)
			}

			key := fmt.Sprintf("stress-%d-%s", idx, uuid.NewString())
			if _, txErr := svc.TransferP2P(ctx, key, sender, receiver, amount, "stress"); txErr != nil {
				errCh <- fmt.Errorf("worker %d failed: %w", idx, txErr)
				return
			}
			succeeded.Add(1)
		}(i)
	}

	close(startBarrier)
	wg.Wait()
	close(errCh)

	for e := range errCh {
		t.Errorf("concurrent transfer error: %v", e)
	}
	if succeeded.Load() != workers {
		t.Fatalf("expected %d succeeded transfers, got %d", workers, succeeded.Load())
	}

	aliceAfter, err := svc.GetWalletProfile(ctx, alice.UserID)
	if err != nil {
		t.Fatalf("fetch alice after: %v", err)
	}
	bobAfter, err := svc.GetWalletProfile(ctx, bob.UserID)
	if err != nil {
		t.Fatalf("fetch bob after: %v", err)
	}

	if aliceAfter.BalancesKES["AVAILABLE"] != 440_000 {
		t.Fatalf("expected Alice AVAILABLE = 440000, got %d", aliceAfter.BalancesKES["AVAILABLE"])
	}
	if bobAfter.BalancesKES["AVAILABLE"] != 560_000 {
		t.Fatalf("expected Bob AVAILABLE = 560000, got %d", bobAfter.BalancesKES["AVAILABLE"])
	}

	var totalDebit, totalCredit int64
	err = pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN direction = 'DEBIT' THEN amount_minor ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN direction = 'CREDIT' THEN amount_minor ELSE 0 END), 0)
		FROM ledger_entries
	`).Scan(&totalDebit, &totalCredit)
	if err != nil {
		t.Fatalf("trial balance query: %v", err)
	}
	if totalDebit != totalCredit {
		t.Fatalf("global trial balance mismatch: debit=%d credit=%d", totalDebit, totalCredit)
	}

	chainRes, err := engine.VerifyHashChain(ctx)
	if err != nil {
		t.Fatalf("verify hash chain: %v", err)
	}
	if !chainRes.Valid || chainRes.TransactionsCount != 103 {
		t.Fatalf("expected valid hash chain of 103 txs, got %+v", chainRes)
	}
}

func TestKYCTierAndConcurrentRedisVelocityGuardrails(t *testing.T) {
	ctx, _, _, _, svc := setupTestEnv(t)

	// Fund Alice with KES 25,000 (2,500,000 minor) but restrict her to TIER_0_UNVERIFIED
	// TIER_0 limits: max single tx = 500,000 (KES 5k), max daily outbound = 1,000,000 (KES 10k), max 5 tx/day
	alice, err := svc.CreateUserWithBuckets(ctx, "+254711000001", "Unverified Alice", 2_500_000)
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := svc.CreateUserWithBuckets(ctx, "+254711000002", "Merchant Bob", 0)
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if _, err := svc.UpdateKYCTier(ctx, alice.UserID, guardrails.TierUnverified); err != nil {
		t.Fatalf("set alice tier 0: %v", err)
	}
	if _, err := svc.UpdateKYCTier(ctx, bob.UserID, guardrails.TierMerchant); err != nil {
		t.Fatalf("set bob tier 3: %v", err)
	}

	// 1. Single-tx limit check: 600,000 > 500,000 must fail fast
	_, err = svc.TransferP2P(ctx, "tier0-oversize-"+uuid.NewString(), alice.UserID, bob.UserID, 600_000, "too big")
	if !errors.Is(err, guardrails.ErrKYCSingleTxExceeded) {
		t.Fatalf("expected ErrKYCSingleTxExceeded, got %v", err)
	}

	// 2. Concurrent velocity race: fire 8 simultaneous transfers of 250,000 (KES 2,500) each.
	// Daily cap is 1,000,000 (KES 10,000), so AT MOST 4 transfers may succeed and 4 MUST be blocked by Redis Lua.
	const burst = 8
	var wg sync.WaitGroup
	var allowedCount, blockedCount atomic.Int64
	barrier := make(chan struct{})

	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-barrier
			_, txErr := svc.TransferP2P(ctx, fmt.Sprintf("vel-burst-%d-%s", idx, uuid.NewString()), alice.UserID, bob.UserID, 250_000, "burst")
			if txErr == nil {
				allowedCount.Add(1)
			} else if errors.Is(txErr, guardrails.ErrKYCDailyVelocityLimit) {
				blockedCount.Add(1)
			} else {
				t.Errorf("unexpected error in burst worker %d: %v", idx, txErr)
			}
		}(i)
	}

	close(barrier)
	wg.Wait()

	if allowedCount.Load() != 4 || blockedCount.Load() != 4 {
		t.Fatalf("expected exactly 4 allowed and 4 velocity-blocked transfers, got allowed=%d blocked=%d", allowedCount.Load(), blockedCount.Load())
	}

	// 3. Verify Alice's remaining balance is strictly 2,500,000 - 1,000,000 = 1,500,000
	aliceAfter, err := svc.GetWalletProfile(ctx, alice.UserID)
	if err != nil {
		t.Fatalf("get alice profile: %v", err)
	}
	if aliceAfter.BalancesKES["AVAILABLE"] != 1_500_000 {
		t.Fatalf("expected Alice AVAILABLE = 1500000, got %d", aliceAfter.BalancesKES["AVAILABLE"])
	}
}
