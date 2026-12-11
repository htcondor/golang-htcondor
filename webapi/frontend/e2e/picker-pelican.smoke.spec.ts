import { expect, test, type Page } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';

// Picking a job's input out of a Pelican federation's public data.
//
// The chooser is the real one: Pelican's ObjectPicker, loaded when the
// button is pressed, drawn with MUI in a dialog of the page's own. Only
// the access point's data API is stood in for.

const ROOT = '/ospool/uc-shared/public';
const PREFIX = 'pelican://osg-htc.org';

function entry(path: string, collection = false) {
  return {
    name: path.slice(path.lastIndexOf('/') + 1),
    path,
    url: `${PREFIX}${encodeURI(path)}`,
    collection,
    size: collection ? 0 : 1234,
    modified: '2026-12-01T00:00:00Z',
  };
}

// As GET /api/v1/data/{source}/list returns them: what each collection holds.
const TREE: Record<string, ReturnType<typeof entry>[]> = {
  [ROOT]: [entry(`${ROOT}/a.csv`), entry(`${ROOT}/b.csv`), entry(`${ROOT}/runs`, true), entry(`${ROOT}/bad dir`, true)],
  [`${ROOT}/runs`]: [entry(`${ROOT}/runs/1.out`)],
  [`${ROOT}/bad dir`]: [entry(`${ROOT}/bad dir/c.csv`)],
};

/** Install one public chooser; returns the paths it was asked to list. */
async function installPublicChooser(
  page: Page,
  opts: {
    refuse?: Record<string, { status: number; message: string }>;
    /** List with the caller's token from this connector, connected or not. */
    connector?: { id: string; connected: boolean };
    /** Refuse every listing: the connector's grant has to be connected again. */
    deadGrant?: boolean;
  } = {},
) {
  const asked: string[] = [];
  await page.route('**/api/v1/pickers', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          name: 'osdf',
          provider: 'pelican',
          connector: opts.connector?.id ?? '',
          service: '',
          method: '',
          script: '',
          source: 'osdf',
          list: '/api/v1/data/osdf/list',
          root: ROOT,
          reference_prefix: PREFIX,
        },
      ]),
    }),
  );
  await page.route('**/api/v1/data', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          name: 'osdf',
          federation: 'osg-htc.org',
          root: ROOT,
          list: '/api/v1/data/osdf/list',
          ...(opts.connector
            ? {
                connector: opts.connector.id,
                connected: opts.connector.connected,
                ...(opts.connector.connected
                  ? {}
                  : { connect: `https://ap.example/api/v1/connect/${opts.connector.id}` }),
              }
            : {}),
        },
      ]),
    }),
  );
  await page.route('**/api/v1/data/osdf/list?**', (route) => {
    const path = new URL(route.request().url()).searchParams.get('path') ?? '';
    asked.push(path);
    if (opts.deadGrant && opts.connector) {
      return route.fulfill({
        status: 403,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'Forbidden',
          message: `your ${opts.connector.id} account has to be connected again`,
          code: 403,
          connector: opts.connector.id,
          connect_url: `/api/v1/connect/${opts.connector.id}`,
          needs_consent: true,
        }),
      });
    }
    const refused = opts.refuse?.[path];
    if (refused) {
      return route.fulfill({
        status: refused.status,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'Forbidden', message: refused.message, code: refused.status }),
      });
    }
    const listing = TREE[path];
    return route.fulfill({
      status: listing ? 200 : 404,
      contentType: 'application/json',
      body: JSON.stringify(
        listing ? { source: 'osdf', path, entries: listing } : { error: 'Not Found', message: `${path} does not exist` },
      ),
    });
  });
  return asked;
}

async function openSubmit(page: Page) {
  await page.goto('/submit');
  await expect(page.getByTestId('picker-open-osdf')).toBeVisible();
}

const dialog = (page: Page) => page.getByTestId('public-chooser');

test.describe('a public chooser', () => {
  test.beforeEach(async ({ page }) => {
    await installApiFixtures(page);
  });

  test('picks files from two collections into references', async ({ page }) => {
    const asked = await installPublicChooser(page);
    await openSubmit(page);
    await expect(page.getByTestId('picker-open-osdf')).toHaveText('Add from Pelican…');

    // The component library is loaded with the chooser, not with the page.
    expect(await page.locator('style[data-emotion]').count()).toBe(0);
    await page.getByTestId('picker-open-osdf').click();
    await expect(dialog(page)).toBeVisible();
    await expect(page.getByTestId('picker-open-osdf')).toHaveText('Choosing…');

    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` }).check();
    await dialog(page).getByText('/runs').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/runs/1.out` }).check();
    await expect(dialog(page)).toContainText('2 selected');
    await dialog(page).getByRole('button', { name: 'Add' }).click();

    await expect(dialog(page)).toHaveCount(0);
    const chosen = page.getByTestId('picker-chosen');
    await expect(chosen).toContainText(`${PREFIX}${ROOT}/a.csv`);
    await expect(chosen).toContainText(`${PREFIX}${ROOT}/runs/1.out`);
    expect(asked).toEqual([ROOT, `${ROOT}/runs`]);
  });

  test('cancelling, by button or Escape, leaves nothing behind', async ({ page }) => {
    await installPublicChooser(page);
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` }).check();
    await dialog(page).getByRole('button', { name: 'Cancel' }).click();
    await expect(dialog(page)).toHaveCount(0);

    await page.getByTestId('picker-open-osdf').click();
    await expect(dialog(page)).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(dialog(page)).toHaveCount(0);

    await expect(page.getByTestId('picker-chosen')).toHaveCount(0);
    await expect(page.getByTestId('picker-open-osdf')).toBeEnabled();
  });

  test("a collection that cannot be listed says why, and Retry asks again", async ({ page }) => {
    const asked = await installPublicChooser(page, {
      refuse: { [`${ROOT}/runs`]: { status: 403, message: `${ROOT}/runs is not public` } },
    });
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();
    await dialog(page).getByText('/runs').click();
    await expect(dialog(page)).toContainText(`${ROOT}/runs is not public`);
    await dialog(page).getByRole('button', { name: 'Retry' }).click();
    await expect(dialog(page)).toContainText(`${ROOT}/runs is not public`);
    expect(asked.filter((p) => p === `${ROOT}/runs`)).toHaveLength(2);
  });

  test('an object under a prefix the submit file cannot name is refused by path', async ({ page }) => {
    await installPublicChooser(page);
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` }).check();
    await dialog(page).getByText('/bad dir').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/bad dir/c.csv` }).check();
    await dialog(page).getByRole('button', { name: 'Add' }).click();

    await expect(page.getByTestId('picker-refused')).toContainText(
      `${ROOT}/bad dir/c.csv is under bad dir/, which has a space`,
    );
    await expect(page.getByTestId('picker-chosen')).toContainText(`${PREFIX}${ROOT}/a.csv`);
    await expect(page.getByTestId('picker-chosen')).not.toContainText('c.csv');
  });

  // A source listed with the caller's own token: without one, the page
  // offers to connect it rather than opening a chooser that cannot list.
  test('a source whose account is not connected offers to connect it', async ({ page }) => {
    const asked = await installPublicChooser(page, { connector: { id: 'site:chtc', connected: false } });
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();

    const notice = page.getByTestId('picker-needs-connect');
    await expect(notice).toContainText('no chtc authorization from you yet');
    await expect(notice.getByRole('link', { name: 'Authorize it' })).toHaveAttribute(
      'href',
      'https://ap.example/api/v1/connect/site:chtc',
    );
    await expect(dialog(page)).toHaveCount(0);
    expect(asked).toEqual([]);
  });

  // The assistant cannot see the page: it is told which files were
  // picked, and a row tool that would throw them away is refused.
  test('the assistant is told the picked files and cannot replace them', async ({ page }) => {
    await installPublicChooser(page);
    const bodies: { page_context?: string; messages?: unknown[] }[] = [];
    await page.route('**/api/v1/chat', (route) => {
      const body = route.request().postDataJSON();
      bodies.push(body);
      const chunks =
        bodies.length === 1
          ? [
              { type: 'start' },
              { type: 'start-step' },
              { type: 'tool-input-start', toolCallId: 'tu_1', toolName: 'set_table_rows' },
              {
                type: 'tool-input-available',
                toolCallId: 'tu_1',
                toolName: 'set_table_rows',
                input: { rows: [['a.csv']] },
              },
              { type: 'finish-step' },
              { type: 'finish' },
            ]
          : [
              { type: 'start' },
              { type: 'start-step' },
              { type: 'text-start', id: 't1' },
              { type: 'text-delta', id: 't1', delta: 'Left the table alone.' },
              { type: 'text-end', id: 't1' },
              { type: 'finish-step' },
              { type: 'finish' },
            ];
      return route.fulfill({
        status: 200,
        headers: { 'Content-Type': 'text/event-stream', 'x-vercel-ai-ui-message-stream': 'v1' },
        body: chunks.map((c) => `data: ${JSON.stringify(c)}\n\n`).join(''),
      });
    });
    await openSubmit(page);

    await page.getByRole('button', { name: 'From a connected account' }).click();
    await page.getByRole('button', { name: 'Add from Pelican…' }).first().click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` }).check();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/b.csv` }).check();
    await dialog(page).getByRole('button', { name: 'Add' }).click();
    await expect(page.getByText('2 files picked')).toBeVisible();

    await page.getByPlaceholder('Ask the assistant…').fill('checksum these');
    await page.getByRole('button', { name: 'Send' }).click();
    await expect(page.getByText('Left the table alone.')).toBeVisible();

    expect(bodies).toHaveLength(2);
    expect(bodies[0].page_context).toContain('2 picked: a.csv, b.csv');
    expect(JSON.stringify(bodies[1].messages)).toContain('would replace them');
    await expect(page.getByText('2 files picked')).toBeVisible();
    await expect(page.getByRole('button', { name: 'From a connected account' })).toBeVisible();
  });

  // Connected, but the provider will no longer renew the grant: the
  // first listing finds out, and the chooser gives way to a reconnect.
  test('a dead grant closes the chooser and offers to reconnect', async ({ page }) => {
    const asked = await installPublicChooser(page, {
      connector: { id: 'site:chtc', connected: true },
      deadGrant: true,
    });
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();

    const notice = page.getByTestId('picker-needs-connect');
    await expect(notice).toContainText('chtc authorization is no longer valid');
    await expect(notice.getByRole('link', { name: 'Authorize it' })).toHaveAttribute(
      'href',
      '/api/v1/connect/site:chtc',
    );
    await expect(dialog(page)).toHaveCount(0);
    await expect(page.getByTestId('picker-error')).toHaveCount(0);
    expect(asked).toEqual([ROOT]);
  });

  test('a source whose account is connected opens the chooser', async ({ page }) => {
    await installPublicChooser(page, { connector: { id: 'site:chtc', connected: true } });
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();
    await expect(dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` })).toBeVisible();
    await expect(page.getByTestId('picker-needs-connect')).toHaveCount(0);
  });
});

// Writing the jobs' output files under a prefix in the federation. The
// execute node writes them, so all the page does is name the prefix in
// output_destination.
test.describe('an output prefix', () => {
  test.beforeEach(async ({ page }) => {
    await installApiFixtures(page);
    await page.route('**/api/v1/templates', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          templates: [
            {
              id: 'sleep',
              name: 'Sleep',
              columns: [],
              contents: 'executable = /bin/sleep\ntransfer_executable = false\narguments = 5\n',
              source: 'builtin',
            },
          ],
        }),
      }),
    );
  });

  const prefixDialog = (page: Page) => page.getByTestId('prefix-chooser');

  async function openPrefixChooser(page: Page) {
    await page.getByRole('button', { name: '+ Save output files under a Pelican prefix' }).click();
    await page.getByRole('button', { name: 'Choose a prefix' }).click();
  }

  test('a chosen prefix becomes the output destination', async ({ page }) => {
    const asked = await installPublicChooser(page);
    let submitted = '';
    await page.route('**/api/v1/jobs', async (route) => {
      if (route.request().method() !== 'POST') return route.fallback();
      submitted = route.request().postDataJSON().submit_file ?? '';
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ job_ids: ['9001.0'], cluster: 9001 }),
      });
    });
    await openSubmit(page);

    await openPrefixChooser(page);
    await expect(prefixDialog(page)).toBeVisible();
    // Prefixes only: the objects beside them are not destinations.
    await expect(prefixDialog(page)).not.toContainText('a.csv');
    await prefixDialog(page).getByRole('button', { name: 'runs/' }).click();
    await expect(prefixDialog(page).getByText('Nothing below this prefix.')).toBeVisible();
    await prefixDialog(page).getByLabel('Extend the prefix (optional):').fill('out1');
    await expect(page.getByTestId('prefix-chosen')).toHaveText(`${ROOT}/runs/out1/`);
    await prefixDialog(page).getByRole('button', { name: 'Use this prefix' }).click();

    await expect(prefixDialog(page)).toHaveCount(0);
    await expect(page.getByTestId('output-prefix')).toContainText(`${PREFIX}${ROOT}/runs/out1/<ClusterId>.<ProcId>/`);
    expect(asked).toEqual([ROOT, `${ROOT}/runs`]);

    await page.getByRole('button', { name: 'Run N copies' }).click();
    await page.getByRole('button', { name: /^Submit batch/ }).click();
    await expect.poll(() => submitted).toContain(
      `output_destination = ${PREFIX}${ROOT}/runs/out1/$(ClusterId).$(ProcId)/`,
    );
  });

  test('a prefix a submit file cannot name is refused', async ({ page }) => {
    await installPublicChooser(page);
    await openSubmit(page);

    await openPrefixChooser(page);
    await prefixDialog(page).getByLabel('Extend the prefix (optional):').fill('my run');
    await expect(prefixDialog(page)).toContainText('has a space in its name');
    await expect(prefixDialog(page).getByRole('button', { name: 'Use this prefix' })).toBeDisabled();

    await prefixDialog(page).getByLabel('Extend the prefix (optional):').fill('');
    await prefixDialog(page).getByRole('button', { name: 'bad dir/' }).click();
    await prefixDialog(page).getByRole('button', { name: 'Use this prefix' }).click();
    await expect(page.getByRole('alert').filter({ hasText: `${ROOT}/bad dir has a space` })).toBeVisible();
    await expect(page.getByTestId('output-prefix')).toHaveCount(0);
  });

  test('a dead grant closes the prefix chooser and offers to reconnect', async ({ page }) => {
    await installPublicChooser(page, { connector: { id: 'site:chtc', connected: true }, deadGrant: true });
    await openSubmit(page);

    await openPrefixChooser(page);
    const notice = page.getByTestId('sheet-needs-connect');
    await expect(notice).toContainText('authorization is no longer valid');
    await expect(notice).toContainText('choose the prefix again');
    await expect(notice.getByRole('link', { name: 'Authorize it' })).toHaveAttribute('href', '/api/v1/connect/site:chtc');
    await expect(prefixDialog(page)).toHaveCount(0);
  });
});
