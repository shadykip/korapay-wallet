export type NavTab = 'overview' | 'ledger' | 'merchants' | 'reconcile';

export interface LedgerTransaction {
  id: string;
  seq_num: number;
  tx_type: string;
  reference: string;
  prev_hash: string;
  tx_hash: string;
  created_at: string;
}

export interface MerchantRecord {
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
  status: 'DELIVERED' | 'FAILED' | 'SKIPPED';
  attempts: number;
  created_at: string;
}

export interface OutboxStats {
  pending_count: number;
  published_count: number;
  dead_letter_count: number;
  stream_length: number;
}

export interface OpsOverview {
  buckets_minor: Record<string, number>;
  recent_transactions: LedgerTransaction[];
  merchants: MerchantRecord[];
  webhook_deliveries: WebhookDelivery[];
  outbox: OutboxStats | null;
}

export interface ReconcileReport {
  status?: string;
  healthy?: boolean;
  total_debits_minor?: number;
  total_credits_minor?: number;
  checked_transactions?: number;
  checked_accounts?: number;
  discrepancies?: string[];
  [key: string]: unknown;
}
