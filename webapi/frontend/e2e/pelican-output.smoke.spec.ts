import { expect, test, type Page } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';
import { archivedRestartedJob, openArchivedRestartedJob, openQueuedJob, runningNoGpuJob } from './fixtures/jobpages';

// A job that wrote its output files under a Pelican prefix lists them on
// its page, with a download for each and a zip of them all. Only the
// access point's data API is stood in for.

const ROOT = '/chtc/staging/e2e';
const OUT = `${ROOT}/runs/out1/9302.0`;
const DEST = `pelican://osg-htc.org${OUT}/`;

function entry(path: string, collection = false, size = 2048) {
  return {
    name: path.slice(path.lastIndexOf('/') + 1),
    path,
    url: `pelican://osg-htc.org${encodeURI(path)}`,
    collection,
    size: collection ? 0 : size,
    modified: '2026-12-01T00:00:00Z',
  };
}

const TREE: Record<string, ReturnType<typeof entry>[]> = {
  [OUT]: [entry(`${OUT}/result.txt`, false, 1536), entry(`${OUT}/plots`, true), entry(`${OUT}/a b.csv`)],
  [`${OUT}/plots`]: [entry(`${OUT}/plots/fig1.png`, false, 3 * 1024 * 1024)],
};

async function installDataSource(
  page: Page,
  opts: { connected?: boolean; missing?: boolean; deadGrant?: boolean; root?: string } = {},
) {
  const asked: string[] = [];
  await page.route('**/api/v1/data', (route) =>
    route.fulfill({
      json: [
        {
          name: 'chtc',
          federation: 'osg-htc.org',
          root: opts.root ?? ROOT,
          list: '/api/v1/data/chtc/list',
          connector: 'site:chtc',
          connected: opts.connected ?? true,
          ...(opts.connected === false ? { connect: 'https://ap.example/api/v1/connect/site:chtc' } : {}),
        },
      ],
    }),
  );
  await page.route('**/api/v1/data/chtc/list?**', (route) => {
    const path = new URL(route.request().url()).searchParams.get('path') ?? '';
    asked.push(path);
    if (opts.deadGrant) {
      return route.fulfill({
        status: 403,
        json: { error: 'Forbidden', message: 'connect again', needs_consent: true, connect_url: 'https://ap.example/reconnect' },
      });
    }
    if (opts.missing || !TREE[path]) {
      return route.fulfill({ status: 404, json: { error: 'Not Found', message: `${path} does not exist in osg-htc.org` } });
    }
    return route.fulfill({ json: { source: 'chtc', path, entries: TREE[path] } });
  });
  return asked;
}

const job = (status: number) => ({ ...runningNoGpuJob, JobStatus: status, OutputDestination: DEST });

test.beforeEach(async ({ page }) => {
  await installApiFixtures(page);
});

test('a job writing under a Pelican prefix lists its files with a download for each', async ({ page }) => {
  const asked = await installDataSource(page);
  await openQueuedJob(page, job(4));

  const panel = page.getByTestId('pelican-output');
  await expect(panel.getByText(DEST, { exact: true })).toBeVisible();
  const rows = panel.getByTestId('pelican-output-entry');
  await expect(rows).toHaveCount(3);
  // Collections first, then by name.
  await expect(rows.nth(0)).toContainText('plots/');
  await expect(rows.nth(1)).toContainText('a b.csv');
  await expect(rows.nth(2)).toContainText('result.txt');
  await expect(rows.nth(2)).toContainText('1.5 KiB');
  await expect(rows.nth(2).getByRole('link', { name: 'Download' })).toHaveAttribute(
    'href',
    `/api/v1/data/chtc/object?path=${encodeURIComponent(`${OUT}/result.txt`)}`,
  );
  await expect(rows.nth(0).getByRole('link', { name: 'Download' })).toHaveCount(0);
  await expect(panel.getByTestId('pelican-output-zip')).toHaveAttribute(
    'href',
    `/api/v1/data/chtc/archive?path=${encodeURIComponent(OUT)}`,
  );
  await expect(panel.getByTestId('pelican-output-targz')).toHaveAttribute(
    'href',
    `/api/v1/data/chtc/archive?path=${encodeURIComponent(OUT)}&format=tar.gz`,
  );
  expect(asked).toEqual([OUT]);

  // Into a collection and back out.
  await rows.nth(0).getByRole('button', { name: 'plots/' }).click();
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText('fig1.png');
  await expect(rows.first()).toContainText('3.0 MiB');
  await expect(panel.getByTestId('pelican-output-zip')).toHaveAttribute(
    'href',
    `/api/v1/data/chtc/archive?path=${encodeURIComponent(`${OUT}/plots`)}`,
  );
  await panel.getByRole('navigation', { name: 'Prefix' }).getByRole('button', { name: '9302.0' }).click();
  await expect(rows).toHaveCount(3);
});

test('a running job whose prefix has nothing yet says it will', async ({ page }) => {
  await installDataSource(page, { missing: true });
  await openQueuedJob(page, job(2));
  await expect(page.getByTestId('pelican-output-empty')).toHaveText(
    'Nothing is under this prefix yet. The job writes its output files here when it finishes.',
  );
  await expect(page.getByTestId('pelican-output-zip')).toHaveCount(0);
});

test('an account not yet connected is asked for, and nothing is listed', async ({ page }) => {
  const asked = await installDataSource(page, { connected: false });
  await openQueuedJob(page, job(4));
  const notice = page.getByTestId('pelican-output-connect');
  await expect(notice).toContainText('does not have yet');
  await expect(notice.getByRole('link', { name: 'Authorize it' })).toHaveAttribute(
    'href',
    'https://ap.example/api/v1/connect/site:chtc',
  );
  expect(asked).toEqual([]);
});

test('a grant that has to be connected again says so', async ({ page }) => {
  await installDataSource(page, { deadGrant: true });
  await openQueuedJob(page, job(4));
  const notice = page.getByTestId('pelican-output-connect');
  await expect(notice).toContainText('no longer valid');
  await expect(notice.getByRole('link', { name: 'Authorize it' })).toHaveAttribute('href', 'https://ap.example/reconnect');
});

test('a prefix no data source reads is named, not listed', async ({ page }) => {
  const asked = await installDataSource(page, { root: '/chtc/staging/someone-else' });
  await openQueuedJob(page, job(4));
  await expect(page.getByTestId('pelican-output-unreadable')).toBeVisible();
  await expect(page.getByTestId('pelican-output').getByText(DEST, { exact: true })).toBeVisible();
  expect(asked).toEqual([]);
});

test('a job with no Pelican output_destination has no panel', async ({ page }) => {
  await installDataSource(page);
  await openQueuedJob(page, { ...runningNoGpuJob, JobStatus: 4 });
  await expect(page.getByRole('heading', { name: 'Output Files', exact: true })).toBeVisible();
  await expect(page.getByTestId('pelican-output')).toHaveCount(0);
});

test('a job that has left the queue still lists what it wrote', async ({ page }) => {
  const out = '/chtc/staging/e2e/runs/out1/9301.0';
  TREE[out] = [entry(`${out}/result.txt`)];
  await installDataSource(page);
  await openArchivedRestartedJob(page, { ...archivedRestartedJob, OutputDestination: `pelican://osg-htc.org${out}/` });
  const rows = page.getByTestId('pelican-output').getByTestId('pelican-output-entry');
  await expect(rows).toHaveCount(1);
  await expect(rows.first().getByRole('link', { name: 'Download' })).toHaveAttribute(
    'href',
    `/api/v1/data/chtc/object?path=${encodeURIComponent(`${out}/result.txt`)}`,
  );
});
