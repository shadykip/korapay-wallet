import React, { useCallback, useEffect, useState } from 'react';
import { ShieldCheck, Scale, Radio, ArrowUpRight, CheckCircle2, XCircle } from 'lucide-react';
import { Sidebar } from './components/Sidebar';
import { Topbar } from './components/Topbar';
import {
  fetchOpsOverview,
  formatKES,
  triggerDemoTraffic,
  runThreeWayReconcile,
  verifyHashChain,
} from './api/client';
import type { NavTab, OpsOverview, ReconcileReport } from './types/korapay';

export function App() {
  const [activeTab, setActiveTab] = useState<NavTab>('overview');
  const [overview, setOverview] = useState<OpsOverview | null>(null);
  const [loading, setLoading] = useState(false);
  const [connected, setConnected] = useState(false);
  const [chainResult, setChainResult] = useState<{ valid: boolean; checked: number; error?: string } | null>(null);
  const [reconcileReport, setReconcileReport] = useState<ReconcileReport | null>(null);
  const [busyAction, setBusyAction] = useState(false);
  const [simulating, setSimulating] = useState(false);

  const loadOverview = useCallback(async () => {
    setLoading(true);
    try {
      const data = await fetchOpsOverview();
      setOverview(data);
      setConnected(true);
    } catch {
      setConnected(false);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadOverview();
    const timer = setInterval(() => void loadOverview(), 10000);
    return () => clearInterval(timer);
  }, [loadOverview]);

  const handleSimulate = async () => {
    setSimulating(true);
    try {
      await triggerDemoTraffic();
      await loadOverview();
    } finally {
      setSimulating(false);
    }
  };

  const handleVerifyChain = async () => {
    setBusyAction(true);
    try {
      const res = await verifyHashChain();
      setChainResult(res);
    } finally {
      setBusyAction(false);
    }
  };

  const handleReconcile = async () => {
    setBusyAction(true);
    try {
      const report = await runThreeWayReconcile();
      setReconcileReport(report);
    } catch (err) {
      setReconcileReport({ healthy: false, error: err instanceof Error ? err.message : 'Failed' });
    } finally {
      setBusyAction(false);
    }
  };

  const buckets = overview?.buckets_minor ?? {};

  return (
    <div className="min-h-screen bg-slate-950 text-slate-100">
      <Sidebar
        activeTab={activeTab}
        onSelectTab={setActiveTab}
        outboxPending={overview?.outbox?.pending_count ?? 0}
      />
      <Topbar
        activeTab={activeTab}
        loading={loading}
        simulating={simulating}
        connected={connected}
        onRefresh={() => void loadOverview()}
        onSimulate={() => void handleSimulate()}
      />

      <main className="pt-24 pr-8 pb-12 pl-72">
        {!connected && (
          <div className="mb-6 rounded-xl border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-xs text-amber-200">
            Start <code className="font-mono text-amber-100">./services/wallet-core/bin/wallet-core</code> on{' '}
            <code className="font-mono text-amber-100">:8080</code> to stream live PostgreSQL ledger and Redis Stream metrics.
          </div>
        )}

        {activeTab === 'overview' && (
          <div className="space-y-6">
            <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-4">
              {[
                { label: 'Available Wallet Liquidity', value: formatKES(buckets.AVAILABLE), accent: 'text-emerald-400' },
                { label: 'Held Escrow & B2C Pending', value: formatKES(buckets.HELD), accent: 'text-amber-400' },
                { label: 'Goal-Locked Savings Pots', value: formatKES(buckets.SAVINGS), accent: 'text-sky-400' },
                { label: 'Platform MDR & Break Revenue', value: formatKES(buckets.PLATFORM_REVENUE), accent: 'text-purple-400' },
              ].map((card) => (
                <div key={card.label} className="rounded-xl border border-slate-800 bg-slate-900/80 p-5">
                  <p className="text-xs font-medium text-slate-400">{card.label}</p>
                  <p className={`mt-2 font-mono text-2xl font-bold ${card.accent}`}>{card.value}</p>
                </div>
              ))}
            </div>

            <div className="rounded-xl border border-slate-800 bg-slate-900/80 p-6">
              <div className="flex items-center justify-between">
                <div className="flex items-center gap-2.5">
                  <Radio className="h-4 w-4 text-emerald-400" />
                  <h2 className="text-sm font-semibold text-white">Transactional Outbox & Redis Streams Relay</h2>
                </div>
                <span className="font-mono text-xs text-slate-400">korapay:ledger:events</span>
              </div>
              <div className="mt-4 grid grid-cols-2 gap-4 sm:grid-cols-4">
                <div className="rounded-lg bg-slate-950 p-4 ring-1 ring-slate-800">
                  <span className="text-xs text-slate-400">Pending Relay</span>
                  <p className="mt-1 font-mono text-xl font-semibold text-amber-300">
                    {overview?.outbox?.pending_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950 p-4 ring-1 ring-slate-800">
                  <span className="text-xs text-slate-400">Published Total</span>
                  <p className="mt-1 font-mono text-xl font-semibold text-emerald-400">
                    {overview?.outbox?.published_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950 p-4 ring-1 ring-slate-800">
                  <span className="text-xs text-slate-400">Dead Letter</span>
                  <p className="mt-1 font-mono text-xl font-semibold text-rose-400">
                    {overview?.outbox?.dead_letter_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950 p-4 ring-1 ring-slate-800">
                  <span className="text-xs text-slate-400">Redis Stream XLEN</span>
                  <p className="mt-1 font-mono text-xl font-semibold text-sky-400">
                    {overview?.outbox?.stream_length ?? 0}
                  </p>
                </div>
              </div>
            </div>
          </div>
        )}

        {activeTab === 'ledger' && (
          <div className="space-y-5">
            <div className="flex flex-wrap items-center justify-between gap-4 rounded-xl border border-slate-800 bg-slate-900/80 p-5">
              <div>
                <h2 className="text-sm font-semibold text-white">SHA-256 Cryptographic Hash Chain Verification</h2>
                <p className="text-xs text-slate-400">
                  Recomputes canonical postings and prev_hash links across every ledger_transactions row.
                </p>
              </div>
              <button
                type="button"
                onClick={() => void handleVerifyChain()}
                disabled={busyAction}
                className="inline-flex items-center gap-2 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-slate-950 transition hover:bg-emerald-400 disabled:opacity-50"
              >
                <ShieldCheck className="h-4 w-4" />
                Verify Full Hash Chain
              </button>
            </div>

            {chainResult && (
              <div
                className={`flex items-center gap-3 rounded-xl border px-4 py-3 text-xs ${
                  chainResult.valid
                    ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-200'
                    : 'border-rose-500/30 bg-rose-500/10 text-rose-200'
                }`}
              >
                {chainResult.valid ? <CheckCircle2 className="h-4 w-4" /> : <XCircle className="h-4 w-4" />}
                {chainResult.valid
                  ? `Verified ${chainResult.checked} sequential ledger transactions with zero hash tampering.`
                  : chainResult.error}
              </div>
            )}

            <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/80">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-slate-800 bg-slate-950/70 text-slate-400">
                  <tr>
                    <th className="px-4 py-3 font-medium">Seq</th>
                    <th className="px-4 py-3 font-medium">Type</th>
                    <th className="px-4 py-3 font-medium">Reference</th>
                    <th className="px-4 py-3 font-medium">Prev Hash</th>
                    <th className="px-4 py-3 font-medium">Tx Hash</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-800/80">
                  {(overview?.recent_transactions ?? []).map((tx) => (
                    <tr key={tx.id} className="hover:bg-slate-800/40">
                      <td className="px-4 py-3 font-mono text-emerald-400">#{tx.seq_num}</td>
                      <td className="px-4 py-3 font-semibold text-slate-100">{tx.tx_type}</td>
                      <td className="px-4 py-3 text-slate-300">{tx.reference || '—'}</td>
                      <td className="px-4 py-3 font-mono text-slate-500">{tx.prev_hash.slice(0, 14)}…</td>
                      <td className="px-4 py-3 font-mono text-slate-300">{tx.tx_hash.slice(0, 18)}…</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        )}

        {activeTab === 'merchants' && (
          <div className="grid grid-cols-1 gap-6 xl:grid-cols-2">
            <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/80">
              <div className="border-b border-slate-800 px-5 py-4">
                <h2 className="text-sm font-semibold text-white">Registered Till & Paybill Merchants</h2>
              </div>
              <table className="w-full text-left text-xs">
                <thead className="border-b border-slate-800 bg-slate-950/70 text-slate-400">
                  <tr>
                    <th className="px-4 py-3 font-medium">Business</th>
                    <th className="px-4 py-3 font-medium">Till</th>
                    <th className="px-4 py-3 font-medium">MDR</th>
                    <th className="px-4 py-3 font-medium">Webhook</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-800/80">
                  {(overview?.merchants ?? []).map((m) => (
                    <tr key={m.id}>
                      <td className="px-4 py-3 font-medium text-white">{m.business_name}</td>
                      <td className="px-4 py-3 font-mono text-emerald-400">{m.till_number}</td>
                      <td className="px-4 py-3 font-mono text-slate-300">{(m.mdr_bps / 100).toFixed(2)}%</td>
                      <td className="px-4 py-3 font-mono text-[11px] text-slate-400">
                        {m.webhook_url || 'Not configured'}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/80">
              <div className="border-b border-slate-800 px-5 py-4">
                <h2 className="text-sm font-semibold text-white">HMAC-SHA256 Webhook Delivery Receipts</h2>
              </div>
              <table className="w-full text-left text-xs">
                <thead className="border-b border-slate-800 bg-slate-950/70 text-slate-400">
                  <tr>
                    <th className="px-4 py-3 font-medium">Event</th>
                    <th className="px-4 py-3 font-medium">Status</th>
                    <th className="px-4 py-3 font-medium">HTTP</th>
                    <th className="px-4 py-3 font-medium">Attempts</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-800/80">
                  {(overview?.webhook_deliveries ?? []).map((d) => (
                    <tr key={d.id}>
                      <td className="px-4 py-3 font-medium text-slate-100">{d.event_type}</td>
                      <td className="px-4 py-3">
                        <span
                          className={`rounded-full px-2 py-0.5 text-[11px] font-semibold ${
                            d.status === 'DELIVERED'
                              ? 'bg-emerald-500/15 text-emerald-300'
                              : d.status === 'FAILED'
                                ? 'bg-rose-500/15 text-rose-300'
                                : 'bg-slate-800 text-slate-300'
                          }`}
                        >
                          {d.status}
                        </span>
                      </td>
                      <td className="px-4 py-3 font-mono text-slate-300">{d.http_status || '—'}</td>
                      <td className="px-4 py-3 font-mono text-slate-300">{d.attempts}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        )}

        {activeTab === 'reconcile' && (
          <div className="space-y-5">
            <div className="flex items-center justify-between rounded-xl border border-slate-800 bg-slate-900/80 p-6">
              <div>
                <h2 className="text-sm font-semibold text-white">Run Three-Way Trial Balance & Ledger Audit</h2>
                <p className="mt-1 text-xs text-slate-400">
                  Validates global DEBIT == CREDIT symmetry, sub-account vs. ledger_entries parity, and SHA-256 chain continuity.
                </p>
              </div>
              <button
                type="button"
                onClick={() => void handleReconcile()}
                disabled={busyAction}
                className="inline-flex items-center gap-2 rounded-lg bg-emerald-500 px-4 py-2.5 text-xs font-semibold text-slate-950 transition hover:bg-emerald-400 disabled:opacity-50"
              >
                <Scale className="h-4 w-4" />
                Execute Reconciliation
                <ArrowUpRight className="h-3.5 w-3.5" />
              </button>
            </div>

            {reconcileReport && (
              <pre className="overflow-x-auto rounded-xl border border-slate-800 bg-slate-900 p-5 font-mono text-xs text-emerald-300">
                {JSON.stringify(reconcileReport, null, 2)}
              </pre>
            )}
          </div>
        )}
      </main>
    </div>
  );
}

export default App;
