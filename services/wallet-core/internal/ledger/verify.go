package ledger

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type ChainVerificationResult struct {
	Valid             bool   `json:"valid"`
	TransactionsCount int    `json:"transactions_count"`
	HeadHash          string `json:"head_hash"`
	BrokenTxID        string `json:"broken_tx_id,omitempty"`
	Reason            string `json:"reason,omitempty"`
}

// VerifyHashChain walks all ledger_transactions in chronological order and verifies
// prev_hash linkage and recomputed SHA-256 entry hashes against stored ledger_entries.
func (e *Engine) VerifyHashChain(ctx context.Context) (*ChainVerificationResult, error) {
	rows, err := e.pool.Query(ctx, `
		SELECT id, idempotency_key, tx_type, reference, prev_hash, tx_hash
		FROM ledger_transactions
		ORDER BY created_at ASC, id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query ledger_transactions: %w", err)
	}
	defer rows.Close()

	type txRow struct {
		id             uuid.UUID
		idempotencyKey string
		txType         string
		reference      string
		prevHash       string
		txHash         string
	}
	var txs []txRow
	for rows.Next() {
		var r txRow
		if err := rows.Scan(&r.id, &r.idempotencyKey, &r.txType, &r.reference, &r.prevHash, &r.txHash); err != nil {
			return nil, fmt.Errorf("scan ledger_transaction: %w", err)
		}
		txs = append(txs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	expectedPrev := GenesisHash
	for _, t := range txs {
		if t.prevHash != expectedPrev {
			return &ChainVerificationResult{
				Valid:             false,
				TransactionsCount: len(txs),
				BrokenTxID:        t.id.String(),
				Reason:            fmt.Sprintf("prev_hash mismatch: got %s, expected %s", t.prevHash, expectedPrev),
			}, nil
		}

		entryRows, err := e.pool.Query(ctx, `
			SELECT sub_account_id, direction, amount_minor, currency
			FROM ledger_entries
			WHERE transaction_id = $1
			ORDER BY direction DESC, sub_account_id ASC, amount_minor ASC
		`, t.id)
		if err != nil {
			return nil, fmt.Errorf("query entries for tx %s: %w", t.id, err)
		}

		var postings []Posting
		for entryRows.Next() {
			var p Posting
			var dir string
			if err := entryRows.Scan(&p.SubAccountID, &dir, &p.AmountMinor, &p.Currency); err != nil {
				entryRows.Close()
				return nil, err
			}
			p.Direction = Direction(dir)
			postings = append(postings, p)
		}
		entryRows.Close()
		if err := entryRows.Err(); err != nil {
			return nil, err
		}

		recomputed, err := computeTxHash(t.prevHash, t.idempotencyKey, t.txType, t.reference, postings)
		if err != nil {
			return nil, err
		}
		if recomputed != t.txHash {
			return &ChainVerificationResult{
				Valid:             false,
				TransactionsCount: len(txs),
				BrokenTxID:        t.id.String(),
				Reason:            "recomputed SHA-256 hash does not match stored tx_hash",
			}, nil
		}

		expectedPrev = t.txHash
	}

	return &ChainVerificationResult{
		Valid:             true,
		TransactionsCount: len(txs),
		HeadHash:          expectedPrev,
	}, nil
}
