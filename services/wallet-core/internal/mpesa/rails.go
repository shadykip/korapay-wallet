package mpesa

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	ErrInvalidWebhookSignature = errors.New("invalid mpesa webhook signature")
	ErrRailRequestNotFound     = errors.New("mpesa rail request not found")
	ErrInvalidPhoneE164        = errors.New("phone_e164 must be a valid Kenyan E.164 number (+254...)")
	ErrInvalidAmount           = errors.New("amount must be positive")
)

type RailType string

const (
	RailSTKDeposit    RailType = "STK_DEPOSIT"
	RailB2CWithdrawal RailType = "B2C_WITHDRAWAL"
)

type RailStatus string

const (
	StatusPending   RailStatus = "PENDING"
	StatusSucceeded RailStatus = "SUCCEEDED"
	StatusFailed    RailStatus = "FAILED"
)

type GatewayResponse struct {
	MerchantRequestID string
	CheckoutRequestID string
	CustomerMessage   string
}

type DarajaGateway interface {
	InitiateSTKPush(ctx context.Context, phoneE164 string, amountMinor int64, accountRef string) (GatewayResponse, error)
	InitiateB2CPayout(ctx context.Context, phoneE164 string, amountMinor int64, remarks string) (GatewayResponse, error)
}

// SimulatedDarajaGateway provides deterministic sandbox responses for local dev and integration tests.
type SimulatedDarajaGateway struct{}

func (SimulatedDarajaGateway) InitiateSTKPush(_ context.Context, _ string, _ int64, _ string) (GatewayResponse, error) {
	id := uuid.NewString()
	return GatewayResponse{
		MerchantRequestID: "mr-" + id[:12],
		CheckoutRequestID: "ws_CO_" + strings.ReplaceAll(id, "-", ""),
		CustomerMessage:   "Success. Request accepted for processing",
	}, nil
}

func (SimulatedDarajaGateway) InitiateB2CPayout(_ context.Context, _ string, _ int64, _ string) (GatewayResponse, error) {
	id := uuid.NewString()
	return GatewayResponse{
		MerchantRequestID: "ag-" + id[:12],
		CheckoutRequestID: "AG_" + strings.ReplaceAll(id, "-", ""),
		CustomerMessage:   "Accept the service request successfully.",
	}, nil
}

type RailRecord struct {
	ID                   uuid.UUID  `json:"id"`
	IdempotencyKey       string     `json:"idempotency_key"`
	RailType             RailType   `json:"rail_type"`
	UserID               uuid.UUID  `json:"user_id"`
	PhoneE164            string     `json:"phone_e164"`
	AmountMinor          int64      `json:"amount_minor"`
	Currency             string     `json:"currency"`
	MerchantRequestID    string     `json:"merchant_request_id"`
	CheckoutRequestID    string     `json:"checkout_request_id"`
	Status               RailStatus `json:"status"`
	MpesaReceiptNumber   *string    `json:"mpesa_receipt_number,omitempty"`
	ResultCode           *int       `json:"result_code,omitempty"`
	ResultDesc           *string    `json:"result_desc,omitempty"`
	HoldLedgerTxID       *uuid.UUID `json:"hold_ledger_tx_id,omitempty"`
	SettlementLedgerTxID *uuid.UUID `json:"settlement_ledger_tx_id,omitempty"`
	Replayed             bool       `json:"replayed"`
}

type CallbackPayload struct {
	CheckoutRequestID  string `json:"checkout_request_id"`
	ResultCode         int    `json:"result_code"`
	ResultDesc         string `json:"result_desc"`
	MpesaReceiptNumber string `json:"mpesa_receipt_number"`
}

type Service struct {
	pool          *pgxpool.Pool
	engine        *ledger.Engine
	guards        *guardrails.Guardrails
	gateway       DarajaGateway
	webhookSecret []byte
}

func NewService(pool *pgxpool.Pool, engine *ledger.Engine, guards *guardrails.Guardrails, gateway DarajaGateway, webhookSecret string) *Service {
	if gateway == nil {
		gateway = SimulatedDarajaGateway{}
	}
	return &Service{
		pool:          pool,
		engine:        engine,
		guards:        guards,
		gateway:       gateway,
		webhookSecret: []byte(webhookSecret),
	}
}

func (s *Service) ComputeSignature(rawBody []byte) string {
	mac := hmac.New(sha256.New, s.webhookSecret)
	mac.Write(rawBody)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) VerifySignature(rawBody []byte, providedHex string) bool {
	if len(s.webhookSecret) == 0 {
		return false
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(providedHex))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.webhookSecret)
	mac.Write(rawBody)
	return hmac.Equal(decoded, mac.Sum(nil))
}

func validateKenyanPhone(phone string) error {
	if !strings.HasPrefix(phone, "+254") || len(phone) != 13 {
		return ErrInvalidPhoneE164
	}
	return nil
}

func (s *Service) InitiateSTKPush(ctx context.Context, idempotencyKey string, userID uuid.UUID, phoneE164 string, amountMinor int64) (*RailRecord, error) {
	if amountMinor <= 0 {
		return nil, ErrInvalidAmount
	}
	if err := validateKenyanPhone(phoneE164); err != nil {
		return nil, err
	}

	if existing, ok, err := s.findByIdempotencyKey(ctx, idempotencyKey); err != nil {
		return nil, err
	} else if ok {
		existing.Replayed = true
		return existing, nil
	}

	if s.guards != nil {
		policy, availBal, err := s.guards.GetUserPolicy(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("load user kyc policy: %w", err)
		}
		if availBal+amountMinor > policy.MaxWalletBalanceMinor {
			return nil, fmt.Errorf("%w: %d + %d > %d (%s)", guardrails.ErrRecipientBalanceCapHit, availBal, amountMinor, policy.MaxWalletBalanceMinor, policy.TierName)
		}
	}

	gwResp, err := s.gateway.InitiateSTKPush(ctx, phoneE164, amountMinor, "KORAPAY-"+userID.String()[:8])
	if err != nil {
		return nil, fmt.Errorf("daraja stk push: %w", err)
	}

	var rec RailRecord
	err = s.pool.QueryRow(ctx, `
		INSERT INTO mpesa_rail_requests (
			idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
			merchant_request_id, checkout_request_id, status
		)
		VALUES ($1, 'STK_DEPOSIT', $2, $3, $4, 'KES', $5, $6, 'PENDING')
		ON CONFLICT (idempotency_key) DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key
		RETURNING id, idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
		          merchant_request_id, checkout_request_id, status, mpesa_receipt_number,
		          result_code, result_desc, hold_ledger_tx_id, settlement_ledger_tx_id
	`, idempotencyKey, userID, phoneE164, amountMinor, gwResp.MerchantRequestID, gwResp.CheckoutRequestID).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.RailType, &rec.UserID, &rec.PhoneE164,
		&rec.AmountMinor, &rec.Currency, &rec.MerchantRequestID, &rec.CheckoutRequestID,
		&rec.Status, &rec.MpesaReceiptNumber, &rec.ResultCode, &rec.ResultDesc,
		&rec.HoldLedgerTxID, &rec.SettlementLedgerTxID,
	)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Service) InitiateB2CWithdrawal(ctx context.Context, idempotencyKey string, userID uuid.UUID, phoneE164 string, amountMinor int64) (*RailRecord, error) {
	if amountMinor <= 0 {
		return nil, ErrInvalidAmount
	}
	if err := validateKenyanPhone(phoneE164); err != nil {
		return nil, err
	}

	if existing, ok, err := s.findByIdempotencyKey(ctx, idempotencyKey); err != nil {
		return nil, err
	} else if ok {
		existing.Replayed = true
		return existing, nil
	}

	// Enforce KYC single-tx limit & atomic 24h Redis outbound velocity slot (recipient == userID since max balance cap is not hit on withdrawal).
	var releaseVelocity func()
	if s.guards != nil {
		var err error
		releaseVelocity, err = s.guards.CheckAndReserveTransfer(ctx, userID, userID, amountMinor, "b2c:"+idempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	availID, err := s.lookupUserBucket(ctx, userID, "AVAILABLE", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}
	heldID, err := s.lookupUserBucket(ctx, userID, "HELD", "KES")
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	// Phase 1 Hold: Move funds from AVAILABLE -> HELD immediately so funds cannot be double-spent while Daraja settles.
	holdTx, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
		IdempotencyKey: "mpesa-b2c-hold-" + idempotencyKey,
		TxType:         "B2C_HOLD",
		Reference:      "B2C_HOLD:" + phoneE164,
		Metadata: map[string]any{
			"user_id":         userID.String(),
			"phone_e164":      phoneE164,
			"idempotency_key": idempotencyKey,
		},
		Postings: []ledger.Posting{
			{SubAccountID: availID, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
			{SubAccountID: heldID, Direction: ledger.Credit, AmountMinor: amountMinor, Currency: "KES"},
		},
	})
	if err != nil {
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, err
	}

	gwResp, err := s.gateway.InitiateB2CPayout(ctx, phoneE164, amountMinor, "KoraPay Cashout")
	if err != nil {
		// Compensate hold if Daraja submission rejects immediately
		_, _ = s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
			IdempotencyKey: "mpesa-b2c-hold-revert-" + idempotencyKey,
			TxType:         "B2C_HOLD_REVERSAL",
			Reference:      "B2C_SUBMIT_FAIL:" + phoneE164,
			Metadata:       map[string]any{"reason": err.Error()},
			Postings: []ledger.Posting{
				{SubAccountID: heldID, Direction: ledger.Debit, AmountMinor: amountMinor, Currency: "KES"},
				{SubAccountID: availID, Direction: ledger.Credit, AmountMinor: amountMinor, Currency: "KES"},
			},
		})
		if releaseVelocity != nil {
			releaseVelocity()
		}
		return nil, fmt.Errorf("daraja b2c payout: %w", err)
	}

	var rec RailRecord
	err = s.pool.QueryRow(ctx, `
		INSERT INTO mpesa_rail_requests (
			idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
			merchant_request_id, checkout_request_id, status, hold_ledger_tx_id
		)
		VALUES ($1, 'B2C_WITHDRAWAL', $2, $3, $4, 'KES', $5, $6, 'PENDING', $7)
		ON CONFLICT (idempotency_key) DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key
		RETURNING id, idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
		          merchant_request_id, checkout_request_id, status, mpesa_receipt_number,
		          result_code, result_desc, hold_ledger_tx_id, settlement_ledger_tx_id
	`, idempotencyKey, userID, phoneE164, amountMinor, gwResp.MerchantRequestID, gwResp.CheckoutRequestID, holdTx.ID).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.RailType, &rec.UserID, &rec.PhoneE164,
		&rec.AmountMinor, &rec.Currency, &rec.MerchantRequestID, &rec.CheckoutRequestID,
		&rec.Status, &rec.MpesaReceiptNumber, &rec.ResultCode, &rec.ResultDesc,
		&rec.HoldLedgerTxID, &rec.SettlementLedgerTxID,
	)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Service) HandleCallback(ctx context.Context, rawBody []byte, signatureHex string) (*RailRecord, error) {
	if !s.VerifySignature(rawBody, signatureHex) {
		return nil, ErrInvalidWebhookSignature
	}

	var cb CallbackPayload
	if err := json.Unmarshal(rawBody, &cb); err != nil {
		return nil, fmt.Errorf("invalid callback json: %w", err)
	}
	if cb.CheckoutRequestID == "" {
		return nil, fmt.Errorf("checkout_request_id is required")
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rec RailRecord
	err = tx.QueryRow(ctx, `
		SELECT id, idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
		       merchant_request_id, checkout_request_id, status, mpesa_receipt_number,
		       result_code, result_desc, hold_ledger_tx_id, settlement_ledger_tx_id
		FROM mpesa_rail_requests
		WHERE checkout_request_id = $1
		FOR UPDATE
	`, cb.CheckoutRequestID).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.RailType, &rec.UserID, &rec.PhoneE164,
		&rec.AmountMinor, &rec.Currency, &rec.MerchantRequestID, &rec.CheckoutRequestID,
		&rec.Status, &rec.MpesaReceiptNumber, &rec.ResultCode, &rec.ResultDesc,
		&rec.HoldLedgerTxID, &rec.SettlementLedgerTxID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRailRequestNotFound
	}
	if err != nil {
		return nil, err
	}

	// Idempotency guard: if already settled (SUCCEEDED or FAILED), return immediately without re-posting.
	if rec.Status != StatusPending {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		rec.Replayed = true
		return &rec, nil
	}

	newStatus := StatusFailed
	if cb.ResultCode == 0 {
		newStatus = StatusSucceeded
	}

	var settlementTxID *uuid.UUID

	switch rec.RailType {
	case RailSTKDeposit:
		if newStatus == StatusSucceeded {
			availID, err := s.lookupUserBucket(ctx, rec.UserID, "AVAILABLE", rec.Currency)
			if err != nil {
				return nil, err
			}
			clearingID, err := s.lookupSystemBucket(ctx, "MPESA_CLEARING", rec.Currency)
			if err != nil {
				return nil, err
			}
			ltx, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
				IdempotencyKey: "mpesa-stk-settle-" + rec.CheckoutRequestID,
				TxType:         "TOPUP_MPESA",
				Reference:      cb.MpesaReceiptNumber,
				Metadata: map[string]any{
					"checkout_request_id":  rec.CheckoutRequestID,
					"mpesa_receipt_number": cb.MpesaReceiptNumber,
					"phone_e164":           rec.PhoneE164,
				},
				Postings: []ledger.Posting{
					{SubAccountID: clearingID, Direction: ledger.Debit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
					{SubAccountID: availID, Direction: ledger.Credit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
				},
			})
			if err != nil {
				return nil, err
			}
			settlementTxID = &ltx.ID
		}

	case RailB2CWithdrawal:
		heldID, err := s.lookupUserBucket(ctx, rec.UserID, "HELD", rec.Currency)
		if err != nil {
			return nil, err
		}
		if newStatus == StatusSucceeded {
			clearingID, err := s.lookupSystemBucket(ctx, "MPESA_CLEARING", rec.Currency)
			if err != nil {
				return nil, err
			}
			ltx, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
				IdempotencyKey: "mpesa-b2c-settle-" + rec.CheckoutRequestID,
				TxType:         "WITHDRAWAL_MPESA",
				Reference:      cb.MpesaReceiptNumber,
				Metadata: map[string]any{
					"checkout_request_id":  rec.CheckoutRequestID,
					"mpesa_receipt_number": cb.MpesaReceiptNumber,
					"phone_e164":           rec.PhoneE164,
				},
				Postings: []ledger.Posting{
					{SubAccountID: heldID, Direction: ledger.Debit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
					{SubAccountID: clearingID, Direction: ledger.Credit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
				},
			})
			if err != nil {
				return nil, err
			}
			settlementTxID = &ltx.ID
		} else {
			// Failed or timed out B2C payout: release HELD funds back to AVAILABLE.
			availID, err := s.lookupUserBucket(ctx, rec.UserID, "AVAILABLE", rec.Currency)
			if err != nil {
				return nil, err
			}
			ltx, err := s.engine.PostTransaction(ctx, ledger.PostTransactionInput{
				IdempotencyKey: "mpesa-b2c-release-" + rec.CheckoutRequestID,
				TxType:         "B2C_HOLD_REVERSAL",
				Reference:      "B2C_FAILED:" + rec.CheckoutRequestID,
				Metadata: map[string]any{
					"checkout_request_id": rec.CheckoutRequestID,
					"result_code":         cb.ResultCode,
					"result_desc":         cb.ResultDesc,
				},
				Postings: []ledger.Posting{
					{SubAccountID: heldID, Direction: ledger.Debit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
					{SubAccountID: availID, Direction: ledger.Credit, AmountMinor: rec.AmountMinor, Currency: rec.Currency},
				},
			})
			if err != nil {
				return nil, err
			}
			settlementTxID = &ltx.ID
		}
	}

	now := time.Now().UTC()
	var receiptPtr *string
	if cb.MpesaReceiptNumber != "" {
		receiptPtr = &cb.MpesaReceiptNumber
	}

	err = tx.QueryRow(ctx, `
		UPDATE mpesa_rail_requests
		SET status = $2,
		    mpesa_receipt_number = $3,
		    result_code = $4,
		    result_desc = $5,
		    settlement_ledger_tx_id = $6,
		    raw_callback = $7::jsonb,
		    settled_at = $8
		WHERE id = $1
		RETURNING id, idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
		          merchant_request_id, checkout_request_id, status, mpesa_receipt_number,
		          result_code, result_desc, hold_ledger_tx_id, settlement_ledger_tx_id
	`, rec.ID, string(newStatus), receiptPtr, cb.ResultCode, cb.ResultDesc, settlementTxID, string(rawBody), now).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.RailType, &rec.UserID, &rec.PhoneE164,
		&rec.AmountMinor, &rec.Currency, &rec.MerchantRequestID, &rec.CheckoutRequestID,
		&rec.Status, &rec.MpesaReceiptNumber, &rec.ResultCode, &rec.ResultDesc,
		&rec.HoldLedgerTxID, &rec.SettlementLedgerTxID,
	)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Service) findByIdempotencyKey(ctx context.Context, key string) (*RailRecord, bool, error) {
	var rec RailRecord
	err := s.pool.QueryRow(ctx, `
		SELECT id, idempotency_key, rail_type, user_id, phone_e164, amount_minor, currency,
		       merchant_request_id, checkout_request_id, status, mpesa_receipt_number,
		       result_code, result_desc, hold_ledger_tx_id, settlement_ledger_tx_id
		FROM mpesa_rail_requests
		WHERE idempotency_key = $1
	`, key).Scan(
		&rec.ID, &rec.IdempotencyKey, &rec.RailType, &rec.UserID, &rec.PhoneE164,
		&rec.AmountMinor, &rec.Currency, &rec.MerchantRequestID, &rec.CheckoutRequestID,
		&rec.Status, &rec.MpesaReceiptNumber, &rec.ResultCode, &rec.ResultDesc,
		&rec.HoldLedgerTxID, &rec.SettlementLedgerTxID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &rec, true, nil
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
