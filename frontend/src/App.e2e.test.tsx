import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { browserSupportsWebAuthn, startAuthentication } from '@simplewebauthn/browser';
import App from './App';
import { disableDemoMode, enableDemoMode } from './demo/demoApi';
import { createMockApiServer } from './test/mockApiServer';
import type { CardWithState, Deck, User } from './types';

vi.mock('@simplewebauthn/browser', { spy: true });

describe('App end-to-end flows', () => {
  let restoreServer: (() => void) | undefined;

  afterEach(() => {
    restoreServer?.();
    restoreServer = undefined;
    disableDemoMode();
    window.history.replaceState({}, '', '/');
  });

  it('keeps login mounted and shows a rejected passkey prompt', async () => {
    const server = createMockApiServer();
    restoreServer = server.restore;
    const fetch = window.fetch;
    const request = vi.spyOn(window, 'fetch').mockImplementation((input, init) =>
      String(input).endsWith('/passkeys/login/options')
        ? Promise.resolve(Response.json({ ceremonyId: 'tab-a', options: { challenge: '1234' } }))
        : fetch(input, init));
    let cancel!: (reason: Error) => void;
    const prompt = vi.mocked(startAuthentication).mockImplementation(() =>
      new Promise((_, reject) => { cancel = reject; }));
    try {
      window.history.replaceState({}, '', '/login');
      render(<App />);
      const button = await screen.findByRole('button', { name: 'Sign in with passkey' });
      await userEvent.click(button);
      await waitFor(() => expect(prompt).toHaveBeenCalledOnce());
      expect(button).toBeDisabled();
      cancel(new Error('Passkey prompt cancelled'));
      expect(await screen.findByRole('alert')).toHaveTextContent('Passkey prompt cancelled');
      expect(button).toBeEnabled();
    } finally {
      prompt.mockRestore();
      request.mockRestore();
    }
  });

  it('requires a correct current password before starting enrollment', async () => {
    const currentUser = { id: 'user-a', email: 'ada@example.com' };
    const server = createMockApiServer({
      currentUser, users: [{ user: currentUser, password: 'correct-password' }],
    });
    restoreServer = server.restore;
    const fetch = window.fetch;
    const begin = vi.fn(() => Promise.resolve(new Response('Enrollment started', { status: 503 })));
    const request = vi.spyOn(window, 'fetch').mockImplementation((input, init) => {
      if (String(input).endsWith('/passkeys/register/options')) return begin();
      if (String(input).endsWith('/auth/passkeys')) return Promise.resolve(Response.json([]));
      return fetch(input, init);
    });
    vi.mocked(browserSupportsWebAuthn).mockReturnValue(true);
    try {
      window.history.replaceState({}, '', '/account');
      render(<App />);
      const password = await screen.findByLabelText('Confirm your password to add a passkey');
      const add = screen.getByRole('button', { name: 'Add passkey' });
      const user = userEvent.setup();
      await user.type(password, 'wrong-password');
      await user.click(add);
      expect(await screen.findByRole('alert')).toHaveTextContent('Invalid credentials');
      expect(begin).not.toHaveBeenCalled();
      await user.type(password, 'correct-password');
      await user.click(add);
      await waitFor(() => expect(begin).toHaveBeenCalledOnce());
    } finally {
      vi.mocked(browserSupportsWebAuthn).mockRestore();
      request.mockRestore();
    }
  });

  it('supports registering, logging in, creating a deck, and adding a card', async () => {
    const server = createMockApiServer();
    restoreServer = server.restore;

    window.history.replaceState({}, '', '/register');

    const user = userEvent.setup();
    render(<App />);

    expect(screen.getByRole('link', { name: 'Skip to content' })).toHaveAttribute('href', '#main-content');
    await screen.findByRole('heading', { name: 'Register' });

    await user.type(screen.getByLabelText('Email'), 'ada@example.com');
    await user.type(screen.getByLabelText('Password'), 'password123');
    await user.type(screen.getByLabelText('Confirm Password'), 'password123');
    await user.click(screen.getByRole('button', { name: 'Register' }));

    await screen.findByRole('heading', { name: 'Login' });
    expect(screen.getByText('If the email is available, a verification email has been sent.')).toBeInTheDocument();

    await user.type(screen.getByLabelText('Email'), 'ada@example.com');
    await user.type(screen.getByLabelText('Password'), 'password123');
    await user.click(screen.getByRole('button', { name: 'Login' }));

    await screen.findByRole('heading', { name: 'My Decks' });
    expect(screen.getByText('ada@example.com')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'New Deck' }));
    await user.type(screen.getByLabelText('Name'), 'Biology');
    await user.type(screen.getByLabelText('Description'), 'Cells and memory');
    await user.click(screen.getByRole('button', { name: 'Create Deck' }));

    await screen.findByText('Biology');
    await user.click(screen.getByRole('link', { name: 'Edit' }));

    await screen.findByRole('heading', { name: 'Biology' });
    await user.click(screen.getByRole('button', { name: 'Add Card' }));

    await user.type(screen.getByLabelText('Front'), 'What is FSRS?');
    await user.type(screen.getByLabelText('Back'), 'A spaced repetition scheduler.');
    await user.click(screen.getByRole('button', { name: 'Add Card' }));

    await waitFor(() => {
      expect(screen.getByRole('tab', { name: 'Cards (1)' })).toBeInTheDocument();
    });
    expect(screen.getByText('What is FSRS?')).toBeInTheDocument();
  });

  it('supports completing a study session for an authenticated user', async () => {
    const currentUser: User = {
      id: 'user-1',
      email: 'grace@example.com',
    };
    const deck: Deck = {
      id: 'deck-1',
      user_id: currentUser.id,
      name: 'Biology',
      description: 'Cells and memory',
      fuzz_enabled: false,
      new_card_front_template: '',
      new_card_back_template: '',
      created_at: '2026-04-16T00:00:00Z',
    };
    const dueCard: CardWithState = {
      id: 'card-1',
      deck_id: deck.id,
      front: 'What is spaced repetition?',
      back: 'Timed recall for memory retention.',
      link: 'https://example.com/guide',
      created_at: '2026-04-16T00:00:00Z',
      tags: [],
    };

    const server = createMockApiServer({
      currentUser,
      users: [{ user: currentUser, password: 'password123' }],
      decks: [deck],
      cardsByDeck: {
        [deck.id]: [dueCard],
      },
    });
    restoreServer = server.restore;

    window.history.replaceState({}, '', `/study/${deck.id}`);

    const user = userEvent.setup();
    render(<App />);

    await screen.findByText('What is spaced repetition?');
    await user.click(screen.getByRole('button', { name: /show answer/i }));

    expect(screen.getByText('Timed recall for memory retention.')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Open Link' })).toHaveAttribute('href', 'https://example.com/guide');

    await user.click(screen.getByRole('button', { name: /good/i }));

    await screen.findByRole('heading', { name: 'Session Complete!' });
    expect(screen.getByText("You've reviewed all due cards.")).toBeInTheDocument();
  });

  it('renders the about page without requiring authentication', async () => {
    const server = createMockApiServer();
    restoreServer = server.restore;

    window.history.replaceState({}, '', '/about');

    render(<App />);

    await screen.findByRole('heading', { name: 'Learn Smarter, Not Harder' });
    expect(screen.getByText(/What is Spaced Repetition/i)).toBeInTheDocument();
    expect(screen.getByText(/helps you memorize anything efficiently/i)).toBeInTheDocument();
  });

  it('does not treat restored demo mode as a real account session', async () => {
    enableDemoMode();
    window.history.replaceState({}, '', '/account');

    render(<App />);

    await screen.findByRole('heading', { name: 'My Decks' });
    expect(screen.getByText('Demo Mode')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Account' })).not.toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Account' })).not.toBeInTheDocument();
  });

  it('supports requesting a password reset from the login page', async () => {
    const server = createMockApiServer();
    restoreServer = server.restore;

    window.history.replaceState({}, '', '/login');

    const user = userEvent.setup();
    render(<App />);

    await screen.findByRole('heading', { name: 'Login' });

    await user.click(screen.getByRole('link', { name: 'Forgot your password?' }));

    await screen.findByRole('heading', { name: 'Forgot Password' });
    await user.type(screen.getByLabelText('Email'), 'ada@example.com');
    await user.click(screen.getByRole('button', { name: 'Send Reset Link' }));

    expect(await screen.findByText('If the account exists, a password reset email has been sent.')).toBeInTheDocument();
  });
});
