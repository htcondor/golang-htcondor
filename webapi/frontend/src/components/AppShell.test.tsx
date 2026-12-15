import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Session } from '@/lib/api';

const me = vi.fn();
const replace = vi.fn();
let pathname = '/placement';
let search = '';
vi.mock('next/navigation', () => ({
  usePathname: () => pathname,
  useRouter: () => ({ replace, push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(search),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, auth: { ...actual.api.auth, me: (...a: unknown[]) => me(...a) } } };
});

const placementOnly: Session = {
  authenticated: true,
  is_admin: false,
  placement_only: true,
  placement: { identity: 'zoe@uni.example', display_name: 'Zoe Q' },
};

async function renderShell() {
  const { AppShell } = await import('./AppShell');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <AppShell>
        <p>page body</p>
      </AppShell>
    </QueryClientProvider>,
  );
}

describe('AppShell for a placement-only session', () => {
  beforeEach(() => {
    me.mockReset();
    replace.mockReset();
  });

  it('renders the placement page without the access point navigation', async () => {
    pathname = '/placement';
    me.mockResolvedValue(placementOnly);
    await renderShell();
    expect(await screen.findByText('page body')).toBeInTheDocument();
    expect(screen.getByText('Zoe Q')).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Jobs' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Sign out' })).toBeInTheDocument();
  });

  it('sends any other page to /access', async () => {
    pathname = '/jobs';
    me.mockResolvedValue(placementOnly);
    await renderShell();
    await waitFor(() => expect(replace).toHaveBeenCalledWith('/access'));
    expect(screen.queryByText('page body')).not.toBeInTheDocument();
  });

  it('renders the access page in the reduced frame', async () => {
    pathname = '/access';
    me.mockResolvedValue(placementOnly);
    await renderShell();
    expect(await screen.findByText('page body')).toBeInTheDocument();
    expect(replace).not.toHaveBeenCalled();
  });

  it('shows provisional access ending within 14 days on every page', async () => {
    pathname = '/jobs';
    const soon = new Date(Date.now() + 5 * 24 * 60 * 60 * 1000).toISOString();
    me.mockResolvedValue({
      authenticated: true, is_admin: false, username: 'alice',
      access: [{ group: 'access:provisional', provisional: true, expires_at: soon }],
    });
    await renderShell();
    expect(await screen.findByText(/Your provisional access ends on/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'What this means' })).toHaveAttribute('href', '/access');
  });

  it('does not show provisional access ending later', async () => {
    pathname = '/jobs';
    const later = new Date(Date.now() + 40 * 24 * 60 * 60 * 1000).toISOString();
    me.mockResolvedValue({
      authenticated: true, is_admin: false, username: 'alice',
      access: [{ group: 'access:provisional', provisional: true, expires_at: later }],
    });
    await renderShell();
    expect(await screen.findByText('page body')).toBeInTheDocument();
    expect(screen.queryByText(/Your provisional access ends on/)).not.toBeInTheDocument();
  });

  it('offers the placement page to an ordinary session that can use it', async () => {
    pathname = '/jobs';
    me.mockResolvedValue({ authenticated: true, is_admin: false, username: 'alice', placement: { identity: 'a@idp' } });
    await renderShell();
    expect(await screen.findByRole('link', { name: 'Placement token' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Jobs' })).toBeInTheDocument();
    expect(replace).not.toHaveBeenCalled();
  });

  it('does not offer the placement page when this access point has no placementd', async () => {
    // The server leaves placement out of the session when it has no
    // placementd of its own, even for a session with a placement identity.
    pathname = '/jobs';
    me.mockResolvedValue({ authenticated: true, is_admin: false, username: 'alice' });
    await renderShell();
    expect(await screen.findByRole('link', { name: 'Jobs' })).toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Placement token' })).not.toBeInTheDocument();
  });
});

// Documentation is public. Without that the shell bounces a reader with
// no session to the identity provider, and -- less visibly -- the
// exported page carries no content at all, because the shell renders
// nothing until it knows whether anybody is signed in.
describe('AppShell on a documentation page', () => {
  beforeEach(() => {
    me.mockReset();
    replace.mockReset();
  });

  it('renders the page for a reader with no session', async () => {
    pathname = '/docs/user/jobs';
    me.mockResolvedValue({ authenticated: false });
    await renderShell();
    expect(await screen.findByText('page body')).toBeInTheDocument();
  });

  it('still keeps an unauthenticated reader off the rest of the console', async () => {
    pathname = '/jobs';
    me.mockResolvedValue({ authenticated: false });
    await renderShell();
    await waitFor(() => expect(screen.queryByText('page body')).not.toBeInTheDocument());
  });
});

// A session page opened full-window drops the console's navigation but
// not its warnings.
describe('AppShell around a full-window session page', () => {
  const armed = {
    authenticated: true,
    is_admin: true,
    username: 'admin',
    superuser_allowed: true,
    superuser_active: true,
    superuser_expires_at: new Date(Date.now() + 600_000).toISOString(),
  };

  beforeEach(() => {
    me.mockReset();
    replace.mockReset();
    pathname = '/interactive/terminal/1234.0';
  });
  afterEach(() => {
    search = '';
  });

  it('shows the superuser banner in the console', async () => {
    search = '';
    me.mockResolvedValue(armed);
    await renderShell();
    await screen.findByText('page body');
    expect(screen.getByRole('alert')).toHaveTextContent(/Superuser mode/i);
  });

  it('shows the superuser banner full-window too, without the navigation', async () => {
    search = 'frame=full';
    me.mockResolvedValue(armed);
    await renderShell();
    await screen.findByText('page body');
    expect(screen.getByRole('alert')).toHaveTextContent(/Superuser mode/i);
    expect(screen.queryByRole('link', { name: 'Jobs' })).not.toBeInTheDocument();
  });

  it('shows nothing above the session when no mode is armed', async () => {
    search = 'frame=full';
    me.mockResolvedValue({ authenticated: true, is_admin: false, username: 'alice' });
    await renderShell();
    await screen.findByText('page body');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(screen.queryByRole('link', { name: 'Jobs' })).not.toBeInTheDocument();
  });
});
