import type { Page, Request } from '@playwright/test';
import type {
  AnnexAccountRequest,
  AnnexClusterList,
  AnnexGlidein,
  AnnexLaunchRequest,
  AnnexLaunchResponse,
  Session,
} from '../../src/lib/api';
import {
  annexClustersFixture,
  annexGlideinsFixture,
  annexLookupFixture,
  annexTestFixture,
  siteEnrollmentFixture,
} from '../../src/lib/annexes.fixture';
import { sessionFixture } from './api';
import { SMOKE_NOW } from './clock';

// The annex and cluster APIs, as a server with HTTP_API_ANNEX and site
// agents on answers them. Install after installApiFixtures so these
// routes win.
//
// Stateful: a launch adds its nodes to the list, so the page's whole
// flow -- launch, then see the nodes -- is exercised, and a launch that
// sent the wrong body would show the wrong rows. An account lookup
// shows as running on its cluster from then on.

export const annexSession: Session = {
  ...sessionFixture,
  annexes: true,
  site_agent_install_url: 'https://ap.smoke.example/agent/install.sh',
};

export interface AnnexFixtureState {
  launches: { body: AnnexLaunchRequest; key: string | null }[];
  decisions: { code: string; body: unknown }[];
  lookups: AnnexAccountRequest[];
}

export async function installAnnexFixtures(page: Page): Promise<AnnexFixtureState> {
  const state: AnnexFixtureState = { launches: [], decisions: [], lookups: [] };
  const clusters: AnnexClusterList = annexClustersFixture(SMOKE_NOW);
  const glideins: AnnexGlidein[] = annexGlideinsFixture(SMOKE_NOW).glideins;
  let nextCluster = 1250;

  await page.route('**/api/v1/auth/me', (route) => route.fulfill({ json: annexSession }));
  await page.route('**/api/v1/annexes/clusters', (route) => route.fulfill({ json: clusters }));
  await page.route('**/api/v1/annexes/account', async (route, req: Request) => {
    const body = req.postDataJSON() as AnnexAccountRequest;
    state.lookups.push(body);
    const lookup = { ...annexLookupFixture(SMOKE_NOW), cluster: body.cluster };
    const c = clusters.clusters.find((x) => x.id === body.cluster);
    if (c?.tapis) c.tapis.account_lookup = lookup;
    await route.fulfill({ status: 201, json: lookup });
  });
  await page.route('**/api/v1/annexes/test', (route) => route.fulfill({ json: annexTestFixture }));
  await page.route('**/api/v1/annexes', async (route, req: Request) => {
    if (req.method() !== 'POST') {
      await route.fulfill({ json: { glideins } });
      return;
    }
    const body = req.postDataJSON() as AnnexLaunchRequest;
    state.launches.push({ body, key: (await req.headerValue('idempotency-key')) ?? null });
    const id = nextCluster++;
    const nodes = body.nodes ?? 1;
    const jobIDs = Array.from({ length: nodes }, (_, i) => `${id}.${i}`);
    const name = body.cluster.replace(/^(agent|tapis):/, '');
    for (const job of [...jobIDs].reverse()) {
      glideins.unshift({
        job_id: job,
        annex_name: body.annex_name ?? `${name}-e2e`,
        cluster: body.cluster,
        kind: body.cluster.startsWith('tapis:') ? 'tapis' : 'agent',
        title: name,
        queue: body.queue,
        submitted_at: new Date(SMOKE_NOW * 1000).toISOString(),
        job_status: 1,
        message: `Submitting to ${name}`,
        launcher: 'server',
      });
    }
    const resp: AnnexLaunchResponse = {
      cluster_id: id,
      job_ids: jobIDs,
      cluster: body.cluster,
      annex_name: body.annex_name ?? `${name}-e2e`,
      queue: body.queue ?? '',
      nodes,
      hours: body.hours ?? 4,
      cores: body.cores ?? 128,
      ...(body.gpus ? { gpus: body.gpus } : {}),
    };
    await route.fulfill({ status: 201, json: resp });
  });
  await page.route('**/api/v1/clusters/enrollments/*', async (route, req) => {
    const code = decodeURIComponent(new URL(req.url()).pathname.split('/').pop() ?? '');
    if (req.method() === 'POST') {
      const body = req.postDataJSON() as { action: string; cluster?: string };
      state.decisions.push({ code, body });
      await route.fulfill({ json: { approved: body.action === 'approve', cluster: body.cluster } });
      return;
    }
    await route.fulfill({ json: { ...siteEnrollmentFixture(SMOKE_NOW), user_code: code } });
  });
  return state;
}
