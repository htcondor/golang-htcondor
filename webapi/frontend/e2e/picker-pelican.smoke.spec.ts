import { expect, test, type Page } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';

// Picking a job's input out of a Pelican federation's public data.
//
// The chooser is the real one: Pelican's ObjectPicker, loaded when the
// button is pressed, drawn with MUI in a dialog of the page's own. Only
// the access point's listing endpoint is stood in for.

const ROOT = '/ospool/uc-shared/public';
const PREFIX = 'pelican://osg-htc.org';

function entry(href: string, collection = false) {
  return {
    href,
    getcontentlength: collection ? 0 : 1234,
    getlastmodified: 'Mon, 01 Dec 2026 00:00:00 GMT',
    resourcetype: collection ? 'collection' : '',
    iscollection: collection,
    executable: '',
    status: '',
  };
}

// As the server returns them: PROPFIND Depth 1, the collection first.
const TREE: Record<string, ReturnType<typeof entry>[]> = {
  [ROOT]: [
    entry(ROOT, true),
    entry(`${ROOT}/a.csv`),
    entry(`${ROOT}/b.csv`),
    entry(`${ROOT}/runs`, true),
    entry(`${ROOT}/bad dir`, true),
  ],
  [`${ROOT}/runs`]: [entry(`${ROOT}/runs`, true), entry(`${ROOT}/runs/1.out`)],
  [`${ROOT}/bad dir`]: [entry(`${ROOT}/bad dir`, true), entry(`${ROOT}/bad dir/c.csv`)],
};

/** Install one public chooser; returns the paths it was asked to list. */
async function installPublicChooser(
  page: Page,
  opts: { refuse?: Record<string, { status: number; message: string }> } = {},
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
          connector: '',
          service: '',
          method: '',
          script: '',
          list: '/api/v1/pickers/osdf/list',
          root: ROOT,
          reference_prefix: PREFIX,
        },
      ]),
    }),
  );
  await page.route('**/api/v1/pickers/osdf/list?**', (route) => {
    const path = new URL(route.request().url()).searchParams.get('path') ?? '';
    asked.push(path);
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
      body: JSON.stringify(listing ?? { error: 'Not Found', message: `${path} does not exist` }),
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

  test('an object in a folder the submit file cannot name is refused by path', async ({ page }) => {
    await installPublicChooser(page);
    await openSubmit(page);

    await page.getByTestId('picker-open-osdf').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/a.csv` }).check();
    await dialog(page).getByText('/bad dir').click();
    await dialog(page).getByRole('checkbox', { name: `Select ${ROOT}/bad dir/c.csv` }).check();
    await dialog(page).getByRole('button', { name: 'Add' }).click();

    await expect(page.getByTestId('picker-refused')).toContainText(
      `${ROOT}/bad dir/c.csv is in the folder bad dir, which has a space`,
    );
    await expect(page.getByTestId('picker-chosen')).toContainText(`${PREFIX}${ROOT}/a.csv`);
    await expect(page.getByTestId('picker-chosen')).not.toContainText('c.csv');
  });
});
