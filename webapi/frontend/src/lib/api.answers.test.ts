import { afterEach, describe, expect, it, vi } from 'vitest';

import { api, ApiError, UnexpectedResponseError } from './api';

// What a failed call says about who answered: this API, or something in
// front of it. A session page reads a 404 that is ours as "not there",
// and one that is not -- an ingress page while the server restarts --
// as maybe nothing at all.
describe('fetchJSON tells our answers from others', () => {
  afterEach(() => vi.unstubAllGlobals());

  const answer = (body: string, status: number, type = 'application/json') =>
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(body, { status, headers: { 'Content-Type': type } })),
    );

  it('marks our own JSON error as ours', async () => {
    answer(JSON.stringify({ error: 'Not Found', message: 'no such app', code: 404 }), 404);
    const err = await api.apps.get('abc').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(404);
    expect((err as ApiError).fromServer).toBe(true);
  });

  it('does not mark a page from in front of the API as ours', async () => {
    answer('<html><body>404 Not Found</body></html>', 404, 'text/html');
    const err = await api.apps.get('abc').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).fromServer).toBe(false);
  });

  // An authenticating proxy whose session expired answers its sign-in
  // page with a 200.
  it('reports a success that is not JSON as unexpected', async () => {
    answer('<html><body>Sign in</body></html>', 200, 'text/html');
    const err = await api.apps.get('abc').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(UnexpectedResponseError);
  });
});
