import { afterEach, describe, expect, it, vi } from 'vitest';

import { api, ApiError } from './api';

// A session that must select a project is answered 409 project_required.
// It is not signed out: the call fails with that reason and the page stays
// where it is, where the project switcher asks for a project.
describe('a session that must select a project', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('is told so and not sent to log in', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response(
            JSON.stringify({ error: 'project_required', message: 'Choose a project.', code: 409 }),
            { status: 409, headers: { 'Content-Type': 'application/json' } },
          ),
      ),
    );
    const before = window.location.href;
    const err = await api.apps.get('abc').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(409);
    expect((err as ApiError).projectRequired).toBe(true);
    expect(window.location.href).toBe(before);
  });
});
