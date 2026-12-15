import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AccessRequest, RecordsProposal } from '@/lib/placementAdmin';
import type { Project } from '@/lib/projects';

const requests = vi.fn();
const requestProposal = vi.fn();
const projectList = vi.fn();

vi.mock('@/lib/placementAdmin', async () => {
  const actual = await vi.importActual<typeof import('@/lib/placementAdmin')>('@/lib/placementAdmin');
  return {
    ...actual,
    placementAdmin: {
      ...actual.placementAdmin,
      requests: (...a: unknown[]) => requests(...a),
      requestProposal: (...a: unknown[]) => requestProposal(...a),
    },
  };
});
vi.mock('@/lib/projects', async () => {
  const actual = await vi.importActual<typeof import('@/lib/projects')>('@/lib/projects');
  return { ...actual, projectsApi: { ...actual.projectsApi, list: () => projectList() } };
});

const { Requests } = await import('./Requests');
const { missingProjects } = await import('./RequestDetails');

function project(name: string): Project {
  return { name, enabled: true, members: 0, leads: [], running: 0, idle: 0, expiring: 0, role: 'admin' };
}

const brian: AccessRequest = {
  id: 9,
  identity: 'http_cilogon.org_serverA_users_148061',
  display_name: 'Brian B',
  projects: ['bbockelm_test', 'Physics', 'foo'],
  status: 'pending',
  created_at: '2026-12-14T10:00:00Z',
  updated_at: '2026-12-14T10:00:00Z',
  sign_in: {
    eppn: 'bbockelm@wisc.edu',
    idp_name: 'University of Wisconsin-Madison',
    idp: 'https://login.wisc.edu/idp/shibboleth',
    email: 'bbockelm@example.edu',
    given_name: 'Brian',
    sub: 'http://cilogon.org/serverA/users/148061',
  },
  proposed: { account: 'bbockelm@ap.example', os_user: 'pool', existing_account: false },
};

function proposal(): RecordsProposal {
  const day = 24 * 60 * 60 * 1000;
  return {
    account: 'bbockelm@ap.example',
    os_user: 'pool',
    existing_account: false,
    pool: { size: 3, free: 2, free_names: ['gen02', 'gen03'], quarantined: 0 },
    provisional_expires_at: new Date(Date.now() + 30 * day).toISOString(),
    provisional_max_expires_at: new Date(Date.now() + 90 * day).toISOString(),
    provisional_group: 'access:provisional',
  };
}

function renderRequests() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <Requests />
    </QueryClientProvider>,
  );
}

describe('a request on the records', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    requests.mockResolvedValue({ requests: [brian], pending: 1, can_approve: true, directory: 'records' });
    projectList.mockResolvedValue({ projects: [project('physics'), project('Chem')], admin: true });
    requestProposal.mockResolvedValue(proposal());
  });

  it('shows who signed in, the account approval gives, and projects that do not exist', async () => {
    renderRequests();
    const row = await screen.findByTestId('request-row-9');
    // Under the identity, and again in the details.
    expect(within(row).getAllByText('bbockelm@wisc.edu')).toHaveLength(2);
    expect(within(row).getByText('via University of Wisconsin-Madison')).toBeInTheDocument();
    // The provider did not verify the email: it is shown, marked.
    expect(within(row).getAllByText('bbockelm@example.edu')[0].parentElement).toHaveTextContent('unverified');
    // The full sign-in details are behind a disclosure.
    expect(within(row).getByText('Sign-in details')).toBeInTheDocument();
    expect(within(row).getByText('https://login.wisc.edu/idp/shibboleth')).toBeInTheDocument();

    expect(within(row).getByText('bbockelm@ap.example')).toBeInTheDocument();
    expect(within(row).getByText('New account')).toBeInTheDocument();
    expect(within(row).getByText('runs as a generic account')).toBeInTheDocument();

    await waitFor(() => expect(within(row).getAllByTestId('missing-project')).toHaveLength(2));
    const missing = within(row).getAllByTestId('missing-project').map((e) => e.firstChild?.textContent);
    expect(missing).toEqual(['bbockelm_test', 'foo']);
  });

  it('marks a verified email as such, and an existing account', async () => {
    requests.mockResolvedValue({
      requests: [
        {
          ...brian,
          email: 'bbockelm@example.edu',
          sign_in: { ...brian.sign_in, email_verified: 'true' },
          proposed: { account: 'bbockelm@ap.example', os_user: '', existing_account: true },
        },
      ],
      pending: 1,
      can_approve: true,
      directory: 'records',
    });
    renderRequests();
    const row = await screen.findByTestId('request-row-9');
    expect(within(row).queryByText('unverified')).toBeNull();
    expect(within(row).getByText('Existing account: the identity is added to it')).toBeInTheDocument();
  });

  it('shows the sign-in details in the approval form and flags projects as they are edited', async () => {
    renderRequests();
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    const dialog = await screen.findByRole('dialog', { name: 'Approve access request' });
    await within(dialog).findByText(/2 of 3 free/);
    expect(within(dialog).getByText('ePPN')).toBeInTheDocument();
    expect(within(dialog).getByText('bbockelm@wisc.edu')).toBeInTheDocument();
    expect(within(dialog).getByText('Identity provider')).toBeInTheDocument();

    const flag = await within(dialog).findByTestId('missing-projects');
    expect(flag).toHaveTextContent('No such project: bbockelm_test, foo. Approving creates them');

    // The projects are pills; one that is no project is marked.
    expect(within(dialog).getAllByTestId('missing-project-pill').map((e) => e.firstChild?.textContent)).toEqual([
      'bbockelm_test',
      'foo',
    ]);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove bbockelm_test' }));
    expect(within(dialog).getByTestId('missing-projects')).toHaveTextContent('No such project: foo. Approving creates it');

    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove foo' }));
    const input = within(dialog).getByRole('combobox', { name: 'Projects' });
    // The access point's projects are offered as the name is typed.
    fireEvent.focus(input);
    fireEvent.change(input, { target: { value: 'ch' } });
    const offered = within(dialog).getByRole('listbox', { name: 'Projects on this access point' });
    expect(within(offered).getAllByRole('option').map((o) => o.textContent)).toEqual(['Chem']);
    fireEvent.mouseDown(within(offered).getByRole('option', { name: 'Chem' }));
    expect(within(dialog).getByRole('list', { name: 'Chosen projects' })).toHaveTextContent('Physics×Chem×');
    expect(within(dialog).queryByTestId('missing-projects')).toBeNull();
    expect(input).toHaveValue('');
  });

  it('flags nothing while the projects are unknown', () => {
    expect(missingProjects(['a', 'b'], null)).toEqual([]);
    expect(missingProjects(['A', 'b', ''], new Set(['a']))).toEqual(['b']);
  });
});
