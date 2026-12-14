import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { Session } from '@/lib/api';

const me = vi.fn();
const pendingRequests = vi.fn();
vi.mock('next/navigation', () => ({
  usePathname: () => '/',
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, auth: { ...actual.api.auth, me: () => me() } } };
});
vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: { ...actual.placementAdmin, pendingRequests: () => pendingRequests() },
  };
});

async function renderShell(session: Session) {
  me.mockReset();
  me.mockResolvedValue(session);
  pendingRequests.mockReset();
  pendingRequests.mockResolvedValue(0);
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

const admin: Session = { authenticated: true, is_admin: true, username: 'root' };

// The admin Placement item goes when the server has placement turned
// off (HTTP_API_PLACEMENT_DISABLE), and so does its badge's request.
describe('the admin Placement item in the sidebar', () => {
  it('is offered by default', async () => {
    await renderShell(admin);
    await waitFor(() =>
      expect(screen.getByRole('link', { name: 'Placement' })).toHaveAttribute('href', '/admin/placement'),
    );
    await waitFor(() => expect(pendingRequests).toHaveBeenCalled());
  });

  it('is not offered with placement turned off', async () => {
    await renderShell({ ...admin, placement_disabled: true });
    await waitFor(() => expect(screen.getByRole('link', { name: 'OAuth2 Clients' })).toBeTruthy());
    expect(screen.queryByRole('link', { name: 'Placement' })).toBeNull();
    expect(pendingRequests).not.toHaveBeenCalled();
  });
});

// Projects are offered when they live on the records.
describe('the Projects item in the sidebar', () => {
  it('is offered with the records as the account directory', async () => {
    await renderShell({ authenticated: true, is_admin: false, username: 'alice', account_directory: 'records' });
    expect(await screen.findByRole('link', { name: 'Projects' })).toBeTruthy();
  });

  it('is not offered with the placementd as the account directory', async () => {
    await renderShell({ authenticated: true, is_admin: false, username: 'alice', account_directory: 'placementd' });
    await screen.findByText('page body');
    expect(screen.queryByRole('link', { name: 'Projects' })).toBeNull();
  });
});
