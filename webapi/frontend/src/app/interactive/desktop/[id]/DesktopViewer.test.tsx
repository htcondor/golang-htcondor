import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// A stand-in for noVNC's RFB: records what the viewer set on it, and
// lets a test fire the events a real connection would.
class FakeRFB extends EventTarget {
  static instances: FakeRFB[] = [];
  url: string;
  options: unknown;
  scaleViewport = false;
  resizeSession = false;
  focusOnClick = false;
  background = '';
  pasted: string[] = [];
  disconnected = false;
  constructor(_target: HTMLElement, url: string, options?: unknown) {
    super();
    this.url = url;
    this.options = options;
    FakeRFB.instances.push(this);
  }
  disconnect() {
    this.disconnected = true;
  }
  focused = 0;
  focus() {
    this.focused++;
  }
  clipboardPasteFrom(text: string) {
    this.pasted.push(text);
  }
  keys: [number, string | null, boolean | undefined][] = [];
  sendKey(keysym: number, code: string | null, down?: boolean) {
    this.keys.push([keysym, code, down]);
  }
  fire(type: string, detail?: unknown) {
    act(() => {
      this.dispatchEvent(new CustomEvent(type, { detail }));
    });
  }
}

vi.mock('@novnc/novnc', () => ({ default: FakeRFB }));

import { DesktopViewer, reconnectDelay } from './DesktopViewer';

const URL = 'wss://console.example/api/v1/jobs/1.0/proxy/unix/desktop.sock/websockify';

async function connection(n: number): Promise<FakeRFB> {
  await waitFor(() => expect(FakeRFB.instances.length).toBe(n));
  return FakeRFB.instances[n - 1];
}

describe('DesktopViewer', () => {
  beforeEach(() => {
    FakeRFB.instances = [];
    // The middle of the jitter: each wait is its backoff exactly.
    vi.spyOn(Math, 'random').mockReturnValue(0.5);
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it('opens the WebSocket it is given and says when it is connected', async () => {
    render(<DesktopViewer wsURL={URL} />);
    expect(screen.getByText('Connecting…')).toBeTruthy();
    const rfb = await connection(1);
    expect(rfb.url).toBe(URL);
    expect(rfb.options).toEqual({ wsProtocols: ['binary'] });
    // Remote resize by default.
    expect(rfb.resizeSession).toBe(true);
    expect(rfb.scaleViewport).toBe(false);
    rfb.fire('connect');
    expect(screen.getByText('Connected')).toBeTruthy();
  });

  it('switches between remote resize and scaling on the live connection', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    fireEvent.click(screen.getByLabelText('Scale to fit'));
    expect(rfb.scaleViewport).toBe(true);
    expect(rfb.resizeSession).toBe(false);
    expect(FakeRFB.instances.length).toBe(1);
  });

  it('reconnects by itself after a lost connection, and shows the countdown', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const first = await connection(1);
    first.fire('connect');
    vi.useFakeTimers();
    first.fire('disconnect', { clean: false });
    expect(screen.getByText(/the connection was lost/)).toBeTruthy();
    expect(screen.getByText(/Reconnecting in 1s/)).toBeTruthy();
    await act(async () => {
      vi.advanceTimersByTime(reconnectDelay(0));
    });
    vi.useRealTimers();
    const second = await connection(2);
    expect(second.url).toBe(URL);
  });

  it('leaves the reconnecting to the page when told to', async () => {
    const states: string[] = [];
    render(<DesktopViewer wsURL={URL} autoReconnect={false} onStateChange={(s) => states.push(s)} />);
    const first = await connection(1);
    first.fire('connect');
    vi.useFakeTimers();
    first.fire('disconnect', { clean: false });
    expect(screen.queryByText(/Reconnecting in/)).toBeNull();
    await act(async () => {
      vi.advanceTimersByTime(60_000);
    });
    vi.useRealTimers();
    expect(FakeRFB.instances.length).toBe(1);
    expect(states.at(-1)).toBe('disconnected');
  });

  it('reconnects at once when asked', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const first = await connection(1);
    first.fire('disconnect', { clean: true });
    fireEvent.click(screen.getByText('Reconnect now'));
    await connection(2);
  });

  it('shows why the desktop refused, not just that it closed', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('securityfailure', { status: 1, reason: 'no' });
    rfb.fire('disconnect', { clean: true });
    expect(screen.getByText(/the desktop refused the connection: no/)).toBeTruthy();
  });

  it('carries the clipboard both ways', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    fireEvent.click(screen.getByText('Clipboard'));
    rfb.fire('clipboard', { text: 'from the desktop' });
    expect(
      (screen.getByLabelText('Last copied on the desktop') as HTMLTextAreaElement).value,
    ).toBe('from the desktop');
    fireEvent.change(screen.getByLabelText('Text for the desktop'), {
      target: { value: 'to the desktop' },
    });
    fireEvent.click(screen.getByText('Send to clipboard'));
    expect(rfb.pasted).toEqual(['to the desktop']);
  });

  it('types the text as key presses, with Shift where it is needed', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    fireEvent.click(screen.getByText('Clipboard'));
    fireEvent.change(screen.getByLabelText('Text for the desktop'), { target: { value: 'a_' } });
    fireEvent.click(screen.getByText('Type'));
    await waitFor(() => expect(screen.getByText('Type')).toBeTruthy());
    expect(rfb.keys).toEqual([
      [0x61, 'KeyA', true],
      [0x61, 'KeyA', false],
      [0xffe1, 'ShiftLeft', true],
      [0x5f, 'Minus', true],
      [0x5f, 'Minus', false],
      [0xffe1, 'ShiftLeft', false],
    ]);
    expect(rfb.pasted).toEqual([]);
  });

  it('stops typing when asked, and when the connection goes', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    fireEvent.click(screen.getByText('Clipboard'));
    fireEvent.change(screen.getByLabelText('Text for the desktop'), {
      target: { value: 'a long line of text' },
    });
    vi.useFakeTimers();
    fireEvent.click(screen.getByText('Type'));
    // The press at once; the release follows it, paced.
    expect(rfb.keys).toEqual([[0x61, 'KeyA', true]]);
    fireEvent.click(screen.getByText('Stop typing'));
    await act(async () => {
      vi.advanceTimersByTime(10_000);
    });
    // Stopping still lets go of the key.
    expect(rfb.keys).toEqual([
      [0x61, 'KeyA', true],
      [0x61, 'KeyA', false],
    ]);
    expect(screen.getByText('Type')).toBeTruthy();

    fireEvent.click(screen.getByText('Type'));
    expect(rfb.keys.length).toBe(3);
    rfb.fire('disconnect', { clean: false });
    await act(async () => {
      vi.advanceTimersByTime(10_000);
    });
    expect(rfb.keys.length).toBe(3);
  });

  it('paces key events, and sends what waits before a click', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    vi.useFakeTimers();
    // A burst, as browser automation sends one.
    const sendKey = (rfb as unknown as { sendKey: (k: number, c: string | null, d?: boolean) => void }).sendKey;
    sendKey(0x61, 'KeyA');
    sendKey(0x62, 'KeyB');
    expect(rfb.keys).toEqual([[0x61, 'KeyA', true]]);
    await act(async () => {
      vi.advanceTimersByTime(12);
    });
    expect(rfb.keys.length).toBe(2);
    fireEvent.mouseDown(screen.getByTestId('desktop-screen'));
    expect(rfb.keys).toEqual([
      [0x61, 'KeyA', true],
      [0x61, 'KeyA', false],
      [0x62, 'KeyB', true],
      [0x62, 'KeyB', false],
    ]);
  });

  it('presses Control for a Ctrl+A whose Control press never came', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    const canvas = document.createElement('canvas');
    screen.getByTestId('desktop-screen').appendChild(canvas);
    const seen: string[] = [];
    canvas.addEventListener('keydown', (e) => seen.push(`+${e.code}`));
    fireEvent.keyDown(canvas, { code: 'KeyA', key: 'a', ctrlKey: true });
    expect(seen).toEqual(['+ControlLeft', '+KeyA']);
  });

  it('keeps the page where it is when it gives the desktop the keyboard', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    const opts: unknown[] = [];
    rfb.focus = (o?: unknown) => {
      opts.push(o);
    };
    rfb.fire('connect');
    fireEvent.click(screen.getByText('Clipboard'));
    fireEvent.change(screen.getByLabelText('Text for the desktop'), { target: { value: 'x' } });
    fireEvent.click(screen.getByText('Send to clipboard'));
    expect(opts).toEqual([{ preventScroll: true }, { preventScroll: true }]);
  });

  it('lets go of a modifier the browser stopped holding', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    rfb.fire('connect');
    // noVNC's canvas, and what reaches it.
    const canvas = document.createElement('canvas');
    screen.getByTestId('desktop-screen').appendChild(canvas);
    const ups: string[] = [];
    canvas.addEventListener('keyup', (e) => ups.push(e.code));
    fireEvent.keyDown(canvas, { code: 'AltLeft', key: 'Alt', altKey: true });
    // Its keyup never came; the next click says Alt is up.
    fireEvent.mouseDown(canvas, { altKey: false });
    expect(ups).toEqual(['AltLeft']);
  });

  it('takes the keyboard on connect, unless told not to', async () => {
    render(<DesktopViewer wsURL={URL} />);
    const own = await connection(1);
    own.fire('connect');
    expect(own.focused).toBe(1);

    render(<DesktopViewer wsURL={URL} focusOnConnect={false} />);
    const job = await connection(2);
    job.fire('connect');
    expect(job.focused).toBe(0);
  });

  it('takes no clipboard text from the desktop when told not to, and still sends', async () => {
    const written: string[] = [];
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: (t: string) => (written.push(t), Promise.resolve()) },
    });
    render(<DesktopViewer wsURL={URL} />);
    const own = await connection(1);
    own.fire('connect');
    own.fire('clipboard', { text: 'from my desktop' });
    expect(written).toEqual(['from my desktop']);
    cleanup();

    render(<DesktopViewer wsURL={URL} acceptClipboard={false} />);
    const rfb = await connection(2);
    rfb.fire('connect');
    fireEvent.click(screen.getByText('Clipboard'));
    rfb.fire('clipboard', { text: 'from the desktop' });
    expect(written).toEqual(['from my desktop']);
    expect(screen.queryByLabelText('Last copied on the desktop')).toBeNull();
    expect(screen.queryByText('from the desktop')).toBeNull();
    fireEvent.change(screen.getByLabelText('Text for the desktop'), {
      target: { value: 'to the desktop' },
    });
    fireEvent.click(screen.getByText('Send to clipboard'));
    expect(rfb.pasted).toEqual(['to the desktop']);
  });

  it('only scales, and never resizes the desktop, when told to', async () => {
    render(<DesktopViewer wsURL={URL} scaleOnly />);
    const rfb = await connection(1);
    expect(rfb.scaleViewport).toBe(true);
    expect(rfb.resizeSession).toBe(false);
    rfb.fire('connect');
    expect(rfb.resizeSession).toBe(false);
    expect(screen.queryByLabelText('Scale to fit')).toBeNull();
  });

  it('closes the connection when it goes away', async () => {
    const { unmount } = render(<DesktopViewer wsURL={URL} />);
    const rfb = await connection(1);
    unmount();
    expect(rfb.disconnected).toBe(true);
  });

  it('backs off, then holds at the longest wait', () => {
    expect(reconnectDelay(0)).toBe(1_000);
    expect(reconnectDelay(1)).toBe(2_000);
    expect(reconnectDelay(4)).toBe(10_000);
    expect(reconnectDelay(40)).toBe(10_000);
  });
});
