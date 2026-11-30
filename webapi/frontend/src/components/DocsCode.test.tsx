import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { DocsCode, substituteAccessPoint } from './DocsCode';

// The documentation names a placeholder access point because the
// Markdown is read in four places and three of them have no access
// point to name. In the console it is replaced with the one serving the
// page. These pin the two halves of that: what the substitution does,
// and what it refuses to do.

describe('substituteAccessPoint', () => {
  it('replaces every occurrence of the placeholder URL', () => {
    const text = [
      'AP=https://ap.example.edu',
      'curl "https://ap.example.edu/api/v1/jobs"',
    ].join('\n');
    expect(substituteAccessPoint(text, 'https://ap40.chtc.wisc.edu')).toBe(
      ['AP=https://ap40.chtc.wisc.edu', 'curl "https://ap40.chtc.wisc.edu/api/v1/jobs"'].join('\n'),
    );
  });

  it('leaves a bare hostname alone', () => {
    // The SSH and SFTP gateway may be a different host entirely, so a
    // bare `ap.example.edu` must stay the obvious placeholder rather
    // than become a confident wrong answer.
    const text = 'sftp -P 2222 +jobs@ap.example.edu';
    expect(substituteAccessPoint(text, 'https://ap40.chtc.wisc.edu')).toBe(text);
  });

  it('does not touch text that never mentions the placeholder', () => {
    const text = 'curl -s -H "$AUTH" "$AP/api/v1/jobs/412.0"';
    expect(substituteAccessPoint(text, 'https://ap40.chtc.wisc.edu')).toBe(text);
  });
});

describe('DocsCode', () => {
  it('renders the placeholder, then swaps in the serving origin', async () => {
    // jsdom's origin. The first render must reproduce what the server
    // prerendered -- the Markdown's own text -- or hydration mismatches,
    // and React re-renders with the real origin straight afterwards. So
    // what lands here is the substituted text.
    render(<DocsCode className="language-bash">AP=https://ap.example.edu</DocsCode>);
    expect(await screen.findByText(`AP=${window.location.origin}`)).toBeInTheDocument();
  });

  it('keeps the class name react-markdown gives it', () => {
    const { container } = render(<DocsCode className="language-json">{'{"a": 1}'}</DocsCode>);
    expect(container.querySelector('code')?.className).toBe('language-json');
  });

  it('renders non-string children untouched', () => {
    render(
      <DocsCode>
        <em>emphasis</em>
      </DocsCode>,
    );
    expect(screen.getByText('emphasis')).toBeInTheDocument();
  });
});
