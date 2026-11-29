import { expect, test } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';

// The documentation route, in a browser, against the built static
// export -- which is the only place two of these can fail.
//
// A link between two documentation pages is a file path on disk
// (`../operator/config.md`). `make docs-check` validates it as a path
// and the unit tests validate the rewrite, but whether the rewritten
// URL is a page the export actually wrote is a question only the export
// answers, and the way it fails is a 404 or, on the Go server, the
// dashboard.
//
// The other is the shell. Documentation is public; a reader without a
// session has to get the page rather than a redirect to the identity
// provider.

test('a documentation page renders, with the guide navigation', async ({ page }) => {
  await installApiFixtures(page);
  await page.goto('/docs/user');

  const article = page.getByTestId('docs-article');
  await expect(article.getByRole('heading', { level: 1 })).toHaveText('User guide');
  // The navigation is docs/nav.json: all three guides, by their titles.
  const nav = page.getByTestId('docs-nav');
  await expect(nav.getByRole('heading', { name: 'User guide' })).toBeVisible();
  await expect(nav.getByRole('heading', { name: 'Operator guide' })).toBeVisible();
  await expect(nav.getByRole('heading', { name: 'Developer and API reference' })).toBeVisible();

  await nav.getByRole('link', { name: 'Submitting and watching a job' }).click();
  await expect(page).toHaveURL(/\/docs\/user\/jobs$/);
  await expect(article.getByRole('heading', { level: 1 })).toHaveText(
    'Submitting and watching a job',
  );
});

test('a link written as a file path reaches the page it names', async ({ page }) => {
  await installApiFixtures(page);
  await page.goto('/docs/user/files');

  // Written in the Markdown as ../operator/config.md. If the export did
  // not write that page, this is where it shows.
  const link = page.getByTestId('docs-article').getByRole('link', { name: 'htcondordb mirror' });
  await expect(link).toHaveAttribute('href', '/docs/operator/config');
  await link.click();
  await expect(page).toHaveURL(/\/docs\/operator\/config$/);
  await expect(page.getByTestId('docs-article').getByRole('heading', { level: 1 })).toBeVisible();
});

test('a reader with no session gets the documentation, not the login page', async ({ page }) => {
  await page.route('**/api/v1/auth/me', (route) =>
    route.fulfill({ json: { authenticated: false } }),
  );
  await page.route('**/api/v1/webui/branding', (route) => route.fulfill({ json: {} }));
  await page.route('**/login**', (route) => route.fulfill({ status: 404, body: 'no login here' }));

  await page.goto('/docs/operator');
  await expect(page.getByTestId('docs-article').getByRole('heading', { level: 1 })).toHaveText(
    'HTTP API + MCP server',
  );
  expect(page.url()).toContain('/docs/operator');
});

// A picture in the tree is referenced the same way a page is: a
// relative path that resolves on disk, on GitHub, in the installed
// copy, and in the export. The last of those is the one that can be
// wrong on its own -- docs/ is outside this app, so the pictures reach
// the site only because `npm run prebuild` copies them into
// public/docs/images (scripts/copy-docs-images.mjs). Nothing else in
// the build would notice if that stopped happening: the page still
// renders, with a broken image on it.
test('a picture in a documentation page loads', async ({ page }) => {
  await installApiFixtures(page);
  await page.goto('/docs/user/workflows');

  const img = page.getByTestId('docs-article').getByRole('img').first();
  // Written in the Markdown as ../images/workflow-graph.svg, which the
  // browser resolves against /docs/user/.
  await expect(img).toHaveAttribute('src', '../images/workflow-graph.svg');
  // A missing image is still an <img> element, and still visible. Only
  // the decoded size says the bytes arrived.
  await expect
    .poll(() => img.evaluate((el: HTMLImageElement) => el.naturalWidth))
    .toBeGreaterThan(0);
  // Alt text is hand-written, never generated: a picture with none is
  // unusable to a reader who cannot see it, and unusable in the
  // HTCondor manual.
  const alt = await img.getAttribute('alt');
  expect(alt?.length ?? 0).toBeGreaterThan(40);
});
