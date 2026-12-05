package mpesa_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/mpesa"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func TestMpesaSTKPushesAndTwoPhaseB2CSettlement(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_dev_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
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
	mpesaSvc := mpesa.NewService(pool, engine, guards, mpesa.SimulatedDarajaGateway{}, "test-hmac-secret")

	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	user, err := walletSvc.CreateUserWithBuckets(ctx, "+254799"+suffix, "Brian Kiprop", 0)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// 1. STK Push Deposit of KES 12,000.00 (1,200,000 minor)
	stkReq, err := mpesaSvc.InitiateSTKPush(ctx, "stk-idem-"+suffix, user.UserID, user.PhoneE164, 1_200_000)
	if err != nil {
		t.Fatalf("initiate stk push: %v", err)
	}
	if stkReq.Status != mpesa.StatusPending {
		t.Fatalf("expected PENDING STK status, got %s", stkReq.Status)
	}

	// Reject forged webhook signature
	cbPayload, _ := json.Marshal(mpesa.CallbackPayload{
		CheckoutRequestID:  stkReq.CheckoutRequestID,
		ResultCode:         0,
		ResultDesc:         "The service request is processed successfully.",
		MpesaReceiptNumber: "SLK" + suffix,
	})
	if _, err := mpesaSvc.HandleCallback(ctx, cbPayload, "deadbeef"); err == nil {
		t.Fatalf("expected error on invalid webhook HMAC signature")
	}

	// Fire 5 concurrent duplicate callbacks for the exact same STK CheckoutRequestID
	validSig := mpesaSvc.ComputeSignature(cbPayload)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mpesaSvc.HandleCallback(ctx, cbPayload, validSig); err != nil {
				t.Errorf("concurrent callback failed: %v", err)
			}
		}()
	}
	wg.Wait()

	profile, err := walletSvc.GetWalletProfile(ctx, user.UserID)
	if err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if profile.BalancesKES["AVAILABLE"] != 1_200_000 {
		t.Fatalf("expected AVAILABLE=1200000 after idempotent STK callbacks, got %d", profile.BalancesKES["AVAILABLE"])
	}

	// 2. B2C Withdrawal #1 (KES 4,000 -> 400,000 minor): Succeeds
	b2cOK, err := mpesaSvc.InitiateB2CWithdrawal(ctx, "b2c-ok-"+suffix, user.UserID, user.PhoneE164, 400_000)
	if err != nil {
		t.Fatalf("initiate b2c #1: %v", err)
	}

	// Immediately verify two-phase hold moved 400,000 from AVAILABLE -> HELD
	midProfile, _ := walletSvc.GetWalletProfile(ctx, user.UserID)
	if midProfile.BalancesKES["AVAILABLE"] != 800_000 || midProfile.BalancesKES["HELD"] != 400_000 {
		t.Fatalf("expected AVAILABLE=800000 HELD=400000 during pending B2C, got %+v", midProfile.BalancesKES)
	}

	// Settle B2C #1 with ResultCode=0
	b2cOKBody, _ := json.Marshal(mpesa.CallbackPayload{
		CheckoutRequestID:  b2cOK.CheckoutRequestID,
		ResultCode:         0,
		ResultDesc:         "Accept the service request successfully.",
		MpesaReceiptNumber: "B2C" + suffix,
	})
	if _, err := mpesaSvc.HandleCallback(ctx, b2cOKBody, mpesaSvc.ComputeSignature(b2cOKBody)); err != nil {
		t.Fatalf("settle b2c #1: %v", err)
	}

	// 3. B2C Withdrawal #2 (KES 3,000 -> 300,000 minor): Fails at Daraja -> HELD must revert to AVAILABLE
	b2cFail, err := mpesaSvc.InitiateB2CWithdrawal(ctx, "b2c-fail-"+suffix, user.UserID, user.PhoneE164, 300_000)
	if err != nil {
		t.Fatalf("initiate b2c #2: %v", err)
	}
	b2cFailBody, _ := json.Marshal(mpesa.CallbackPayload{
		CheckoutRequestID: b2cFail.CheckoutRequestID,
		ResultCode:        2001,
		ResultDesc:        "The initiator information is invalid.",
	})
	if _, err := mpesaSvc.HandleCallback(ctx, b2cFailBody, mpesaSvc.ComputeSignature(b2cFailBody)); err != nil {
		t.Fatalf("settle failed b2c #2: %v", err)
	}

	finalProfile, _ := walletSvc.GetWalletProfile(ctx, user.UserID)
	if finalProfile.BalancesKES["AVAILABLE"] != 800_000 || finalProfile.BalancesKES["HELD"] != 0 {
		t.Fatalf("expected final AVAILABLE=800000 HELD=0, got %+v", finalProfile.BalancesKES)
	}

	valid, count, err := ledger.VerifyHashChain(ctx, pool)
	if err != nil || !valid {
		t.Fatalf("ledger hash chain invalid after M-Pesa rails: valid=%v count=%d err=%v", valid, count, err)
	}
}
