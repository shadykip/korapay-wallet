package merchant_test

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
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/merchant"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func TestMerchantTillPaybillSplitsAndDisputeEscrow(t *testing.T) {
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
	merchantSvc := merchant.NewService(pool, engine, guards)

	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)

	// Customer funded with KES 25,000 (2,500,000 minor) and upgraded to Tier 2
	customer, err := walletSvc.CreateUserWithBuckets(ctx, "+254720"+suffix, "Grace Njeri", 2_500_000)
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	if _, err := walletSvc.SetUserKYCTier(ctx, customer.UserID, 2); err != nil {
		t.Fatalf("set customer kyc tier: %v", err)
	}

	merchantOwner, err := walletSvc.CreateUserWithBuckets(ctx, "+254730"+suffix, "Savannah Hardware Ltd", 0)
	if err != nil {
		t.Fatalf("create merchant owner: %v", err)
	}

	tillNum := "60" + suffix
	paybillNum := "40" + suffix
	m, err := merchantSvc.RegisterMerchant(ctx, merchant.RegisterMerchantInput{
		OwnerUserID:       merchantOwner.UserID,
		BusinessName:      "Savannah Hardware",
		TillNumber:        tillNum,
		PaybillNumber:     paybillNum,
		RequireAccountRef: true,
		MDRBps:            200, // 2.00% platform fee
		EscrowEnabled:     true,
	})
	if err != nil {
		t.Fatalf("register merchant: %v", err)
	}

	var revBefore int64
	_ = pool.QueryRow(ctx, `SELECT balance_minor FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = 'PLATFORM_REVENUE'`).Scan(&revBefore)

	// 1. Instant Till Checkout: KES 5,000 (500,000 minor) -> Fee 10,000, Merchant Net 490,000
	order1, err := merchantSvc.Checkout(ctx, merchant.CheckoutInput{
		IdempotencyKey: "till-order-" + suffix,
		CustomerUserID: customer.UserID,
		Identifier:     m.TillNumber,
		RailChannel:    "TILL",
		AmountMinor:    500_000,
		UseEscrow:      false,
	})
	if err != nil {
		t.Fatalf("instant till checkout: %v", err)
	}
	if order1.Status != "SETTLED" || order1.FeeAmountMinor != 10_000 || order1.NetAmountMinor != 490_000 {
		t.Fatalf("unexpected order1 split: %+v", order1)
	}

	// 2. Paybill Checkout without AccountReference must fail
	if _, err := merchantSvc.Checkout(ctx, merchant.CheckoutInput{
		IdempotencyKey: "pb-missing-ref-" + suffix,
		CustomerUserID: customer.UserID,
		Identifier:     paybillNum,
		RailChannel:    "PAYBILL",
		AmountMinor:    400_000,
		UseEscrow:      true,
	}); !errors.Is(err, merchant.ErrAccountRefRequired) {
		t.Fatalf("expected ErrAccountRefRequired, got %v", err)
	}

	// 3. Paybill Escrow Checkout #2: KES 4,000 (400,000 minor) -> HELD -> RELEASED
	order2, err := merchantSvc.Checkout(ctx, merchant.CheckoutInput{
		IdempotencyKey:   "pb-escrow-release-" + suffix,
		CustomerUserID:   customer.UserID,
		Identifier:       paybillNum,
		RailChannel:      "PAYBILL",
		AccountReference: "INV-2026-001",
		AmountMinor:      400_000,
		UseEscrow:        true,
	})
	if err != nil {
		t.Fatalf("escrow checkout #2: %v", err)
	}
	if order2.Status != "HELD" {
		t.Fatalf("expected HELD status, got %s", order2.Status)
	}

	mMid, _ := walletSvc.GetWalletProfile(ctx, merchantOwner.UserID)
	if mMid.BalancesKES["HELD"] != 400_000 || mMid.BalancesKES["AVAILABLE"] != 490_000 {
		t.Fatalf("expected merchant HELD=400000 AVAILABLE=490000, got %+v", mMid.BalancesKES)
	}

	released, err := merchantSvc.ReleaseEscrow(ctx, order2.ID)
	if err != nil || released.Status != "RELEASED" {
		t.Fatalf("release escrow #2: order=%+v err=%v", released, err)
	}

	// 4. Escrow Checkout #3: KES 3,000 (300,000 minor) -> HELD -> DISPUTED -> REFUNDED
	order3, err := merchantSvc.Checkout(ctx, merchant.CheckoutInput{
		IdempotencyKey: "till-escrow-dispute-" + suffix,
		CustomerUserID: customer.UserID,
		Identifier:     m.TillNumber,
		RailChannel:    "TILL",
		AmountMinor:    300_000,
		UseEscrow:      true,
	})
	if err != nil {
		t.Fatalf("escrow checkout #3: %v", err)
	}
	disputed, err := merchantSvc.DisputeOrder(ctx, order3.ID, "Item arrived damaged")
	if err != nil || disputed.Status != "DISPUTED" {
		t.Fatalf("dispute order #3: order=%+v err=%v", disputed, err)
	}
	refunded, err := merchantSvc.RefundEscrow(ctx, order3.ID)
	if err != nil || refunded.Status != "REFUNDED" {
		t.Fatalf("refund disputed order #3: order=%+v err=%v", refunded, err)
	}

	// Final assertions:
	// Customer spent 500,000 + 400,000 = 900,000 (300,000 refunded) -> 1,600,000 AVAILABLE
	// Merchant received 490,000 + 392,000 = 882,000 AVAILABLE, 0 HELD
	// Platform Revenue gained 10,000 + 8,000 = 18,000
	custFinal, _ := walletSvc.GetWalletProfile(ctx, customer.UserID)
	merchFinal, _ := walletSvc.GetWalletProfile(ctx, merchantOwner.UserID)
	var revAfter int64
	_ = pool.QueryRow(ctx, `SELECT balance_minor FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = 'PLATFORM_REVENUE'`).Scan(&revAfter)

	if custFinal.BalancesKES["AVAILABLE"] != 1_600_000 {
		t.Fatalf("expected customer AVAILABLE=1600000, got %d", custFinal.BalancesKES["AVAILABLE"])
	}
	if merchFinal.BalancesKES["AVAILABLE"] != 882_000 || merchFinal.BalancesKES["HELD"] != 0 {
		t.Fatalf("expected merchant AVAILABLE=882000 HELD=0, got %+v", merchFinal.BalancesKES)
	}
	if revAfter-revBefore != 18_000 {
		t.Fatalf("expected PLATFORM_REVENUE delta=18000, got %d", revAfter-revBefore)
	}

	verifyRes, err := engine.VerifyHashChain(ctx)
	if err != nil || !verifyRes.Valid {
		t.Fatalf("ledger hash chain invalid after merchant & escrow flows: res=%+v err=%v", verifyRes, err)
	}
}
