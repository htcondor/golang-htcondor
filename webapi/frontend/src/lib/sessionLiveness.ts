'use client';

// Whether the interactive session a page shows has ended, or the server
// is only out of reach for now.
//
// While the API server restarts, a poll can fail with a network error,
// 502 or 503, or a 404 from the ingress or a pod not yet serving -- a
// page, not our JSON. None of those says the session ended, and a page
// that took one 404 for the end gave up on a desktop that ran on.
//
// A 404 carrying our API's own JSON error is the server saying the
// session is not there: it answers 503, not 404, for what it cannot
// know yet. So a session has ended when:
//   - the server says so (the page's `ended`);
//   - our API answers 404 GONE_AFTER_API_NOT_FOUND times in a row, the
//     first and last at least GONE_AFTER_API_MS apart; or
//   - 404s of any kind go on: GONE_AFTER_NOT_FOUND of them, the first
//     and last at least GONE_AFTER_MS apart, with no success between.
// Each failure is retried, backing off from RETRY_FIRST_MS to
// RETRY_MAX_MS with jitter, and the page shows a note that it is
// reconnecting rather than an error. A success whose body is not JSON is
// most likely a sign-in page from a proxy in front of us, and asks the
// reader to sign in again.

import { useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query';

import { ApiError, UnexpectedResponseError } from '@/lib/api';

export const GONE_AFTER_API_NOT_FOUND = 2;
export const GONE_AFTER_API_MS = 3_000;
export const GONE_AFTER_NOT_FOUND = 3;
export const GONE_AFTER_MS = 30_000;
export const RETRY_FIRST_MS = 1_000;
export const RETRY_MAX_MS = 10_000;
// Each backoff is spread by up to this fraction either way, so pages
// that lost the same server do not all come back at the same moment.
export const JITTER = 0.25;

export interface SessionHealth {
  // Lookups that have failed in a row.
  failures: number;
  // 404s of any kind since the last success, and when the first came.
  notFound: number;
  notFoundSince: number | null;
  // Our API's own 404s in a row, and when the first came.
  apiNotFound: number;
  apiNotFoundSince: number | null;
  // The 404s have gone on long enough: the session has ended.
  gone: boolean;
  // The latest failure; null after a success.
  error: unknown;
  // How long to wait before the next lookup. It is drawn once, when the
  // failure is recorded, so every reading of it agrees.
  retryIn: number;
}

export const HEALTHY: SessionHealth = {
  failures: 0,
  notFound: 0,
  notFoundSince: null,
  apiNotFound: 0,
  apiNotFoundSince: null,
  gone: false,
  error: null,
  retryIn: 0,
};

export function isNotFound(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404;
}

// isApiNotFound: a 404 whose body is our API's own error.
export function isApiNotFound(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404 && e.fromServer === true;
}

// needsSignIn: a success whose body was not JSON, as a proxy's sign-in
// page would be.
export function needsSignIn(e: unknown): boolean {
  return e instanceof UnexpectedResponseError;
}

// isTransient says whether a failed request is worth asking again
// quietly: the network, and the statuses a restart gives.
export function isTransient(e: unknown): boolean {
  if (needsSignIn(e)) return false;
  if (!(e instanceof ApiError)) return true;
  return e.status === 404 || e.status === 408 || e.status === 429 || e.status >= 500;
}

// jittered spreads ms by up to JITTER either way; random is in [0, 1).
export function jittered(ms: number, random: number = Math.random()): number {
  return Math.round(ms * (1 - JITTER + 2 * JITTER * random));
}

// retryDelay is the backoff, before jitter, after this many failures in
// a row.
export function retryDelay(failures: number): number {
  if (failures <= 0) return 0;
  return Math.min(RETRY_FIRST_MS * 2 ** (failures - 1), RETRY_MAX_MS);
}

// recordFailure is health after one more failed lookup, at now.
export function recordFailure(
  prev: SessionHealth,
  error: unknown,
  now: number,
  random: number = Math.random(),
): SessionHealth {
  const nf = isNotFound(error);
  const ours = isApiNotFound(error);
  const notFound = nf ? prev.notFound + 1 : prev.notFound;
  const notFoundSince = nf ? (prev.notFoundSince ?? now) : prev.notFoundSince;
  const apiNotFound = ours ? prev.apiNotFound + 1 : 0;
  const apiNotFoundSince = ours ? (prev.apiNotFoundSince ?? now) : null;
  const failures = prev.failures + 1;
  const gone =
    prev.gone ||
    (apiNotFound >= GONE_AFTER_API_NOT_FOUND &&
      apiNotFoundSince !== null &&
      now - apiNotFoundSince >= GONE_AFTER_API_MS) ||
    (notFound >= GONE_AFTER_NOT_FOUND &&
      notFoundSince !== null &&
      now - notFoundSince >= GONE_AFTER_MS);
  // After our own 404, ask again as soon as a second one would settle
  // it, and no sooner.
  const retryIn = ours
    ? Math.max((apiNotFoundSince ?? now) + GONE_AFTER_API_MS + 150 - now, RETRY_FIRST_MS)
    : jittered(retryDelay(failures), random);
  return { failures, notFound, notFoundSince, apiNotFound, apiNotFoundSince, gone, error, retryIn };
}

export interface SessionLookup<T> {
  // The last answer, kept through failures.
  data: T | undefined;
  isLoading: boolean;
  // The session has ended: the server said so, or 404s went on.
  ended: boolean;
  // The last lookup failed in a way a restart explains.
  reconnecting: boolean;
  // The last lookup answered with something that is not our API, as a
  // proxy does when the reader's sign-in has expired.
  signIn: boolean;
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
      if (h.failures > 0) return h.retryIn;
      return interval(d);
    },
  });

  const data = query.data as T | undefined;
  const ended = health.gone || (data !== undefined && (endedBy?.(data) ?? false));
  const failing = !ended && health.failures > 0;
  const signIn = failing && needsSignIn(health.error);
  return {
    data,
    isLoading: query.isLoading,
    ended,
    reconnecting: failing && isTransient(health.error),
    signIn,
    error:
      failing && !signIn && !isTransient(health.error)
        ? health.error instanceof Error
          ? health.error
          : new Error(String(health.error))
        : null,
    refetch: query.refetch,
  };
}
