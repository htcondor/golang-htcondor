import { render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { DBMirrorStatus, Session } from '@/lib/api';

let session: Session = { authenticated: false, username: 'root', is_admin: true };

const status: DBMirrorStatus = {
  enabled: true,
  served_total: 3,
  declined_total: 7,
  routing: [{ table: 'jobs', decision: 'declined', reason: 'stale', count: 7 }],
  reads: [
    { route: '/api/v1/dashboard', read: 'dashboard.counts', mirror: 3, schedd: 7 },
    { route: '/api/v1/jobs/{id}', read: 'unrouted', mirror: 0, schedd: 40 },
  ],
  mirror_reads_total: 3,
  schedd_reads_total: 47,
};

vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => Promise.resolve(session) },
      version: () => Promise.reject(new Error('not here')),
      admin: { ...actual.api.admin, condorConfig: () => Promise.reject(new Error('not here')) },
      dbmirror: { ...actual.api.dbmirror, status: () => Promise.resolve(status) },
    },
  };
});

async function renderPage() {
  const { default: Page } = await import('./page');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <Page />
    </QueryClientProvider>,
  );
}

describe('info page mirror section', () => {
  // The schedd count is the schedd's reads, measured; declines are
  // routing decisions, and are not called reads from the schedd.
  it('reports reads by store, not declines as schedd reads', async () => {
    await renderPage();
    const reads = (await screen.findByText('Reads since startup')).nextElementSibling;
    expect(reads).toHaveTextContent('3 from the mirror, 47 from the schedd');

    const decisions = screen.getByText('Routing decisions').nextElementSibling;
    expect(decisions).toHaveTextContent('3 served, 7 declined');

    expect(screen.getByText('Reads by store since startup')).toBeInTheDocument();
    const row = screen.getByText('/api/v1/jobs/{id}').closest('tr') as HTMLElement;
    expect(within(row).getByText('not routed')).toBeInTheDocument();
    expect(within(row).getByText('40')).toBeInTheDocument();
  });
});

describe('info page signed-in user', () => {
  it('shows the identity and provider beside the username', async () => {
    session = {
      authenticated: true,
      username: 'carol@ap.example',
      is_admin: false,
      sign_in: {
        identity: 'http_cilogon.org_serverA_users_1',
        claims: { eppn: 'carol@cern.example', idp_name: 'CERN', sub: 'http://cilogon.org/serverA/users/1' },
      },
    };
    await renderPage();
    const row = (await screen.findByText('Signed in as')).nextElementSibling;
    expect(row).toHaveTextContent('carol@cern.example via CERN');
    expect(row).toHaveTextContent('http_cilogon.org_serverA_users_1');
    expect(screen.getByText('carol@ap.example')).toBeInTheDocument();
  });

  it('has no identity row for a session that keeps none', async () => {
    session = { authenticated: true, username: 'root', is_admin: false };
    await renderPage();
    await screen.findByText('Username');
    expect(screen.queryByText('Signed in as')).toBeNull();
  });
});
