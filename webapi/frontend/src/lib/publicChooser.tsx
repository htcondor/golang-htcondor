'use client';

// A public chooser: Pelican's ObjectPicker in a dialog of our own,
// listing through the access point.
//
// Imported only when one is opened (see chooseFiles), because it brings
// MUI with it and most pages never open a chooser.

import { useEffect } from 'react';
import { createRoot } from 'react-dom/client';
import { ObjectPicker } from '@pelicanplatform/components';
import type { ObjectList } from '@pelicanplatform/web-client';
import { providerNames } from './connectorNames';
import { hasDotSegment, pathWithin, type PickedFile, type Picker } from './picker';

export interface PublicChooserCallbacks {
  onPicked: (files: PickedFile[]) => void;
  onCancel: () => void;
  onError: (message: string) => void;
  onOpened: () => void;
  /** The account the source lists with has to be connected again. */
  onNeedsConnect: (connectUrl: string) => void;
}

/**
 * A listing refused because the account the source lists with has to be
 * connected again. The chooser closes on it rather than showing an
 * error, so that the page can offer the reconnect.
 */
export class NeedsConnectError extends Error {
  constructor(
    message: string,
    readonly connectUrl: string,
  ) {
    super(message);
    this.name = 'NeedsConnectError';
  }
}

/** One entry of GET /api/v1/data/{source}/list. */
interface DataEntry {
  name: string;
  path: string;
  url: string;
  collection: boolean;
  size: number;
  modified?: string;
}

/** An entry as ObjectPicker draws it. */
function objectOf(e: DataEntry): ObjectList {
  return {
    href: e.path,
    getcontentlength: e.size ?? 0,
    getlastmodified: e.modified ?? '',
    resourcetype: e.collection ? 'collection' : '',
    iscollection: Boolean(e.collection),
    executable: '',
    status: '',
  };
}

/**
 * Lists one collection through the access point's data API. A path
 * with a '.' or '..' folder is not asked for, and an entry the server
 * returns outside the collection, or with such a folder, is not shown.
 */
export function publicLister(p: Picker): (path: string) => Promise<ObjectList[]> {
  return async (path: string) => {
    if (hasDotSegment(path)) {
      throw new Error(`${path} has a '.' or '..' folder in it`);
    }
    const dir = path.length > 1 ? path.replace(/\/+$/, '') : path;
    const res = await fetch(`${p.list}?path=${encodeURIComponent(path)}`, {
      credentials: 'include',
      headers: { Accept: 'application/json' },
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      const message = body.message || body.error || `HTTP ${res.status}`;
      if (res.status === 403 && body.needs_consent === true && typeof body.connect_url === 'string') {
        throw new NeedsConnectError(message, body.connect_url);
      }
      throw new Error(message);
    }
    const body = await res.json();
    const entries: DataEntry[] = Array.isArray(body?.entries) ? body.entries : [];
    return entries
      .filter(
        (e) =>
          typeof e?.path === 'string' &&
          !hasDotSegment(e.path) &&
          (!dir.startsWith('/') || pathWithin(dir, e.path)),
      )
      .map(objectOf);
  };
}

function basename(path: string): string {
  return path.slice(path.lastIndexOf('/') + 1);
}

/** Open the chooser for p. Exactly one callback other than onOpened fires. */
export function openPublicChooser(p: Picker, cb: PublicChooserCallbacks): void {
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
    <ChooserDialog
      title={`Choose from ${providerNames[p.provider] ?? p.name}`}
      root={p.root}
      list={list}
      onOpened={cb.onOpened}
      onPicked={(paths) =>
        finish(() => cb.onPicked(paths.map((path) => ({ id: path, name: basename(path) }))))
      }
      onCancel={() => finish(cb.onCancel)}
    />,
  );
}

function ChooserDialog({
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
  onPicked: (paths: string[]) => void;
  onCancel: () => void;
}) {
  useEffect(() => {
    onOpened();
    // Once, when the dialog is first on screen.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label={title}
      data-testid="public-chooser"
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onCancel();
      }}
    >
      <div className="w-full max-w-3xl rounded-md bg-white p-4 shadow-xl">
        <h2 className="mb-3 text-base font-semibold text-gray-900">{title}</h2>
        <ObjectPicker
          listObjects={list}
          initialPath={root}
          rootPath={root}
          multiple
          onPicked={onPicked}
          onCancel={onCancel}
          confirmLabel="Add"
        />
      </div>
    </div>
  );
}
