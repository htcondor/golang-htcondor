import type { Page, Request } from '@playwright/test';
import type {
  AnnexAccountRequest,
  AnnexClusterList,
  AnnexCustomization,
  AnnexCustomize,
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
// shows as running on its cluster from then on. Annex anvil-e2e has a
// saved customization; a save replaces it and says how many of the
// annex's queued nodes took it.
//
// The cluster list carries a version, bumped on each change; a request
// that names it with a wait is held until the next change, or a few
// seconds at most, as the server holds it until the list changes.

export const annexSession: Session = {
  ...sessionFixture,
  annexes: true,
  site_agent_install_url: 'https://ap.smoke.example/agent/install.sh',
};

export interface AnnexFixtureState {
  launches: { body: AnnexLaunchRequest; key: string | null }[];
  decisions: { code: string; body: unknown }[];
  lookups: AnnexAccountRequest[];
  customizations: { cluster: string; annex: string; body: AnnexCustomize }[];
}

export async function installAnnexFixtures(page: Page): Promise<AnnexFixtureState> {
  const state: AnnexFixtureState = { launches: [], decisions: [], lookups: [], customizations: [] };
  const saved = new Map<string, AnnexCustomization>([
    [
      'agent:anvil anvil-e2e',
      {
        cluster: 'agent:anvil',
        annex_name: 'anvil-e2e',
        job_attributes: { ProjectName: '"PATh-Smoke"' },
        batch_args: '--qos=high',
        execute_config: '',
        updated_at: new Date(SMOKE_NOW * 1000).toISOString(),
      },
    ],
  ]);
  const clusters: AnnexClusterList = annexClustersFixture(SMOKE_NOW);
  const glideins: AnnexGlidein[] = annexGlideinsFixture(SMOKE_NOW).glideins;
  let nextCluster = 1250;

  await page.route('**/api/v1/auth/me', (route) => route.fulfill({ json: annexSession }));
  let version = 1;
  const waiters: (() => void)[] = [];
  const changed = () => {
    version++;
    for (const wake of waiters.splice(0)) wake();
  };
  await page.route(
    (url) => url.pathname === '/api/v1/annexes/clusters',
    async (route, req: Request) => {
      const q = new URL(req.url()).searchParams;
      if (q.get('wait') && q.get('after') === String(version)) {
        await new Promise<void>((resolve) => {
          const timer = setTimeout(resolve, 3_000);
          waiters.push(() => {
            clearTimeout(timer);
            resolve();
          });
        });
      }
      // The page may have gone, and its request with it.
      await route.fulfill({ json: { ...clusters, version: String(version) } }).catch(() => {});
    },
  );
  await page.route('**/api/v1/annexes/account', async (route, req: Request) => {
    const body = req.postDataJSON() as AnnexAccountRequest;
    state.lookups.push(body);
    const lookup = { ...annexLookupFixture(SMOKE_NOW), cluster: body.cluster };
    const c = clusters.clusters.find((x) => x.id === body.cluster);
    if (c?.tapis) c.tapis.account_lookup = lookup;
    changed();
    await route.fulfill({ status: 201, json: lookup });
  });
  await page.route('**/api/v1/annexes/test', (route) => route.fulfill({ json: annexTestFixture }));
  await page.route(
    (url) => url.pathname === '/api/v1/annexes/customize',
    async (route, req: Request) => {
      const q = new URL(req.url()).searchParams;
      const cluster = q.get('cluster') ?? '';
      const annex = q.get('annex') || `${cluster.replace(/^(agent|tapis):/, '')}-e2e`;
      const key = `${cluster} ${annex}`;
      if (req.method() !== 'PUT') {
        await route.fulfill({
          json: saved.get(key) ?? { cluster, annex_name: annex, job_attributes: {}, batch_args: '', execute_config: '' },
        });
        return;
      }
      const body = req.postDataJSON() as AnnexCustomize;
      state.customizations.push({ cluster, annex, body });
      const c: AnnexCustomization = {
        cluster,
        annex_name: annex,
        job_attributes: body.job_attributes ?? {},
        batch_args: body.batch_args ?? '',
        execute_config: body.execute_config ?? '',
        updated_at: new Date(SMOKE_NOW * 1000).toISOString(),
      };
      saved.set(key, c);
      const queued = glideins.filter((g) => g.cluster === cluster && g.annex_name === annex && g.job_status === 1).length;
      await route.fulfill({ json: { ...c, queued_updated: queued, note: 'Glideins already running keep what they started with.' } });
    },
  );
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
