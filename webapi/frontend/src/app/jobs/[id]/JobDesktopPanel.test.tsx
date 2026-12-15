import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { ClassAd, JobVNC } from '@/lib/api';

// The /vnc answers, in order; the last repeats. Each is a value or an
// error. Plain functions, not vi.fn().mockRejectedValue: a rejection
// made that way failed tests here even where it was handled.
const probe = vi.hoisted(() => ({
  answers: [] as Array<JobVNC | Error>,
  calls: [] as string[],
}));

vi.mock('@/lib/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/lib/api')>();
  return {
    ...actual,
    api: {
      ...actual.api,
      jobs: {
        ...actual.api.jobs,
        vnc: (id: string): Promise<JobVNC> => {
          probe.calls.push(id);
          const a = probe.answers.length > 1 ? probe.answers.shift()! : probe.answers[0];
          return a instanceof Error ? Promise.reject(a) : Promise.resolve(a);
        },
      },
    },
  };
});

vi.mock('@/lib/sshToJob', () => ({ useSSHToJob: () => true }));

// The viewer is DesktopViewer's own tests' business; here it only has
// to be mounted with the right URL and say when it disconnects.
const viewer = vi.hoisted(() => ({
  props: null as null | { wsURL: string; autoReconnect?: boolean; onStateChange?: (s: string) => void },
}));
vi.mock('@/app/interactive/desktop/[id]/DesktopViewer', () => ({
  DesktopViewer: (props: { wsURL: string; autoReconnect?: boolean; onStateChange?: (s: string) => void }) => {
    viewer.props = props;
    return <div data-testid="viewer">{props.wsURL}</div>;
  },
}));

import { ApiError } from '@/lib/api';
import { JobDesktopPanel, probeDelay } from './JobDesktopPanel';

const declared: ClassAd = { ClusterId: 1, ProcId: 0, JobStatus: 2, VNCSocket: 'vnc.sock' } as ClassAd;
const waiting: JobVNC = { declared: true, socket: 'vnc.sock', state: 'waiting', detail: 'nothing is listening on the socket yet' };
const ready: JobVNC = {
  declared: true,
  socket: 'vnc.sock',
  state: 'ready',
  protocol: 'rfb',
  url: '/api/v1/jobs/1.0/proxy/rfb/vnc.sock',
};
const wsURL = `ws://${window.location.host}/api/v1/jobs/1.0/proxy/rfb/vnc.sock`;

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

describe('JobDesktopPanel', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    probe.answers = [];
    probe.calls = [];
    viewer.props = null;
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows nothing and asks nothing for a job that declares no socket', async () => {
    probe.answers = [ready];
    const { container } = render(
      <JobDesktopPanel jobID="1.0" status={2} job={{ ClusterId: 1, ProcId: 0, JobStatus: 2 } as ClassAd} remote />,
    );
    await advance(60_000);
    expect(container.innerHTML).toBe('');
    expect(probe.calls).toEqual([]);
  });

  it('says it is waiting, and asks again backing off from 2 s', async () => {
    probe.answers = [waiting];
    render(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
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

  it('shows the desktop once it answers', async () => {
    probe.answers = [waiting, ready];
    render(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
    await advance(2_000);
    expect(screen.getByTestId('viewer').textContent).toBe(wsURL);
    expect(viewer.props?.autoReconnect).toBe(false);
    // Nothing more is asked while it is showing.
    const n = probe.calls.length;
    await advance(120_000);
    expect(probe.calls.length).toBe(n);
  });

  it('goes back to waiting when the viewer disconnects, and asks again', async () => {
    probe.answers = [ready, waiting];
    render(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
    expect(screen.getByTestId('viewer')).toBeTruthy();
    act(() => viewer.props?.onStateChange?.('connected'));
    act(() => viewer.props?.onStateChange?.('disconnected'));
    expect(screen.queryByTestId('viewer')).toBeNull();
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    expect(probe.calls.length).toBe(1);
    await advance(2_000);
    expect(probe.calls.length).toBe(2);
    expect(screen.getByText(/nothing is listening/)).toBeTruthy();
  });

  it('keeps asking through a failed request, and stops on a refusal', async () => {
    probe.answers = [new ApiError(502, 'bad gateway'), new ApiError(404, 'Job not found')];
    render(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
    expect(screen.getByText('Waiting for the desktop…')).toBeTruthy();
    await advance(2_000);
    expect(screen.getByText('Job not found')).toBeTruthy();
    const n = probe.calls.length;
    await advance(120_000);
    expect(probe.calls.length).toBe(n);
  });

  it('asks nothing for a job that is not running, and stops when it ends', async () => {
    probe.answers = [ready];
    const { rerender } = render(<JobDesktopPanel jobID="1.0" status={1} job={declared} remote />);
    await advance(10_000);
    expect(probe.calls).toEqual([]);
    expect(screen.getByText('Available while the job is running.')).toBeTruthy();

    rerender(<JobDesktopPanel jobID="1.0" status={2} job={declared} remote />);
    await advance(0);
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
