import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const me = vi.fn();
const list = vi.fn();
const setSuspended = vi.fn();
const retire = vi.fn();
const genericAccounts = vi.fn();
const markCleaned = vi.fn();
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, auth: { ...actual.api.auth, me: () => me() } } };
});
vi.mock('@/lib/adminUsers', () => ({
  usersApi: {
    list: () => list(),
    setSuspended: (...a: unknown[]) => setSuspended(...a),
    retire: (...a: unknown[]) => retire(...a),
    genericAccounts: () => genericAccounts(),
    markCleaned: (...a: unknown[]) => markCleaned(...a),
  },
}));
vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      pendingRequests: () => Promise.resolve(2),
      requests: () => Promise.resolve({ requests: [], pending: 0, can_approve: true, directory: 'records' }),
    },
  };
});

const { default: UsersPage } = await import('./page');

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <UsersPage />
    </QueryClientProvider>,
  );
}

describe('the Users page', () => {
  beforeEach(() => vi.clearAllMocks());

  it('lists users on the records and suspends, retires and releases', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'records' });
    list.mockResolvedValue([
      {
        name: 'u@ap.example',
        found: true,
        enabled: true,
        os_user: 'gen01',
        generic: true,
        identities: ['u@uni.example'],
        created_at: '2026-12-01T00:00:00Z',
        created_by: 'lead:lab:lena@ap.example',
        approved_by: 'lead:lab:lena@ap.example',
      },
    ]);
    setSuspended.mockResolvedValue({});
    retire.mockResolvedValue({ pending: false, quarantined: true });
    genericAccounts.mockResolvedValue({ pool: { size: 3, free: 1, quarantined: 1 }, quarantine: [{ os_user: 'gen02', account: 'old@ap.example', retired_at: '2026-12-01T00:00:00Z' }] });
    markCleaned.mockResolvedValue(undefined);
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Users' }));
    expect(await screen.findByText('(generic)')).toBeTruthy();
    expect(screen.getByTestId('user-created-u@ap.example').textContent).toContain('approved by lead:lab:lena@ap.example');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend' }));
    await waitFor(() => expect(setSuspended).toHaveBeenCalledWith('u@ap.example', true));
    fireEvent.click(screen.getByRole('button', { name: 'Retire' }));
    await waitFor(() => expect(retire).toHaveBeenCalledWith('u@ap.example'));
    fireEvent.click(screen.getByRole('tab', { name: 'Generic accounts' }));
    expect(await screen.findByText(/1 of 3 generic accounts are free/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Mark cleaned' }));
    await waitFor(() => expect(markCleaned).toHaveBeenCalledWith('gen02'));
  });

  it('offers only requests with the placementd as the directory', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'placementd' });
    renderPage();
    expect(await screen.findByText(/manage them on the Placement tokens page/)).toBeTruthy();
    expect(screen.queryByRole('tab', { name: 'Users' })).toBeNull();
    expect(list).not.toHaveBeenCalled();
  });
});
