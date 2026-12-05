import React, { useCallback, useEffect, useState } from 'react';
import { ShieldCheck, ShieldAlert, Scale, Send, LockOpen, RotateCcw } from 'lucide-react';
import { Sidebar } from './components/Sidebar';
import { Topbar } from './components/Topbar';
import {
  breakSavingsPot,
  fetchOpsOverview,
  formatKES,
  resolveEscrowOrder,
  runThreeWayReconcile,
  triggerDemoTraffic,
  verifyHashChain,
} from './api/client';
import type { NavTab, OpsOverview, ReconcileReport } from './types/korapay';

export function App() {
  const [activeTab, setActiveTab] = useState<NavTab>('overview');
  const [overview, setOverview] = useState<OpsOverview | null>(null);
  const [loading, setLoading] = useState(false);
  const [connected, setConnected] = useState(false);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const [chainAudit, setChainAudit] = useState<{ valid: boolean; checked: number; error?: string } | null>(null);
  const [reconcileReport, setReconcileReport] = useState<ReconcileReport | null>(null);
  const [busyAction, setBusyAction] = useState(false);
  const [simulating, setSimulating] = useState(false);

  const loadOverview = useCallback(async () => {
    setLoading(true);
    try {
      const data = await fetchOpsOverview();
      setOverview(data);
      setConnected(true);
      setErrorMsg(null);
    } catch (err) {
      setConnected(false);
      setErrorMsg(err instanceof Error ? err.message : 'Unable to reach wallet-core');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadOverview();
    const timer = window.setInterval(() => void loadOverview(), 15000);
    return () => window.clearInterval(timer);
  }, [loadOverview]);

  const handleSimulate = async () => {
    setSimulating(true);
    setErrorMsg(null);
    try {
      await triggerDemoTraffic();
      await loadOverview();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Simulation failed');
    } finally {
      setSimulating(false);
    }
  };

  const handleEscrowAction = async (orderId: string, action: 'release' | 'refund') => {
    setBusyAction(true);
    setErrorMsg(null);
    try {
      await resolveEscrowOrder(orderId, action);
      await loadOverview();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : `Escrow ${action} failed`);
    } finally {
      setBusyAction(false);
    }
  };

  const handleBreakPot = async (potId: string, userId: string, balanceMinor: number) => {
    setBusyAction(true);
    setErrorMsg(null);
    try {
      await breakSavingsPot(potId, userId, balanceMinor);
      await loadOverview();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Savings withdrawal failed');
    } finally {
      setBusyAction(false);
    }
  };

  const handleVerifyChain = async () => {
    setBusyAction(true);
    try {
      const res = await verifyHashChain();
      setChainAudit(res);
    } finally {
      setBusyAction(false);
    }
  };

  const handleReconcile = async () => {
    setBusyAction(true);
    try {
      const rep = await runThreeWayReconcile();
      setReconcileReport(rep);
      await loadOverview();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Reconciliation error');
    } finally {
      setBusyAction(false);
    }
  };

  const buckets = overview?.buckets_minor ?? {};
  const escrowOrders = overview?.escrow_orders ?? [];
  const savingsPots = overview?.savings_pots ?? [];

  return (
    <div className="min-h-screen bg-slate-950 text-slate-100">
      <Sidebar activeTab={activeTab} onSelectTab={setActiveTab} outboxPending={overview?.outbox?.pending_count ?? 0} />
      <Topbar
        activeTab={activeTab}
        loading={loading}
        simulating={simulating}
        connected={connected}
        onRefresh={() => void loadOverview()}
        onSimulate={() => void handleSimulate()}
      />

      <main className="pt-22 pr-8 pb-12 pl-72">
        {errorMsg && (
          <div className="mb-6 rounded-xl border border-rose-500/30 bg-rose-500/10 px-4 py-3 text-xs text-rose-200">
            {errorMsg}
          </div>
        )}

        {activeTab === 'overview' && (
          <div className="space-y-6">
            <section className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
              <div className="rounded-xl border border-slate-800 bg-slate-900/70 p-5">
                <p className="text-xs font-medium text-slate-400">Available Wallet Liquidity</p>
                <p className="mt-2 font-mono text-2xl font-bold text-emerald-400">
                  {formatKES(buckets.AVAILABLE)}
                </p>
              </div>
              <div className="rounded-xl border border-slate-800 bg-slate-900/70 p-5">
                <p className="text-xs font-medium text-slate-400">Held Escrow & B2C Pending</p>
                <p className="mt-2 font-mono text-2xl font-bold text-amber-400">
                  {formatKES(buckets.HELD)}
                </p>
              </div>
              <div className="rounded-xl border border-slate-800 bg-slate-900/70 p-5">
                <p className="text-xs font-medium text-slate-400">Goal-Locked Savings Pots</p>
                <p className="mt-2 font-mono text-2xl font-bold text-sky-400">
                  {formatKES(buckets.SAVINGS)}
                </p>
              </div>
              <div className="rounded-xl border border-slate-800 bg-slate-900/70 p-5">
                <p className="text-xs font-medium text-slate-400">Platform MDR & Break Revenue</p>
                <p className="mt-2 font-mono text-2xl font-bold text-purple-400">
                  {formatKES(buckets.PLATFORM_REVENUE)}
                </p>
              </div>
            </section>

            <section className="rounded-xl border border-slate-800 bg-slate-900/70 p-6">
              <div className="flex items-center justify-between">
                <div className="flex items-center gap-2">
                  <Send className="h-4 w-4 text-emerald-400" />
                  <h2 className="text-sm font-semibold text-white">Transactional Outbox & Redis Streams Relay</h2>
                </div>
                <span className="font-mono text-xs text-slate-400">korapay:ledger:events</span>
              </div>

              <div className="mt-4 grid grid-cols-2 gap-4 sm:grid-cols-4">
                <div className="rounded-lg bg-slate-950/80 p-4 ring-1 ring-slate-800">
                  <p className="text-xs text-slate-400">Pending Relay</p>
                  <p className="mt-1 font-mono text-xl font-bold text-amber-300">
                    {overview?.outbox?.pending_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950/80 p-4 ring-1 ring-slate-800">
                  <p className="text-xs text-slate-400">Published Total</p>
                  <p className="mt-1 font-mono text-xl font-bold text-emerald-400">
                    {overview?.outbox?.published_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950/80 p-4 ring-1 ring-slate-800">
                  <p className="text-xs text-slate-400">Dead Letter</p>
                  <p className="mt-1 font-mono text-xl font-bold text-rose-400">
                    {overview?.outbox?.dead_letter_count ?? 0}
                  </p>
                </div>
                <div className="rounded-lg bg-slate-950/80 p-4 ring-1 ring-slate-800">
                  <p className="text-xs text-slate-400">Redis Stream XLEN</p>
                  <p className="mt-1 font-mono text-xl font-bold text-sky-400">
                    {overview?.outbox?.stream_length ?? 0}
                  </p>
                </div>
              </div>
            </section>

            <section className="rounded-xl border border-slate-800 bg-slate-900/70 p-6">
              <h2 className="text-sm font-semibold text-white">Goal-Locked Savings Vaults (Early-Break Controls)</h2>
              <div className="mt-4 overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-slate-800 text-slate-400">
                    <tr>
                      <th className="py-2.5 pr-4">Vault Name</th>
                      <th className="py-2.5 pr-4">Locked Balance</th>
                      <th className="py-2.5 pr-4">Target</th>
                      <th className="py-2.5 pr-4">Break Fee</th>
                      <th className="py-2.5 pr-4">Status</th>
                      <th className="py-2.5 text-right">Action</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-800/70">
                    {savingsPots.map((pot) => (
                      <tr key={pot.id}>
                        <td className="py-2.5 pr-4 font-medium text-white">{pot.name}</td>
                        <td className="py-2.5 pr-4 font-mono text-sky-300">{formatKES(pot.balance_minor)}</td>
                        <td className="py-2.5 pr-4 font-mono text-slate-400">{formatKES(pot.target_minor)}</td>
                        <td className="py-2.5 pr-4 font-mono text-amber-300">{(pot.break_fee_bps / 100).toFixed(2)}%</td>
                        <td className="py-2.5 pr-4 font-mono text-emerald-400">{pot.status}</td>
                        <td className="py-2.5 text-right">
                          {pot.balance_minor > 0 ? (
                            <button
                              type="button"
                              disabled={busyAction}
                              onClick={() => void handleBreakPot(pot.id, pot.user_id, pot.balance_minor)}
                              className="inline-flex items-center gap-1 rounded bg-amber-500/15 px-2.5 py-1 font-medium text-amber-300 ring-1 ring-amber-500/30 hover:bg-amber-500/25 disabled:opacity-50"
                            >
                              <LockOpen className="h-3 w-3" />
                              Break Vault
                            </button>
                          ) : (
                            <span className="text-slate-500">Settled</span>
                          )}
                        </td>
                      </tr>
                    ))}
                    {savingsPots.length === 0 && (
                      <tr>
                        <td colSpan={6} className="py-6 text-center text-slate-500">
                          No active savings pots yet. Click Simulate Traffic to create one.
                        </td>
                      </tr>
                    )}
                  </tbody>
                </table>
              </div>
            </section>
          </div>
        )}

        {activeTab === 'ledger' && (
          <div className="space-y-6">
            <div className="flex items-center justify-between rounded-xl border border-slate-800 bg-slate-900/70 p-5">
              <div>
                <h2 className="text-sm font-semibold text-white">Cryptographic Chain Integrity Audit</h2>
                <p className="text-xs text-slate-400">
                  Recomputes SHA-256 hashes across every ledger transaction in seq_num order
                </p>
              </div>
              <button
                type="button"
                onClick={() => void handleVerifyChain()}
                disabled={busyAction}
                className="inline-flex items-center gap-2 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-slate-950 hover:bg-emerald-400 disabled:opacity-50"
              >
                <ShieldCheck className="h-4 w-4" />
                Verify Hash Chain
              </button>
            </div>

            {chainAudit && (
              <div
                className={`flex items-center gap-3 rounded-xl border p-4 text-xs ${
                  chainAudit.valid
                    ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-200'
                    : 'border-rose-500/30 bg-rose-500/10 text-rose-200'
                }`}
              >
                {chainAudit.valid ? <ShieldCheck className="h-5 w-5" /> : <ShieldAlert className="h-5 w-5" />}
                <span>
                  {chainAudit.valid
                    ? `Verified ${chainAudit.checked} sequential transactions — zero hash tampering detected.`
                    : `Tampering detected: ${chainAudit.error}`}
                </span>
              </div>
            )}

            <div className="overflow-hidden rounded-xl border border-slate-800 bg-slate-900/70">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-slate-800 bg-slate-950/60 text-slate-400">
                  <tr>
                    <th className="px-4 py-3 font-medium">Seq #</th>
                    <th className="px-4 py-3 font-medium">Type</th>
                    <th className="px-4 py-3 font-medium">Reference</th>
                    <th className="px-4 py-3 font-medium">Prev Hash</th>
                    <th className="px-4 py-3 font-medium">Tx Hash (SHA-256)</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-800/80 font-mono">
                  {(overview?.recent_transactions ?? []).map((tx) => (
                    <tr key={tx.id} className="hover:bg-slate-800/40">
                      <td className="px-4 py-3 text-emerald-400">#{tx.seq_num}</td>
                      <td className="px-4 py-3 text-slate-200">{tx.tx_type}</td>
                      <td className="px-4 py-3 text-slate-400">{tx.reference}</td>
                      <td className="px-4 py-3 text-slate-500">{tx.prev_hash.slice(0, 14)}...</td>
                      <td className="px-4 py-3 text-sky-300">{tx.tx_hash.slice(0, 18)}...</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        )}

        {activeTab === 'merchants' && (
          <div className="space-y-6">
            <section className="rounded-xl border border-slate-800 bg-slate-900/70 p-6">
              <h2 className="text-sm font-semibold text-white">Three-Way Escrow Orders (Hold / Release / Refund)</h2>
              <div className="mt-4 overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-slate-800 text-slate-400">
                    <tr>
                      <th className="py-2.5 pr-4">Merchant</th>
                      <th className="py-2.5 pr-4">Gross</th>
                      <th className="py-2.5 pr-4">MDR Fee</th>
                      <th className="py-2.5 pr-4">Net Merchant</th>
                      <th className="py-2.5 pr-4">Status</th>
                      <th className="py-2.5 text-right">Settlement Controls</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-800/70">
                    {escrowOrders.map((ord) => (
                      <tr key={ord.id}>
                        <td className="py-2.5 pr-4 font-medium text-white">{ord.business_name}</td>
                        <td className="py-2.5 pr-4 font-mono text-slate-200">{formatKES(ord.gross_amount_minor)}</td>
                        <td className="py-2.5 pr-4 font-mono text-purple-300">{formatKES(ord.fee_amount_minor)}</td>
                        <td className="py-2.5 pr-4 font-mono text-emerald-300">{formatKES(ord.net_amount_minor)}</td>
                        <td className="py-2.5 pr-4 font-mono">
                          <span
                            className={
                              ord.status === 'HELD' || ord.status === 'DISPUTED'
                                ? 'text-amber-400'
                                : 'text-emerald-400'
                            }
                          >
                            {ord.status}
                          </span>
                        </td>
                        <td className="py-2.5 text-right">
                          {ord.status === 'HELD' || ord.status === 'DISPUTED' ? (
                            <div className="inline-flex items-center gap-2">
                              <button
                                type="button"
                                disabled={busyAction}
                                onClick={() => void handleEscrowAction(ord.id, 'release')}
                                className="rounded bg-emerald-500/15 px-2.5 py-1 font-medium text-emerald-300 ring-1 ring-emerald-500/30 hover:bg-emerald-500/25 disabled:opacity-50"
                              >
                                Release
                              </button>
                              <button
                                type="button"
                                disabled={busyAction}
                                onClick={() => void handleEscrowAction(ord.id, 'refund')}
                                className="inline-flex items-center gap-1 rounded bg-rose-500/15 px-2.5 py-1 font-medium text-rose-300 ring-1 ring-rose-500/30 hover:bg-rose-500/25 disabled:opacity-50"
                              >
                                <RotateCcw className="h-3 w-3" />
                                Refund
                              </button>
                            </div>
                          ) : (
                            <span className="text-slate-500">Finalized</span>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>

            <section className="rounded-xl border border-slate-800 bg-slate-900/70 p-6">
              <h2 className="text-sm font-semibold text-white">Registered Merchants & MDR Splits</h2>
              <div className="mt-4 overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-slate-800 text-slate-400">
                    <tr>
                      <th className="py-2.5 pr-4">Business</th>
                      <th className="py-2.5 pr-4">Till #</th>
                      <th className="py-2.5 pr-4">MDR</th>
                      <th className="py-2.5">Webhook Endpoint</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-800/70">
                    {(overview?.merchants ?? []).map((m) => (
                      <tr key={m.id}>
                        <td className="py-2.5 pr-4 font-medium text-white">{m.business_name}</td>
                        <td className="py-2.5 pr-4 font-mono text-emerald-400">{m.till_number}</td>
                        <td className="py-2.5 pr-4 font-mono text-amber-300">{(m.mdr_bps / 100).toFixed(2)}%</td>
                        <td className="py-2.5 font-mono text-slate-400">{m.webhook_url || '—'}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>

            <section className="rounded-xl border border-slate-800 bg-slate-900/70 p-6">
              <h2 className="text-sm font-semibold text-white">HMAC-SHA256 Webhook Delivery Receipts</h2>
              <div className="mt-4 overflow-x-auto">
                <table className="w-full text-left text-xs">
                  <thead className="border-b border-slate-800 text-slate-400">
                    <tr>
                      <th className="py-2.5 pr-4">Event</th>
                      <th className="py-2.5 pr-4">Target</th>
                      <th className="py-2.5 pr-4">HTTP</th>
                      <th className="py-2.5 pr-4">Attempts</th>
                      <th className="py-2.5">Status</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-slate-800/70 font-mono">
                    {(overview?.webhook_deliveries ?? []).map((d) => (
                      <tr key={d.id}>
                        <td className="py-2.5 pr-4 text-sky-300">{d.event_type}</td>
                        <td className="py-2.5 pr-4 text-slate-400">{d.target_url}</td>
                        <td className="py-2.5 pr-4 text-slate-200">{d.http_status || '—'}</td>
                        <td className="py-2.5 pr-4 text-slate-300">{d.attempts}</td>
                        <td className="py-2.5">
                          <span className={d.status === 'DELIVERED' ? 'text-emerald-400' : 'text-amber-300'}>
                            {d.status}
                          </span>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
          </div>
        )}

        {activeTab === 'reconcile' && (
          <div className="space-y-6">
            <div className="flex items-center justify-between rounded-xl border border-slate-800 bg-slate-900/70 p-5">
              <div>
                <h2 className="text-sm font-semibold text-white">Three-Way Ledger & Trial Balance Audit</h2>
                <p className="text-xs text-slate-400">
                  Verifies SUM(DEBIT) == SUM(CREDIT), sub-account drift == 0, and SHA-256 chain integrity
                </p>
              </div>
              <button
                type="button"
                onClick={() => void handleReconcile()}
                disabled={busyAction}
                className="inline-flex items-center gap-2 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-slate-950 hover:bg-emerald-400 disabled:opacity-50"
              >
                <Scale className="h-4 w-4" />
                Run Reconciliation
              </button>
            </div>

            {reconcileReport && (
              <div className="grid grid-cols-1 gap-4 rounded-xl border border-slate-800 bg-slate-900/70 p-6 sm:grid-cols-4">
                <div>
                  <p className="text-xs text-slate-400">Audit Status</p>
                  <p className="mt-1 font-mono text-lg font-bold text-emerald-400">{reconcileReport.status}</p>
                </div>
                <div>
                  <p className="text-xs text-slate-400">Total Debits</p>
                  <p className="mt-1 font-mono text-lg font-bold text-white">
                    {formatKES(reconcileReport.total_debits_minor)}
                  </p>
                </div>
                <div>
                  <p className="text-xs text-slate-400">Total Credits</p>
                  <p className="mt-1 font-mono text-lg font-bold text-white">
                    {formatKES(reconcileReport.total_credits_minor)}
                  </p>
                </div>
                <div>
                  <p className="text-xs text-slate-400">Sub-Account Net Sum</p>
                  <p className="mt-1 font-mono text-lg font-bold text-sky-400">
                    {formatKES(reconcileReport.sub_account_sum_minor)}
                  </p>
                </div>
              </div>
            )}
          </div>
        )}
      </main>
    </div>
  );
}

export default App;
