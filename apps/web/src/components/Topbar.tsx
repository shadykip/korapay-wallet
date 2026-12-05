import React from 'react';
import { RefreshCw, CheckCircle2, AlertTriangle, Play } from 'lucide-react';
import type { NavTab } from '../types/korapay';

interface TopbarProps {
  activeTab: NavTab;
  loading: boolean;
  simulating: boolean;
  connected: boolean;
  onRefresh: () => void;
  onSimulate: () => void;
}

const TITLES: Record<NavTab, { title: string; subtitle: string }> = {
  overview: {
    title: 'Liquidity Buckets & Event Outbox',
    subtitle: 'Real-time minor-unit sub-account totals and Redis Streams relay telemetry',
  },
  ledger: {
    title: 'Tamper-Evident SHA-256 Ledger',
    subtitle: 'Monotonic seq_num ordering with cryptographic prev_hash -> tx_hash links',
  },
  merchants: {
    title: 'Merchant Till/Paybill & Webhook Receipts',
    subtitle: 'MDR settlement splits and HMAC-SHA256 signed event delivery logs',
  },
  reconcile: {
    title: 'Three-Way Ledger & Trial Balance Audit',
    subtitle: 'Automated double-entry debit/credit parity, sub-account drift, and hash verification',
  },
};

export const Topbar: React.FC<TopbarProps> = ({
  activeTab,
  loading,
  simulating,
  connected,
  onRefresh,
  onSimulate,
}) => {
  const meta = TITLES[activeTab];
  return (
    <header className="fixed top-0 right-0 left-64 z-20 flex h-16 items-center justify-between border-b border-slate-800 bg-slate-900/90 px-8 backdrop-blur">
      <div>
        <h1 className="text-base font-semibold text-white">{meta.title}</h1>
        <p className="text-xs text-slate-400">{meta.subtitle}</p>
      </div>

      <div className="flex items-center gap-3">
        <span
          className={`inline-flex items-center gap-1.5 rounded-full px-3 py-1 text-xs font-medium ring-1 ${
            connected
              ? 'bg-emerald-500/10 text-emerald-300 ring-emerald-500/30'
              : 'bg-rose-500/10 text-rose-300 ring-rose-500/30'
          }`}
        >
          {connected ? <CheckCircle2 className="h-3.5 w-3.5" /> : <AlertTriangle className="h-3.5 w-3.5" />}
          {connected ? 'wallet-core :8080' : 'API Offline'}
        </span>

        <button
          type="button"
          onClick={onSimulate}
          disabled={simulating || !connected}
          className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-1.5 text-xs font-semibold text-slate-950 transition hover:bg-emerald-400 disabled:opacity-50"
        >
          <Play className="h-3.5 w-3.5" />
          {simulating ? 'Simulating...' : 'Simulate Traffic'}
        </button>

        <button
          type="button"
          onClick={onRefresh}
          disabled={loading}
          className="inline-flex items-center gap-2 rounded-lg bg-slate-800 px-3.5 py-1.5 text-xs font-medium text-slate-100 ring-1 ring-slate-700 transition hover:bg-slate-700 disabled:opacity-50"
        >
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
          Sync
        </button>
      </div>
    </header>
  );
};
