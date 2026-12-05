package merchant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
)

var (
	ErrMerchantNotFound      = errors.New("merchant till or paybill not found")
	ErrMerchantInactive      = errors.New("merchant account is suspended")
	ErrSelfCheckout          = errors.New("merchant owner cannot checkout to own till/paybill")
	ErrInvalidAmount         = errors.New("checkout amount must be positive")
	ErrAccountRefRequired    = errors.New("account_reference is required for this paybill")
	ErrEscrowNotSupported    = errors.New("merchant has not enabled escrow checkout")
	ErrOrderNotFound         = errors.New("merchant order not found")
	ErrInvalidOrderTransition = errors.New("invalid merchant order state transition")
)

type Merchant struct {
	ID                uuid.UUID `json:"id"`
	OwnerUserID       uuid.UUID `json:"owner_user_id"`
	BusinessName      string    `json:"business_name"`
	TillNumber        string    `json:"till_number"`
	PaybillNumber     *string   `json:"paybill_number,omitempty"`
	RequireAccountRef bool      `json:"require_account_ref"`
	MDRBps            int       `json:"mdr_bps"`
	EscrowEnabled     bool      `json:"escrow_enabled"`
	Status            string    `json:"status"`
}

type Order struct {
	ID                 uuid.UUID  `json:"id"`
	IdempotencyKey     string     `json:"idempotency_key"`
	MerchantID         uuid.UUID  `json:"merchant_id"`
	CustomerUserID     uuid.UUID  `json:"customer_user_id"`
	RailChannel        string     `json:"rail_channel"`
	AccountReference   string     `json:"account_reference,omitempty"`
	GrossAmountMinor   int64      `json:"gross_amount_minor"`
	FeeAmountMinor     int64      `json:"fee_amount_minor"`
	NetAmountMinor     int64      `json:"net_amount_minor"`
	Currency           string     `json:"currency"`
	EscrowMode         bool       `json:"escrow_mode"`
	Status             string     `json:"status"`
	DisputeReason      *string    `json:"dispute_reason,omitempty"`
	HoldLedgerTxID     *uuid.UUID `json:"hold_ledger_tx_id,omitempty"`
	SettleLedgerTxID   *uuid.UUID `json:"settle_ledger_tx_id,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	ResolvedAt         *time.Time `json:"resolved_at,omitempty"`
}

type RegisterMerchantInput struct {
	OwnerUserID       uuid.UUID
	BusinessName      string
	TillNumber        string
	PaybillNumber     string
	RequireAccountRef bool
	MDRBps            int
	EscrowEnabled     bool
}

type CheckoutInput struct {
	IdempotencyKey   string
	CustomerUserID   uuid.UUID
	Identifier       string // Till number or Paybill number
	RailChannel      string // "TILL" or "PAYBILL"
	AccountReference string
	AmountMinor      int64
	UseEscrow        bool
}

type Service struct {
	pool   *pgxpool.Pool
	engine *ledger.Engine
	guards *guardrails.Guardrails
}

func NewService(pool *pgxpool.Pool, engine *ledger.Engine, guards *guardrails.Guardrails) *Service {
	return &Service{pool: pool, engine: engine, guards: guards}
}

func (s *Service) RegisterMerchant(ctx context.Context, in RegisterMerchantInput) (*Merchant, error) {
	if strings.TrimSpace(in.BusinessName) == "" || strings.TrimSpace(in.TillNumber) == "" {
		return nil, fmt.Errorf("business_name and till_number are required")
	}
	var pb *string
	if strings.TrimSpace(in.PaybillNumber) != "" {
		v := strings.TrimSpace(in.PaybillNumber)
		pb = &v
	}

	var m Merchant
	err := s.pool.QueryRow(ctx, `
		INSERT INTO merchants (owner_user_id, business_name, till_number, paybill_number, require_account_ref, mdr_bps, escrow_enabled)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, owner_user_id, business_name, till_number, paybill_number, require_account_ref, mdr_bps, escrow_enabled, status
	`, in.OwnerUserID, strings.TrimSpace(in.BusinessName), strings.TrimSpace(in.TillNumber), pb, in.RequireAccountRef, in.MDRBps, in.EscrowEnabled).Scan(
		&m.ID, &m.OwnerUserID, &m.BusinessName, &m.TillNumber, &m.PaybillNumber, &m.RequireAccountRef, &m.MDRBps, &m.EscrowEnabled, &m.Status,
	)
	if err != nil {
		return nil, fmt.Errorf("register merchant: %w", err)
	}
	return &m, nil
}

func (s *Service) Checkout(ctx context.Context, in CheckoutInput) (*Order, error) {
	if in.AmountMinor <= 0 {
		return nil, ErrInvalidAmount
	}

	// Idempotent replay check
	if existing, ok, err := s.findOrderByIdempotencyKey(ctx, in.IdempotencyKey); err != nil {
		return nil, err
	} else if ok {
		return existing, nil
	}

	channel := strings.ToUpper(strings.TrimSpace(in.RailChannel))
	if channel == "" {
		channel = "TILL"
	}
	identifier := strings.TrimSpace(in.Identifier)

	var m Merchant
	var lookupQuery string
	if channel == "PAYBILL" {
		lookupQuery = `
			SELECT id, owner_user_id, business_name, till_number, paybill_number, require_account_ref, mdr_bps, escrow_enabled, status
			FROM merchants WHERE paybill_number = $1
		`
	} else {
		channel = "TILL"
		lookupQuery = `
			SELECT id, owner_user_id, business_name, till_number, paybill_number, require_account_ref, mdr_bps, escrow_enabled, status
			FROM merchants WHERE till_number = $1
		`
	}

	err := s.pool.QueryRow(ctx, lookupQuery, identifier).Scan(
		&m.ID, &m.OwnerUserID, &m.BusinessName, &m.TillNumber, &m.PaybillNumber, &m.RequireAccountRef, &m.MDRBps, &m.EscrowEnabled, &m.Status,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrMerchantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup merchant: %w", err)
	}

	if m.Status != "ACTIVE" {
		return nil, ErrMerchantInactive
	}
	if m.OwnerUserID == in.CustomerUserID {
		return nil, ErrSelfCheckout
	}
	if channel == "PAYBILL" && m.RequireAccountRef && strings.TrimSpace(in.AccountReference) == "" {
		return nil, ErrAccountRefRequired
	}
	if in.UseEscrow && !m.EscrowEnabled {
		return nil, ErrEscrowNotSupported
	}

	// Enforce KYC tier & Redis sliding-window velocity caps
	var releaseVelocity func()
	if s.guards != nil {
		var err error
		releaseVelocity, err = s.guards.CheckAndReserveTransfer(ctx, in.CustomerUserID, m.OwnerUserID, in.AmountMinor, in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	feeMinor := (in.AmountMinor * int64(m.MDRBps)) / 10_000
	netMinor := in.AmountMinor - feeMinor

	customerAvail, err := s.lookupUserBucket(ctx, in.CustomerUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	var order Order
	if in.UseEscrow {
		merchantHeld, err := s.lookupUserBucket(ctx, m.OwnerUserID, "HELD", "KES")
		if err != nil {
			if releaseVelocity != nil {
				releaseVelocity()
			}
			return nil, err
		}

		txRec, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
			IdempotencyKey: fmt.Sprintf("escrow-hold-%s", in.IdempotencyKey),
			TxType:         "ESCROW_HOLD",
			Reference:      fmt.Sprintf("%s:%s", channel, identifier),
			Metadata: map[string]any{
				"merchant_id":       m.ID.String(),
				"business_name":     m.BusinessName,
				"account_reference": in.AccountReference,
				"mdr_bps":           m.MDRBps,
			},
			Postings: []ledger.Posting{
				{SubAccountID: customerAvail, Direction: ledger.Debit, AmountMinor: in.AmountMinor, Currency: "KES"},
				{SubAccountID: merchantHeld, Direction: ledger.Credit, AmountMinor: in.AmountMinor, Currency: "KES"},
			},
		})
		if err != nil {
			if releaseVelocity != nil {
				releaseVelocity()
			}
			return nil, err
		}

		err = s.pool.QueryRow(ctx, `
			INSERT INTO merchant_orders (
				idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
				gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status, hold_ledger_tx_id
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'KES', TRUE, 'HELD', $9)
			ON CONFLICT (idempotency_key) DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key
			RETURNING id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
			          gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
			          dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
		`, in.IdempotencyKey, m.ID, in.CustomerUserID, channel, strings.TrimSpace(in.AccountReference),
			in.AmountMinor, feeMinor, netMinor, txRec.ID).Scan(
			&order.ID, &order.IdempotencyKey, &order.MerchantID, &order.CustomerUserID, &order.RailChannel, &order.AccountReference,
			&order.GrossAmountMinor, &order.FeeAmountMinor, &order.NetAmountMinor, &order.Currency, &order.EscrowMode, &order.Status,
			&order.DisputeReason, &order.HoldLedgerTxID, &order.SettleLedgerTxID, &order.CreatedAt, &order.ResolvedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("persist escrow order: %w", err)
		}
		return &order, nil
	}

	// Instant Till/Paybill Settlement with atomic MDR fee split
	merchantAvail, err := s.lookupUserBucket(ctx, m.OwnerUserID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	postings := []ledger.Posting{
		{SubAccountID: customerAvail, Direction: ledger.Debit, AmountMinor: in.AmountMinor, Currency: "KES"},
		{SubAccountID: merchantAvail, Direction: ledger.Credit, AmountMinor: netMinor, Currency: "KES"},
	}
	if feeMinor > 0 {
		revID, err := s.lookupSystemBucket(ctx, "PLATFORM_REVENUE", "KES")
		if err != nil {
			if releaseVelocity != nil {
				releaseVelocity()
			}
			return nil, err
		}
		postings = append(postings, ledger.Posting{
			SubAccountID: revID,
			Direction:    ledger.Credit,
			AmountMinor:  feeMinor,
			Currency:     "KES",
		})
	}

	txRec, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: fmt.Sprintf("merchant-settle-%s", in.IdempotencyKey),
		TxType:         "MERCHANT_CHECKOUT",
		Reference:      fmt.Sprintf("%s:%s", channel, identifier),
		Metadata: map[string]any{
			"merchant_id":       m.ID.String(),
			"business_name":     m.BusinessName,
			"account_reference": in.AccountReference,
			"mdr_bps":           m.MDRBps,
		},
		Postings: postings,
	})
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	err = s.pool.QueryRow(ctx, `
		INSERT INTO merchant_orders (
			idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
			gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status, settle_ledger_tx_id, resolved_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'KES', FALSE, 'SETTLED', $9, NOW())
		ON CONFLICT (idempotency_key) DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key
		RETURNING id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
		          gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
		          dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
	`, in.IdempotencyKey, m.ID, in.CustomerUserID, channel, strings.TrimSpace(in.AccountReference),
		in.AmountMinor, feeMinor, netMinor, txRec.ID).Scan(
		&order.ID, &order.IdempotencyKey, &order.MerchantID, &order.CustomerUserID, &order.RailChannel, &order.AccountReference,
		&order.GrossAmountMinor, &order.FeeAmountMinor, &order.NetAmountMinor, &order.Currency, &order.EscrowMode, &order.Status,
		&order.DisputeReason, &order.HoldLedgerTxID, &order.SettleLedgerTxID, &order.CreatedAt, &order.ResolvedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("persist settled merchant order: %w", err)
	}
	return &order, nil
}

// DisputeOrder marks an active HELD escrow order as DISPUTED, blocking premature release.
func (s *Service) DisputeOrder(ctx context.Context, orderID uuid.UUID, reason string) (*Order, error) {
	var o Order
	err := s.pool.QueryRow(ctx, `
		UPDATE merchant_orders
		SET status = 'DISPUTED',
		    dispute_reason = $2
		WHERE id = $1 AND escrow_mode = TRUE AND status = 'HELD'
		RETURNING id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
		          gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
		          dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
	`, orderID, strings.TrimSpace(reason)).Scan(
		&o.ID, &o.IdempotencyKey, &o.MerchantID, &o.CustomerUserID, &o.RailChannel, &o.AccountReference,
		&o.GrossAmountMinor, &o.FeeAmountMinor, &o.NetAmountMinor, &o.Currency, &o.EscrowMode, &o.Status,
		&o.DisputeReason, &o.HoldLedgerTxID, &o.SettleLedgerTxID, &o.CreatedAt, &o.ResolvedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidOrderTransition
	}
	if err != nil {
		return nil, fmt.Errorf("dispute order: %w", err)
	}
	return &o, nil
}

// ReleaseEscrow unlocks merchant HELD funds into merchant AVAILABLE (net) and PLATFORM_REVENUE (fee).
func (s *Service) ReleaseEscrow(ctx context.Context, orderID uuid.UUID) (*Order, error) {
	o, ownerUserID, err := s.loadOrderWithMerchantOwner(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if !o.EscrowMode || (o.Status != "HELD" && o.Status != "DISPUTED") {
		if o.Status == "RELEASED" {
			return o, nil
		}
		return nil, ErrInvalidOrderTransition
	}

	merchantHeld, err := s.lookupUserBucket(ctx, ownerUserID, "HELD", "KES")
	if err != nil {
		return nil, err
	}
	merchantAvail, err := s.lookupUserBucket(ctx, ownerUserID, "AVAILABLE", "KES")
	if err != nil {
		return nil, err
	}

	postings := []ledger.Posting{
		{SubAccountID: merchantHeld, Direction: ledger.Debit, AmountMinor: o.GrossAmountMinor, Currency: "KES"},
		{SubAccountID: merchantAvail, Direction: ledger.Credit, AmountMinor: o.NetAmountMinor, Currency: "KES"},
	}
	if o.FeeAmountMinor > 0 {
		revID, err := s.lookupSystemBucket(ctx, "PLATFORM_REVENUE", "KES")
		if err != nil {
			return nil, err
		}
		postings = append(postings, ledger.Posting{
			SubAccountID: revID,
			Direction:    ledger.Credit,
			AmountMinor:  o.FeeAmountMinor,
			Currency:     "KES",
		})
	}

	txRec, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: fmt.Sprintf("escrow-release-%s", o.ID.String()),
		TxType:         "ESCROW_RELEASE",
		Reference:      o.ID.String(),
		Metadata: map[string]any{
			"order_id":    o.ID.String(),
			"merchant_id": o.MerchantID.String(),
		},
		Postings: postings,
	})
	if err != nil {
		return nil, err
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE merchant_orders
		SET status = 'RELEASED',
		    settle_ledger_tx_id = $2,
		    resolved_at = NOW()
		WHERE id = $1
		RETURNING id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
		          gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
		          dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
	`, o.ID, txRec.ID).Scan(
		&o.ID, &o.IdempotencyKey, &o.MerchantID, &o.CustomerUserID, &o.RailChannel, &o.AccountReference,
		&o.GrossAmountMinor, &o.FeeAmountMinor, &o.NetAmountMinor, &o.Currency, &o.EscrowMode, &o.Status,
		&o.DisputeReason, &o.HoldLedgerTxID, &o.SettleLedgerTxID, &o.CreatedAt, &o.ResolvedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update released escrow order: %w", err)
	}
	return o, nil
}

// RefundEscrow reverses HELD or DISPUTED escrow funds back to customer AVAILABLE in full.
func (s *Service) RefundEscrow(ctx context.Context, orderID uuid.UUID) (*Order, error) {
	o, ownerUserID, err := s.loadOrderWithMerchantOwner(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if !o.EscrowMode || (o.Status != "HELD" && o.Status != "DISPUTED") {
		if o.Status == "REFUNDED" {
			return o, nil
		}
		return nil, ErrInvalidOrderTransition
	}

	merchantHeld, err := s.lookupUserBucket(ctx, ownerUserID, "HELD", "KES")
	if err != nil {
		return nil, err
	}
	customerAvail, err := s.lookupUserBucket(ctx, o.CustomerUserID, "AVAILABLE", "KES")
	if err != nil {
		return nil, err
	}

	txRec, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: fmt.Sprintf("escrow-refund-%s", o.ID.String()),
		TxType:         "ESCROW_REFUND",
		Reference:      o.ID.String(),
		Metadata: map[string]any{
			"order_id":    o.ID.String(),
			"merchant_id": o.MerchantID.String(),
		},
		Postings: []ledger.Posting{
			{SubAccountID: merchantHeld, Direction: ledger.Debit, AmountMinor: o.GrossAmountMinor, Currency: "KES"},
			{SubAccountID: customerAvail, Direction: ledger.Credit, AmountMinor: o.GrossAmountMinor, Currency: "KES"},
		},
	})
	if err != nil {
		return nil, err
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE merchant_orders
		SET status = 'REFUNDED',
		    settle_ledger_tx_id = $2,
		    resolved_at = NOW()
		WHERE id = $1
		RETURNING id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
		          gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
		          dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
	`, o.ID, txRec.ID).Scan(
		&o.ID, &o.IdempotencyKey, &o.MerchantID, &o.CustomerUserID, &o.RailChannel, &o.AccountReference,
		&o.GrossAmountMinor, &o.FeeAmountMinor, &o.NetAmountMinor, &o.Currency, &o.EscrowMode, &o.Status,
		&o.DisputeReason, &o.HoldLedgerTxID, &o.SettleLedgerTxID, &o.CreatedAt, &o.ResolvedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update refunded escrow order: %w", err)
	}
	return o, nil
}

func (s *Service) findOrderByIdempotencyKey(ctx context.Context, key string) (*Order, bool, error) {
	var o Order
	err := s.pool.QueryRow(ctx, `
		SELECT id, idempotency_key, merchant_id, customer_user_id, rail_channel, account_reference,
		       gross_amount_minor, fee_amount_minor, net_amount_minor, currency, escrow_mode, status,
		       dispute_reason, hold_ledger_tx_id, settle_ledger_tx_id, created_at, resolved_at
		FROM merchant_orders WHERE idempotency_key = $1
	`, key).Scan(
		&o.ID, &o.IdempotencyKey, &o.MerchantID, &o.CustomerUserID, &o.RailChannel, &o.AccountReference,
		&o.GrossAmountMinor, &o.FeeAmountMinor, &o.NetAmountMinor, &o.Currency, &o.EscrowMode, &o.Status,
		&o.DisputeReason, &o.HoldLedgerTxID, &o.SettleLedgerTxID, &o.CreatedAt, &o.ResolvedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &o, true, nil
}

func (s *Service) loadOrderWithMerchantOwner(ctx context.Context, orderID uuid.UUID) (*Order, uuid.UUID, error) {
	var o Order
	var ownerID uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT o.id, o.idempotency_key, o.merchant_id, o.customer_user_id, o.rail_channel, o.account_reference,
		       o.gross_amount_minor, o.fee_amount_minor, o.net_amount_minor, o.currency, o.escrow_mode, o.status,
		       o.dispute_reason, o.hold_ledger_tx_id, o.settle_ledger_tx_id, o.created_at, o.resolved_at,
		       m.owner_user_id
		FROM merchant_orders o
		JOIN merchants m ON m.id = o.merchant_id
		WHERE o.id = $1
	`, orderID).Scan(
		&o.ID, &o.IdempotencyKey, &o.MerchantID, &o.CustomerUserID, &o.RailChannel, &o.AccountReference,
		&o.GrossAmountMinor, &o.FeeAmountMinor, &o.NetAmountMinor, &o.Currency, &o.EscrowMode, &o.Status,
		&o.DisputeReason, &o.HoldLedgerTxID, &o.SettleLedgerTxID, &o.CreatedAt, &o.ResolvedAt,
		&ownerID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, uuid.Nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, uuid.Nil, err
	}
	return &o, ownerID, nil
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
