import type { OpsOverview, ReconcileReport } from '../types/korapay';

const API_BASE = import.meta.env.VITE_WALLET_API_URL || 'http://127.0.0.1:8080';

export async function fetchOpsOverview(): Promise<OpsOverview> {
  const res = await fetch(`${API_BASE}/v1/ops/overview`);
  if (!res.ok) {
    throw new Error(`Ops overview failed (${res.status})`);
  }
  return res.json();
}

export async function triggerDemoTraffic(): Promise<void> {
  const res = await fetch(`${API_BASE}/v1/ops/simulate-demo`, { method: 'POST' });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || `Simulation failed (${res.status})`);
  }
}

export async function resolveEscrowOrder(orderId: string, action: 'release' | 'refund'): Promise<void> {
  const res = await fetch(`${API_BASE}/v1/merchants/orders/${orderId}/${action}`, { method: 'POST' });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || `Escrow ${action} failed (${res.status})`);
  }
}

export async function breakSavingsPot(potId: string, userId: string, amountMinor: number): Promise<void> {
  const res = await fetch(`${API_BASE}/v1/savings/pots/${potId}/withdraw`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      idempotency_key: `ui-break-${potId}-${Date.now()}`,
      user_id: userId,
      amount_minor: amountMinor,
      force_break: true,
    }),
  });
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || `Savings withdrawal failed (${res.status})`);
  }
}

export async function verifyHashChain(): Promise<{ valid: boolean; checked: number; error?: string }> {
  const res = await fetch(`${API_BASE}/v1/ledger/verify`);
  const data = await res.json();
  if (!res.ok) {
    return { valid: false, checked: data.checked ?? 0, error: data.error || 'Hash chain mismatch' };
  }
  return { valid: true, checked: data.checked ?? 0 };
}

export async function runThreeWayReconcile(): Promise<ReconcileReport> {
  const res = await fetch(`${API_BASE}/v1/admin/reconcile`, { method: 'POST' });
  const data = await res.json();
  if (!res.ok) {
    throw new Error(data.error || `Reconciliation failed (${res.status})`);
  }
  return data;
}

export function formatKES(minor: number | undefined): string {
  const val = (minor ?? 0) / 100;
  return new Intl.NumberFormat('en-KE', {
    style: 'currency',
    currency: 'KES',
    minimumFractionDigits: 2,
  }).format(val);
}
