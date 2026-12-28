import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  keyEventsFor,
  keysymFor,
  releasedModifiers,
  strokesFor,
  typeText,
  TYPE_EVENT_MS,
  watchModifiers,
} from './keys';

const SHIFT = 0xffe1;

describe('strokesFor', () => {
  it('puts each character on its US key, shifted where that layout shifts it', () => {
    expect(strokesFor('aZ5%_:')).toEqual([
      { keysym: 0x61, code: 'KeyA', shift: false },
      { keysym: 0x5a, code: 'KeyZ', shift: true },
      { keysym: 0x35, code: 'Digit5', shift: false },
      { keysym: 0x25, code: 'Digit5', shift: true },
      { keysym: 0x5f, code: 'Minus', shift: true },
      { keysym: 0x3a, code: 'Semicolon', shift: true },
    ]);
  });

  it('types an address as it is written', () => {
    const text = 'https://example.org/a_b?c=1&d=~e';
    const typed = strokesFor(text);
    expect(typed.map((s) => String.fromCharCode(s.keysym)).join('')).toBe(text);
    expect(typed.every((s) => s.code !== null)).toBe(true);
    expect(typed.filter((s) => s.shift).map((s) => String.fromCharCode(s.keysym))).toEqual([
      ':',
      '_',
      '?',
      '&',
      '~',
    ]);
  });

  it('presses Enter for a line break and Tab for a tab, and drops other control characters', () => {
    expect(strokesFor('a\r\nb\nc\td\u0007').map((s) => s.code)).toEqual([
      'KeyA',
      'Enter',
      'KeyB',
      'Enter',
      'KeyC',
      'Tab',
      'KeyD',
    ]);
  });

  it('sends a character a US keyboard has no key for by itself alone', () => {
    expect(strokesFor('é€')).toEqual([
      { keysym: 0xe9, code: null, shift: false },
      { keysym: 0x010020ac, code: null, shift: false },
    ]);
  });
});

describe('keysymFor', () => {
  it('is the character for Latin-1 and offset Unicode beyond it', () => {
    expect(keysymFor(0x41)).toBe(0x41);
    expect(keysymFor(0xff)).toBe(0xff);
    expect(keysymFor(0x1f600)).toBe(0x0101f600);
  });
});

describe('keyEventsFor', () => {
  it('wraps a shifted key in a Shift press', () => {
    expect(keyEventsFor({ keysym: 0x41, code: 'KeyA', shift: true })).toEqual([
      [SHIFT, 'ShiftLeft', true],
      [0x41, 'KeyA', true],
      [0x41, 'KeyA', false],
      [SHIFT, 'ShiftLeft', false],
    ]);
  });
});

describe('typeText', () => {
  afterEach(() => vi.useRealTimers());

  it('sends one character at a time, no faster than the desktop takes them', async () => {
    vi.useFakeTimers();
    const sent: [number, string | null, boolean][] = [];
    const done = typeText((k, c, d) => sent.push([k, c, d]), 'aB');
    expect(sent.length).toBe(2);
    await vi.advanceTimersByTimeAsync(2 * TYPE_EVENT_MS - 1);
    expect(sent.length).toBe(2);
    await vi.advanceTimersByTimeAsync(1);
    expect(sent.length).toBe(6);
    await vi.advanceTimersByTimeAsync(4 * TYPE_EVENT_MS);
    await done;
    expect(sent.map(([k]) => k)).toEqual([0x61, 0x61, SHIFT, 0x42, 0x42, SHIFT]);
  });

  it('stops between characters when aborted, never holding Shift', async () => {
    vi.useFakeTimers();
    const ctl = new AbortController();
    const sent: [number, string | null, boolean][] = [];
    const done = typeText((k, c, d) => sent.push([k, c, d]), 'ABC', { signal: ctl.signal });
    ctl.abort();
    await done;
    expect(sent).toEqual([
      [SHIFT, 'ShiftLeft', true],
      [0x41, 'KeyA', true],
      [0x41, 'KeyA', false],
      [SHIFT, 'ShiftLeft', false],
    ]);
  });
});

describe('releasedModifiers', () => {
  const up = { altKey: false, ctrlKey: false, shiftKey: false, metaKey: false };

  it('names the held keys the event says are up', () => {
    expect(releasedModifiers(['AltLeft', 'ShiftLeft'], { ...up, shiftKey: true })).toEqual(['AltLeft']);
    expect(releasedModifiers(['MetaLeft', 'ControlRight'], up)).toEqual(['MetaLeft', 'ControlRight']);
    expect(releasedModifiers(['AltLeft'], { ...up, altKey: true })).toEqual([]);
  });

  it('counts AltGr as Alt and Control held', () => {
    const altGr = { ...up, getModifierState: (k: string) => k === 'AltGraph' };
    expect(releasedModifiers(['ControlLeft', 'AltRight'], altGr)).toEqual([]);
  });
});

describe('watchModifiers', () => {
  function setup() {
    const el = document.createElement('div');
    const canvas = document.createElement('canvas');
    el.appendChild(canvas);
    document.body.appendChild(el);
    const ups: string[] = [];
    canvas.addEventListener('keyup', (e) => ups.push(e.code));
    const watch = watchModifiers(el);
    const key = (type: string, init: KeyboardEventInit) =>
      canvas.dispatchEvent(new KeyboardEvent(type, { bubbles: true, ...init }));
    return { el, canvas, ups, watch, key };
  }

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('releases a held Alt on a click that says Alt is up', () => {
    const { canvas, ups, watch, key } = setup();
    key('keydown', { code: 'AltLeft', altKey: true });
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, altKey: true }));
    expect(ups).toEqual([]);
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(ups).toEqual(['AltLeft']);
    // Once only.
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(ups).toEqual(['AltLeft']);
    watch.dispose();
  });

  it('releases a held modifier before a key press that says it is up', () => {
    const { ups, watch, key } = setup();
    const order: string[] = [];
    key('keydown', { code: 'AltLeft', altKey: true });
    key('keydown', { code: 'ControlLeft', altKey: true, ctrlKey: true });
    key('keyup', { code: 'ControlLeft', altKey: true });
    const seen = (e: Event) => order.push(`${e.type} ${(e as KeyboardEvent).code}`);
    document.querySelector('canvas')!.addEventListener('keydown', seen);
    document.querySelector('canvas')!.addEventListener('keyup', seen);
    key('keydown', { code: 'KeyF' });
    expect(order).toEqual(['keyup AltLeft', 'keydown KeyF']);
    expect(ups).toEqual(['ControlLeft', 'AltLeft']);
    watch.dispose();
  });

  it('leaves alone a modifier whose own keyup came', () => {
    const { canvas, ups, watch, key } = setup();
    key('keydown', { code: 'ShiftLeft', shiftKey: true });
    key('keyup', { code: 'ShiftLeft' });
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(ups).toEqual(['ShiftLeft']);
    watch.dispose();
  });

  it('releases everything held when focus leaves the desktop, or when asked', () => {
    const { canvas, ups, watch, key } = setup();
    key('keydown', { code: 'MetaLeft', metaKey: true });
    canvas.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    expect(ups).toEqual(['MetaLeft']);
    key('keydown', { code: 'ControlRight', ctrlKey: true });
    watch.releaseAll();
    expect(ups).toEqual(['MetaLeft', 'ControlRight']);
    watch.dispose();
  });

  it('stops watching when disposed', () => {
    const { canvas, ups, watch, key } = setup();
    watch.dispose();
    key('keydown', { code: 'AltLeft', altKey: true });
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(ups).toEqual([]);
  });
});
