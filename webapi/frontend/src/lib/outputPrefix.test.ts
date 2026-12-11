import { describe, expect, it } from 'vitest';

import {
  applyOutputPrefix,
  childPath,
  prefixPathProblem,
  newSegmentProblem,
  outputConflict,
  outputDestination,
  outputDestinationShown,
  templateOutputDestination,
} from './outputPrefix';

const prefix = { federation: 'pelican://osg-htc.org', path: '/chtc/staging/b/bbockelm/run1' };

describe('outputDestination', () => {
  it('gives each job a prefix of its own below the chosen one', () => {
    expect(outputDestination(prefix)).toBe(
      'pelican://osg-htc.org/chtc/staging/b/bbockelm/run1/$(ClusterId).$(ProcId)/',
    );
    expect(outputDestinationShown(prefix)).toBe(
      'pelican://osg-htc.org/chtc/staging/b/bbockelm/run1/<ClusterId>.<ProcId>/',
    );
  });
});

describe('applyOutputPrefix', () => {
  const body = 'executable = /bin/true\noutput = out.txt\n';

  it('adds output_destination', () => {
    expect(applyOutputPrefix(body, prefix)).toBe(
      `${body}output_destination = ${outputDestination(prefix)}\n`,
    );
  });

  it("replaces the template's own", () => {
    const own = `${body}Output_Destination = pelican://elsewhere/x/\n`;
    const out = applyOutputPrefix(own, prefix);
    expect(out).not.toContain('elsewhere');
    expect(templateOutputDestination(out)).toBe(outputDestination(prefix));
  });

  it('leaves the body alone without a prefix', () => {
    expect(applyOutputPrefix(body, null)).toBe(body);
  });

  it('refuses a path a submit file cannot carry', () => {
    expect(() => applyOutputPrefix(body, { ...prefix, path: '/chtc/my runs' })).toThrow('a space');
  });
});

describe('prefixPathProblem', () => {
  it.each(['/chtc/staging/b/bbockelm', '/a/b-c_d.e', '/x'])('accepts %s', (p) => {
    expect(prefixPathProblem(p)).toBeNull();
  });

  it.each([
    ['relative', 'chtc/staging'],
    ['a dot segment', '/chtc/../etc'],
    ['an encoded dot segment', '/chtc/%2e%2e/etc'],
    ['a space', '/chtc/my runs'],
    ['a comma', '/chtc/a,b'],
    ['a quote', '/chtc/a"b'],
    ['a macro', '/chtc/$(x)'],
    ['a hash sign', '/chtc/a#b'],
    ['a question mark', '/chtc/a?b'],
    ['a percent sign', '/chtc/a%41'],
  ])('refuses a path with %s', (_why, p) => {
    expect(prefixPathProblem(p)).not.toBeNull();
  });
});

describe('newSegmentProblem', () => {
  it('accepts a plain name', () => {
    expect(newSegmentProblem('run-2026.12')).toBeNull();
  });

  it.each(['..', '.', 'a/b', 'a b', '%2e%2e', 'a;b', 'a#b', 'a?b'])('refuses %s', (n) => {
    expect(newSegmentProblem(n)).not.toBeNull();
  });
});

describe('childPath', () => {
  it('joins without doubling a slash', () => {
    expect(childPath('/a/b', 'c')).toBe('/a/b/c');
    expect(childPath('/a/b/', 'c')).toBe('/a/b/c');
  });
});

describe('outputConflict', () => {
  it('refuses a prefix together with a results spreadsheet', () => {
    expect(outputConflict(prefix, true)).toMatch(/not both/);
    expect(outputConflict(prefix, false)).toBeNull();
    expect(outputConflict(null, true)).toBeNull();
  });
});
