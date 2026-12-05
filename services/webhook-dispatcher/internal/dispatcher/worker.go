package dispatcher

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	DefaultStreamKey     = "korapay:ledger:events"
	DefaultConsumerGroup = "korapay-webhook-workers"
)

type DeliveryRecord struct {
	ID         uuid.UUID  `json:"id"`
	EventID    string     `json:"event_id"`
	MerchantID uuid.UUID  `json:"merchant_id"`
	TxID       uuid.UUID  `json:"tx_id"`
	EventType  string     `json:"event_type"`
	TargetURL  string     `json:"target_url"`
	HTTPStatus int        `json:"http_status"`
	Status     string     `json:"status"`
	Attempts   int        `json:"attempts"`
	LastError  string     `json:"last_error"`
	CreatedAt  time.Time  `json:"created_at"`
	Delivered  *time.Time `json:"delivered_at,omitempty"`
}

type Worker struct {
	pool         *pgxpool.Pool
	rdb          *redis.Client
	httpClient   *http.Client
	streamKey    string
	groupName    string
	consumerName string
}

func NewWorker(pool *pgxpool.Pool, rdb *redis.Client, streamKey, groupName, consumerName string) *Worker {
	if streamKey == "" {
		streamKey = DefaultStreamKey
	}
	if groupName == "" {
		groupName = DefaultConsumerGroup
	}
	if consumerName == "" {
		consumerName = "worker-1"
	}
	return &Worker{
		pool:         pool,
		rdb:          rdb,
		httpClient:   &http.Client{Timeout: 5 * time.Second},
		streamKey:    streamKey,
		groupName:    groupName,
		consumerName: consumerName,
	}
}

func (w *Worker) EnsureConsumerGroup(ctx context.Context) error {
	err := w.rdb.XGroupCreateMkStream(ctx, w.streamKey, w.groupName, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create consumer group: %w", err)
	}
	return nil
}

func SignPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// ProcessOnce reads a batch of stream events via XREADGROUP, dispatches signed webhooks for merchant events, and XACKs them.
func (w *Worker) ProcessOnce(ctx context.Context, count int64, block time.Duration) (int, error) {
	if err := w.EnsureConsumerGroup(ctx); err != nil {
		return 0, err
	}
	streams, err := w.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    w.groupName,
		Consumer: w.consumerName,
		Streams:  []string{w.streamKey, ">"},
		Count:    count,
		Block:    block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("xreadgroup: %w", err)
	}

	processed := 0
	for _, st := range streams {
		for _, msg := range st.Messages {
			if err := w.handleMessage(ctx, msg); err != nil {
				log.Printf("webhook message %s failed: %v", msg.ID, err)
				continue
			}
			_ = w.rdb.XAck(ctx, w.streamKey, w.groupName, msg.ID).Err()
			processed++
		}
	}
	return processed, nil
}

func (w *Worker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
			if _, err := w.ProcessOnce(ctx, 25, 1*time.Second); err != nil && ctx.Err() == nil {
				log.Printf("webhook worker poll error: %v", err)
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
}

func (w *Worker) handleMessage(ctx context.Context, msg redis.XMessage) error {
	txType, _ := msg.Values["tx_type"].(string)
	switch txType {
	case "MERCHANT_CHECKOUT", "ESCROW_HOLD", "ESCROW_RELEASE", "ESCROW_REFUND":
	default:
		return nil // Non-merchant event; acknowledge immediately
	}

	eventID, _ := msg.Values["event_id"].(string)
	if eventID == "" {
		eventID = msg.ID
	}
	txIDStr, _ := msg.Values["tx_id"].(string)
	txID, err := uuid.Parse(txIDStr)
	if err != nil {
		return fmt.Errorf("invalid tx_id in stream event: %w", err)
	}
	rawPayload, _ := msg.Values["payload"].(string)

	var envelope struct {
		Metadata map[string]any `json:"metadata"`
	}
	_ = json.Unmarshal([]byte(rawPayload), &envelope)

	merchantID, err := w.resolveMerchantID(ctx, txID, envelope.Metadata)
	if err != nil {
		return err
	}
	if merchantID == uuid.Nil {
		return nil
	}

	var webhookURL, webhookSecret, businessName, tillNumber string
	err = w.pool.QueryRow(ctx, `
		SELECT webhook_url, webhook_secret, business_name, till_number
		FROM merchants WHERE id = $1
	`, merchantID).Scan(&webhookURL, &webhookSecret, &businessName, &tillNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	bodyBytes, _ := json.Marshal(map[string]any{
		"event_id":      eventID,
		"event_type":    txType,
		"tx_id":         txID.String(),
		"merchant_id":   merchantID.String(),
		"business_name": businessName,
		"till_number":   tillNumber,
		"data":          json.RawMessage(rawPayload),
		"sent_at":       time.Now().UTC().Format(time.RFC3339),
	})

	if strings.TrimSpace(webhookURL) == "" {
		_, _ = w.pool.Exec(ctx, `
			INSERT INTO merchant_webhook_deliveries
				(event_id, merchant_id, tx_id, event_type, target_url, request_body, signature, status, attempts, last_error)
			VALUES ($1, $2, $3, $4, '', $5::jsonb, '', 'SKIPPED', 0, 'merchant webhook_url not configured')
			ON CONFLICT (event_id, merchant_id) DO NOTHING
		`, eventID, merchantID, txID, txType, string(bodyBytes))
		return nil
	}

	sig := SignPayload(webhookSecret, bodyBytes)
	var statusCode int
	var lastErr string
	delivered := false
	attempts := 0

	for attempt := 1; attempt <= 3; attempt++ {
		attempts = attempt
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(bodyBytes))
		if reqErr != nil {
			lastErr = reqErr.Error()
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-KoraPay-Event", txType)
		req.Header.Set("X-KoraPay-Delivery", eventID)
		req.Header.Set("X-KoraPay-Signature", sig)

		resp, doErr := w.httpClient.Do(req)
		if doErr != nil {
			lastErr = doErr.Error()
			time.Sleep(time.Duration(attempt*100) * time.Millisecond)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		statusCode = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			delivered = true
			lastErr = ""
			break
		}
		lastErr = fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode)
		time.Sleep(time.Duration(attempt*100) * time.Millisecond)
	}

	status := "FAILED"
	var deliveredAt *time.Time
	if delivered {
		status = "DELIVERED"
		now := time.Now().UTC()
		deliveredAt = &now
	}

	_, err = w.pool.Exec(ctx, `
		INSERT INTO merchant_webhook_deliveries
			(event_id, merchant_id, tx_id, event_type, target_url, request_body, signature, http_status, status, attempts, last_error, delivered_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (event_id, merchant_id) DO NOTHING
	`, eventID, merchantID, txID, txType, webhookURL, string(bodyBytes), sig, statusCode, status, attempts, lastErr, deliveredAt)
	return err
}

func (w *Worker) resolveMerchantID(ctx context.Context, txID uuid.UUID, meta map[string]any) (uuid.UUID, error) {
	if raw, ok := meta["merchant_id"].(string); ok {
		if id, err := uuid.Parse(raw); err == nil {
			return id, nil
		}
	}
	var id uuid.UUID
	err := w.pool.QueryRow(ctx, `
		SELECT m.id
		FROM ledger_entries le
		JOIN sub_accounts sa ON sa.id = le.sub_account_id
		JOIN merchants m ON m.user_id = sa.user_id
		WHERE le.tx_id = $1
		LIMIT 1
	`, txID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	return id, err
}

func (w *Worker) ListRecentDeliveries(ctx context.Context, limit int) ([]DeliveryRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := w.pool.Query(ctx, `
		SELECT id, event_id, merchant_id, tx_id, event_type, target_url, http_status, status, attempts, last_error, created_at, delivered_at
		FROM merchant_webhook_deliveries
		ORDER BY created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]DeliveryRecord, 0)
	for rows.Next() {
		var d DeliveryRecord
		if err := rows.Scan(&d.ID, &d.EventID, &d.MerchantID, &d.TxID, &d.EventType, &d.TargetURL, &d.HTTPStatus, &d.Status, &d.Attempts, &d.LastError, &d.CreatedAt, &d.Delivered); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
