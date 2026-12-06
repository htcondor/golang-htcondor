// Following a list the server answers for when it changes: each request
// names the version the page has (after), and the server holds it until
// the list differs or its wait runs out, then the page asks again at
// once. A server that answers with no version does not wait; the page
// then asks plainly every fallbackMs. Errors, a 429 among them, are
// retried after a backoff with jitter, so pages refused together do not
// come back together.

import { useEffect, useRef, useState } from 'react';
import { focusManager, useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query';
import { ApiError } from '@/lib/api';

export interface LongPollOptions<T> {
  // fetch asks once; after is the version the page has, if any.
  fetch: (after: string | undefined, signal: AbortSignal) => Promise<T>;
  version: (data: T) => string | undefined;
  onData: (data: T) => void;
  onError: (err: unknown) => void;
  // Ends the loop, and the request in flight.
  signal: AbortSignal;
  // Between plain requests to a server that gives no version.
  fallbackMs: number;
  // The least time between two requests, so a server that keeps
  // answering at once is not asked in a tight loop.
  minGapMs?: number;
  backoffBaseMs?: number;
  backoffMaxMs?: number;
  // The floor of the backoff after a 429.
  tooManyMs?: number;
  random?: () => number;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
  now?: () => number;
}

// abortableSleep waits ms, or until signal aborts.
export function abortableSleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted || ms <= 0) {
      resolve();
      return;
    }
    const done = () => {
      clearTimeout(timer);
      signal.removeEventListener('abort', done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal.addEventListener('abort', done, { once: true });
  });
}

// backoffDelay is the wait before retry number failures (1 for the
// first): doubling from base up to max, then a random half of it to all
// of it.
export function backoffDelay(failures: number, base: number, max: number, random: () => number): number {
  const full = Math.min(max, base * 2 ** Math.max(0, failures - 1));
  return full / 2 + (random() * full) / 2;
}

// runLongPoll asks until signal aborts. It never rejects.
export async function runLongPoll<T>(o: LongPollOptions<T>): Promise<void> {
  const sleep = o.sleep ?? abortableSleep;
  const random = o.random ?? Math.random;
  const now = o.now ?? Date.now;
  const minGap = o.minGapMs ?? 500;
  const base = o.backoffBaseMs ?? 1_000;
  const max = o.backoffMaxMs ?? 60_000;
  const tooMany = o.tooManyMs ?? 5_000;
  let after: string | undefined;
  let failures = 0;
  while (!o.signal.aborted) {
    const started = now();
    let data: T;
    try {
      data = await o.fetch(after, o.signal);
    } catch (err) {
      if (o.signal.aborted) return;
      failures++;
      o.onError(err);
      let delay = backoffDelay(failures, base, max, random);
      if (err instanceof ApiError && err.status === 429) delay = Math.max(delay, tooMany);
      await sleep(delay, o.signal);
      continue;
    }
    if (o.signal.aborted) return;
    failures = 0;
    o.onData(data);
    after = o.version(data);
    if (!after) {
      await sleep(o.fallbackMs, o.signal);
      continue;
    }
    const took = now() - started;
    if (took < minGap) await sleep(minGap - took, o.signal);
  }
}

export interface LongPollQuery<T> {
  data: T | undefined;
  error: Error | null;
  isLoading: boolean;
}

// useLongPollQuery follows queryKey's data with runLongPoll while
// enabled and the tab is visible, keeping it in the query cache so other
// components read and update it as before. It stops when the page
// unmounts or the tab is hidden, and starts over with a plain request
// when the tab is shown again.
export function useLongPollQuery<T>(opts: {
  queryKey: QueryKey;
  fetch: (after: string | undefined, signal: AbortSignal) => Promise<T>;
  version: (data: T) => string | undefined;
  enabled: boolean;
  fallbackMs: number;
}): LongPollQuery<T> {
  const qc = useQueryClient();
  const { data } = useQuery<T, Error>({
    queryKey: opts.queryKey,
    queryFn: ({ signal }) => opts.fetch(undefined, signal),
    // The loop below fills it.
    enabled: false,
  });
  const [error, setError] = useState<Error | null>(null);
  const [visible, setVisible] = useState(() => focusManager.isFocused());
  useEffect(() => focusManager.subscribe((focused) => setVisible(focused)), []);
  // The latest of what changes on every render, for the loop to read.
  const latest = useRef(opts);
  useEffect(() => {
    latest.current = opts;
  });
  const key = JSON.stringify(opts.queryKey);
  const { enabled, fallbackMs } = opts;
  useEffect(() => {
    if (!enabled || !visible) return;
    const ac = new AbortController();
    void runLongPoll<T>({
      fetch: (after, signal) => latest.current.fetch(after, signal),
      version: (d) => latest.current.version(d),
      onData: (d) => {
        qc.setQueryData<T>(latest.current.queryKey, d);
        setError(null);
      },
      onError: (err) => setError(err instanceof Error ? err : new Error(String(err))),
      signal: ac.signal,
      fallbackMs,
    });
    return () => ac.abort();
  }, [enabled, visible, fallbackMs, key, qc]);
  return { data, error, isLoading: enabled && data === undefined && error === null };
}
