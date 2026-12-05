package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrInsufficientFunds  = errors.New("insufficient funds in source sub-account")
	ErrInvalidPosting     = errors.New("invalid ledger posting: must have >= 2 legs and balanced debits/credits")
	ErrAccountNotFound    = errors.New("one or more sub-accounts not found")
	ErrAccountFrozen      = errors.New("wallet user account is not active")
	ErrHashChainCorrupted = errors.New("ledger hash chain verification failed")
)

const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

type Direction string

const (
	Debit  Direction = "DEBIT"
	Credit Direction = "CREDIT"
)

type Posting struct {
	SubAccountID uuid.UUID `json:"sub_account_id"`
	Direction    Direction `json:"direction"`
	AmountMinor  int64     `json:"amount_minor"`
	Currency     string    `json:"currency"`
}

type PostTransactionInput struct {
	IdempotencyKey string
	TxType         string
	Reference      string
	Metadata       map[string]any
	Postings       []Posting
}

type TransactionRecord struct {
	ID             uuid.UUID `json:"id"`
	IdempotencyKey string    `json:"idempotency_key"`
	TxType         string    `json:"tx_type"`
	Reference      string    `json:"reference"`
	PrevHash       string    `json:"prev_hash"`
	TxHash         string    `json:"tx_hash"`
	CreatedAt      time.Time `json:"created_at"`
	Replayed       bool      `json:"replayed"`
}

type Engine struct {
	pool *pgxpool.Pool
}

func NewEngine(pool *pgxpool.Pool) *Engine {
	return &Engine{pool: pool}
}

// PostTransaction atomically validates, lock-orders, hash-chains, and posts a balanced double-entry transaction.
func (e *Engine) PostTransaction(ctx context.Context, in PostTransactionInput) (*TransactionRecord, error) {
	if err := validatePostings(in.Postings); err != nil {
		return nil, err
	}

	if existing, found, err := e.findByIdempotencyKey(ctx, in.IdempotencyKey); err != nil {
		return nil, err
	} else if found {
		existing.Replayed = true
		return existing, nil
	}

	tx, err := e.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rec TransactionRecord
	err = tx.QueryRow(ctx, `
		SELECT id, idempotency_key, tx_type, reference, prev_hash, tx_hash, created_at
		FROM ledger_transactions
		WHERE idempotency_key = $1
	`, in.IdempotencyKey).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.TxType, &rec.Reference, &rec.PrevHash, &rec.TxHash, &rec.CreatedAt,
	)
	if err == nil {
		rec.Replayed = true
		return &rec, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("idempotency lookup: %w", err)
	}

	// Lexicographical lock ordering eliminates circular-wait deadlocks under bidirectional transfers
	uniqueIDs := uniqueSortedAccountIDs(in.Postings)
	idStrings := make([]string, len(uniqueIDs))
	for i, id := range uniqueIDs {
		idStrings[i] = id.String()
	}

	rows, err := tx.Query(ctx, `
		SELECT sa.id, sa.owner_type, sa.balance_minor, COALESCE(u.status, 'ACTIVE')
		FROM sub_accounts sa
		LEFT JOIN users u ON u.id = sa.user_id
		WHERE sa.id = ANY($1::uuid[])
		ORDER BY sa.id ASC
		FOR UPDATE OF sa
	`, idStrings)
	if err != nil {
		return nil, fmt.Errorf("lock sub_accounts: %w", err)
	}

	type lockedAccount struct {
		ownerType string
		balance   int64
		status    string
	}
	locked := make(map[uuid.UUID]lockedAccount, len(uniqueIDs))
	for rows.Next() {
		var id uuid.UUID
		var acc lockedAccount
		if err := rows.Scan(&id, &acc.ownerType, &acc.balance, &acc.status); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan locked account: %w", err)
		}
		locked[id] = acc
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(locked) != len(uniqueIDs) {
		return nil, ErrAccountNotFound
	}

	deltas := make(map[uuid.UUID]int64, len(uniqueIDs))
	for _, p := range in.Postings {
		acc := locked[p.SubAccountID]
		if acc.ownerType == "USER" && acc.status != "ACTIVE" {
			return nil, ErrAccountFrozen
		}
		if p.Direction == Credit {
			deltas[p.SubAccountID] += p.AmountMinor
		} else {
			deltas[p.SubAccountID] -= p.AmountMinor
		}
	}

	for _, id := range uniqueIDs {
		acc := locked[id]
		if acc.ownerType == "USER" && (acc.balance+deltas[id]) < 0 {
			return nil, ErrInsufficientFunds
		}
	}

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(9042001)`); err != nil {
		return nil, fmt.Errorf("advisory chain lock: %w", err)
	}

	prevHash := GenesisHash
	err = tx.QueryRow(ctx, `
		SELECT tx_hash FROM ledger_transactions ORDER BY seq_num DESC LIMIT 1
	`).Scan(&prevHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("fetch prev_hash: %w", err)
	}

	txHash, err := computeTxHash(prevHash, in.IdempotencyKey, in.TxType, in.Reference, in.Postings)
	if err != nil {
		return nil, err
	}

	metaBytes, err := json.Marshal(in.Metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal metadata: %w", err)
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (idempotency_key, tx_type, reference, metadata, prev_hash, tx_hash)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6)
		RETURNING id, idempotency_key, tx_type, reference, prev_hash, tx_hash, created_at
	`, in.IdempotencyKey, in.TxType, in.Reference, string(metaBytes), prevHash, txHash).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.TxType, &rec.Reference, &rec.PrevHash, &rec.TxHash, &rec.CreatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_ = tx.Rollback(ctx)
			if existing, found, lookupErr := e.findByIdempotencyKey(ctx, in.IdempotencyKey); lookupErr == nil && found {
				existing.Replayed = true
				return existing, nil
			}
		}
		return nil, fmt.Errorf("insert ledger_transaction: %w", err)
	}

	for _, p := range in.Postings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (transaction_id, sub_account_id, direction, amount_minor, currency)
			VALUES ($1, $2, $3, $4, $5)
		`, rec.ID, p.SubAccountID, string(p.Direction), p.AmountMinor, p.Currency); err != nil {
			return nil, fmt.Errorf("insert ledger_entry: %w", err)
		}
	}

	for _, id := range uniqueIDs {
		if _, err := tx.Exec(ctx, `
			UPDATE sub_accounts
			SET balance_minor = balance_minor + $1, version = version + 1
			WHERE id = $2
		`, deltas[id], id); err != nil {
			return nil, fmt.Errorf("update sub_account balance: %w", err)
		}
	}

	payloadBytes, err := json.Marshal(map[string]any{
		"tx_id":       rec.ID.String(),
		"tx_type":     rec.TxType,
		"reference":   rec.Reference,
		"tx_hash":     rec.TxHash,
		"metadata":    in.Metadata,
		"occurred_at": rec.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, fmt.Errorf("marshal outbox payload: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ledger_outbox (tx_id, seq_num, tx_type, reference, payload)
		SELECT id, seq_num, tx_type, reference, $2::jsonb
		FROM ledger_transactions
		WHERE id = $1
	`, rec.ID, string(payloadBytes)); err != nil {
		return nil, fmt.Errorf("insert ledger_outbox: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit ledger tx: %w", err)
	}

	return &rec, nil
}

func (e *Engine) findByIdempotencyKey(ctx context.Context, key string) (*TransactionRecord, bool, error) {
	var rec TransactionRecord
	err := e.pool.QueryRow(ctx, `
		SELECT id, idempotency_key, tx_type, reference, prev_hash, tx_hash, created_at
		FROM ledger_transactions
		WHERE idempotency_key = $1
	`, key).Scan(&rec.ID, &rec.IdempotencyKey, &rec.TxType, &rec.Reference, &rec.PrevHash, &rec.TxHash, &rec.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

func validatePostings(postings []Posting) error {
	if len(postings) < 2 {
		return ErrInvalidPosting
	}
	debitByCcy := make(map[string]int64)
	creditByCcy := make(map[string]int64)

	for _, p := range postings {
		if p.AmountMinor <= 0 || len(p.Currency) != 3 {
			return ErrInvalidPosting
		}
		switch p.Direction {
		case Debit:
			debitByCcy[p.Currency] += p.AmountMinor
		case Credit:
			creditByCcy[p.Currency] += p.AmountMinor
		default:
			return ErrInvalidPosting
		}
	}

	for ccy, deb := range debitByCcy {
		if creditByCcy[ccy] != deb {
			return ErrInvalidPosting
		}
	}
	for ccy, cred := range creditByCcy {
		if debitByCcy[ccy] != cred {
			return ErrInvalidPosting
		}
	}
	return nil
}

func uniqueSortedAccountIDs(postings []Posting) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(postings))
	out := make([]uuid.UUID, 0, len(postings))
	for _, p := range postings {
		if _, ok := seen[p.SubAccountID]; !ok {
			seen[p.SubAccountID] = struct{}{}
			out = append(out, p.SubAccountID)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.Compare(out[i].String(), out[j].String()) < 0
	})
	return out
}

func computeTxHash(prevHash, idempotencyKey, txType, reference string, postings []Posting) (string, error) {
	norm := make([]Posting, len(postings))
	copy(norm, postings)
	sort.Slice(norm, func(i, j int) bool {
		if norm[i].Direction != norm[j].Direction {
			return norm[i].Direction > norm[j].Direction // DEBIT before CREDIT
		}
		if norm[i].SubAccountID != norm[j].SubAccountID {
			return norm[i].SubAccountID.String() < norm[j].SubAccountID.String()
		}
		return norm[i].AmountMinor < norm[j].AmountMinor
	})
	canonical, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	payload := fmt.Sprintf("%s|%s|%s|%s|%s", prevHash, idempotencyKey, txType, reference, string(canonical))
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:]), nil
}
