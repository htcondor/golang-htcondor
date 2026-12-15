import { act, render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, type AppSummary } from '@/lib/api';
import VSCodeDetailClient from './VSCodeDetailClient';

vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(),
  usePathname: () => '/interactive/vscode/abc',
}));
vi.mock('@/lib/useResolvedParams', () => ({ useResolvedParams: () => ({ id: 'abc' }) }));
vi.mock('@/components/AppsBlockedNotice', () => ({
  AppsBlockedNotice: () => null,
  useAppsBlockedBySuperuser: () => false,
}));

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

// Waiting for a slot: the page polls it.
const waiting = {
  id: 'abc',
  type: 'code-server',
  state: 'waiting',
  job_id: '1.0',
  detail: 'waiting for a slot',
} as unknown as AppSummary;

const running = {
  ...waiting,
  state: 'running',
  detail: undefined,
  url: '/api/v1/jobs/1.0/proxy/unix/code-server.sock/',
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

function renderPage(): QueryClient {
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <VSCodeDetailClient />
    </QueryClientProvider>,
  );
  return client;
}

const ended = () => screen.queryByText('This session has ended.');
const waitingNote = () => screen.queryByText('Waiting for a slot…');
const editor = () => screen.queryByTitle('VS Code');
const reconnecting = () => screen.queryByText('Reconnecting to the server…');

describe('VS Code page', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    // The middle of the jitter: each wait is its backoff exactly.
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
    answer.calls = 0;
    answer.get = ok(waiting);
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('does not end the session on one 404', async () => {
    renderPage();
    await step(200);
    expect(waitingNote()).not.toBeNull();

    answer.get = fail(new ApiError(404, 'no such app'));
    await step(3_000);
    expect(reconnecting()).not.toBeNull();
    expect(waitingNote()).not.toBeNull();
    expect(ended()).toBeNull();
    expect(screen.queryByText(/Could not load this session/)).toBeNull();

    answer.get = ok(waiting);
    await step(1_500);
    expect(reconnecting()).toBeNull();
    expect(ended()).toBeNull();
  });

  it('ends the session once 404s persist', async () => {
    renderPage();
    await step(200);
    answer.get = fail(new ApiError(404, 'no such app'));
    await step(20_000);
    expect(ended()).toBeNull();
    await step(20_000);
    expect(ended()).not.toBeNull();
    expect(waitingNote()).toBeNull();
    const calls = answer.calls;
    await step(30_000);
    expect(answer.calls).toBe(calls);
  });

  // One 404 of our own, then the session again: not ended. Two, a few
  // seconds apart: ended, without waiting out the half minute a 404
  // from something in front of the API gets.
  it('ends the session on our own 404 only once it is repeated', async () => {
    const ours = () => Object.assign(new ApiError(404, 'no such app'), { fromServer: true });
    renderPage();
    await step(200);
    answer.get = fail(ours());
    await step(3_500);
    answer.get = ok(waiting);
    await step(3_500);
    expect(ended()).toBeNull();
    expect(reconnecting()).toBeNull();
    expect(waitingNote()).not.toBeNull();

    answer.get = fail(ours());
    await step(7_000);
    expect(ended()).not.toBeNull();
    expect(waitingNote()).toBeNull();
  });

  it('ends the session when the server says it has ended', async () => {
    renderPage();
    await step(200);
    answer.get = ok({ ...waiting, state: 'ended', detail: 'removed' });
    await step(3_000);
    expect(ended()).not.toBeNull();
    expect(screen.getByText('removed')).toBeTruthy();
  });

  it('keeps polling through 502s and network errors, and says it is reconnecting', async () => {
    renderPage();
    await step(200);
    const failures = [new ApiError(502, 'bad gateway'), new TypeError('Failed to fetch')];
    let n = 0;
    answer.get = () => Promise.reject(failures[n++ % failures.length]);
    await step(3_000);
    expect(reconnecting()).not.toBeNull();
    await step(60_000);
    const calls = answer.calls;
    await step(13_000);
    expect(answer.calls).toBeGreaterThan(calls);
    expect(ended()).toBeNull();
    expect(screen.queryByText(/Could not load this session/)).toBeNull();

    answer.get = ok(running);
    await step(13_000);
    expect(reconnecting()).toBeNull();
    expect(editor()).not.toBeNull();
  });

  // The editor is mounted and not polled; a lookup that fails while the
  // server restarts must not take it away, and is asked again.
  it('keeps the editor through a failed lookup', async () => {
    answer.get = ok(running);
    const client = renderPage();
    await step(200);
    expect(editor()).not.toBeNull();

    answer.get = fail(new ApiError(502, 'bad gateway'));
    await act(async () => {
      await client.refetchQueries({ queryKey: ['apps', 'abc'] }).catch(() => undefined);
    });
    await step(200);
    expect(editor()).not.toBeNull();
    expect(reconnecting()).not.toBeNull();

    answer.get = ok(running);
    await step(1_500);
    expect(reconnecting()).toBeNull();
    expect(editor()).not.toBeNull();
  });
});
