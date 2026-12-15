'use client';

// The desktop a job serves over VNC, for a job that declares its socket
// with VNCSocket. A job that declares none gets nothing here and costs
// no request: finding out means opening a connection into the job.
//
// While the job runs, the page asks /vnc whether the desktop answers,
// backing off, and shows it once it does. When the viewer loses the
// connection the page asks again rather than reconnecting blind, so a
// desktop that has gone reads as waiting, not as a viewer retrying.

import { useCallback, useEffect, useRef, useState } from 'react';

import { api, ApiError, type ClassAd, type JobVNC } from '@/lib/api';
import { webSocketURL } from '@/lib/apps';
import { useSSHToJob } from '@/lib/sshToJob';
import { DesktopViewer, type ViewerState } from '@/app/interactive/desktop/[id]/DesktopViewer';

// The job attribute a job declares its socket with.
export const VNC_SOCKET_ATTR = 'VNCSocket';

export function declaresVNC(job: ClassAd): boolean {
  const v = job[VNC_SOCKET_ATTR];
  return typeof v === 'string' && v !== '';
}

// How long to wait before probe number attempt: at once, then 2 s
// doubling to 30 s.
export function probeDelay(attempt: number): number {
  if (attempt <= 0) return 0;
  return Math.min(2_000 * 2 ** (attempt - 1), 30_000);
}

export function JobDesktopPanel({
  jobID,
  status,
  job,
  remote,
}: {
  jobID: string;
  status: number | undefined;
  job: ClassAd;
  // Whether the job's universe has a starter to reach at all.
  remote: boolean;
}) {
  const sshToJob = useSSHToJob();
  if (!declaresVNC(job) || !remote || !sshToJob) return null;
  const running = status === 2;
  return (
    <div
      className="rounded-sm border border-gray-200 bg-white p-4 space-y-3"
      data-testid="job-desktop"
    >
      <div className="flex items-center justify-between">
        <h2 className="text-sm font-medium text-gray-900">Desktop</h2>
        {!running && (
          <span className="text-xs text-gray-400">Available while the job is running.</span>
        )}
      </div>
      {running && <RunningDesktop jobID={jobID} />}
    </div>
  );
}

function RunningDesktop({ jobID }: { jobID: string }) {
  // Probes, and views, that have come to nothing in a row: the backoff.
  const [attempt, setAttempt] = useState(0);
  const [viewURL, setViewURL] = useState<string | null>(null);
  const [last, setLast] = useState<JobVNC | null>(null);
  // An answer that polling will not change.
  const [stopped, setStopped] = useState<string | null>(null);
  const connected = useRef(false);

  useEffect(() => {
    if (viewURL !== null || stopped !== null) return;
    let cancelled = false;
    const timer = setTimeout(() => {
      api.jobs.vnc(jobID).then(
        (r) => {
          if (cancelled) return;
          setLast(r);
          if (r.state === 'ready' && r.url) {
            connected.current = false;
            setViewURL(webSocketURL(window.location, r.url));
          } else if (!r.declared || r.state === 'invalid') {
            setStopped(r.detail ?? 'This job declares no desktop.');
          } else {
            setAttempt((a) => a + 1);
          }
        },
        (err: unknown) => {
          if (cancelled) return;
          if (err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 429) {
            setStopped(err.message);
            return;
          }
          setLast({ declared: true, state: 'waiting', detail: err instanceof Error ? err.message : String(err) });
          setAttempt((a) => a + 1);
        },
      );
    }, probeDelay(attempt));
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [jobID, attempt, viewURL, stopped]);

  const onViewerState = useCallback((s: ViewerState) => {
    if (s === 'connected') {
      connected.current = true;
      setAttempt(0);
    } else if (s === 'disconnected') {
      // Ask again. A viewer that never connected counts against the
      // backoff, so a desktop that accepts and drops is not hammered.
      const wasConnected = connected.current;
      connected.current = false;
      setLast(null);
      setViewURL(null);
      setAttempt((a) => (wasConnected ? 1 : a + 1));
    }
  }, []);

  if (stopped !== null) {
    return <p className="text-sm text-red-600">{stopped}</p>;
  }
  if (viewURL !== null) {
    return <DesktopViewer wsURL={viewURL} autoReconnect={false} onStateChange={onViewerState} />;
  }
  return (
    <div>
      <p className="text-sm text-gray-800">Waiting for the desktop…</p>
      {last?.detail && <p className="mt-1 text-xs text-gray-500">{last.detail}</p>}
    </div>
  );
}
