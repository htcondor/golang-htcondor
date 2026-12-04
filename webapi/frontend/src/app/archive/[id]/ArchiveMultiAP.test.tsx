import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

// An archived job in multi-AP mode: read by its complete id, analysed
// against the pool by that id from history, nothing to act on, and none
// of the panels whose routes a multi-AP server does not serve.

// The URL as the archive listing's links write it.
const path = '/archive/12.0%40ap2.example.org';
const replace = vi.fn();
vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace, push: vi.fn() }),
  useParams: () => ({ id: path.split('/').pop() }),
  usePathname: () => path,
  useSearchParams: () => new URLSearchParams(),
}));

const jobs = {
  get: vi.fn(),
  archiveOne: vi.fn(),
  matchAnalysis: vi.fn(),
  runtimeEstimate: vi.fn(),
  similar: vi.fn(),
  utilizationWorkflow: vi.fn(),
  epochs: vi.fn(),
};
const metricsQuery = vi.fn();
const chatInfo = vi.fn();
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

const completeID = '12.0@ap2.example.org';

describe('the archived job page in multi-AP mode', () => {
  beforeEach(() => {
    replace.mockClear();
    for (const fn of Object.values(jobs)) fn.mockReset();
    metricsQuery.mockReset();
    metricsQuery.mockResolvedValue({ enabled: false, table: 'job_metrics' });
    chatInfo.mockReset();
    chatInfo.mockResolvedValue({ enabled: false });
  });

  it('analyses the job from history by its complete id and offers no refused panel', async () => {
    jobs.get.mockResolvedValue({
      schedd: 'ap2.example.org',
      cluster: 12,
      proc: 0,
      job_id: completeID,
      archived: true,
      ClusterId: 12,
      ProcId: 0,
      JobStatus: 4,
      ExitCode: 0,
      Owner: 'alice',
      Cmd: '/bin/true',
      RemoteWallClockTime: 60,
    });
    jobs.matchAnalysis.mockResolvedValue({
      job_id: completeID,
      requirements: 'true',
      result: { total_slots: 0, full_matches: 0, narrowing_predicate_index: -1, predicates: [] },
    });
    const { default: ArchiveDetailClient } = await import('./ArchiveDetailClient');
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } });
    render(
      <QueryClientProvider client={client}>
        <ArchiveDetailClient />
      </QueryClientProvider>,
    );

    expect((await screen.findByText('Access point')).parentElement).toHaveTextContent('ap2.example.org');
    expect(jobs.get).toHaveBeenCalledWith(completeID);
    expect(jobs.archiveOne).not.toHaveBeenCalled();
    expect(replace).not.toHaveBeenCalled();

    fireEvent.click(screen.getByText('Match against current pool'));
    fireEvent.click(await screen.findByRole('button', { name: 'Run analysis' }));
    await waitFor(() => expect(jobs.matchAnalysis).toHaveBeenCalledWith(completeID, { source: 'archive' }));

    await waitFor(() => expect(metricsQuery).toHaveBeenCalled());
    expect(metricsQuery.mock.calls[0][1].job_id).toBe(completeID);

    expect(screen.queryByRole('button', { name: /^Remove job/ })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Similar jobs' })).toBeNull();
    expect(jobs.runtimeEstimate).not.toHaveBeenCalled();
    expect(jobs.similar).not.toHaveBeenCalled();
    expect(jobs.utilizationWorkflow).not.toHaveBeenCalled();
    expect(jobs.epochs).not.toHaveBeenCalled();
    expect(chatInfo).not.toHaveBeenCalled();
  });
});
