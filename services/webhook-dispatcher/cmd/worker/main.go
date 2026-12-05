package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/shadykip/korapay-wallet/services/webhook-dispatcher/internal/dispatcher"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dbURL := envOrDefault("DATABASE_URL", "postgres://korapay:korapay_secret@127.0.0.1:5433/korapay_wallet?sslmode=disable")
	redisAddr := envOrDefault("REDIS_ADDR", "127.0.0.1:6385")
	port := envOrDefault("WEBHOOK_WORKER_PORT", "8081")

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	defer func() { _ = rdb.Close() }()

	worker := dispatcher.NewWorker(pool, rdb, dispatcher.DefaultStreamKey, dispatcher.DefaultConsumerGroup, "worker-primary")
	go worker.Run(ctx)

	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "service": "webhook-dispatcher"})
	})

	r.Get("/v1/webhooks/deliveries", func(w http.ResponseWriter, r *http.Request) {
		items, err := worker.ListRecentDeliveries(r.Context(), 30)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(items)
	})

	srv := &http.Server{Addr: ":" + port, Handler: r}
	go func() {
		log.Printf("webhook-dispatcher v1.2.0 listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func envOrDefault(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}
