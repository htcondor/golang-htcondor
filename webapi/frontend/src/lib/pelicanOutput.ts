// A job's output files written under a Pelican prefix (output_destination),
// found again through the access point's data API.

import { hasDotSegment, pathWithin } from './picker';

/** Where a job's output_destination puts its files in a federation. */
export interface OutputLocation {
  federation: string;
  /** The prefix's path in the federation, with no trailing slash. */
  path: string;
  /** The output_destination as the job has it. */
  url: string;
}

/** The OSDF's federation, which an osdf:/// or stash:/// URL names. */
const OSDF = 'osg-htc.org';

/**
 * The Pelican location a job's OutputDestination names, or null for
 * none, another scheme, or a path this page would not ask for.
 */
export function outputLocation(value: unknown): OutputLocation | null {
  if (typeof value !== 'string' || value.trim() === '') return null;
  const url = value.trim();
  const m = /^(pelican|osdf|stash):\/\/([^/?#]*)(\/[^?#]*)$/i.exec(url);
  if (!m) return null;
  const scheme = m[1].toLowerCase();
  let federation = m[2];
  if (scheme === 'pelican') {
    if (federation === '' || federation.includes('@')) return null;
  } else {
    if (federation !== '') return null;
    federation = OSDF;
  }
  let path: string;
  try {
    path = decodeURIComponent(m[3]);
  } catch {
    return null;
  }
  path = path.replace(/\/+$/, '');
  if (path === '' || path.includes('//') || hasDotSegment(path)) return null;
  return { federation, path, url };
}

/** One data source from GET /api/v1/data. */
export interface DataSource {
  name: string;
  federation: string;
  root: string;
  list: string;
  connector?: string;
  connected?: boolean;
  connect?: string;
}

/** The data sources the caller can read. */
export async function fetchDataSources(): Promise<DataSource[]> {
  const res = await fetch('/api/v1/data', {
    credentials: 'include',
    headers: { Accept: 'application/json' },
  });
  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new Error(body.message || body.error || `HTTP ${res.status}`);
  }
  const body = await res.json();
  return Array.isArray(body) ? body : [];
}

/**
 * The source a location can be read through: one in its federation
 * whose root the location is under. The deepest root wins, so a
 * per-user source is used over a wider public one.
 */
export function sourceFor(sources: DataSource[], loc: OutputLocation): DataSource | null {
  let best: DataSource | null = null;
  for (const s of sources) {
    if (s.federation.toLowerCase() !== loc.federation.toLowerCase()) continue;
    const root = s.root.length > 1 ? s.root.replace(/\/+$/, '') : s.root;
    if (!pathWithin(root, loc.path)) continue;
    if (!best || root.length > best.root.length) best = s;
  }
  return best;
}

function dataURL(source: string, verb: string, path: string): string {
  return `/api/v1/data/${encodeURIComponent(source)}/${verb}?path=${encodeURIComponent(path)}`;
}

/** Where one object downloads from. */
export function objectDownloadURL(source: string, path: string): string {
  return dataURL(source, 'object', path);
}

/** Where a collection downloads from, as a zip or a tar.gz. */
export function archiveDownloadURL(source: string, path: string, format: 'zip' | 'tar.gz' = 'zip'): string {
  const url = dataURL(source, 'archive', path);
  return format === 'zip' ? url : `${url}&format=${encodeURIComponent(format)}`;
}

/** A size in bytes, for a person. */
export function byteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 1024) return `${Math.max(0, bytes | 0)} B`;
  const units = ['KiB', 'MiB', 'GiB', 'TiB'];
  let v = bytes / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} ${units[i]}`;
}
