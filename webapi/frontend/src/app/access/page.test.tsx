import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const me = vi.fn();
const myRequest = vi.fn();
const requestAccess = vi.fn();
let search = '';
vi.mock('next/navigation', () => ({ useSearchParams: () => new URLSearchParams(search) }));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => me() },
      placement: {
        ...actual.api.placement,
        myRequest: () => myRequest(),
        requestAccess: (...a: unknown[]) => requestAccess(...a),
      },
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
  beforeEach(() => {
    vi.clearAllMocks();
    search = '';
  });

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

  describe('an invite link', () => {
    const onboarding = () => {
      me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: true, placement: { identity: 'zoe@uni.example' } });
      myRequest.mockResolvedValue({ identity: 'zoe@uni.example', request: null });
      requestAccess.mockResolvedValue({ identity: 'zoe@uni.example', request: null });
    };
    const requested = async () => {
      const form = await screen.findByRole('region', { name: 'Request access' });
      fireEvent.click(within(form).getByRole('button', { name: 'Request access' }));
      await waitFor(() => expect(requestAccess).toHaveBeenCalledTimes(1));
      return (requestAccess.mock.calls[0][0] as { projects: string[] }).projects;
    };

    it('starts the request with the projects it names', async () => {
      onboarding();
      search = 'project=cs101&project=ml-lab,Bio_2';
      renderPage();
      const form = await screen.findByRole('region', { name: 'Request access' });
      expect(within(form).getByRole('list', { name: 'Requested projects' }).textContent).toBe('cs101×ml-lab×Bio_2×');
      // Nothing is filed until the person asks.
      expect(requestAccess).not.toHaveBeenCalled();
      // They can still drop one.
      fireEvent.click(within(form).getByRole('button', { name: 'Remove ml-lab' }));
      expect(await requested()).toEqual(['cs101', 'Bio_2']);
    });

    it('drops names that are not project names, repeats, and any past the limit', async () => {
      onboarding();
      const many = Array.from({ length: 12 }, (_, i) => `p${i}`).join(',');
      search = new URLSearchParams([
        ['project', 'bad name'],
        ['project', 'quo"te'],
        ['project', 'x'.repeat(65)],
        ['project', 'ok,,OK, '],
        ['project', many],
      ]).toString();
      renderPage();
      expect(await requested()).toEqual(['ok', 'p0', 'p1', 'p2', 'p3', 'p4', 'p5', 'p6', 'p7', 'p8']);
    });

    it('does nothing for somebody with a pending request', async () => {
      onboarding();
      myRequest.mockResolvedValue({
        identity: 'zoe@uni.example',
        request: { id: 1, status: 'pending', projects: ['physics'], created_at: '2026-01-01T00:00:00Z' },
      });
      search = 'project=cs101';
      renderPage();
      expect(await screen.findByRole('region', { name: 'Access requested' })).toBeTruthy();
      expect(screen.queryByRole('region', { name: 'Request access' })).toBeNull();
      expect(screen.queryByText('cs101')).toBeNull();
    });

    it('does nothing for somebody with an account', async () => {
      me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: false, access: [] });
      search = 'project=cs101';
      renderPage();
      expect(await screen.findByText(/You have access to this access point/)).toBeTruthy();
      expect(myRequest).not.toHaveBeenCalled();
      expect(screen.queryByText('cs101')).toBeNull();
    });
  });
});
