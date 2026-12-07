import { render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import type { AccessPointsResponse } from '@/lib/api';

// Rows as a multi-AP server reported them: one current, one whose jobs
// stream is replaying (a heartbeat a few seconds old next to "behind"),
// one over the threshold whose figure does not bound the copy, one whose
// spoke states no lag, and one with no htcondordb that also refuses this
// server's tokens.
const response: AccessPointsResponse = {
  constraint: 'true',
  sources: { aps: 5, fresh: 1, degraded: [] },
  hub: { reachable: true },
  aps: [
    {
      schedd: 'dap2000.example',
      in_collector: true,
      hub: { state: 'fresh', staleness_seconds: 7, staleness_bounded: true },
      trust: { state: 'trusted' },
    },
    {
      schedd: 'ap2002.example',
      in_collector: true,
      hub: { state: 'stale', staleness_seconds: 7, reason: 'the jobs stream is catching up' },
      trust: { state: 'trusted' },
    },
    {
      schedd: 'ap2003.example',
      in_collector: true,
      hub: { state: 'stale', staleness_seconds: 5187, reason: 'staleness exceeds 60s' },
      trust: { state: 'trusted' },
    },
    {
      schedd: 'learn.example',
      in_collector: true,
      hub: { state: 'stale', reason: 'no heartbeat with a measured lag received yet' },
      trust: { state: 'trusted' },
    },
    {
      schedd: 'batlab-ap2001.example',
      in_collector: true,
      hub: { state: 'absent', reason: 'no spoke advertises MirroredScheddName for this schedd' },
      trust: { state: 'untrusted', reason: 'DENIED by the schedd' },
    },
  ],
};

vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return { ...actual, api: { ...actual.api, aps: () => Promise.resolve(response) } };
});

import { AccessPointsTable } from './AccessPointsTable';

async function rowOf(schedd: string): Promise<HTMLElement> {
  const cell = await screen.findByText(schedd);
  const row = cell.closest('tr');
  if (!row) throw new Error(`no row for ${schedd}`);
  return row;
}

describe('AccessPointsTable', () => {
  it('says what is true of each access point', async () => {
    render(
      <QueryClientProvider client={new QueryClient()}>
        <AccessPointsTable />
      </QueryClientProvider>,
    );
    const fresh = await rowOf('dap2000.example');
    expect(within(fresh).getByText('7s behind')).toBeTruthy();

    const replaying = await rowOf('ap2002.example');
    expect(within(replaying).getByText('the jobs stream is catching up')).toBeTruthy();
    expect(within(replaying).queryByText(/7s/)).toBeNull();

    const behind = await rowOf('ap2003.example');
    expect(within(behind).getByText('at least 1h26m behind')).toBeTruthy();

    const unmeasured = await rowOf('learn.example');
    expect(within(unmeasured).getByText('no heartbeat with a measured lag received yet')).toBeTruthy();
    expect(within(unmeasured).queryByText('—')).toBeNull();

    const absent = await rowOf('batlab-ap2001.example');
    expect(within(absent).getByText('not available')).toBeTruthy();
    expect(
      within(absent).getByText(
        "no htcondordb runs on this access point; it does not trust this server's tokens (DENIED by the schedd)",
      ),
    ).toBeTruthy();
  });
});
