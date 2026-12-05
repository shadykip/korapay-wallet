package main

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6385"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("failed to connect to postgres: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("postgres ping failed: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer rdb.Close()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("redis ping failed: %v", err)
	}

	engine := ledger.NewEngine(pool)
	guards := guardrails.New(pool, rdb)
	svc := transfer.NewService(pool, engine, guards)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(10 * time.Second))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"service": "korapay-wallet-core",
			"version": "v0.2.0",
		})
	})

	r.Get("/v1/ledger/verify", func(w http.ResponseWriter, r *http.Request) {
		res, err := engine.VerifyHashChain(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		status := http.StatusOK
		if !res.Valid {
			status = http.StatusConflict
		}
		writeJSON(w, status, res)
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
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, wallet)
	})

	r.Patch("/v1/wallets/{userID}/kyc", func(w http.ResponseWriter, r *http.Request) {
		uid, err := uuid.Parse(chi.URLParam(r, "userID"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		var req struct {
			KYCTier *int16 `json:"kyc_tier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.KYCTier == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kyc_tier (0..3) is required"})
			return
		}
		wallet, err := svc.UpdateKYCTier(r.Context(), uid, *req.KYCTier)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, wallet)
	})

	r.Get("/v1/wallets/{userID}", func(w http.ResponseWriter, r *http.Request) {
		uid, err := uuid.Parse(chi.URLParam(r, "userID"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid user_id"})
			return
		}
		wallet, err := svc.GetWalletProfile(r.Context(), uid)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "wallet not found"})
			return
		}
		writeJSON(w, http.StatusOK, wallet)
	})

	r.Post("/v1/transfers/p2p", func(w http.ResponseWriter, r *http.Request) {
		idemKey := r.Header.Get("Idempotency-Key")
		if idemKey == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is required"})
			return
		}
		var req struct {
			FromUserID  string `json:"from_user_id"`
			ToUserID    string `json:"to_user_id"`
			AmountMinor int64  `json:"amount_minor"`
			Note        string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		fromID, err := uuid.Parse(req.FromUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid from_user_id"})
			return
		}
		toID, err := uuid.Parse(req.ToUserID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid to_user_id"})
			return
		}

		receipt, err := svc.TransferP2P(r.Context(), idemKey, fromID, toID, req.AmountMinor, req.Note)
		if err != nil {
			switch {
			case errors.Is(err, ledger.ErrInsufficientFunds):
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, guardrails.ErrKYCSingleTxExceeded),
				errors.Is(err, guardrails.ErrKYCDailyVelocityLimit),
				errors.Is(err, guardrails.ErrKYCDailyTxCountLimit),
				errors.Is(err, guardrails.ErrRecipientBalanceCapHit):
				writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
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

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      r,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("KoraPay wallet-core listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
