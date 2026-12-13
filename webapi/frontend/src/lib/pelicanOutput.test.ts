import { describe, expect, it } from 'vitest';

import {
  archiveDownloadURL,
  byteSize,
  objectDownloadURL,
  outputLocation,
  sourceFor,
  type DataSource,
} from './pelicanOutput';

describe('outputLocation', () => {
  it('reads a pelican:// output_destination', () => {
    const url = 'pelican://osg-htc.org/chtc/staging/alice/runs/out1/12.0/';
    expect(outputLocation(url)).toEqual({ federation: 'osg-htc.org', path: '/chtc/staging/alice/runs/out1/12.0', url });
  });

  it('reads osdf:/// and stash:/// as the OSDF', () => {
    expect(outputLocation('osdf:///ospool/ap40/data/alice/out')?.federation).toBe('osg-htc.org');
    expect(outputLocation('STASH:///ospool/ap40/data/alice/out')?.path).toBe('/ospool/ap40/data/alice/out');
  });

  it('decodes an escaped path', () => {
    expect(outputLocation('pelican://osg-htc.org/a/my%20runs/1.0')?.path).toBe('/a/my runs/1.0');
  });

  it.each([
    undefined,
    '',
    42,
    'https://example.org/x',
    's3://bucket/x',
    'pelican:///no/federation',
    'osdf://host/x',
    'pelican://user@osg-htc.org/x',
    'pelican://osg-htc.org/',
    'pelican://osg-htc.org/a/../b',
    'pelican://osg-htc.org/a/%2e%2e/b',
    'pelican://osg-htc.org/a//b',
    'pelican://osg-htc.org/a?x=1',
    'pelican://osg-htc.org/a/%zz',
  ])('is null for %j', (v) => {
    expect(outputLocation(v)).toBeNull();
  });
});

describe('sourceFor', () => {
  const src = (name: string, federation: string, root: string): DataSource => ({
    name,
    federation,
    root,
    list: `/api/v1/data/${name}/list`,
  });
  const loc = outputLocation('pelican://osg-htc.org/chtc/staging/alice/out/1.0/')!;

  it('picks a source in the federation whose root holds the prefix', () => {
    expect(sourceFor([src('other', 'example.org', '/'), src('chtc', 'osg-htc.org', '/chtc/staging/alice')], loc)?.name).toBe(
      'chtc',
    );
  });

  it('prefers the deepest root', () => {
    const got = sourceFor([src('wide', 'OSG-HTC.org', '/chtc'), src('mine', 'osg-htc.org', '/chtc/staging/alice/')], loc);
    expect(got?.name).toBe('mine');
  });

  it('does not take a root that is only a string prefix', () => {
    expect(sourceFor([src('al', 'osg-htc.org', '/chtc/staging/ali')], loc)).toBeNull();
  });
});

describe('download URLs', () => {
  it('escape the source and the path', () => {
    expect(objectDownloadURL('my src', '/a/b c#?.txt')).toBe('/api/v1/data/my%20src/object?path=%2Fa%2Fb%20c%23%3F.txt');
    expect(archiveDownloadURL('chtc', '/a/1.0')).toBe('/api/v1/data/chtc/archive?path=%2Fa%2F1.0');
    expect(archiveDownloadURL('chtc', '/a/1.0', 'tar.gz')).toBe(
      '/api/v1/data/chtc/archive?path=%2Fa%2F1.0&format=tar.gz',
    );
  });
});

describe('byteSize', () => {
  it.each([
    [0, '0 B'],
    [1023, '1023 B'],
    [1536, '1.5 KiB'],
    [20 * 1024 * 1024, '20 MiB'],
    [3 * 1024 ** 3, '3.0 GiB'],
  ])('%d is %s', (n, want) => {
    expect(byteSize(n)).toBe(want);
  });
});
