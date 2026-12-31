'use client';

// The desktop itself: noVNC's RFB client on a WebSocket to the job's
// Xvnc, through the job proxy, on this page's own origin.
//
// noVNC is imported when the viewer mounts, not with the page: it
// touches the browser at import time, and it is only needed once there
// is a desktop to show.

import { useCallback, useEffect, useRef, useState } from 'react';
import type RFB from '@novnc/novnc';

import { jittered } from '@/lib/sessionLiveness';

import { paceKeys, typeText, watchModifiers, type KeyPacer, type ModifierWatch } from './keys';

export type ViewerState = 'connecting' | 'connected' | 'disconnected';

// How long to wait before reconnecting, by attempt: quick at first, for
// a network blip, then backing off, but to no more than 10s, so a
// desktop reconnects soon after a restarting API server is back. Each
// wait is spread a little (jittered), so that the desktops a restart
// cut off do not all come back at the same moment.
const RECONNECT_DELAYS_MS = [1_000, 2_000, 5_000, 10_000];

export function reconnectDelay(attempt: number): number {
  return RECONNECT_DELAYS_MS[Math.min(attempt, RECONNECT_DELAYS_MS.length - 1)];
}

export function DesktopViewer({
  wsURL,
  onStateChange,
  autoReconnect = true,
  focusOnConnect = true,
  acceptClipboard = true,
  scaleOnly = false,
  fill = false,
  toolbarExtra,
}: {
  wsURL: string;
  onStateChange?: (state: ViewerState) => void;
  // Off where the page decides what follows a disconnect, as the job
  // page does by probing again.
  autoReconnect?: boolean;
  // Take the keyboard when the connection opens. A click on the
  // desktop takes it either way.
  focusOnConnect?: boolean;
  // Take clipboard text the desktop sends, into the page and the
  // browser's clipboard. Text can still be sent to the desktop.
  acceptClipboard?: boolean;
  // Scale the desktop to the window and never resize it.
  scaleOnly?: boolean;
  // Fill the container instead of a fixed height, for the full-window
  // page: the desktop then takes the whole window.
  fill?: boolean;
  // Goes at the end of the toolbar.
  toolbarExtra?: React.ReactNode;
}) {
  const frameRef = useRef<HTMLDivElement>(null);
  const screenRef = useRef<HTMLDivElement>(null);
  const rfbRef = useRef<RFB | null>(null);
  const modifiersRef = useRef<ModifierWatch | null>(null);
  // The live connection's key events, paced; see keys.ts.
  const pacerRef = useRef<KeyPacer | null>(null);
  // The typing under way, to stop it.
  const typingRef = useRef<AbortController | null>(null);

  const [state, setState] = useState<ViewerState>('connecting');
  const [reason, setReason] = useState<string | null>(null);
  // Bumped to open a new connection.
  const [generation, setGeneration] = useState(0);
  const [attempt, setAttempt] = useState(0);
  // When the connection was lost, and the clock the countdown reads.
  const [lostAt, setLostAt] = useState<number | null>(null);
  // Where in its jitter this wait falls, drawn when the connection went.
  const [spread, setSpread] = useState(0.5);
  const [now, setNow] = useState(() => Date.now());

  // Remote resize follows the browser window; scaling is the fallback
  // for a server that will not resize, or for keeping the desktop's
  // size while somebody else is also looking at it.
  const [scale, setScale] = useState(scaleOnly);
  const [clipboardOpen, setClipboardOpen] = useState(false);
  const [remoteClipboard, setRemoteClipboard] = useState('');
  const [toSend, setToSend] = useState('');
  const [typing, setTyping] = useState(false);

  useEffect(() => {
    onStateChange?.(state);
  }, [state, onStateChange]);

  // Modifier keys whose release the browser never delivered are let go
  // of here, and those a key press says are held but were never pressed
  // are pressed; see keys.ts.
  useEffect(() => {
    const el = screenRef.current;
    if (!el) return;
    const watch = watchModifiers(el, { onPointerButton: () => pacerRef.current?.pointerButton() });
    modifiersRef.current = watch;
    return () => {
      modifiersRef.current = null;
      watch.dispose();
    };
  }, []);

  // Typing stops with the connection, and with the viewer.
  useEffect(() => {
    if (state !== 'connected') typingRef.current?.abort();
  }, [state]);
  useEffect(() => () => typingRef.current?.abort(), []);

  // One connection per generation.
  useEffect(() => {
    const target = screenRef.current;
    if (!target) return;
    let cancelled = false;
    let rfb: RFB | null = null;

    void (async () => {
      let RFBClass: typeof RFB;
      try {
        RFBClass = (await import('@novnc/novnc')).default;
      } catch (err) {
        if (!cancelled) {
          setState('disconnected');
          setReason(`could not load the viewer: ${String(err)}`);
        }
        return;
      }
      if (cancelled) return;
      rfb = new RFBClass(target, wsURL, { wsProtocols: ['binary'] });
      rfbRef.current = rfb;
      // Every key event noVNC sends, from the keyboard or from Type,
      // goes through sendKey.
      const pacer = paceKeys(rfb.sendKey.bind(rfb));
      pacerRef.current = pacer;
      rfb.sendKey = (keysym, code, down) => {
        if (down === undefined) {
          pacer.send(keysym, code, true);
          pacer.send(keysym, code, false);
        } else {
          pacer.send(keysym, code, down);
        }
      };
      rfb.scaleViewport = scale;
      rfb.resizeSession = !scale;
      rfb.focusOnClick = true;
      rfb.background = '#1f2937';
      rfb.addEventListener('connect', () => {
        if (cancelled) return;
        setState('connected');
        setAttempt(0);
        if (focusOnConnect) rfb?.focus({ preventScroll: true });
      });
      // noVNC follows a security failure with a disconnect; the failure
      // is the reason worth showing.
      let refused: string | null = null;
      rfb.addEventListener('securityfailure', (e) => {
        const detail = (e as CustomEvent<{ reason?: string }>).detail;
        refused = `the desktop refused the connection${detail?.reason ? `: ${detail.reason}` : ''}`;
      });
      rfb.addEventListener('disconnect', (e) => {
        // Closed already: disconnecting it again on the way out only
        // makes noVNC log an error.
        rfb = null;
        pacer.clear();
        if (cancelled) return;
        const clean = (e as CustomEvent<{ clean: boolean }>).detail?.clean;
        const t = Date.now();
        setState('disconnected');
        setReason(refused ?? (clean ? 'the connection closed' : 'the connection was lost'));
        setLostAt(t);
        setSpread(Math.random());
        setNow(t);
        rfbRef.current = null;
      });
      rfb.addEventListener('clipboard', (e) => {
        if (!acceptClipboard) return;
        const text = (e as CustomEvent<{ text: string }>).detail?.text ?? '';
        setRemoteClipboard(text);
        // Best effort: a browser that will not let a page write the
        // clipboard unprompted still shows it in the panel.
        void navigator.clipboard?.writeText(text).catch(() => undefined);
      });
    })();

    return () => {
      cancelled = true;
      rfbRef.current = null;
      pacerRef.current?.clear();
      pacerRef.current = null;
      rfb?.disconnect();
    };
    // scale is applied to the live connection below, not by reconnecting;
    // the options are fixed for the viewer's life.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [wsURL, generation]);

  useEffect(() => {
    const rfb = rfbRef.current;
    if (!rfb) return;
    rfb.scaleViewport = scale;
    rfb.resizeSession = !scale;
  }, [scale, state]);

  const reconnect = useCallback((nextAttempt: (n: number) => number) => {
    setState('connecting');
    setReason(null);
    setLostAt(null);
    setAttempt(nextAttempt);
    setGeneration((g) => g + 1);
  }, []);

  // Reconnect by itself after a disconnect, backing off, with the
  // countdown shown.
  const retryAt = lostAt === null || !autoReconnect ? null : lostAt + jittered(reconnectDelay(attempt), spread);
  useEffect(() => {
    if (retryAt === null) return;
    const tick = setInterval(() => setNow(Date.now()), 500);
    const timer = setTimeout(() => reconnect((n) => n + 1), Math.max(0, retryAt - Date.now()));
    return () => {
      clearInterval(tick);
      clearTimeout(timer);
    };
  }, [retryAt, reconnect]);
  const retryIn = retryAt === null ? null : Math.max(0, Math.ceil((retryAt - now) / 1000));

  const reconnectNow = useCallback(() => reconnect(() => 0), [reconnect]);

  const fullscreen = useCallback(() => {
    const el = frameRef.current;
    if (!el) return;
    if (document.fullscreenElement) {
      void document.exitFullscreen().catch(() => undefined);
    } else {
      void el.requestFullscreen?.().catch(() => undefined);
    }
  }, []);

  const send = useCallback(() => {
    rfbRef.current?.clipboardPasteFrom(toSend);
    // Without preventScroll the page scrolls the desktop into view, and
    // what was under the pointer moves.
    rfbRef.current?.focus({ preventScroll: true });
  }, [toSend]);

  // Types the text as key presses, for a desktop that takes no
  // clipboard text; pressed again, stops.
  const typeIt = useCallback(() => {
    if (typingRef.current) {
      typingRef.current.abort();
      return;
    }
    const rfb = rfbRef.current;
    if (!rfb) return;
    const ctl = new AbortController();
    typingRef.current = ctl;
    setTyping(true);
    // A modifier left held would turn the text into shortcuts.
    modifiersRef.current?.releaseAll();
    rfb.focus({ preventScroll: true });
    void typeText((keysym, code, down) => rfb.sendKey(keysym, code, down), toSend, {
      signal: ctl.signal,
    }).finally(() => {
      if (typingRef.current !== ctl) return;
      typingRef.current = null;
      setTyping(false);
    });
  }, [toSend]);

  const hoverText = fill ? 'hover:text-white' : 'hover:text-gray-800';

  return (
    <div className={fill ? 'flex h-full flex-col' : 'space-y-2'}>
      <div
        className={
          fill
            ? 'flex flex-wrap items-center gap-3 bg-gray-900 px-2 py-1 text-xs text-gray-300'
            : 'flex flex-wrap items-center gap-3 text-xs text-gray-600'
        }
      >
        <StatusLabel state={state} reason={reason} retryIn={retryIn} />
        {state === 'disconnected' && (
          <button onClick={reconnectNow} className="text-brand-600 hover:underline">
            Reconnect now
          </button>
        )}
        <div className="ml-auto flex items-center gap-3">
          {!scaleOnly && (
            <label className="flex items-center gap-1">
              <input type="checkbox" checked={scale} onChange={(e) => setScale(e.target.checked)} />
              Scale to fit
            </label>
          )}
          <button
            onClick={() => setClipboardOpen((o) => !o)}
            className={hoverText}
            aria-expanded={clipboardOpen}
          >
            Clipboard
          </button>
          <button onClick={fullscreen} className={hoverText}>
            Full screen
          </button>
          {toolbarExtra}
        </div>
      </div>

      {clipboardOpen && (
        <div className="grid gap-3 rounded-sm border border-gray-200 bg-white p-3 text-sm md:grid-cols-2">
          <div>
            <label htmlFor="desktop-paste" className="block text-xs font-medium text-gray-700">
              Text for the desktop
            </label>
            <textarea
              id="desktop-paste"
              value={toSend}
              onChange={(e) => setToSend(e.target.value)}
              rows={3}
              className="mt-1 w-full rounded-sm border border-gray-300 px-2 py-1 font-mono text-xs"
            />
            <div className="mt-1 flex items-center gap-2">
              <button
                onClick={typeIt}
                disabled={state !== 'connected' || (toSend === '' && !typing)}
                className="rounded-sm bg-brand-600 px-3 py-1 text-xs font-medium text-white hover:bg-brand-700 disabled:opacity-60"
              >
                {typing ? 'Stop typing' : 'Type'}
              </button>
              <button
                onClick={send}
                disabled={state !== 'connected' || toSend === '' || typing}
                className="rounded-sm border border-gray-300 bg-white px-3 py-1 text-xs text-gray-700 hover:bg-gray-50 disabled:opacity-60"
              >
                Send to clipboard
              </button>
            </div>
            <p className="mt-1 text-xs text-gray-500">
              Type presses the keys for the text in the window that has focus on the desktop, as
              a US keyboard would. Send to clipboard works only on desktops that accept clipboard
              text.
            </p>
          </div>
          {acceptClipboard && (
            <div>
              <label htmlFor="desktop-copied" className="block text-xs font-medium text-gray-700">
                Last copied on the desktop
              </label>
              <textarea
                id="desktop-copied"
                value={remoteClipboard}
                readOnly
                rows={3}
                className="mt-1 w-full rounded-sm border border-gray-300 bg-gray-50 px-2 py-1 font-mono text-xs"
              />
            </div>
          )}
        </div>
      )}

      <div
        ref={frameRef}
        className={
          fill
            ? 'relative min-h-0 w-full flex-1 overflow-hidden bg-gray-800'
            : 'relative w-full overflow-hidden rounded-sm border border-gray-200 bg-gray-800'
        }
        style={fill ? undefined : { height: 'calc(100vh - 13rem)' }}
        data-fill={fill ? 'true' : undefined}
      >
        <div ref={screenRef} className="h-full w-full" data-testid="desktop-screen" />
      </div>
    </div>
  );
}

function StatusLabel({
  state,
  reason,
  retryIn,
}: {
  state: ViewerState;
  reason: string | null;
  retryIn: number | null;
}) {
  switch (state) {
    case 'connecting':
      return <span>Connecting…</span>;
    case 'connected':
      return <span className="text-green-700">Connected</span>;
    case 'disconnected':
      return (
        <span className="text-amber-700">
          Disconnected{reason ? `: ${reason}` : ''}.
          {retryIn !== null && ` Reconnecting in ${retryIn}s.`}
        </span>
      );
  }
}
