import { fireEvent, render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Project } from '@/lib/projects';

const list = vi.fn();
const queue = vi.fn();
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return { ...actual, projectsApi: { ...actual.projectsApi, list: () => list(), queue: () => queue() } };
});

const { default: ProjectsPage } = await import('./page');

const project = (name: string, role: Project['role'], pending_requests?: number): Project => ({
  name,
  enabled: true,
  members: 0,
  leads: [],
  running: 0,
  idle: 0,
  expiring: 0,
  role,
  pending_requests,
});

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <ProjectsPage />
    </QueryClientProvider>,
  );
}

const order = () => screen.getAllByTestId(/^project-[a-z]+$/).map((r) => r.getAttribute('data-testid'));

describe('requests on the Projects page', () => {
  beforeEach(() => {
    list.mockReset();
    queue.mockReset();
    queue.mockResolvedValue({ requests: [], count: 0 });
  });

  it('counts each project’s requests and sorts by them, as numbers', async () => {
    list.mockResolvedValue({
      projects: [project('a', 'admin'), project('b', 'admin', 10), project('c', 'admin', 9), project('d', 'admin', 1)],
      admin: true,
    });
    renderPage();
    expect((await screen.findByTestId('requests-b')).textContent).toBe('10');
    expect(screen.getByTestId('requests-a').textContent).toBe('0');
    expect(order()).toEqual(['project-a', 'project-b', 'project-c', 'project-d']);
    fireEvent.click(screen.getByRole('button', { name: /^Requests/ }));
    expect(order()).toEqual(['project-a', 'project-d', 'project-c', 'project-b']);
    fireEvent.click(screen.getByRole('button', { name: /^Requests/ }));
    expect(order()).toEqual(['project-b', 'project-c', 'project-d', 'project-a']);
  });

  it('filters to the projects with requests', async () => {
    list.mockResolvedValue({ projects: [project('a', 'lead'), project('b', 'lead', 2), project('c', 'member')], admin: false });
    renderPage();
    await screen.findByTestId('project-a');
    fireEvent.change(screen.getByLabelText('Filter projects'), { target: { value: 'requests' } });
    expect(order()).toEqual(['project-b']);
    expect(screen.getByRole('option', { name: 'With requests' })).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Filter projects'), { target: { value: 'all' } });
    expect(order()).toEqual(['project-a', 'project-b', 'project-c']);
  });

  it('offers a member neither the count nor the filter', async () => {
    list.mockResolvedValue({ projects: [project('a', 'member')], admin: false });
    renderPage();
    await screen.findByTestId('project-a');
    expect(screen.queryByRole('button', { name: /^Requests/ })).toBeNull();
    expect(screen.queryByRole('option', { name: 'With requests' })).toBeNull();
    expect(screen.queryByTestId('requests-a')).toBeNull();
  });

  it('shows the queue above the list', async () => {
    list.mockResolvedValue({ projects: [project('a', 'admin', 1)], admin: true });
    queue.mockResolvedValue({
      requests: [{ id: 1, project: 'a', identity: 'x@uni.example', projects: ['a'], created_at: '2026-12-01T00:00:00Z' }],
      count: 1,
    });
    renderPage();
    const panel = await screen.findByTestId('project-request-queue');
    const row = await screen.findByTestId('project-a');
    expect(panel.compareDocumentPosition(row) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Deny x@uni.example' })).toBeTruthy();
  });

  // Until then an administrator would be offered a lead's one-click approval.
  it('holds the queue back until it knows whether this is an administrator', async () => {
    list.mockReturnValue(new Promise(() => {}));
    queue.mockResolvedValue({
      requests: [{ id: 1, project: 'a', identity: 'x@uni.example', projects: ['a'], created_at: '2026-12-01T00:00:00Z' }],
      count: 1,
    });
    renderPage();
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByRole('button', { name: /^Approve/ })).toBeNull();
  });
});
