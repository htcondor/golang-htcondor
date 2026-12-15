import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { JobTerminal } from './JobTerminal';

// What the terminal was given to show, in order.
const xterm = vi.hoisted(() => ({ written: [] as string[] }));

vi.mock('@xterm/xterm/css/xterm.css', () => ({}));
vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    loadAddon() {}
    open() {}
    focus() {}
    dispose() {}
    write(s: string | Uint8Array) {
      xterm.written.push(typeof s === 'string' ? s : new TextDecoder().decode(s));
    }
    onData() {
      return { dispose() {} };
    }
  },
}));
vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit() {}
  },
}));

// A WebSocket the test opens and closes by hand.
class FakeSocket {
  static OPEN = 1;
  static all: FakeSocket[] = [];
  readyState = 0;
  binaryType = 'blob';
  private listeners: Record<string, ((ev: unknown) => void)[]> = {};
  constructor(public url: string) {
    FakeSocket.all.push(this);
  }
  addEventListener(type: string, fn: (ev: unknown) => void) {
    (this.listeners[type] ??= []).push(fn);
  }
  emit(type: string, ev: unknown = {}) {
    for (const fn of this.listeners[type] ?? []) fn(ev);
  }
  open() {
    this.readyState = 1;
    this.emit('open');
  }
  drop() {
    this.readyState = 3;
    this.emit('error');
    this.emit('close', { wasClean: false, code: 1006, reason: '' });
  }
  send() {}
  close() {
    this.readyState = 3;
  }
}

async function step(ms: number) {
  for (let t = 0; t < ms; t += 100) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100);
    });
  }
}

describe('JobTerminal', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    FakeSocket.all = [];
    xterm.written = [];
    vi.stubGlobal('WebSocket', FakeSocket);
    // The middle of the jitter: each wait is its backoff exactly.
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  // The API server restarting drops the socket; once it is back the
  // terminal connects again by itself.
  it('reconnects a connection that drops, until one opens', async () => {
    render(<JobTerminal jobID="1.0" reconnect />);
    await step(100);
    expect(FakeSocket.all).toHaveLength(1);
    act(() => FakeSocket.all[0].open());

    act(() => FakeSocket.all[0].drop());
    expect(screen.getByText('Connection lost. Reconnecting…')).toBeTruthy();
    await step(1_100);
    expect(FakeSocket.all).toHaveLength(2);

    // The server is still down.
    act(() => FakeSocket.all[1].drop());
    await step(2_100);
    expect(FakeSocket.all).toHaveLength(3);

    act(() => FakeSocket.all[2].open());
    expect(screen.queryByText(/Reconnecting/)).toBeNull();
    expect(screen.queryByText(/Connection lost/)).toBeNull();
  });

  // A server that upgrades and then drops (one crash-looping, or a
  // proxy cutting the upgraded stream) is backed off from like one that
  // refuses: an open with no shell behind it is not a good connection.
  it('backs off against a server that accepts and then drops', async () => {
    render(<JobTerminal jobID="1.0" reconnect />);
    await step(100);
    // Every socket the terminal opens is accepted and then dropped, for
    // half a minute.
    let seen = 0;
    for (let t = 0; t < 30_000; t += 500) {
      while (seen < FakeSocket.all.length) {
        const s = FakeSocket.all[seen++];
        act(() => s.open());
        act(() => s.drop());
      }
      await step(500);
    }
    // 1, 2, 4, 8 and 10s apart: six sockets. Reset on each open, it
    // would be one a second.
    expect(FakeSocket.all.length).toBeLessThanOrEqual(7);
  });

  // Shell output is a good connection: the next drop starts the backoff
  // over, and the new shell is announced once it is there, not on open.
  it('says the shell is new once it speaks, and starts the backoff over', async () => {
    const shellSays = (s: FakeSocket, text: string) =>
      act(() => s.emit('message', { data: new TextEncoder().encode(text).buffer }));
    const announced = () => xterm.written.filter((w) => w.includes('this is a new shell')).length;

    render(<JobTerminal jobID="1.0" reconnect />);
    await step(100);
    act(() => FakeSocket.all[0].open());
    shellSays(FakeSocket.all[0], '$ ');

    // Two failed reconnects: the third waits 4s.
    act(() => FakeSocket.all[0].drop());
    await step(1_100);
    act(() => FakeSocket.all[1].drop());
    await step(2_100);
    act(() => FakeSocket.all[2].open());
    expect(announced()).toBe(0);
    shellSays(FakeSocket.all[2], '$ ');
    expect(announced()).toBe(1);
    expect(xterm.written.indexOf(xterm.written.find((w) => w.includes('new shell'))!)).toBe(
      xterm.written.length - 2,
    );

    // That one spoke, so the next drop is retried after 1s again.
    act(() => FakeSocket.all[2].drop());
    await step(1_100);
    expect(FakeSocket.all).toHaveLength(4);
  });

  it('does not reconnect a session that exited', async () => {
    render(<JobTerminal jobID="1.0" reconnect />);
    await step(100);
    act(() => FakeSocket.all[0].open());
    act(() => FakeSocket.all[0].emit('message', { data: JSON.stringify({ type: 'exit', code: 0 }) }));
    act(() => FakeSocket.all[0].drop());
    await step(15_000);
    expect(FakeSocket.all).toHaveLength(1);
  });

  it('does not reconnect unless asked to', async () => {
    render(<JobTerminal jobID="1.0" />);
    await step(100);
    act(() => FakeSocket.all[0].open());
    act(() => FakeSocket.all[0].drop());
    await step(15_000);
    expect(FakeSocket.all).toHaveLength(1);
  });
});
