package outbox

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const DefaultStreamKey = "korapay:ledger:events"

type Stats struct {
	PendingCount    int64 `json:"pending_count"`
	PublishedCount  int64 `json:"published_count"`
	DeadLetterCount int64 `json:"dead_letter_count"`
	StreamLength    int64 `json:"stream_length"`
}

type Relay struct {
	pool      *pgxpool.Pool
	rdb       *redis.Client
	streamKey string
}

func NewRelay(pool *pgxpool.Pool, rdb *redis.Client, streamKey string) *Relay {
	if streamKey == "" {
		streamKey = DefaultStreamKey
	}
	return &Relay{pool: pool, rdb: rdb, streamKey: streamKey}
}

// DrainBatch atomically claims up to batchSize PENDING outbox rows using SKIP LOCKED,
// publishes each to Redis Streams via XADD, and marks them PUBLISHED.
func (r *Relay) DrainBatch(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = 50
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin outbox batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id, tx_id, seq_num, tx_type, reference, payload::text, attempts
		FROM ledger_outbox
		WHERE status = 'PENDING' AND next_attempt_at <= NOW()
		ORDER BY seq_num ASC
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`, batchSize)
	if err != nil {
		return 0, fmt.Errorf("poll ledger_outbox: %w", err)
	}

	type item struct {
		id        uuid.UUID
		txID      uuid.UUID
		seqNum    int64
		txType    string
		reference string
		payload   string
		attempts  int
	}
	var batch []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.txID, &it.seqNum, &it.txType, &it.reference, &it.payload, &it.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	published := 0
	for _, it := range batch {
		_, xaddErr := r.rdb.XAdd(ctx, &redis.XAddArgs{
			Stream: r.streamKey,
			MaxLen: 100_000,
			Approx: true,
			Values: map[string]any{
				"event_id":  it.id.String(),
				"tx_id":     it.txID.String(),
				"seq_num":   it.seqNum,
				"tx_type":   it.txType,
				"reference": it.reference,
				"payload":   it.payload,
			},
		}).Result()

		if xaddErr != nil {
			nextAttempts := it.attempts + 1
			newStatus := "PENDING"
			if nextAttempts >= 5 {
				newStatus = "DEAD_LETTER"
			}
			backoff := time.Duration(nextAttempts*nextAttempts) * time.Second
			_, _ = tx.Exec(ctx, `
				UPDATE ledger_outbox
				SET attempts = $2, status = $3, last_error = $4, next_attempt_at = NOW() + $5::interval
				WHERE id = $1
			`, it.id, nextAttempts, newStatus, xaddErr.Error(), fmt.Sprintf("%d seconds", int(backoff.Seconds())))
			continue
		}

		if _, err := tx.Exec(ctx, `
			UPDATE ledger_outbox
			SET status = 'PUBLISHED', published_at = NOW()
			WHERE id = $1
		`, it.id); err != nil {
			return published, fmt.Errorf("mark outbox published: %w", err)
		}
		published++
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit outbox batch: %w", err)
	}
	return published, nil
}

// RunWorker continuously polls and publishes outbox events until ctx is canceled.
func (r *Relay) RunWorker(ctx context.Context, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = 250 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.DrainBatch(ctx, 100); err != nil && ctx.Err() == nil {
				log.Printf("outbox relay error: %v", err)
			}
		}
	}
}

func (r *Relay) GetStats(ctx context.Context) (*Stats, error) {
	var st Stats
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN status = 'PENDING' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'PUBLISHED' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'DEAD_LETTER' THEN 1 ELSE 0 END), 0)
		FROM ledger_outbox
	`).Scan(&st.PendingCount, &st.PublishedCount, &st.DeadLetterCount); err != nil {
		return nil, err
	}
	xlen, err := r.rdb.XLen(ctx, r.streamKey).Result()
	if err == nil {
		st.StreamLength = xlen
	}
	return &st, nil
}
