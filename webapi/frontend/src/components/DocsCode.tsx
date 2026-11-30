'use client';

import { Children, useSyncExternalStore } from 'react';

// The <code> in a documentation page, with the placeholder access point
// replaced by the one serving the page.
//
// The documentation is written against `https://ap.example.edu` because
// the Markdown has to read correctly in four places and only one of them
// knows an access point's name: on disk, on GitHub, in
// /usr/share/doc/htcondor-api after an rpm install, and here. In the
// console there IS one -- the server that just served this page -- so a
// reader can copy a command and have it work instead of editing a
// hostname into it first.
//
// window.location.origin is the right source for it, and not a
// configured public base URL: it is by construction the address that
// reached this server, so a site behind more than one name gives each
// reader the one that works for them. It also keeps the documentation
// pages fetch-free, which is the property their Content-Security-Policy
// is built around.
//
// ONLY THE URL FORM IS REPLACED. A bare `ap.example.edu` in these pages
// is the SSH and SFTP gateway's host, which a site may run somewhere
// else entirely -- substituting the console's hostname there would print
// a confident wrong answer, which is worse than an obvious placeholder.
// Pages that need the host on its own derive it from $AP in the shell
// instead (`"${AP#https://}"`).
const PLACEHOLDER = 'https://ap.example.edu';

/** The origin never changes while the page is open, so nothing to watch. */
const subscribe = () => () => {};

/**
 * The origin in the browser, or null when it is not one worth printing.
 *
 * "null" is what a sandboxed or file:// document reports, as a string.
 * Substituting that would be worse than leaving the example in place.
 */
const originHere = (): string | null => {
  const here = window.location.origin;
  return /^https?:\/\/./.test(here) ? here : null;
};

/** Server rendering and hydration both see null: see useServingOrigin. */
const noOrigin = (): string | null => null;

/**
 * The origin this page was served from, once the browser has one.
 *
 * Null while rendering on the server and on the first client render,
 * which is what keeps hydration from mismatching: the prerendered HTML
 * carries the Markdown's own text, the first client render reproduces
 * it, and React re-renders with the real origin afterwards. A page read
 * with JavaScript off keeps the placeholder and is still correct.
 */
function useServingOrigin(): string | null {
  return useSyncExternalStore(subscribe, originHere, noOrigin);
}

export interface DocsCodeProps {
  className?: string;
  children?: React.ReactNode;
}

/** What one piece of a code block's text becomes. */
export function substituteAccessPoint(text: string, origin: string): string {
  return text.split(PLACEHOLDER).join(origin);
}

export function DocsCode({ className, children }: DocsCodeProps) {
  const origin = useServingOrigin();
  // Children.map rather than a bare array map: a code block's children
  // are a string, but inline code can hold elements, and those need the
  // keys Children.map gives them.
  return (
    <code className={className}>
      {Children.map(children, (node) =>
        origin !== null && typeof node === 'string'
          ? substituteAccessPoint(node, origin)
          : node,
      )}
    </code>
  );
}
