import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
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
const { bulkBlocker, BULK_CONCURRENCY } = await import('./BulkApproveForm');

const DAY = 24 * 60 * 60 * 1000;

function req(id: number, over: Partial<AccessRequest> = {}): AccessRequest {
  return {
    id,
    identity: `student${id}@uni.example`,
    display_name: `Student ${id}`,
    projects: ['cs101'],
    status: 'pending',
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
    revision: 0,
    proposed: { account: `student${id}@ap.example`, os_user: 'pool', existing_account: false },
    ...over,
  };
}

// Three that can be approved as they stand, one of them edited, and three
// that cannot.
const ann = req(1);
const bob = req(2, { proposed: { account: 'bob@ap.example', os_user: 'bob', site_account: 'bob', existing_account: false } });
const cat = req(3, {
  revision: 2,
  projects: ['cs101', 'cs102'],
  current: { projects: ['cs101', 'cs102'], default_project: 'cs102', account: 'cat@ap.example', os_user: 'gen05' },
  proposed: { account: 'cat@ap.example', os_user: 'gen05', existing_account: false },
});
const noUnix = req(4, { proposed: { account: 'dan@ap.example', os_user: '', existing_account: false } });
const exists = req(5, { proposed: { account: 'eve@ap.example', os_user: 'pool', existing_account: true } });
const unproposed = req(6, { proposed: undefined });

function proposal(): RecordsProposal {
  return {
    account: 'x@ap.example',
    os_user: 'pool',
    existing_account: false,
    provisional_expires_at: new Date(Date.now() + 30 * DAY).toISOString(),
    provisional_max_expires_at: new Date(Date.now() + 90 * DAY).toISOString(),
    provisional_group: 'access:provisional',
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

const box = (id: number) =>
  within(screen.getByTestId(`request-row-${id}`)).getByRole('checkbox') as HTMLInputElement;

async function openBulk() {
  renderRequests();
  await screen.findByTestId('request-row-1');
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select all' }));
  fireEvent.click(screen.getByRole('button', { name: 'Approve selected (3)' }));
  const dialog = await screen.findByRole('dialog', { name: 'Approve selected requests' });
  await within(dialog).findByLabelText(/Provisional access, days/);
  return dialog;
}

describe('bulk approval on the records', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    requests.mockResolvedValue({
      requests: [ann, bob, cat, noUnix, exists, unproposed],
      pending: 6,
      can_approve: true,
      directory: 'records',
    });
    requestProposal.mockResolvedValue(proposal());
  });

  it('marks the rows that cannot be approved together, with why', async () => {
    renderRequests();
    await screen.findByTestId('request-row-1');
    for (const id of [1, 2, 3]) expect(box(id)).toBeEnabled();
    expect(box(4)).toBeDisabled();
    expect(box(4).title).toBe('No Unix account; approve it on its own');
    expect(box(5)).toBeDisabled();
    expect(box(5).title).toBe('The account exists already; approve it on its own');
    expect(box(6)).toBeDisabled();
    expect(box(6).title).toBe('No account suggested; approve it on its own');
  });

  it('selects rows one by one and all at once, skipping the unselectable', async () => {
    renderRequests();
    await screen.findByTestId('request-row-1');
    const all = screen.getByRole('checkbox', { name: 'Select all' }) as HTMLInputElement;
    expect(screen.getByRole('button', { name: 'Approve selected (0)' })).toBeDisabled();

    fireEvent.click(box(2));
    expect(screen.getByRole('button', { name: 'Approve selected (1)' })).toBeEnabled();
    expect(all.checked).toBe(false);
    expect(all.indeterminate).toBe(true);

    fireEvent.click(all);
    expect(screen.getByRole('button', { name: 'Approve selected (3)' })).toBeEnabled();
    expect([1, 2, 3].map((id) => box(id).checked)).toEqual([true, true, true]);
    expect([4, 5, 6].map((id) => box(id).checked)).toEqual([false, false, false]);
    expect(all.checked).toBe(true);
    expect(all.indeterminate).toBe(false);

    fireEvent.click(all);
    expect(screen.getByRole('button', { name: 'Approve selected (0)' })).toBeDisabled();
  });

  it('approves the ones left checked, each as it stands, with the duration chosen', async () => {
    approveRecordsRequest.mockResolvedValue({ committed: true });
    const dialog = await openBulk();
    expect(within(dialog).getByText('student1@uni.example')).toBeInTheDocument();
    expect(within(dialog).getByText('Student 3')).toBeInTheDocument();
    expect(within(dialog).getByText('cs101, cs102')).toBeInTheDocument();
    expect(within(dialog).getAllByText('generic account')).toHaveLength(1);
    expect(within(dialog).queryByText('dan@ap.example')).toBeNull();

    const days = within(dialog).getByLabelText('Provisional access, days (at most 90)') as HTMLInputElement;
    expect(days.value).toBe('30');
    fireEvent.change(days, { target: { value: '120' } });
    expect(within(dialog).getByRole('button', { name: 'Approve 3' })).toBeDisabled();
    fireEvent.change(days, { target: { value: '10' } });
    fireEvent.change(within(dialog).getByLabelText('Comment (optional)'), { target: { value: ' Fall CS101 ' } });
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include student2@uni.example' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Approve 2' }));

    await within(dialog).findByText('Approved 2 of 2.');
    expect(approveRecordsRequest).toHaveBeenCalledTimes(2);
    const calls = new Map(approveRecordsRequest.mock.calls.map(([id, input]) => [id, input]));
    expect(calls.has(2)).toBe(false);
    expect(calls.get(1)).toEqual({
      revision: 0,
      account: 'student1@ap.example',
      os_user: 'pool',
      projects: ['cs101'],
      default_project: 'cs101',
      expires_at: expect.any(String),
      comment: 'Fall CS101',
      attach_to_existing: false,
    });
    expect(calls.get(3)).toMatchObject({
      revision: 2,
      account: 'cat@ap.example',
      os_user: 'gen05',
      projects: ['cs101', 'cs102'],
      default_project: 'cs102',
    });
    for (const input of calls.values()) {
      expect(Math.round((Date.parse(input.expires_at) - Date.now()) / DAY)).toBe(10);
    }
    expect(within(screen.getByTestId('bulk-row-2')).getByText('Skipped')).toBeInTheDocument();
  });

  it('shows each result and goes on past a failure', async () => {
    // More than run at once, so some start after the failure.
    const more = [7, 8, 9].map((id) => req(id));
    requests.mockResolvedValue({ requests: [ann, bob, cat, ...more], pending: 6, can_approve: true, directory: 'records' });
    approveRecordsRequest.mockImplementation(async (id: number) => {
      if (id === 2) {
        throw new PlacementAdminError(409, 'The request was edited since you loaded it.', {});
      }
      return { committed: true };
    });
    renderRequests();
    await screen.findByTestId('request-row-1');
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all' }));
    fireEvent.click(screen.getByRole('button', { name: 'Approve selected (6)' }));
    const dialog = await screen.findByRole('dialog', { name: 'Approve selected requests' });
    await within(dialog).findByLabelText(/Provisional access, days/);
    const listed = requests.mock.calls.length;
    fireEvent.click(within(dialog).getByRole('button', { name: 'Approve 6' }));

    expect(await within(dialog).findByText('Approved 5 of 6. 1 failed.')).toBeInTheDocument();
    expect(approveRecordsRequest).toHaveBeenCalledTimes(6);
    for (const id of [1, 3, 7, 8, 9]) {
      expect(within(screen.getByTestId(`bulk-row-${id}`)).getByText('Approved')).toBeInTheDocument();
    }
    expect(within(screen.getByTestId('bulk-row-2')).getByRole('alert')).toHaveTextContent(
      'The request was edited since you loaded it.',
    );
    // The list is read again.
    await waitFor(() => expect(requests.mock.calls.length).toBeGreaterThan(listed));

    // The one that failed stays selected.
    fireEvent.click(within(dialog).getByRole('button', { name: 'Done' }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByRole('button', { name: 'Approve selected (1)' })).toBeEnabled();
    expect(box(2).checked).toBe(true);
  });

  it(`runs at most ${BULK_CONCURRENCY} approvals at once`, async () => {
    const many = Array.from({ length: 7 }, (_, i) => req(10 + i));
    requests.mockResolvedValue({ requests: many, pending: 7, can_approve: true, directory: 'records' });
    let inFlight = 0;
    let most = 0;
    const releases: (() => void)[] = [];
    approveRecordsRequest.mockImplementation(async () => {
      inFlight++;
      most = Math.max(most, inFlight);
      await new Promise<void>((resolve) => releases.push(resolve));
      inFlight--;
      return { committed: true };
    });
    renderRequests();
    await screen.findByTestId('request-row-10');
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all' }));
    fireEvent.click(screen.getByRole('button', { name: 'Approve selected (7)' }));
    const dialog = await screen.findByRole('dialog', { name: 'Approve selected requests' });
    await within(dialog).findByLabelText(/Provisional access, days/);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Approve 7' }));
    while (approveRecordsRequest.mock.calls.length < 7) {
      await waitFor(() => expect(releases.length).toBeGreaterThan(0));
      releases.shift()!();
    }
    for (const r of releases.splice(0)) r();
    await within(dialog).findByText('Approved 7 of 7.');
    expect(most).toBe(BULK_CONCURRENCY);
  });

  it('is not offered on the placementd', async () => {
    requests.mockResolvedValue({ requests: [ann, bob], pending: 2, can_approve: true });
    list.mockResolvedValue([]);
    renderRequests();
    await screen.findByTestId('request-row-1');
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.queryByRole('button', { name: /Approve selected/ })).toBeNull();
  });
});

describe('bulkBlocker', () => {
  it('allows a pending request with an account and a Unix account that is new', () => {
    expect(bulkBlocker(ann)).toBeNull();
    expect(bulkBlocker(cat)).toBeNull();
    expect(bulkBlocker({ ...ann, status: 'approved' })).not.toBeNull();
    expect(bulkBlocker(noUnix)).not.toBeNull();
    expect(bulkBlocker(exists)).not.toBeNull();
    // Whatever else it carries, a join request creates no account.
    expect(bulkBlocker({ ...ann, kind: 'join' })).toMatch(/join a project/);
    expect(bulkBlocker(unproposed)).not.toBeNull();
    expect(bulkBlocker({ ...ann, proposed: { os_user: 'pool', existing_account: false } })).not.toBeNull();
  });
});
