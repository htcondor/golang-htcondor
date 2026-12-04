import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { Session } from '@/lib/api';

const me = vi.fn();
vi.mock('next/navigation', () => ({
  usePathname: () => '/',
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, auth: { ...actual.api.auth, me: () => me() } } };
});

async function renderShell(session: Session) {
  me.mockReset();
  me.mockResolvedValue(session);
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

const base: Session = { authenticated: true, is_admin: false, username: 'zoe' };

// The Annexes item is there only when the server offers the page to
// this session: annexes on, or site agents this person may enroll.
describe('the Annexes item in the sidebar', () => {
  it('is offered with annexes on', async () => {
    await renderShell({ ...base, annexes: true });
    await waitFor(() => expect(screen.getByRole('link', { name: 'Annexes' })).toHaveAttribute('href', '/annexes'));
  });

  it('is offered with only site agents', async () => {
    await renderShell({ ...base, site_agent_install_url: 'https://ap.example.edu/agent/install.sh' });
    await waitFor(() => expect(screen.getByRole('link', { name: 'Annexes' })).toBeTruthy());
  });

  it('is not offered otherwise, nor by a server too old to say', async () => {
    await renderShell(base);
    await waitFor(() => expect(screen.getByText('Jobs')).toBeTruthy());
    expect(screen.queryByRole('link', { name: 'Annexes' })).toBeNull();
  });
});
