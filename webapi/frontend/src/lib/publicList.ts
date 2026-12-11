// Listing a public data source through the access point's data API.
//
// Apart from the chooser that draws it, so a page that lists without
// Pelican's ObjectPicker does not load MUI to do so.

import type { ObjectList } from '@pelicanplatform/web-client';
import { hasDotSegment, pathWithin, type Picker } from './picker';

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
