import { render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';

const me = vi.fn();
const myRequest = vi.fn();
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => me() },
      placement: { ...actual.api.placement, myRequest: () => myRequest() },
    },
  };
});

const { default: AccessPage } = await import('./page');

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={qc}>
      <AccessPage />
    </QueryClientProvider>,
  );
}

describe('the Access page', () => {
  beforeEach(() => vi.clearAllMocks());

  it('asks an onboarding session to request access', async () => {
    me.mockResolvedValue({ authenticated: true, is_admin: false, placement_only: true, placement: { identity: 'zoe@uni.example' } });
    myRequest.mockResolvedValue({ identity: 'zoe@uni.example', request: null });
    renderPage();
    expect(await screen.findByText(/not linked to an account on this access point/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Check again' })).toBeTruthy();
    expect(myRequest).toHaveBeenCalled();
  });

  it('tells a provisional account when its access ends', async () => {
    const soon = new Date(Date.now() + 3 * 24 * 60 * 60 * 1000).toISOString();
    me.mockResolvedValue({
      authenticated: true, is_admin: false, username: 'zoe@ap.example',
      access: [{ group: 'access:provisional', provisional: true, expires_at: soon }],
    });
    renderPage();
    expect(await screen.findByText(/Your access is provisional and ends on/)).toBeTruthy();
    expect(screen.getByText(/in 3 days/)).toBeTruthy();
    expect(myRequest).not.toHaveBeenCalled();
  });
});
