import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AccountEditView } from '@/lib/adminAccountEdit';

const get = vi.fn();
const save = vi.fn();
vi.mock('@/lib/adminAccountEdit', () => ({
  accountEditApi: { get: (...a: unknown[]) => get(...a), save: (...a: unknown[]) => save(...a) },
}));

const { EditAccount, changesFrom, endOfDay } = await import('./EditAccount');

const dee: AccountEditView = {
  account: 'dee@ap.example',
  enabled: true,
  os_user: 'gen01',
  generic: true,
  default_project: 'lab',
  projects: ['lab'],
  available_projects: ['lab', 'Other', 'third'],
  identities: ['a@idp.example', 'b@idp.example'],
};

function renderPanel(onClose = vi.fn(), onSaved = vi.fn()) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <EditAccount account="dee@ap.example" onClose={onClose} onSaved={onSaved} />
    </QueryClientProvider>,
  );
  return { onClose, onSaved };
}

describe('changesFrom', () => {
  it('sends only what changed', () => {
    expect(changesFrom(dee, ['lab'], 'lab')).toEqual({});
    expect(changesFrom(dee, ['Other'], 'Other')).toEqual({ add_projects: ['Other'], remove_projects: ['lab'], default_project: 'Other' });
    expect(changesFrom(dee, ['lab'], '')).toEqual({ default_project: '' });
    expect(changesFrom({ ...dee, default_project: undefined }, ['lab'], '')).toEqual({});
  });
});

describe('the Edit account panel', () => {
  beforeEach(() => vi.clearAllMocks());

  it('shows the Unix account read-only and saves project changes', async () => {
    get.mockResolvedValue(dee);
    save.mockResolvedValue({ ...dee, projects: ['Other'], default_project: 'Other' });
    const { onClose, onSaved } = renderPanel();
    expect((await screen.findByTestId('edit-os-user')).textContent).toContain('gen01');
    expect(screen.getByText('(generic)')).toBeTruthy();
    expect(screen.getByText(/can't be changed/)).toBeTruthy();
    expect(screen.queryByRole('textbox', { name: /unix/i })).toBeNull();
    const saveButton = screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement;
    expect(saveButton.disabled).toBe(true);

    fireEvent.change(screen.getByLabelText('Project to add'), { target: { value: 'Other' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove from lab' }));
    fireEvent.change(screen.getByLabelText('Default project'), { target: { value: 'Other' } });
    fireEvent.click(saveButton);
    await waitFor(() =>
      expect(save).toHaveBeenCalledWith('dee@ap.example', { add_projects: ['Other'], remove_projects: ['lab'], default_project: 'Other' }),
    );
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
    expect(onClose).toHaveBeenCalled();
  });

  it('clears the default when its project is removed', async () => {
    get.mockResolvedValue(dee);
    save.mockResolvedValue({ ...dee, projects: [], default_project: undefined });
    renderPanel();
    fireEvent.click(await screen.findByRole('button', { name: 'Remove from lab' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledWith('dee@ap.example', { remove_projects: ['lab'], default_project: '' }));
  });

  it('shows the error and stays open when the save fails', async () => {
    get.mockResolvedValue(dee);
    save.mockRejectedValue(new Error('Could not add the account to project Other: schedd said no.'));
    const { onClose, onSaved } = renderPanel();
    fireEvent.change(await screen.findByLabelText('Default project'), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('schedd said no');
    expect(onSaved).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('offers no changes for a protected account', async () => {
    get.mockResolvedValue({ ...dee, protected: 'account root@ap.example is reserved' });
    renderPanel();
    expect((await screen.findByRole('note')).textContent).toContain('is reserved');
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.queryByRole('button', { name: /Remove from/ })).toBeNull();
  });

  it('removes a sign-in identity, after a change of mind', async () => {
    get.mockResolvedValue(dee);
    save.mockResolvedValue({ ...dee, identities: ['b@idp.example'] });
    renderPanel();
    fireEvent.click(await screen.findByRole('button', { name: 'Remove identity a@idp.example' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove identity b@idp.example' }));
    fireEvent.click(screen.getByRole('button', { name: 'Keep identity b@idp.example' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledWith('dee@ap.example', { remove_identities: ['a@idp.example'] }));
  });

  const max = new Date(Date.now() + 90 * 86_400_000).toISOString();
  const soon = new Date(Date.now() + 5 * 86_400_000).toISOString();
  const never = () => screen.findByRole('checkbox', { name: 'Never' }) as Promise<HTMLInputElement>;
  const lastSave = () => save.mock.calls[save.mock.calls.length - 1][1] as { expires_at?: string };

  it('sets an expiration on an account with none', async () => {
    get.mockResolvedValue({ ...dee, max_expires_at: max });
    save.mockResolvedValue(dee);
    renderPanel();
    expect((await never()).checked).toBe(true);
    fireEvent.click(await never());
    const input = screen.getByLabelText('Expiration date') as HTMLInputElement;
    const day = input.value;
    expect(screen.getByText(/the account is disabled and signed out/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(Object.keys(lastSave())).toEqual(['expires_at']);
    expect(lastSave().expires_at).toBe(new Date(`${day}T23:59:59`).toISOString());
  });

  it('clears an expiration', async () => {
    get.mockResolvedValue({ ...dee, expires_at: soon, max_expires_at: max });
    save.mockResolvedValue(dee);
    renderPanel();
    expect((await never()).checked).toBe(false);
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(await never());
    expect(screen.getByText(/The account stays enabled/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledWith('dee@ap.example', { expires_at: '' }));
  });

  it('brings back an account that has expired', async () => {
    get.mockResolvedValue({ ...dee, enabled: false, expired: true, max_expires_at: max });
    save.mockResolvedValue(dee);
    renderPanel();
    expect((await never()).checked).toBe(false);
    expect(screen.getByText(/access has ended/)).toBeTruthy();
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(await never());
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledWith('dee@ap.example', { expires_at: '' }));
  });

  it('has no expiration where the server sets none', async () => {
    get.mockResolvedValue(dee);
    renderPanel();
    await screen.findByTestId('edit-os-user');
    expect(screen.queryByText('Expiration')).toBeNull();
  });

  it('never asks for a time past the latest allowed', () => {
    expect(endOfDay('2027-03-01', '2027-03-01T12:00:00Z')).toBe('2027-03-01T12:00:00.000Z');
  });
});
