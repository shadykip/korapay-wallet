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
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/transfer"
)

func main() {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable"
	}
	port := os.Getenv("WALLET_CORE_PORT")
	if port == "" {
		port = "8081"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("pgxpool init failed: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("postgres ping failed: %v", err)
	}

	engine := ledger.NewEngine(pool)
	svc := transfer.NewService(pool, engine)

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(10 * time.Second))

	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "wallet-core"})
	})

	r.Post("/v1/wallets", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			PhoneE164         string `json:"phone_e164"`
			FullName          string `json:"full_name"`
			InitialTopupMinor int64  `json:"initial_topup_minor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PhoneE164 == "" || req.FullName == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone_e164 and full_name are required"})
			return
		}
		profile, err := svc.CreateUserWithBuckets(r.Context(), req.PhoneE164, req.FullName, req.InitialTopupMinor)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, profile)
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

	r.Get("/v1/wallets/{userID}", func(w http.ResponseWriter, r *http.Request) {
		uid, err := uuid.Parse(chi.URLParam(r, "userID"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid userID"})
			return
		}
		profile, err := svc.GetWalletProfile(r.Context(), uid)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "wallet not found"})
			return
		}
		writeJSON(w, http.StatusOK, profile)
	})

	r.Post("/v1/transfers/p2p", func(w http.ResponseWriter, r *http.Request) {
		idemKey := r.Header.Get("Idempotency-Key")
		if idemKey == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is required"})
			return
		}
		var req struct {
			SenderUserID   string `json:"sender_user_id"`
			ReceiverUserID string `json:"receiver_user_id"`
			AmountMinor    int64  `json:"amount_minor"`
			Note           string `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json payload"})
			return
		}
		senderID, err1 := uuid.Parse(req.SenderUserID)
		receiverID, err2 := uuid.Parse(req.ReceiverUserID)
		if err1 != nil || err2 != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sender_user_id or receiver_user_id"})
			return
		}

		txRec, err := svc.TransferP2P(r.Context(), idemKey, senderID, receiverID, req.AmountMinor, req.Note)
		if err != nil {
			switch {
			case errors.Is(err, ledger.ErrInsufficientFunds):
				writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			case errors.Is(err, transfer.ErrSelfTransfer), errors.Is(err, transfer.ErrInvalidAmount):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			case errors.Is(err, ledger.ErrAccountNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			}
			return
		}
		status := http.StatusCreated
		if txRec.Replayed {
			status = http.StatusOK
		}
		writeJSON(w, status, txRec)
	})

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("wallet-core listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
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
