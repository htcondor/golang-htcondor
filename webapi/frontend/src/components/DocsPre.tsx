'use client';

import { useRef, useState } from 'react';

import { InCodeBlock } from './DocsCode';

// A code block in a documentation page, with a Copy button.
//
// What is copied is the block's text as the page shows it, so the
// access point DocsCode substituted is the one that lands on the
// clipboard rather than the Markdown's placeholder.

/**
 * What a block's Copy button puts on the clipboard.
 *
 * A block that shows a terminal session -- `$ sftp ...` followed by what
 * it printed -- copies only the commands, without the prompt, because
 * pasting the output back into a shell runs it. A command continued
 * with a trailing backslash keeps its continuation lines. Any other
 * block is copied whole, with the newline that ends its last line
 * dropped, so pasting it leaves the last command at the prompt rather
 * than running it unseen.
 */
export function copyText(shown: string): string {
  const lines = shown.replace(/\n$/, '').split('\n');
  if (!lines.some((line) => line.startsWith('$ '))) return lines.join('\n');
  const commands: string[] = [];
  let continuing = false;
  for (const line of lines) {
    if (line.startsWith('$ ')) {
      commands.push(line.slice(2));
    } else if (continuing) {
      commands.push(line);
    } else {
      continue;
    }
    continuing = line.endsWith('\\');
  }
  return commands.join('\n');
}

type CopyState = 'idle' | 'copied' | 'selected';

export interface DocsPreProps {
  children?: React.ReactNode;
}

export function DocsPre({ children }: DocsPreProps) {
  const pre = useRef<HTMLPreElement>(null);
  const [state, setState] = useState<CopyState>('idle');

  const copy = async () => {
    const el = pre.current;
    if (!el) return;
    try {
      await navigator.clipboard.writeText(copyText(el.textContent ?? ''));
      setState('copied');
    } catch {
      // No clipboard: an insecure origin, or a browser that refused.
      // Selecting the block leaves the reader one keystroke from a copy.
      window.getSelection()?.selectAllChildren(el);
      setState('selected');
    }
    setTimeout(() => setState('idle'), 2500);
  };

  return (
    <div className="docs-pre">
      <pre ref={pre}>
        <InCodeBlock.Provider value>{children}</InCodeBlock.Provider>
      </pre>
      <button type="button" className="docs-copy" onClick={copy}>
        {state === 'copied' ? 'Copied' : state === 'selected' ? 'Selected: copy it now' : 'Copy'}
      </button>
    </div>
  );
}
