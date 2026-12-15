import { act, render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, UnexpectedResponseError, type AppSummary } from '@/lib/api';
import DesktopDetailClient from './DesktopDetailClient';

vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => '/interactive/desktop/abc',
}));
vi.mock('@/lib/useResolvedParams', () => ({ useResolvedParams: () => ({ id: 'abc' }) }));
vi.mock('@/components/AppsBlockedNotice', () => ({
  AppsBlockedNotice: () => null,
  useAppsBlockedBySuperuser: () => false,
}));
vi.mock('./DesktopViewer', () => ({ DesktopViewer: () => <div data-testid="viewer" /> }));

// Plain functions, not vi.fn: the answer each case wants, and how many
// times the page asked.
const answer = vi.hoisted(() => ({
  calls: 0,
  get: (_id: string): Promise<unknown> => Promise.reject(new Error('unset')),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      apps: {
        ...actual.api.apps,
        get: (id: string) => {
          answer.calls++;
          return answer.get(id);
        },
      },
    },
  };
});

const running = {
  id: 'abc',
  type: 'desktop',
  state: 'running',
  job_id: '1.0',
  url: '/api/v1/jobs/1.0/proxy/unix/desktop.sock/',
} as unknown as AppSummary;

const ok = (v: unknown) => () => Promise.resolve(v);
const fail = (e: unknown) => () => Promise.reject(e);

// Small steps: one large advance does not give React and react-query
// the turns they need to schedule the next poll.
async function step(ms: number) {
  for (let t = 0; t < ms; t += 100) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
  }
}

function renderPage() {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DesktopDetailClient />
    </QueryClientProvider>,
  );
}

const ended = () => screen.queryByText('This session has ended.');
const viewer = () => screen.queryByTestId('viewer');
const reconnecting = () => screen.queryByText('Reconnecting to the server…');

describe('desktop page', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    // The middle of the jitter: each wait is its backoff exactly.
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    answer.calls = 0;
    answer.get = ok(running);
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  // A server restarting answers 404 for a moment; the session is fine.
  it('does not end the session on one 404', async () => {
    renderPage();
    await step(200);
    expect(viewer()).not.toBeNull();

    answer.get = fail(new ApiError(404, 'no such app'));
    await step(3_000);
    expect(reconnecting()).not.toBeNull();
    expect(viewer()).not.toBeNull();
    expect(ended()).toBeNull();

    answer.get = ok(running);
    await step(1_500);
    expect(reconnecting()).toBeNull();
    expect(viewer()).not.toBeNull();
    expect(ended()).toBeNull();
  });

  // A removed job leaves the queue and its session answers 404 from
  // then on: once that has gone on, the viewer goes and polling stops.
  it('ends the session once 404s persist', async () => {
    renderPage();
    await step(200);
    answer.get = fail(new ApiError(404, 'no such app'));

    await step(20_000);
    expect(ended()).toBeNull();
    expect(viewer()).not.toBeNull();

    await step(20_000);
    expect(ended()).not.toBeNull();
    expect(viewer()).toBeNull();
    expect(reconnecting()).toBeNull();
    expect(screen.queryByText(/Could not load this session/)).toBeNull();

    const calls = answer.calls;
    await step(30_000);
    expect(answer.calls).toBe(calls);
  });

  // Our API's own 404, twice a few seconds apart, is the session gone:
  // the page says so promptly rather than after half a minute.
  it('ends the session on two of our own 404s a few seconds apart', async () => {
    renderPage();
    await step(200);
    answer.get = fail(Object.assign(new ApiError(404, 'no such app'), { fromServer: true }));

    // The next poll, at 3s, is the first 404; the one after waits until
    // a second would settle it.
    await step(5_000);
    expect(answer.calls).toBe(2);
    expect(ended()).toBeNull();
    expect(viewer()).not.toBeNull();

    await step(1_500);
    expect(answer.calls).toBe(3);
    expect(ended()).not.toBeNull();
    expect(viewer()).toBeNull();
  });

  // A success that is not our JSON is a proxy's sign-in page: asking
  // again will not help, so the page says to sign in.
  it('asks the reader to sign in when the answer is not the API', async () => {
    renderPage();
    await step(200);
    answer.get = fail(new UnexpectedResponseError(200));
    await step(3_500);
    expect(screen.getByRole('link', { name: /sign in again/i })).toBeTruthy();
    expect(screen.getByText(/login may have expired/i)).toBeTruthy();
    expect(reconnecting()).toBeNull();
    expect(ended()).toBeNull();
  });

  it('ends the session when the server says it has ended', async () => {
    renderPage();
    await step(200);
    answer.get = ok({ ...running, state: 'ended', url: undefined, detail: 'removed' });
    await step(3_000);
    expect(ended()).not.toBeNull();
    expect(screen.getByText('removed')).toBeTruthy();
    expect(viewer()).toBeNull();

    const calls = answer.calls;
    await step(30_000);
    expect(answer.calls).toBe(calls);
  });

  it('keeps polling through 502s, 503s and network errors, and says it is reconnecting', async () => {
    renderPage();
    await step(200);
    const failures = [
      new ApiError(502, 'bad gateway'),
      new ApiError(503, 'unavailable'),
      new TypeError('Failed to fetch'),
    ];
    let n = 0;
    answer.get = () => Promise.reject(failures[n++ % failures.length]);

    await step(3_000);
    expect(reconnecting()).not.toBeNull();
    expect(screen.queryByText(/Could not load this session/)).toBeNull();
    expect(viewer()).not.toBeNull();

    // A minute of it: still asking, at least every 10s give or take its
    // jitter, and never ended.
    await step(60_000);
    const calls = answer.calls;
    await step(13_000);
    expect(answer.calls).toBeGreaterThan(calls);
    expect(ended()).toBeNull();
    expect(viewer()).not.toBeNull();

    answer.get = ok(running);
    await step(13_000);
    expect(reconnecting()).toBeNull();
    expect(viewer()).not.toBeNull();
  });

  it('reports an error a restart does not explain', async () => {
    answer.get = fail(new ApiError(403, 'Forbidden'));
    renderPage();
    await step(200);
    expect(screen.getByText(/Could not load this session: Forbidden/)).toBeTruthy();
    expect(reconnecting()).toBeNull();
    expect(ended()).toBeNull();
  });
});
