import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { ApiError } from '@/lib/api';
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
    const confirmSpy = vi.spyOn(window, 'confirm');
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Users' }));
    expect(await screen.findByText('(generic)')).toBeTruthy();
    expect(screen.getByTestId('user-created-u@ap.example').textContent).toContain('approved by lead:lab:lena@ap.example');

    // Suspend asks first, and sends the reason given.
    fireEvent.click(screen.getByRole('button', { name: 'Suspend' }));
    let dialog = screen.getByRole('dialog', { name: 'Suspend u@ap.example' });
    expect(setSuspended).not.toHaveBeenCalled();
    fireEvent.change(within(dialog).getByLabelText('Reason'), { target: { value: 'spam' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Suspend' }));
    await waitFor(() => expect(setSuspended).toHaveBeenCalledWith('u@ap.example', true, 'spam'));

    // Retire says what happens and runs only on its confirm button.
    fireEvent.click(screen.getByRole('button', { name: 'Retire' }));
    dialog = screen.getByRole('dialog', { name: 'Retire u@ap.example' });
    expect(dialog.textContent).toContain('record is deleted');
    expect(dialog.textContent).toContain('gen01 goes into quarantine');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(retire).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Retire' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Retire' }));
    await waitFor(() => expect(retire).toHaveBeenCalledWith('u@ap.example'));
    expect(confirmSpy).not.toHaveBeenCalled();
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

  it('suspends without a reason when none is given', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'records' });
    list.mockResolvedValue([{ name: 'u@ap.example', found: true, enabled: true }]);
    setSuspended.mockResolvedValue({});
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Users' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Suspend' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Suspend' }));
    await waitFor(() => expect(setSuspended).toHaveBeenCalledWith('u@ap.example', true, undefined));
  });

  it('sorts the users by any column', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'records' });
    list.mockResolvedValue([
      { name: 'b@ap.example', found: true, enabled: true, os_user: 'zz', created_at: '2026-01-05T00:00:00Z', created_by: 'x' },
      { name: 'a@ap.example', found: true, enabled: false, os_user: 'mm', created_at: '2026-03-01T00:00:00Z', created_by: 'x' },
      { name: 'c@ap.example', found: true, enabled: true, os_user: 'aa', created_at: '2025-12-01T00:00:00Z', created_by: 'x' },
    ]);
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Users' }));
    await screen.findByTestId('user-a@ap.example');
    const order = () => screen.getAllByTestId(/^user-[abc]@/).map((r) => r.getAttribute('data-testid')?.slice(5, 6));
    expect(order()).toEqual(['a', 'b', 'c']);
    fireEvent.click(screen.getByRole('button', { name: /OS account/ }));
    expect(order()).toEqual(['c', 'a', 'b']);
    fireEvent.click(screen.getByRole('button', { name: /Created/ }));
    expect(order()).toEqual(['c', 'b', 'a']);
    fireEvent.click(screen.getByRole('button', { name: /Created/ }));
    expect(order()).toEqual(['a', 'b', 'c']);
    fireEvent.click(screen.getByRole('button', { name: /State/ }));
    expect(order()[0]).toBe('a');
    expect(screen.getByRole('columnheader', { name: /State/ })).toHaveAttribute('aria-sort', 'ascending');
    fireEvent.click(screen.getByRole('button', { name: /State/ }));
    expect(order()[2]).toBe('a');
  });

  it('says so when no generic account pool is set up', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'records' });
    list.mockResolvedValue([]);
    genericAccounts.mockRejectedValue(new ApiError(503, 'no generic account pool is configured (HTTP_API_GENERIC_OS_USERS)'));
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Generic accounts' }));
    expect(await screen.findByText('Generic accounts are not set up on this access point.')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Generic accounts' })).toHaveAttribute('href', '/docs/operator/accounts#generic-accounts');
    expect(screen.queryByText(/HTTP_API_GENERIC_OS_USERS/)).toBeNull();
  });

  it('shows any other generic accounts error as it is', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: true, username: 'root', account_directory: 'records' });
    list.mockResolvedValue([]);
    genericAccounts.mockRejectedValue(new ApiError(502, 'Could not read the pool: boom'));
    renderPage();
    fireEvent.click(await screen.findByRole('tab', { name: 'Generic accounts' }));
    expect(await screen.findByText('Could not read the pool: boom')).toBeTruthy();
  });
});
