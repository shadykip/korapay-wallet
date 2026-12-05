package outbox_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/outbox"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func TestTransactionalOutboxAtomicCaptureAndRedisStreamDrain(t *testing.T) {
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

	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	streamKey := "korapay:test:events:" + suffix

	engine := ledger.NewEngine(pool)
	guards := guardrails.New(pool, rdb)
	walletSvc := transfer.NewService(pool, engine, guards)
	relay := outbox.NewRelay(pool, rdb, streamKey)

	sender, err := walletSvc.CreateUserWithBuckets(ctx, "+254755"+suffix, "Brian Ochieng", 500_000)
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	receiver, err := walletSvc.CreateUserWithBuckets(ctx, "+254756"+suffix, "Faith Wambui", 0)
	if err != nil {
		t.Fatalf("create receiver: %v", err)
	}

	txRec, err := walletSvc.TransferP2P(ctx, transfer.P2PRequest{
		IdempotencyKey: "outbox-p2p-" + suffix,
		FromUserID:     sender.UserID,
		ToUserID:       receiver.UserID,
		AmountMinor:    125_000,
		Reference:      "Dinner split",
	})
	if err != nil {
		t.Fatalf("p2p transfer: %v", err)
	}

	// Verify outbox row exists in PENDING before relay runs
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM ledger_outbox WHERE tx_id = $1`, txRec.ID).Scan(&status); err != nil {
		t.Fatalf("query outbox row: %v", err)
	}
	if status != "PENDING" {
		t.Fatalf("expected PENDING outbox status before drain, got %s", status)
	}

	// Drain batch and verify Redis stream entry + PUBLISHED transition
	drained, err := relay.DrainBatch(ctx, 100)
	if err != nil {
		t.Fatalf("drain batch: %v", err)
	}
	if drained < 1 {
		t.Fatalf("expected at least 1 drained event, got %d", drained)
	}

	if err := pool.QueryRow(ctx, `SELECT status FROM ledger_outbox WHERE tx_id = $1`, txRec.ID).Scan(&status); err != nil {
		t.Fatalf("re-query outbox row: %v", err)
	}
	if status != "PUBLISHED" {
		t.Fatalf("expected PUBLISHED status after drain, got %s", status)
	}

	msgs, err := rdb.XRange(ctx, streamKey, "-", "+").Result()
	if err != nil {
		t.Fatalf("xrange stream: %v", err)
	}
	found := false
	for _, m := range msgs {
		if m.Values["tx_id"] == txRec.ID.String() && m.Values["tx_type"] == "P2P_TRANSFER" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected tx_id %s in Redis stream %s", txRec.ID, streamKey)
	}
	_ = rdb.Del(ctx, streamKey).Err()
}
