export interface LedgerTx {
  id: string;
  seq_num: number;
  tx_type: string;
  reference: string;
  prev_hash: string;
  tx_hash: string;
  created_at: string;
}

export interface MerchantSummary {
  id: string;
  business_name: string;
  till_number: string;
  mdr_bps: number;
  webhook_url: string;
}

export interface WebhookDelivery {
  id: string;
  event_type: string;
  target_url: string;
  http_status: number;
  status: string;
  attempts: number;
  created_at: string;
}

export interface EscrowOrder {
  id: string;
  business_name: string;
  gross_amount_minor: number;
  fee_amount_minor: number;
  net_amount_minor: number;
  status: string;
  created_at: string;
}

export interface SavingsPotItem {
  id: string;
  user_id: string;
  name: string;
  target_minor: number;
  balance_minor: number;
  break_fee_bps: number;
  status: string;
}

export interface OutboxStats {
  pending_count: number;
  published_count: number;
  dead_letter_count: number;
  stream_length: number;
}

export interface OpsOverview {
  buckets_minor: Record<string, number>;
  recent_transactions: LedgerTx[];
  merchants: MerchantSummary[];
  webhook_deliveries: WebhookDelivery[];
  escrow_orders?: EscrowOrder[];
  savings_pots?: SavingsPotItem[];
  outbox: OutboxStats;
}

export interface ReconcileReport {
  id: string;
  status: string;
  hash_chain_valid: boolean;
  total_debits_minor: number;
  total_credits_minor: number;
  sub_account_sum_minor: number;
  discrepancy_count: number;
  notes?: string;
}

export type NavTab = 'overview' | 'ledger' | 'merchants' | 'reconcile';
