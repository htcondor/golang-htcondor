import { render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { DBMirrorStatus } from '@/lib/api';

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
      auth: { ...actual.api.auth, me: () => Promise.resolve({ username: 'root', is_admin: true }) },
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
