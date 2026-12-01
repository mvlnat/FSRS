import { useEffect, useState } from 'react';
import { browserSupportsWebAuthn, startRegistration } from '@simplewebauthn/browser';
import { useAuth } from '../hooks/useAuth';
import * as api from '../api/client';
import type { Passkey } from '../api/client';

function formatDate(value?: string) {
  if (!value) {
    return 'Never';
  }

  return new Intl.DateTimeFormat(undefined, {
    dateStyle: 'medium',
    timeStyle: 'short',
  }).format(new Date(value));
}

export function Account() {
  const { user } = useAuth();
  const [passkeys, setPasskeys] = useState<Passkey[]>([]);
  const [loading, setLoading] = useState(true);
  const [password, setPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [message, setMessage] = useState('');
  const passkeysSupported = browserSupportsWebAuthn();

  const loadPasskeys = async () => {
    setLoading(true);
    setError('');
    try {
      setPasskeys(await api.listPasskeys());
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load passkeys');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void loadPasskeys();
  }, []);

  const handleAddPasskey = async (event: React.FormEvent) => {
    event.preventDefault();
    if (!user) return;
    setBusy(true);
    setPassword('');
    setError('');
    setMessage('');
    try {
      await api.login(user.email, password);
      const { ceremonyId, options: optionsJSON } = await api.beginPasskeyRegistration();
      const response = await startRegistration({ optionsJSON });
      await api.finishPasskeyRegistration(ceremonyId, response);
      setMessage('Passkey added.');
      await loadPasskeys();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to add passkey');
    } finally {
      setBusy(false);
    }
  };

  const handleDeletePasskey = async (id: string) => {
    if (!confirm('Remove this passkey?')) return;

    setBusy(true);
    setError('');
    setMessage('');
    try {
      await api.deletePasskey(id);
      setMessage('Passkey removed.');
      await loadPasskeys();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to remove passkey');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="account-container">
      <div className="account-header">
        <div>
          <h1>Account</h1>
          <p>{user?.email}</p>
        </div>
        <form onSubmit={handleAddPasskey}>
          <label htmlFor="enrollment-password">Confirm your password to add a passkey</label>
          <input id="enrollment-password" type="password" autoComplete="current-password"
            required value={password} onChange={(event) => setPassword(event.target.value)} />
          <button type="submit" disabled={busy || !passkeysSupported}>
            {busy ? 'Working...' : 'Add passkey'}
          </button>
        </form>
      </div>

      {error && <div className="error" role="alert">{error}</div>}
      {message && <div className="success" role="status">{message}</div>}
      {!passkeysSupported && (
        <div className="warning" role="alert">
          This browser does not support passkeys.
        </div>
      )}

      <section className="account-section" aria-labelledby="passkeys-heading">
        <h2 id="passkeys-heading">Passkeys</h2>
        {loading ? (
          <div className="loading" role="status">Loading...</div>
        ) : passkeys.length === 0 ? (
          <div className="empty-state">
            <p>No passkeys added yet.</p>
          </div>
        ) : (
          <div className="passkey-list">
            {passkeys.map((passkey) => (
              <div className="passkey-row" key={passkey.id}>
                <div>
                  <h3>{passkey.name}</h3>
                  <p>Added {formatDate(passkey.created_at)}</p>
                  <p>Last used {formatDate(passkey.last_used_at)}</p>
                </div>
                <button
                  type="button"
                  className="btn-danger"
                  onClick={() => void handleDeletePasskey(passkey.id)}
                  disabled={busy}
                >
                  Remove
                </button>
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  );
}
