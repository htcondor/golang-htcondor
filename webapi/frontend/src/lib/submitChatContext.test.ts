import { describe, expect, it } from 'vitest';
import { rowsComeFromPickedFiles, submitChatContext, type SubmitChatState } from './submitChatContext';

const base: SubmitChatState = {
  templateName: 'Checksum',
  columns: ['file'],
  tableSource: 'drive',
  manualRows: 1,
  count: 1,
  uploadNames: [],
  pickedNames: ['a.txt', 'b.txt', 'c.txt'],
  sharedPickedNames: [],
};

describe('submitChatContext', () => {
  it('names the picked files and the column that carries each one', () => {
    const ctx = submitChatContext(base);
    expect(ctx).toContain('3 picked: a.txt, b.txt, c.txt');
    expect(ctx).toContain('first column, file: refer to it as $(file)');
    expect(ctx).toContain('Do not call set_table_rows or set_table_count');
  });

  it('asks for a column when the template has none to carry the file', () => {
    expect(submitChatContext({ ...base, columns: [] })).toContain('give it one with set_template_columns');
  });

  it('says when the mode is chosen but nothing is picked', () => {
    const ctx = submitChatContext({ ...base, pickedNames: [] });
    expect(ctx).toContain('none are picked yet');
    expect(ctx).not.toContain('Do not call set_table_rows');
  });

  it('counts the names past the first twenty', () => {
    const many = Array.from({ length: 25 }, (_, i) => `f${i}.txt`);
    const ctx = submitChatContext({ ...base, pickedNames: many });
    expect(ctx).toContain('f19.txt, and 5 more');
    expect(ctx).not.toContain('f20.txt');
  });

  it('describes the other table modes and the shared picks', () => {
    expect(submitChatContext({ ...base, tableSource: 'manual', manualRows: 2 })).toContain('entered by hand, 2 rows');
    expect(submitChatContext({ ...base, tableSource: 'count', count: 5 })).toContain('5 identical jobs (queue 5)');
    expect(submitChatContext({ ...base, tableSource: 'upload', uploadNames: ['x.csv'] })).toContain('1 files: x.csv');
    expect(submitChatContext({ ...base, tableSource: 'manual', sharedPickedNames: ['ref.db'] })).toContain(
      'Every job also gets these files from a connected account, transferred by the page: ref.db',
    );
  });
});

describe('submitChatContext output', () => {
  it('says where the output goes, and not to set it again', () => {
    const ctx = submitChatContext({ ...base, outputPrefix: 'pelican://osg-htc.org/x/run1/<ClusterId>.<ProcId>/' });
    expect(ctx).toContain('output files under pelican://osg-htc.org/x/run1/<ClusterId>.<ProcId>/');
    expect(ctx).toContain('do not set output_destination');
  });

  it('says nothing about output without a prefix', () => {
    expect(submitChatContext(base)).not.toContain('Output:');
  });
});

describe('rowsComeFromPickedFiles', () => {
  it('holds only while picked files fill the table', () => {
    expect(rowsComeFromPickedFiles(base)).toBe(true);
    expect(rowsComeFromPickedFiles({ ...base, pickedNames: [] })).toBe(false);
    expect(rowsComeFromPickedFiles({ ...base, tableSource: 'manual' })).toBe(false);
  });
});
