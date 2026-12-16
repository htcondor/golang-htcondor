import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const me = vi.fn();
const myRequest = vi.fn();
const requestAccess = vi.fn();
const joinState = vi.fn();
const join = vi.fn();
const withdrawJoin = vi.fn();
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

vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return {
    ...actual,
    projectsApi: {
      ...actual.projectsApi,
      joinState: (...a: unknown[]) => joinState(...a),
      join: (...a: unknown[]) => join(...a),
      withdrawJoin: (...a: unknown[]) => withdrawJoin(...a),
    },
  };
});

const { default: AccessPage } = await import('./page');
const { ApiError } = await import('@/lib/api');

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
    vi.resetAllMocks();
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

    it('keeps a dotted project name', async () => {
      onboarding();
      search = 'project=cs.101&project=.hidden';
      renderPage();
      expect(await requested()).toEqual(['cs.101']);
      expect(joinState).not.toHaveBeenCalled();
    });

    describe('for somebody with an account', () => {
      const NOBODY = { project: 'cs.101', member: false, request: null };
      const PENDING = {
        project: 'cs.101',
        member: false,
        request: { id: 4, status: 'pending', note: 'For the course', created_at: '2026-01-01T00:00:00Z' },
      };
      beforeEach(() => {
        me.mockResolvedValue({ authenticated: true, is_admin: false, username: 'nia@ap.example', access: [] });
        search = 'project=cs.101';
      });
      const card = () => screen.findByRole('region', { name: 'Join cs.101' });

      it('asks to join, and only when they say so', async () => {
        joinState.mockResolvedValue(NOBODY);
        join.mockResolvedValue(PENDING);
        renderPage();
        const region = await card();
        expect(within(region).getByText('Ask to join cs.101. A project lead or an administrator decides.')).toBeTruthy();
        expect(joinState).toHaveBeenCalledWith('cs.101');
        expect(join).not.toHaveBeenCalled();
        fireEvent.change(within(region).getByLabelText('Note (optional)'), { target: { value: ' For the course ' } });
        fireEvent.click(within(region).getByRole('button', { name: 'Ask to join' }));
        expect(await screen.findByRole('button', { name: 'Withdraw request' })).toBeTruthy();
        expect(join).toHaveBeenCalledWith('cs.101', 'For the course');
        // Never the form for people without an account.
        expect(myRequest).not.toHaveBeenCalled();
        expect(screen.queryByRole('region', { name: 'Request access' })).toBeNull();
      });

      it('shows a pending request, which they can withdraw', async () => {
        joinState.mockResolvedValue(PENDING);
        withdrawJoin.mockResolvedValue({ ...PENDING, request: { ...PENDING.request, status: 'withdrawn' } });
        renderPage();
        const region = await card();
        expect(within(region).getByText(/Your request to join cs\.101 is waiting/)).toBeTruthy();
        expect(within(region).queryByRole('button', { name: 'Ask to join' })).toBeNull();
        fireEvent.click(within(region).getByRole('button', { name: 'Withdraw request' }));
        expect(await screen.findByRole('button', { name: 'Ask to join' })).toBeTruthy();
        expect(withdrawJoin).toHaveBeenCalledWith('cs.101');
      });

      it('tells a member so', async () => {
        joinState.mockResolvedValue({ ...NOBODY, member: true });
        renderPage();
        const region = await card();
        expect(region.textContent).toMatch(/You\u2019re already a member of cs\.101\./);
        expect(within(region).getByRole('link', { name: 'View projects' }).getAttribute('href')).toBe('/projects');
        expect(within(region).queryByRole('button')).toBeNull();
      });

      it('gives the reason for a denial, and lets them ask again', async () => {
        joinState.mockResolvedValue({
          ...NOBODY,
          request: { ...PENDING.request, status: 'denied', reason: 'Enrol first', decided_at: '2026-01-02T00:00:00Z' },
        });
        renderPage();
        const region = await card();
        expect(within(region).getByText('Enrol first')).toBeTruthy();
        expect(within(region).getByRole('button', { name: 'Ask to join' })).toBeTruthy();
      });

      it('says when there is no such project, and shows a refusal', async () => {
        joinState.mockRejectedValueOnce(new ApiError(404, 'No project'));
        renderPage();
        expect((await screen.findByRole('alert')).textContent).toBe('There is no project named cs.101.');
        cleanup();
        joinState.mockResolvedValue(NOBODY);
        join.mockRejectedValue(new ApiError(409, 'Project cs.101 is disabled.'));
        renderPage();
        fireEvent.click(await screen.findByRole('button', { name: 'Ask to join' }));
        expect((await screen.findByRole('alert')).textContent).toBe('Project cs.101 is disabled.');
      });

      it('shows nothing about projects where they are not joined here', async () => {
        joinState.mockRejectedValue(new ApiError(503, 'Projects are managed elsewhere'));
        renderPage();
        expect(await screen.findByText(/You have access to this access point/)).toBeTruthy();
        await waitFor(() => expect(screen.queryByText('Loading…')).toBeNull());
        expect(screen.queryByRole('alert')).toBeNull();
        expect(screen.queryByRole('region')).toBeNull();
      });
    });
  });
});
