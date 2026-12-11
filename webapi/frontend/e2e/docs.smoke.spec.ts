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

// The documentation is written against a placeholder access point
// because the Markdown is read in four places and only this one knows
// an access point's name. In the console it becomes the origin that
// served the page, so a reader can copy a command and run it.
//
// Only an end-to-end run can show this: the page is prerendered with
// the placeholder in it, and the swap happens in the browser after
// hydration. A build that rendered the docs without DocsCode, or a
// hydration failure that left the prerendered HTML in place, both look
// exactly like a page that is fine.
test('a shell example names the access point serving the page', async ({ page }) => {
  await installApiFixtures(page);
  await page.goto('/docs/user/workflows');

  const origin = new URL(page.url()).origin;
  const block = page.getByTestId('docs-article').locator('pre', { hasText: 'AP=' }).first();
  await expect(block).toContainText(`AP=${origin}`);
  await expect(block).not.toContainText('ap.example.edu');
});

// The gateway's certificate authority, as a server answers when the
// operator has not named the gateway's address.
const CA = {
  public_key: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE2e e2e-ca',
  known_hosts_line: '@cert-authority * ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE2e e2e-ca',
  fingerprint: 'SHA256:e2e',
};

// ...and the SSH and SFTP gateway is not named after it, because a site
// may run the gateway somewhere else entirely. Unless the server says
// where it is, the examples reach it as $GATEWAY.
test('an sftp example names the gateway by its variable', async ({ page }) => {
  await installApiFixtures(page);
  await page.route('**/api/v1/ssh/ca', (route) => route.fulfill({ json: CA }));
  await page.goto('/docs/user/files');

  const host = new URL(page.url()).host;
  const block = page.getByTestId('docs-article').locator('pre', { hasText: 'sftp -P' }).first();
  await expect(block).toContainText('sftp -P "$GATEWAY_PORT" "+jobs@$GATEWAY"');
  await expect(block).not.toContainText(`@${host}`);
});

// When the server does say, a signed-in reader gets the commands with
// the address in them, and the block that would have asked for it sets
// it outright -- so the command copies and runs on its own.
test('an sftp example carries the gateway the server names', async ({ page }) => {
  await installApiFixtures(page);
  await page.route('**/api/v1/ssh/ca', (route) =>
    route.fulfill({ json: { ...CA, gateway_host: 'gw.test.htcondor.org', gateway_port: 2200 } }),
  );
  await page.goto('/docs/user/files');

  const article = page.getByTestId('docs-article');
  await expect(article.locator('pre', { hasText: 'sftp -P' }).first()).toContainText(
    'sftp -P "2200" "+jobs@gw.test.htcondor.org"',
  );
  const setter = article.locator('pre', { hasText: 'export GATEWAY=' }).first();
  await expect(setter).toContainText('export GATEWAY=gw.test.htcondor.org');
  await expect(setter).toContainText('export GATEWAY_PORT=2200');
});

// A reader with no session gets the variables, and the page does not ask
// the certificate endpoint something it would refuse.
test('a reader with no session is not asked about the gateway', async ({ page }) => {
  await installApiFixtures(page);
  await page.route('**/api/v1/whoami', (route) => route.fulfill({ json: { authenticated: false } }));
  let asked = false;
  await page.route('**/api/v1/ssh/ca', (route) => {
    asked = true;
    return route.fulfill({ json: { ...CA, gateway_host: 'gw.test.htcondor.org' } });
  });
  const whoami = page.waitForRequest('**/api/v1/whoami');
  await page.goto('/docs/user/files');

  await whoami;
  await expect(page.getByTestId('docs-article').locator('pre', { hasText: 'sftp -P' }).first()).toContainText(
    '"+jobs@$GATEWAY"',
  );
  expect(asked).toBe(false);
});

// The Copy button puts the block on the clipboard as the page shows it:
// with this access point in it, not the Markdown's placeholder.
test('a code block copies with the access point in it', async ({ page }) => {
  await installApiFixtures(page);
  await page.addInitScript(() => {
    const copied: string[] = [];
    Object.assign(window, { copied });
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: async (text: string) => void copied.push(text) },
    });
  });
  await page.goto('/docs/user/tokens');

  const origin = new URL(page.url()).origin;
  const block = page.getByTestId('docs-article').locator('.docs-pre', { hasText: 'apcurl() {' }).first();
  await expect(block.locator('pre')).toContainText(`AP=${origin}`);
  await block.hover();
  await block.getByRole('button', { name: 'Copy' }).click();
  await expect(block.getByRole('button', { name: 'Copied' })).toBeVisible();

  const copied = await page.evaluate(() => (window as unknown as { copied: string[] }).copied);
  expect(copied).toHaveLength(1);
  expect(copied[0]).toContain(`export AP=${origin}\n`);
  expect(copied[0]).not.toContain('ap.example.edu');
  expect(copied[0].endsWith('htcondor-api token fetch "$AP"')).toBe(true);
});
