import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi, beforeEach } from 'vitest';
import type { AdminClient, ClientScopeOption } from '@/lib/api';
import Page from './page';

const listClients = vi.fn();
const createClient = vi.fn();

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

beforeEach(() => {
  listClients.mockReset();
  createClient.mockReset();
  listClients.mockResolvedValue({ clients: [client()], scope_options: SCOPE_OPTIONS });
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
});
