import path from 'node:path';

import { expect, test } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';
import { restartedJobMetrics } from './fixtures/jobpages';
import { SMOKE_NOW } from './fixtures/clock';

// Multi-AP mode against mocked responses: the pages render, name the
// access point of every job, say which access point is behind, and
// submit to the caller's home access point or an alternate.

test.beforeEach(async ({ page }) => {
  await installApiFixtures(page, { multiAP: true });
});

function watchForErrors(page: import('@playwright/test').Page) {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(String(e)));
  page.on('console', (m) => {
    if (m.type() === 'error') errors.push(m.text());
  });
  return errors;
}

for (const path of ['/', '/jobs', '/archive', '/utilization', '/aps', '/submit', '/interactive']) {
  test(`multi-AP: renders ${path} without page errors`, async ({ page }) => {
    const errors = watchForErrors(page);
    const res = await page.goto(path);
    expect(res?.status(), `${path} should not 4xx/5xx`).toBeLessThan(400);
    await expect(page.locator('body')).toBeVisible();
    expect(errors, `${path} raised page errors`).toEqual([]);
  });
}

test('multi-AP: the jobs page shows both access points and the one behind', async ({ page }) => {
  await page.goto('/jobs');
  await expect(page.getByText('smoke-ap1-batch')).toBeVisible();
  await expect(page.getByText('smoke-ap2-batch')).toBeVisible();
  await expect(page.getByRole('cell', { name: 'ap2.smoke.example' })).toBeVisible();
  await expect(page.getByRole('status')).toContainText('ap2.smoke.example (stale, 6m52s behind)');
  await expect(page.getByText('+ Submit a batch')).toHaveCount(0);
  await expect(page.getByTitle(/Remove batch/)).toHaveCount(0);
});

test('multi-AP: the sidebar offers the pages multi-AP mode serves', async ({ page }) => {
  await page.goto('/jobs');
  await expect(page.getByRole('link', { name: 'Access Points' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Submit', exact: true })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Interactive', exact: true })).toBeVisible();
});

test('multi-AP: a terminal launches on the chosen access point', async ({ page }) => {
  const posted: string[] = [];
  await page.route('**/api/v1/interactive/terminal?schedd=*', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback();
    posted.push(route.request().url());
    await route.fulfill({
      status: 201,
      contentType: 'application/json',
      body: JSON.stringify({
        instance_id: 'abc',
        cluster_id: 8,
        proc_id: 0,
        job_id: '8.0@ap2.smoke.example',
        batch_name: 'htcondor-api-interactive-terminal-abc',
        schedd: 'ap2.smoke.example',
      }),
    });
  });
  await page.goto('/interactive');
  // One launcher per kind of interactive work, each naming where it goes.
  await expect(page.getByText('Will submit to')).toHaveCount(3);
  const select = page.getByRole('combobox', { name: 'Access point for the terminal' });
  await expect(select).toHaveValue('ap1.smoke.example');
  await select.selectOption('ap2.smoke.example');
  await page.getByRole('button', { name: 'Launch terminal' }).click();
  await expect.poll(() => posted.length).toBe(1);
  expect(new URL(posted[0]).searchParams.get('schedd')).toBe('ap2.smoke.example');
  await expect(page).toHaveURL(/\/interactive\/terminal\/8\.0(%40|@)ap2\.smoke\.example/);
});

test('multi-AP: the submit page names the access point and offers the alternates', async ({ page }) => {
  await page.goto('/submit');
  await expect(page.getByText('Will submit to')).toBeVisible();
  const select = page.getByRole('combobox', { name: 'Access point' });
  await expect(select).toHaveValue('ap1.smoke.example');
  await expect(select.locator('option')).toHaveText(['ap1.smoke.example (home)', 'ap2.smoke.example']);
  await select.selectOption('ap2.smoke.example');
  await expect(select).toHaveValue('ap2.smoke.example');
});

test('multi-AP: submitting sends the chosen access point and the job ids that come back', async ({ page }) => {
  const posted: string[] = [];
  await page.route('**/api/v1/jobs?schedd=*', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback();
    posted.push(route.request().url());
    await route.fulfill({
      status: 201,
      contentType: 'application/json',
      body: JSON.stringify({
        cluster_id: 7,
        job_ids: ['7.0@ap2.smoke.example'],
        schedd: 'ap2.smoke.example',
      }),
    });
  });
  await page.route('**/api/v1/templates', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        templates: [
          {
            id: 'smoke-true',
            name: 'Smoke true',
            columns: [],
            contents: 'executable = /bin/true\ntransfer_executable = false\n',
            source: 'builtin',
          },
        ],
      }),
    }),
  );
  await page.goto('/submit');
  await page.getByRole('combobox', { name: 'Access point' }).selectOption('ap2.smoke.example');
  // A template with no columns is submitted as copies: its one table
  // row is empty, which the manual table refuses.
  await page.getByRole('button', { name: 'Run N copies' }).click();
  const button = page.getByRole('button', { name: /^Submit batch/ });
  await expect(button).toBeEnabled();
  await button.click();
  await expect.poll(() => posted.length).toBe(1);
  expect(new URL(posted[0]).searchParams.get('schedd')).toBe('ap2.smoke.example');

  // Submitting no longer navigates: the draft has to survive so the user
  // can change it and send another, which is what this page is for. The
  // batch is offered in a separate tab instead.
  const dialog = page.getByRole('dialog');
  await expect(dialog).toBeVisible();
  await expect(dialog.getByText('Submitted 1 job')).toBeVisible();
  await expect(dialog.getByText(/ap2\.smoke\.example/)).toBeVisible();
  await expect(page).toHaveURL(/\/submit$/);

  // A multi-AP batch can span access points, so it has no page of its
  // own; the jobs listing filtered to the cluster is where it goes.
  const view = dialog.getByRole('link', { name: 'View batch' });
  await expect(view).toHaveAttribute('target', '_blank');
  const href = await view.getAttribute('href');
  expect(href).not.toBeNull();
  expect(new URL(href as string, page.url()).searchParams.get('constraint')).toBe('ClusterId == 7');

  // "Submit more" closes it and leaves the page exactly as it was.
  await dialog.getByRole('button', { name: 'Submit more' }).click();
  await expect(page.getByRole('dialog')).toBeHidden();
  await expect(page).toHaveURL(/\/submit$/);
  await expect(page.getByRole('button', { name: /^Submit batch/ })).toBeEnabled();
});

test('multi-AP: the access points page marks where the caller may submit', async ({ page }) => {
  await page.goto('/aps');
  await expect(page.getByText('your home')).toBeVisible();
  await expect(page.getByText('you may submit')).toBeVisible();
});

test('multi-AP: the archive names the access point and links the complete id', async ({ page }) => {
  await page.goto('/archive');
  const link = page.getByRole('link', { name: '39.0@ap1.smoke.example' });
  await expect(link).toBeVisible();
  await expect(link).toHaveAttribute('href', '/archive/39.0%40ap1.smoke.example');
});

test('multi-AP: the job page plots resource usage for the job on its access point', async ({ page }) => {
  const errors = watchForErrors(page);
  const id = '9301.0@ap2.smoke.example';
  // The job page's document: the export's placeholder, as the Go server
  // answers it.
  const placeholder = path.join(__dirname, '..', 'out', 'jobs', '_.html');
  await page.route(
    (url) => decodeURIComponent(url.pathname) === `/jobs/${id}`,
    async (r) => {
      if (r.request().resourceType() !== 'document') return r.fallback();
      await r.fulfill({ path: placeholder, contentType: 'text/html; charset=utf-8' });
    },
  );
  await page.route(
    (url) => decodeURIComponent(url.pathname) === `/api/v1/jobs/${id}`,
    (r) =>
      r.fulfill({
        json: {
          schedd: 'ap2.smoke.example',
          cluster: 9301,
          proc: 0,
          job_id: id,
          archived: false,
          source: 'hub',
          ClusterId: 9301,
          ProcId: 0,
          Owner: 'e2e',
          JobStatus: 2,
          QDate: SMOKE_NOW - 7200,
          RequestMemory: 10987,
          RequestCpus: 4,
          Cmd: '/bin/smoke',
        },
      }),
  );
  const asked: URLSearchParams[] = [];
  await page.route('**/api/v1/metrics/job_metrics?**', (r) => {
    asked.push(new URL(r.request().url()).searchParams);
    return r.fulfill({
      json: {
        ...restartedJobMetrics(),
        job: { schedd: 'ap2.smoke.example', cluster: 9301, proc: 0, job_id: id },
        sources: { aps: 2, fresh: 2, degraded: [] },
      },
    });
  });
  await page.goto(`/jobs/${id}`);
  await expect(page.getByRole('heading', { name: 'Resource usage' })).toBeVisible();
  await expect(page.getByRole('img', { name: /^Memory over time/ })).toBeVisible();
  // The samples are asked for by the complete id, with no cluster.proc
  // clause that would match another access point's 9301.0.
  expect(asked.length).toBeGreaterThan(0);
  for (const q of asked) {
    expect(q.get('job_id')).toBe(id);
    expect(q.get('constraint') ?? '').not.toMatch(/ClusterId|ProcId/);
  }
  expect(errors).toEqual([]);
});

// openJobPage serves the export's placeholder for a job page and the one
// job's ad, as the Go server would, and records every API request the
// page makes. It opens the job's URL, or with via opens that page and
// follows its link to the job.
async function openJobPage(
  page: import('@playwright/test').Page,
  kind: 'jobs' | 'archive',
  id: string,
  ad: Record<string, unknown>,
  via?: string,
) {
  const placeholder = path.join(__dirname, '..', 'out', kind, '_.html');
  await page.route(
    (url) => decodeURIComponent(url.pathname) === `/${kind}/${id}`,
    async (r) => {
      if (r.request().resourceType() !== 'document') return r.fallback();
      await r.fulfill({ path: placeholder, contentType: 'text/html; charset=utf-8' });
    },
  );
  await page.route(
    (url) => decodeURIComponent(url.pathname) === `/api/v1/jobs/${id}`,
    (r) => (r.request().method() === 'GET' ? r.fulfill({ json: ad }) : r.fallback()),
  );
  await page.route('**/api/v1/metrics/job_metrics?**', (r) =>
    r.fulfill({ json: { enabled: false, table: 'job_metrics', sources: { aps: 2, fresh: 2, degraded: [] } } }),
  );
  const requested: URL[] = [];
  page.on('request', (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith('/api/v1/')) requested.push(u);
  });
  if (via) {
    await page.goto(via);
    await page.getByRole('link', { name: id }).click();
    await expect(page).toHaveURL(`/${kind}/${encodeURIComponent(id)}`);
  } else {
    await page.goto(`/${kind}/${encodeURIComponent(id)}`);
  }
  return requested;
}

// The routes a multi-AP server refuses that a job page would otherwise
// call. /api/v1/chat/info is served, and says chat is off.
function refusedJobPageCalls(requested: URL[]): string[] {
  return requested
    .map((u) => u.pathname)
    .filter((p) =>
      /\/(similar|runtime-estimate)$|^\/api\/v1\/utilization\/for-job\/|^\/api\/v1\/jobs\/epochs$|^\/api\/v1\/chat(\/(?!info$)|$)/.test(p),
    );
}

test('multi-AP: the job page acts on the job by its complete id', async ({ page }) => {
  const errors = watchForErrors(page);
  const id = '9302.0@ap2.smoke.example';
  const encoded = '9302.0%40ap2.smoke.example';
  const released: string[] = [];
  await page.route('**/api/v1/jobs/*/release', (r) => {
    if (r.request().method() !== 'POST') return r.fallback();
    released.push(new URL(r.request().url()).pathname);
    return r.fulfill({ json: { success: true } });
  });
  const requested = await openJobPage(page, 'jobs', id, {
    schedd: 'ap2.smoke.example',
    cluster: 9302,
    proc: 0,
    job_id: id,
    archived: false,
    source: 'hub',
    ClusterId: 9302,
    ProcId: 0,
    Owner: 'e2e',
    JobStatus: 5,
    HoldReason: 'held by e2e',
    JobUniverse: 5,
    JobStartDate: SMOKE_NOW - 3600,
    QDate: SMOKE_NOW - 7200,
    Cmd: '/bin/smoke',
  });

  await expect(page.getByText('Access point', { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: `Remove job ${id}` })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Hold', exact: true })).toHaveCount(0);
  await page.getByRole('button', { name: 'Release', exact: true }).click();
  await expect.poll(() => released).toEqual([`/api/v1/jobs/${encoded}/release`]);

  // The panels whose routes multi-AP mode serves.
  for (const heading of ['Output Files', 'Job Log', 'Job Details']) {
    await expect(page.getByRole('heading', { name: heading })).toBeVisible();
  }
  await expect(page.getByText('Match Analysis', { exact: true })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Download as tar' })).toHaveAttribute(
    'href',
    `/api/v1/jobs/${encoded}/output`,
  );
  const batch = page.getByTestId('job-related').getByRole('link', { name: 'Batch 9302' });
  expect(new URL((await batch.getAttribute('href')) as string, page.url()).searchParams.get('schedd')).toBe(
    'ap2.smoke.example',
  );
  // And not the ones it refuses.
  await expect(page.getByRole('button', { name: 'Similar jobs' })).toHaveCount(0);
  expect(refusedJobPageCalls(requested)).toEqual([]);
  expect(errors).toEqual([]);
});

test('multi-AP: an archived job, opened from the archive, is analysed from history by its complete id', async ({ page }) => {
  const errors = watchForErrors(page);
  const id = '39.0@ap1.smoke.example';
  const analysed: URL[] = [];
  await page.route('**/api/v1/jobs/*/match-analysis?**', (r) => {
    analysed.push(new URL(r.request().url()));
    return r.fulfill({
      json: {
        job_id: id,
        requirements: 'true',
        result: { total_slots: 0, full_matches: 0, narrowing_predicate_index: -1, predicates: [] },
      },
    });
  });
  const requested = await openJobPage(page, 'archive', id, {
    schedd: 'ap1.smoke.example',
    cluster: 39,
    proc: 0,
    job_id: id,
    archived: true,
    ClusterId: 39,
    ProcId: 0,
    Owner: 'e2e',
    JobStatus: 4,
    ExitCode: 0,
    CompletionDate: SMOKE_NOW - 600,
    Cmd: '/bin/smoke',
  }, '/archive');

  await expect(page.getByText('Access point', { exact: true })).toBeVisible();
  await page.getByText('Match against current pool').click();
  await page.getByRole('button', { name: 'Run analysis' }).click();
  await expect.poll(() => analysed.length).toBe(1);
  expect(analysed[0].pathname).toBe('/api/v1/jobs/39.0%40ap1.smoke.example/match-analysis');
  expect(analysed[0].searchParams.get('source')).toBe('archive');

  await expect(page.getByRole('button', { name: /^Remove job/ })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Similar jobs' })).toHaveCount(0);
  expect(refusedJobPageCalls(requested)).toEqual([]);
  expect(errors).toEqual([]);
});
