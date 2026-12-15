'use client';

// JobTerminal mounts an xterm.js instance and bridges it to the htcondor-api
// WebSocket SSH-to-job endpoint. The wire protocol is intentionally tiny:
//
//   * Binary frames in either direction = raw stdio bytes.
//   * Text frames = JSON control messages.
//       client → server : {type:"resize",cols,rows}, {type:"signal",name},
//                          {type:"close"}
//       server → client : {type:"exit",code,reason},
//                          {type:"error",reason,message}
//
// Setup failures arrive as an "error" frame rather than as an HTTP status:
// a browser cannot see the response to a failed WebSocket handshake, so
// the server upgrades first and reports the reason over the socket.
//
// The matching server-side handler is httpserver/handlers_ssh.go.

import { useEffect, useRef, useState } from 'react';
import { Terminal, type IDisposable } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import '@xterm/xterm/css/xterm.css';
import { api } from '@/lib/api';
import { jittered, retryDelay } from '@/lib/sessionLiveness';

type ConnState = 'connecting' | 'open' | 'closed' | 'error';

// A reconnected socket counts as a good one, and the backoff starts
// over, once it has carried shell output or stayed up this long. Not on
// open: a server that upgrades and then drops would otherwise be
// redialled every second for good.
const STABLE_AFTER_MS = 10_000;

interface ExitFrame {
  type: 'exit';
  code?: number;
  reason?: string;
}

interface ErrorFrame {
  type: 'error';
  reason?: string;
  message?: string;
}

// A frame is one or the other, never both: the discriminant narrows it.
type ServerFrame = ExitFrame | ErrorFrame;

// describeClose explains a close event, for the cases where no server
// error frame arrived to explain it first.
//
// Code 1006 is the one that matters. It means the connection dropped
// without a close frame, which is also what the browser reports when the
// handshake itself failed — it will not tell a page whether the server
// answered 403, 502, or nothing at all. So the honest thing is to say
// the connection failed and name the likely causes, rather than print a
// number that looks like it means something specific.
function describeClose(ev: CloseEvent, everOpened: boolean): string | null {
  if (ev.wasClean && (ev.code === 1000 || ev.code === 1005)) {
    // Ordinary end of session; the exit frame is the better message.
    return null;
  }
  const reason = ev.reason?.trim();
  if (reason) {
    return everOpened
      ? `Session ended: ${reason}`
      : `Could not connect: ${reason}`;
  }
  if (!everOpened) {
    return (
      'Could not connect to the terminal. The server may have refused the ' +
      'connection, or it may have been unable to reach the job before ' +
      'giving up. Check that the job is still running.'
    );
  }
  return ev.code === 1006
    ? 'Connection lost — the terminal disconnected without closing cleanly.'
    : `Connection closed (code ${ev.code}).`;
}

export function JobTerminal({
  jobID,
  reconnect = false,
  fill = false,
}: {
  jobID: string;
  // Open a new connection when one that was open drops without the
  // session ending, as it does while the API server restarts. The shell
  // is a new one; the job, and what it was running, carry on.
  reconnect?: boolean;
  // Take the height of the parent instead of a fixed one, for the
  // full-frame view.
  fill?: boolean;
}) {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  const [state, setState] = useState<ConnState>('connecting');
  // A close before the socket ever opened means the connection was
  // refused or the handshake failed; after, it means the session ended.
  // The two read identically in the close event, so remember which.
  const everOpened = useRef(false);
  const [exit, setExit] = useState<ExitFrame | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  // Bumped to open a new connection; reconnects since the last good one.
  const [generation, setGeneration] = useState(0);
  const [reconnecting, setReconnecting] = useState(false);
  const attempts = useRef(0);

  // The terminal, for as long as the job.
  useEffect(() => {
    if (!containerRef.current) return;

    const term = new Terminal({
      cursorBlink: true,
      fontFamily:
        'ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, "Liberation Mono", monospace',
      fontSize: 13,
      theme: {
        background: '#0b0f17',
        foreground: '#d6deeb',
        cursor: '#c5e478',
      },
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(containerRef.current);
    termRef.current = term;
    everOpened.current = false;
    attempts.current = 0;
    fit.fit();

    const onResize = () => {
      try {
        fit.fit();
      } catch {
        // xterm.js can throw if the container has zero size; ignore.
      }
      const ws = wsRef.current;
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify({ type: 'resize', cols: term.cols, rows: term.rows }));
      }
    };
    window.addEventListener('resize', onResize);

    return () => {
      window.removeEventListener('resize', onResize);
      term.dispose();
      termRef.current = null;
    };
  }, [jobID]);

  // One connection per generation.
  useEffect(() => {
    const term = termRef.current;
    if (!term) return;
    const resumed = everOpened.current;
    let disposed = false;
    // When this socket opened, and whether a shell has spoken on it.
    let openedAt: number | null = null;
    let shell = false;
    let retry: ReturnType<typeof setTimeout> | null = null;
    // The session said it is over: it exited, or the server refused it.
    let over = false;

    // Established *after* the terminal has its size so the server gets
    // sane initial dims before the first resize frame.
    const url = api.jobs.sshWebSocketUrl(jobID, term.cols, term.rows);
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    const sendText = (msg: object) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(JSON.stringify(msg));
      }
    };

    ws.addEventListener('open', () => {
      everOpened.current = true;
      openedAt = Date.now();
      setState('open');
      setReconnecting(false);
      setErrorMsg(null);
      term.focus();
    });

    // The error event carries no detail — the spec withholds it so a page
    // cannot probe the network. Anything worth reading comes from the
    // server's error frame or the close code, both handled below, so this
    // only records that something went wrong and lets those fill it in.
    // A connection that will be retried is not an error yet.
    ws.addEventListener('error', () => {
      if (!(reconnect && everOpened.current)) setState('error');
    });

    ws.addEventListener('close', (ev) => {
      if (disposed || retry) return;
      const cleanEnd = ev.wasClean && (ev.code === 1000 || ev.code === 1005);
      if (reconnect && everOpened.current && !over && !cleanEnd) {
        setState('connecting');
        setReconnecting(true);
        if (openedAt !== null && Date.now() - openedAt >= STABLE_AFTER_MS) attempts.current = 0;
        attempts.current += 1;
        const delay = jittered(retryDelay(attempts.current));
        retry = setTimeout(() => setGeneration((g) => g + 1), delay);
        return;
      }
      setReconnecting(false);
      setState((s) => (s === 'error' ? s : 'closed'));
      setErrorMsg((prev) => prev ?? describeClose(ev, everOpened.current));
    });

    ws.addEventListener('message', (ev) => {
      if (typeof ev.data === 'string') {
        // Text frame — JSON control message.
        try {
          const msg = JSON.parse(ev.data) as ServerFrame;
          if (msg.type === 'exit') {
            over = true;
            setExit({ type: 'exit', code: msg.code, reason: msg.reason });
          } else if (msg.type === 'error') {
            // The server could not get us a shell. It says why here
            // because it cannot say so in an HTTP status.
            over = true;
            setState('error');
            setErrorMsg(
              msg.message ?? msg.reason ?? 'The server could not open a shell for this job.',
            );
          }
        } catch {
          // Non-JSON text frame; ignore.
        }
        return;
      }
      // Binary frame — stdio bytes. xterm.js's `write` accepts Uint8Array.
      // The first is the shell, there: say so if it is a new one.
      if (!shell) {
        shell = true;
        attempts.current = 0;
        if (resumed) {
          term.write('\r\n\x1b[2m[reconnected: this is a new shell]\x1b[0m\r\n');
        }
      }
      const buf = ev.data as ArrayBuffer;
      term.write(new Uint8Array(buf));
    });

    const onData: IDisposable = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(new TextEncoder().encode(data));
      }
    });

    return () => {
      disposed = true;
      if (retry) clearTimeout(retry);
      onData.dispose();
      try {
        if (ws.readyState === WebSocket.OPEN) {
          sendText({ type: 'close' });
        }
        ws.close();
      } catch {
        // ignore
      }
      if (wsRef.current === ws) wsRef.current = null;
    };
  }, [jobID, generation, reconnect]);

  const banner =
    state === 'connecting'
      ? reconnecting
        ? 'Connection lost. Reconnecting…'
        : 'Connecting…'
      : state === 'open' && !exit
        ? null
        : exit
          ? `Session ended (code=${exit.code ?? 0}${exit.reason ? `, ${exit.reason}` : ''})`
          : state === 'error'
            ? (errorMsg ?? 'Connection error')
            : 'Disconnected';

  return (
    <div className={fill ? 'flex h-full flex-col' : 'flex flex-col gap-2'}>
      {banner && (
        <div
          className={`rounded border px-3 py-1.5 text-xs ${
            state === 'error'
              ? 'border-red-200 bg-red-50 text-red-700'
              : 'border-gray-200 bg-gray-50 text-gray-600'
          }`}
        >
          {banner}
        </div>
      )}
      <div
        ref={containerRef}
        data-fill={fill || undefined}
        className={
          fill
            ? 'min-h-0 w-full flex-1 bg-[#0b0f17] p-2'
            : 'w-full rounded-sm border border-gray-300 bg-[#0b0f17] p-2'
        }
        // xterm.js sizes its rows/cols against the container. Give it enough
        // height to be useful by default; the user can resize the window.
        style={fill ? undefined : { height: '480px' }}
      />
    </div>
  );
}
