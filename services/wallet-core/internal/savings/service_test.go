package savings_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/reconcile"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/savings"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func TestSavingsPotsEarlyBreakAndThreeWayReconciliation(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6385"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer func() { _ = rdb.Close() }()

	engine := ledger.NewEngine(pool)
	guards := guardrails.New(pool, rdb)
	walletSvc := transfer.NewService(pool, engine, guards)
	savingsSvc := savings.NewService(pool, engine)
	auditor := reconcile.NewAuditor(pool, engine)

	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	user, err := walletSvc.CreateUserWithBuckets(ctx, "+254745"+suffix, "Kevin Mutua", 1_000_000)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	lockUntil := time.Now().UTC().Add(30 * 24 * time.Hour)
	pot, err := savingsSvc.CreatePot(ctx, savings.CreatePotInput{
		UserID:      user.UserID,
		Name:        "Emergency Fund " + suffix,
		TargetMinor: 1_000_000,
		LockUntil:   &lockUntil,
		BreakFeeBps: 250, // 2.50% early break fee
	})
	if err != nil {
		t.Fatalf("create pot: %v", err)
	}

	// Sweep KES 6,000 (600,000 minor) into Emergency Fund
	pot, err = savingsSvc.DepositToPot(ctx, "pot-dep-"+suffix, user.UserID, pot.ID, 600_000)
	if err != nil {
		t.Fatalf("deposit to pot: %v", err)
	}
	if pot.CurrentMinor != 600_000 {
		t.Fatalf("expected pot current_minor=600000, got %d", pot.CurrentMinor)
	}

	// Attempt withdrawal without forceBreak -> must reject with ErrSavingsPotLocked
	if _, _, err := savingsSvc.WithdrawFromPot(ctx, "pot-wd-fail-"+suffix, user.UserID, pot.ID, 200_000, false); !errors.Is(err, savings.ErrSavingsPotLocked) {
		t.Fatalf("expected ErrSavingsPotLocked, got %v", err)
	}

	var revBefore int64
	_ = pool.QueryRow(ctx, `SELECT balance_minor FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = 'PLATFORM_REVENUE'`).Scan(&revBefore)

	// Force break withdrawal of KES 2,000 (200,000 minor) -> 5,000 penalty, 195,000 returned
	pot, penalty, err := savingsSvc.WithdrawFromPot(ctx, "pot-wd-break-"+suffix, user.UserID, pot.ID, 200_000, true)
	if err != nil {
		t.Fatalf("force break withdraw: %v", err)
	}
	if penalty != 5_000 || pot.CurrentMinor != 400_000 {
		t.Fatalf("expected penalty=5000 current=400000, got penalty=%d current=%d", penalty, pot.CurrentMinor)
	}

	profile, _ := walletSvc.GetWalletProfile(ctx, user.UserID)
	if profile.BalancesKES["AVAILABLE"] != 595_000 || profile.BalancesKES["SAVINGS"] != 400_000 {
		t.Fatalf("expected AVAILABLE=595000 SAVINGS=400000, got %+v", profile.BalancesKES)
	}

	var revAfter int64
	_ = pool.QueryRow(ctx, `SELECT balance_minor FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = 'PLATFORM_REVENUE'`).Scan(&revAfter)
	if revAfter-revBefore != 5_000 {
		t.Fatalf("expected PLATFORM_REVENUE delta=5000, got %d", revAfter-revBefore)
	}

	// Run full 3-way reconciliation audit
	report, err := auditor.RunFullAudit(ctx)
	if err != nil {
		t.Fatalf("run full audit: %v", err)
	}
	if report.Status != "HEALTHY" || report.GlobalTrialSumMinor != 0 || report.MismatchedAccounts != 0 || !report.HashChainValid {
		t.Fatalf("expected HEALTHY audit report, got %+v", report)
	}
}
