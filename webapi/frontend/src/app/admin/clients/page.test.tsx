import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi, beforeEach } from 'vitest';
import type { AdminClient, ClientScopeOption } from '@/lib/api';
import Page from './page';

const listClients = vi.fn();
const createClient = vi.fn();
const deleteClient = vi.fn();
const updateClient = vi.fn();

vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      admin: {
        ...actual.api.admin,
        listClients: () => listClients(),
        createClient: (body: unknown) => createClient(body),
        deleteClient: (id: string) => deleteClient(id),
        updateClient: (id: string, body: unknown) => updateClient(id, body),
      },
    },
  };
});

const SCOPE_OPTIONS: ClientScopeOption[] = [
  { scope: 'openid', description: 'Signs the user in (OpenID Connect).', default: true },
  {
    scope: 'profile',
    description: 'Accepted for OpenID Connect clients that ask for it; grants nothing.',
    default: true,
  },
  { scope: 'mcp:read', description: "Read the user's jobs.", default: true },
  {
    scope: 'htcondor:identity',
    description: "Tells the client the user's account name and nothing else.",
    default: false,
    only_with: ['openid'],
  },
  {
    scope: 'scim:write',
    description: "Change the access point's user and project directory.",
    default: false,
    restriction: 'Granted only to administrators.',
    only_with: ['openid', 'scim:read'],
  },
];

function client(over: Partial<AdminClient> = {}): AdminClient {
  return {
    id: 'client_abc',
    name: 'Existing app',
    grant_types: ['authorization_code', 'refresh_token'],
    scopes: ['openid', 'mcp:read'],
    public: false,
    created_at: '2026-12-01T00:00:00Z',
    ...over,
  };
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <Page />
    </QueryClientProvider>,
  );
}

async function openForm() {
  renderPage();
  await screen.findByText('Existing app');
  fireEvent.click(screen.getByRole('button', { name: 'Create client' }));
}

// fillValid fills the open form with the minimum the default (confidential,
// client_credentials) choice needs.
function fillValid(name = 'svc') {
  fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
    target: { value: name },
  });
  fireEvent.change(screen.getByRole('textbox', { name: /^Service subject/ }), {
    target: { value: 'ops@example.org' },
  });
}

const scrollIntoView = vi.fn();
const realScrollIntoView = Element.prototype.scrollIntoView;

beforeEach(() => {
  listClients.mockReset();
  createClient.mockReset();
  deleteClient.mockReset();
  updateClient.mockReset();
  scrollIntoView.mockReset();
  Element.prototype.scrollIntoView = scrollIntoView;
  listClients.mockResolvedValue({ clients: [client()], scope_options: SCOPE_OPTIONS });
});

afterEach(() => {
  Element.prototype.scrollIntoView = realScrollIntoView;
});

describe('admin clients create form', () => {
  it('pre-checks the default scopes and sends them with a confidential client', async () => {
    createClient.mockResolvedValue({ id: 'client_new', public: false, client_secret: 's' });
    await openForm();

    expect(screen.getByRole('checkbox', { name: /^openid/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /^mcp:read/ })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: /^htcondor:identity/ })).not.toBeChecked();
    expect(screen.getByRole('radio', { name: /^Confidential/ })).toBeChecked();
    expect(screen.getByText('Granted only to administrators.')).toBeInTheDocument();

    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'svc' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: /^Service subject/ }), {
      target: { value: 'ops@example.org' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    await waitFor(() => expect(createClient).toHaveBeenCalled());
    expect(createClient.mock.calls[0][0]).toMatchObject({
      name: 'svc',
      grant_types: ['client_credentials'],
      scopes: ['openid', 'profile', 'mcp:read'],
      public: false,
    });
  });

  it('creates an identity-only login client and shows its secret once', async () => {
    createClient.mockResolvedValue({
      id: 'client_iri',
      name: 'IRI login',
      client_secret: 'very-secret',
      secret_shown_once: true,
      grant_types: ['authorization_code'],
      scopes: ['htcondor:identity'],
      public: false,
    });
    await openForm();

    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'IRI login' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: /^Redirect URI/ }), {
      target: { value: 'https://iri.example.edu/login/callback' },
    });
    fireEvent.click(screen.getByRole('checkbox', { name: /^client_credentials/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /^authorization_code/ }));
    for (const s of ['openid', 'profile', 'mcp:read']) {
      fireEvent.click(screen.getByRole('checkbox', { name: new RegExp(`^${s}`) }));
    }
    expect(screen.getByText('Choose at least one scope.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled();

    fireEvent.click(screen.getByRole('checkbox', { name: /^htcondor:identity/ }));
    expect(
      screen.getByText('A login may request htcondor:identity only alone or with openid.'),
    ).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await waitFor(() => expect(createClient).toHaveBeenCalled());
    expect(createClient.mock.calls[0][0]).toEqual({
      name: 'IRI login',
      notes: undefined,
      redirect_uris: ['https://iri.example.edu/login/callback'],
      grant_types: ['authorization_code'],
      scopes: ['htcondor:identity'],
      public: false,
      service_subject: undefined,
    });

    expect(await screen.findByDisplayValue('client_iri')).toBeInTheDocument();
    expect(screen.getByDisplayValue('very-secret')).toBeInTheDocument();
    expect(screen.getByText(/It is never shown again/)).toBeInTheDocument();
  });

  it('turns off the confidential-only grants for a public client', async () => {
    createClient.mockResolvedValue({ id: 'client_pub', public: true });
    await openForm();

    fireEvent.click(screen.getByRole('radio', { name: /^Public/ }));
    const cc = screen.getByRole('checkbox', { name: /^client_credentials/ });
    const tx = screen.getByRole('checkbox', { name: /^token exchange/ });
    expect(cc).toBeDisabled();
    expect(cc).not.toBeChecked();
    expect(tx).toBeDisabled();
    expect(screen.getByText('Choose at least one grant type.')).toBeInTheDocument();

    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'cli' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: /^Redirect URI/ }), {
      target: { value: 'http://127.0.0.1:8111/cb' },
    });
    fireEvent.click(screen.getByRole('checkbox', { name: /^authorization_code/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    await waitFor(() => expect(createClient).toHaveBeenCalled());
    expect(createClient.mock.calls[0][0]).toMatchObject({
      grant_types: ['authorization_code'],
      public: true,
    });
    expect(await screen.findByText('A public client, so no secret was issued.')).toBeInTheDocument();
  });

  it("shows the server's refusal", async () => {
    createClient.mockRejectedValue(new Error('unsupported scope "nope"'));
    await openForm();
    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'x' },
    });
    fireEvent.change(screen.getByRole('textbox', { name: /^Service subject/ }), {
      target: { value: 'ops@example.org' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('unsupported scope "nope"')).toBeInTheDocument();
  });

  it('replaces the form with the credentials and moves focus to them', async () => {
    createClient.mockResolvedValue({
      id: 'client_new',
      name: 'svc',
      client_secret: 'very-secret',
      public: false,
    });
    await openForm();
    fillValid();
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    const heading = await screen.findByRole('heading', { name: 'Created "svc"' });
    expect(heading).toHaveFocus();
    const panel = screen.getByRole('region', { name: 'Created "svc"' });
    expect(scrollIntoView.mock.contexts).toContain(panel);
    expect(screen.queryByRole('button', { name: 'Create' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Cancel' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Create client' })).not.toBeInTheDocument();
    expect(screen.queryByRole('textbox', { name: 'Name' })).not.toBeInTheDocument();
    expect(within(panel).getByRole('button', { name: 'Copy Client ID' })).toBeInTheDocument();
    expect(within(panel).getByRole('button', { name: 'Copy Client secret' })).toBeInTheDocument();
  });

  it('disables Create and Cancel while the request is in flight', async () => {
    let resolve: (v: unknown) => void = () => {};
    createClient.mockReturnValue(new Promise((r) => (resolve = r)));
    await openForm();
    fillValid();
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    const creating = await screen.findByRole('button', { name: 'Creating...' });
    expect(creating).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled();
    fireEvent.click(creating);
    expect(createClient).toHaveBeenCalledTimes(1);

    resolve({ id: 'client_new', name: 'svc', client_secret: 's', public: false });
    expect(await screen.findByRole('heading', { name: 'Created "svc"' })).toBeInTheDocument();
  });

  it('closes everything on Done and points at the new client in the list', async () => {
    createClient.mockResolvedValue({ id: 'client_new', name: 'svc', client_secret: 's' });
    await openForm();
    fillValid();
    listClients.mockResolvedValue({
      clients: [client(), client({ id: 'client_new', name: 'svc' })],
      scope_options: SCOPE_OPTIONS,
    });
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));
    await screen.findByRole('heading', { name: 'Created "svc"' });
    await screen.findByText('client_new');

    fireEvent.click(screen.getByRole('button', { name: 'Done' }));

    expect(screen.queryByRole('region', { name: 'Created "svc"' })).not.toBeInTheDocument();
    expect(screen.queryByRole('textbox', { name: 'Name' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Create' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Cancel' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Create client' })).toBeInTheDocument();

    const row = screen.getByText('client_new').closest('tr');
    expect(row).toHaveFocus();
    expect(row).toHaveClass('bg-amber-50');
    expect(scrollIntoView.mock.contexts).toContain(row);

    // A fresh form starts empty.
    fireEvent.click(screen.getByRole('button', { name: 'Create client' }));
    expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('');
  });

  it('keeps the form and its values on a refusal, with the error by the buttons', async () => {
    createClient.mockRejectedValue(new Error('name already in use'));
    await openForm();
    fillValid('dup');
    fireEvent.click(screen.getByRole('button', { name: 'Create' }));

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('name already in use');
    expect(scrollIntoView.mock.contexts).toContain(alert.parentElement);
    expect(screen.getByRole('textbox', { name: 'Name' })).toHaveValue('dup');
    expect(screen.getByRole('textbox', { name: /^Service subject/ })).toHaveValue('ops@example.org');
    expect(screen.getByRole('button', { name: 'Create' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeEnabled();

    // Cancelling and reopening does not bring the old error back.
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    fireEvent.click(screen.getByRole('button', { name: 'Create client' }));
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});

describe('admin clients list', () => {
  it('filters by scope', async () => {
    listClients.mockResolvedValue({
      clients: [
        client(),
        client({ id: 'client_iri', name: 'IRI login', scopes: ['htcondor:identity'] }),
      ],
      scope_options: SCOPE_OPTIONS,
    });
    renderPage();
    await screen.findByText('IRI login');

    fireEvent.change(screen.getByPlaceholderText(/^Filter by/), {
      target: { value: 'identity' },
    });
    expect(screen.queryByText('Existing app')).not.toBeInTheDocument();
    expect(screen.getByText('IRI login')).toBeInTheDocument();
  });

  it('shows a failed delete in the row', async () => {
    deleteClient.mockRejectedValue(new Error('client is in use'));
    renderPage();
    const row = (await screen.findByText('Existing app')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: /^Delete client/ }));
    fireEvent.click(within(row).getByRole('button', { name: 'Delete' }));
    expect(await within(row).findByRole('alert')).toHaveTextContent(
      'Failed to delete: client is in use',
    );
  });

  it('shows htcondor:idtoken as a scope, with no separate checkbox', async () => {
    renderPage();
    const row = (await screen.findByText('Existing app')).closest('tr')!;
    const chip = within(row).getByText('htcondor:idtoken');
    expect(chip).toHaveAttribute('title', expect.stringMatching(/^HTCondor tool tokens/));
    expect(within(row).queryByRole('checkbox')).not.toBeInTheDocument();
    expect(within(row).queryByText('HTCondor tool tokens')).not.toBeInTheDocument();
  });

  it('leaves htcondor:idtoken out for a client with it off', async () => {
    listClients.mockResolvedValue({
      clients: [client({ idtoken_allowed: false })],
      scope_options: SCOPE_OPTIONS,
    });
    renderPage();
    const row = (await screen.findByText('Existing app')).closest('tr')!;
    expect(within(row).queryByText('htcondor:idtoken')).not.toBeInTheDocument();
  });
});

describe('admin clients scope editor', () => {
  const OPTIONS: ClientScopeOption[] = [
    ...SCOPE_OPTIONS,
    { scope: 'offline_access', description: 'Keeps access going.', default: true },
    { scope: 'condor:/READ', description: 'HTCondor READ.', default: false },
    { scope: 'condor:/WRITE', description: 'HTCondor WRITE.', default: false },
  ];
  const iri = client({
    id: 'client_iri',
    name: 'IRI web',
    scopes: ['openid', 'htcondor:identity', 'mcp:admin'],
    idtoken_allowed: false,
    refresh_blocked_by: ['the offline_access scope'],
  });

  async function openEditor() {
    listClients.mockResolvedValue({ clients: [iri], scope_options: OPTIONS });
    renderPage();
    const row = (await screen.findByText('IRI web')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: /edit scopes/ }));
    return row;
  }

  it('turns scopes on and off, htcondor:idtoken among them', async () => {
    updateClient.mockResolvedValue({ ok: true });
    const row = await openEditor();

    expect(within(row).getByRole('checkbox', { name: /^openid/ })).toBeChecked();
    expect(within(row).getByRole('checkbox', { name: /^htcondor:identity/ })).toBeChecked();
    expect(
      within(row).getByRole('checkbox', { name: 'htcondor:idtoken HTCondor tool tokens' }),
    ).not.toBeChecked();
    // A held scope that is no longer offered is listed so it can go.
    expect(within(row).getByRole('checkbox', { name: /^mcp:admin/ })).toBeChecked();
    expect(within(row).getByRole('button', { name: 'Save' })).toBeDisabled();

    for (const s of ['htcondor:identity', 'mcp:admin', 'offline_access', 'condor:/READ', 'condor:/WRITE']) {
      fireEvent.click(within(row).getByRole('checkbox', { name: new RegExp(`^${s}`) }));
    }
    fireEvent.click(within(row).getByRole('checkbox', { name: /^htcondor:idtoken/ }));

    expect(within(row).getByText(/Users get offline_access, condor:\/READ/)).toBeInTheDocument();
    expect(
      within(row).getByText(/Grants holding htcondor:identity, mcp:admin stop refreshing/),
    ).toBeInTheDocument();

    fireEvent.click(within(row).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(updateClient).toHaveBeenCalled());
    expect(updateClient.mock.calls[0]).toEqual([
      'client_iri',
      {
        scopes: ['openid', 'offline_access', 'condor:/READ', 'condor:/WRITE', 'htcondor:idtoken'],
      },
    ]);
    await waitFor(() =>
      expect(within(row).queryByRole('button', { name: 'Save' })).not.toBeInTheDocument(),
    );
  });

  it('keeps the editor open with the refusal', async () => {
    updateClient.mockRejectedValue(new Error('Unsupported scope: nope'));
    const row = await openEditor();
    fireEvent.click(within(row).getByRole('checkbox', { name: /^offline_access/ }));
    fireEvent.click(within(row).getByRole('button', { name: 'Save' }));

    expect(await within(row).findByRole('alert')).toHaveTextContent(
      'Failed to save: Unsupported scope: nope',
    );
    expect(within(row).getByRole('checkbox', { name: /^offline_access/ })).toBeChecked();

    fireEvent.click(within(row).getByRole('button', { name: 'Cancel' }));
    fireEvent.click(within(row).getByRole('button', { name: /edit scopes/ }));
    await waitFor(() => expect(within(row).queryByRole('alert')).not.toBeInTheDocument());
  });

  it('refuses to save an empty list', async () => {
    const row = await openEditor();
    for (const s of ['openid', 'htcondor:identity', 'mcp:admin']) {
      fireEvent.click(within(row).getByRole('checkbox', { name: new RegExp(`^${s}`) }));
    }
    expect(within(row).getByRole('button', { name: 'Save' })).toBeDisabled();
  });
});
