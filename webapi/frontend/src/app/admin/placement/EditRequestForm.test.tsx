import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AccessRequest, RecordsProposal } from '@/lib/placementAdmin';

const requests = vi.fn();
const requestProposal = vi.fn();
const approveRecordsRequest = vi.fn();
const editRequest = vi.fn();
const list = vi.fn();
const projectList = vi.fn();

vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      requests: (...a: unknown[]) => requests(...a),
      requestProposal: (...a: unknown[]) => requestProposal(...a),
      approveRecordsRequest: (...a: unknown[]) => approveRecordsRequest(...a),
      editRequest: (...a: unknown[]) => editRequest(...a),
      list: (...a: unknown[]) => list(...a),
    },
  };
});

vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return { ...actual, projectsApi: { ...actual.projectsApi, list: () => projectList() } };
});

const { Requests } = await import('./Requests');

const zoe: AccessRequest = {
  id: 3,
  identity: 'zoe@uni.example',
  projects: ['phys1', 'bogus'],
  requested_projects: ['phys1', 'bogus'],
  note: 'my PI is Dr. P',
  status: 'pending',
  created_at: '2026-12-01T00:00:00Z',
  updated_at: '2026-12-01T00:00:00Z',
  revision: 0,
  current: { projects: ['phys1', 'bogus'] },
  sign_in: { eppn: 'zoe.s@uni.example', idp_name: 'Uni' },
};

// zoeEdited is zoe after an administrator's edit.
const zoeEdited: AccessRequest = {
  ...zoe,
  projects: ['physics'],
  revision: 1,
  current: {
    projects: ['physics'],
    default_project: 'physics',
    account: 'zoe.s@ap.example',
    os_user: 'zoes',
    comment: 'per email with the PI',
  },
  edits: [
    {
      revision: 1,
      edited_by: 'root',
      edited_at: '2026-12-02T00:00:00Z',
      before: { projects: ['phys1', 'bogus'] },
      after: {
        projects: ['physics'],
        default_project: 'physics',
        account: 'zoe.s@ap.example',
        os_user: 'zoes',
        comment: 'per email with the PI',
      },
      changed: ['projects', 'default_project', 'account', 'os_user', 'comment'],
    },
  ],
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

describe('editing a request', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    requests.mockResolvedValue({ requests: [zoe], pending: 1, can_approve: true, directory: 'records' });
    requestProposal.mockResolvedValue(proposal());
    editRequest.mockResolvedValue(zoeEdited);
    projectList.mockResolvedValue({
      projects: ['physics', 'phys1', 'chem'].map((name) => ({ name, enabled: true, members: 0, leads: [], running: 0, idle: 0, expiring: 0, role: 'admin' })),
      admin: true,
    });
  });

  it('sends the projects, a named account, and the revision it was made from', async () => {
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText(/2 of 3 free/);
    // The person's note is shown, not offered for editing.
    expect(within(dialog).getByText('my PI is Dr. P')).toBeInTheDocument();
    expect(within(dialog).queryByDisplayValue('my PI is Dr. P')).toBeNull();
    // No one generic account by name: that choice is made on approval.
    expect(within(dialog).queryByLabelText('Generic account')).toBeNull();

    // The sign-in details are there, closed.
    expect(within(dialog).getByText('Sign-in details').closest('details')).not.toHaveAttribute('open');

    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove phys1' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove bogus' }));
    const projects = within(dialog).getByRole('combobox', { name: 'Projects' });
    fireEvent.change(projects, { target: { value: 'physics' } });
    fireEvent.keyDown(projects, { key: 'Enter' });
    fireEvent.change(within(dialog).getByLabelText('Default project'), { target: { value: 'physics' } });
    fireEvent.change(within(dialog).getByLabelText('Unix account'), { target: { value: 'zoes' } });
    fireEvent.change(within(dialog).getByLabelText('Comment for administrators (optional)'), {
      target: { value: 'per email with the PI' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(editRequest).toHaveBeenCalled());
    const [id, input] = editRequest.mock.calls[0];
    expect(id).toBe(3);
    expect(input).toEqual({
      revision: 0,
      projects: ['physics'],
      default_project: 'physics',
      account: '',
      os_user: 'zoes',
      comment: 'per email with the PI',
    });
    expect(await screen.findByText('Request changed.')).toBeInTheDocument();
  });

  it('leaves the account and Unix account to the approval when they are left as proposed', async () => {
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText(/2 of 3 free/);
    // A comma ends a project; what is still typed is sent too.
    fireEvent.change(within(dialog).getByRole('combobox', { name: 'Projects' }), { target: { value: 'physics,chem' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(editRequest).toHaveBeenCalled());
    const input = editRequest.mock.calls[0][1];
    expect(input.projects).toEqual(['phys1', 'bogus', 'physics', 'chem']);
    expect(input.account).toBe('');
    expect(input.os_user).toBe('');
  });

  it('shows why an edit was refused', async () => {
    editRequest.mockRejectedValue(new Error('Access request #3 was changed since you opened it. Reload it and review it again.'));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText(/2 of 3 free/);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByRole('alert')).toHaveTextContent('changed since you opened it');
  });

  it('starts from an earlier edit', async () => {
    requests.mockResolvedValue({ requests: [zoeEdited], pending: 1, can_approve: true, directory: 'records' });
    requestProposal.mockResolvedValue(proposal({ account: 'zoe.s@ap.example', os_user: 'zoes' }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText(/2 of 3 free/);
    expect(within(dialog).getByRole('list', { name: 'Chosen projects' })).toHaveTextContent('physics×');
    expect(within(dialog).getByLabelText('Access point account')).toHaveValue('zoe.s@ap.example');
    expect(within(dialog).getByLabelText('Unix account')).toHaveValue('zoes');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(editRequest).toHaveBeenCalled());
    expect(editRequest.mock.calls[0][1]).toMatchObject({ revision: 1, account: 'zoe.s@ap.example', os_user: 'zoes' });
  });

  // With no pool and no site account, an edit is saved with the Unix
  // account still unnamed.
  it('saves an edit with no Unix account named', async () => {
    requestProposal.mockResolvedValue(proposal({ pool: undefined, os_user: '' }));
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByLabelText('Unix account jobs run as')).toHaveValue('');
    fireEvent.change(within(dialog).getByLabelText('Default project'), { target: { value: 'phys1' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(editRequest).toHaveBeenCalled());
    expect(editRequest.mock.calls[0][1]).toMatchObject({ os_user: '', default_project: 'phys1', projects: ['phys1', 'bogus'] });
  });

  it('edits without a Unix account when the placementd is the directory', async () => {
    requests.mockResolvedValue({ requests: [zoe], pending: 1, can_approve: true, directory: 'placementd' });
    list.mockResolvedValue([]);
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).queryByText('Unix account jobs run as')).toBeNull();
    fireEvent.change(within(dialog).getByLabelText('Access point account'), { target: { value: 'z@ap.example' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(editRequest).toHaveBeenCalled());
    expect(requestProposal).not.toHaveBeenCalled();
    expect(editRequest.mock.calls[0][1]).toMatchObject({ account: 'z@ap.example', os_user: '', projects: ['phys1', 'bogus'] });
  });

  it('offers no edit on a decided request', async () => {
    requests.mockResolvedValue({
      requests: [{ ...zoe, status: 'denied' }],
      pending: 0,
      can_approve: true,
      directory: 'records',
    });
    renderRequests();
    await screen.findByText('zoe@uni.example');
    expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();
  });
});

describe('an edited request', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    requests.mockResolvedValue({ requests: [zoeEdited], pending: 1, can_approve: true, directory: 'records' });
  });

  it('is marked, with what was asked for and each edit', async () => {
    renderRequests();
    const history = await screen.findByTestId('request-history');
    expect(within(history).getByText('edited')).toBeInTheDocument();
    const items = within(history).getAllByRole('listitem');
    expect(items[0]).toHaveTextContent(/Requested.*projects phys1, bogus/);
    expect(items[1]).toHaveTextContent('Edited by root');
    expect(history).toHaveTextContent('Projects: phys1, bogus → physics');
    expect(history).toHaveTextContent('Account: not set → zoe.s@ap.example');
    expect(history).toHaveTextContent('Unix account: not chosen → zoes');
    expect(history).toHaveTextContent('Comment: per email with the PI');
    // The row shows the projects in force.
    const row = screen.getByTestId('request-row-3');
    expect(within(row).getAllByText('physics').length).toBeGreaterThan(0);
  });

  it('is not marked when nobody edited it', async () => {
    requests.mockResolvedValue({ requests: [zoe], pending: 1, can_approve: true, directory: 'records' });
    renderRequests();
    await screen.findByText('zoe@uni.example');
    expect(screen.queryByTestId('request-history')).toBeNull();
  });

  it('pre-fills the approval form from the edit and sends the revision', async () => {
    requestProposal.mockResolvedValue(proposal({ account: 'zoe.s@ap.example', os_user: 'zoes' }));
    approveRecordsRequest.mockResolvedValue({ committed: true });
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    const dialog = await screen.findByRole('dialog');
    await within(dialog).findByText(/2 of 3 free/);
    expect(within(dialog).getByLabelText('Access point account')).toHaveValue('zoe.s@ap.example');
    expect(within(dialog).getByRole('list', { name: 'Chosen projects' })).toHaveTextContent('physics×');
    expect(within(dialog).getByLabelText('Default project')).toHaveValue('physics');
    expect(within(dialog).getByLabelText('Unix account')).toHaveValue('zoes');
    expect(within(dialog).getByLabelText('Comment (optional)')).toHaveValue('per email with the PI');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Approve' }));
    await waitFor(() => expect(approveRecordsRequest).toHaveBeenCalled());
    expect(approveRecordsRequest.mock.calls[0][1]).toMatchObject({
      revision: 1,
      account: 'zoe.s@ap.example',
      os_user: 'zoes',
      projects: ['physics'],
      default_project: 'physics',
      comment: 'per email with the PI',
    });
  });

  it('shows the Unix account an administrator chose as the proposal', async () => {
    requests.mockResolvedValue({
      requests: [{ ...zoeEdited, edits: undefined, proposed: { account: 'zoe.s@ap.example', os_user: 'zoes', site_account: 'zoe', existing_account: false } }],
      pending: 1,
      can_approve: true,
      directory: 'records',
    });
    renderRequests();
    const row = await screen.findByTestId('request-row-3');
    expect(within(row).getByText('zoe.s@ap.example')).toBeInTheDocument();
    expect(row).toHaveTextContent('runs as zoes');
    expect(row).not.toHaveTextContent('their own account zoe');
  });
});
