package reconcile

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shadykip/korapay-wallet/services/wallet-core/internal/ledger"
)

type Report struct {
	ID                   uuid.UUID `json:"id"`
	Status               string    `json:"status"`
	GlobalTrialSumMinor  int64     `json:"global_trial_sum_minor"`
	AccountsChecked      int       `json:"accounts_checked"`
	MismatchedAccounts   int       `json:"mismatched_accounts"`
	TransactionsVerified int       `json:"transactions_verified"`
	HashChainValid       bool      `json:"hash_chain_valid"`
	HeadHash             string    `json:"head_hash"`
	Notes                string    `json:"notes"`
	CreatedAt            time.Time `json:"created_at"`
}

type Auditor struct {
	pool   *pgxpool.Pool
	engine *ledger.Engine
}

func NewAuditor(pool *pgxpool.Pool, engine *ledger.Engine) *Auditor {
	return &Auditor{pool: pool, engine: engine}
}

// RunFullAudit verifies:
// 1) Global zero-sum trial balance across all sub_accounts
// 2) Every sub_account's materialized balance matches SUM(CREDIT) - SUM(DEBIT) in ledger_entries
// 3) Full SHA-256 hash chain integrity across ledger_transactions
func (a *Auditor) RunFullAudit(ctx context.Context) (*Report, error) {
	var globalSum int64
	var accountsChecked int
	if err := a.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(balance_minor), 0), COUNT(*)
		FROM sub_accounts
	`).Scan(&globalSum, &accountsChecked); err != nil {
		return nil, fmt.Errorf("query global trial balance: %w", err)
	}

	var mismatched int
	if err := a.pool.QueryRow(ctx, `
		WITH entry_sums AS (
			SELECT sub_account_id,
			       COALESCE(SUM(CASE WHEN direction = 'CREDIT' THEN amount_minor ELSE -amount_minor END), 0) AS computed_minor
			FROM ledger_entries
			GROUP BY sub_account_id
		)
		SELECT COUNT(*)
		FROM sub_accounts sa
		LEFT JOIN entry_sums es ON es.sub_account_id = sa.id
		WHERE sa.balance_minor <> COALESCE(es.computed_minor, 0)
	`).Scan(&mismatched); err != nil {
		return nil, fmt.Errorf("reconcile sub_account balances against entries: %w", err)
	}

	chainRes, err := a.engine.VerifyHashChain(ctx)
	if err != nil {
		return nil, fmt.Errorf("verify hash chain: %w", err)
	}

	status := "HEALTHY"
	notes := "All sub-account balances match ledger_entries, global trial sum is 0, and SHA-256 hash chain is intact."
	if globalSum != 0 || mismatched > 0 || !chainRes.Valid {
		status = "DISCREPANCY"
		notes = fmt.Sprintf("Discrepancy detected: globalSum=%d mismatchedAccounts=%d chainValid=%v (%s)",
			globalSum, mismatched, chainRes.Valid, chainRes.Reason)
	}

	var rep Report
	err = a.pool.QueryRow(ctx, `
		INSERT INTO reconciliation_runs (
			status, global_trial_sum_minor, accounts_checked, mismatched_accounts,
			transactions_verified, hash_chain_valid, head_hash, notes
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, status, global_trial_sum_minor, accounts_checked, mismatched_accounts,
		          transactions_verified, hash_chain_valid, head_hash, notes, created_at
	`, status, globalSum, accountsChecked, mismatched,
		chainRes.TransactionsCount, chainRes.Valid, chainRes.HeadHash, notes).Scan(
		&rep.ID, &rep.Status, &rep.GlobalTrialSumMinor, &rep.AccountsChecked, &rep.MismatchedAccounts,
		&rep.TransactionsVerified, &rep.HashChainValid, &rep.HeadHash, &rep.Notes, &rep.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("persist reconciliation report: %w", err)
	}
	return &rep, nil
}
