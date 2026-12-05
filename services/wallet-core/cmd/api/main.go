package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/guardrails"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/merchant"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/reconcile"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/savings"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/reconcile"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/savings"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/reconcile"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/savings"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/mpesa"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dbURL := envOrDefault("DATABASE_URL", "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable")
	redisAddr := envOrDefault("REDIS_ADDR", "127.0.0.1:6385")
	webhookSecret := envOrDefault("MPESA_WEBHOOK_SECRET", "korapay-daraja-dev-hmac-secret")
	port := envOrDefault("PORT", "8080")

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer func() { _ = rdb.Close() }()

	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("connect redis: %v", err)
	}

	engine := ledger.NewEngine(pool)
	guards := guardrails.New(pool, rdb)
	svc := transfer.NewService(pool, engine, guards)
	merchantSvc := merchant.NewService(pool, engine, guards)
	savingsSvc := savings.NewService(pool, engine)
	auditor := reconcile.NewAuditor(pool, engine)
	savingsSvc := savings.NewService(pool, engine)
	auditor := reconcile.NewAuditor(pool, engine)
	savingsSvc := savings.NewService(pool, engine)
	auditor := reconcile.NewAuditor(pool, engine)
	mpesaSvc := mpesa.NewService(pool, engine, guards, mpesa.SimulatedDarajaGateway{}, webhookSecret)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(15 * time.Second))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unhealthy", "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "wallet-core", "version": "v0.3.0"})
	})

	r.Post("/v1/wallets", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			PhoneE164           string `json:"phone_e164"`
			PhoneNumber         string `json:"phone_number"`
			FullName            string `json:"full_name"`
			InitialDepositMinor int64  `json:"initial_deposit_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		phone := req.PhoneE164
		if phone == "" {
			phone = req.PhoneNumber
		}
		wallet, err := svc.CreateUserWithBuckets(r.Context(), phone, req.FullName, req.InitialDepositMinor)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, wallet)
	})

	r.Get("/v1/wallets/{userID}", func(w http.ResponseWriter, r *http.Request) {
		userID, err := uuid.Parse(chi.URLParam(r, "userID"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		wallet, err := svc.GetWalletProfile(r.Context(), userID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, wallet)
	})

	r.Patch("/v1/wallets/{userID}/kyc", func(w http.ResponseWriter, r *http.Request) {
		userID, err := uuid.Parse(chi.URLParam(r, "userID"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		var req struct {
			KYCTier *int16 `json:"kyc_tier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.KYCTier == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kyc_tier (1..4) is required"})
			return
		}
		wallet, err := svc.UpdateKYCTier(r.Context(), userID, *req.KYCTier)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, wallet)
	})

	r.Post("/v1/transfers/p2p", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			SenderUserID   string `json:"sender_user_id"`
			ReceiverUserID string `json:"receiver_user_id"`
			AmountMinor    int64  `json:"amount_minor"`
			Note           string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		senderID, err := uuid.Parse(req.SenderUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sender_user_id"})
			return
		}
		receiverID, err := uuid.Parse(req.ReceiverUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid receiver_user_id"})
			return
		}

		receipt, err := svc.TransferP2P(r.Context(), req.IdempotencyKey, senderID, receiverID, req.AmountMinor, req.Note)
		if err != nil {
			switch {
			case errors.Is(err, ledger.ErrInsufficientFunds),
				errors.Is(err, guardrails.ErrKYCSingleTxExceeded),
				errors.Is(err, guardrails.ErrKYCDailyVelocityLimit),
				errors.Is(err, guardrails.ErrKYCDailyTxCountLimit),
				errors.Is(err, guardrails.ErrRecipientBalanceCapHit):
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return
		}
		status := http.StatusCreated
		if receipt.Replayed {
			status = http.StatusOK
		}
		writeJSON(w, status, receipt)
	})

	r.Post("/v1/rails/mpesa/stk-push", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			PhoneE164      string `json:"phone_e164"`
			AmountMinor    int64  `json:"amount_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		userID, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		rec, err := mpesaSvc.InitiateSTKPush(r.Context(), req.IdempotencyKey, userID, req.PhoneE164, req.AmountMinor)
		if err != nil {
			if errors.Is(err, guardrails.ErrRecipientBalanceCapHit) {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		status := http.StatusAccepted
		if rec.Replayed {
			status = http.StatusOK
		}
		writeJSON(w, status, rec)
	})

	r.Post("/v1/rails/mpesa/b2c-withdraw", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			PhoneE164      string `json:"phone_e164"`
			AmountMinor    int64  `json:"amount_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		userID, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		rec, err := mpesaSvc.InitiateB2CWithdrawal(r.Context(), req.IdempotencyKey, userID, req.PhoneE164, req.AmountMinor)
		if err != nil {
			switch {
			case errors.Is(err, ledger.ErrInsufficientFunds),
				errors.Is(err, guardrails.ErrKYCSingleTxExceeded),
				errors.Is(err, guardrails.ErrKYCDailyVelocityLimit),
				errors.Is(err, guardrails.ErrKYCDailyTxCountLimit):
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return
		}
		status := http.StatusAccepted
		if rec.Replayed {
			status = http.StatusOK
		}
		writeJSON(w, status, rec)
	})

	r.Post("/v1/webhooks/mpesa/callback", func(w http.ResponseWriter, r *http.Request) {
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
			return
		}
		sig := r.Header.Get("X-KoraPay-Webhook-Signature")
		rec, err := mpesaSvc.HandleCallback(r.Context(), rawBody, sig)
		if err != nil {
			switch {
			case errors.Is(err, mpesa.ErrInvalidWebhookSignature):
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			case errors.Is(err, mpesa.ErrRailRequestNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return
		}
		writeJSON(w, http.StatusOK, rec)
	})


	// Merchant Till/Paybill Registration, Checkout & Dispute Escrow
	r.Post("/v1/merchants", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			OwnerUserID       string `json:"owner_user_id"`
			BusinessName      string `json:"business_name"`
			TillNumber        string `json:"till_number"`
			PaybillNumber     string `json:"paybill_number"`
			RequireAccountRef bool   `json:"require_account_ref"`
			MDRBps            int    `json:"mdr_bps"`
			EscrowEnabled     bool   `json:"escrow_enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		ownerID, err := uuid.Parse(req.OwnerUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid owner_user_id"})
			return
		}
		m, err := merchantSvc.RegisterMerchant(r.Context(), merchant.RegisterMerchantInput{
			OwnerUserID:       ownerID,
			BusinessName:      req.BusinessName,
			TillNumber:        req.TillNumber,
			PaybillNumber:     req.PaybillNumber,
			RequireAccountRef: req.RequireAccountRef,
			MDRBps:            req.MDRBps,
			EscrowEnabled:     req.EscrowEnabled,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, m)
	})

	r.Post("/v1/merchants/checkout", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IdempotencyKey   string `json:"idempotency_key"`
			CustomerUserID   string `json:"customer_user_id"`
			Identifier       string `json:"identifier"`
			RailChannel      string `json:"rail_channel"`
			AccountReference string `json:"account_reference"`
			AmountMinor      int64  `json:"amount_minor"`
			UseEscrow        bool   `json:"use_escrow"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		custID, err := uuid.Parse(req.CustomerUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid customer_user_id"})
			return
		}
		order, err := merchantSvc.Checkout(r.Context(), merchant.CheckoutInput{
			IdempotencyKey:   req.IdempotencyKey,
			CustomerUserID:   custID,
			Identifier:       req.Identifier,
			RailChannel:      req.RailChannel,
			AccountReference: req.AccountReference,
			AmountMinor:      req.AmountMinor,
			UseEscrow:        req.UseEscrow,
		})
		if err != nil {
			switch {
			case errors.Is(err, merchant.ErrMerchantNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrInsufficientFunds),
				errors.Is(err, guardrails.ErrKYCSingleTxExceeded),
				errors.Is(err, guardrails.ErrKYCDailyVelocityLimit),
				errors.Is(err, guardrails.ErrKYCDailyTxCountLimit),
				errors.Is(err, guardrails.ErrRecipientBalanceCapHit):
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			return
		}
		writeJSON(w, http.StatusCreated, order)
	})

	r.Post("/v1/merchants/orders/{id}/dispute", func(w http.ResponseWriter, r *http.Request) {
		orderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid order id"})
			return
		}
		var req struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		order, err := merchantSvc.DisputeOrder(r.Context(), orderID, req.Reason)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, order)
	})

	r.Post("/v1/merchants/orders/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		orderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid order id"})
			return
		}
		order, err := merchantSvc.ReleaseEscrow(r.Context(), orderID)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, order)
	})

	r.Post("/v1/merchants/orders/{id}/refund", func(w http.ResponseWriter, r *http.Request) {
		orderID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid order id"})
			return
		}
		order, err := merchantSvc.RefundEscrow(r.Context(), orderID)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, order)
	})


	// Savings Pots & Goal Locks
	r.Post("/v1/savings/pots", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UserID      string  `json:"user_id"`
			Name        string  `json:"name"`
			TargetMinor int64   `json:"target_minor"`
			LockUntil   *string `json:"lock_until"`
			BreakFeeBps int     `json:"break_fee_bps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		var lockTime *time.Time
		if req.LockUntil != nil && *req.LockUntil != "" {
			parsed, err := time.Parse(time.RFC3339, *req.LockUntil)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "lock_until must be RFC3339"})
				return
			}
			lockTime = &parsed
		}
		pot, err := savingsSvc.CreatePot(r.Context(), savings.CreatePotInput{
			UserID:      uid,
			Name:        req.Name,
			TargetMinor: req.TargetMinor,
			LockUntil:   lockTime,
			BreakFeeBps: req.BreakFeeBps,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, pot)
	})

	r.Post("/v1/savings/pots/{id}/deposit", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, err := savingsSvc.DepositToPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, pot)
	})

	r.Post("/v1/savings/pots/{id}/withdraw", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
			ForceBreak     bool   `json:"force_break"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, penalty, err := savingsSvc.WithdrawFromPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor, req.ForceBreak)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pot": pot, "penalty_minor": penalty})
	})

	// Three-Way Ledger Reconciliation & Prometheus Metrics
	r.Post("/v1/admin/reconcile", func(w http.ResponseWriter, r *http.Request) {
		rep, err := auditor.RunFullAudit(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		code := http.StatusOK
		if rep.Status != "HEALTHY" {
			code = http.StatusConflict
		}
		writeJSON(w, code, rep)
	})

	r.Get("/metrics", func(w http.ResponseWriter, r *http.Request) {
		var txTotal, usersTotal, revenueMinor int64
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM ledger_transactions`).Scan(&txTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM users`).Scan(&usersTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COALESCE(balance_minor, 0) FROM sub_accounts WHERE owner_type = SYSTEM AND bucket = PLATFORM_REVENUE`).Scan(&revenueMinor)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintf(w, "# HELP korapay_ledger_transactions_total Total immutable hash-chained ledger transactions
# TYPE korapay_ledger_transactions_total counter
korapay_ledger_transactions_total %d
# HELP korapay_users_total Total registered wallet users
# TYPE korapay_users_total gauge
korapay_users_total %d
# HELP korapay_platform_revenue_minor Cumulative platform revenue in KES minor units
# TYPE korapay_platform_revenue_minor counter
korapay_platform_revenue_minor %d
", txTotal, usersTotal, revenueMinor)
	})


	// Savings Pots & Goal Locks
	r.Post("/v1/savings/pots", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UserID      string  `json:"user_id"`
			Name        string  `json:"name"`
			TargetMinor int64   `json:"target_minor"`
			LockUntil   *string `json:"lock_until"`
			BreakFeeBps int     `json:"break_fee_bps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		var lockTime *time.Time
		if req.LockUntil != nil && *req.LockUntil != "" {
			parsed, err := time.Parse(time.RFC3339, *req.LockUntil)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "lock_until must be RFC3339"})
				return
			}
			lockTime = &parsed
		}
		pot, err := savingsSvc.CreatePot(r.Context(), savings.CreatePotInput{
			UserID:      uid,
			Name:        req.Name,
			TargetMinor: req.TargetMinor,
			LockUntil:   lockTime,
			BreakFeeBps: req.BreakFeeBps,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, pot)
	})

	r.Post("/v1/savings/pots/{id}/deposit", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, err := savingsSvc.DepositToPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, pot)
	})

	r.Post("/v1/savings/pots/{id}/withdraw", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
			ForceBreak     bool   `json:"force_break"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, penalty, err := savingsSvc.WithdrawFromPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor, req.ForceBreak)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pot": pot, "penalty_minor": penalty})
	})

	// Three-Way Ledger Reconciliation & Prometheus Metrics
	r.Post("/v1/admin/reconcile", func(w http.ResponseWriter, r *http.Request) {
		rep, err := auditor.RunFullAudit(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		code := http.StatusOK
		if rep.Status != "HEALTHY" {
			code = http.StatusConflict
		}
		writeJSON(w, code, rep)
	})

	r.Get("/metrics", func(w http.ResponseWriter, r *http.Request) {
		var txTotal, usersTotal, revenueMinor int64
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM ledger_transactions`).Scan(&txTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM users`).Scan(&usersTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COALESCE(balance_minor, 0) FROM sub_accounts WHERE owner_type = SYSTEM AND bucket = PLATFORM_REVENUE`).Scan(&revenueMinor)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintf(w, "# HELP korapay_ledger_transactions_total Total immutable hash-chained ledger transactions
# TYPE korapay_ledger_transactions_total counter
korapay_ledger_transactions_total %d
# HELP korapay_users_total Total registered wallet users
# TYPE korapay_users_total gauge
korapay_users_total %d
# HELP korapay_platform_revenue_minor Cumulative platform revenue in KES minor units
# TYPE korapay_platform_revenue_minor counter
korapay_platform_revenue_minor %d
", txTotal, usersTotal, revenueMinor)
	})


	// Savings Pots & Goal Locks
	r.Post("/v1/savings/pots", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UserID      string  `json:"user_id"`
			Name        string  `json:"name"`
			TargetMinor int64   `json:"target_minor"`
			LockUntil   *string `json:"lock_until"`
			BreakFeeBps int     `json:"break_fee_bps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		var lockTime *time.Time
		if req.LockUntil != nil && *req.LockUntil != "" {
			parsed, err := time.Parse(time.RFC3339, *req.LockUntil)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "lock_until must be RFC3339"})
				return
			}
			lockTime = &parsed
		}
		pot, err := savingsSvc.CreatePot(r.Context(), savings.CreatePotInput{
			UserID:      uid,
			Name:        req.Name,
			TargetMinor: req.TargetMinor,
			LockUntil:   lockTime,
			BreakFeeBps: req.BreakFeeBps,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, pot)
	})

	r.Post("/v1/savings/pots/{id}/deposit", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, err := savingsSvc.DepositToPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, pot)
	})

	r.Post("/v1/savings/pots/{id}/withdraw", func(w http.ResponseWriter, r *http.Request) {
		potID, err := uuid.Parse(chi.URLParam(r, "id"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pot id"})
			return
		}
		var req struct {
			IdempotencyKey string `json:"idempotency_key"`
			UserID         string `json:"user_id"`
			AmountMinor    int64  `json:"amount_minor"`
			ForceBreak     bool   `json:"force_break"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
			return
		}
		uid, err := uuid.Parse(req.UserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		pot, penalty, err := savingsSvc.WithdrawFromPot(r.Context(), req.IdempotencyKey, uid, potID, req.AmountMinor, req.ForceBreak)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"pot": pot, "penalty_minor": penalty})
	})

	// Three-Way Ledger Reconciliation & Prometheus Metrics
	r.Post("/v1/admin/reconcile", func(w http.ResponseWriter, r *http.Request) {
		rep, err := auditor.RunFullAudit(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		code := http.StatusOK
		if rep.Status != "HEALTHY" {
			code = http.StatusConflict
		}
		writeJSON(w, code, rep)
	})

	r.Get("/metrics", func(w http.ResponseWriter, r *http.Request) {
		var txTotal, usersTotal, revenueMinor int64
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM ledger_transactions`).Scan(&txTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM users`).Scan(&usersTotal)
		_ = pool.QueryRow(r.Context(), `SELECT COALESCE(balance_minor, 0) FROM sub_accounts WHERE owner_type = SYSTEM AND bucket = PLATFORM_REVENUE`).Scan(&revenueMinor)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprintf(w, "# HELP korapay_ledger_transactions_total Total immutable hash-chained ledger transactions
# TYPE korapay_ledger_transactions_total counter
korapay_ledger_transactions_total %d
# HELP korapay_users_total Total registered wallet users
# TYPE korapay_users_total gauge
korapay_users_total %d
# HELP korapay_platform_revenue_minor Cumulative platform revenue in KES minor units
# TYPE korapay_platform_revenue_minor counter
korapay_platform_revenue_minor %d
", txTotal, usersTotal, revenueMinor)
	})

	r.Get("/v1/ledger/verify", func(w http.ResponseWriter, r *http.Request) {
		res, err := engine.VerifyHashChain(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"valid": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("wallet-core v0.3.0 listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
