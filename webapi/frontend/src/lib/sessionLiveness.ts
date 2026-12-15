'use client';

// Whether the interactive session a page shows has ended, or the server
// is only out of reach for now.
//
// While the API server restarts, a poll can fail with a network error,
// 502 or 503, or 404 from the ingress or a pod not yet serving (not
// always as our JSON). None of those says the session ended, and a page
// that took one 404 for the end gave up on a desktop that ran on.
//
// So a session has ended when the server says so (the page's `ended`),
// or when lookups answer 404 GONE_AFTER_NOT_FOUND times, the first and
// last at least GONE_AFTER_MS apart, with no success between. Other
// failures neither count toward that nor reset it. Each failure is
// retried, backing off from RETRY_FIRST_MS to RETRY_MAX_MS, and the page
// shows a note that it is reconnecting rather than an error.

import { useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query';

import { ApiError } from '@/lib/api';

export const GONE_AFTER_NOT_FOUND = 3;
export const GONE_AFTER_MS = 30_000;
export const RETRY_FIRST_MS = 1_000;
export const RETRY_MAX_MS = 10_000;

export interface SessionHealth {
  // Lookups that have failed in a row.
  failures: number;
  // 404s since the last success, and when the first of them came.
  notFound: number;
  notFoundSince: number | null;
  // The 404s have gone on long enough: the session has ended.
  gone: boolean;
  // The latest failure; null after a success.
  error: unknown;
}

export const HEALTHY: SessionHealth = {
  failures: 0,
  notFound: 0,
  notFoundSince: null,
  gone: false,
  error: null,
};

export function isNotFound(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404;
}

// isTransient says whether a failed request is worth asking again
// quietly: anything that is not an answer from our API (the network,
// or a body that was not our JSON), and the statuses a restart gives.
export function isTransient(e: unknown): boolean {
  if (!(e instanceof ApiError)) return true;
  return e.status === 404 || e.status === 408 || e.status === 429 || e.status >= 500;
}

// recordFailure is health after one more failed lookup, at now.
export function recordFailure(prev: SessionHealth, error: unknown, now: number): SessionHealth {
  const notFound = isNotFound(error) ? prev.notFound + 1 : prev.notFound;
  const notFoundSince = isNotFound(error) ? (prev.notFoundSince ?? now) : prev.notFoundSince;
  return {
    failures: prev.failures + 1,
    notFound,
    notFoundSince,
    gone:
      prev.gone ||
      (notFound >= GONE_AFTER_NOT_FOUND &&
        notFoundSince !== null &&
        now - notFoundSince >= GONE_AFTER_MS),
    error,
  };
}

// retryDelay is how long to wait before the next lookup after this many
// failures in a row.
export function retryDelay(failures: number): number {
  if (failures <= 0) return 0;
  return Math.min(RETRY_FIRST_MS * 2 ** (failures - 1), RETRY_MAX_MS);
}

export interface SessionLookup<T> {
  // The last answer, kept through failures.
  data: T | undefined;
  isLoading: boolean;
  // The session has ended: the server said so, or 404s went on.
  ended: boolean;
  // The last lookup failed in a way a restart explains.
  reconnecting: boolean;
  // The last lookup failed in a way worth showing.
  error: Error | null;
  refetch: () => void;
}

// useSessionLookup polls one session's lookup and applies the rule
// above. interval is the cadence while the server answers (false to
// stop); a failure polls again on its own backoff whatever it says.
export function useSessionLookup<T>(opts: {
  queryKey: QueryKey;
  queryFn: () => Promise<T>;
  enabled: boolean;
  interval: (data: T | undefined) => number | false;
  ended?: (data: T) => boolean;
  staleTime?: number;
}): SessionLookup<T> {
  const qc = useQueryClient();
  // Its own cache entry, beside the session's, so that the session's
  // keeps the shape other readers of it (the job watch) expect.
  const healthKey = ['session-health', ...opts.queryKey];
  const { data: health } = useQuery({
    queryKey: healthKey,
    queryFn: () => qc.getQueryData<SessionHealth>(healthKey) ?? HEALTHY,
    initialData: HEALTHY,
    enabled: false,
    staleTime: Infinity,
  });
  const { ended: endedBy, interval, queryFn } = opts;

  const query = useQuery({
    queryKey: opts.queryKey,
    queryFn: async () => {
      try {
        const d = await queryFn();
        qc.setQueryData<SessionHealth>(healthKey, HEALTHY);
        return d;
      } catch (e) {
        qc.setQueryData<SessionHealth>(healthKey, (h) => recordFailure(h ?? HEALTHY, e, Date.now()));
        throw e;
      }
    },
    enabled: opts.enabled,
    staleTime: opts.staleTime,
    retry: false,
    refetchInterval: (q) => {
      const h = qc.getQueryData<SessionHealth>(healthKey) ?? HEALTHY;
      const d = q.state.data as T | undefined;
      if (h.gone || (d !== undefined && endedBy?.(d))) return false;
      if (h.failures > 0) return retryDelay(h.failures);
      return interval(d);
    },
  });

  const data = query.data as T | undefined;
  const ended = health.gone || (data !== undefined && (endedBy?.(data) ?? false));
  const failing = !ended && health.failures > 0;
  return {
    data,
    isLoading: query.isLoading,
    ended,
    reconnecting: failing && isTransient(health.error),
    error:
      failing && !isTransient(health.error)
        ? health.error instanceof Error
          ? health.error
          : new Error(String(health.error))
        : null,
    refetch: query.refetch,
  };
}
