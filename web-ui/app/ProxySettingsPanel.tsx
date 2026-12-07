'use client';

import { useCallback, useEffect, useState } from 'react';
import {
  AlertTriangle,
  Check,
  Globe,
  Loader2,
  Pencil,
  Plus,
  Power,
  Server,
  Trash2,
  Zap,
} from 'lucide-react';

type ProxyRecord = {
  id: string;
  name: string;
  type: string;
  host: string;
  port: number;
  username?: string;
  hasPassword?: boolean;
  region?: string;
  notes?: string;
  status: string;
};

type ProxyAssignment = {
  id: number;
  proxyId: string;
  scope: string;
  scopeId?: string;
};

type Props = {
  /** Provider IDs available for per-provider assignment. */
  providers: string[];
  /** CSRF-aware fetch wrapper from the dashboard. */
  apiFetch: (input: string, init?: RequestInit) => Promise<Response>;
  showToast: (msg: string) => void;
};

const EMPTY_FORM = {
  name: '',
  type: 'socks5',
  host: '',
  port: '1080',
  username: '',
  password: '',
};

export default function ProxySettingsPanel({ providers, apiFetch, showToast }: Props) {
  const [items, setItems] = useState<ProxyRecord[]>([]);
  const [assignments, setAssignments] = useState<ProxyAssignment[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string | null>(null);
  const [form, setForm] = useState(EMPTY_FORM);
  const [showForm, setShowForm] = useState(false);
  const [testing, setTesting] = useState<string | null>(null);
  // The id being edited, or null when the form is in create mode.
  const [editingId, setEditingId] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<string | null>(null);

  const load = useCallback(async () => {
    try {
      const res = await apiFetch('/api/settings/proxies');
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const data = await res.json();
      setItems(data.items ?? []);
      setAssignments(data.assignments ?? []);
    } catch (err) {
      showToast(`Could not load proxies: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setLoading(false);
    }
  }, [apiFetch, showToast]);

  useEffect(() => {
    load();
  }, [load]);

  const globalAssignment = assignments.find((a) => a.scope === 'global');

  const assignmentFor = (providerId: string) =>
    assignments.find((a) => a.scope === 'provider' && a.scopeId === providerId);

  const proxyById = (id?: string) => items.find((p) => p.id === id);

  async function handleSave() {
    if (!form.host.trim()) {
      showToast('Host is required');
      return;
    }
    const port = parseInt(form.port, 10);
    if (!Number.isFinite(port) || port <= 0 || port > 65535) {
      showToast('Port must be between 1 and 65535');
      return;
    }

    const editing = editingId !== null;
    setBusy('save');
    try {
      // On edit the password field starts empty and means "leave it alone":
      // the server never returns a stored password, so an empty value must not
      // be read as "clear it".
      const payload: Record<string, unknown> = {
        name: form.name.trim() || `${form.type} ${form.host}:${port}`,
        type: form.type,
        host: form.host.trim(),
        port,
        username: form.username,
      };
      if (form.password !== '') {
        payload.password = form.password;
      }

      const res = await apiFetch(
        editing ? `/api/settings/proxies/${editingId}` : '/api/settings/proxies',
        {
          method: editing ? 'PATCH' : 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        }
      );
      if (!res.ok) {
        const text = await res.text();
        throw new Error(text || `HTTP ${res.status}`);
      }
      setForm(EMPTY_FORM);
      setShowForm(false);
      setEditingId(null);
      showToast(editing ? 'Proxy updated' : 'Proxy added');
      await load();
    } catch (err) {
      showToast(
        `Could not ${editing ? 'update' : 'add'} proxy: ${
          err instanceof Error ? err.message : 'unknown error'
        }`
      );
    } finally {
      setBusy(null);
    }
  }

  /** Opens the form pre-filled for an existing proxy. */
  function startEdit(p: ProxyRecord) {
    setEditingId(p.id);
    setForm({
      name: p.name,
      type: p.type,
      host: p.host,
      port: String(p.port),
      username: p.username ?? '',
      password: '',
    });
    setShowForm(true);
  }

  /** Flips a proxy between active and inactive without deleting it. */
  async function toggleStatus(p: ProxyRecord) {
    const next = p.status === 'active' ? 'inactive' : 'active';
    setBusy(`status:${p.id}`);
    try {
      const res = await apiFetch(`/api/settings/proxies/${p.id}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ status: next }),
      });
      if (!res.ok) throw new Error(await res.text());
      showToast(next === 'active' ? 'Proxy enabled' : 'Proxy disabled');
      await load();
    } catch (err) {
      showToast(`Could not change status: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function handleDelete(id: string) {
    setBusy(id);
    try {
      const res = await apiFetch(`/api/settings/proxies/${id}`, { method: 'DELETE' });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      showToast('Proxy removed');
      setConfirmDelete(null);
      await load();
    } catch (err) {
      showToast(`Could not remove proxy: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function handleTest(id: string) {
    setTesting(id);
    try {
      const res = await apiFetch(`/api/settings/proxies/${id}/test`, { method: 'POST' });
      const data = await res.json().catch(() => ({}));
      if (data.success) {
        showToast(`Proxy reachable (HTTP ${data.statusCode}) via ${data.via}`);
      } else {
        showToast(`Proxy test failed: ${data.error ?? `HTTP ${res.status}`}`);
      }
    } catch (err) {
      showToast(`Proxy test failed: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setTesting(null);
    }
  }

  async function assign(proxyId: string, scope: 'global' | 'provider', scopeId?: string) {
    setBusy(`${scope}:${scopeId ?? ''}`);
    try {
      const res = await apiFetch('/api/settings/proxies/assignment', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ proxyId, scope, scopeId: scopeId ?? '' }),
      });
      if (!res.ok) throw new Error(await res.text());
      showToast(scope === 'global' ? 'Global proxy set' : `Proxy set for ${scopeId}`);
      await load();
    } catch (err) {
      showToast(`Could not assign proxy: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  async function clearAssignment(scope: 'global' | 'provider', scopeId?: string) {
    setBusy(`${scope}:${scopeId ?? ''}`);
    try {
      const qs = new URLSearchParams({ scope });
      if (scopeId) qs.set('scopeId', scopeId);
      const res = await apiFetch(`/api/settings/proxies/assignment?${qs.toString()}`, {
        method: 'DELETE',
      });
      if (!res.ok) throw new Error(await res.text());
      showToast('Assignment cleared');
      await load();
    } catch (err) {
      showToast(`Could not clear assignment: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setBusy(null);
    }
  }

  return (
    <div className="liquid-card p-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="flex items-center gap-2 text-sm font-semibold tracking-tight">
            <Globe className="h-4 w-4 text-slate-400" />
            Egress Proxies
          </h3>
          <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
            Route provider traffic through an authenticated SOCKS5 or HTTP proxy. A global proxy
            applies everywhere; a per-provider assignment overrides it.
          </p>
        </div>
        <button
          type="button"
          onClick={() => {
            if (showForm) {
              setShowForm(false);
              setEditingId(null);
              setForm(EMPTY_FORM);
            } else {
              setEditingId(null);
              setForm(EMPTY_FORM);
              setShowForm(true);
            }
          }}
          className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
        >
          <Plus className="h-3.5 w-3.5" />
          <span>Add Proxy</span>
        </button>
      </div>

      {showForm && (
        <div className="mt-4 rounded-xl border border-slate-200 bg-slate-50 p-4 dark:border-slate-800 dark:bg-slate-900/50">
          <div className="mb-3 flex items-center gap-2">
            <span className="text-xs font-semibold">
              {editingId ? 'Edit proxy' : 'New proxy'}
            </span>
            {editingId && (
              <span className="rounded-full bg-amber-500/10 px-2 py-0.5 text-[10px] font-semibold text-amber-600 dark:text-amber-400">
                Editing
              </span>
            )}
          </div>
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Name</span>
              <input
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="eu-egress"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Type</span>
              <select
                value={form.type}
                onChange={(e) => setForm({ ...form, type: e.target.value })}
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              >
                <option value="socks5">SOCKS5</option>
                <option value="socks5h">SOCKS5 (remote DNS)</option>
                <option value="http">HTTP</option>
                <option value="https">HTTPS</option>
              </select>
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Host</span>
              <input
                value={form.host}
                onChange={(e) => setForm({ ...form, host: e.target.value })}
                placeholder="proxy.example.com"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Port</span>
              <input
                value={form.port}
                onChange={(e) => setForm({ ...form, port: e.target.value })}
                inputMode="numeric"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">Username</span>
              <input
                value={form.username}
                onChange={(e) => setForm({ ...form, username: e.target.value })}
                autoComplete="off"
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Password
                {editingId && (
                  <span className="ml-1 font-normal text-slate-400">(blank = keep current)</span>
                )}
              </span>
              <input
                type="password"
                value={form.password}
                onChange={(e) => setForm({ ...form, password: e.target.value })}
                autoComplete="new-password"
                placeholder={editingId ? 'unchanged' : ''}
                className="rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900"
              />
            </label>
          </div>
          <div className="mt-3 flex items-center gap-2">
            <button
              type="button"
              onClick={handleSave}
              disabled={busy === 'save'}
              className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
            >
              {busy === 'save' ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Check className="h-3.5 w-3.5" />}
              <span>{editingId ? 'Update' : 'Save'}</span>
            </button>
            <button
              type="button"
              onClick={() => {
                setForm(EMPTY_FORM);
                setShowForm(false);
                setEditingId(null);
              }}
              className="rounded-lg border border-slate-200 px-3 py-1.5 text-xs font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
            >
              Cancel
            </button>
          </div>
        </div>
      )}

      {loading ? (
        <div className="mt-4 flex items-center gap-2 text-xs text-slate-500">
          <Loader2 className="h-3.5 w-3.5 animate-spin" />
          <span>Loading proxies…</span>
        </div>
      ) : items.length === 0 ? (
        <div className="mt-4 flex items-center gap-2 rounded-lg border border-dashed border-slate-200 px-3 py-4 text-xs text-slate-500 dark:border-slate-800">
          <AlertTriangle className="h-3.5 w-3.5 text-amber-500" />
          <span>No proxies configured. Provider traffic goes direct.</span>
        </div>
      ) : (
        <div className="mt-4 space-y-2">
          {items.map((p) => {
            const isGlobal = globalAssignment?.proxyId === p.id;
            const providerOverrides = assignments.filter(
              (a) => a.scope === 'provider' && a.proxyId === p.id
            );
            return (
              <div
                key={p.id}
                className="rounded-xl border border-slate-200 bg-white p-3 dark:border-slate-800 dark:bg-slate-900"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2">
                    <Server className="h-3.5 w-3.5 text-slate-400" />
                    <span className="text-xs font-semibold">{p.name}</span>
                    <span className="rounded-full border border-slate-200 bg-slate-100 px-2 py-0.5 font-mono text-[10px] text-slate-600 dark:border-slate-700 dark:bg-slate-800 dark:text-slate-300">
                      {p.type}://{p.host}:{p.port}
                    </span>
                    {p.username && (
                      <span className="font-mono text-[10px] text-slate-500">
                        auth: {p.username}
                        {p.hasPassword ? ':***' : ''}
                      </span>
                    )}
                    {isGlobal && (
                      <span className="rounded-full bg-emerald-500/10 px-2 py-0.5 text-[10px] font-semibold text-emerald-600 dark:text-emerald-400">
                        Global
                      </span>
                    )}
                    {p.status !== 'active' && (
                      <span className="rounded-full bg-slate-500/10 px-2 py-0.5 text-[10px] font-semibold text-slate-500 dark:text-slate-400">
                        {p.status === 'error' ? 'Error' : 'Disabled'}
                      </span>
                    )}
                  </div>
                  <div className="flex items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() => handleTest(p.id)}
                      disabled={testing === p.id}
                      className="flex items-center gap-1 rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 hover:bg-slate-50 disabled:opacity-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800"
                    >
                      {testing === p.id ? (
                        <Loader2 className="h-3 w-3 animate-spin" />
                      ) : (
                        <Zap className="h-3 w-3 text-amber-500" />
                      )}
                      <span>Test</span>
                    </button>
                    <button
                      type="button"
                      onClick={() =>
                        isGlobal ? clearAssignment('global') : assign(p.id, 'global')
                      }
                      disabled={busy === 'global:'}
                      className="rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 hover:bg-slate-50 disabled:opacity-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800"
                    >
                      {isGlobal ? 'Unset global' : 'Use globally'}
                    </button>
                    <button
                      type="button"
                      onClick={() => startEdit(p)}
                      title="Edit host, port, or credentials"
                      className="flex items-center gap-1 rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 hover:bg-slate-50 disabled:opacity-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800"
                    >
                      <Pencil className="h-3 w-3" />
                      <span>Edit</span>
                    </button>
                    <button
                      type="button"
                      onClick={() => toggleStatus(p)}
                      disabled={busy === `status:${p.id}`}
                      title={
                        p.status === 'active'
                          ? 'Disable: stop routing through this proxy, keeping its assignments'
                          : 'Enable this proxy'
                      }
                      className="flex items-center gap-1 rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 hover:bg-slate-50 disabled:opacity-50 dark:border-slate-700 dark:text-slate-300 dark:hover:bg-slate-800"
                    >
                      {busy === `status:${p.id}` ? (
                        <Loader2 className="h-3 w-3 animate-spin" />
                      ) : (
                        <Power
                          className={`h-3 w-3 ${
                            p.status === 'active' ? 'text-emerald-500' : 'text-slate-400'
                          }`}
                        />
                      )}
                      <span>{p.status === 'active' ? 'Disable' : 'Enable'}</span>
                    </button>
                    {confirmDelete === p.id ? (
                      <>
                        <button
                          type="button"
                          onClick={() => handleDelete(p.id)}
                          disabled={busy === p.id}
                          className="flex items-center gap-1 rounded-lg bg-rose-600 px-2 py-1 text-[11px] font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
                        >
                          {busy === p.id ? (
                            <Loader2 className="h-3 w-3 animate-spin" />
                          ) : (
                            <Trash2 className="h-3 w-3" />
                          )}
                          <span>Confirm</span>
                        </button>
                        <button
                          type="button"
                          onClick={() => setConfirmDelete(null)}
                          className="rounded-lg border border-slate-200 px-2 py-1 text-[11px] font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
                        >
                          Cancel
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        onClick={() => setConfirmDelete(p.id)}
                        title="Delete this proxy and its assignments"
                        className="rounded-lg border border-rose-200 px-2 py-1 text-[11px] font-semibold text-rose-600 hover:bg-rose-50 dark:border-rose-900 dark:hover:bg-rose-950"
                      >
                        <Trash2 className="h-3 w-3" />
                      </button>
                    )}
                  </div>
                </div>

                {providerOverrides.length > 0 && (
                  <div className="mt-2 flex flex-wrap gap-1.5 border-t border-slate-100 pt-2 dark:border-slate-800">
                    <span className="text-[10px] font-medium text-slate-500">Overrides:</span>
                    {providerOverrides.map((a) => (
                      <span
                        key={a.id}
                        className="flex items-center gap-1 rounded-full bg-slate-100 px-2 py-0.5 font-mono text-[10px] text-slate-600 dark:bg-slate-800 dark:text-slate-300"
                      >
                        {a.scopeId}
                        <button
                          type="button"
                          onClick={() => clearAssignment('provider', a.scopeId)}
                          className="text-slate-400 hover:text-rose-500"
                          title={`Remove override for ${a.scopeId}`}
                        >
                          ×
                        </button>
                      </span>
                    ))}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {items.length > 0 && providers.length > 0 && (
        <div className="mt-4 border-t border-slate-200 pt-4 dark:border-slate-800">
          <h4 className="text-xs font-semibold">Per-provider override</h4>
          <p className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400">
            Pick a provider to route through a specific proxy. Leave it on the global default to
            inherit.
          </p>
          <div className="mt-2 space-y-1.5">
            {providers.map((pid) => {
              const current = assignmentFor(pid);
              const currentProxy = proxyById(current?.proxyId);
              return (
                <div key={pid} className="flex items-center justify-between gap-2">
                  <span className="font-mono text-[11px] text-slate-600 dark:text-slate-300">{pid}</span>
                  <div className="flex items-center gap-1.5">
                    <select
                      value={current?.proxyId ?? ''}
                      onChange={(e) => {
                        const val = e.target.value;
                        if (val === '') {
                          clearAssignment('provider', pid);
                        } else {
                          assign(val, 'provider', pid);
                        }
                      }}
                      className="rounded-lg border border-slate-200 bg-white px-2 py-1 text-[11px] dark:border-slate-700 dark:bg-slate-900"
                    >
                      <option value="">
                        {globalAssignment
                          ? `Inherit global (${proxyById(globalAssignment.proxyId)?.name ?? '—'})`
                          : 'Direct (no proxy)'}
                      </option>
                      {items.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.name}
                        </option>
                      ))}
                    </select>
                    {currentProxy && (
                      <span className="rounded-full bg-amber-500/10 px-2 py-0.5 text-[10px] font-semibold text-amber-600 dark:text-amber-400">
                        Override
                      </span>
                    )}
                  </div>
                </div>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
}
