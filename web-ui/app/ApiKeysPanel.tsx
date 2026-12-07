'use client';

import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  AlertTriangle,
  Check,
  Copy,
  KeyRound,
  Loader2,
  Plus,
  ShieldOff,
  ToggleLeft,
  ToggleRight,
  Trash2,
} from 'lucide-react';

type VirtualKey = {
  id: string;
  name: string;
  key: string;
  is_active: boolean;
  allowed_models?: string[];
  max_rpm?: number;
  total_tokens_used?: number;
  created_at: string;
  expires_at?: string | null;
  description?: string;
  last_used_at?: string | null;
};

type Props = {
  /** CSRF-aware fetch wrapper from the dashboard. */
  apiFetch: (input: string, init?: RequestInit) => Promise<Response>;
  showToast: (msg: string) => void;
};

const EMPTY_FORM = {
  name: '',
  description: '',
  models: '',
  maxRPM: '',
  expiresInDays: '',
};

/** Formats a token count compactly: 1234 -> 1.2k. */
function formatTokens(n?: number): string {
  if (!n || n <= 0) return '0';
  if (n < 1000) return String(n);
  if (n < 1_000_000) return `${(n / 1000).toFixed(1)}k`;
  return `${(n / 1_000_000).toFixed(2)}M`;
}

function formatDate(iso?: string | null): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '—';
  return d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
}

/** Returns 'expired', 'soon', or null for an expiry timestamp. */
function expiryState(iso?: string | null): 'expired' | 'soon' | null {
  if (!iso) return null;
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return null;
  const now = Date.now();
  if (t <= now) return 'expired';
  // Flag anything inside a week so a key does not lapse unnoticed.
  if (t - now < 7 * 24 * 60 * 60 * 1000) return 'soon';
  return null;
}

export default function ApiKeysPanel({ apiFetch, showToast }: Props) {
  const [keys, setKeys] = useState<VirtualKey[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string | null>(null);
  const [form, setForm] = useState(EMPTY_FORM);
  const [showForm, setShowForm] = useState(false);
  const [confirmRevoke, setConfirmRevoke] = useState<string | null>(null);

  // The raw secret is only ever available at creation, so it lives in local
  // state until dismissed rather than being refetched.
  const [newSecret, setNewSecret] = useState<{ name: string; key: string } | null>(null);
  const [copied, setCopied] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await apiFetch('/api/keys');
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      setKeys(data.keys ?? []);
    } catch (err) {
      showToast(`Could not load API keys: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setLoading(false);
    }
  }, [apiFetch, showToast]);

  useEffect(() => {
    load();
  }, [load]);

  const stats = useMemo(() => {
    const active = keys.filter((k) => k.is_active).length;
    const tokens = keys.reduce((sum, k) => sum + (k.total_tokens_used ?? 0), 0);
    return { active, total: keys.length, tokens };
  }, [keys]);

  async function handleCreate() {
    const rpm = form.maxRPM.trim() === '' ? 0 : parseInt(form.maxRPM, 10);
    if (!Number.isFinite(rpm) || rpm < 0) {
      showToast('Rate limit must be zero or a positive number');
      return;
    }
    const days = form.expiresInDays.trim() === '' ? 0 : parseInt(form.expiresInDays, 10);
    if (!Number.isFinite(days) || days < 0) {
      showToast('Expiry must be zero or a positive number of days');
      return;
    }

    const models = form.models
      .split(',')
      .map((m) => m.trim())
      .filter(Boolean);

    setBusy('create');
    try {
      const res = await apiFetch('/api/keys', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          name: form.name.trim() || 'Untitled key',
          description: form.description.trim(),
          allowed_models: models,
          max_rpm: rpm,
          expires_in_days: days,
        }),
      });
      if (!res.ok) throw new Error((await res.text()) || `HTTP ${res.status}`);

      const data = await res.json();
      const created: VirtualKey | undefined = data.key;
      if (created?.key) {
        setNewSecret({ name: created.name, key: created.key });
      }
      setForm(EMPTY_FORM);
      setShowForm(false);
      showToast('API key created');
      await load();
    } catch (err) {
      showToast(`Could not create key: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function patchKey(id: string, body: Record<string, unknown>, label: string) {
    setBusy(id);
    try {
      const res = await apiFetch(`/api/keys/${id}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!res.ok) throw new Error((await res.text()) || `HTTP ${res.status}`);
      showToast(label);
      await load();
    } catch (err) {
      showToast(`Update failed: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function handleRevoke(id: string) {
    setBusy(id);
    try {
      const res = await apiFetch(`/api/keys/${id}`, { method: 'DELETE' });
      if (!res.ok) throw new Error((await res.text()) || `HTTP ${res.status}`);
      showToast('API key revoked');
      setConfirmRevoke(null);
      await load();
    } catch (err) {
      showToast(`Could not revoke key: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function copySecret() {
    if (!newSecret) return;
    try {
      await navigator.clipboard.writeText(newSecret.key);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      showToast('Clipboard blocked; select the key and copy it manually');
    }
  }

  return (
    <div className="space-y-4">
      {/* Header + summary */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="flex items-center gap-2 text-base font-semibold tracking-tight">
            <KeyRound className="h-4 w-4 text-slate-400" />
            API Keys
          </h2>
          <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
            Credentials for clients calling this gateway. Each key can be scoped to specific
            models, rate limited, and given an expiry.
          </p>
        </div>
        <button
          type="button"
          onClick={() => setShowForm((v) => !v)}
          className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-semibold text-white shadow-2xs hover:bg-rose-700"
        >
          <Plus className="h-3.5 w-3.5" />
          <span>New Key</span>
        </button>
      </div>

      <div className="grid grid-cols-3 gap-3">
        {[
          { label: 'Active', value: `${stats.active}` },
          { label: 'Total', value: `${stats.total}` },
          { label: 'Tokens used', value: formatTokens(stats.tokens) },
        ].map((s) => (
          <div
            key={s.label}
            className="rounded-xl border border-slate-200 bg-white px-3 py-2 dark:border-slate-800 dark:bg-slate-900"
          >
            <div className="text-[10px] font-medium uppercase tracking-wide text-slate-500 dark:text-slate-400">
              {s.label}
            </div>
            <div className="mt-0.5 font-mono text-sm font-bold text-slate-900 dark:text-white">
              {s.value}
            </div>
          </div>
        ))}
      </div>

      {/* One-time secret reveal */}
      {newSecret && (
        <div className="rounded-xl border border-amber-300 bg-amber-50 p-4 dark:border-amber-900 dark:bg-amber-950/40">
          <div className="flex items-start gap-2">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
            <div className="min-w-0 flex-1">
              <p className="text-xs font-semibold text-amber-900 dark:text-amber-200">
                Copy this key now. It will not be shown again.
              </p>
              <p className="mt-0.5 text-[11px] text-amber-800 dark:text-amber-300">
                {newSecret.name} — only a redacted form is stored for display.
              </p>
              <div className="mt-2 flex items-center gap-2">
                <code className="min-w-0 flex-1 truncate rounded-lg border border-amber-300 bg-white px-2.5 py-1.5 font-mono text-[11px] text-slate-800 dark:border-amber-800 dark:bg-slate-900 dark:text-slate-100">
                  {newSecret.key}
                </code>
                <button
                  type="button"
                  onClick={copySecret}
                  className="flex shrink-0 items-center gap-1 rounded-lg border border-amber-300 bg-white px-2.5 py-1.5 text-[11px] font-semibold text-amber-900 hover:bg-amber-100 dark:border-amber-800 dark:bg-slate-900 dark:text-amber-200"
                >
                  {copied ? <Check className="h-3 w-3" /> : <Copy className="h-3 w-3" />}
                  <span>{copied ? 'Copied' : 'Copy'}</span>
                </button>
                <button
                  type="button"
                  onClick={() => setNewSecret(null)}
                  className="shrink-0 rounded-lg px-2 py-1.5 text-[11px] font-semibold text-amber-900 hover:bg-amber-100 dark:text-amber-200 dark:hover:bg-amber-900/40"
                >
                  Done
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Create form */}
      {showForm && (
        <div className="rounded-xl border border-slate-200 bg-slate-50 p-4 dark:border-slate-800 dark:bg-slate-900/50">
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Name</span>
              <input
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="ci-runner"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Description
              </span>
              <input
                value={form.description}
                onChange={(e) => setForm({ ...form, description: e.target.value })}
                placeholder="data team batch job"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Rate limit (RPM)
              </span>
              <input
                value={form.maxRPM}
                onChange={(e) => setForm({ ...form, maxRPM: e.target.value })}
                placeholder="0 = unlimited"
                inputMode="numeric"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Allowed models
              </span>
              <input
                value={form.models}
                onChange={(e) => setForm({ ...form, models: e.target.value })}
                placeholder="gpt-*, claude-* (blank = all)"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Expires in (days)
              </span>
              <input
                value={form.expiresInDays}
                onChange={(e) => setForm({ ...form, expiresInDays: e.target.value })}
                placeholder="0 = never"
                inputMode="numeric"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
          </div>
          <div className="mt-3 flex items-center gap-2">
            <button
              type="button"
              onClick={handleCreate}
              disabled={busy === 'create'}
              className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
            >
              {busy === 'create' ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Check className="h-3.5 w-3.5" />
              )}
              <span>Create</span>
            </button>
            <button
              type="button"
              onClick={() => {
                setForm(EMPTY_FORM);
                setShowForm(false);
              }}
              className="rounded-lg border border-slate-200 px-3 py-1.5 text-xs font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
            >
              Cancel
            </button>
          </div>
        </div>
      )}

      {/* Key list */}
      {loading ? (
        <div className="flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" />
          <span>Loading keys…</span>
        </div>
      ) : keys.length === 0 ? (
        <div className="flex items-center gap-2 rounded-xl border border-dashed border-slate-200 px-3 py-6 text-xs text-slate-500 dark:border-slate-800">
          <KeyRound className="h-3.5 w-3.5 text-slate-400" />
          <span>
            No API keys yet. Clients can call this gateway without one until you create the first
            key.
          </span>
        </div>
      ) : (
        <div className="space-y-2">
          {keys.map((k) => {
            const exp = expiryState(k.expires_at);
            const isBusy = busy === k.id;
            const confirming = confirmRevoke === k.id;
            return (
              <div
                key={k.id}
                className={`rounded-xl border bg-white p-3 dark:bg-slate-900 ${
                  k.is_active
                    ? 'border-slate-200 dark:border-slate-800'
                    : 'border-slate-200 opacity-70 dark:border-slate-800'
                }`}
              >
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-xs font-semibold text-slate-900 dark:text-white">
                        {k.name}
                      </span>
                      {k.is_active ? (
                        <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">
                          Active
                        </span>
                      ) : (
                        <span className="rounded-full bg-slate-500/10 px-2 py-0.5 text-[10px] font-semibold text-slate-500 dark:text-slate-400">
                          Disabled
                        </span>
                      )}
                      {exp === 'expired' && (
                        <span className="rounded-full bg-rose-500/10 px-2 py-0.5 text-[10px] font-semibold text-rose-600 dark:text-rose-400">
                          Expired
                        </span>
                      )}
                      {exp === 'soon' && (
                        <span className="rounded-full bg-amber-500/10 px-2 py-0.5 text-[10px] font-semibold text-amber-600 dark:text-amber-400">
                          Expires soon
                        </span>
                      )}
                    </div>
                    <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[10px] text-slate-500 dark:text-slate-400">
                      <span className="rounded bg-slate-100 px-1.5 py-0.5 dark:bg-slate-800">
                        {k.key}
                      </span>
                      <span>RPM {k.max_rpm && k.max_rpm > 0 ? k.max_rpm : '∞'}</span>
                      <span>
                        Models{' '}
                        {k.allowed_models && k.allowed_models.length > 0
                          ? k.allowed_models.join(', ')
                          : 'all'}
                      </span>
                      <span>Tokens {formatTokens(k.total_tokens_used)}</span>
                      <span>Created {formatDate(k.created_at)}</span>
                      <span>Expires {k.expires_at ? formatDate(k.expires_at) : 'never'}</span>
                      <span>Last used {formatDate(k.last_used_at)}</span>
                    </div>
                    {k.description && (
                      <p className="mt-1 text-[11px] text-slate-500 dark:text-slate-400">
                        {k.description}
                      </p>
                    )}
                  </div>

                  <div className="flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() =>
                        patchKey(
                          k.id,
                          { is_active: !k.is_active },
                          k.is_active ? 'Key disabled' : 'Key enabled'
                        )
                      }
                      disabled={isBusy}
                      title={k.is_active ? 'Disable this key' : 'Enable this key'}
                      className="flex items-center gap-1 rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 hover:bg-slate-50 disabled:opacity-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800"
                    >
                      {isBusy ? (
                        <Loader2 className="h-3 w-3 animate-spin" />
                      ) : k.is_active ? (
                        <ToggleRight className="h-3.5 w-3.5 text-emerald-500" />
                      ) : (
                        <ToggleLeft className="h-3.5 w-3.5 text-slate-400" />
                      )}
                      <span>{k.is_active ? 'Disable' : 'Enable'}</span>
                    </button>

                    {confirming ? (
                      <>
                        <button
                          type="button"
                          onClick={() => handleRevoke(k.id)}
                          disabled={isBusy}
                          className="flex items-center gap-1 rounded-lg bg-rose-600 px-2 py-1 text-[11px] font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
                        >
                          {isBusy ? (
                            <Loader2 className="h-3 w-3 animate-spin" />
                          ) : (
                            <ShieldOff className="h-3 w-3" />
                          )}
                          <span>Confirm</span>
                        </button>
                        <button
                          type="button"
                          onClick={() => setConfirmRevoke(null)}
                          className="rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
                        >
                          Cancel
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        onClick={() => setConfirmRevoke(k.id)}
                        title="Revoke permanently"
                        className="rounded-lg border border-rose-200 px-2 py-1 text-[11px] font-semibold text-rose-600 hover:bg-rose-50 dark:border-rose-900 dark:hover:bg-rose-950"
                      >
                        <Trash2 className="h-3 w-3" />
                      </button>
                    )}
                  </div>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
