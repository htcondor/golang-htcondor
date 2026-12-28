import { act, fireEvent, render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { ClassAd, JobVNC, Session } from '@/lib/api';

// The /vnc answers, in order; the last repeats. Each is a value, an
// error, or 'hang' for a request that never answers. Plain functions,
// not vi.fn().mockRejectedValue: a rejection made that way failed tests
// here even where it was handled.
const probe = vi.hoisted(() => ({
  answers: [] as Array<JobVNC | Error | 'hang'>,
  calls: [] as string[],
  signals: [] as Array<AbortSignal | undefined>,
  session: { username: 'alice' } as Partial<Session>,
}));

vi.mock('@/lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/lib/api')>();
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: {
        ...actual.api.auth,
        me: () => Promise.resolve(probe.session),
      },
      jobs: {
        ...actual.api.jobs,
        vnc: (id: string, signal?: AbortSignal): Promise<JobVNC> => {
          probe.calls.push(id);
          probe.signals.push(signal);
          const a = probe.answers.length > 1 ? probe.answers.shift()! : probe.answers[0];
          if (a === 'hang') return new Promise(() => {});
          if (a instanceof Error) return Promise.reject(a);
          // A per-job URL, so a test can tell which job's desktop shows.
          return Promise.resolve(a.url ? { ...a, url: a.url.replace('/jobs/1.0/', `/jobs/${id}/`) } : a);
        },
      },
    },
  };
});

vi.mock('@/lib/sshToJob', () => ({ useSSHToJob: () => true }));

// The viewer is DesktopViewer's own tests' business; here it only has
// to be mounted with the right URL and props and say when it
// disconnects.
type ViewerProps = {
  wsURL: string;
  autoReconnect?: boolean;
  focusOnConnect?: boolean;
  acceptClipboard?: boolean;
  scaleOnly?: boolean;
  onStateChange?: (s: string) => void;
};
const viewer = vi.hoisted(() => ({ props: null as null | ViewerProps }));
vi.mock('@/app/interactive/desktop/[id]/DesktopViewer', () => ({
  DesktopViewer: (props: ViewerProps) => {
    viewer.props = props;
    return <div data-testid="viewer">{props.wsURL}</div>;
  },
}));

import { ApiError } from '@/lib/api';
import { JobDesktopPanel, MAX_PROBES, MAX_VM_PROBES, probeDelay } from './JobDesktopPanel';

const declared: ClassAd = { ClusterId: 1, ProcId: 0, JobStatus: 2, Owner: 'alice', VNCSocket: 'vnc.sock' } as ClassAd;
const waiting: JobVNC = { declared: true, socket: 'vnc.sock', state: 'waiting', detail: 'nothing is listening on the socket yet' };
const ready: JobVNC = {
  declared: true,
  socket: 'vnc.sock',
  state: 'ready',
  protocol: 'rfb',
  url: '/api/v1/jobs/1.0/proxy/rfb/vnc.sock',
};
const wsURL = `ws://${window.location.host}/api/v1/jobs/1.0/proxy/rfb/vnc.sock`;

function renderPanel(ui: ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(ui, {
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
}

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

async function show(label = 'Show desktop') {
  fireEvent.click(screen.getByRole('button', { name: label }));
  await advance(0);
}

let visibility: DocumentVisibilityState = 'visible';
function setVisibility(v: DocumentVisibilityState) {
  visibility = v;
  act(() => {
    document.dispatchEvent(new Event('visibilitychange'));
  });
}

describe('JobDesktopPanel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    probe.answers = [];
    probe.calls = [];
    probe.signals = [];
    probe.session = { username: 'alice' };
    viewer.props = null;
    visibility = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows nothing and asks nothing for a job that declares no socket', async () => {
    probe.answers = [ready];
    const { container } = renderPanel(
      <JobDesktopPanel jobID="1.0" status={2} job={{ ClusterId: 1, ProcId: 0, JobStatus: 2 } as ClassAd} remote />,
    );
    await advance(60_000);
    expect(container.innerHTML).toBe('');
    expect(probe.calls).toEqual([]);
  });

  it('asks nothing until "Show desktop" is clicked', async () => {
    probe.answers = [ready];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(120_000);
    expect(probe.calls).toEqual([]);
    expect(screen.queryByTestId('viewer')).toBeNull();
    await show();
    expect(probe.calls).toEqual(['1.0']);
    expect(screen.getByTestId('viewer').textContent).toBe(wsURL);
  });

  it('says it is waiting, and asks again backing off from 2 s', async () => {
    probe.answers = [waiting];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(probe.calls.length).toBe(1);
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    expect(screen.getByText(/nothing is listening/)).toBeTruthy();

    await advance(1_999);
    expect(probe.calls.length).toBe(1);
    await advance(1);
    expect(probe.calls.length).toBe(2);
    await advance(3_999);
    expect(probe.calls.length).toBe(2);
    await advance(1);
    expect(probe.calls.length).toBe(3);
    expect(screen.queryByTestId('viewer')).toBeNull();
  });

  it('shows the desktop once it answers, view-only', async () => {
    probe.answers = [waiting, ready];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    await advance(2_000);
    expect(screen.getByTestId('viewer').textContent).toBe(wsURL);
    expect(viewer.props).toMatchObject({
      autoReconnect: false,
      focusOnConnect: false,
      acceptClipboard: false,
      scaleOnly: true,
    });
    // Nothing more is asked while it is showing.
    const n = probe.calls.length;
    await advance(120_000);
    expect(probe.calls.length).toBe(n);
  });

  // Each ask reaches into the job over ssh-to-job, which holds up a job
  // that is ending, as a VM whose desktop just closed often is.
  it('does not ask again after a desktop that was showing goes away, and offers to reconnect', async () => {
    probe.answers = [ready, waiting, ready];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(screen.getByTestId('viewer')).toBeTruthy();
    act(() => viewer.props?.onStateChange?.('connected'));
    act(() => viewer.props?.onStateChange?.('disconnected'));
    expect(screen.queryByTestId('viewer')).toBeNull();
    expect(screen.getByText('The desktop closed the connection.')).toBeTruthy();
    await advance(10 * 60_000);
    expect(probe.calls.length).toBe(1);

    await show('Reconnect');
    expect(probe.calls.length).toBe(2);
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    await advance(2_000);
    expect(probe.calls.length).toBe(3);
    expect(screen.getByTestId('viewer')).toBeTruthy();
  });

  it('keeps asking, backing off, when a viewer drops before it connected', async () => {
    probe.answers = [ready, waiting];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    act(() => viewer.props?.onStateChange?.('disconnected'));
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    await advance(1_999);
    expect(probe.calls.length).toBe(1);
    await advance(1);
    expect(probe.calls.length).toBe(2);
    await advance(4_000);
    expect(probe.calls.length).toBe(3);
  });

  it('stops asking when the server says the job is not running', async () => {
    probe.answers = [waiting, { declared: true, socket: 'vnc.sock', state: 'not_running' }];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    await advance(2_000);
    expect(probe.calls.length).toBe(2);
    expect(screen.getByText('The job is not running.')).toBeTruthy();
    await advance(10 * 60_000);
    expect(probe.calls.length).toBe(2);
  });

  it('stops asking when the job stops running while it waits', async () => {
    probe.answers = [waiting];
    const { rerender } = renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    await advance(2_000);
    expect(probe.calls.length).toBe(2);
    rerender(<JobDesktopPanel jobID="1.0" status={4} job={{ ...declared, JobStatus: 4 }} remote />);
    await advance(10 * 60_000);
    expect(probe.calls.length).toBe(2);
  });

  it('hides the desktop on request and asks nothing more', async () => {
    probe.answers = [ready];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(screen.getByTestId('viewer')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Hide desktop' }));
    expect(screen.queryByTestId('viewer')).toBeNull();
    await advance(120_000);
    expect(probe.calls.length).toBe(1);
    expect(screen.getByRole('button', { name: 'Show desktop' })).toBeTruthy();
  });

  it('keeps asking through a failed request, and stops on a refusal with "Try again"', async () => {
    probe.answers = [new ApiError(502, 'bad gateway'), new ApiError(403, 'Forbidden'), ready];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    await advance(2_000);
    expect(screen.getByText('Forbidden')).toBeTruthy();
    const n = probe.calls.length;
    await advance(120_000);
    expect(probe.calls.length).toBe(n);
    await show('Try again');
    expect(probe.calls.length).toBe(n + 1);
    expect(screen.getByTestId('viewer')).toBeTruthy();
  });

  it(`stops after ${MAX_PROBES} unanswered asks and offers to try again`, async () => {
    probe.answers = [waiting];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    // One step per wait, so the page re-renders between asks.
    for (let i = 0; i < MAX_PROBES + 5; i++) await advance(30_000);
    expect(probe.calls.length).toBe(MAX_PROBES);
    expect(screen.getByText('The desktop has not answered.')).toBeTruthy();
    await advance(10 * 60_000);
    expect(probe.calls.length).toBe(MAX_PROBES);
    await show('Try again');
    expect(probe.calls.length).toBe(MAX_PROBES + 1);
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
  });

  it('offers the display of a virtual machine job that declares no socket', async () => {
    probe.answers = [ready];
    const vm = { ClusterId: 1, ProcId: 0, JobStatus: 2, Owner: 'alice', JobUniverse: 13, JobVMVNCConsole: true } as ClassAd;
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={vm} remote />);
    await show();
    expect(viewer.props?.wsURL).toBe(wsURL);
  });

  it('shows nothing for a virtual machine job with no display', async () => {
    const vm = { ClusterId: 1, ProcId: 0, JobStatus: 2, JobUniverse: 13, JobVMVNCConsole: false } as ClassAd;
    const { container } = renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={vm} remote />);
    await advance(1_000);
    expect(container.innerHTML).toBe('');
  });

  it(`waits for a virtual machine up to ${MAX_VM_PROBES} asks`, async () => {
    probe.answers = [waiting];
    const vm = { ...declared, JobUniverse: 13, JobVMVNCConsole: true } as ClassAd;
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={vm} remote />);
    await show();
    for (let i = 0; i < MAX_VM_PROBES + 5; i++) await advance(30_000);
    expect(probe.calls.length).toBe(MAX_VM_PROBES);
    expect(screen.getByText('The desktop has not answered.')).toBeTruthy();
  });

  it('pauses while the tab is hidden', async () => {
    probe.answers = [waiting];
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(probe.calls.length).toBe(1);
    setVisibility('hidden');
    await advance(10 * 60_000);
    expect(probe.calls.length).toBe(1);
    setVisibility('visible');
    await advance(2_000);
    expect(probe.calls.length).toBe(2);
  });

  it('aborts the request in flight when it goes away', async () => {
    probe.answers = ['hang'];
    const { unmount } = renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(probe.signals.length).toBe(1);
    expect(probe.signals[0]?.aborted).toBe(false);
    unmount();
    expect(probe.signals[0]?.aborted).toBe(true);
  });

  it("says whose session it is when the job is someone else's", async () => {
    probe.session = { username: 'bob@example.org' };
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
    expect(screen.getByText("This is alice's session.")).toBeTruthy();
  });

  it('says nothing of whose session it is for your own job', async () => {
    probe.session = { username: 'alice@example.org' };
    renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
    expect(screen.queryByText(/session\./)).toBeNull();
  });

  it("starts over, and shows the new job's desktop, when the job changes in place", async () => {
    probe.answers = [ready];
    const ad = (c: number) => ({ ...declared, ClusterId: c }) as ClassAd;
    const { rerender } = renderPanel(<JobDesktopPanel jobID="1.0" status={2} job={ad(1)} remote />);
    await show();
    expect(screen.getByTestId('viewer').textContent).toContain('/jobs/1.0/');

    rerender(<JobDesktopPanel jobID="2.0" status={2} job={ad(2)} remote />);
    await advance(60_000);
    expect(screen.queryByTestId('viewer')).toBeNull();
    expect(probe.calls).toEqual(['1.0']);
    await show();
    expect(probe.calls).toEqual(['1.0', '2.0']);
    expect(screen.getByTestId('viewer').textContent).toContain('/jobs/2.0/');
  });

  it('asks nothing for a job that is not running, and stops when it ends', async () => {
    probe.answers = [ready];
    const { rerender } = renderPanel(<JobDesktopPanel jobID="1.0" status={1} job={declared} remote />);
    await advance(10_000);
    expect(probe.calls).toEqual([]);
    expect(screen.getByText('Available while the job is running.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Show desktop' })).toBeNull();

    rerender(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await show();
    expect(screen.getByTestId('viewer')).toBeTruthy();

    rerender(<JobDesktopPanel jobID="1.0" status={4} job={{ ...declared, JobStatus: 4 }} remote />);
    expect(screen.queryByTestId('viewer')).toBeNull();
    const n = probe.calls.length;
    await advance(120_000);
    expect(probe.calls.length).toBe(n);
  });

  it('backs off to 30 s and holds there', () => {
    expect(probeDelay(0)).toBe(0);
    expect(probeDelay(1)).toBe(2_000);
    expect(probeDelay(2)).toBe(4_000);
    expect(probeDelay(5)).toBe(30_000);
    expect(probeDelay(50)).toBe(30_000);
  });
});
