import { describe, expect, it } from 'vitest';

import { ApiError } from '@/lib/api';
import {
  GONE_AFTER_MS,
  GONE_AFTER_NOT_FOUND,
  HEALTHY,
  isTransient,
  recordFailure,
  retryDelay,
  RETRY_MAX_MS,
  type SessionHealth,
} from '@/lib/sessionLiveness';

const notFound = new ApiError(404, 'no such app');

function failAt(times: number[], errors: unknown[] = times.map(() => notFound)): SessionHealth {
  return times.reduce((h, t, i) => recordFailure(h, errors[i], t), HEALTHY);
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
