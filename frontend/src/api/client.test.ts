import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AuthenticationResponseJSON } from '@simplewebauthn/browser';
import { finishPasskeyLogin, getDecks, login, logout, onUnauthorized } from './client';

describe('api client', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('returns undefined for successful empty responses', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(
      new Response('', { status: 200, headers: { 'Content-Type': 'text/plain' } }),
    ));

    await expect(logout()).resolves.toBeUndefined();
  });

  it('parses successful JSON responses', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(
      new Response('[]', { status: 200, headers: { 'Content-Type': 'application/json' } }),
    ));

    await expect(getDecks()).resolves.toEqual([]);
  });

  it('notifies subscribers when a protected request is unauthorized', async () => {
    const onSessionExpired = vi.fn();
    const unsubscribe = onUnauthorized(onSessionExpired);
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(
      new Response('Unauthorized', { status: 401, statusText: 'Unauthorized' }),
    ));

    try {
      await expect(getDecks()).rejects.toMatchObject({ status: 401 });

      expect(onSessionExpired).toHaveBeenCalledWith(expect.any(Number));
    } finally {
      unsubscribe();
    }
  });

  it('does not notify subscribers when password login credentials are rejected', async () => {
    const onSessionExpired = vi.fn();
    const unsubscribe = onUnauthorized(onSessionExpired);
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(
      new Response('Invalid credentials', { status: 401, statusText: 'Unauthorized' }),
    ));

    try {
      await expect(login('ada@example.com', 'wrong-password')).rejects.toMatchObject({ status: 401 });

      expect(onSessionExpired).not.toHaveBeenCalled();
    } finally {
      unsubscribe();
    }
  });

  it('does not notify subscribers when passkey login verification is rejected', async () => {
    const onSessionExpired = vi.fn();
    const unsubscribe = onUnauthorized(onSessionExpired);
    const credential: AuthenticationResponseJSON = {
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
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(
      new Response('Invalid passkey', { status: 401, statusText: 'Unauthorized' }),
    ));

    try {
      await expect(finishPasskeyLogin('tab-a', credential)).rejects.toMatchObject({ status: 401 });
      expect(fetch).toHaveBeenCalledWith(expect.any(String), expect.objectContaining({
        headers: expect.objectContaining({ 'X-Passkey-Ceremony': 'tab-a' }),
      }));

      expect(onSessionExpired).not.toHaveBeenCalled();
    } finally {
      unsubscribe();
    }
  });
});
