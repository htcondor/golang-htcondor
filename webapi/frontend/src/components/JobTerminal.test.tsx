import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { JobTerminal } from './JobTerminal';

vi.mock('@xterm/xterm/css/xterm.css', () => ({}));
vi.mock('@xterm/xterm', () => ({
  Terminal: class {
    cols = 80;
    rows = 24;
    written: string[] = [];
    loadAddon() {}
    open() {}
    focus() {}
    dispose() {}
    write(s: string | Uint8Array) {
      this.written.push(typeof s === 'string' ? s : new TextDecoder().decode(s));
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
    vi.stubGlobal('WebSocket', FakeSocket);
  });
  afterEach(() => {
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
