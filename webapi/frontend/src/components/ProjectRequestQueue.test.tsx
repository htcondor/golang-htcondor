import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AccessRequest, RecordsProposal } from '@/lib/placementAdmin';
import type { QueuedProjectRequest } from '@/lib/projects';

const queue = vi.fn();
const approve = vi.fn();
const denyRequest = vi.fn();
const getRequest = vi.fn();
const requestProposal = vi.fn();
const approveRecordsRequest = vi.fn();
const resolveRequest = vi.fn();
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return {
    ...actual,
    projectsApi: {
      ...actual.projectsApi,
      queue: () => queue(),
      approve: (...a: unknown[]) => approve(...a),
      list: () => Promise.resolve({ projects: [], admin: true }),
    },
  };
});
vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      denyRequest: (id: number, reason: string) => denyRequest(id, reason),
      getRequest: (id: number) => getRequest(id),
      requestProposal: (id: number) => requestProposal(id),
      approveRecordsRequest: (...a: unknown[]) => approveRecordsRequest(...a),
      resolveRequest: (id: number) => resolveRequest(id),
    },
  };
});

const { PlacementAdminError } = await import('@/lib/placementAdmin');
const { ProjectRequestQueue } = await import('./ProjectRequestQueue');

const req = (id: number, project: string, over: Partial<QueuedProjectRequest> = {}): QueuedProjectRequest => ({
  id,
  project,
  identity: `u${id}@uni.example`,
  projects: [project],
  created_at: new Date(Date.now() - 3600_000).toISOString(),
  suggested_account: `u${id}@ap.example`,
  ...over,
});

const DAY = 24 * 60 * 60 * 1000;

// The request as an administrator reads it by id, edited since it was filed.
const full = (over: Partial<AccessRequest> = {}): AccessRequest => ({
  id: 1,
  identity: 'u1@uni.example',
  projects: ['bio', 'lab'],
  status: 'pending',
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
  revision: 4,
  current: { projects: ['bio', 'lab'], default_project: 'lab', comment: 'Checked with the PI' },
  ...over,
});

const proposal = (): RecordsProposal => ({
  account: 'u1@ap.example',
  os_user: 'pool',
  existing_account: false,
  pool: { size: 3, free: 2, free_names: ['gen02', 'gen03'], quarantined: 0 },
  provisional_expires_at: new Date(Date.now() + 30 * DAY).toISOString(),
  provisional_max_expires_at: new Date(Date.now() + 90 * DAY).toISOString(),
  provisional_group: 'access:provisional',
});

const answer = (...requests: QueuedProjectRequest[]) => ({
  requests,
  count: new Set(requests.map((r) => r.id)).size,
});

function renderQueue(admin = true) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <ProjectRequestQueue admin={admin} />
    </QueryClientProvider>,
  );
  return client;
}

describe('the project request queue', () => {
  beforeEach(() => {
    for (const f of [queue, approve, denyRequest, getRequest, requestProposal, approveRecordsRequest, resolveRequest]) f.mockReset();
  });

  it.each([
    ['there are none', () => Promise.resolve(answer())],
    ['the session may read none', () => Promise.reject(new Error('Projects are managed on the records'))],
  ])('renders nothing when %s', async (_why, result) => {
    queue.mockImplementation(result);
    renderQueue();
    await waitFor(() => expect(queue).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.queryByTestId('project-request-queue')).toBeNull();
  });

  it('groups requests by project, with who, when, the note and the sign-in details', async () => {
    queue.mockResolvedValue(
      answer(
        req(1, 'bio', {
          display_name: 'Ada Lovelace',
          note: 'For the thesis',
          projects: ['bio', 'lab'],
          sign_in: { idp_name: 'Uni', affiliation: 'staff@uni.example' },
        }),
        req(1, 'lab', { display_name: 'Ada Lovelace', projects: ['bio', 'lab'] }),
        req(2, 'lab'),
      ),
    );
    renderQueue();
    expect(await screen.findByRole('heading', { name: '2 requests waiting' })).toBeTruthy();
    const bio = within(screen.getByTestId('queue-bio'));
    expect(bio.getByText('Ada Lovelace')).toBeTruthy();
    expect(bio.getByText('u1@uni.example')).toBeTruthy();
    expect(bio.getByText(/^asked /)).toBeTruthy();
    expect(bio.getByText('For the thesis')).toBeTruthy();
    expect(bio.getByText('Also asked for lab')).toBeTruthy();
    expect(bio.getByText('via Uni')).toBeTruthy();
    expect(bio.getByText('Sign-in details')).toBeTruthy();
    expect(bio.getByText('new account u1@ap.example')).toBeTruthy();
    expect(within(screen.getByTestId('queue-lab')).getAllByRole('button', { name: /^Approve/ })).toHaveLength(2);
  });

  it('shows the account a join request names instead of a new one', async () => {
    queue.mockResolvedValue(answer(req(3, 'lab', { kind: 'join', account: 'ada@ap.example' })));
    renderQueue();
    expect(await screen.findByText('joins with account ada@ap.example')).toBeTruthy();
    expect(screen.queryByText(/new account/)).toBeNull();
  });

  it('approves a lead’s in one click for the project the row is under, as it was shown, then looks again', async () => {
    const both = { projects: ['bio', 'lab'], revision: 0 };
    queue.mockResolvedValueOnce(answer(req(1, 'bio', both), req(1, 'lab', both)));
    queue.mockResolvedValue(answer());
    approve.mockResolvedValue(undefined);
    renderQueue(false);
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example for lab' }));
    await waitFor(() => expect(approve).toHaveBeenCalledWith('lab', 1, 0));
    expect(getRequest).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByTestId('project-request-queue')).toBeNull());
  });

  it('shows why an approval was refused', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab')));
    approve.mockRejectedValue(new Error('Access request #1 was changed since you opened it.'));
    renderQueue(false);
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example for lab' }));
    expect((await screen.findByRole('alert')).textContent).toBe('Access request #1 was changed since you opened it.');
    // And shows it as it is now.
    await waitFor(() => expect(queue).toHaveBeenCalledTimes(2));
  });

  it('tells a lead what approving leaves out, only when the request names other projects', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab', { projects: ['lab', 'bio'] }), req(2, 'lab')));
    renderQueue(false);
    const row = within(await screen.findByTestId('queue-lab-1'));
    expect(row.getByText('Approving covers only lab and closes the request.')).toBeTruthy();
    expect(within(screen.getByTestId('queue-lab-2')).queryByText(/Approving covers only/)).toBeNull();
  });

  it('opens the approval form for an administrator, with every project and the request as it is now', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab', { projects: ['bio', 'lab'], revision: 3 })));
    getRequest.mockResolvedValue(full());
    requestProposal.mockResolvedValue(proposal());
    approveRecordsRequest.mockResolvedValue({});
    renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example' }));
    expect(screen.queryByText(/Approving covers only/)).toBeNull();
    const dialog = within(await screen.findByRole('dialog', { name: 'Approve access request' }));
    expect(getRequest).toHaveBeenCalledWith(1);
    fireEvent.click(await dialog.findByRole('button', { name: 'Approve' }));
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalledTimes(1));
    expect(approveRecordsRequest.mock.calls[0][0]).toBe(1);
    expect(approveRecordsRequest.mock.calls[0][1]).toMatchObject({
      revision: 4,
      projects: ['bio', 'lab'],
      default_project: 'lab',
      comment: 'Checked with the PI',
    });
    expect(approve).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    await waitFor(() => expect(queue).toHaveBeenCalledTimes(2));
  });

  it('does not open the form for a request decided meanwhile', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab')));
    getRequest.mockResolvedValue(full({ status: 'denied' }));
    renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example' }));
    expect((await screen.findByRole('alert')).textContent).toBe('This request is no longer pending.');
    expect(screen.queryByRole('dialog')).toBeNull();
    await waitFor(() => expect(queue).toHaveBeenCalledTimes(2));
  });

  it('lets an administrator resolve a request whose person has access already', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab')));
    getRequest.mockResolvedValue(full());
    requestProposal.mockResolvedValue(proposal());
    approveRecordsRequest.mockRejectedValue(
      new PlacementAdminError(409, 'The identity has an account already.', { identity_exists: true }),
    );
    resolveRequest.mockResolvedValue({});
    renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example' }));
    const dialog = within(await screen.findByRole('dialog', { name: 'Approve access request' }));
    fireEvent.click(await dialog.findByRole('button', { name: 'Approve' }));
    fireEvent.click(await dialog.findByRole('button', { name: 'mark the request resolved' }));
    await waitFor(() => expect(resolveRequest).toHaveBeenCalledWith(1));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('keeps an open form when the queue empties under it', async () => {
    queue.mockResolvedValueOnce(answer(req(1, 'lab')));
    queue.mockResolvedValue(answer());
    getRequest.mockResolvedValue(full());
    requestProposal.mockResolvedValue(proposal());
    const client = renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example' }));
    await screen.findByRole('dialog', { name: 'Approve access request' });
    await act(() => client.invalidateQueries({ queryKey: ['projects'] }));
    await waitFor(() => expect(screen.queryByTestId('queue-lab')).toBeNull());
    expect(screen.getByRole('dialog', { name: 'Approve access request' })).toBeTruthy();
  });

  it('approves an administrator’s join request in one click', async () => {
    queue.mockResolvedValue(answer(req(3, 'lab', { kind: 'join', account: 'ada@ap.example', revision: 2 })));
    approve.mockResolvedValue(undefined);
    renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u3@uni.example for lab' }));
    await waitFor(() => expect(approve).toHaveBeenCalledWith('lab', 3, 2));
    expect(getRequest).not.toHaveBeenCalled();
  });

  it('lets an administrator deny, with a reason', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab', { projects: ['lab', 'bio'] })));
    denyRequest.mockResolvedValue({});
    renderQueue(true);
    fireEvent.click(await screen.findByRole('button', { name: 'Deny u1@uni.example' }));
    const dialog = within(await screen.findByRole('dialog', { name: 'Deny request' }));
    expect(dialog.getByText('Denied for every project it names: lab, bio.')).toBeTruthy();
    const submit = dialog.getByRole('button', { name: 'Deny' });
    expect(submit).toBeDisabled();
    fireEvent.change(dialog.getByRole('textbox', { name: 'Reason' }), { target: { value: ' Not at this site ' } });
    fireEvent.click(submit);
    await waitFor(() => expect(denyRequest).toHaveBeenCalledWith(1, 'Not at this site'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('offers a lead no deny', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab')));
    renderQueue(false);
    expect(await screen.findByRole('button', { name: /^Approve/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /^Deny/ })).toBeNull();
  });
});
