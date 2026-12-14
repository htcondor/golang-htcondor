import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { ScopeChips, scopeText } from './ScopeChips';

describe('scope chips', () => {
  // A grant's project scope reads as the project its tokens name.
  it('shows a project scope as its project', () => {
    expect(scopeText('htcondor:project.lab')).toBe('project lab');
    expect(scopeText('mcp:read')).toBe('mcp:read');
    render(<ScopeChips scopes={['htcondor:project.lab', 'mcp:read']} />);
    expect(screen.getByTestId('scope-htcondor:project.lab').textContent).toBe('project lab');
  });
});
