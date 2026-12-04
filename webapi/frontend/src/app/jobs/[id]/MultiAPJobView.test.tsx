import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

// Multi-AP mode: the id segment is the server's job_id, the page never
// splits it, moves to the URL that names the job completely, and every
// action and panel names the job by that complete id. Panels whose
// routes a multi-AP server does not serve are left out.

let path = '/jobs/12.0';
const replace = vi.fn();
const push = vi.fn();
vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace, push }),
  useParams: () => ({ id: path.split('/').pop() }),
  usePathname: () => path,
  useSearchParams: () => new URLSearchParams(),
}));

const jobs = {
  get: vi.fn(),
  archiveOne: vi.fn(),
  hold: vi.fn(),
  release: vi.fn(),
  remove: vi.fn(),
  retire: vi.fn(),
  edit: vi.fn(),
  log: vi.fn(),
  matchAnalysis: vi.fn(),
  // Not served in multi-AP mode: the page must not call these.
  runtimeEstimate: vi.fn(),
  similar: vi.fn(),
  utilizationWorkflow: vi.fn(),
  epochs: vi.fn(),
};
const metricsQuery = vi.fn();
const chatInfo = vi.fn();
vi.mock('next/dynamic', () => ({ default: () => () => null }));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  const spied = Object.fromEntries(
    Object.entries(jobs).map(([k, fn]) => [k, (...a: unknown[]) => fn(...a)]),
  );
  return {
    ...actual,
    api: {
      ...actual.api,
      jobs: { ...actual.api.jobs, ...spied },
      chat: { info: (...a: unknown[]) => chatInfo(...a) },
      metrics: { query: (...a: unknown[]) => metricsQuery(...a) },
      auth: { me: vi.fn().mockResolvedValue({ authenticated: true, is_admin: false, multi_ap: true }) },
    },
  };
});

async function renderPage() {
  const { default: JobDetailClient } = await import('./JobDetailClient');
  const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } });
  render(
    <QueryClientProvider client={client}>
      <JobDetailClient />
    </QueryClientProvider>,
  );
}

const completeID = '12.0@ap2.example.org';
const job = {
  schedd: 'ap2.example.org',
  cluster: 12,
  proc: 0,
  job_id: completeID,
  archived: false,
  source: 'hub',
  ClusterId: 12,
  ProcId: 0,
  JobStatus: 5,
  Owner: 'alice',
  Cmd: '/bin/sleep',
};

// None of the routes a multi-AP server refuses was asked for.
function expectNoRefusedCalls() {
  expect(jobs.runtimeEstimate).not.toHaveBeenCalled();
  expect(jobs.similar).not.toHaveBeenCalled();
  expect(jobs.utilizationWorkflow).not.toHaveBeenCalled();
  expect(jobs.epochs).not.toHaveBeenCalled();
  expect(chatInfo).not.toHaveBeenCalled();
  expect(screen.queryByRole('button', { name: 'Similar jobs' })).toBeNull();
  expect(screen.queryByText('Ask about this job')).toBeNull();
}

describe('the job page in multi-AP mode', () => {
  beforeEach(() => {
    replace.mockClear();
    push.mockClear();
    for (const fn of Object.values(jobs)) fn.mockReset();
    for (const fn of [jobs.hold, jobs.release, jobs.remove, jobs.retire, jobs.edit]) fn.mockResolvedValue({});
    metricsQuery.mockReset();
    metricsQuery.mockResolvedValue({ enabled: false, table: 'job_metrics' });
    chatInfo.mockReset();
    chatInfo.mockResolvedValue({ enabled: false });
    path = '/jobs/12.0';
  });

  it('asks for resource usage by the complete id the server answered with', async () => {
    jobs.get.mockResolvedValue(job);
    await renderPage();
    await waitFor(() => expect(metricsQuery).toHaveBeenCalled());
    for (const [table, params] of metricsQuery.mock.calls) {
      expect(table).toBe('job_metrics');
      // Not the URL's bare 12.0, and no cluster.proc clause that would
      // match ap1's 12.0 too.
      expect(params.job_id).toBe(completeID);
      expect(params.constraint).not.toMatch(/ClusterId|ProcId/);
    }
  });

  it('completes an incomplete id and releases a held job by the complete id', async () => {
    jobs.get.mockResolvedValue(job);
    await renderPage();
    await waitFor(() => expect(replace).toHaveBeenCalledWith('/jobs/12.0%40ap2.example.org'));
    expect(jobs.get).toHaveBeenCalledWith('12.0');
    // The summary names the access point. The attributes list shows the
    // same text as the schedd member's value, so look in the field.
    expect((await screen.findByText('Access point')).parentElement).toHaveTextContent('ap2.example.org');
    // Held: Release and Remove, not Hold.
    expect(screen.queryByRole('button', { name: 'Hold' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Release' }));
    await waitFor(() => expect(jobs.release).toHaveBeenCalledWith(completeID));
    expect(screen.getByRole('button', { name: `Remove job ${completeID}` })).toBeInTheDocument();
    expect(jobs.archiveOne).not.toHaveBeenCalled();
    expectNoRefusedCalls();
  });

  it('holds and removes a running job by the complete id, and offers its panels', async () => {
    // The URL as the page's own links write it.
    path = '/jobs/12.0%40ap2.example.org';
    jobs.get.mockResolvedValue({ ...job, JobStatus: 2, JobUniverse: 5, JobStartDate: 1 });
    await renderPage();
    expect(jobs.get).toHaveBeenCalledWith(completeID);
    fireEvent.click(await screen.findByRole('button', { name: 'Hold' }));
    await waitFor(() => expect(jobs.hold).toHaveBeenCalledWith(completeID));

    fireEvent.click(screen.getByRole('button', { name: `Remove job ${completeID}` }));
    fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(jobs.remove).toHaveBeenCalledWith(completeID));
    await waitFor(() => expect(push).toHaveBeenCalledWith('/jobs'));

    // The panels whose routes are served.
    expect(screen.getByText('Output Files')).toBeInTheDocument();
    expect(screen.getByText('Live Tail')).toBeInTheDocument();
    expect(screen.getByText('Terminal')).toBeInTheDocument();
    expect(screen.getByText('Job Log')).toBeInTheDocument();
    expect(screen.getByText('Match Analysis')).toBeInTheDocument();
    expect(screen.getByText('Job Details')).toBeInTheDocument();

    jobs.log.mockResolvedValue({ filename: 'job.log', events: [], truncated: false });
    fireEvent.click(screen.getByRole('button', { name: 'Load log' }));
    await waitFor(() => expect(jobs.log).toHaveBeenCalledWith(completeID));

    // The batch link lists the cluster on this job's access point only.
    const batch = within(screen.getByTestId('job-related')).getByRole('link', { name: 'Batch 12' });
    const q = new URL(batch.getAttribute('href')!, 'http://x').searchParams;
    expect(q.get('constraint')).toBe('ClusterId == 12');
    expect(q.get('schedd')).toBe('ap2.example.org');
    expect(replace).not.toHaveBeenCalled();
    expectNoRefusedCalls();
  });

  it('archives a finished job still in the queue by the complete id', async () => {
    path = `/jobs/${completeID}`;
    jobs.get.mockResolvedValue({ ...job, JobStatus: 4 });
    await renderPage();
    fireEvent.click(await screen.findByRole('button', { name: /^Archive job 12\.0@ap2\.example\.org/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Confirm' }));
    await waitFor(() => expect(jobs.retire).toHaveBeenCalledWith(completeID));
    const link = await screen.findByRole('link', { name: 'your job history' });
    expect(link).toHaveAttribute('href', '/archive/12.0%40ap2.example.org');
    expect(screen.queryByRole('button', { name: /^Remove job/ })).toBeNull();
  });

  it('edits an attribute by the complete id', async () => {
    path = `/jobs/${completeID}`;
    jobs.get.mockResolvedValue(job);
    await renderPage();
    await screen.findByText('Job Details');
    const row = screen.getAllByRole('row').find((r) => within(r).queryByText('Cmd'));
    expect(row).toBeDefined();
    fireEvent.click(within(row!).getByRole('button', { name: 'edit' }));
    fireEvent.click(screen.getByRole('button', { name: 'save' }));
    await waitFor(() =>
      expect(jobs.edit).toHaveBeenCalledWith(completeID, { Cmd: { type: 'string', value: '/bin/sleep' } }),
    );
  });

  it('sends a finished job to the archive page under its complete id', async () => {
    path = '/jobs/12.0@ap2.example.org';
    jobs.get.mockResolvedValue({ ...job, archived: true, JobStatus: 4 });
    await renderPage();
    await waitFor(() => expect(replace).toHaveBeenCalledWith('/archive/12.0%40ap2.example.org'));
    // In history, not the queue: nothing to act on.
    expect(screen.queryByRole('button', { name: /^Archive job/ })).toBeNull();
    expect(screen.queryByRole('button', { name: /^Remove job/ })).toBeNull();
  });

  it('lists the candidates when the id names jobs on two access points', async () => {
    const { ApiError } = await import('@/lib/api');
    jobs.get.mockRejectedValue(
      new ApiError(409, 'job 1.0 exists on 2 access points; name one', [
        { schedd: 'ap1', cluster: 1, proc: 0, job_id: '1.0@ap1', archived: false },
        { schedd: 'ap2', cluster: 1, proc: 0, job_id: '1.0@ap2', archived: true },
      ]),
    );
    path = '/jobs/1.0';
    await renderPage();
    const first = await screen.findByText('1.0@ap1');
    expect(first.closest('a')?.getAttribute('href')).toBe('/jobs/1.0%40ap1');
    expect(screen.getByText('1.0@ap2').closest('a')?.getAttribute('href')).toBe('/archive/1.0%40ap2');
    expect(jobs.get).toHaveBeenCalledTimes(1);
    // Nothing is plotted for an id that names no one job, and nothing
    // is offered to act on.
    expect(metricsQuery).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: /^Remove job/ })).toBeNull();
  });
});
