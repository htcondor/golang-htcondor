import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Session } from '@/lib/api';

const me = vi.fn();
const queueCount = vi.fn();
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
  return { ...actual, placementAdmin: { ...actual.placementAdmin, pendingRequests: () => Promise.resolve(0) } };
});
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return { ...actual, projectsApi: { ...actual.projectsApi, queueCount: () => queueCount() } };
});

async function renderShell(session: Session) {
  me.mockResolvedValue(session);
  const { AppShell } = await import('./AppShell');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <AppShell>
        <p>page body</p>
      </AppShell>
    </QueryClientProvider>,
  );
}

const records = { authenticated: true, account_directory: 'records' } as const;
const admin: Session = { ...records, is_admin: true, username: 'root' };
const lead: Session = { ...records, is_admin: false, username: 'lena', project_lead_of: ['lab'] };

// The badge beside Projects counts the requests the session may approve.
describe('the Projects badge in the sidebar', () => {
  beforeEach(() => {
    me.mockReset();
    queueCount.mockReset();
    queueCount.mockResolvedValue(0);
  });

  it.each([
    ['an administrator', admin],
    ['a project lead', lead],
  ])('counts the requests waiting for %s', async (_who, session) => {
    queueCount.mockResolvedValue(7);
    await renderShell(session);
    const badge = await screen.findByLabelText('7 project requests waiting');
    expect(badge.closest('a')).toHaveAttribute('href', '/projects');
  });

  it('is hidden when none wait', async () => {
    await renderShell(admin);
    await waitFor(() => expect(queueCount).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByRole('link', { name: 'Projects' })).toBeTruthy());
    expect(screen.queryByLabelText(/project requests waiting/)).toBeNull();
  });

  it.each([
    ['someone who leads no project', { ...lead, project_lead_of: undefined } as Session],
    ['an administrator without projects on the records', { ...admin, account_directory: 'placementd' } as Session],
  ])('is not asked for by %s', async (_who, session) => {
    queueCount.mockResolvedValue(7);
    await renderShell(session);
    expect(await screen.findByRole('link', { name: 'Jobs' })).toBeTruthy();
    expect(queueCount).not.toHaveBeenCalled();
    expect(screen.queryByLabelText(/project requests waiting/)).toBeNull();
  });
});
