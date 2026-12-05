package savings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
)

var (
	ErrPotNotFound          = errors.New("savings pot not found")
	ErrInvalidAmount        = errors.New("amount must be positive")
	ErrSavingsPotLocked     = errors.New("savings pot is time-locked; pass force_break=true to withdraw with break fee")
	ErrInsufficientPotFunds = errors.New("insufficient balance in savings pot")
)

type Pot struct {
	ID           uuid.UUID  `json:"id"`
	UserID       uuid.UUID  `json:"user_id"`
	Name         string     `json:"name"`
	TargetMinor  int64      `json:"target_minor"`
	CurrentMinor int64      `json:"current_minor"`
	Currency     string     `json:"currency"`
	LockUntil    *time.Time `json:"lock_until,omitempty"`
	BreakFeeBps  int        `json:"break_fee_bps"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
}

type CreatePotInput struct {
	UserID      uuid.UUID
	Name        string
	TargetMinor int64
	LockUntil   *time.Time
	BreakFeeBps int
}

type Service struct {
	pool   *pgxpool.Pool
	engine *ledger.Engine
}

func NewService(pool *pgxpool.Pool, engine *ledger.Engine) *Service {
	return &Service{pool: pool, engine: engine}
}

func (s *Service) CreatePot(ctx context.Context, in CreatePotInput) (*Pot, error) {
	if strings.TrimSpace(in.Name) == "" || in.TargetMinor <= 0 {
		return nil, fmt.Errorf("name and positive target_minor are required")
	}
	feeBps := in.BreakFeeBps
	if feeBps <= 0 {
		feeBps = 250
	}

	var p Pot
	err := s.pool.QueryRow(ctx, `
		INSERT INTO savings_pots (user_id, name, target_minor, currency, lock_until, break_fee_bps)
		VALUES ($1, $2, $3, 'KES', $4, $5)
		RETURNING id, user_id, name, target_minor, current_minor, currency, lock_until, break_fee_bps, status, created_at
	`, in.UserID, strings.TrimSpace(in.Name), in.TargetMinor, in.LockUntil, feeBps).Scan(
		&p.ID, &p.UserID, &p.Name, &p.TargetMinor, &p.CurrentMinor, &p.Currency, &p.LockUntil, &p.BreakFeeBps, &p.Status, &p.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("create savings pot: %w", err)
	}
	return &p, nil
}

// DepositToPot sweeps funds from user AVAILABLE -> user SAVINGS and credits the target pot.
func (s *Service) DepositToPot(ctx context.Context, idempotencyKey string, userID, potID uuid.UUID, amountMinor int64) (*Pot, error) {
	if amountMinor <= 0 {
		return nil, ErrInvalidAmount
	}

	var potName string
	err := s.pool.QueryRow(ctx, `SELECT name FROM savings_pots WHERE id = $1 AND user_id = $2`, potID, userID).Scan(&potName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPotNotFound
	}
	if err != nil {
		return nil, err
	}

	availID, err := s.lookupUserBucket(ctx, userID, "AVAILABLE", "KES")
	if err != nil {
		return nil, err
	}
	savingsID, err := s.lookupUserBucket(ctx, userID, "SAVINGS", "KES")
	if err != nil {
		return nil, err
	}

	_, err = s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: fmt.Sprintf("pot-deposit-%s", idempotencyKey),
		TxType:         "SAVINGS_SWEEP",
		Reference:      potID.String(),
		Metadata: map[string]any{
			"pot_id":   potID.String(),
			"pot_name": potName,
		},
		Postings: []ledger.Posting{
			{SubAccountID: availID, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
			{SubAccountID: savingsID, Direction: ledger.Credit, AmountMinor: amountMinor, Currency: "KES"},
		},
	})
	if err != nil {
		return nil, err
	}

	var p Pot
	err = s.pool.QueryRow(ctx, `
		UPDATE savings_pots
		SET current_minor = current_minor + $2,
		    status = CASE WHEN current_minor + $2 >= target_minor THEN 'COMPLETED' ELSE status END
		WHERE id = $1 AND user_id = $3
		RETURNING id, user_id, name, target_minor, current_minor, currency, lock_until, break_fee_bps, status, created_at
	`, potID, amountMinor, userID).Scan(
		&p.ID, &p.UserID, &p.Name, &p.TargetMinor, &p.CurrentMinor, &p.Currency, &p.LockUntil, &p.BreakFeeBps, &p.Status, &p.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update pot balance: %w", err)
	}
	return &p, nil
}

// WithdrawFromPot moves funds from user SAVINGS -> user AVAILABLE, applying break_fee_bps if lock_until has not passed.
func (s *Service) WithdrawFromPot(ctx context.Context, idempotencyKey string, userID, potID uuid.UUID, amountMinor int64, forceBreak bool) (*Pot, int64, error) {
	if amountMinor <= 0 {
		return nil, 0, ErrInvalidAmount
	}

	var p Pot
	err := s.pool.QueryRow(ctx, `
		SELECT id, user_id, name, target_minor, current_minor, currency, lock_until, break_fee_bps, status, created_at
		FROM savings_pots WHERE id = $1 AND user_id = $2
	`, potID, userID).Scan(
		&p.ID, &p.UserID, &p.Name, &p.TargetMinor, &p.CurrentMinor, &p.Currency, &p.LockUntil, &p.BreakFeeBps, &p.Status, &p.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, ErrPotNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	if p.CurrentMinor < amountMinor {
		return nil, 0, ErrInsufficientPotFunds
	}

	isLocked := p.LockUntil != nil && time.Now().UTC().Before(p.LockUntil.UTC())
	if isLocked && !forceBreak {
		return nil, 0, ErrSavingsPotLocked
	}

	var penaltyMinor int64
	if isLocked && forceBreak {
		penaltyMinor = (amountMinor * int64(p.BreakFeeBps)) / 10_000
	}
	netReturnMinor := amountMinor - penaltyMinor

	savingsID, err := s.lookupUserBucket(ctx, userID, "SAVINGS", "KES")
	if err != nil {
		return nil, 0, err
	}
	availID, err := s.lookupUserBucket(ctx, userID, "AVAILABLE", "KES")
	if err != nil {
		return nil, 0, err
	}

	postings := []ledger.Posting{
		{SubAccountID: savingsID, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
		{SubAccountID: availID, Direction: ledger.Credit, AmountMinor: netReturnMinor, Currency: "KES"},
	}
	if penaltyMinor > 0 {
		revID, err := s.lookupSystemBucket(ctx, "PLATFORM_REVENUE", "KES")
		if err != nil {
			return nil, 0, err
		}
		postings = append(postings, ledger.Posting{
			SubAccountID: revID,
			Direction:    ledger.Credit,
			AmountMinor:  penaltyMinor,
			Currency:     "KES",
		})
	}

	_, err = s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: fmt.Sprintf("pot-withdraw-%s", idempotencyKey),
		TxType:         "SAVINGS_WITHDRAWAL",
		Reference:      potID.String(),
		Metadata: map[string]any{
			"pot_id":        potID.String(),
			"early_break":   isLocked,
			"penalty_minor": penaltyMinor,
		},
		Postings: postings,
	})
	if err != nil {
		return nil, 0, err
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE savings_pots
		SET current_minor = current_minor - $2
		WHERE id = $1 AND user_id = $3
		RETURNING id, user_id, name, target_minor, current_minor, currency, lock_until, break_fee_bps, status, created_at
	`, potID, amountMinor, userID).Scan(
		&p.ID, &p.UserID, &p.Name, &p.TargetMinor, &p.CurrentMinor, &p.Currency, &p.LockUntil, &p.BreakFeeBps, &p.Status, &p.CreatedAt,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("deduct pot balance: %w", err)
	}
	return &p, penaltyMinor, nil
}

func (s *Service) lookupUserBucket(ctx context.Context, userID uuid.UUID, bucket, currency string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM sub_accounts
		WHERE user_id = $1 AND owner_type = 'USER' AND bucket = $2 AND currency = $3
	`, userID, bucket, currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ledger.ErrAccountNotFound
	}
	return id, err
}

func (s *Service) lookupSystemBucket(ctx context.Context, bucket, currency string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM sub_accounts
		WHERE user_id IS NULL AND owner_type = 'SYSTEM' AND bucket = $1 AND currency = $2
	`, bucket, currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = s.pool.Exec(ctx, `
			INSERT INTO sub_accounts (user_id, owner_type, bucket, currency, balance_minor)
			VALUES (NULL, 'SYSTEM', $1, $2, 0)
			ON CONFLICT DO NOTHING
		`, bucket, currency)
		err = s.pool.QueryRow(ctx, `
			SELECT id FROM sub_accounts
			WHERE user_id IS NULL AND owner_type = 'SYSTEM' AND bucket = $1 AND currency = $2
		`, bucket, currency).Scan(&id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ledger.ErrAccountNotFound
	}
	return id, err
}
