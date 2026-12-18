import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Project } from '@/lib/projects';

const list = vi.fn();
const get = vi.fn();
const requests = vi.fn();
const approve = vi.fn();
const deny = vi.fn();
const addMember = vi.fn();
const update = vi.fn();
const remove = vi.fn();
const setMemberExpiry = vi.fn();

vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return {
    ...actual,
    projectsApi: {
      ...actual.projectsApi,
      list: () => list(),
      get: (n: string) => get(n),
      requests: (n: string) => requests(n),
      queue: () => Promise.resolve({ requests: [], count: 0 }),
      approve: (n: string, id: number) => approve(n, id),
      deny: (...a: unknown[]) => deny(...a),
      addMember: (...a: unknown[]) => addMember(...a),
      update: (...a: unknown[]) => update(...a),
      remove: (...a: unknown[]) => remove(...a),
      setMemberExpiry: (...a: unknown[]) => setMemberExpiry(...a),
    },
  };
});

const { default: ProjectsPage } = await import('./page');

function lab(role: Project['role']): Project {
  return {
    name: 'lab',
    description: 'A lab',
    enabled: true,
    members: 1,
    leads: ['lena@ap.example'],
    running: 2,
    idle: 3,
    expiring: 1,
    role,
    member_list: [
      {
        account: 'mo@ap.example',
        role: 'member',
        listed: true,
        account_state: role === 'member' ? undefined : 'enabled',
        expires_at: role === 'member' ? undefined : new Date(Date.now() + 3 * 86400000).toISOString(),
      },
    ],
  };
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <ProjectsPage />
    </QueryClientProvider>,
  );
}

describe('Projects page', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.restoreAllMocks();
  });

  it('offers administrators creation and every action', async () => {
    list.mockResolvedValue({ projects: [lab('admin')], admin: true });
    get.mockResolvedValue({ ...lab('admin'), created_at: '2026-12-01T00:00:00Z', created_by: 'admin:root@ap.example' });
    renderPage();
    expect(await screen.findByLabelText('New project name')).toBeTruthy();
    expect(screen.getByText('(1 expiring)')).toBeTruthy();
    fireEvent.click(screen.getByTestId('project-lab'));
    expect(await screen.findByRole('button', { name: 'Disable' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Appoint lead' })).toBeTruthy();
    expect(screen.getByTestId('project-created').textContent).toContain('admin:root@ap.example');
  });

  it('gives a lead membership powers and the requests naming the project, not the administrator ones', async () => {
    list.mockResolvedValue({ projects: [lab('lead')], admin: false });
    get.mockResolvedValue(lab('lead'));
    requests.mockResolvedValue([{ id: 5, identity: 'new@uni.example', projects: ['lab'], created_at: '2026-12-01T00:00:00Z' }]);
    approve.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));
    expect(await screen.findByRole('button', { name: 'Add member' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Disable' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Delete' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Appoint lead' })).toBeNull();
    expect(screen.queryByLabelText('New project name')).toBeNull();
    fireEvent.click(screen.getByRole('tab', { name: 'Requests' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Approve for lab' }));
    await waitFor(() => expect(approve).toHaveBeenCalledWith('lab', 5));
  });

  it('shows a member the member list only', async () => {
    list.mockResolvedValue({ projects: [lab('member')], admin: false });
    get.mockResolvedValue(lab('member'));
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));
    expect(await screen.findByTestId('member-mo@ap.example')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add member' })).toBeNull();
    expect(screen.queryByRole('tab', { name: 'Requests' })).toBeNull();
    expect(screen.queryByText('Account state')).toBeNull();
  });

  it('sorts by any column, numbers as numbers', async () => {
    const row = (name: string, running: number, description: string): Project => ({ ...lab('admin'), name, running, description });
    list.mockResolvedValue({ projects: [row('a', 9, 'zeta'), row('b', 10, 'alpha'), row('c', 2, 'mid')], admin: true });
    renderPage();
    await screen.findByTestId('project-a');
    const order = () => screen.getAllByTestId(/^project-[abc]$/).map((r) => r.getAttribute('data-testid'));
    expect(order()).toEqual(['project-a', 'project-b', 'project-c']);
    fireEvent.click(screen.getByRole('button', { name: /Running/ }));
    expect(order()).toEqual(['project-c', 'project-a', 'project-b']);
    expect(screen.getByRole('columnheader', { name: /Running/ })).toHaveAttribute('aria-sort', 'ascending');
    fireEvent.click(screen.getByRole('button', { name: /Running/ }));
    expect(order()).toEqual(['project-b', 'project-a', 'project-c']);
    fireEvent.click(screen.getByRole('button', { name: /Description/ }));
    expect(order()).toEqual(['project-b', 'project-c', 'project-a']);
  });

  it('opens a project under its row, with its jobs and usage', async () => {
    const other: Project = { ...lab('admin'), name: 'other' };
    list.mockResolvedValue({ projects: [lab('admin'), other], admin: true });
    get.mockResolvedValue({
      ...lab('admin'),
      held: 4,
      usage: {
        last_day: { slot_seconds: 7200, launched: 3, failed_to_start: 0, requeued: 0, held: 1 },
        days: 10,
        past_days: { slot_seconds: 360000, launched: 40, failed_to_start: 2, requeued: 0, held: 5 },
      },
    });
    renderPage();
    const row = await screen.findByTestId('project-lab');
    fireEvent.click(row);
    const card = await screen.findByRole('region', { name: 'Project lab' });
    // The card is in the row directly after the project's, above the next project.
    expect(row.nextElementSibling?.contains(card)).toBe(true);
    expect(row).toHaveAttribute('aria-expanded', 'true');
    const jobs = within(card).getByRole('link', { name: 'View jobs' });
    const href = new URL(jobs.getAttribute('href') ?? '', 'http://x');
    expect(href.pathname).toBe('/jobs');
    expect(href.searchParams.get('constraint')).toBe('ProjectName == "lab"');
    const usage = await within(card).findByTestId('project-usage');
    expect(usage.textContent).toContain('2 running, 3 idle, 4 held');
    expect(within(usage).getByText('Previous 10 days')).toBeTruthy();
    expect(within(usage).getByRole('row', { name: /Slot hours/ }).textContent).toContain('2.0');
    expect(within(usage).getByRole('row', { name: /Slot hours/ }).textContent).toContain('100');
    expect(within(usage).getByRole('row', { name: /Failed to start/ })).toBeTruthy();
    expect(within(usage).queryByRole('row', { name: /Requeued/ })).toBeNull();
    // One open at a time.
    fireEvent.click(screen.getByTestId('project-other'));
    await screen.findByRole('region', { name: 'Project other' });
    expect(screen.queryByRole('region', { name: 'Project lab' })).toBeNull();
  });

  it('confirms disabling and deleting in the page', async () => {
    const promptSpy = vi.spyOn(window, 'prompt');
    const confirmSpy = vi.spyOn(window, 'confirm');
    list.mockResolvedValue({ projects: [lab('admin')], admin: true });
    get.mockResolvedValue(lab('admin'));
    update.mockResolvedValue(lab('admin'));
    remove.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));

    fireEvent.click(await screen.findByRole('button', { name: 'Disable' }));
    let dialog = screen.getByRole('dialog', { name: 'Disable project lab' });
    expect(update).not.toHaveBeenCalled();
    fireEvent.change(within(dialog).getByLabelText('Reason'), { target: { value: 'grant ended' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Disable' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('lab', { enabled: false, disable_reason: 'grant ended' }));
    expect(screen.queryByRole('dialog')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    dialog = screen.getByRole('dialog', { name: 'Delete project lab' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(remove).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith('lab'));

    expect(promptSpy).not.toHaveBeenCalled();
    expect(confirmSpy).not.toHaveBeenCalled();
  });

  it('edits the description and a member expiry inline', async () => {
    const promptSpy = vi.spyOn(window, 'prompt');
    list.mockResolvedValue({ projects: [lab('admin')], admin: true });
    get.mockResolvedValue(lab('admin'));
    update.mockResolvedValue(lab('admin'));
    setMemberExpiry.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));

    fireEvent.click(await screen.findByRole('button', { name: 'Edit description' }));
    const desc = screen.getByLabelText('Project description');
    expect(desc).toHaveValue('A lab');
    fireEvent.change(desc, { target: { value: 'The lab' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('lab', { description: 'The lab' }));

    const member = screen.getByTestId('member-mo@ap.example');
    fireEvent.click(within(member).getByRole('button', { name: 'Set expiry' }));
    fireEvent.change(within(member).getByLabelText('Expires in days'), { target: { value: '10' } });
    const before = Date.now();
    fireEvent.click(within(member).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(setMemberExpiry).toHaveBeenCalled());
    const [project, account, iso] = setMemberExpiry.mock.calls[0] as [string, string, string];
    expect([project, account]).toEqual(['lab', 'mo@ap.example']);
    const days = (Date.parse(iso) - before) / 86400000;
    expect(days).toBeGreaterThan(9.99);
    expect(days).toBeLessThan(10.01);
    expect(promptSpy).not.toHaveBeenCalled();
  });

  it('starts a lead adding a member at 30 days', async () => {
    addMember.mockResolvedValue(undefined);
    list.mockResolvedValue({ projects: [lab('lead')], admin: false });
    get.mockResolvedValue(lab('lead'));
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));
    expect(await screen.findByLabelText('Member expiry days')).toHaveValue(30);
    fireEvent.change(screen.getByLabelText('Member account'), { target: { value: 'nia@ap.example' } });
    const before = Date.now();
    fireEvent.click(screen.getByRole('button', { name: 'Add member' }));
    await waitFor(() => expect(addMember).toHaveBeenCalled());
    const [project, account, iso] = addMember.mock.calls[0] as [string, string, string];
    expect([project, account]).toEqual(['lab', 'nia@ap.example']);
    const days = (Date.parse(iso) - before) / 86400000;
    expect(days).toBeGreaterThan(29.99);
    expect(days).toBeLessThan(30.01);
  });

  it('starts an administrator adding a member with no expiry', async () => {
    list.mockResolvedValue({ projects: [lab('admin')], admin: true });
    get.mockResolvedValue(lab('admin'));
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));
    expect(await screen.findByLabelText('Member expiry days')).toHaveValue(0);
  });

  it('marks a request to join, and approves or denies it', async () => {
    list.mockResolvedValue({ projects: [lab('lead')], admin: false });
    get.mockResolvedValue(lab('lead'));
    requests.mockResolvedValue([
      { id: 4, kind: 'join', account: 'nia@ap.example', identity: 'nia@uni.example', projects: ['lab'], created_at: '2026-01-01T00:00:00Z' },
      { id: 5, kind: 'access', identity: 'new@uni.example', projects: ['lab'], created_at: '2026-01-01T00:00:00Z' },
    ]);
    approve.mockResolvedValue({});
    deny.mockResolvedValue({});
    renderPage();
    fireEvent.click(await screen.findByTestId('project-lab'));
    fireEvent.click(await screen.findByRole('tab', { name: 'Requests' }));
    const row = await screen.findByTestId('project-request-4');
    expect(within(row).getByText('nia@ap.example')).toBeTruthy();
    expect(within(row).getByText('join, existing account')).toBeTruthy();
    const access = screen.getByTestId('project-request-5');
    expect(within(access).queryByText('join, existing account')).toBeNull();
    expect(within(access).queryByRole('button', { name: 'Deny' })).toBeNull();

    fireEvent.click(within(row).getByRole('button', { name: 'Approve' }));
    await waitFor(() => expect(approve).toHaveBeenCalledWith('lab', 4));

    fireEvent.click(within(row).getByRole('button', { name: 'Deny' }));
    const dialog = await screen.findByRole('dialog', { name: 'Deny nia@ap.example joining lab' });
    fireEvent.change(within(dialog).getByLabelText('Reason (shown to the requester)'), { target: { value: 'Enrol first ' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Deny' }));
    await waitFor(() => expect(deny).toHaveBeenCalledWith('lab', 4, 'Enrol first'));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  describe('the invite link', () => {
    it.each(['admin', 'lead'] as const)('is offered to a project %s', async (role) => {
      list.mockResolvedValue({ projects: [lab(role)], admin: role === 'admin' });
      get.mockResolvedValue(lab(role));
      renderPage();
      fireEvent.click(await screen.findByTestId('project-lab'));
      fireEvent.click(await screen.findByRole('button', { name: 'Invite link' }));
      const dialog = await screen.findByRole('dialog', { name: 'Invite to lab' });
      expect(within(dialog).getByText(`${window.location.origin}/access?project=lab`)).toBeTruthy();
      expect(within(dialog).getByTestId('invite-qr')).toBeTruthy();
      fireEvent.click(within(dialog).getByRole('button', { name: 'Close' }));
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    it('is not offered to a member', async () => {
      list.mockResolvedValue({ projects: [lab('member')], admin: false });
      get.mockResolvedValue(lab('member'));
      renderPage();
      fireEvent.click(await screen.findByTestId('project-lab'));
      await screen.findByTestId('member-mo@ap.example');
      expect(screen.queryByRole('button', { name: 'Invite link' })).toBeNull();
    });

    it('is offered for a dotted name', async () => {
      const dotted = { ...lab('admin'), name: 'lab.2024' };
      list.mockResolvedValue({ projects: [dotted], admin: true });
      get.mockResolvedValue(dotted);
      renderPage();
      fireEvent.click(await screen.findByTestId('project-lab.2024'));
      fireEvent.click(await screen.findByRole('button', { name: 'Invite link' }));
      expect(await screen.findByText(`${window.location.origin}/access?project=lab.2024`)).toBeTruthy();
    });

    it('is not offered for a name an invite cannot carry', async () => {
      const odd = { ...lab('admin'), name: 'lab 2024' };
      list.mockResolvedValue({ projects: [odd], admin: true });
      get.mockResolvedValue(odd);
      renderPage();
      fireEvent.click(await screen.findByTestId('project-lab 2024'));
      await screen.findByRole('button', { name: 'Edit description' });
      expect(screen.queryByRole('button', { name: 'Invite link' })).toBeNull();
    });
  });
});
