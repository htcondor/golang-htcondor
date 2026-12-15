import { render, screen } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ComponentType } from 'react';

// Each session page, inside the console shell, at its normal URL and at
// ?frame=full.

const nav = vi.hoisted(() => ({ pathname: '/', search: '', id: '' }));
vi.mock('next/navigation', () => ({
  usePathname: () => nav.pathname,
  useSearchParams: () => new URLSearchParams(nav.search),
  useRouter: () => ({ replace: () => undefined, push: () => undefined }),
}));
vi.mock('@/lib/useResolvedParams', () => ({ useResolvedParams: () => ({ id: nav.id }) }));
vi.mock('@/lib/useJobWatch', () => ({ useJobWatch: () => ({ connected: true, gone: false }) }));
vi.mock('@/lib/useJupyterReadyProbe', () => ({ useJupyterReadyProbe: () => true }));
vi.mock('@/components/MatchAnalysisPanel', () => ({ MatchAnalysisPanel: () => null }));
vi.mock('./desktop/[id]/DesktopViewer', () => ({
  DesktopViewer: ({ fill, toolbarExtra }: { fill?: boolean; toolbarExtra?: React.ReactNode }) => (
    <div data-testid="viewer" data-fill={String(!!fill)}>
      {toolbarExtra}
    </div>
  ),
}));
// The terminal page loads JobTerminal through next/dynamic.
vi.mock('next/dynamic', () => ({
  default: () =>
    function JobTerminal({ fill }: { fill?: boolean }) {
      return <div data-testid="viewer" data-fill={String(!!fill)} />;
    },
}));

// Plain functions, not vi.fn: the answer each case wants.
const answer = vi.hoisted(() => ({
  me: (): Promise<unknown> => Promise.resolve({ authenticated: true, is_admin: false, username: 'alice' }),
  app: (): Promise<unknown> => Promise.reject(new Error('unset')),
  jupyter: (): Promise<unknown> => Promise.reject(new Error('unset')),
  job: (): Promise<unknown> => Promise.reject(new Error('unset')),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: {
        ...actual.api.auth,
        me: () => answer.me(),
      },
      apps: { ...actual.api.apps, get: () => answer.app() },
      jupyter: { ...actual.api.jupyter, get: () => answer.jupyter() },
      jobs: { ...actual.api.jobs, get: () => answer.job() },
    },
  };
});

class FakeEventSource {
  addEventListener() {}
  close() {}
  onerror: (() => void) | null = null;
}

const NAME = 'Thesis "draft" — ünï';

interface Kind {
  kind: string;
  id: string;
  label: string;
  load: () => Promise<{ default: ComponentType }>;
  ready: () => void;
  waiting: () => void;
}

const kinds: Kind[] = [
  {
    kind: 'vscode',
    id: 'v1',
    label: 'VS Code',
    load: () => import('./vscode/[id]/VSCodeDetailClient'),
    ready: () => {
      answer.app = () =>
        Promise.resolve({ id: 'v1', type: 'code-server', state: 'running', job_id: '1.0', url: '/proxy/v1/', display_name: NAME });
    },
    waiting: () => {
      answer.app = () => Promise.resolve({ id: 'v1', type: 'code-server', state: 'waiting', job_id: '1.0' });
    },
  },
  {
    kind: 'desktop',
    id: 'd1',
    label: 'Desktop',
    load: () => import('./desktop/[id]/DesktopDetailClient'),
    ready: () => {
      answer.app = () =>
        Promise.resolve({ id: 'd1', type: 'desktop', state: 'running', job_id: '2.0', url: '/proxy/d1/', display_name: NAME });
    },
    waiting: () => {
      answer.app = () => Promise.resolve({ id: 'd1', type: 'desktop', state: 'waiting', job_id: '2.0' });
    },
  },
  {
    kind: 'jupyter',
    id: 'j1',
    label: 'JupyterLab',
    load: () => import('./jupyter/[id]/JupyterDetailClient'),
    ready: () => {
      answer.jupyter = () =>
        Promise.resolve({
          instance_id: 'j1', cluster_id: 3, connected: true, proxy_path: '/jupyter/j1/',
          created_at: new Date().toISOString(), display_name: NAME,
        });
      answer.job = () => Promise.resolve({ JobStatus: 2 });
    },
    waiting: () => {
      answer.jupyter = () =>
        Promise.resolve({ instance_id: 'j1', cluster_id: 3, connected: false, created_at: new Date().toISOString() });
      answer.job = () => Promise.resolve({ JobStatus: 1 });
    },
  },
  {
    kind: 'terminal',
    id: '4.0',
    label: 'Terminal',
    load: () => import('./terminal/[id]/TerminalDetailClient'),
    ready: () => {
      answer.job = () =>
        Promise.resolve({ JobStatus: 2, JobCurrentStartExecutingDate: 1700000000, SessionDisplayName: NAME });
    },
    waiting: () => {
      answer.job = () => Promise.resolve({ JobStatus: 1 });
    },
  },
];

async function renderPage(k: Kind, search: string) {
  nav.pathname = `/interactive/${k.kind}/${k.id}`;
  nav.search = search;
  nav.id = k.id;
  const { AppShell } = await import('@/components/AppShell');
  const { default: Page } = await k.load();
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <AppShell>
        <Page />
      </AppShell>
    </QueryClientProvider>,
  );
}

function viewerOf(): HTMLElement {
  const iframe = document.querySelector('iframe');
  if (iframe) return iframe;
  return screen.getByTestId('viewer');
}

beforeEach(() => {
  vi.stubGlobal('EventSource', FakeEventSource);
  answer.me = () => Promise.resolve({ authenticated: true, is_admin: false, username: 'alice' });
});
afterEach(() => {
  vi.unstubAllGlobals();
});

describe.each(kinds)('$kind session page', (k) => {
  it('at ?frame=full shows the session alone', async () => {
    k.ready();
    await renderPage(k, 'frame=full');
    const frame = await screen.findByTestId('full-frame');
    await vi.waitFor(() => expect(frame.contains(viewerOf())).toBe(true));
    if (k.kind === 'desktop' || k.kind === 'terminal') {
      expect(viewerOf()).toHaveAttribute('data-fill', 'true');
    }
    // None of the console: no navigation, no page header.
    expect(screen.queryByRole('link', { name: 'Jobs' })).toBeNull();
    expect(screen.queryByRole('heading', { level: 1 })).toBeNull();
    expect(screen.queryByRole('button', { name: 'End session' })).toBeNull();
    expect(screen.queryByText('Full window ↗')).toBeNull();
    // Only the way back.
    expect(screen.getByRole('link', { name: 'Console' })).toHaveAttribute('href', `/interactive/${k.kind}/${k.id}`);
  });

  it('at ?frame=full shows the wait in the same frame', async () => {
    k.waiting();
    await renderPage(k, 'frame=full');
    const frame = await screen.findByTestId('full-frame');
    expect(screen.queryByTestId('viewer')).toBeNull();
    expect(document.querySelector('iframe')).toBeNull();
    expect(screen.queryByRole('link', { name: 'Jobs' })).toBeNull();
    expect(screen.queryByRole('heading', { level: 1 })).toBeNull();
    expect(frame).toHaveTextContent(/\S/);
  });

  it('by default is a console page, titled with the session name', async () => {
    k.ready();
    await renderPage(k, '');
    expect(await screen.findByRole('heading', { level: 1, name: NAME })).toBeInTheDocument();
    expect(screen.getByText(k.label)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Jobs' })).toBeInTheDocument();
    expect(screen.queryByTestId('full-frame')).toBeNull();
    expect(screen.getByText('Full window ↗')).toHaveAttribute('href', `/interactive/${k.kind}/${k.id}?frame=full`);
    await vi.waitFor(() => expect(viewerOf()).toBeInTheDocument());
  });

  it('without a session name keeps its usual title', async () => {
    k.waiting();
    await renderPage(k, '');
    expect(await screen.findByRole('heading', { level: 1, name: k.label })).toBeInTheDocument();
  });

  // Superuser mode changes whose job a session may be in. The full-window
  // view keeps the warning, with its way to turn the mode off.
  it('at ?frame=full keeps the superuser banner', async () => {
    answer.me = () =>
      Promise.resolve({
        authenticated: true,
        is_admin: true,
        username: 'admin',
        superuser_allowed: true,
        superuser_active: true,
        superuser_expires_at: new Date(Date.now() + 600_000).toISOString(),
      });
    k.ready();
    await renderPage(k, 'frame=full');
    const frame = await screen.findByTestId('full-frame');
    const banner = await screen.findByRole('alert');
    expect(banner).toHaveTextContent(/Superuser mode/);
    expect(banner).toHaveTextContent(/other users/);
    expect(screen.getByRole('button', { name: 'Turn off' })).toBeInTheDocument();
    // Above the session, not inside it where a viewer could cover it.
    expect(frame.contains(banner)).toBe(false);
    expect(banner.compareDocumentPosition(frame) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Jobs' })).toBeNull();
  });

  it('at ?frame=full keeps the provisional access notice', async () => {
    const soon = new Date(Date.now() + 5 * 24 * 60 * 60 * 1000).toISOString();
    answer.me = () =>
      Promise.resolve({
        authenticated: true,
        is_admin: false,
        username: 'alice',
        access: [{ group: 'access:provisional', provisional: true, expires_at: soon }],
      });
    k.ready();
    await renderPage(k, 'frame=full');
    await screen.findByTestId('full-frame');
    expect(await screen.findByText(/Your provisional access ends on/)).toBeInTheDocument();
  });

  it('ignores any other frame value', async () => {
    k.ready();
    await renderPage(k, 'frame=other');
    expect(await screen.findByRole('heading', { level: 1, name: NAME })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'Jobs' })).toBeInTheDocument();
    expect(screen.queryByTestId('full-frame')).toBeNull();
  });
});

describe('terminal session page', () => {
  it('shows no name for a SessionDisplayName that is not a string', async () => {
    const terminal = kinds.find((k) => k.kind === 'terminal')!;
    answer.job = () =>
      Promise.resolve({ JobStatus: 2, JobCurrentStartExecutingDate: 1700000000, SessionDisplayName: { a: 1 } });
    await renderPage(terminal, '');
    // The ad has loaded once the terminal is mounted.
    await screen.findByTestId('viewer');
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent(/^Terminal$/);
    expect(screen.queryByText('[object Object]')).toBeNull();
  });
});

describe('?frame=full on a page that is not a session', () => {
  it('leaves the console around it', async () => {
    nav.pathname = '/jobs';
    nav.search = 'frame=full';
    const { AppShell } = await import('@/components/AppShell');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <AppShell>
          <p>page body</p>
        </AppShell>
      </QueryClientProvider>,
    );
    expect(await screen.findByRole('link', { name: 'Jobs' })).toBeInTheDocument();
  });
});
