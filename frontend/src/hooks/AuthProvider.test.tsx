import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { startAuthentication } from '@simplewebauthn/browser';
import type { AuthenticationResponseJSON, PublicKeyCredentialRequestOptionsJSON } from '@simplewebauthn/browser';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import type { User } from '../types';
import * as api from '../api/client';
import { AuthProvider } from './AuthProvider';
import { useAuth } from './useAuth';

vi.mock('../api/client', () => ({
  getMe: vi.fn(),
  login: vi.fn(),
  beginPasskeyLogin: vi.fn(),
  finishPasskeyLogin: vi.fn(),
  register: vi.fn(),
  logout: vi.fn(),
  onUnauthorized: vi.fn(),
  getLatestRequestId: vi.fn(),
}));

vi.mock('@simplewebauthn/browser', () => ({
  startAuthentication: vi.fn(),
}));

const mockedApi = vi.mocked(api);
const mockedStartAuthentication = vi.mocked(startAuthentication);
let unauthorizedHandler: ((requestId: number) => void) | null = null;

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function AuthStateHarness() {
  const { user, loading, error, isAuthenticated } = useAuth();

  return (
    <div>
      <div data-testid="user-email">{user?.email ?? 'none'}</div>
      <div data-testid="loading">{String(loading)}</div>
      <div data-testid="error">{error ?? 'none'}</div>
      <div data-testid="authenticated">{String(isAuthenticated)}</div>
    </div>
  );
}

function AuthActionHarness() {
  const { user, error, login, loginWithPasskey, register, isAuthenticated } = useAuth();

  const handleLogin = () => {
    void login('ada@example.com', 'secret123').catch(() => undefined);
  };

  const handlePasskeyLogin = () => {
    void loginWithPasskey().catch(() => undefined);
  };

  const handleRegister = () => {
    void register('grace@example.com', 'secret123').catch(() => undefined);
  };

  return (
    <div>
      <div data-testid="user-email">{user?.email ?? 'none'}</div>
      <div data-testid="error">{error ?? 'none'}</div>
      <div data-testid="authenticated">{String(isAuthenticated)}</div>
      <button onClick={handleLogin}>Log In</button>
      <button onClick={handlePasskeyLogin}>Passkey</button>
      <button onClick={handleRegister}>Register</button>
    </div>
  );
}

function renderWithProvider(children: ReactNode) {
  return render(<AuthProvider>{children}</AuthProvider>);
}

describe('AuthProvider', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    unauthorizedHandler = null;
    mockedApi.getLatestRequestId.mockReturnValue(0);
    mockedApi.onUnauthorized.mockImplementation((callback: (requestId: number) => void) => {
      unauthorizedHandler = callback;
      return () => {
        if (unauthorizedHandler === callback) {
          unauthorizedHandler = null;
        }
      };
    });
  });

  it('hydrates the authenticated user on mount', async () => {
    const user: User = { id: 'user-1', email: 'ada@example.com' };
    mockedApi.getMe.mockResolvedValue(user);

    renderWithProvider(<AuthStateHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent(user.email);
    });
    expect(screen.getByTestId('loading')).toHaveTextContent('false');
    expect(screen.getByTestId('authenticated')).toHaveTextContent('true');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });

  it('falls back to an anonymous state when bootstrap auth fails', async () => {
    mockedApi.getMe.mockRejectedValue(new Error('missing session'));

    renderWithProvider(<AuthStateHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('loading')).toHaveTextContent('false');
    });
    expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    expect(screen.getByTestId('authenticated')).toHaveTextContent('false');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });

  it('updates the session state after a successful login', async () => {
    mockedApi.getMe.mockRejectedValue(new Error('missing session'));
    mockedApi.login.mockResolvedValue({ id: 'user-2', email: 'ada@example.com' });
    const user = userEvent.setup();

    renderWithProvider(<AuthActionHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    });

    await user.click(screen.getByRole('button', { name: 'Log In' }));

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('ada@example.com');
    });
    expect(mockedApi.login).toHaveBeenCalledWith('ada@example.com', 'secret123');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });

  it('updates the session state after a successful passkey login', async () => {
    const sessionUser: User = { id: 'user-3', email: 'grace@example.com' };
    const optionsJSON: PublicKeyCredentialRequestOptionsJSON = {
      challenge: 'challenge',
      rpId: 'localhost',
      userVerification: 'required',
    };
    const credentialJSON: AuthenticationResponseJSON = {
      id: 'credential-id',
      rawId: 'credential-id',
      response: {
        authenticatorData: 'authenticator-data',
        clientDataJSON: 'client-data',
        signature: 'signature',
        userHandle: 'user-handle',
      },
      clientExtensionResults: {},
      type: 'public-key',
    };
    mockedApi.getMe.mockRejectedValue(new Error('missing session'));
    mockedApi.beginPasskeyLogin.mockResolvedValue({ ceremonyId: 'tab-a', options: optionsJSON });
    mockedStartAuthentication.mockResolvedValue(credentialJSON);
    mockedApi.finishPasskeyLogin.mockResolvedValue(sessionUser);
    const user = userEvent.setup();

    renderWithProvider(<AuthActionHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    });

    await user.click(screen.getByRole('button', { name: 'Passkey' }));

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent(sessionUser.email);
    });
    expect(mockedApi.beginPasskeyLogin).toHaveBeenCalledOnce();
    expect(mockedStartAuthentication).toHaveBeenCalledWith({ optionsJSON });
    expect(mockedApi.finishPasskeyLogin).toHaveBeenCalledWith('tab-a', credentialJSON);
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });

  it('clears the authenticated session after an unauthorized API signal', async () => {
    const user: User = { id: 'user-1', email: 'ada@example.com' };
    mockedApi.getMe.mockResolvedValue(user);

    renderWithProvider(<AuthStateHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('authenticated')).toHaveTextContent('true');
    });

    if (!unauthorizedHandler) {
      throw new Error('expected unauthorized handler registration');
    }

    act(() => {
      unauthorizedHandler?.(1);
    });

    await waitFor(() => {
      expect(screen.getByTestId('authenticated')).toHaveTextContent('false');
    });
    expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });

  it('keeps the user anonymous after a successful registration', async () => {
    mockedApi.getMe.mockRejectedValue(new Error('missing session'));
    mockedApi.register.mockResolvedValue(undefined);
    const user = userEvent.setup();

    renderWithProvider(<AuthActionHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    });

    await user.click(screen.getByRole('button', { name: 'Register' }));

    await waitFor(() => {
      expect(screen.getByTestId('authenticated')).toHaveTextContent('false');
    });
    expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
    expect(mockedApi.getMe).toHaveBeenCalledTimes(1);
  });

  it('exposes hard registration failures through the auth error state', async () => {
    mockedApi.getMe.mockRejectedValue(new Error('missing session'));
    mockedApi.register.mockRejectedValue(new Error('Password must be 72 bytes or fewer'));
    const user = userEvent.setup();

    renderWithProvider(<AuthActionHarness />);

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('none');
    });

    await user.click(screen.getByRole('button', { name: 'Register' }));

    await waitFor(() => {
      expect(screen.getByTestId('error')).toHaveTextContent('Password must be 72 bytes or fewer');
    });
    expect(mockedApi.register).toHaveBeenCalledWith('grace@example.com', 'secret123');
  });

  it('ignores stale bootstrap auth failures after a successful login', async () => {
    const bootstrapRequest = deferred<User>();
    const user = userEvent.setup();

    mockedApi.getMe.mockReturnValue(bootstrapRequest.promise);
    mockedApi.login.mockResolvedValue({ id: 'user-2', email: 'ada@example.com' });
    mockedApi.getLatestRequestId.mockReturnValue(2);

    renderWithProvider(<AuthActionHarness />);

    await user.click(screen.getByRole('button', { name: 'Log In' }));

    await waitFor(() => {
      expect(screen.getByTestId('user-email')).toHaveTextContent('ada@example.com');
    });

    act(() => {
      unauthorizedHandler?.(1);
    });
    bootstrapRequest.reject(new Error('expired session'));

    await act(async () => {
      await Promise.resolve();
    });

    expect(screen.getByTestId('user-email')).toHaveTextContent('ada@example.com');
    expect(screen.getByTestId('authenticated')).toHaveTextContent('true');
    expect(screen.getByTestId('error')).toHaveTextContent('none');
  });
});
