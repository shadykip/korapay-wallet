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

type Service struct {
	pool   *pgxpool.Pool
	engine *ledger.Engine
	guards *guardrails.Guardrails
}

func NewService(pool *pgxpool.Pool, engine *ledger.Engine, guards *guardrails.Guardrails) *Service {
	return &Service{pool: pool, engine: engine, guards: guards}
}

type UserWallet struct {
	UserID      uuid.UUID        `json:"user_id"`
	PhoneNumber string           `json:"phone_number"`
	FullName    string           `json:"full_name"`
	KYCTier     string           `json:"kyc_tier"`
	BalancesKES map[string]int64 `json:"balances_kes_minor"`
}

func (s *Service) CreateUserWithBuckets(ctx context.Context, phone, fullName string, initialDepositMinor int64) (*UserWallet, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID uuid.UUID
	var kycTier string
	err = tx.QueryRow(ctx, `
		INSERT INTO users (phone_number, full_name)
		VALUES ($1, $2)
		RETURNING id, kyc_tier
	`, phone, fullName).Scan(&userID, &kycTier)
	if err != nil {
		return nil, fmt.Errorf("insert user: %w", err)
	}

	buckets := []string{"AVAILABLE", "HELD", "SAVINGS"}
	var availableSubID uuid.UUID
	for _, b := range buckets {
		var subID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO sub_accounts (user_id, owner_type, bucket, currency, balance_minor)
			VALUES ($1, 'USER', $2, 'KES', 0)
			RETURNING id
		`, userID, b).Scan(&subID)
		if err != nil {
			return nil, fmt.Errorf("create %s sub_account: %w", b, err)
		}
		if b == "AVAILABLE" {
			availableSubID = subID
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	if initialDepositMinor > 0 {
		clearingID, err := s.lookupSystemBucket(ctx, "MPESA_CLEARING", "KES")
		if err != nil {
			return nil, err
		}
		_, err = s.engine.PostTransaction(ctx, ledger.PostRequest{
			IdempotencyKey: fmt.Sprintf("seed-deposit-%s", userID.String()),
			TxType:         "DEPOSIT_MPESA",
			Reference:      "INITIAL_SEED",
			Description:    "Initial wallet funding",
			Postings: []ledger.Posting{
				{SubAccountID: clearingID, Direction: ledger.Debit, AmountMinor: initialDepositMinor, Currency: "KES"},
				{SubAccountID: availableSubID, Direction: ledger.Credit, AmountMinor: initialDepositMinor, Currency: "KES"},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("seed deposit: %w", err)
		}
	}

	return s.GetWalletProfile(ctx, userID)
}

func (s *Service) UpdateKYCTier(ctx context.Context, userID uuid.UUID, tier string) (*UserWallet, error) {
	if s.guards == nil {
		return nil, fmt.Errorf("guardrails not configured")
	}
	if err := s.guards.UpdateUserKYCTier(ctx, userID, tier); err != nil {
		return nil, err
	}
	return s.GetWalletProfile(ctx, userID)
}

func (s *Service) GetWalletProfile(ctx context.Context, userID uuid.UUID) (*UserWallet, error) {
	var w UserWallet
	w.UserID = userID
	w.BalancesKES = make(map[string]int64)

	err := s.pool.QueryRow(ctx, `
		SELECT phone_number, full_name, kyc_tier FROM users WHERE id = $1
	`, userID).Scan(&w.PhoneNumber, &w.FullName, &w.KYCTier)
	if err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT bucket, balance_minor
		FROM sub_accounts
		WHERE user_id = $1 AND currency = 'KES'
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
		w.BalancesKES[bucket] = bal
	}
	return &w, rows.Err()
}

func (s *Service) TransferP2P(ctx context.Context, idempotencyKey string, fromUserID, toUserID uuid.UUID, amountMinor int64, note string) (*ledger.TxReceipt, error) {
	if fromUserID == toUserID {
		return nil, fmt.Errorf("cannot transfer to self")
	}
	if amountMinor <= 0 {
		return nil, ledger.ErrInvalidAmount
	}

	var releaseVelocity func()
	if s.guards != nil {
		var err error
		releaseVelocity, err = s.guards.CheckAndReserveTransfer(ctx, fromUserID, toUserID, amountMinor, idempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	fromSubID, err := s.lookupUserBucket(ctx, fromUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}
	toSubID, err := s.lookupUserBucket(ctx, toUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	receipt, err := s.engine.PostTransaction(ctx, ledger.PostRequest{
		IdempotencyKey: idempotencyKey,
		TxType:         "P2P_TRANSFER",
		Reference:      fmt.Sprintf("%s->%s", fromUserID.String()[:8], toUserID.String()[:8]),
		Description:    note,
		Postings: []ledger.Posting{
			{SubAccountID: fromSubID, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
			{SubAccountID: toSubID, Direction: ledger.Credit, AmountMinor: amountMinor, Currency: "KES"},
		},
	})
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}
	if receipt.Replayed && releaseVelocity != nil {
		releaseVelocity()
	}
	return receipt, nil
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
