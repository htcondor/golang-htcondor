import { afterEach, describe, expect, it, vi } from 'vitest';

// The chooser itself is mocked here: this file is about what the page
// does around it. The real one runs in the e2e suite, in a browser.
const { openPublicChooser } = vi.hoisted(() => ({ openPublicChooser: vi.fn() }));
vi.mock('./publicChooser', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./publicChooser')>()),
  openPublicChooser,
}));

import {
  chooseFiles,
  fileReference,
  hasDotSegment,
  isPublicPicker,
  objectPathProblem,
  partitionPicked,
  type Picker,
} from './picker';
import { NeedsConnectError, publicLister } from './publicChooser';

const osdf: Picker = {
  name: 'osdf',
  provider: 'pelican',
  connector: '',
  service: '',
  method: '',
  script: '',
  source: 'osdf',
  list: '/api/v1/data/osdf/list',
  root: '/ospool/uc-shared/public',
  reference_prefix: 'pelican://osg-htc.org',
};

const drive: Picker = {
  name: 'drive',
  provider: 'gdrive',
  connector: 'builtin:gdrive',
  service: 'webapi-builtin-gdrive',
  method: 'gdrive2',
  script: '/picker/gdrive.js',
};

afterEach(() => {
  openPublicChooser.mockReset();
  vi.unstubAllGlobals();
});

describe('a public chooser', () => {
  it('is told apart by its listing endpoint', () => {
    expect(isPublicPicker(osdf)).toBe(true);
    expect(isPublicPicker(drive)).toBe(false);
  });

  it('names a chosen object by its URL', () => {
    expect(
      fileReference(osdf, { id: '/ospool/uc-shared/public/runs/a.csv', name: 'a.csv' }),
    ).toBe('pelican://osg-htc.org/ospool/uc-shared/public/runs/a.csv');
  });

  it('opens without asking for a connector token', async () => {
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    openPublicChooser.mockImplementation((_p, cb) => {
      cb.onOpened();
      cb.onPicked([{ id: '/ospool/uc-shared/public/a.csv', name: 'a.csv' }]);
    });
    const opened = vi.fn();

    await expect(chooseFiles(osdf, { onOpened: opened })).resolves.toEqual({
      kind: 'picked',
      files: [{ id: '/ospool/uc-shared/public/a.csv', name: 'a.csv' }],
    });
    expect(openPublicChooser).toHaveBeenCalledWith(osdf, expect.anything());
    expect(opened).toHaveBeenCalledTimes(1);
    expect(fetch).not.toHaveBeenCalled();
  });

  it('reports cancelling as an outcome and an error as an error', async () => {
    openPublicChooser.mockImplementationOnce((_p, cb) => cb.onCancel());
    await expect(chooseFiles(osdf)).resolves.toEqual({ kind: 'cancelled' });

    openPublicChooser.mockImplementationOnce((_p, cb) => cb.onError('no root'));
    await expect(chooseFiles(osdf)).rejects.toThrow('no root');
  });
});

describe('a chooser over a connected account', () => {
  const staging: Picker = { ...osdf, name: 'staging', source: 'staging', connector: 'site:chtc', list: '/api/v1/data/staging/list' };
  const sources = (connected: boolean) =>
    vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => [
        { name: 'osdf', federation: 'osg-htc.org', root: '/pub', list: '/api/v1/data/osdf/list' },
        {
          name: 'staging',
          federation: 'osg-htc.org',
          root: '/chtc/staging/a/alice',
          list: '/api/v1/data/staging/list',
          connector: 'site:chtc',
          connected,
          ...(connected ? {} : { connect: 'https://ap.example/api/v1/connect/site/chtc' }),
        },
      ],
    });

  it('offers to connect instead of opening, and asks for no token', async () => {
    const fetch = sources(false);
    vi.stubGlobal('fetch', fetch);

    await expect(chooseFiles(staging)).resolves.toEqual({
      kind: 'needs-connect',
      connectUrl: 'https://ap.example/api/v1/connect/site/chtc',
      needsConsent: false,
    });
    expect(openPublicChooser).not.toHaveBeenCalled();
    expect(fetch.mock.calls.map((c) => c[0])).toEqual(['/api/v1/data']);
  });

  it('opens once the account is connected', async () => {
    vi.stubGlobal('fetch', sources(true));
    openPublicChooser.mockImplementationOnce((_p, cb) => cb.onCancel());

    await expect(chooseFiles(staging)).resolves.toEqual({ kind: 'cancelled' });
    expect(openPublicChooser).toHaveBeenCalledWith(staging, expect.anything());
  });

  it('offers to reconnect when the chooser finds the grant dead', async () => {
    vi.stubGlobal('fetch', sources(true));
    openPublicChooser.mockImplementationOnce((_p, cb) => cb.onNeedsConnect('/api/v1/connect/site:chtc'));

    await expect(chooseFiles(staging)).resolves.toEqual({
      kind: 'needs-connect',
      connectUrl: '/api/v1/connect/site:chtc',
      needsConsent: true,
    });
  });

  it('reports a source the access point no longer offers', async () => {
    vi.stubGlobal('fetch', sources(true));
    await expect(chooseFiles({ ...staging, source: 'gone' })).rejects.toThrow(
      'does not offer the data source gone',
    );
  });
});

describe('objectPathProblem', () => {
  it('passes ordinary paths', () => {
    expect(objectPathProblem('/ospool/uc-shared/public/runs/a-1_b.csv')).toBeNull();
  });

  it('names the file when the file is the problem', () => {
    expect(objectPathProblem('/pub/my data.csv')).toMatch(/^has a space/);
  });

  it('names the folder when a folder is the problem', () => {
    expect(objectPathProblem('/pub/my data/a.csv')).toMatch(
      /^is in the folder my data, which has a space/,
    );
  });

  it('refuses what would change what a URL names', () => {
    expect(objectPathProblem('/pub/a#1.csv')).toMatch(/hash sign/);
    expect(objectPathProblem('/pub/a?.csv')).toMatch(/question mark/);
    expect(objectPathProblem('/pub/100%/a.csv')).toMatch(/percent sign/);
  });

  it('refuses an empty path', () => {
    expect(objectPathProblem('/')).toBe('has no name');
  });
});

describe('partitionPicked', () => {
  const picked = [
    { id: '/pub/ok/a.csv', name: 'a.csv' },
    { id: '/pub/bad dir/b.csv', name: 'b.csv' },
  ];

  it('checks the whole path for a public chooser', () => {
    const { usable, rejected } = partitionPicked(picked, osdf);
    expect(usable.map((f) => f.id)).toEqual(['/pub/ok/a.csv']);
    expect(rejected.map((r) => r.file.id)).toEqual(['/pub/bad dir/b.csv']);
  });

  it('checks only the name for any other chooser', () => {
    expect(partitionPicked(picked, drive).rejected).toEqual([]);
    expect(partitionPicked(picked).rejected).toEqual([]);
  });
});

describe('publicLister', () => {
  it('lists through the data API with the path escaped', async () => {
    const fetch = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({
        source: 'osdf',
        path: '/pub/a b&c',
        entries: [
          { name: 'x.csv', path: '/pub/a b&c/x.csv', url: 'pelican://osg-htc.org/pub/a%20b&c/x.csv', collection: false, size: 12, modified: '2026-12-01T00:00:00Z' },
          { name: 'runs', path: '/pub/a b&c/runs', url: 'pelican://osg-htc.org/pub/a%20b&c/runs', collection: true, size: 0 },
        ],
      }),
    });
    vi.stubGlobal('fetch', fetch);

    const list = await publicLister(osdf)('/pub/a b&c');

    expect(list).toEqual([
      { href: '/pub/a b&c/x.csv', getcontentlength: 12, getlastmodified: '2026-12-01T00:00:00Z', resourcetype: '', iscollection: false, executable: '', status: '' },
      { href: '/pub/a b&c/runs', getcontentlength: 0, getlastmodified: '', resourcetype: 'collection', iscollection: true, executable: '', status: '' },
    ]);
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/data/osdf/list?path=%2Fpub%2Fa%20b%26c');
    expect(fetch.mock.calls[0][1]).toMatchObject({ credentials: 'include' });
  });

  it('does not ask for a path with a dot segment', async () => {
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    for (const path of ['/pub/../etc', '/pub/%2e%2e', '/pub/%252e%252e/x', '/pub/..;x', '/pub/a\\..']) {
      await expect(publicLister(osdf)(path)).rejects.toThrow("has a '.' or '..' folder");
    }
    expect(fetch).not.toHaveBeenCalled();
  });

  it('does not show an entry outside the collection or with a dot segment', async () => {
    const entry = (path: string) => ({ name: path.slice(path.lastIndexOf('/') + 1), path, url: '', collection: false, size: 1 });
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue({
        ok: true,
        status: 200,
        json: async () => ({
          entries: [
            entry('/pub/data/ok.csv'),
            entry('/pub/data/%252e%252e'),
            entry('/pub/data/../etc'),
            entry('/pub/database'),
            entry('/elsewhere/x'),
            { name: 'no path' },
          ],
        }),
      }),
    );
    const list = await publicLister(osdf)('/pub/data/');
    expect(list.map((o) => o.href)).toEqual(['/pub/data/ok.csv']);
  });

  it('tells a dead grant apart from other refusals', async () => {
    const refusal = (body: object) =>
      vi.fn().mockResolvedValue({ ok: false, status: 403, json: async () => ({ error: 'Forbidden', code: 403, ...body }) });

    vi.stubGlobal(
      'fetch',
      refusal({ message: 'your site:chtc account has to be connected again', connect_url: '/api/v1/connect/site:chtc', needs_consent: true }),
    );
    const err = await publicLister(osdf)('/pub/x').catch((e) => e);
    expect(err).toBeInstanceOf(NeedsConnectError);
    expect(err.connectUrl).toBe('/api/v1/connect/site:chtc');
    expect(err.message).toBe('your site:chtc account has to be connected again');

    vi.stubGlobal('fetch', refusal({ message: '/pub/x is not public' }));
    const other = await publicLister(osdf)('/pub/x').catch((e) => e);
    expect(other).not.toBeInstanceOf(NeedsConnectError);
    expect(other.message).toBe('/pub/x is not public');
  });

  it("passes on the server's reason for a failure", async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue({
        ok: false,
        status: 403,
        json: async () => ({ error: 'Forbidden', message: '/pub/x is not public', code: 403 }),
      }),
    );
    await expect(publicLister(osdf)('/pub/x')).rejects.toThrow('/pub/x is not public');
  });
});

describe('hasDotSegment', () => {
  it('passes names that only look like dots', () => {
    for (const p of ['/', '/pub', '/pub/a.b', '/pub/...', '/pub/100%', '/pub/a%b', '/pub/a;b', '/pub/.hidden']) {
      expect(hasDotSegment(p), p).toBe(false);
    }
  });

  it('finds a dot segment however it is written', () => {
    for (const p of [
      '/pub/..', '/pub/.', '/pub/%2e%2e', '/pub/%2E%2e/a', '/pub/.%2e', '/pub/%252e%252e',
      '/pub/%25252e%25252e', '/pub/a%2f..%2fb', '/pub/a%5c..', '/pub/a\\..', '/pub/..;x',
      '/pub/%2e%2e;x', '/pub/\uff0e\uff0e', '/pub/\u2024\u2024', '/pub/%25%32%65%25%32%65',
      '/pub/%2525252525252e',
    ]) {
      expect(hasDotSegment(p), p).toBe(true);
    }
  });
});
