package dispatcher_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/webhook-dispatcher/internal/dispatcher"
)

func TestMerchantWebhookHMACDeliveryAndRetry(t *testing.T) {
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

	var calls atomic.Int32
	var receivedSig string
	var receivedBody []byte
	secret := "whsec_korapay_test_secret_99"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		receivedSig = r.Header.Get("X-KoraPay-Signature")
		receivedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	var userID, merchantID uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (phone_number, full_name, kyc_tier)
		VALUES ($1, 'Java House Coffee', 3)
		RETURNING id
	`, "+254760"+suffix).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO merchants (user_id, business_name, till_number, mdr_bps, webhook_url, webhook_secret)
		VALUES ($1, 'Java House Coffee', $2, 150, $3, $4)
		RETURNING id
	`, userID, "88"+suffix, srv.URL, secret).Scan(&merchantID); err != nil {
		t.Fatalf("insert merchant: %v", err)
	}

	streamKey := "korapay:test:webhooks:" + suffix
	eventID := uuid.NewString()
	txID := uuid.NewString()
	payload, _ := json.Marshal(map[string]any{
		"tx_id":   txID,
		"tx_type": "MERCHANT_CHECKOUT",
		"metadata": map[string]any{
			"merchant_id":  merchantID.String(),
			"amount_minor": 45000,
		},
	})

	if err := rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: streamKey,
		Values: map[string]any{
			"event_id":  eventID,
			"tx_id":     txID,
			"seq_num":   1,
			"tx_type":   "MERCHANT_CHECKOUT",
			"reference": "POS-001",
			"payload":   string(payload),
		},
	}).Err(); err != nil {
		t.Fatalf("xadd: %v", err)
	}

	worker := dispatcher.NewWorker(pool, rdb, streamKey, "test-group-"+suffix, "test-consumer")
	n, err := worker.ProcessOnce(ctx, 10, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("process once: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 processed stream message, got %d", n)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 HTTP attempts (1 retry + 1 success), got %d", calls.Load())
	}
	expectedSig := dispatcher.SignPayload(secret, receivedBody)
	if receivedSig != expectedSig {
		t.Fatalf("HMAC signature mismatch: got %s want %s", receivedSig, expectedSig)
	}

	var status string
	var attempts int
	if err := pool.QueryRow(ctx, `
		SELECT status, attempts FROM merchant_webhook_deliveries WHERE event_id = $1 AND merchant_id = $2
	`, eventID, merchantID).Scan(&status, &attempts); err != nil {
		t.Fatalf("query delivery record: %v", err)
	}
	if status != "DELIVERED" || attempts != 2 {
		t.Fatalf("expected DELIVERED in 2 attempts, got status=%s attempts=%d", status, attempts)
	}
	_ = rdb.Del(ctx, streamKey).Err()
}
