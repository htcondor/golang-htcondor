import { fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { resetGatewayForTests } from '@/lib/docsGateway';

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

describe('the gateway in a code block', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    resetGatewayForTests();
  });

  const signedIn = () =>
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) =>
        url === '/api/v1/whoami'
          ? Response.json({ authenticated: true })
          : Response.json({ gateway_host: 'gw.example.org', gateway_port: 2200 }),
      ),
    );

  it('is filled in for a signed-in reader', async () => {
    signedIn();
    render(
      <DocsPre>
        <DocsCode className="language-sh">{'sftp -P "$GATEWAY_PORT" "+jobs@$GATEWAY"'}</DocsCode>
      </DocsPre>,
    );
    expect(await screen.findByText('sftp -P "2200" "+jobs@gw.example.org"')).toBeInTheDocument();
  });

  it('is left alone in prose', async () => {
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    render(<DocsCode>{'$GATEWAY'}</DocsCode>);
    expect(await screen.findByText('$GATEWAY')).toBeInTheDocument();
    expect(fetch).not.toHaveBeenCalled();
  });

  it('is not asked for by a block that does not use it', () => {
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    render(
      <DocsPre>
        <DocsCode>{'apcurl "$AP/api/v1/ping"'}</DocsCode>
      </DocsPre>,
    );
    expect(fetch).not.toHaveBeenCalled();
  });
});
