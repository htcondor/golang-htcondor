import { describe, expect, it } from 'vitest';

import { ApiError, UnexpectedResponseError } from '@/lib/api';
import {
  GONE_AFTER_API_MS,
  GONE_AFTER_MS,
  GONE_AFTER_NOT_FOUND,
  HEALTHY,
  isTransient,
  jittered,
  JITTER,
  needsSignIn,
  recordFailure,
  retryDelay,
  RETRY_FIRST_MS,
  RETRY_MAX_MS,
  type SessionHealth,
} from '@/lib/sessionLiveness';

// A 404 that is not our JSON: a page from an ingress, say.
const notFound = new ApiError(404, 'Not Found');
// Our API's own 404.
const ours = Object.assign(new ApiError(404, 'no such app'), { fromServer: true });

function failAt(times: number[], errors: unknown[] = times.map(() => notFound)): SessionHealth {
  return times.reduce((h, t, i) => recordFailure(h, errors[i], t, 0.5), HEALTHY);
}

describe('session liveness', () => {
  it('is not gone on fewer 404s than the count, however long they span', () => {
    const times = Array.from({ length: GONE_AFTER_NOT_FOUND - 1 }, (_, i) => i * GONE_AFTER_MS);
    expect(failAt(times).gone).toBe(false);
  });

  it('is not gone on many 404s close together', () => {
    const times = Array.from({ length: 10 }, (_, i) => i * 1_000);
    expect(failAt(times).gone).toBe(false);
  });

  it('is gone on enough 404s spanning long enough', () => {
    const times = Array.from({ length: GONE_AFTER_NOT_FOUND }, (_, i) =>
      (i * GONE_AFTER_MS) / (GONE_AFTER_NOT_FOUND - 1),
    );
    expect(failAt(times).gone).toBe(true);
  });

  it('does not count other failures toward gone', () => {
    const times = Array.from({ length: 10 }, (_, i) => i * GONE_AFTER_MS);
    const errors = times.map(() => new ApiError(502, 'bad gateway'));
    const h = failAt(times, errors);
    expect(h.gone).toBe(false);
    expect(h.failures).toBe(10);
  });

  it('is gone on two of our own 404s far enough apart', () => {
    expect(failAt([0, GONE_AFTER_API_MS], [ours, ours]).gone).toBe(true);
  });

  it('is not gone on two of our own 404s close together', () => {
    expect(failAt([0, GONE_AFTER_API_MS - 1], [ours, ours]).gone).toBe(false);
  });

  it('is not gone on our own 404s with another failure between', () => {
    const h = failAt([0, 1_000, GONE_AFTER_API_MS], [ours, new ApiError(503, 'x'), ours]);
    expect(h.gone).toBe(false);
  });

  it('asks again just after the second of our 404s would settle it', () => {
    const h = failAt([0], [ours]);
    expect(h.retryIn).toBeGreaterThanOrEqual(GONE_AFTER_API_MS);
    expect(h.retryIn).toBeLessThan(GONE_AFTER_API_MS + 500);
    const next = recordFailure(h, ours, h.retryIn, 0.5);
    expect(next.gone).toBe(true);
  });

  it('backs off with jitter on other failures, drawn once per failure', () => {
    expect(failAt([0]).retryIn).toBe(RETRY_FIRST_MS);
    expect(recordFailure(HEALTHY, notFound, 0, 0).retryIn).toBe(RETRY_FIRST_MS * (1 - JITTER));
    expect(recordFailure(HEALTHY, notFound, 0, 0.999).retryIn).toBeGreaterThan(RETRY_FIRST_MS * 1.2);
    expect(jittered(10_000, 0.5)).toBe(10_000);
  });

  it('takes a success that is not JSON for an expired sign-in, not a restart', () => {
    const e = new UnexpectedResponseError(200);
    expect(needsSignIn(e)).toBe(true);
    expect(isTransient(e)).toBe(false);
    expect(needsSignIn(new TypeError('Failed to fetch'))).toBe(false);
  });

  it('treats the network, 404 and 5xx as transient, and a refusal as not', () => {
    expect(isTransient(new TypeError('Failed to fetch'))).toBe(true);
    expect(isTransient(new SyntaxError('Unexpected token <'))).toBe(true);
    expect(isTransient(new ApiError(404, 'x'))).toBe(true);
    expect(isTransient(new ApiError(502, 'x'))).toBe(true);
    expect(isTransient(new ApiError(503, 'x'))).toBe(true);
    expect(isTransient(new ApiError(403, 'x'))).toBe(false);
    expect(isTransient(new ApiError(400, 'x'))).toBe(false);
  });

  it('backs off to no more than the cap', () => {
    expect(retryDelay(1)).toBe(1_000);
    expect(retryDelay(2)).toBe(2_000);
    expect(retryDelay(50)).toBe(RETRY_MAX_MS);
    expect(RETRY_MAX_MS).toBeLessThanOrEqual(10_000);
  });
});
