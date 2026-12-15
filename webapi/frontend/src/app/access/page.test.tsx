import { render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const me = vi.fn();
const myRequest = vi.fn();
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => me() },
      placement: { ...actual.api.placement, myRequest: () => myRequest() },
    },
  };
});

const { default: AccessPage } = await import('./page');

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <AccessPage />
    </QueryClientProvider>,
  );
}

describe('the Access page', () => {
  beforeEach(() => vi.clearAllMocks());

  it('asks an onboarding session to request access', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: true, placement: { identity: 'zoe@uni.example' } });
    myRequest.mockResolvedValue({ identity: 'zoe@uni.example', request: null });
    renderPage();
    expect(await screen.findByText(/not linked to an account on this access point/)).toBeTruthy();
    expect((await screen.findByTestId('access-last-checked')).textContent).toMatch(/Last checked at/);
    expect(screen.queryByRole('button', { name: 'Check again' })).toBeNull();
    expect(myRequest).toHaveBeenCalled();
  });

  it('checks an onboarding session again on its own', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: true, placement: { identity: 'zoe@uni.example' } });
      myRequest.mockResolvedValue({ identity: 'zoe@uni.example', request: null });
      renderPage();
      await screen.findByText(/not linked to an account on this access point/);
      const before = me.mock.calls.length;
      await vi.advanceTimersByTimeAsync(31_000);
      await waitFor(() => expect(me.mock.calls.length).toBeGreaterThan(before));
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not keep checking a full session', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: false, access: [] });
      renderPage();
      await waitFor(() => expect(me).toHaveBeenCalled());
      const before = me.mock.calls.length;
      await vi.advanceTimersByTimeAsync(61_000);
      expect(me.mock.calls.length).toBe(before);
    } finally {
      vi.useRealTimers();
    }
  });

  it('picks up an approval quickly and then links to the console', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const onboarding = { authenticated: true, is_admin: false, placement_only: true, placement: { identity: 'zoe@uni.example' } };
      me.mockResolvedValue(onboarding);
      myRequest.mockResolvedValue({
        identity: 'zoe@uni.example',
        request: { id: 1, status: 'approved', account: 'zoe@ap.example', projects: [], created_at: '2026-12-01T00:00:00Z' },
      });
      renderPage();
      expect(await screen.findByText(/Your access is being set up/)).toBeTruthy();
      expect(screen.queryByText(/Fill in the form below/)).toBeNull();
      expect(screen.queryByRole('link', { name: 'Open the web console' })).toBeNull();

      me.mockResolvedValue({ authenticated: true, is_admin: false, username: 'zoe@ap.example', access: [] });
      await vi.advanceTimersByTimeAsync(6_000);
      expect(await screen.findByRole('link', { name: 'Open the web console' })).toHaveAttribute('href', '/');
    } finally {
      vi.useRealTimers();
    }
  });

  it('tells a provisional account when its access ends', async () => {
    const soon = new Date(Date.now() + 3 * 24 * 60 * 60 * 1000).toISOString();
    me.mockResolvedValue({
      authenticated: true, is_admin: false, username: 'zoe@ap.example',
      access: [{ group: 'access:provisional', provisional: true, expires_at: soon }],
    });
    renderPage();
    expect(await screen.findByText(/Your access is provisional and ends on/)).toBeTruthy();
    expect(screen.getByText(/in 3 days/)).toBeTruthy();
    expect(myRequest).not.toHaveBeenCalled();
  });
});
