'use client';

import { useRef, useState } from 'react';
import {
  Check,
  Download,
  FileJson,
  Loader2,
  ShieldAlert,
  Upload,
  X,
} from 'lucide-react';

type Props = {
  /** CSRF-aware fetch wrapper from the dashboard. */
  apiFetch: (input: string, init?: RequestInit) => Promise<Response>;
  showToast: (msg: string) => void;
  /** Called after a successful import so the dashboard can refresh its data. */
  onImported?: () => void;
};

type PendingBundle = {
  fileName: string;
  bundle: Record<string, any>;
};

/** Extracts the download filename from a Content-Disposition header. */
function attachmentName(header: string | null): string | null {
  if (!header) return null;
  const match = /filename="?([^";]+)"?/.exec(header);
  return match ? match[1] : null;
}

/** Counts what a bundle would bring in, for the pre-import preview. */
function summarizeBundle(bundle: Record<string, any>) {
  const gateway = bundle?.gateway ?? {};
  const runtime = bundle?.runtime ?? {};
  return [
    { label: 'Providers', count: gateway.providers?.length ?? 0 },
    { label: 'Combos', count: gateway.combos?.length ?? 0 },
    { label: 'Virtual keys', count: gateway.keys?.length ?? 0 },
    { label: 'Settings', count: Object.keys(runtime.settings ?? {}).length },
    { label: 'Proxies', count: runtime.proxies?.length ?? 0 },
  ];
}

export default function ConfigTransferPanel({ apiFetch, showToast, onImported }: Props) {
  const [exporting, setExporting] = useState(false);
  const [importing, setImporting] = useState(false);
  const [pending, setPending] = useState<PendingBundle | null>(null);
  const fileRef = useRef<HTMLInputElement>(null);

  async function handleExport() {
    setExporting(true);
    try {
      const res = await apiFetch('/api/config/export');
      if (!res.ok) {
        throw new Error((await res.text()) || `HTTP ${res.status}`);
      }
      const blob = await res.blob();
      const fileName =
        attachmentName(res.headers.get('Content-Disposition')) ??
        `goroute-config-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-')}.json`;
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = fileName;
      document.body.appendChild(link);
      link.click();
      link.remove();
      URL.revokeObjectURL(url);
      showToast(`Exported ${fileName}`);
    } catch (err) {
      showToast(`Export failed: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setExporting(false);
    }
  }

  function handleFile(e: React.ChangeEvent<HTMLInputElement>) {
    const file = e.target.files?.[0];
    // Reset the input so re-selecting the same file fires onChange again.
    e.target.value = '';
    if (!file) return;

    const reader = new FileReader();
    reader.onload = () => {
      try {
        const parsed = JSON.parse(String(reader.result));
        if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
          throw new Error('bundle must be a JSON object');
        }
        if (parsed.kind && parsed.kind !== 'goroute-config-bundle') {
          throw new Error(`unexpected bundle kind: ${parsed.kind}`);
        }
        setPending({ fileName: file.name, bundle: parsed });
      } catch (err) {
        showToast(`Invalid config bundle: ${err instanceof Error ? err.message : 'not JSON'}`);
      }
    };
    reader.onerror = () => showToast('Could not read the selected file');
    reader.readAsText(file);
  }

  async function handleImport() {
    if (!pending) return;
    setImporting(true);
    try {
      const res = await apiFetch('/api/config/import', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(pending.bundle),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        throw new Error(data?.error ?? `HTTP ${res.status}`);
      }
      const imported = data?.imported ?? {};
      const parts = [
        imported.providers ? `${imported.providers} provider(s)` : '',
        imported.combos ? `${imported.combos} combo(s)` : '',
        imported.keys ? `${imported.keys} key(s)` : '',
        imported.settings ? `${imported.settings} setting(s)` : '',
        imported.proxies ? `${imported.proxies} proxy(ies)` : '',
      ].filter(Boolean);
      showToast(parts.length ? `Imported ${parts.join(', ')}` : 'Config imported');
      if (imported.reloadError) {
        showToast(`Imported, but reload failed: ${imported.reloadError}`);
      }
      if (Array.isArray(imported.warnings) && imported.warnings.length > 0) {
        showToast(`${imported.warnings.length} warning(s): ${imported.warnings[0]}`);
      }
      setPending(null);
      onImported?.();
    } catch (err) {
      showToast(`Import failed: ${err instanceof Error ? err.message : 'unknown error'}`);
    } finally {
      setImporting(false);
    }
  }

  return (
    <div className="liquid-card p-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="flex items-center gap-2 text-sm font-semibold tracking-tight">
            <FileJson className="h-4 w-4 text-slate-400" />
            Configuration Transfer
          </h3>
          <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
            Export the full gateway configuration (providers, accounts, combos, virtual keys,
            runtime settings and egress proxies) as a single JSON bundle, or merge one back in.
          </p>
        </div>
        <button
          type="button"
          onClick={handleExport}
          disabled={exporting}
          className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 disabled:opacity-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
        >
          {exporting ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
          ) : (
            <Download className="h-3.5 w-3.5" />
          )}
          <span>Export Config</span>
        </button>
      </div>

      <div className="mt-3 flex items-start gap-2 rounded-lg border border-amber-200 bg-amber-50 px-3 py-2 text-[11px] text-amber-700 dark:border-amber-900/50 dark:bg-amber-950/30 dark:text-amber-400">
        <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>
          The bundle contains credentials (API keys, OAuth tokens and proxy passwords). Treat the
          downloaded file like a password.
        </span>
      </div>

      <div className="mt-4 border-t border-slate-200 pt-4 dark:border-slate-800">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h4 className="text-xs font-semibold">Import Bundle</h4>
            <p className="mt-0.5 text-[11px] text-slate-500 dark:text-slate-400">
              Merges into the current config: entries are upserted by ID or name, everything else
              is kept.
            </p>
          </div>
          <input
            ref={fileRef}
            type="file"
            accept="application/json,.json"
            onChange={handleFile}
            className="hidden"
          />
          <button
            type="button"
            onClick={() => fileRef.current?.click()}
            disabled={importing}
            className="flex items-center gap-1.5 rounded-lg border border-slate-200 bg-white px-3 py-1.5 text-xs font-semibold text-slate-700 shadow-2xs hover:bg-slate-50 disabled:opacity-50 dark:border-slate-800 dark:bg-slate-900 dark:text-slate-300 dark:hover:bg-slate-800"
          >
            <Upload className="h-3.5 w-3.5" />
            <span>Choose Bundle…</span>
          </button>
        </div>

        {pending && (
          <div className="mt-3 rounded-xl border border-slate-200 bg-slate-50 p-3 dark:border-slate-800 dark:bg-slate-900/50">
            <div className="flex items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 font-mono text-[11px] text-slate-600 dark:text-slate-300">
                <FileJson className="h-3.5 w-3.5 text-slate-400" />
                {pending.fileName}
              </span>
              <button
                type="button"
                onClick={() => setPending(null)}
                className="rounded-lg p-1 text-slate-400 hover:text-rose-500"
                title="Discard"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            </div>
            <div className="mt-2 flex flex-wrap gap-1.5">
              {summarizeBundle(pending.bundle).map(({ label, count }) => (
                <span
                  key={label}
                  className="rounded-full bg-slate-100 px-2 py-0.5 text-[10px] text-slate-600 dark:bg-slate-800 dark:text-slate-300"
                >
                  {label}: <span className="font-semibold">{count}</span>
                </span>
              ))}
            </div>
            <div className="mt-3 flex items-center gap-2">
              <button
                type="button"
                onClick={handleImport}
                disabled={importing}
                className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
              >
                {importing ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <Check className="h-3.5 w-3.5" />
                )}
                <span>Import Bundle</span>
              </button>
              <button
                type="button"
                onClick={() => setPending(null)}
                className="rounded-lg border border-slate-200 px-3 py-1.5 text-xs font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
              >
                Cancel
              </button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
