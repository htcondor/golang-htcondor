// Keyboard help for the desktop viewer: typing text into the desktop as
// key presses, and letting go of modifier keys the viewer still holds
// down after the browser has stopped holding them.
//
// Typing. A desktop server that turns key events into a virtual
// keyboard (QEMU's does) passes on only the keys pressed: it does not
// add Shift for a character that needs it, so "_" without a Shift
// press arrives as "-". Each character is therefore sent as the key a
// US keyboard has it on, inside a Shift press where that layout needs
// one. Both the key code and the character's keysym go out, so a
// server that reads either gets the same key.
//
// Stuck modifiers. noVNC sends a modifier's release only when the
// browser delivers the keyup to the desktop's canvas. When that keyup
// is lost (focus moved inside the page, the browser kept the event, or
// a tool sent an unmatched keydown) the desktop goes on seeing the key
// held: a held Alt turns a double-click into "Properties" and typing
// into menu shortcuts. Every later key press and mouse press says
// which modifiers are really down; any the viewer holds that the event
// says are up are released then, before noVNC handles the event.
//
// Missing modifiers. The reverse also happens: a key press says Shift
// or Control is held although no press of that key reached the canvas.
// Browser automation sends key events that way (Chrome DevTools input
// sets the event's modifier flags and sends no keydown for the
// modifier). noVNC sends only the key, so Ctrl+A arrives as "a", and
// on a server that does not add Shift itself ":" arrives as ";". The
// missing modifier is pressed before the key and released after it.
//
// Pacing. QEMU plays key events into the guest 10 ms apart and drops
// what overflows its queue, so a burst of key events (pasted by a tool,
// or keys pressed together) loses keys. Key events go out at least
// TYPE_EVENT_MS apart, and none sooner than POINTER_SETTLE_MS after a
// mouse button, so that the window a click focuses gets the keys
// typed right after it.

export type SendKey = (keysym: number, code: string | null, down: boolean) => void;

// One character's key press.
export type Stroke = {
  keysym: number;
  // The DOM key code on a US keyboard, or null for a character that
  // layout has no key for: then only the keysym goes.
  code: string | null;
  shift: boolean;
};

const XK_Shift_L = 0xffe1;
const XK_Tab = 0xff09;
const XK_Return = 0xff0d;

// Punctuation on a US keyboard: the key, unshifted then shifted.
const PUNCTUATION: [string, string, string][] = [
  ['Backquote', '`', '~'],
  ['Minus', '-', '_'],
  ['Equal', '=', '+'],
  ['BracketLeft', '[', '{'],
  ['BracketRight', ']', '}'],
  ['Backslash', '\\', '|'],
  ['Semicolon', ';', ':'],
  ['Quote', "'", '"'],
  ['Comma', ',', '<'],
  ['Period', '.', '>'],
  ['Slash', '/', '?'],
];
const SHIFTED_DIGITS = ')!@#$%^&*(';

const US_KEYS: Map<string, { code: string; shift: boolean }> = (() => {
  const m = new Map<string, { code: string; shift: boolean }>();
  for (let i = 0; i < 26; i++) {
    const lower = String.fromCharCode(0x61 + i);
    const code = `Key${lower.toUpperCase()}`;
    m.set(lower, { code, shift: false });
    m.set(lower.toUpperCase(), { code, shift: true });
  }
  for (let d = 0; d < 10; d++) {
    m.set(String(d), { code: `Digit${d}`, shift: false });
    m.set(SHIFTED_DIGITS[d], { code: `Digit${d}`, shift: true });
  }
  for (const [code, plain, shifted] of PUNCTUATION) {
    m.set(plain, { code, shift: false });
    m.set(shifted, { code, shift: true });
  }
  m.set(' ', { code: 'Space', shift: false });
  return m;
})();

// keysymFor is the X keysym for a character: Latin-1 characters are
// their own keysym, the rest of Unicode is offset by 0x01000000.
export function keysymFor(cp: number): number {
  if ((cp >= 0x20 && cp <= 0x7e) || (cp >= 0xa0 && cp <= 0xff)) return cp;
  return 0x01000000 | cp;
}

// strokesFor is the key presses that type text. A line break is Enter
// (\r\n counts once) and a tab is Tab; other control characters are
// dropped.
export function strokesFor(text: string): Stroke[] {
  const out: Stroke[] = [];
  const chars = Array.from(text);
  for (let i = 0; i < chars.length; i++) {
    const ch = chars[i];
    if (ch === '\r') {
      if (chars[i + 1] === '\n') continue;
      out.push({ keysym: XK_Return, code: 'Enter', shift: false });
      continue;
    }
    if (ch === '\n') {
      out.push({ keysym: XK_Return, code: 'Enter', shift: false });
      continue;
    }
    if (ch === '\t') {
      out.push({ keysym: XK_Tab, code: 'Tab', shift: false });
      continue;
    }
    const cp = ch.codePointAt(0) ?? 0;
    if (cp < 0x20 || cp === 0x7f) continue;
    const us = US_KEYS.get(ch);
    out.push({ keysym: keysymFor(cp), code: us?.code ?? null, shift: us?.shift ?? false });
  }
  return out;
}

// keyEventsFor is a stroke's key events, in order: Shift down, the key
// down and up, Shift up.
export function keyEventsFor(s: Stroke): [number, string | null, boolean][] {
  const key: [number, string | null, boolean][] = [
    [s.keysym, s.code, true],
    [s.keysym, s.code, false],
  ];
  if (!s.shift) return key;
  return [[XK_Shift_L, 'ShiftLeft', true], ...key, [XK_Shift_L, 'ShiftLeft', false]];
}

// The wait after each key event. QEMU plays key events into the guest
// 10 ms apart and drops what does not fit its queue, so the text goes
// no faster than that.
export const TYPE_EVENT_MS = 12;

function wait(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal?.aborted) return resolve();
    const t = setTimeout(done, ms);
    function done() {
      clearTimeout(t);
      signal?.removeEventListener('abort', done);
      resolve();
    }
    signal?.addEventListener('abort', done, { once: true });
  });
}

// typeText sends text as key presses, one character at a time, until
// done or signal aborts. A character's events go together, so stopping
// never leaves Shift held.
export async function typeText(
  send: SendKey,
  text: string,
  { signal, eventMs = TYPE_EVENT_MS }: { signal?: AbortSignal; eventMs?: number } = {},
): Promise<void> {
  for (const stroke of strokesFor(text)) {
    if (signal?.aborted) return;
    const events = keyEventsFor(stroke);
    for (const [keysym, code, down] of events) send(keysym, code, down);
    await wait(events.length * eventMs, signal);
  }
}

// The modifier keys, by DOM key code, and the event flag that says
// each is down.
const MODIFIERS: Record<string, { flag: 'altKey' | 'ctrlKey' | 'shiftKey' | 'metaKey'; key: string }> = {
  AltLeft: { flag: 'altKey', key: 'Alt' },
  AltRight: { flag: 'altKey', key: 'Alt' },
  ControlLeft: { flag: 'ctrlKey', key: 'Control' },
  ControlRight: { flag: 'ctrlKey', key: 'Control' },
  ShiftLeft: { flag: 'shiftKey', key: 'Shift' },
  ShiftRight: { flag: 'shiftKey', key: 'Shift' },
  MetaLeft: { flag: 'metaKey', key: 'Meta' },
  MetaRight: { flag: 'metaKey', key: 'Meta' },
};

export function isModifier(code: string): boolean {
  return code in MODIFIERS;
}

// The key to press for each modifier flag an event can carry.
const FLAG_KEYS: ['ctrlKey' | 'altKey' | 'shiftKey' | 'metaKey', string][] = [
  ['ctrlKey', 'ControlLeft'],
  ['altKey', 'AltLeft'],
  ['shiftKey', 'ShiftLeft'],
  ['metaKey', 'MetaLeft'],
];

type KeyState = Pick<KeyboardEvent, 'key' | 'code' | 'altKey' | 'ctrlKey' | 'shiftKey' | 'metaKey'> & {
  getModifierState?: (key: string) => boolean;
};

// needsShift is whether e types a character a US keyboard shifts, on
// that key or with no key named, with no Shift said to be held. A
// letter with Caps Lock on needs no Shift.
export function needsShift(e: KeyState): boolean {
  if (e.shiftKey || typeof e.key !== 'string') return false;
  const us = US_KEYS.get(e.key);
  if (!us?.shift) return false;
  if (e.code && e.code !== 'Unidentified' && e.code !== us.code) return false;
  if (/^[A-Z]$/.test(e.key) && e.getModifierState?.('CapsLock')) return false;
  return true;
}

// missingModifiers is the modifier keys to press before e, given the
// modifier keys already held: one for each flag e sets that no held key
// accounts for, and Shift for a character that needs it. AltGr is left
// alone: it sets Control and Alt without either key being pressed.
export function missingModifiers(held: Iterable<string>, e: KeyState): string[] {
  if (isModifier(e.code)) return [];
  const heldFlags = new Set([...held].filter((c) => c in MODIFIERS).map((c) => MODIFIERS[c].flag));
  const altGr = e.getModifierState?.('AltGraph') ?? false;
  const out: string[] = [];
  for (const [flag, code] of FLAG_KEYS) {
    if (altGr && (flag === 'ctrlKey' || flag === 'altKey')) continue;
    if (e[flag] && !heldFlags.has(flag)) out.push(code);
  }
  if (!heldFlags.has('shiftKey') && !out.includes('ShiftLeft') && needsShift(e)) out.push('ShiftLeft');
  return out;
}

type ModifierState = Pick<MouseEvent, 'altKey' | 'ctrlKey' | 'shiftKey' | 'metaKey'> & {
  getModifierState?: (key: string) => boolean;
};

// releasedModifiers is which of the held modifier keys e says are up.
// AltGr counts as both Alt and Control held, as Windows reports it
// that way and some browsers set neither flag for it.
export function releasedModifiers(held: Iterable<string>, e: ModifierState): string[] {
  const altGr = e.getModifierState?.('AltGraph') ?? false;
  const down = {
    altKey: e.altKey || altGr,
    ctrlKey: e.ctrlKey || altGr,
    shiftKey: e.shiftKey,
    metaKey: e.metaKey,
  };
  return [...held].filter((code) => code in MODIFIERS && !down[MODIFIERS[code].flag]);
}

export type ModifierWatch = {
  // Let go of every key the desktop has been sent as held.
  releaseAll(): void;
  dispose(): void;
};

type Flag = 'altKey' | 'ctrlKey' | 'shiftKey' | 'metaKey';

// The modifier a DOM key value names, for a key event with no code.
const KEY_FLAGS: Record<string, Flag> = {
  Alt: 'altKey',
  Control: 'ctrlKey',
  Shift: 'shiftKey',
  Meta: 'metaKey',
  OS: 'metaKey',
  Super: 'metaKey',
};

const hasCode = (code: string) => code !== '' && code !== 'Unidentified';

// The modifier flag a key press is for, or null.
function modifierFlag(e: Pick<KeyboardEvent, 'code' | 'key'>): Flag | null {
  if (e.code in MODIFIERS) return MODIFIERS[e.code].flag;
  if (!hasCode(e.code)) return KEY_FLAGS[e.key] ?? null;
  return null;
}

// What a key is filed under while it is down. noVNC files a key event
// with no code under one it makes from keyCode, so a release with the
// same keyCode reaches the same key.
function keyID(e: Pick<KeyboardEvent, 'code' | 'keyCode'>): string {
  return hasCode(e.code) ? e.code : `keyCode ${e.keyCode}`;
}

// A key down on the canvas: enough to send its release.
type Pressed = { code: string; key: string; keyCode: number; location: number; flag: Flag | null };

// The longest a modifier pressed here for one key stays down if that
// key's release never comes.
export const ADDED_MODIFIER_MAX_MS = 1000;

// watchModifiers keeps track of the keys pressed on the canvas inside
// el. It releases a modifier when a later key or mouse press says it is
// up, and every key it saw go down when focus leaves the canvas, the
// window loses focus, or the page is hidden. It also presses the
// modifiers a key press says are held but that were never pressed, and
// releases them after that key, and in any case within
// ADDED_MODIFIER_MAX_MS. Presses and releases are key events on the
// canvas, so noVNC sends them as it would real ones, and ignores a
// release for a key it does not hold. onPointerButton is called on each
// mouse button press and release.
export function watchModifiers(
  el: HTMLElement,
  { onPointerButton }: { onPointerButton?: () => void } = {},
): ModifierWatch {
  // Keys pressed on the canvas, by keyID.
  const pressed = new Map<string, Pressed>();
  // Modifiers pressed here, by code, each with the keyID of the key it
  // was pressed for.
  const added = new Map<string, string>();
  const timers = new Set<ReturnType<typeof setTimeout>>();
  // Set while this sends its own key events, which it does not watch.
  let sending = false;

  const later = (fn: () => void, ms: number) => {
    const t = setTimeout(() => {
      timers.delete(t);
      fn();
    }, ms);
    timers.add(t);
  };
  const dispatch = (type: 'keydown' | 'keyup', init: KeyboardEventInit, keyCode = 0) => {
    const canvas = el.querySelector('canvas');
    if (!canvas) return;
    const ev = new KeyboardEvent(type, { bubbles: true, cancelable: true, ...init });
    if (keyCode) {
      Object.defineProperty(ev, 'keyCode', { value: keyCode });
      Object.defineProperty(ev, 'which', { value: keyCode });
    }
    sending = true;
    try {
      canvas.dispatchEvent(ev);
    } catch {
      // A failure in a handler must not stop the other releases.
    } finally {
      sending = false;
    }
  };
  const releasePressed = (ids: string[]) => {
    for (const id of ids) {
      const p = pressed.get(id);
      if (!p) continue;
      pressed.delete(id);
      dispatch('keyup', { code: p.code, key: p.key, location: p.location }, p.keyCode);
    }
  };
  const releaseAdded = (codes: string[]) => {
    for (const code of codes) {
      if (!added.delete(code)) continue;
      dispatch('keyup', { code, key: MODIFIERS[code].key });
    }
  };
  const releaseAll = () => {
    releasePressed([...pressed.keys()]);
    releaseAdded([...added.keys()]);
  };
  // Releases the modifiers e says are up, other than the key e is for.
  const releaseUp = (e: ModifierState, except?: string) => {
    const altGr = e.getModifierState?.('AltGraph') ?? false;
    const down = { altKey: e.altKey || altGr, ctrlKey: e.ctrlKey || altGr, shiftKey: e.shiftKey, metaKey: e.metaKey };
    releasePressed([...pressed].filter(([id, p]) => id !== except && p.flag && !down[p.flag]).map(([id]) => id));
    releaseAdded([...added.keys()].filter((code) => !down[MODIFIERS[code].flag]));
  };
  // The modifiers held, as codes.
  const heldCodes = () => [
    ...[...pressed.values()]
      .filter((p) => p.flag)
      .map((p) => (p.code in MODIFIERS ? p.code : FLAG_KEYS.find(([f]) => f === p.flag)![1])),
    ...added.keys(),
  ];

  const onKeyDown = (e: KeyboardEvent) => {
    if (sending) return;
    const id = keyID(e);
    releaseUp(e, id);
    const flag = modifierFlag(e);
    pressed.set(id, { code: e.code, key: e.key, keyCode: e.keyCode, location: e.location, flag });
    if (flag) {
      added.delete(e.code);
      return;
    }
    for (const code of missingModifiers(heldCodes(), e)) {
      added.set(code, id);
      dispatch('keydown', {
        code,
        key: MODIFIERS[code].key,
        altKey: e.altKey,
        ctrlKey: e.ctrlKey,
        shiftKey: e.shiftKey || code === 'ShiftLeft',
        metaKey: e.metaKey,
      });
      later(() => releaseAdded(added.get(code) === id ? [code] : []), ADDED_MODIFIER_MAX_MS);
    }
  };
  const onKeyUp = (e: KeyboardEvent) => {
    if (sending) return;
    const id = keyID(e);
    pressed.delete(id);
    const mine = [...added].filter(([, forKey]) => forKey === id).map(([code]) => code);
    if (mine.length === 0) return;
    // After noVNC has sent this key's release.
    later(() => releaseAdded(mine.filter((code) => added.get(code) === id)), 0);
  };
  const onMouseDown = (e: MouseEvent) => {
    releaseUp(e);
    onPointerButton?.();
  };
  const onMouseUp = () => onPointerButton?.();
  const onFocusOut = () => releaseAll();
  const onVisibility = () => {
    if (document.visibilityState === 'hidden') releaseAll();
  };

  // Capturing, so a release goes out before noVNC handles the event
  // that showed the key was up.
  el.addEventListener('keydown', onKeyDown, true);
  el.addEventListener('keyup', onKeyUp, true);
  el.addEventListener('mousedown', onMouseDown, true);
  el.addEventListener('mouseup', onMouseUp, true);
  el.addEventListener('focusout', onFocusOut, true);
  window.addEventListener('blur', releaseAll);
  window.addEventListener('pagehide', releaseAll);
  document.addEventListener('visibilitychange', onVisibility);

  return {
    releaseAll,
    dispose() {
      el.removeEventListener('keydown', onKeyDown, true);
      el.removeEventListener('keyup', onKeyUp, true);
      el.removeEventListener('mousedown', onMouseDown, true);
      el.removeEventListener('mouseup', onMouseUp, true);
      el.removeEventListener('focusout', onFocusOut, true);
      window.removeEventListener('blur', releaseAll);
      window.removeEventListener('pagehide', releaseAll);
      document.removeEventListener('visibilitychange', onVisibility);
      for (const t of timers) clearTimeout(t);
      timers.clear();
    },
  };
}

// How long after a mouse button key events wait: a guest reads a USB
// tablet's clicks later than key presses, and keys sent at once land in
// the window that had focus before the click.
export const POINTER_SETTLE_MS = 100;

export type KeyPacer = {
  send: SendKey;
  // A mouse button was pressed or released: send what is waiting, then
  // hold the next key event back a little.
  pointerButton(): void;
  // Drop what is waiting.
  clear(): void;
};

// paceKeys passes key events on to send in order, at least eventMs
// apart. A key event that comes later than that goes out at once.
export function paceKeys(
  send: SendKey,
  { eventMs = TYPE_EVENT_MS, settleMs = POINTER_SETTLE_MS }: { eventMs?: number; settleMs?: number } = {},
): KeyPacer {
  const queue: [number, string | null, boolean][] = [];
  let nextAt = 0;
  let timer: ReturnType<typeof setTimeout> | null = null;

  const sendOne = () => {
    const [keysym, code, down] = queue.shift()!;
    send(keysym, code, down);
    nextAt = Date.now() + eventMs;
  };
  const pump = () => {
    timer = null;
    while (queue.length > 0) {
      const wait = nextAt - Date.now();
      if (wait > 0) {
        timer = setTimeout(pump, wait);
        return;
      }
      sendOne();
    }
  };
  const stop = () => {
    if (timer !== null) clearTimeout(timer);
    timer = null;
  };

  return {
    send(keysym, code, down) {
      queue.push([keysym, code, down]);
      if (timer === null) pump();
    },
    pointerButton() {
      // A click must not overtake keys typed before it.
      stop();
      while (queue.length > 0) sendOne();
      nextAt = Math.max(nextAt, Date.now() + settleMs);
    },
    clear() {
      stop();
      queue.length = 0;
    },
  };
}
