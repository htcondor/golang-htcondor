'use client';

// Choosing a prefix in a public data source, for a batch's output.
//
// Pelican's ObjectPicker picks objects, and never says which prefix it
// is showing, so it cannot choose one. This lists through the same data
// API and shows the prefixes below the current one, and takes a segment
// to extend it: nothing need exist under a prefix before a job writes.
//
// Imported only when opened (see choosePrefix).

import { useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import type { ObjectList } from '@pelicanplatform/web-client';
import { providerNames } from './connectorNames';
import { childPath, newSegmentProblem } from './outputPrefix';
import type { Picker } from './picker';
import { NeedsConnectError, publicLister } from './publicList';

export interface PrefixChooserCallbacks {
  onPicked: (path: string) => void;
  onCancel: () => void;
  onError: (message: string) => void;
  onOpened: () => void;
  /** The account the source lists with has to be connected again. */
  onNeedsConnect: (connectUrl: string) => void;
}

/** Open the prefix chooser for p. Exactly one callback other than onOpened fires. */
export function openPrefixChooser(p: Picker, cb: PrefixChooserCallbacks): void {
  if (!p.list || !p.root) {
    cb.onError('the access point described this chooser without a listing or a root');
    return;
  }
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);

  let done = false;
  const finish = (then: () => void) => {
    if (done) return;
    done = true;
    document.removeEventListener('keydown', onKey);
    // Not from inside the click that ended it: React will not unmount a
    // root while it is still dispatching that root's event.
    setTimeout(() => {
      root.unmount();
      host.remove();
    }, 0);
    then();
  };
  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'Escape') finish(cb.onCancel);
  };
  document.addEventListener('keydown', onKey);

  const lister = publicLister(p);
  const list = async (path: string) => {
    try {
      return await lister(path);
    } catch (e) {
      if (e instanceof NeedsConnectError) finish(() => cb.onNeedsConnect(e.connectUrl));
      throw e;
    }
  };

  root.render(
    <PrefixDialog
      title={`Choose a prefix in ${providerNames[p.provider] ?? p.name}`}
      root={p.root.length > 1 ? p.root.replace(/\/+$/, '') : p.root}
      list={list}
      onOpened={cb.onOpened}
      onPicked={(path) => finish(() => cb.onPicked(path))}
      onCancel={() => finish(cb.onCancel)}
    />,
  );
}

/** The segments from root down to path, each with the path it opens. */
function crumbs(root: string, path: string): { label: string; path: string }[] {
  const out = [{ label: root, path: root }];
  let at = root;
  for (const name of path.slice(root.length).split('/').filter(Boolean)) {
    at = childPath(at, name);
    out.push({ label: name, path: at });
  }
  return out;
}

function PrefixDialog({
  title,
  root,
  list,
  onOpened,
  onPicked,
  onCancel,
}: {
  title: string;
  root: string;
  list: (path: string) => Promise<ObjectList[]>;
  onOpened: () => void;
  onPicked: (path: string) => void;
  onCancel: () => void;
}) {
  const [path, setPath] = useState(root);
  const [attempt, setAttempt] = useState(0);
  const [name, setName] = useState('');
  // The listing for one path and attempt; loading until it is the
  // current one's.
  const key = `${attempt}:${path}`;
  const [result, setResult] = useState<{ key: string; children: string[]; error: string | null } | null>(null);
  const loading = result?.key !== key;
  const children = loading ? [] : result.children;
  const error = loading ? null : result.error;
  // How long the current listing has taken, so a slow one reads as
  // under way rather than as a blank box.
  const [seconds, setSeconds] = useState<{ key: string; n: number }>({ key, n: 0 });
  const waited = loading && seconds.key === key ? seconds.n : 0;

  useEffect(() => {
    onOpened();
    // Once, when the dialog is first on screen.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    let live = true;
    const tick = setInterval(() => setSeconds((t) => ({ key, n: t.key === key ? t.n + 1 : 1 })), 1000);
    list(path).then(
      (entries) => {
        if (!live) return;
        setResult({
          key,
          error: null,
          children: entries
            .filter((e) => e.iscollection && e.href !== path)
            .map((e) => e.href.slice(e.href.lastIndexOf('/') + 1))
            .filter(Boolean)
            .sort((a, b) => a.localeCompare(b)),
        });
      },
      (e) => {
        if (!live) return;
        setResult({ key, children: [], error: e instanceof Error ? e.message : String(e) });
      },
    );
    return () => {
      live = false;
      clearInterval(tick);
    };
    // list is stable for the dialog's life; key covers path and attempt.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key]);

  const trimmed = name.trim();
  const nameIssue = trimmed === '' ? null : newSegmentProblem(trimmed);
  const chosen = trimmed === '' ? path : childPath(path, trimmed);

  const open = (next: string) => {
    setName('');
    setPath(next);
  };
  const retry = () => setAttempt((n) => n + 1);

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label={title}
      data-testid="prefix-chooser"
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onCancel();
      }}
    >
      <div className="w-full max-w-2xl space-y-3 rounded-md bg-white p-4 shadow-xl">
        <h2 className="text-base font-semibold text-gray-900">{title}</h2>

        <nav aria-label="Prefix" className="flex flex-wrap items-center gap-1 font-mono text-sm">
          {crumbs(root, path).map((c, i, all) => (
            <span key={c.path} className="flex items-center gap-1">
              {i > 0 && <span className="text-gray-400">/</span>}
              {i === all.length - 1 ? (
                <span className="text-gray-900">{c.label}</span>
              ) : (
                <button type="button" className="text-brand-700 hover:underline" onClick={() => open(c.path)}>
                  {c.label}
                </button>
              )}
            </span>
          ))}
        </nav>

        <div className="h-64 overflow-y-auto rounded border border-gray-200">
          {loading ? (
            <p className="p-3 text-sm text-gray-500" data-testid="prefix-loading">
              Listing {path}
              {waited > 0 ? ` (${waited} s)` : ''}&hellip;
            </p>
          ) : error !== null ? (
            <div className="space-y-2 p-3 text-sm text-red-700">
              <p>{error}</p>
              <button
                type="button"
                className="rounded border border-gray-300 px-2 py-1 text-gray-700 hover:bg-gray-50"
                onClick={retry}
              >
                Retry
              </button>
            </div>
          ) : (
            <ul className="divide-y divide-gray-100 text-sm">
              {path !== root && (
                <li>
                  <button
                    type="button"
                    className="w-full px-3 py-1.5 text-left font-mono hover:bg-gray-50"
                    onClick={() => open(path.slice(0, path.lastIndexOf('/')) || '/')}
                  >
                    ..
                  </button>
                </li>
              )}
              {children.map((f) => (
                <li key={f}>
                  <button
                    type="button"
                    className="w-full px-3 py-1.5 text-left font-mono hover:bg-gray-50"
                    onClick={() => open(childPath(path, f))}
                  >
                    {f}/
                  </button>
                </li>
              ))}
              {children.length === 0 && (
                <li className="px-3 py-1.5 text-gray-500">Nothing below this prefix.</li>
              )}
            </ul>
          )}
        </div>

        <label className="block text-sm">
          <span className="mr-2 text-gray-600">Extend the prefix (optional):</span>
          <input
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            spellCheck={false}
            className="rounded-md border border-gray-300 px-2 py-1 font-mono text-sm"
          />
        </label>
        {nameIssue && <p className="text-sm text-amber-700">{nameIssue}</p>}

        <div className="flex items-center justify-between gap-2">
          <p className="truncate font-mono text-sm text-gray-600" data-testid="prefix-chosen">
            {chosen}/
          </p>
          <div className="flex gap-2">
            <button type="button" className="px-3 py-1.5 text-sm text-gray-700 hover:underline" onClick={onCancel}>
              Cancel
            </button>
            <button
              type="button"
              disabled={loading || error !== null || nameIssue !== null}
              className="rounded-md bg-brand-600 px-3 py-1.5 text-sm font-medium text-white hover:bg-brand-700 disabled:opacity-50"
              onClick={() => onPicked(chosen)}
            >
              Use this prefix
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
