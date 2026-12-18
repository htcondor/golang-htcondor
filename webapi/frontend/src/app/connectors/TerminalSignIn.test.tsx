import { fireEvent, render, screen } from '@testing-library/react';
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

  // Several projects: a picker, and the command that fetches a token
  // naming the one picked. One project: said, with nothing to pick.
  it('offers a project picker for several projects', () => {
    render(
      <TerminalSignIn installURL="https://ap.example.edu/install.sh" htcondorTools projects={['lab', 'other']} defaultProject="other" />,
    );
    const picker = screen.getByTestId('token-project-picker');
    expect(picker.textContent).toContain('--project other');
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'lab' } });
    expect(screen.getByTestId('token-project-picker').textContent).toContain('--project lab');
  });

  // A records account's tokens name no project unless one is asked for:
  // nothing is picked until the person picks it.
  it('starts at no project where tokens name none by default', () => {
    render(
      <TerminalSignIn
        installURL="https://ap.example.edu/install.sh"
        htcondorTools
        projects={['lab']}
        defaultProject="lab"
        projectOptional
      />,
    );
    const picker = screen.getByTestId('token-project-picker');
    expect(picker.textContent).not.toContain('--project');
    expect(screen.queryByTestId('token-project')).toBeNull();
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'lab' } });
    expect(screen.getByTestId('token-project-picker').textContent).toContain('--project lab');
  });

  it('names the one project with nothing to pick', () => {
    render(<TerminalSignIn installURL="https://ap.example.edu/install.sh" htcondorTools projects={['lab']} />);
    expect(screen.queryByTestId('token-project-picker')).toBeNull();
    expect(screen.getByTestId('token-project').textContent).toContain('lab');
  });
});
