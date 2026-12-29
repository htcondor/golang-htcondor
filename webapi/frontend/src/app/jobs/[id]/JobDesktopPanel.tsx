'use client';

// The desktop a job serves over VNC, for a job that declares its socket
// with VNCSocket, or a virtual machine job with a display (vm_vnc). A
// job that declares neither gets nothing here.
//
// Nothing connects until the reader asks: before "Show desktop" is
// clicked the panel makes no request. Then the page asks /vnc whether
// the desktop answers, backing off, and shows it once it does. Asking
// pauses while the tab is hidden, stops when the job is not running,
// and gives up after MAX_PROBES unanswered asks (MAX_VM_PROBES for a
// virtual machine), offering to try again.
//
// A desktop that was showing and goes away is not asked after again:
// the page offers to reconnect instead. Each ask reaches into the job
// over ssh-to-job, and a job does not finish while one is open; a
// desktop that has gone away is often a job that is ending, such as a
// VM that shut down, and asking after it would hold up its output.
//
// The viewer here scales the desktop to the panel and never resizes
// it, does not take the keyboard until the desktop is clicked, and
// takes no clipboard text from it.

import { useCallback, useEffect, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';

import { api, type ClassAd, type JobVNC } from '@/lib/api';
import { isTransient } from '@/lib/sessionLiveness';
import { webSocketURL } from '@/lib/apps';
import { useSSHToJob } from '@/lib/sshToJob';
import { sameUser } from '@/lib/users';
import { DesktopViewer, type ViewerState } from '@/app/interactive/desktop/[id]/DesktopViewer';

// The job attribute a job declares its socket with.
export const VNC_SOCKET_ATTR = 'VNCSocket';

// Unanswered asks before the page stops and offers to try again: a
// little under nine minutes once the backoff reaches 30 s.
export const MAX_PROBES = 20;

// The same for a virtual machine, which can spend longer downloading
// its disk image and starting: a little under half an hour.
export const MAX_VM_PROBES = 60;

// JobUniverse of a virtual machine job.
const VM_UNIVERSE = 13;

export function isVMJob(job: ClassAd): boolean {
  return job.JobUniverse === VM_UNIVERSE;
}

export function declaresVNC(job: ClassAd): boolean {
  const v = job[VNC_SOCKET_ATTR];
  if (typeof v === 'string' && v !== '') return true;
  return isVMJob(job) && job.JobVMVNCConsole === true;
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
  const { data: session } = useQuery({ queryKey: ['session'], queryFn: api.auth.me });
  if (!declaresVNC(job) || !remote || !sshToJob) return null;
  const running = status === 2;
  const owner = typeof job.Owner === 'string' ? job.Owner : '';
  const someoneElses = owner !== '' && !!session?.username && !sameUser(owner, session.username);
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
      {someoneElses && <p className="text-xs text-amber-700">This is {owner}&apos;s session.</p>}
      {/* Keyed by job, so moving to another job starts over. */}
      {running && (
        <DesktopSession key={jobID} jobID={jobID} maxProbes={isVMJob(job) ? MAX_VM_PROBES : MAX_PROBES} />
      )}
    </div>
  );
}

// useDocumentVisible is whether the page's tab is showing.
function useDocumentVisible(): boolean {
  const [visible, setVisible] = useState(
    () => typeof document === 'undefined' || document.visibilityState !== 'hidden',
  );
  useEffect(() => {
    const onChange = () => setVisible(document.visibilityState !== 'hidden');
    document.addEventListener('visibilitychange', onChange);
    return () => document.removeEventListener('visibilitychange', onChange);
  }, []);
  return visible;
}

function DesktopSession({ jobID, maxProbes }: { jobID: string; maxProbes: number }) {
  // Whether the reader has asked for the desktop.
  const [open, setOpen] = useState(false);
  // Probes, and views, that have come to nothing in a row: the backoff.
  const [attempt, setAttempt] = useState(0);
  const [viewURL, setViewURL] = useState<string | null>(null);
  const [last, setLast] = useState<JobVNC | null>(null);
  // Why the page stopped asking.
  const [stopped, setStopped] = useState<string | null>(null);
  // Whether a desktop that was showing went away.
  const [ended, setEnded] = useState(false);
  const connected = useRef(false);
  const visible = useDocumentVisible();
  const gaveUp = attempt >= maxProbes;

  useEffect(() => {
    if (!open || viewURL !== null || stopped !== null || ended || gaveUp || !visible) return;
    let cancelled = false;
    const ctl = new AbortController();
    const timer = setTimeout(() => {
      api.jobs.vnc(jobID, ctl.signal).then(
        (r) => {
          if (cancelled) return;
          setLast(r);
          if (r.state === 'ready' && r.url) {
            connected.current = false;
            setViewURL(webSocketURL(window.location, r.url));
          } else if (!r.declared || r.state === 'invalid') {
            setStopped(r.detail ?? 'This job declares no desktop.');
          } else if (r.state === 'not_running') {
            setStopped('The job is not running.');
          } else {
            setAttempt((a) => a + 1);
          }
        },
        (err: unknown) => {
          if (cancelled) return;
          // A refusal stops; a 404 or 5xx may be the server restarting.
          if (!isTransient(err)) {
            setStopped(err instanceof Error ? err.message : String(err));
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
      ctl.abort();
    };
  }, [jobID, open, attempt, viewURL, stopped, ended, gaveUp, visible]);

  const onViewerState = useCallback((s: ViewerState) => {
    if (s === 'connected') {
      connected.current = true;
      setAttempt(0);
    } else if (s === 'disconnected') {
      // A desktop that was showing has gone: offer to reconnect rather
      // than asking after it (see the top of the file). One that never
      // connected is asked again, counting against the backoff, so a
      // desktop still coming up is waited for and one that accepts and
      // drops is not hammered.
      const wasConnected = connected.current;
      connected.current = false;
      setLast(null);
      setViewURL(null);
      if (wasConnected) {
        setEnded(true);
        setAttempt(0);
      } else {
        setAttempt((a) => a + 1);
      }
    }
  }, []);

  const start = useCallback(() => {
    connected.current = false;
    setStopped(null);
    setEnded(false);
    setLast(null);
    setViewURL(null);
    setAttempt(0);
    setOpen(true);
  }, []);

  const close = useCallback(() => {
    connected.current = false;
    setOpen(false);
    setEnded(false);
    setViewURL(null);
    setLast(null);
    setAttempt(0);
  }, []);

  const button = 'rounded-sm border border-gray-300 bg-white px-3 py-1.5 text-sm text-gray-700 hover:bg-gray-50';
  if (!open) {
    return (
      <button type="button" onClick={start} className={button}>
        Show desktop
      </button>
    );
  }
  if (ended) {
    return (
      <div className="space-y-2">
        <p className="text-sm text-gray-800">The desktop closed the connection.</p>
        <div className="flex items-center gap-3">
          <button type="button" onClick={start} className={button}>
            Reconnect
          </button>
          <button type="button" onClick={close} className="text-xs text-gray-500 hover:text-gray-700">
            Hide desktop
          </button>
        </div>
      </div>
    );
  }
  if (stopped !== null || gaveUp) {
    return (
      <div className="space-y-2">
        <p className="text-sm text-red-600">{stopped ?? 'The desktop has not answered.'}</p>
        <button type="button" onClick={start} className={button}>
          Try again
        </button>
      </div>
    );
  }
  return (
    <div className="space-y-2">
      {viewURL !== null ? (
        <DesktopViewer
          wsURL={viewURL}
          autoReconnect={false}
          focusOnConnect={false}
          acceptClipboard={false}
          scaleOnly
          onStateChange={onViewerState}
        />
      ) : (
        <div>
          <p className="text-sm text-gray-800">Waiting for the desktop…</p>
          {last?.detail && <p className="mt-1 text-xs text-gray-500">{last.detail}</p>}
        </div>
      )}
      <button type="button" onClick={close} className="text-xs text-gray-500 hover:text-gray-700">
        Hide desktop
      </button>
    </div>
  );
}
