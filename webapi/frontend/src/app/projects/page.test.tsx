import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Project } from '@/lib/projects';

const list = vi.fn();
const get = vi.fn();
const requests = vi.fn();
const approve = vi.fn();
const addMember = vi.fn();

vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return {
    ...actual,
    projectsApi: {
      ...actual.projectsApi,
      list: () => list(),
      get: (n: string) => get(n),
      requests: (n: string) => requests(n),
      approve: (n: string, id: number) => approve(n, id),
      addMember: (...a: unknown[]) => addMember(...a),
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
  beforeEach(() => vi.clearAllMocks());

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
});
