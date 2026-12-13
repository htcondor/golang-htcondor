'use client';

import { useState } from 'react';

// CopyLine is one command to paste into a terminal, with a Copy button.
export function CopyLine({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [copied, setCopied] = useState<'idle' | 'ok' | 'failed'>('idle');
  return (
    <div className="flex flex-wrap items-start gap-2">
      <pre className="min-w-0 flex-1 overflow-x-auto rounded-sm border border-gray-200 bg-gray-50 px-3 py-2 font-mono text-xs whitespace-pre-wrap break-all text-gray-900">
        {text}
      </pre>
      <button
        type="button"
        onClick={async () => {
          try {
            await navigator.clipboard.writeText(text);
            setCopied('ok');
            setTimeout(() => setCopied('idle'), 2000);
          } catch {
            setCopied('failed');
          }
        }}
        className="rounded-sm border border-gray-300 bg-white px-2 py-1 text-xs font-medium text-gray-700 hover:bg-gray-100"
      >
        {copied === 'ok' ? 'Copied' : copied === 'failed' ? 'Copy failed' : label}
      </button>
    </div>
  );
}
