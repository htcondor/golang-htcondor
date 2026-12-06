import { act, render, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import { ApiError } from '@/lib/api';
import { backoffDelay, runLongPoll, useLongPollQuery } from '@/lib/longPoll';

// The loop that follows a list the server holds until it changes: the
// version carried from one request to the next, the plain requests to a
// server that gives none, the backoff after errors, and the end of it
// all when the page goes away.

type Answer = { n: number; version?: string };

// script answers each fetch in turn from answers, then waits until the
// signal aborts; calls records each fetch's after.
function script(answers: (Answer | Error)[]) {
  const calls: (string | undefined)[] = [];
  const signals: AbortSignal[] = [];
  const fetch = vi.fn((after: string | undefined, signal: AbortSignal) => {
    calls.push(after);
    signals.push(signal);
    const next = answers.shift();
    if (next === undefined) {
      return new Promise<Answer>((_, reject) => {
        signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')), { once: true });
      });
    }
    return next instanceof Error ? Promise.reject(next) : Promise.resolve(next);
  });
  return { fetch, calls, signals };
}

function loop(answers: (Answer | Error)[], extra: Partial<Parameters<typeof runLongPoll<Answer>>[0]> = {}) {
  const ac = new AbortController();
  const s = script(answers);
  const sleeps: number[] = [];
  const data: Answer[] = [];
  const errors: unknown[] = [];
  const done = runLongPoll<Answer>({
    fetch: s.fetch,
    version: (d) => d.version,
    onData: (d) => data.push(d),
    onError: (e) => errors.push(e),
    signal: ac.signal,
    fallbackMs: 30_000,
    sleep: (ms) => {
      sleeps.push(ms);
      return Promise.resolve();
    },
    random: () => 0.5,
    now: () => 0,
    ...extra,
  });
  return { ac, ...s, sleeps, data, errors, done };
}

describe('runLongPoll', () => {
  it('asks again at once with the version of each answer', async () => {
    const l = loop([{ n: 1, version: 'a' }, { n: 2, version: 'a' }, { n: 3, version: 'b' }]);
    await waitFor(() => expect(l.calls).toHaveLength(4));
    expect(l.calls).toEqual([undefined, 'a', 'a', 'b']);
    expect(l.data.map((d) => d.n)).toEqual([1, 2, 3]);
    // Only the least gap between requests, as the clock never moves.
    expect(l.sleeps).toEqual([500, 500, 500]);
    l.ac.abort();
    await l.done;
  });

  it('asks a server that gives no version plainly, every fallbackMs', async () => {
    const l = loop([{ n: 1 }, { n: 2 }]);
    await waitFor(() => expect(l.calls).toHaveLength(3));
    expect(l.calls).toEqual([undefined, undefined, undefined]);
    expect(l.sleeps).toEqual([30_000, 30_000]);
    l.ac.abort();
    await l.done;
  });

  it('backs off after errors, with jitter, longer after a 429, and keeps its version', async () => {
    const l = loop([
      { n: 1, version: 'a' },
      new Error('down'),
      new Error('down'),
      new ApiError(429, 'too many'),
      { n: 2, version: 'a' },
    ]);
    await waitFor(() => expect(l.calls).toHaveLength(6));
    expect(l.calls).toEqual([undefined, 'a', 'a', 'a', 'a', 'a']);
    expect(l.errors).toHaveLength(3);
    // 1 s, 2 s, then 4 s raised to the 429 floor of 5 s; each at 3/4
    // with random() at 0.5.
    expect(l.sleeps).toEqual([500, 750, 1500, 5000, 500]);
    l.ac.abort();
    await l.done;
  });

  it('stops when aborted, with the request in flight aborted', async () => {
    const l = loop([{ n: 1, version: 'a' }]);
    await waitFor(() => expect(l.calls).toHaveLength(2));
    l.ac.abort();
    await l.done;
    expect(l.signals[1].aborted).toBe(true);
    expect(l.errors).toHaveLength(0);
    expect(l.fetch).toHaveBeenCalledTimes(2);
  });
});

describe('backoffDelay', () => {
  it('doubles to its cap and keeps at least half', () => {
    expect(backoffDelay(1, 1000, 60_000, () => 0)).toBe(500);
    expect(backoffDelay(1, 1000, 60_000, () => 1)).toBe(1000);
    expect(backoffDelay(3, 1000, 60_000, () => 1)).toBe(4000);
    expect(backoffDelay(20, 1000, 60_000, () => 1)).toBe(60_000);
  });
});

function Probe({ fetch, enabled = true }: { fetch: (after: string | undefined, s: AbortSignal) => Promise<Answer>; enabled?: boolean }) {
  const q = useLongPollQuery<Answer>({ queryKey: ['probe'], fetch, version: (d) => d.version, enabled, fallbackMs: 30_000 });
  return <div data-testid="n">{q.data ? String(q.data.n) : q.isLoading ? 'loading' : 'none'}</div>;
}

describe('useLongPollQuery', () => {
  it('shows each answer, carries its version, and aborts the request in flight on unmount', async () => {
    const s = script([{ n: 1, version: 'a' }, { n: 2, version: 'b' }]);
    const client = new QueryClient();
    const view = render(
      <QueryClientProvider client={client}>
        <Probe fetch={s.fetch} />
      </QueryClientProvider>,
    );
    // Half a second apart, the least gap between requests.
    await waitFor(() => expect(view.getByTestId('n')).toHaveTextContent('2'), { timeout: 5000 });
    await waitFor(() => expect(s.calls).toEqual([undefined, 'a', 'b']), { timeout: 5000 });
    expect(client.getQueryData(['probe'])).toEqual({ n: 2, version: 'b' });
    view.unmount();
    expect(s.signals[2].aborted).toBe(true);
  });

  it('stops while the tab is hidden, and starts over plainly when it is shown', async () => {
    const s = script([{ n: 1, version: 'a' }]);
    const view = render(
      <QueryClientProvider client={new QueryClient()}>
        <Probe fetch={s.fetch} />
      </QueryClientProvider>,
    );
    await waitFor(() => expect(s.calls).toEqual([undefined, 'a']), { timeout: 5000 });
    try {
      act(() => focusManager.setFocused(false));
      expect(s.signals[1].aborted).toBe(true);
      act(() => focusManager.setFocused(true));
      await waitFor(() => expect(s.calls).toEqual([undefined, 'a', undefined]));
      expect(view.getByTestId('n')).toHaveTextContent('1');
    } finally {
      act(() => focusManager.setFocused(undefined));
      view.unmount();
    }
  });

  it('asks nothing while not enabled', () => {
    const s = script([{ n: 1, version: 'a' }]);
    const view = render(
      <QueryClientProvider client={new QueryClient()}>
        <Probe fetch={s.fetch} enabled={false} />
      </QueryClientProvider>,
    );
    expect(view.getByTestId('n')).toHaveTextContent('none');
    expect(s.fetch).not.toHaveBeenCalled();
  });
});
