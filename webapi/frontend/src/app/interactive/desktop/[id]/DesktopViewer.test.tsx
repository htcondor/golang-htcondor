import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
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
  focus() {}
  clipboardPasteFrom(text: string) {
    this.pasted.push(text);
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
  });
  afterEach(() => {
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
    fireEvent.change(screen.getByLabelText(/Send text to the desktop/), {
      target: { value: 'to the desktop' },
    });
    fireEvent.click(screen.getByText('Send'));
    expect(rfb.pasted).toEqual(['to the desktop']);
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
    expect(reconnectDelay(4)).toBe(30_000);
    expect(reconnectDelay(40)).toBe(30_000);
  });
});
