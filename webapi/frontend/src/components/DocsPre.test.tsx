import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { DocsCode } from './DocsCode';
import { DocsPre, copyText } from './DocsPre';

describe('copyText', () => {
  it('copies a block of commands whole, without its final newline', () => {
    expect(copyText('export AP=https://x\nhtcondor-api token fetch "$AP"\n')).toBe(
      'export AP=https://x\nhtcondor-api token fetch "$AP"',
    );
  });

  it('copies only the commands from a terminal session', () => {
    const shown = [
      '$ sftp -P "$GATEWAY_PORT" "+jobs@$GATEWAY"',
      'Connected to ap.example.edu.',
      'sftp> ls',
      '$ ls results',
      'out.txt',
    ].join('\n');
    expect(copyText(shown)).toBe('sftp -P "$GATEWAY_PORT" "+jobs@$GATEWAY"\nls results');
  });

  it('keeps the continuation lines of a command', () => {
    const shown = ['$ apcurl \\', '    "$AP/api/v1/ping"', '{"user": "alice"}'].join('\n');
    expect(copyText(shown)).toBe('apcurl \\\n    "$AP/api/v1/ping"');
  });
});

describe('DocsPre', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('copies the text the page shows, with the access point substituted', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    render(
      <DocsPre>
        <DocsCode className="language-bash">{'export AP=https://ap.example.edu\n'}</DocsCode>
      </DocsPre>,
    );
    await screen.findByText(`export AP=${window.location.origin}`);
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(await screen.findByRole('button', { name: 'Copied' })).toBeInTheDocument();
    expect(writeText).toHaveBeenCalledWith(`export AP=${window.location.origin}`);
  });

  it('selects the block when the clipboard refuses', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('not allowed'));
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const { container } = render(
      <DocsPre>
        <code>ls</code>
      </DocsPre>,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(await screen.findByRole('button', { name: 'Selected: copy it now' })).toBeInTheDocument();
    expect(window.getSelection()?.anchorNode).toBe(container.querySelector('pre'));
  });
});
