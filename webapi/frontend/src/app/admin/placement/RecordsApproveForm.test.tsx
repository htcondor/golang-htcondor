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
const { splitProjects } = await import('./RecordsApproveForm');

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
    await screen.findAllByText(/Their own account/);
    fireEvent.change(screen.getByLabelText('Generic account'), { target: { value: 'gen03' } });
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    expect(approveRecordsRequest.mock.calls[0][1].os_user).toBe('gen03');
  });

  // With no pool and no site account, the administrator names the
  // person's own account and confirms it is theirs.
  it('asks to confirm a named account is the person\'s own', async () => {
    requestProposal.mockResolvedValue(proposal({ pool: undefined, os_user: '' }));
    approveRecordsRequest.mockResolvedValue({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    fireEvent.change(await screen.findByLabelText('Their own account'), { target: { value: 'zoe' } });
    fireEvent.click(screen.getByLabelText(/I have verified/));
    fireEvent.click(screen.getAllByRole('button', { name: 'Approve' }).at(-1)!);
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    const input = approveRecordsRequest.mock.calls[0][1];
    expect(input.os_user).toBe('zoe');
    expect(input.os_user_verified).toBe(true);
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

  it('says when the pool is exhausted', async () => {
    requestProposal.mockResolvedValue(proposal({ pool: { size: 3, free: 0, free_names: [], quarantined: 1 } }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    expect(await screen.findByText(/Every generic account is assigned or in quarantine/)).toBeTruthy();
  });

  it('splits project lists', () => {
    expect(splitProjects('a, b  c,,a')).toEqual(['a', 'b', 'c']);
  });
});
