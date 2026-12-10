'use client';

import { useEffect, useRef, useState } from 'react';
import {
  AlertTriangle,
  Check,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  User,
} from 'lucide-react';

type Props = {
  /** CSRF-aware fetch wrapper from the dashboard. */
  apiFetch: (input: string, init?: RequestInit) => Promise<Response>;
  showToast: (msg: string) => void;
  /** Signed-in dashboard username, or null when login is not configured. */
  currentUsername: string | null;
  /**
   * Called after a successful change with the effective username. The server
   * revokes every session for the account, so the dashboard returns to the
   * sign-in screen.
   */
  onCredentialsChanged: (username: string) => void;
};

// Mirrors MinPasswordLength in pkg/auth: the server re-checks regardless.
const MIN_PASSWORD_LENGTH = 8;

/**
 * Settings section for changing the signed-in dashboard username and/or
 * password. The current password is required for any change; leaving the new
 * password blank keeps the existing one. Password fields are never prefilled.
 */
export default function AccountSettingsPanel({
  apiFetch,
  showToast,
  currentUsername,
  onCredentialsChanged,
}: Props) {
  const [newUsername, setNewUsername] = useState(currentUsername ?? '');
  const [currentPassword, setCurrentPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [showPasswords, setShowPasswords] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [signingOut, setSigningOut] = useState(false);
  const formDisabled = submitting || signingOut;
  const signOutTimer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    setNewUsername(currentUsername ?? '');
  }, [currentUsername]);

  useEffect(() => {
    return () => {
      if (signOutTimer.current) clearTimeout(signOutTimer.current);
    };
  }, []);

  const passwordInputClass =
    'rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs dark:border-slate-700 dark:bg-slate-900';

  async function handleSubmit() {
    setError(null);
    setSuccess(null);

    const username = newUsername.trim();
    if (!currentPassword) {
      setError('Enter your current password to make any change.');
      return;
    }
    if (!username) {
      setError('Username is required.');
      return;
    }
    if (newPassword && newPassword.length < MIN_PASSWORD_LENGTH) {
      setError(`New password must be at least ${MIN_PASSWORD_LENGTH} characters.`);
      return;
    }
    if (newPassword && newPassword !== confirmPassword) {
      setError('New password and confirmation do not match.');
      return;
    }
    if (username === currentUsername && !newPassword) {
      setError('Nothing to change: enter a new username or a new password.');
      return;
    }

    setSubmitting(true);
    let succeeded = false;
    try {
      const res = await apiFetch('/api/auth/change-credentials', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          currentPassword,
          newUsername: username,
          newPassword,
          confirmPassword,
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        setError(data?.error || `Could not update credentials (HTTP ${res.status})`);
        return;
      }

      const effectiveUsername: string = data?.username || username;
      setCurrentPassword('');
      setNewPassword('');
      setConfirmPassword('');
      setSuccess(
        `Credentials updated for "${effectiveUsername}". All sessions have been signed out — you will be returned to sign-in.`
      );
      showToast('Credentials updated. Please sign in again.');
      // Brief pause so the success state is readable before the login gate.
      // Keep the form disabled for the whole pause: the session is already
      // revoked server-side, so a second submit could only fail confusingly.
      succeeded = true;
      setSigningOut(true);
      signOutTimer.current = setTimeout(() => onCredentialsChanged(effectiveUsername), 1500);
    } catch {
      setError('Could not reach the gateway. Is it still running?');
    } finally {
      if (!succeeded) {
        setSubmitting(false);
      }
    }
  }

  return (
    <div className="liquid-card p-6">
      <div>
        <h3 className="flex items-center gap-2 text-sm font-semibold tracking-tight">
          <KeyRound className="h-4 w-4 text-slate-400" />
          Dashboard Account
        </h3>
        <p className="mt-1 text-xs text-slate-500 dark:text-slate-400">
          Change the username and password used to sign in to this dashboard. Your current
          password is required. Saving signs out every session for this account, including
          this one — you will need to sign in again with the new credentials.
        </p>
      </div>

      {!currentUsername ? (
        <div className="mt-4 flex items-start gap-2 rounded-lg border border-slate-200 px-3 py-2.5 text-xs text-slate-500 dark:border-slate-800 dark:text-slate-400">
          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-500" />
          <span>
            Dashboard login is not configured, so there is no signed-in account to change. Set
            one on the host with <code className="font-mono">goroute auth passwd</code>.
          </span>
        </div>
      ) : (
        <div className="mt-4 space-y-3">
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-3">
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="flex items-center gap-1 text-[11px] font-medium text-slate-500 dark:text-slate-400">
                <User className="h-3 w-3" /> New username
              </span>
              <input
                value={newUsername}
                onChange={(e) => setNewUsername(e.target.value)}
                autoComplete="username"
                disabled={formDisabled}
                className={passwordInputClass}
              />
            </label>
            <label className="col-span-2 flex flex-col gap-1 sm:col-span-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Current password
              </span>
              <input
                type={showPasswords ? 'text' : 'password'}
                value={currentPassword}
                onChange={(e) => setCurrentPassword(e.target.value)}
                autoComplete="current-password"
                disabled={formDisabled}
                className={passwordInputClass}
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                New password{' '}
                <span className="font-normal text-slate-400">(blank = keep current)</span>
              </span>
              <input
                type={showPasswords ? 'text' : 'password'}
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                autoComplete="new-password"
                placeholder={`At least ${MIN_PASSWORD_LENGTH} characters`}
                disabled={formDisabled}
                className={passwordInputClass}
              />
            </label>
            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-slate-500 dark:text-slate-400">
                Confirm new password
              </span>
              <input
                type={showPasswords ? 'text' : 'password'}
                value={confirmPassword}
                onChange={(e) => setConfirmPassword(e.target.value)}
                autoComplete="new-password"
                disabled={formDisabled}
                className={passwordInputClass}
              />
            </label>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => void handleSubmit()}
              disabled={formDisabled || !currentPassword}
              className="flex items-center gap-1.5 rounded-lg bg-rose-600 px-3 py-1.5 text-xs font-semibold text-white hover:bg-rose-700 disabled:opacity-50"
            >
              {submitting ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Check className="h-3.5 w-3.5" />
              )}
              <span>Update credentials</span>
            </button>
            <button
              type="button"
              onClick={() => setShowPasswords((v) => !v)}
              disabled={formDisabled}
              className="flex items-center gap-1.5 rounded-lg border border-slate-200 px-3 py-1.5 text-xs font-semibold text-slate-600 dark:border-slate-700 dark:text-slate-300"
            >
              {showPasswords ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
              <span>{showPasswords ? 'Hide passwords' : 'Show passwords'}</span>
            </button>
          </div>

          {error && (
            <div
              role="alert"
              aria-live="assertive"
              className="flex items-start gap-2 rounded-lg border border-rose-500/20 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-600 dark:text-rose-400"
            >
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>{error}</span>
            </div>
          )}
          {success && (
            <div
              role="status"
              aria-live="polite"
              className="flex items-start gap-2 rounded-lg border border-emerald-500/20 bg-emerald-500/10 px-3 py-2.5 text-xs text-emerald-600 dark:text-emerald-400"
            >
              <Check className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>{success}</span>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
