import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '@/lib/api';
import { siteEnrollmentFixture } from '@/lib/annexes.fixture';

// /annexes/approve against a mocked API: the agent's report, the name,
// and back to /annexes saying what happened.

const nav = vi.hoisted(() => ({ search: '', replace: vi.fn() }));
vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: nav.replace, push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(nav.search),
  usePathname: () => '/annexes/approve',
}));

const m = vi.hoisted(() => ({ enrollment: vi.fn(), decide: vi.fn() }));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      clusters: {
        ...actual.api.clusters,
        enrollment: (c: string) => m.enrollment(c),
        decide: (c: string, d: unknown) => m.decide(c, d),
      },
    },
  };
});

const NOW = Math.floor(Date.now() / 1000);

async function renderPage() {
  const { default: Page } = await import('./page');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <Page />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  Object.values(m).forEach((f) => f.mockReset());
  nav.search = '';
  nav.replace.mockReset();
});

describe('approving an agent', () => {
  it('approves the code from the link under the name given, then goes back to Annexes', async () => {
    nav.search = 'user_code=bcdf-ghjk';
    m.enrollment.mockResolvedValue(siteEnrollmentFixture(NOW));
    m.decide.mockResolvedValue({ approved: true, cluster: 'expanse-gpu' });
    await renderPage();
    const approve = await screen.findByRole('form', { name: 'Approve the agent' });
    expect(m.enrollment).toHaveBeenCalledWith('BCDF-GHJK');
    expect(approve).toHaveTextContent('login05.expanse.sdsc.edu');
    const name = within(approve).getByLabelText(/Cluster name/);
    expect(name).toHaveValue('expanse');
    fireEvent.change(name, { target: { value: 'Expanse GPU' } });
    expect(within(approve).getByRole('button', { name: 'Approve' })).toBeDisabled();
    fireEvent.change(name, { target: { value: 'expanse-gpu' } });
    fireEvent.click(within(approve).getByRole('button', { name: 'Approve' }));
    await waitFor(() =>
      expect(m.decide).toHaveBeenCalledWith('BCDF-GHJK', { action: 'approve', cluster: 'expanse-gpu' }),
    );
    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/annexes?added=expanse-gpu'));
  });

  it('goes back saying it was denied', async () => {
    nav.search = 'user_code=BCDF-GHJK';
    m.enrollment.mockResolvedValue(siteEnrollmentFixture(NOW));
    m.decide.mockResolvedValue({ approved: false });
    await renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Deny' }));
    await waitFor(() => expect(m.decide).toHaveBeenCalledWith('BCDF-GHJK', { action: 'deny' }));
    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/annexes?denied=1'));
  });

  it('says plainly when no agent waits with the code', async () => {
    nav.search = 'user_code=ZZZZ-ZZZZ';
    m.enrollment.mockRejectedValue(new ApiError(404, 'No enrollment is waiting with that code'));
    await renderPage();
    expect(await screen.findByText(/No agent is waiting with code ZZZZ-ZZZZ/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Back to Annexes' })).toHaveAttribute('href', '/annexes');
  });

  it('looks nothing up without a code that could be one', async () => {
    nav.search = 'user_code=' + encodeURIComponent('<b>');
    await renderPage();
    expect(await screen.findByText(/needs the code the agent printed/)).toBeInTheDocument();
    expect(m.enrollment).not.toHaveBeenCalled();
  });
});
