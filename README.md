# KoraPay Digital Wallet Core (`v1.0.0`)

High-concurrency consumer and merchant digital wallet engine built in Go (`pgx/v5`, `chi/v5`, `go-redis/v9`), PostgreSQL 17, and Redis 8.

## Core Architecture

- **Double-Entry Multi-Bucket Ledger (`internal/ledger`):** Every financial state transition executes inside serializable/locked transactions across isolated sub-account buckets (`AVAILABLE`, `HELD`, `SAVINGS`, `MPESA_CLEARING`, `PLATFORM_REVENUE`) with lexicographical lock ordering to eliminate deadlocks.
- **Tamper-Evident SHA-256 Hash Chain:** Each `ledger_transactions` row links cryptographically to `prev_hash` ordered by monotonic `seq_num`, verifiable end-to-end via `GET /v1/ledger/verify`.
- **Tiered KYC & Atomic Redis Lua Velocity Guardrails (`internal/guardrails`):** Enforces single-transaction caps, sliding-window 24h volume caps, daily transaction counts, and max wallet balance caps across KYC Tiers `1..4`.
- **M-Pesa Daraja Rails (`internal/mpesa`):** Asynchronous STK Push deposits and two-phase B2C withdrawals (`AVAILABLE -> HELD` encumbrance, settled or reversed on HMAC-SHA256 verified callbacks).
- **Merchant Till/Paybill Checkout & Dispute Escrow (`internal/merchant`):** Instant Till/Paybill payments with basis-point MDR fee splits to `PLATFORM_REVENUE`, plus escrowed orders supporting `HELD -> DISPUTED -> RELEASED | REFUNDED`.
- **Goal-Locked Savings Pots & Three-Way Reconciliation (`internal/savings`, `internal/reconcile`):** Time-locked savings pots with early-break fee routing and full trial-balance + ledger-entry + hash-chain auditing (`POST /v1/admin/reconcile`, `GET /metrics`).

## Running & Testing

    docker compose up -d
    cd services/wallet-core
    go test -p 1 -count=1 -v -race ./...
    go run ./cmd/api
