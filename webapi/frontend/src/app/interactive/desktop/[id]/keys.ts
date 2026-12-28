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
  // Let go of every modifier the desktop has been sent as held.
  releaseAll(): void;
  dispose(): void;
};

// watchModifiers keeps track of the modifier keys pressed on the
// canvas inside el and releases them when a later event, a move of
// focus away from the canvas, or the page being hidden says they are
// no longer held. The release is a keyup on the canvas, so noVNC sends
// it as it would the real one, and ignores it for a key it does not
// hold.
export function watchModifiers(el: HTMLElement): ModifierWatch {
  const held = new Set<string>();

  const release = (codes: string[]) => {
    const canvas = el.querySelector('canvas');
    for (const code of codes) {
      held.delete(code);
      canvas?.dispatchEvent(
        new KeyboardEvent('keyup', { code, key: MODIFIERS[code].key, bubbles: true, cancelable: true }),
      );
    }
  };
  const releaseAll = () => release([...held]);

  const onKeyDown = (e: KeyboardEvent) => {
    release(releasedModifiers(held, e).filter((c) => c !== e.code));
    if (isModifier(e.code)) held.add(e.code);
  };
  const onKeyUp = (e: KeyboardEvent) => {
    held.delete(e.code);
  };
  const onMouseDown = (e: MouseEvent) => release(releasedModifiers(held, e));
  const onFocusOut = () => releaseAll();
  const onVisibility = () => {
    if (document.visibilityState === 'hidden') releaseAll();
  };

  // Capturing, so a release goes out before noVNC handles the event
  // that showed the key was up.
  el.addEventListener('keydown', onKeyDown, true);
  el.addEventListener('keyup', onKeyUp, true);
  el.addEventListener('mousedown', onMouseDown, true);
  el.addEventListener('focusout', onFocusOut, true);
  document.addEventListener('visibilitychange', onVisibility);

  return {
    releaseAll,
    dispose() {
      el.removeEventListener('keydown', onKeyDown, true);
      el.removeEventListener('keyup', onKeyUp, true);
      el.removeEventListener('mousedown', onMouseDown, true);
      el.removeEventListener('focusout', onFocusOut, true);
      document.removeEventListener('visibilitychange', onVisibility);
    },
  };
}
