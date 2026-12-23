import { expect, test, type Page } from '@playwright/test';

import { installApiFixtures } from './fixtures/api';

// The create form on /admin/clients is taller than the window, so its Create
// button is below the fold. What happens after pressing it has to be visible
// from there.

const SCOPE_OPTIONS = [
  { scope: 'openid', description: 'Signs the user in (OpenID Connect).', default: true },
  { scope: 'mcp:read', description: "Read the user's jobs.", default: true },
  { scope: 'htcondor:identity', description: "Tells the client the user's account name and nothing else.", default: false },
];

function existing(i: number) {
  return {
    id: `client_${1000 + i}`,
    name: `Existing app ${i}`,
    grant_types: ['authorization_code', 'refresh_token'],
    scopes: ['openid', 'mcp:read'],
    public: false,
    created_at: new Date(Date.UTC(2026, 10, 1 + i)).toISOString(),
  };
}

async function installClientFixtures(page: Page, create: { status: number; json: unknown }) {
  const clients = Array.from({ length: 25 }, (_, i) => existing(i));
  await page.route('**/api/v1/admin/oauth2/clients', async (route) => {
    if (route.request().method() === 'POST') {
      if (create.status === 200) {
        clients.push({
          ...existing(99),
          id: 'client_new',
          name: 'IRI web',
          created_at: new Date(Date.UTC(2026, 11, 20)).toISOString(),
        });
      }
      await route.fulfill(create);
      return;
    }
    await route.fulfill({ json: { clients, scope_options: SCOPE_OPTIONS } });
  });
}

async function fillForm(page: Page) {
  await page.goto('/admin/clients');
  await page.getByRole('button', { name: 'Create client' }).click();
  await page.getByRole('textbox', { name: 'Name', exact: true }).fill('IRI web');
  await page.getByRole('textbox', { name: /^Service subject/ }).fill('ops@example.org');
  // Scroll to the bottom of the form, where the admin is when pressing Create.
  await page.getByRole('button', { name: 'Create', exact: true }).scrollIntoViewIfNeeded();
}

test('admin client create shows the credentials where the admin is looking', async ({ page }) => {
  await installApiFixtures(page);
  await installClientFixtures(page, {
    status: 200,
    json: {
      id: 'client_new',
      name: 'IRI web',
      client_secret: 'smoke-secret',
      secret_shown_once: true,
      grant_types: ['client_credentials'],
      scopes: ['openid', 'mcp:read'],
      public: false,
      endpoints: {
        authorization_endpoint: 'https://ap.smoke.example/mcp/oauth2/authorize',
        token_endpoint: 'https://ap.smoke.example/mcp/oauth2/token',
      },
    },
  });
  const errors: string[] = [];
  page.on('pageerror', (e) => errors.push(String(e)));

  await fillForm(page);
  await page.getByRole('button', { name: 'Create', exact: true }).click();

  const heading = page.getByRole('heading', { name: 'Created "IRI web"' });
  await expect(heading).toBeInViewport();
  await expect(heading).toBeFocused();
  await expect(page.getByRole('button', { name: 'Create', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Cancel' })).toHaveCount(0);
  await expect(page.getByRole('textbox', { name: 'Name', exact: true })).toHaveCount(0);
  await expect(page.getByRole('textbox', { name: /^Client secret/ })).toHaveValue('smoke-secret');

  await page.getByRole('button', { name: 'Done' }).click();
  await expect(heading).toHaveCount(0);
  await expect(page.getByRole('textbox', { name: 'Name', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Create client' })).toBeVisible();
  const row = page.locator('tr', { hasText: 'client_new' });
  await expect(row).toBeInViewport();
  await expect(row).toBeFocused();
  expect(errors).toEqual([]);
});

test('admin client create shows a refusal beside the buttons and keeps the form', async ({ page }) => {
  await installApiFixtures(page);
  await installClientFixtures(page, {
    status: 400,
    json: { error: 'Bad Request', message: 'redirect URI required' },
  });

  await fillForm(page);
  // Back to the top, so the error has to bring the buttons back into view.
  await page.getByRole('heading', { name: 'OAuth2 Clients' }).scrollIntoViewIfNeeded();
  await page.getByRole('button', { name: 'Create', exact: true }).dispatchEvent('click');

  const alert = page.getByRole('alert').filter({ hasText: 'redirect URI required' });
  await expect(alert).toBeInViewport();
  await expect(page.getByRole('button', { name: 'Create', exact: true })).toBeInViewport();
  await expect(page.getByRole('textbox', { name: 'Name', exact: true })).toHaveValue('IRI web');
});

// The IRI web client, registered for the identity scope alone, is given what
// it needs to act for its users with HTCondor tools. htcondor:idtoken is
// switched on and off with the other scopes, and the "cannot refresh" badge
// clears once offline_access is added.
test('admin client scopes are edited in place, htcondor:idtoken among them', async ({ page }) => {
  await installApiFixtures(page);
  const iri = {
    id: 'client_iri',
    name: 'IRI web',
    grant_types: ['authorization_code', 'refresh_token'],
    scopes: ['openid', 'htcondor:identity'],
    idtoken_allowed: false,
    refresh_blocked_by: ['the offline_access scope'] as string[],
    public: false,
    created_at: new Date(Date.UTC(2026, 11, 1)).toISOString(),
  };
  const options = [
    ...SCOPE_OPTIONS,
    { scope: 'offline_access', description: 'Keeps access going with refresh tokens.', default: true },
    { scope: 'condor:/READ', description: 'HTCondor READ authorization.', default: false },
    { scope: 'condor:/WRITE', description: 'HTCondor WRITE authorization.', default: false },
  ];
  const patches: unknown[] = [];
  await page.route('**/api/v1/admin/oauth2/clients', (route) =>
    route.fulfill({ json: { clients: [iri], scope_options: options } }),
  );
  await page.route('**/api/v1/admin/oauth2/clients/client_iri', async (route) => {
    const body = route.request().postDataJSON() as { scopes: string[] };
    patches.push(body);
    iri.scopes = body.scopes;
    iri.idtoken_allowed = body.scopes.includes('htcondor:idtoken');
    iri.refresh_blocked_by = [];
    await route.fulfill({ json: { ok: true } });
  });

  await page.goto('/admin/clients');
  const row = page.locator('tr', { hasText: 'client_iri' });
  await expect(row.getByText('cannot refresh')).toBeVisible();
  await expect(row.getByText('htcondor:idtoken')).toHaveCount(0);
  await expect(row.getByRole('checkbox')).toHaveCount(0);

  await row.getByRole('button', { name: /edit scopes/ }).click();
  await row.getByRole('checkbox', { name: /^htcondor:identity/ }).uncheck();
  for (const s of ['offline_access', 'condor:/READ', 'condor:/WRITE']) {
    await row.getByRole('checkbox', { name: s, exact: true }).check();
  }
  await row.getByRole('checkbox', { name: 'htcondor:idtoken HTCondor tool tokens' }).check();
  await expect(row.getByText(/Grants holding htcondor:identity stop refreshing/)).toBeVisible();
  await row.getByRole('button', { name: 'Save' }).click();

  await expect(row.getByRole('button', { name: 'Save' })).toHaveCount(0);
  expect(patches).toEqual([
    { scopes: ['openid', 'offline_access', 'condor:/READ', 'condor:/WRITE', 'htcondor:idtoken'] },
  ]);
  const chip = row.getByText('htcondor:idtoken', { exact: true });
  await expect(chip).toBeVisible();
  await expect(chip).toHaveAttribute('title', /^HTCondor tool tokens/);
  await expect(row.getByText('htcondor:identity')).toHaveCount(0);
  await expect(row.getByText('cannot refresh')).toHaveCount(0);
});
