package transfer_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func TestBidirectionalP2PConcurrencyAndHashChain(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()

	// Clean transactional state for a deterministic run while keeping system accounts
	_, err = pool.Exec(ctx, `
		TRUNCATE TABLE ledger_entries, ledger_transactions, users RESTART IDENTITY CASCADE;
		DELETE FROM sub_accounts WHERE owner_type = 'USER';
		UPDATE sub_accounts SET balance_minor = 0, version = 1 WHERE owner_type = 'SYSTEM';
	`)
	if err != nil {
		t.Fatalf("reset tables: %v", err)
	}

	engine := ledger.NewEngine(pool)
	svc := transfer.NewService(pool, engine)

	const initialEach int64 = 500_000 // KES 5,000.00 each -> KES 10,000.00 total pool
	alice, err := svc.CreateUserWithBuckets(ctx, "+254700000001", "Alice Wanjiku", initialEach)
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := svc.CreateUserWithBuckets(ctx, "+254700000002", "Bob Otieno", initialEach)
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// 1. Verify idempotency replay returns same transaction without double-debiting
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

	// 2. Fire 100 concurrent bidirectional transfers (50 Alice->Bob, 50 Bob->Alice)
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
			amount := int64(2_500) // KES 25.00
			if idx%2 == 1 {
				sender, receiver = bob.UserID, alice.UserID
				amount = int64(1_500) // KES 15.00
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

	// 3. Assert exact mathematical conservation of funds
	// Alice: 500,000 - 10,000 (idem) - 50*2,500 + 50*1,500 = 440,000
	// Bob:   500,000 + 10,000 (idem) + 50*2,500 - 50*1,500 = 560,000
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

	// 4. Verify global double-entry trial balance (SUM DEBIT == SUM CREDIT)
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

	// 5. Verify cryptographic SHA-256 hash chain from Genesis to Head
	chainRes, err := engine.VerifyHashChain(ctx)
	if err != nil {
		t.Fatalf("verify hash chain: %v", err)
	}
	if !chainRes.Valid || chainRes.TransactionsCount != 103 {
		t.Fatalf("expected valid hash chain of 103 txs (2 seeds + 1 idem + 100 stress), got %+v", chainRes)
	}
}
