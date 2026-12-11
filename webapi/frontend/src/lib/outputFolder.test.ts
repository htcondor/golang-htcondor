import { describe, expect, it } from 'vitest';

import {
  applyOutputFolder,
  childPath,
  folderPathProblem,
  newFolderProblem,
  outputConflict,
  outputDestination,
  outputDestinationShown,
  templateOutputDestination,
} from './outputFolder';

const folder = { prefix: 'pelican://osg-htc.org', path: '/chtc/staging/b/bbockelm/run1' };

describe('outputDestination', () => {
  it('gives each job a folder of its own under the chosen one', () => {
    expect(outputDestination(folder)).toBe(
      'pelican://osg-htc.org/chtc/staging/b/bbockelm/run1/$(ClusterId).$(ProcId)/',
    );
    expect(outputDestinationShown(folder)).toBe(
      'pelican://osg-htc.org/chtc/staging/b/bbockelm/run1/<ClusterId>.<ProcId>/',
    );
  });
});

describe('applyOutputFolder', () => {
  const body = 'executable = /bin/true\noutput = out.txt\n';

  it('adds output_destination', () => {
    expect(applyOutputFolder(body, folder)).toBe(
      `${body}output_destination = ${outputDestination(folder)}\n`,
    );
  });

  it("replaces the template's own", () => {
    const own = `${body}Output_Destination = pelican://elsewhere/x/\n`;
    const out = applyOutputFolder(own, folder);
    expect(out).not.toContain('elsewhere');
    expect(templateOutputDestination(out)).toBe(outputDestination(folder));
  });

  it('leaves the body alone without a folder', () => {
    expect(applyOutputFolder(body, null)).toBe(body);
  });

  it('refuses a path a submit file cannot carry', () => {
    expect(() => applyOutputFolder(body, { ...folder, path: '/chtc/my runs' })).toThrow('a space');
  });
});

describe('folderPathProblem', () => {
  it.each(['/chtc/staging/b/bbockelm', '/a/b-c_d.e', '/x'])('accepts %s', (p) => {
    expect(folderPathProblem(p)).toBeNull();
  });

  it.each([
    ['relative', 'chtc/staging'],
    ['a dot segment', '/chtc/../etc'],
    ['an encoded dot segment', '/chtc/%2e%2e/etc'],
    ['a space', '/chtc/my runs'],
    ['a comma', '/chtc/a,b'],
    ['a quote', '/chtc/a"b'],
    ['a macro', '/chtc/$(x)'],
  ])('refuses a path with %s', (_why, p) => {
    expect(folderPathProblem(p)).not.toBeNull();
  });
});

describe('newFolderProblem', () => {
  it('accepts a plain name', () => {
    expect(newFolderProblem('run-2026.12')).toBeNull();
  });

  it.each(['..', '.', 'a/b', 'a b', '%2e%2e', 'a;b'])('refuses %s', (n) => {
    expect(newFolderProblem(n)).not.toBeNull();
  });
});

describe('childPath', () => {
  it('joins without doubling a slash', () => {
    expect(childPath('/a/b', 'c')).toBe('/a/b/c');
    expect(childPath('/a/b/', 'c')).toBe('/a/b/c');
  });
});

describe('outputConflict', () => {
  it('refuses a folder together with a results spreadsheet', () => {
    expect(outputConflict(folder, true)).toMatch(/not both/);
    expect(outputConflict(folder, false)).toBeNull();
    expect(outputConflict(null, true)).toBeNull();
  });
});
