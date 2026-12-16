import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AccessRequest, RecordsProposal } from '@/lib/placementAdmin';

const requests = vi.fn();
const requestProposal = vi.fn();
const approveRecordsRequest = vi.fn();
const list = vi.fn();

vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      requests: (...a: unknown[]) => requests(...a),
      requestProposal: (...a: unknown[]) => requestProposal(...a),
      approveRecordsRequest: (...a: unknown[]) => approveRecordsRequest(...a),
      list: (...a: unknown[]) => list(...a),
    },
  };
});

const { PlacementAdminError } = await import('@/lib/placementAdmin');
const { Requests } = await import('./Requests');

const zoe: AccessRequest = {
  id: 3,
  identity: 'zoe@uni.example',
  projects: ['physics'],
  status: 'pending',
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
};

function proposal(over: Partial<RecordsProposal> = {}): RecordsProposal {
  const day = 24 * 60 * 60 * 1000;
  return {
    account: 'zoe@ap.example',
    os_user: 'pool',
    existing_account: false,
    pool: { size: 3, free: 2, free_names: ['gen02', 'gen03'], quarantined: 0 },
    provisional_expires_at: new Date(Date.now() + 30 * day).toISOString(),
    provisional_max_expires_at: new Date(Date.now() + 90 * day).toISOString(),
    provisional_group: 'access:provisional',
    ...over,
  };
}

function renderRequests() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <Requests />
    </QueryClientProvider>,
  );
}

describe('approving on the records', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    requests.mockResolvedValue({ requests: [zoe], pending: 1, can_approve: true, directory: 'records' });
  });

  it('does not ask the placementd for its directory', async () => {
    requestProposal.mockResolvedValue(proposal());
    renderRequests();
    await screen.findByText('zoe@uni.example');
    expect(list).not.toHaveBeenCalled();
  });

  it('assigns from the pool by default, with the provisional expiry', async () => {
    requestProposal.mockResolvedValue(proposal());
    approveRecordsRequest.mockResolvedValue({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    expect(await screen.findByText(/2 of 3 free/)).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    const [id, input] = approveRecordsRequest.mock.calls[0];
    expect(id).toBe(3);
    expect(input.account).toBe('zoe@ap.example');
    expect(input.os_user).toBe('pool');
    expect(input.projects).toEqual(['physics']);
    const days = (Date.parse(input.expires_at) - Date.now()) / (24 * 60 * 60 * 1000);
    expect(Math.round(days)).toBe(30);
  });

  it('offers the site account first and a specific free account', async () => {
    requestProposal.mockResolvedValue(proposal({ site_account: 'zoe', os_user: 'zoe' }));
    approveRecordsRequest.mockResolvedValue({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    await screen.findAllByText(/The account the site maps them to/);
    fireEvent.change(screen.getByLabelText('Generic account'), { target: { value: 'gen03' } });
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    expect(approveRecordsRequest.mock.calls[0][1].os_user).toBe('gen03');
  });

  // With no pool and no site account, the administrator names the Unix
  // account: one box, no choice, and no approval until it is filled in.
  it('approves only once a Unix account is named', async () => {
    requestProposal.mockResolvedValue(proposal({ pool: undefined, os_user: '' }));
    approveRecordsRequest.mockResolvedValue({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    const box = await screen.findByLabelText('Unix account jobs run as');
    expect(screen.getByText('No generic account pool is configured so the account must be manually assigned.')).toBeInTheDocument();
    expect(screen.queryByRole('radio')).toBeNull();
    const approve = screen.getAllByRole('button', { name: 'Approve' }).at(-1)!;
    expect(approve).toBeDisabled();
    fireEvent.change(box, { target: { value: 'zoe' } });
    expect(approve).toBeEnabled();
    fireEvent.click(approve);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    const input = approveRecordsRequest.mock.calls[0][1];
    expect(input.os_user).toBe('zoe');
    expect(input).not.toHaveProperty('os_user_verified');
  });

  it('asks to confirm attaching to an existing account', async () => {
    requestProposal.mockResolvedValue(proposal());
    approveRecordsRequest.mockRejectedValueOnce(
      new PlacementAdminError(409, 'The account zoe@ap.example already exists.', { account_exists: true }),
    );
    approveRecordsRequest.mockResolvedValueOnce({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    await screen.findByText(/2 of 3 free/);
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    const box = await screen.findByRole('checkbox');
    fireEvent.click(box);
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalledTimes(2));
    expect(approveRecordsRequest.mock.calls[1][1].attach_to_existing).toBe(true);
  });

  it('asks for no expiration when attaching to an account that keeps its access', async () => {
    requestProposal.mockResolvedValue(proposal({ existing_account: true }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    expect(await screen.findByLabelText(/Provisional access, days/)).toBeTruthy();
    fireEvent.click(screen.getByRole('checkbox'));
    expect(screen.queryByLabelText(/Provisional access, days/)).toBeNull();
    expect(screen.getByText(/No expiration is added/)).toBeTruthy();
  });

  it('asks for one when the account it attaches to has expired', async () => {
    requestProposal.mockResolvedValue(proposal({ existing_account: true, existing_ended: true }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    fireEvent.click(await screen.findByRole('checkbox'));
    expect(screen.getByLabelText(/Provisional access, days/)).toBeTruthy();
  });

  it('says when the pool is exhausted', async () => {
    requestProposal.mockResolvedValue(proposal({ pool: { size: 3, free: 0, free_names: [], quarantined: 1 } }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    expect(await screen.findByText(/Every generic account is assigned or in quarantine/)).toBeTruthy();
  });
});
