import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { QueuedProjectRequest } from '@/lib/projects';

const queue = vi.fn();
const approve = vi.fn();
const denyRequest = vi.fn();
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return {
    ...actual,
    projectsApi: { ...actual.projectsApi, queue: () => queue(), approve: (n: string, id: number) => approve(n, id) },
  };
});
vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: { ...actual.placementAdmin, denyRequest: (id: number, reason: string) => denyRequest(id, reason) },
  };
});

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
}

describe('the project request queue', () => {
  beforeEach(() => {
    queue.mockReset();
    approve.mockReset();
    denyRequest.mockReset();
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

  it('approves for the project the row is under, then looks again', async () => {
    queue.mockResolvedValueOnce(answer(req(1, 'bio', { projects: ['bio', 'lab'] }), req(1, 'lab', { projects: ['bio', 'lab'] })));
    queue.mockResolvedValue(answer());
    approve.mockResolvedValue(undefined);
    renderQueue(false);
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example for lab' }));
    await waitFor(() => expect(approve).toHaveBeenCalledWith('lab', 1));
    await waitFor(() => expect(screen.queryByTestId('project-request-queue')).toBeNull());
  });

  it('shows why an approval was refused', async () => {
    queue.mockResolvedValue(answer(req(1, 'lab')));
    approve.mockRejectedValue(new Error('The account u1@ap.example exists already.'));
    renderQueue();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve u1@uni.example for lab' }));
    expect((await screen.findByRole('alert')).textContent).toBe('The account u1@ap.example exists already.');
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
