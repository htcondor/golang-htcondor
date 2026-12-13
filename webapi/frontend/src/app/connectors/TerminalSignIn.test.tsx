import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { TerminalSignIn } from './TerminalSignIn';

// The terminal sign-in line on the Connectors page.
describe('signing in from a terminal', () => {
  it('shows the install line the server sent', () => {
    render(<TerminalSignIn installURL="https://ap.example.edu/install.sh" htcondorTools />);
    const block = screen.getByTestId('terminal-sign-in');
    expect(block.textContent).toContain('curl -fsSL https://ap.example.edu/install.sh | sh');
    expect(block.textContent).toContain('HTCondor tools');
  });

  // The sentence about the HTCondor tools is true only where the token
  // the sign-in saves is one they accept.
  it('promises the HTCondor tools only when they will work', () => {
    render(<TerminalSignIn installURL="https://ap.example.edu/install.sh" />);
    expect(screen.getByTestId('terminal-sign-in').textContent).not.toContain('HTCondor tools');
  });

  it('renders nothing where the server serves no install script', () => {
    const { container } = render(<TerminalSignIn />);
    expect(container.textContent).toBe('');
  });
});
