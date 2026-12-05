import { expect, test, type Page } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';
import { installAnnexFixtures } from './fixtures/annexes';

// The Annexes page against mocked responses: the clusters in each state,
// a launch that sends what the form shows with an Idempotency-Key, a
// TACC account lookup and a TACC launch with its options, and the
// approval of an agent's code on /annexes/approve from the link it
// prints, and an annex's customization changed and saved.
//
// ANNEX_SCREENSHOTS=<dir> saves a picture of each state there.

function watchForErrors(page: Page) {
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(String(e)));
  page.on('console', (m) => {
    if (m.type() === 'error') errors.push(m.text());
  });
  return errors;
}

async function shoot(page: Page, name: string) {
  const dir = process.env.ANNEX_SCREENSHOTS;
  if (dir) await page.screenshot({ path: `${dir}/${name}.png`, fullPage: true });
}

test.beforeEach(async ({ page }) => {
  await installApiFixtures(page);
});

test('annexes: clusters, then a launch whose glideins are listed', async ({ page }) => {
  const errors = watchForErrors(page);
  const state = await installAnnexFixtures(page);

  await page.goto('/annexes');
  await expect(page.getByRole('heading', { name: 'Annexes', level: 1 })).toBeVisible();
  // Offered in the navigation because the session says so.
  await expect(page.getByRole('link', { name: 'Annexes' })).toBeVisible();

  const anvil = page.getByTestId('cluster-agent:anvil');
  await expect(anvil.getByText('Ready')).toBeVisible();
  const delta = page.getByTestId('cluster-agent:delta');
  await expect(delta).toContainText('curl -fsSL https://ap.smoke.example/agent/install.sh | sh');
  const stampede = page.getByTestId('cluster-tapis:stampede3');
  await expect(stampede.getByRole('link', { name: 'Connect TACC' })).toHaveAttribute(
    'href',
    '/api/v1/connect/site:tacc',
  );
  await expect(page.getByTestId('annex-1230.0')).toContainText('Disk quota exceeded');
  await expect(page.getByTestId('annex-1234.0')).toContainText('Joined as a345.anvil.rcac.purdue.edu');
  await expect(page.getByTestId('annex-test')).toContainText('Ran on a345.anvil.rcac.purdue.edu');
  await shoot(page, 'annexes');

  const form = page.getByRole('form', { name: 'Launch an annex' });
  await form.getByLabel('Queue').selectOption('debug');
  // Over the queue's limit: caught here, nothing sent.
  await form.getByLabel('Glideins').fill('3');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByText('Glideins on debug: a whole number from 1 to 2.')).toBeVisible();
  expect(state.launches).toHaveLength(0);

  await form.getByLabel('Glideins').fill('2');
  await form.getByLabel('Allocation').selectOption('xyz789');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByRole('status')).toContainText('Launched 2 glideins of annex anvil-e2e on anvil');

  expect(state.launches).toHaveLength(1);
  expect(state.launches[0].body).toMatchObject({
    cluster: 'agent:anvil',
    queue: 'debug',
    nodes: 2,
    hours: 2,
    project: 'xyz789',
    annex_name: 'anvil-e2e',
  });
  expect(state.launches[0].key).toMatch(/^annex-/);

  await expect(page.getByTestId('annex-1250.0')).toContainText('Submitting to anvil');
  await expect(page.getByTestId('annex-1250.1')).toBeVisible();
  await shoot(page, 'annexes-launched');

  expect(errors).toEqual([]);
});

test('annexes: a TACC account looked up, then a launch on one of its allocations', async ({ page }) => {
  const errors = watchForErrors(page);
  const state = await installAnnexFixtures(page);

  await page.goto('/annexes');
  const vista = page.getByTestId('tacc-account-vista');
  await expect(vista).toContainText('TG-ABC123456 — 1234.5 SUs, expires 2027-06-30');
  await expect(vista).toContainText('$SCRATCH /scratch/01234/e2e');
  await vista.getByRole('button', { name: 'Look up again' }).click();
  await expect(vista).toContainText('Looking up your allocations on Vista');
  expect(state.lookups).toEqual([{ cluster: 'tapis:vista', connector: 'site:tacc' }]);
  await shoot(page, 'annexes-tacc-lookup');

  const form = page.getByRole('form', { name: 'Launch an annex' });
  await form.getByLabel('Cluster').selectOption('tapis:vista');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByText('Choose the allocation to charge.')).toBeVisible();
  expect(state.launches).toHaveLength(0);

  await form.getByLabel('Allocation').selectOption('CDA24001');
  await form.getByText('More options').click();
  await form.getByLabel('$SCRATCH directory').fill('/scratch/09876/e2e');
  await shoot(page, 'annexes-tacc-options');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByRole('status')).toContainText('Launched 1 glidein of annex vista-e2e on vista');
  expect(state.launches[0].body).toMatchObject({
    cluster: 'tapis:vista',
    connector: 'site:tacc',
    queue: 'gh',
    project: 'CDA24001',
    scratch: '/scratch/09876/e2e',
  });
  expect(state.launches[0].body.tapis_system).toBeUndefined();

  expect(errors).toEqual([]);
});

test('annexes: GPUs per glidein on a queue with GPUs', async ({ page }) => {
  const errors = watchForErrors(page);
  const state = await installAnnexFixtures(page);

  await page.goto('/annexes');
  const form = page.getByRole('form', { name: 'Launch an annex' });
  await expect(form.getByLabel('Queue')).toHaveValue('shared');
  await expect(form.getByLabel('GPUs per glidein')).toHaveCount(0);

  await form.getByLabel('Queue').selectOption('gpu');
  const gpus = form.getByLabel('GPUs per glidein');
  await expect(gpus).toBeVisible();
  await expect(form).toContainText('At most 4 GPUs (a100).');
  await gpus.fill('5');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByText('GPUs per glidein on gpu: a whole number from 0 to 4.')).toBeVisible();
  expect(state.launches).toHaveLength(0);

  await gpus.fill('2');
  await form.getByRole('button', { name: 'Launch' }).click();
  await expect(form.getByRole('status')).toContainText('Launched 1 glidein with 2 GPUs each of annex anvil-e2e on anvil');
  expect(state.launches).toHaveLength(1);
  expect(state.launches[0].body).toMatchObject({ cluster: 'agent:anvil', queue: 'gpu', gpus: 2 });
  await shoot(page, 'annexes-gpus');

  expect(errors).toEqual([]);
});

test('annexes: the link an agent prints opens its approval, which returns to the page', async ({ page }) => {
  const errors = watchForErrors(page);
  const state = await installAnnexFixtures(page);

  await page.goto('/annexes/approve?user_code=BCDF-GHJK');
  const approve = page.getByRole('form', { name: 'Approve the agent' });
  await expect(approve).toContainText('login05.expanse.sdsc.edu');
  await expect(approve).toContainText('BCDF-GHJK');
  await expect(approve.getByLabel(/Cluster name/)).toHaveValue('expanse');
  await shoot(page, 'annexes-approve');

  await approve.getByRole('button', { name: 'Approve' }).click();
  // Back on the page, which says what happened and drops the query.
  await expect(page.getByRole('heading', { name: 'Annexes', level: 1 })).toBeVisible();
  await expect(page.getByText('Cluster expanse added.', { exact: false })).toBeVisible();
  expect(state.decisions).toEqual([{ code: 'BCDF-GHJK', body: { action: 'approve', cluster: 'expanse' } }]);
  await expect(page).toHaveURL(/\/annexes$/);

  expect(errors).toEqual([]);
});

test('annexes: an annex customized from the list', async ({ page }) => {
  const errors = watchForErrors(page);
  const state = await installAnnexFixtures(page);

  await page.goto('/annexes');
  // The launch form shows what is saved for the annex it would launch.
  const form = page.getByRole('form', { name: 'Launch an annex' });
  await expect(form).toContainText('Customize (saved for anvil-e2e: 1 job attribute, extra batch options)');

  const row = page.getByTestId('customize-anvil-e2e');
  await row.getByRole('button', { name: 'Customize annex anvil-e2e' }).click();
  const editor = row.getByRole('form', { name: 'Customize annex anvil-e2e' });
  const attrs = editor.getByLabel('Glidein job attributes');
  await expect(attrs).toHaveValue('ProjectName = "PATh-Smoke"');
  await expect(editor.getByLabel('Extra sbatch options')).toHaveValue('--qos=high');
  await attrs.fill('ProjectName = "PATh-Thing"');
  await editor.getByRole('button', { name: 'Save' }).click();
  await expect(editor.getByRole('status')).toContainText(/^Saved; \d+ queued glideins? updated\./);
  await shoot(page, 'annexes-customize');

  expect(state.customizations).toEqual([
    {
      cluster: 'agent:anvil',
      annex: 'anvil-e2e',
      body: { job_attributes: { ProjectName: '"PATh-Thing"' }, batch_args: '--qos=high', execute_config: '' },
    },
  ]);
  expect(errors).toEqual([]);
});
