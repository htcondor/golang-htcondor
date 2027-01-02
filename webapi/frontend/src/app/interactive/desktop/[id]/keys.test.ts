import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  keyEventsFor,
  keysymFor,
  missingModifiers,
  needsShift,
  paceKeys,
  ADDED_MODIFIER_MAX_MS,
  POINTER_SETTLE_MS,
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

describe('needsShift', () => {
  const plain = { code: '', altKey: false, ctrlKey: false, shiftKey: false, metaKey: false };

  it('is true for a shifted US character with no Shift said to be held', () => {
    expect(needsShift({ ...plain, key: ':', code: 'Semicolon' })).toBe(true);
    expect(needsShift({ ...plain, key: 'A', code: 'KeyA' })).toBe(true);
    // No key named, as from an on-screen keyboard.
    expect(needsShift({ ...plain, key: '?' })).toBe(true);
    expect(needsShift({ ...plain, key: '_', code: 'Unidentified' })).toBe(true);
  });

  it('is false with Shift held, for unshifted characters, and for other keys', () => {
    expect(needsShift({ ...plain, key: ':', code: 'Semicolon', shiftKey: true })).toBe(false);
    expect(needsShift({ ...plain, key: ';', code: 'Semicolon' })).toBe(false);
    expect(needsShift({ ...plain, key: 'Home', code: 'Home' })).toBe(false);
    expect(needsShift({ ...plain, key: 'é' })).toBe(false);
  });

  it('is false where the keyboard puts the character on another key', () => {
    // An AZERTY keyboard types ":" unshifted, on the US "." key.
    expect(needsShift({ ...plain, key: ':', code: 'Period' })).toBe(false);
  });

  it('is false for a capital letter typed with Caps Lock on', () => {
    const caps = { ...plain, key: 'A', code: 'KeyA', getModifierState: (k: string) => k === 'CapsLock' };
    expect(needsShift(caps)).toBe(false);
  });
});

describe('missingModifiers', () => {
  const plain = { key: 'a', code: 'KeyA', altKey: false, ctrlKey: false, shiftKey: false, metaKey: false };

  it('presses each modifier a key press says is held that no held key accounts for', () => {
    expect(missingModifiers([], { ...plain, ctrlKey: true })).toEqual(['ControlLeft']);
    expect(missingModifiers([], { ...plain, key: 'A', shiftKey: true, altKey: true })).toEqual([
      'AltLeft',
      'ShiftLeft',
    ]);
    expect(missingModifiers(['ControlRight'], { ...plain, ctrlKey: true })).toEqual([]);
    expect(missingModifiers([], plain)).toEqual([]);
  });

  it('presses Shift for a character that needs it', () => {
    expect(missingModifiers([], { ...plain, key: ':', code: 'Semicolon' })).toEqual(['ShiftLeft']);
    expect(missingModifiers(['ShiftRight'], { ...plain, key: ':', code: 'Semicolon' })).toEqual([]);
  });

  it('presses nothing for a modifier key itself, or for AltGr', () => {
    expect(missingModifiers([], { ...plain, key: 'Control', code: 'ControlLeft', ctrlKey: true })).toEqual([]);
    const altGr = { ...plain, key: '@', code: 'KeyQ', ctrlKey: true, altKey: true, getModifierState: (k: string) => k === 'AltGraph' };
    expect(missingModifiers([], altGr)).toEqual([]);
  });
});

describe('watchModifiers adds modifiers', () => {
  // The order key events reach the canvas, as noVNC would see them.
  function setup() {
    const el = document.createElement('div');
    const canvas = document.createElement('canvas');
    el.appendChild(canvas);
    document.body.appendChild(el);
    const seen: string[] = [];
    const record = (e: Event) => seen.push(`${e.type === 'keydown' ? '+' : '-'}${(e as KeyboardEvent).code}`);
    canvas.addEventListener('keydown', record);
    canvas.addEventListener('keyup', record);
    const pointer = vi.fn();
    const watch = watchModifiers(el, { onPointerButton: pointer });
    const key = (type: string, init: KeyboardEventInit) =>
      canvas.dispatchEvent(new KeyboardEvent(type, { bubbles: true, ...init }));
    const press = (init: KeyboardEventInit) => {
      key('keydown', init);
      key('keyup', init);
    };
    return { canvas, seen, watch, key, press, pointer };
  }

  afterEach(() => {
    document.body.innerHTML = '';
    vi.useRealTimers();
  });

  it('presses Control for Ctrl+A sent without a Control key press, and releases it after', () => {
    vi.useFakeTimers();
    const { seen, watch, press } = setup();
    // As Chrome DevTools input sends Ctrl+A: the flag, no Control keydown.
    press({ key: 'a', code: 'KeyA', ctrlKey: true });
    expect(seen).toEqual(['+ControlLeft', '+KeyA', '-KeyA']);
    vi.runAllTimers();
    expect(seen).toEqual(['+ControlLeft', '+KeyA', '-KeyA', '-ControlLeft']);
    watch.dispose();
  });

  it('presses Shift for shifted characters sent without a Shift key press', () => {
    vi.useFakeTimers();
    const { seen, watch, press } = setup();
    // "s:/" as Chrome DevTools input sends it.
    press({ key: 's', code: 'KeyS' });
    press({ key: ':', code: 'Semicolon', shiftKey: true });
    vi.runAllTimers();
    press({ key: '/', code: 'Slash' });
    // Shift released before the next key even if its timer has not run.
    press({ key: '?', code: 'Slash' });
    press({ key: '/', code: 'Slash' });
    vi.runAllTimers();
    expect(seen).toEqual([
      '+KeyS',
      '-KeyS',
      '+ShiftLeft',
      '+Semicolon',
      '-Semicolon',
      '-ShiftLeft',
      '+Slash',
      '-Slash',
      '+ShiftLeft',
      '+Slash',
      '-Slash',
      '-ShiftLeft',
      '+Slash',
      '-Slash',
    ]);
    watch.dispose();
  });

  it('adds nothing when the modifier key was pressed', () => {
    vi.useFakeTimers();
    const { seen, watch, key, press } = setup();
    key('keydown', { key: 'Shift', code: 'ShiftLeft', shiftKey: true });
    press({ key: ':', code: 'Semicolon', shiftKey: true });
    key('keyup', { key: 'Shift', code: 'ShiftLeft' });
    vi.runAllTimers();
    expect(seen).toEqual(['+ShiftLeft', '+Semicolon', '-Semicolon', '-ShiftLeft']);
    watch.dispose();
  });

  it('lets go of an added modifier when focus leaves', () => {
    const { canvas, seen, watch, key } = setup();
    key('keydown', { key: 'a', code: 'KeyA', ctrlKey: true });
    canvas.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    expect(seen).toEqual(['+ControlLeft', '+KeyA', '-KeyA', '-ControlLeft']);
    watch.dispose();
  });

  it('never leaves a modifier it pressed down when the key is never released', () => {
    vi.useFakeTimers();
    const { seen, watch, key } = setup();
    // Win+R as flags only, and its release lost.
    key('keydown', { key: 'r', code: 'KeyR', metaKey: true });
    vi.advanceTimersByTime(ADDED_MODIFIER_MAX_MS - 1);
    expect(seen).toEqual(['+MetaLeft', '+KeyR']);
    vi.advanceTimersByTime(1);
    expect(seen).toEqual(['+MetaLeft', '+KeyR', '-MetaLeft']);
    watch.dispose();
  });

  it('reports mouse button presses and releases', () => {
    const { canvas, watch, pointer } = setup();
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    canvas.dispatchEvent(new MouseEvent('mouseup', { bubbles: true }));
    expect(pointer).toHaveBeenCalledTimes(2);
    watch.dispose();
  });
});

describe('paceKeys', () => {
  afterEach(() => vi.useRealTimers());

  it('sends a key event at once, and spaces out a burst', () => {
    vi.useFakeTimers();
    const sent: [number, boolean][] = [];
    const pacer = paceKeys((k, _c, d) => sent.push([k, d]), { eventMs: 12 });
    pacer.send(0x61, 'KeyA', true);
    pacer.send(0x61, 'KeyA', false);
    pacer.send(0x62, 'KeyB', true);
    expect(sent).toEqual([[0x61, true]]);
    vi.advanceTimersByTime(11);
    expect(sent.length).toBe(1);
    vi.advanceTimersByTime(1);
    expect(sent.length).toBe(2);
    vi.advanceTimersByTime(12);
    expect(sent).toEqual([
      [0x61, true],
      [0x61, false],
      [0x62, true],
    ]);
    // Later than the spacing: at once.
    vi.advanceTimersByTime(50);
    pacer.send(0x62, 'KeyB', false);
    expect(sent.length).toBe(4);
  });

  it('sends what is waiting before a click, and holds the next key back after it', () => {
    vi.useFakeTimers();
    const sent: number[] = [];
    const pacer = paceKeys((k) => sent.push(k), { eventMs: 12 });
    pacer.send(1, null, true);
    pacer.send(2, null, true);
    pacer.send(3, null, true);
    expect(sent).toEqual([1]);
    pacer.pointerButton();
    expect(sent).toEqual([1, 2, 3]);
    pacer.send(4, null, true);
    vi.advanceTimersByTime(POINTER_SETTLE_MS - 1);
    expect(sent).toEqual([1, 2, 3]);
    vi.advanceTimersByTime(1);
    expect(sent).toEqual([1, 2, 3, 4]);
  });

  it('drops what is waiting when cleared', () => {
    vi.useFakeTimers();
    const sent: number[] = [];
    const pacer = paceKeys((k) => sent.push(k), { eventMs: 12 });
    pacer.send(1, null, true);
    pacer.send(2, null, true);
    pacer.clear();
    vi.advanceTimersByTime(100);
    expect(sent).toEqual([1]);
  });
});

describe('watchModifiers releases every key', () => {
  function setup() {
    const el = document.createElement('div');
    const canvas = document.createElement('canvas');
    el.appendChild(canvas);
    document.body.appendChild(el);
    const ups: string[] = [];
    canvas.addEventListener('keyup', (e) => ups.push(`${e.code || e.key}/${e.keyCode}`));
    const watch = watchModifiers(el);
    const down = (init: KeyboardEventInit, keyCode = 0) => {
      const ev = new KeyboardEvent('keydown', { bubbles: true, ...init });
      if (keyCode) Object.defineProperty(ev, 'keyCode', { value: keyCode });
      canvas.dispatchEvent(ev);
    };
    return { canvas, ups, watch, down };
  }

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('lets go of every key it saw go down when focus leaves the desktop', () => {
    const { canvas, ups, watch, down } = setup();
    down({ key: 'Meta', code: 'MetaLeft', metaKey: true }, 91);
    down({ key: 'w', code: 'KeyW', metaKey: true }, 87);
    canvas.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    expect(ups).toEqual(['MetaLeft/91', 'KeyW/87']);
    // Once only.
    canvas.dispatchEvent(new FocusEvent('focusout', { bubbles: true }));
    expect(ups.length).toBe(2);
    watch.dispose();
  });

  it('follows a Windows key press that names no code, by its keyCode', () => {
    const { canvas, ups, watch, down } = setup();
    down({ key: 'Meta', metaKey: true }, 91);
    // A click that says the Windows key is up.
    canvas.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(ups).toEqual(['Meta/91']);
    watch.dispose();
  });

  it('lets go of every key when the window loses focus or the page is hidden', () => {
    const { ups, watch, down } = setup();
    down({ key: 'Meta', code: 'MetaLeft', metaKey: true }, 91);
    window.dispatchEvent(new Event('blur'));
    expect(ups).toEqual(['MetaLeft/91']);
    down({ key: 'Alt', code: 'AltLeft', altKey: true }, 18);
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' });
    document.dispatchEvent(new Event('visibilitychange'));
    delete (document as unknown as Record<string, unknown>).visibilityState;
    expect(ups).toEqual(['MetaLeft/91', 'AltLeft/18']);
    watch.dispose();
  });
});
