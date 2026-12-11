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
import type { PickedFile, Picker } from './picker';
import { NeedsConnectError, publicLister } from './publicList';

export { NeedsConnectError, publicLister } from './publicList';

export interface PublicChooserCallbacks {
  onPicked: (files: PickedFile[]) => void;
  onCancel: () => void;
  onError: (message: string) => void;
  onOpened: () => void;
  /** The account the source lists with has to be connected again. */
  onNeedsConnect: (connectUrl: string) => void;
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
