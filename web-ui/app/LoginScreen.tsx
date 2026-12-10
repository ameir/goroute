'use client';

import React, { useState } from 'react';
import { Zap, Lock, User, AlertTriangle, ArrowRight, Eye, EyeOff, CheckCircle2 } from 'lucide-react';

export interface LoginScreenProps {
  /** Called with the session payload after a successful sign-in. */
  onSuccess: (session: { username: string; csrfToken: string }) => void;
  /** Optional notice shown above the form, e.g. after a credential change. */
  notice?: string | null;
}

/**
 * Full-page sign-in gate for the GoRoute dashboard.
 *
 * Rendered instead of the dashboard whenever the gateway reports that login is
 * required and no valid session exists. The session itself lives in an
 * HttpOnly cookie set by the server, so nothing sensitive is kept here.
 */
export default function LoginScreen({ onSuccess, notice }: LoginScreenProps) {
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (submitting) return;

    setError(null);
    setSubmitting(true);
    try {
      const res = await fetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username, password }),
      });

      const data = await res.json().catch(() => ({}));

      if (!res.ok) {
        setError(data?.error || `Sign-in failed (HTTP ${res.status})`);
        setSubmitting(false);
        return;
      }

      onSuccess({
        username: data?.username || username,
        csrfToken: data?.csrfToken || '',
      });
    } catch (err) {
      setError('Could not reach the gateway. Is it still running?');
      setSubmitting(false);
    }
  };

  return (
    <div className="flex min-h-screen items-center justify-center px-4">
      <div className="w-full max-w-sm">
        {/* Brand */}
        <div className="mb-8 flex flex-col items-center gap-3">
          <div className="flex h-12 w-12 items-center justify-center rounded-xl bg-rose-600 text-white shadow-lg shadow-rose-500/20">
            <Zap className="h-6 w-6 fill-white" />
          </div>
          <div className="text-center">
            <h1 className="text-lg font-bold uppercase tracking-tight">GoRoute</h1>
            <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
              Sign in to the gateway dashboard
            </p>
          </div>
        </div>

        <form
          onSubmit={handleSubmit}
          className="liquid-card space-y-4 p-6"
        >
          {notice && (
            <div className="flex items-start gap-2 rounded-lg border border-emerald-500/20 bg-emerald-500/10 px-3 py-2.5 text-xs text-emerald-600 dark:text-emerald-400">
              <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>{notice}</span>
            </div>
          )}

          <div>
            <label
              htmlFor="login-username"
              className="mb-1.5 block text-xs font-semibold text-slate-700 dark:text-slate-300"
            >
              Username
            </label>
            <div className="relative">
              <User className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-400" />
              <input
                id="login-username"
                name="username"
                type="text"
                autoComplete="username"
                autoFocus
                required
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                className="w-full rounded-lg border border-slate-200 bg-white py-2.5 pl-9 pr-3 text-sm text-slate-900 transition focus:border-rose-500 focus:outline-none dark:border-slate-800 dark:bg-slate-900/90 dark:text-white"
              />
            </div>
          </div>

          <div>
            <label
              htmlFor="login-password"
              className="mb-1.5 block text-xs font-semibold text-slate-700 dark:text-slate-300"
            >
              Password
            </label>
            <div className="relative">
              <Lock className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-slate-400" />
              <input
                id="login-password"
                name="password"
                type={showPassword ? 'text' : 'password'}
                autoComplete="current-password"
                required
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                className="w-full rounded-lg border border-slate-200 bg-white py-2.5 pl-9 pr-10 text-sm text-slate-900 transition focus:border-rose-500 focus:outline-none dark:border-slate-800 dark:bg-slate-900/90 dark:text-white"
              />
              <button
                type="button"
                onClick={() => setShowPassword((v) => !v)}
                aria-label={showPassword ? 'Hide password' : 'Show password'}
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-1.5 text-slate-400 hover:text-slate-600 dark:hover:text-slate-200"
              >
                {showPassword ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
              </button>
            </div>
          </div>

          {error && (
            <div className="flex items-start gap-2 rounded-lg border border-rose-500/20 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-600 dark:text-rose-400">
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>{error}</span>
            </div>
          )}

          <button
            type="submit"
            disabled={submitting || !password}
            className="flex w-full items-center justify-center gap-2 rounded-lg bg-rose-600 px-4 py-2.5 text-xs font-semibold text-white shadow-md shadow-rose-500/20 transition hover:bg-rose-700 disabled:cursor-not-allowed disabled:opacity-50"
          >
            {submitting ? (
              <span>Signing in…</span>
            ) : (
              <>
                <span>Sign in</span>
                <ArrowRight className="h-3.5 w-3.5" />
              </>
            )}
          </button>
        </form>

        <p className="mt-6 text-center text-[11px] leading-relaxed text-slate-400 dark:text-slate-500">
          Forgot the password? Run{' '}
          <code className="rounded bg-slate-100 px-1 py-0.5 font-mono text-[10px] dark:bg-slate-800">
            goroute auth passwd
          </code>{' '}
          on the host machine.
        </p>
      </div>
    </div>
  );
}
