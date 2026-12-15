import { act, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { AppSummary } from '@/lib/api';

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

// A plain function, not a vi.fn: the answer each case wants.
const answer = vi.hoisted(() => ({ get: (_id: string): Promise<unknown> => Promise.reject(new Error('unset')) }));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, apps: { ...actual.api.apps, get: (id: string) => answer.get(id) } } };
});

const running = {
  id: 'abc',
  type: 'desktop',
  state: 'running',
  job_id: '1.0',
  url: '/api/v1/jobs/1.0/proxy/unix/desktop.sock/',
} as unknown as AppSummary;

describe('desktop page', () => {

  // A removed job leaves the queue, so the session answers 404 from then
  // on: the page must stop showing (and reconnecting) the viewer.
  it('takes the viewer away once the session is gone', async () => {
    answer.get = () => Promise.resolve(running);
    const { default: DesktopDetailClient } = await import('./DesktopDetailClient');
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } });
    render(
      <QueryClientProvider client={client}>
        <DesktopDetailClient />
      </QueryClientProvider>,
    );
    await screen.findByTestId('viewer');

    const { ApiError } = await import('@/lib/api');
    answer.get = () => Promise.reject(new ApiError(404, 'no such app'));
    await act(async () => {
      await client.refetchQueries({ queryKey: ['apps', 'abc'] }, { throwOnError: false }).catch(() => undefined);
    });

    await waitFor(() => expect(screen.queryByTestId('viewer')).toBeNull());
    expect(screen.getByText('This session has ended.')).toBeTruthy();
    expect(screen.queryByText(/Could not load this session/)).toBeNull();
  });

  it('still reports other errors', async () => {
    const { ApiError } = await import('@/lib/api');
    answer.get = () => Promise.reject(new ApiError(500, 'boom'));
    const { default: DesktopDetailClient } = await import('./DesktopDetailClient');
    const client = new QueryClient({ defaultOptions: { queries: { retryDelay: 0 } } });
    render(
      <QueryClientProvider client={client}>
        <DesktopDetailClient />
      </QueryClientProvider>,
    );
    // Other errors are retried before they show.
    await screen.findByText(/Could not load this session: boom/);
  });
});
