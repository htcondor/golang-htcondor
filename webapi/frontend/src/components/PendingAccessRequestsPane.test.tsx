import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Session } from '@/lib/api';
import type { AccessRequest } from '@/lib/placementAdmin';
import type { ProjectRequest } from '@/lib/projects';

const pendingRequests = vi.fn();
const requests = vi.fn();
const projectRequests = vi.fn();

vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      pendingRequests: () => pendingRequests(),
      requests: (...a: unknown[]) => requests(...a),
    },
  };
});
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return { ...actual, projectsApi: { ...actual.projectsApi, requests: (p: string) => projectRequests(p) } };
});

const { PendingAccessRequestsPane } = await import('./PendingAccessRequestsPane');

function req(id: number, over: Partial<AccessRequest> = {}): AccessRequest {
  return {
    id,
    identity: `person${id}@uni.example`,
    projects: [],
    status: 'pending',
    created_at: new Date(Date.now() - 2 * 3600_000).toISOString(),
    updated_at: new Date().toISOString(),
    ...over,
  };
}

function renderPane(session: Partial<Session>) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <PendingAccessRequestsPane session={{ authenticated: true, is_admin: false, ...session } as Session} />
    </QueryClientProvider>,
  );
}

describe('PendingAccessRequestsPane', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('shows an administrator the requests waiting, linking to them', async () => {
    pendingRequests.mockResolvedValue(2);
    requests.mockResolvedValue({
      requests: [req(1, { display_name: 'Brian B', projects: ['bbockelm_test', 'foo'] }), req(2)],
      pending: 2,
      can_approve: true,
    });
    renderPane({ is_admin: true });
    expect(await screen.findByRole('heading', { name: '2 access requests waiting' })).toBeInTheDocument();
    expect(await screen.findByText('Brian B')).toBeInTheDocument();
    expect(screen.getByText('person2@uni.example')).toBeInTheDocument();
    expect(screen.getByText(/asked 2h ago for bbockelm_test, foo/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /Review them/ })).toHaveAttribute('href', '/admin/users');
    expect(requests).toHaveBeenCalledWith('pending');
  });

  it('says how many more there are than it names', async () => {
    pendingRequests.mockResolvedValue(7);
    requests.mockResolvedValue({ requests: [1, 2, 3, 4, 5, 6, 7].map((i) => req(i)), pending: 7, can_approve: true });
    renderPane({ is_admin: true });
    expect(await screen.findByText('and 2 more')).toBeInTheDocument();
    expect(screen.getAllByRole('listitem')).toHaveLength(5);
  });

  it('shows nothing when no request is waiting, and does not list them', async () => {
    pendingRequests.mockResolvedValue(0);
    const { container } = renderPane({ is_admin: true });
    await waitFor(() => expect(pendingRequests).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
    expect(requests).not.toHaveBeenCalled();
  });

  it('shows nothing when requests cannot be read', async () => {
    pendingRequests.mockRejectedValue(new Error('Access requests are not available on this server.'));
    const { container } = renderPane({ is_admin: true });
    await waitFor(() => expect(pendingRequests).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });

  it('shows a project lead the requests naming their projects, once each', async () => {
    const both: ProjectRequest = { ...req(5, { display_name: 'Ann' }), projects: ['lab', 'bio'] };
    projectRequests.mockImplementation(async (p: string) =>
      p === 'lab' ? [both, { ...req(6), projects: ['lab'] }] : [both],
    );
    renderPane({ account_directory: 'records', project_lead_of: ['lab', 'bio'] });
    expect(await screen.findByRole('heading', { name: '2 access requests waiting' })).toBeInTheDocument();
    expect(screen.getAllByText('Ann')).toHaveLength(1);
    expect(screen.getByRole('link', { name: /Review them/ })).toHaveAttribute('href', '/projects');
    expect(projectRequests).toHaveBeenCalledWith('lab');
    expect(projectRequests).toHaveBeenCalledWith('bio');
    expect(pendingRequests).not.toHaveBeenCalled();
  });

  it('shows one waiting request in the singular', async () => {
    projectRequests.mockResolvedValue([{ ...req(8), projects: ['lab'] }]);
    renderPane({ account_directory: 'records', project_lead_of: ['lab'] });
    expect(await screen.findByRole('heading', { name: '1 access request waiting' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /Review it/ })).toBeInTheDocument();
  });

  it('asks nothing for somebody who is neither an administrator nor a lead', () => {
    const { container } = renderPane({ account_directory: 'records', project_lead_of: [] });
    expect(container).toBeEmptyDOMElement();
    expect(pendingRequests).not.toHaveBeenCalled();
    expect(projectRequests).not.toHaveBeenCalled();
  });
});
