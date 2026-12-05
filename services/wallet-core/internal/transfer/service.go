package transfer

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
)

var (
	ErrSelfTransfer  = errors.New("cannot transfer funds to the same user")
	ErrInvalidAmount = errors.New("transfer amount must be positive")
)

type Service struct {
	pool   *pgxpool.Pool
	engine *ledger.Engine
	guards *guardrails.Guardrails
}

func NewService(pool *pgxpool.Pool, engine *ledger.Engine, guards *guardrails.Guardrails) *Service {
	return &Service{pool: pool, engine: engine, guards: guards}
}

type WalletProfile struct {
	UserID      uuid.UUID        `json:"user_id"`
	PhoneE164   string           `json:"phone_e164"`
	FullName    string           `json:"full_name"`
	KYCTier     int16            `json:"kyc_tier"`
	BalancesKES map[string]int64 `json:"balances_kes_minor"`
}

func (s *Service) CreateUserWithBuckets(ctx context.Context, phoneE164, fullName string, initialTopupMinor int64) (*WalletProfile, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO users (phone_e164, full_name)
		VALUES ($1, $2)
		RETURNING id
	`, phoneE164, fullName).Scan(&userID)
	if err != nil {
		return nil, fmt.Errorf("insert user: %w", err)
	}

	buckets := []string{"AVAILABLE", "HELD", "SAVINGS"}
	for _, bucket := range buckets {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sub_accounts (user_id, owner_type, bucket, currency, balance_minor)
			VALUES ($1, 'USER', $2, 'KES', 0)
		`, userID, bucket); err != nil {
			return nil, fmt.Errorf("provision bucket %s: %w", bucket, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	if initialTopupMinor > 0 {
		availID, err := s.lookupUserBucket(ctx, userID, "AVAILABLE", "KES")
		if err != nil {
			return nil, err
		}
		clearingID, err := s.lookupSystemBucket(ctx, "MPESA_CLEARING", "KES")
		if err != nil {
			return nil, err
		}
		_, err = s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
			IdempotencyKey: fmt.Sprintf("seed-topup-%s", userID.String()),
			TxType:         "TOPUP_MPESA",
			Reference:      "INITIAL_SEED",
			Metadata:       map[string]any{"source": "onboarding_seed"},
			Postings: []ledger.Posting{
				{SubAccountID: clearingID, Direction: ledger.Debit, AmountMinor: initialTopupMinor, Currency: "KES"},
				{SubAccountID: availID, Direction: ledger.Credit, AmountMinor: initialTopupMinor, Currency: "KES"},
			},
		})
		if err != nil {
			return nil, err
		}
	}

	return s.GetWalletProfile(ctx, userID)
}

func (s *Service) UpdateKYCTier(ctx context.Context, userID uuid.UUID, tier int16) (*WalletProfile, error) {
	if s.guards == nil {
		return nil, fmt.Errorf("guardrails not configured")
	}
	if err := s.guards.UpdateUserKYCTier(ctx, userID, tier); err != nil {
		return nil, err
	}
	return s.GetWalletProfile(ctx, userID)
}

func (s *Service) GetWalletProfile(ctx context.Context, userID uuid.UUID) (*WalletProfile, error) {
	var p WalletProfile
	p.UserID = userID
	p.BalancesKES = make(map[string]int64)

	err := s.pool.QueryRow(ctx, `
		SELECT phone_e164, full_name, kyc_tier FROM users WHERE id = $1
	`, userID).Scan(&p.PhoneE164, &p.FullName, &p.KYCTier)
	if err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT bucket, balance_minor FROM sub_accounts WHERE user_id = $1 AND currency = 'KES'
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var bucket string
		var bal int64
		if err := rows.Scan(&bucket, &bal); err != nil {
			return nil, err
		}
		p.BalancesKES[bucket] = bal
	}
	return &p, rows.Err()
}

func (s *Service) TransferP2P(ctx context.Context, idempotencyKey string, senderUserID, receiverUserID uuid.UUID, amountMinor int64, note string) (*ledger.TransactionRecord, error) {
	if senderUserID == receiverUserID {
		return nil, ErrSelfTransfer
	}
	if amountMinor <= 0 {
		return nil, ErrInvalidAmount
	}

	var releaseVelocity func()
	if s.guards != nil {
		var err error
		releaseVelocity, err = s.guards.CheckAndReserveTransfer(ctx, senderUserID, receiverUserID, amountMinor, idempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	senderAvail, err := s.lookupUserBucket(ctx, senderUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}
	receiverAvail, err := s.lookupUserBucket(ctx, receiverUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	rec, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: idempotencyKey,
		TxType:         "P2P_TRANSFER",
		Reference:      fmt.Sprintf("P2P:%s->%s", senderUserID.String()[:8], receiverUserID.String()[:8]),
		Metadata: map[string]any{
			"sender_user_id":   senderUserID.String(),
			"receiver_user_id": receiverUserID.String(),
			"note":             note,
		},
		Postings: []ledger.Posting{
			{SubAccountID: senderAvail, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
			{SubAccountID: receiverAvail, Direction: ledger.Credit, AmountMinor: amountMinor, Currency: "KES"},
		},
	})
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}
	if rec.Replayed && releaseVelocity != nil {
		releaseVelocity()
	}
	return rec, nil
}

func (s *Service) lookupUserBucket(ctx context.Context, userID uuid.UUID, bucket, currency string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM sub_accounts WHERE user_id = $1 AND bucket = $2 AND currency = $3
	`, userID, bucket, currency).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ledger.ErrAccountNotFound
	}
	return id, err
}

func (s *Service) lookupSystemBucket(ctx context.Context, bucket, currency string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO sub_accounts (user_id, owner_type, bucket, currency, balance_minor)
			SELECT NULL, 'SYSTEM', $1::varchar, $2::char(3), 0
			WHERE NOT EXISTS (
				SELECT 1 FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = $1::varchar AND currency = $2::char(3)
			)
			RETURNING id
		)
		SELECT id FROM inserted
		UNION ALL
		SELECT id FROM sub_accounts WHERE owner_type = 'SYSTEM' AND bucket = $1::varchar AND currency = $2::char(3)
		LIMIT 1
	`, bucket, currency).Scan(&id)
	return id, err
}
