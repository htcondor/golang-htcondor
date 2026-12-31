// The viewer with noVNC's real RFB client, against a stand-in VNC server
// on a fake WebSocket: what key events reach the wire for key presses
// as a browser, or browser automation, delivers them.

import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { DesktopViewer } from './DesktopViewer';
import { ADDED_MODIFIER_MAX_MS } from './keys';

const XK_Shift_L = 0xffe1;
const XK_Control_L = 0xffe3;
// Super_L or Super_R: noVNC picks by the event's location.
const isSuper = (k: number) => k === 0xffeb || k === 0xffec;

type Key = { down: boolean; keysym: number; scancode?: number };

// FakeVNC answers the RFB handshake (version 3.8, no security, a 4x4
// desktop) and decodes the key events the client sends after it.
class FakeVNC {
  static last: FakeVNC | null = null;
  binaryType = 'blob';
  protocol = '';
  readyState = 'connecting';
  onopen: ((e: unknown) => void) | null = null;
  onmessage: ((e: { data: ArrayBuffer }) => void) | null = null;
  onclose: ((e: unknown) => void) | null = null;
  onerror: ((e: unknown) => void) | null = null;
  private step = 0;
  private rest = new Uint8Array(0);
  keys: Key[] = [];

  constructor() {
    FakeVNC.last = this;
    setTimeout(() => {
      this.readyState = 'open';
      this.onopen?.({});
      this.push(new TextEncoder().encode('RFB 003.008\n'));
    }, 0);
  }

  // Later, as a socket would: never inside the client's send.
  push(bytes: Uint8Array) {
    const data = bytes.slice().buffer;
    setTimeout(() => this.onmessage?.({ data }), 0);
  }

  // Tell the client the server takes QEMU's extended key events.
  offerQEMUKeys() {
    const msg = new Uint8Array(16);
    const v = new DataView(msg.buffer);
    v.setUint16(2, 1); // one rectangle
    v.setInt32(12, -258); // QEMU Extended Key Event pseudo-encoding
    this.push(msg);
  }

  send(data: Uint8Array) {
    const bytes = data.slice();
    switch (this.step++) {
      case 0: // version
        this.push(new Uint8Array([1, 1])); // one security type: None
        return;
      case 1: // chosen security type
        this.push(new Uint8Array([0, 0, 0, 0])); // OK
        return;
      case 2: {
        // ClientInit; ServerInit follows
        const name = new TextEncoder().encode('test');
        const init = new Uint8Array(24 + name.length);
        const v = new DataView(init.buffer);
        v.setUint16(0, 4);
        v.setUint16(2, 4);
        init.set([32, 24, 0, 1], 4); // bpp, depth, big-endian, true colour
        v.setUint16(8, 255);
        v.setUint16(10, 255);
        v.setUint16(12, 255);
        init.set([16, 8, 0], 14);
        v.setUint32(20, name.length);
        init.set(name, 24);
        this.push(init);
        return;
      }
    }
    const buf = new Uint8Array(this.rest.length + bytes.length);
    buf.set(this.rest);
    buf.set(bytes, this.rest.length);
    let i = 0;
    const v = new DataView(buf.buffer);
    for (;;) {
      if (i >= buf.length) break;
      let len: number;
      switch (buf[i]) {
        case 0: len = 20; break; // SetPixelFormat
        case 2: len = i + 4 <= buf.length ? 4 + 4 * v.getUint16(i + 2) : Infinity; break; // SetEncodings
        case 3: len = 10; break; // FramebufferUpdateRequest
        case 4: len = 8; break; // KeyEvent
        case 5: len = 6; break; // PointerEvent
        case 255: len = 12; break; // QEMU extended key event
        default: throw new Error(`unexpected client message ${buf[i]}`);
      }
      if (i + len > buf.length) break;
      if (buf[i] === 4) this.keys.push({ down: buf[i + 1] === 1, keysym: v.getUint32(i + 4) });
      if (buf[i] === 255) {
        this.keys.push({ down: v.getUint16(i + 2) === 1, keysym: v.getUint32(i + 4), scancode: v.getUint32(i + 8) });
      }
      i += len;
    }
    this.rest = buf.slice(i);
  }

  close() {
    this.readyState = 'closed';
  }
}

// What the server saw, as "+name" for a press and "-name" for a release.
function named(keys: Key[]): string[] {
  const name = (k: number) =>
    k === XK_Shift_L ? 'Shift' : k === XK_Control_L ? 'Control' : isSuper(k) ? 'Super' : k < 0x100 ? String.fromCharCode(k) : `0x${k.toString(16)}`;
  return keys.map((k) => `${k.down ? '+' : '-'}${name(k.keysym)}`);
}

// A 2D context that draws nothing.
function noCanvas() {
  const image = (w = 1, h = 1) => ({ data: new Uint8ClampedArray(w * h * 4), width: w, height: h });
  const ctx = new Proxy(
    { createImageData: image, getImageData: (_x: number, _y: number, w: number, h: number) => image(w, h) },
    { get: (t, p) => (p in t ? t[p as keyof typeof t] : () => undefined) },
  );
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockImplementation(
    () => ctx as unknown as CanvasRenderingContext2D,
  );
}

async function connected(): Promise<{ vnc: FakeVNC; canvas: HTMLCanvasElement }> {
  render(<DesktopViewer wsURL="wss://console.example/ws" />);
  await waitFor(() => expect(screen.getByText('Connected')).toBeTruthy());
  const canvas = screen.getByTestId('desktop-screen').querySelector('canvas');
  if (!canvas) throw new Error('no canvas');
  return { vnc: FakeVNC.last!, canvas };
}

// Lets paced key events go out.
async function settle() {
  await act(async () => {
    await new Promise((r) => setTimeout(r, 300));
  });
}

describe('DesktopViewer with noVNC', () => {
  beforeEach(() => {
    FakeVNC.last = null;
    vi.stubGlobal('WebSocket', FakeVNC);
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    noCanvas();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('sends Shift for a shifted character whose Shift press never came', async () => {
    const { vnc, canvas } = await connected();
    // "s:" as Chrome DevTools input delivers it: Shift as a flag only.
    for (const init of [
      { key: 's', code: 'KeyS' },
      { key: ':', code: 'Semicolon', shiftKey: true },
    ]) {
      fireEvent.keyDown(canvas, init);
      fireEvent.keyUp(canvas, init);
    }
    await settle();
    expect(named(vnc.keys)).toEqual(['+s', '-s', '+Shift', '+:', '-:', '-Shift']);
  });

  it('sends Control for a Ctrl+A whose Control press never came', async () => {
    const { vnc, canvas } = await connected();
    fireEvent.keyDown(canvas, { key: 'a', code: 'KeyA', ctrlKey: true });
    fireEvent.keyUp(canvas, { key: 'a', code: 'KeyA', ctrlKey: true });
    await settle();
    expect(named(vnc.keys)).toEqual(['+Control', '+a', '-a', '-Control']);
  });

  it('sends a real Shift press once', async () => {
    const { vnc, canvas } = await connected();
    fireEvent.keyDown(canvas, { key: 'Shift', code: 'ShiftLeft', shiftKey: true });
    fireEvent.keyDown(canvas, { key: 'A', code: 'KeyA', shiftKey: true });
    fireEvent.keyUp(canvas, { key: 'A', code: 'KeyA', shiftKey: true });
    fireEvent.keyUp(canvas, { key: 'Shift', code: 'ShiftLeft' });
    await settle();
    expect(named(vnc.keys)).toEqual(['+Shift', '+A', '-A', '-Shift']);
  });

  it('releases a Windows key left held when focus leaves the desktop', async () => {
    const { vnc, canvas } = await connected();
    fireEvent.keyDown(canvas, { key: 'Meta', code: 'MetaLeft', metaKey: true, keyCode: 91 });
    // Its keyup goes elsewhere: focus moved off the desktop.
    fireEvent.focusOut(canvas);
    await settle();
    expect(named(vnc.keys)).toEqual(['+Super', '-Super']);
  });

  it('releases a Windows key press that named no code', async () => {
    const { vnc, canvas } = await connected();
    fireEvent.keyDown(canvas, { key: 'Meta', metaKey: true, keyCode: 91 });
    fireEvent.focusOut(canvas);
    await settle();
    expect(named(vnc.keys)).toEqual(['+Super', '-Super']);
  });

  it('never leaves a Windows key it pressed held', async () => {
    const { vnc, canvas } = await connected();
    // Win+R as flags only, its release lost.
    fireEvent.keyDown(canvas, { key: 'r', code: 'KeyR', metaKey: true });
    await act(async () => {
      await new Promise((r) => setTimeout(r, ADDED_MODIFIER_MAX_MS + 100));
    });
    expect(named(vnc.keys)).toEqual(['+Super', '+r', '-Super']);
    // The key itself goes when focus does.
    fireEvent.focusOut(canvas);
    await settle();
    expect(named(vnc.keys)).toEqual(['+Super', '+r', '-Super', '-r']);
  });

  it('sends the Shift scancode too, to a server that takes scancodes', async () => {
    const { vnc, canvas } = await connected();
    vnc.offerQEMUKeys();
    await settle();
    fireEvent.keyDown(canvas, { key: ':', code: 'Semicolon', shiftKey: true });
    fireEvent.keyUp(canvas, { key: ':', code: 'Semicolon', shiftKey: true });
    await settle();
    expect(vnc.keys).toEqual([
      { down: true, keysym: XK_Shift_L, scancode: 0x2a },
      { down: true, keysym: 0x3a, scancode: 0x27 },
      { down: false, keysym: 0x3a, scancode: 0x27 },
      { down: false, keysym: XK_Shift_L, scancode: 0x2a },
    ]);
  });
});
