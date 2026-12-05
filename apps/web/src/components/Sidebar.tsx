import React from 'react';
import {
  LayoutDashboard,
  ShieldCheck,
  Store,
  Scale,
  Wallet,
} from 'lucide-react';
import type { NavTab } from '../types/korapay';

interface SidebarProps {
  activeTab: NavTab;
  onSelectTab: (tab: NavTab) => void;
  outboxPending: number;
}

const NAV_ITEMS: { id: NavTab; label: string; badge?: string; icon: React.ComponentType<{ className?: string }> }[] = [
  { id: 'overview', label: 'Liquidity & Outbox', icon: LayoutDashboard },
  { id: 'ledger', label: 'Hash-Chained Ledger', icon: ShieldCheck },
  { id: 'merchants', label: 'Merchants & Webhooks', icon: Store },
  { id: 'reconcile', label: '3-Way Reconciliation', icon: Scale },
];

export const Sidebar: React.FC<SidebarProps> = ({ activeTab, onSelectTab, outboxPending }) => {
  return (
    <aside className="fixed inset-y-0 left-0 z-30 flex w-64 flex-col border-r border-slate-800 bg-slate-900">
      <div className="flex h-16 items-center gap-3 border-b border-slate-800 px-6">
        <div className="flex h-9 w-9 items-center justify-center rounded-lg bg-emerald-500/15 text-emerald-400 ring-1 ring-emerald-500/30">
          <Wallet className="h-5 w-5" />
        </div>
        <div>
          <span className="block text-sm font-bold tracking-wide text-white">KORAPAY</span>
          <span className="block text-[11px] font-medium text-emerald-400">Core Engine v1.3.0</span>
        </div>
      </div>

      <nav className="flex-1 space-y-1.5 px-3 py-5">
        {NAV_ITEMS.map((item) => {
          const Icon = item.icon;
          const active = activeTab === item.id;
          return (
            <button
              key={item.id}
              type="button"
              onClick={() => onSelectTab(item.id)}
              className={`flex w-full items-center justify-between rounded-lg px-3.5 py-2.5 text-left text-sm font-medium transition ${
                active
                  ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/30'
                  : 'text-slate-400 hover:bg-slate-800/70 hover:text-slate-100'
              }`}
            >
              <span className="flex items-center gap-3">
                <Icon className="h-4 w-4 shrink-0" />
                {item.label}
              </span>
              {item.id === 'overview' && outboxPending > 0 && (
                <span className="rounded-full bg-amber-500/20 px-2 py-0.5 text-[11px] font-semibold text-amber-300">
                  {outboxPending}
                </span>
              )}
            </button>
          );
        })}
      </nav>

      <div className="border-t border-slate-800 p-4">
        <div className="rounded-lg bg-slate-950/80 p-3 ring-1 ring-slate-800">
          <div className="flex items-center justify-between text-xs">
            <span className="text-slate-400">Ledger Storage</span>
            <span className="font-mono text-emerald-400">PG 17 + Redis 8</span>
          </div>
          <div className="mt-1.5 flex items-center justify-between text-xs">
            <span className="text-slate-400">Stream Key</span>
            <span className="font-mono text-[11px] text-slate-300">korapay:ledger</span>
          </div>
        </div>
      </div>
    </aside>
  );
};
