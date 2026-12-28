import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, UnexpectedResponseError, type InteractiveApp, type Session } from '@/lib/api';

const me = vi.fn();
const listApps = vi.fn();
const listJupyter = vi.fn();
const listTerminals = vi.fn();
const listProfiles = vi.fn();
const createApp = vi.fn();
const createJupyter = vi.fn();
const createTerminal = vi.fn();
const push = vi.fn();

vi.mock('next/navigation', () => ({
  usePathname: () => '/interactive',
  useRouter: () => ({ replace: vi.fn(), push }),
  useSearchParams: () => new URLSearchParams(),
}));
vi.mock('@/lib/multiap', () => ({
  useMultiAP: () => false,
  useKindAssignment: () => ({ data: undefined }),
}));
vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => me() },
      apps: {
        ...actual.api.apps,
        list: () => listApps(),
        create: (...args: unknown[]) => createApp(...args),
      },
      jupyter: {
        ...actual.api.jupyter,
        list: () => listJupyter(),
        create: (...args: unknown[]) => createJupyter(...args),
      },
      interactive: {
        ...actual.api.interactive,
        listTerminals: () => listTerminals(),
        listProfiles: () => listProfiles(),
        createTerminal: (...args: unknown[]) => createTerminal(...args),
      },
    },
  };
});

async function renderPage(interactive: InteractiveApp[] | undefined) {
  const session: Session = { authenticated: true, is_admin: false, username: 'zoe', interactive };
  me.mockResolvedValue(session);
  const Page = (await import('./page')).default;
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <Page />
    </QueryClientProvider>,
  );
}

describe('the Interactive page', () => {
  beforeEach(() => {
    me.mockReset();
    listApps.mockReset().mockResolvedValue({ apps: [] });
    listJupyter.mockReset().mockResolvedValue({ instances: [] });
    listTerminals.mockReset().mockResolvedValue({ terminals: [] });
    listProfiles.mockReset().mockResolvedValue({ profiles: [] });
    createApp.mockReset();
    push.mockReset();
  });

  it('shows no profiles section when the site defines none', async () => {
    await renderPage(['vscode']);
    await waitFor(() => expect(screen.getByText('Launch VS Code')).toBeTruthy());
    expect(screen.queryByText('Profiles')).toBeNull();
  });

  // A profile launches with its id alone: the server refuses a request
  // that also sets the image or resources.
  it('launches a profile by its id and opens the session', async () => {
    listProfiles.mockResolvedValue({
      profiles: [
        { id: 'qgis', type: 'desktop', label: 'QGIS desktop', description: 'GIS in a browser', cpus: 2, memory_mb: 8192 },
      ],
    });
    createApp.mockResolvedValue({ id: 'dddd', type: 'desktop', job_id: '3.0', state: 'waiting' });
    await renderPage(['desktop']);
    await waitFor(() => expect(screen.getByText('QGIS desktop')).toBeTruthy());
    expect(screen.getByText('Desktop · 2 CPUs · 8 GB memory')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(push).toHaveBeenCalledWith('/interactive/desktop/dddd'));
    expect(createApp).toHaveBeenCalledWith({ profile: 'qgis' }, undefined);
  });

  it('offers every app the access point offers', async () => {
    await renderPage(['jupyter', 'vscode', 'desktop', 'terminal']);
    await waitFor(() => expect(screen.getByText('Launch JupyterLab')).toBeTruthy());
    expect(screen.getByText('Launch VS Code')).toBeTruthy();
    expect(screen.getByText('Launch desktop')).toBeTruthy();
    expect(screen.getByText('Launch terminal')).toBeTruthy();
  });

  // An ABSENT list is a server too old to say, not a site that offers
  // nothing: every such server offers all three. Reading it as "none"
  // hid every application from everyone talking to one -- caught by the
  // multi-AP browser smoke test, whose mocked session has no such
  // field.
  it('offers every app when the server does not say', async () => {
    await renderPage(undefined);
    await waitFor(() => expect(screen.getByText('Launch JupyterLab')).toBeTruthy());
    expect(screen.getByText('Launch VS Code')).toBeTruthy();
    expect(screen.getByText('Launch terminal')).toBeTruthy();
  });

  // The section goes entirely, rather than offering a form that the
  // server would refuse.
  it('drops the section for an app that is not offered', async () => {
    await renderPage(['jupyter']);
    await waitFor(() => expect(screen.getByText('Launch JupyterLab')).toBeTruthy());
    expect(screen.queryByText('VS Code')).toBeNull();
    expect(screen.queryByText('Desktop')).toBeNull();
    expect(screen.queryByText('Terminal')).toBeNull();
  });

  // A desktop is listed under Desktop and opens its own page, not VS
  // Code's: the two share /api/v1/apps.
  it('lists a desktop under Desktop and a VS Code server under VS Code', async () => {
    listApps.mockResolvedValue({
      apps: [
        { id: 'aaaa', type: 'code-server', job_id: '1.0', state: 'waiting' },
        { id: 'bbbb', type: 'desktop', job_id: '2.0', state: 'waiting' },
      ],
    });
    await renderPage(['vscode', 'desktop']);
    await waitFor(() => expect(screen.getByText('Launch desktop')).toBeTruthy());
    const links = screen.getAllByRole('link').map((a) => a.getAttribute('href'));
    expect(links).toContain('/interactive/vscode/aaaa');
    expect(links).toContain('/interactive/desktop/bbbb');
  });

  // A session the site has stopped offering is still the user's to open
  // and to stop, so it stays listed -- without the launch form.
  it('keeps listing a session in an app that is no longer offered', async () => {
    listTerminals.mockResolvedValue({
      terminals: [{ job_id: '12.0', status: 2, batch_name: 'term-abc' }],
    });
    await renderPage(['jupyter']);
    await waitFor(() => expect(screen.getByText('Terminal')).toBeTruthy());
    expect(screen.queryByText('Launch terminal')).toBeNull();
    expect(
      screen.getByText(/does not offer Terminal sessions/),
    ).toBeTruthy();
  });

  // A server that has not read its stored sessions back yet answers
  // 503: the list says it is reconnecting, not that there are none.
  it('does not call a list it could not read empty', async () => {
    listJupyter.mockImplementation(() =>
      Promise.reject(Object.assign(new ApiError(503, 'try again'), { fromServer: true })),
    );
    await renderPage(['jupyter']);
    await waitFor(() => expect(screen.getByText('Reconnecting to the server…')).toBeTruthy());
    expect(screen.queryByText(/No JupyterLab sessions/)).toBeNull();
  });

  // A proxy's sign-in page in place of the list: sign in, not wait.
  it('asks to sign in when the list is not the API', async () => {
    listTerminals.mockImplementation(() => Promise.reject(new UnexpectedResponseError(200)));
    await renderPage(['terminal']);
    await waitFor(() => expect(screen.getByRole('link', { name: /sign in again/i })).toBeTruthy());
    expect(screen.queryByText(/No active terminal sessions/)).toBeNull();
  });

  it('says so when the access point offers none of them', async () => {
    await renderPage([]);
    await waitFor(() =>
      expect(screen.getByText(/does not offer interactive sessions/)).toBeTruthy(),
    );
    expect(screen.queryByText('Launch JupyterLab')).toBeNull();
  });

  it('lists each session under its name', async () => {
    listApps.mockResolvedValue({
      apps: [
        { id: 'aaaa', type: 'code-server', job_id: '1.0', state: 'waiting', display_name: 'Editor "one"' },
        { id: 'bbbb', type: 'desktop', job_id: '2.0', state: 'waiting', display_name: 'QGIS — ünï' },
        { id: 'cccc', type: 'desktop', job_id: '3.0', state: 'waiting' },
      ],
    });
    listJupyter.mockResolvedValue({
      instances: [
        { instance_id: 'j-named', created_at: new Date().toISOString(), display_name: 'Notebook 日本' },
        { instance_id: 'j-plain', created_at: new Date().toISOString() },
      ],
    });
    listTerminals.mockResolvedValue({
      terminals: [
        { job_id: '12.0', job_status: 2, kind: 'session', name: 'build', display_name: 'Build box' },
        { job_id: '13.0', job_status: 2, kind: 'terminal', display_name: 'Scratch shell' },
      ],
    });
    await renderPage(['jupyter', 'vscode', 'desktop', 'terminal']);
    await waitFor(() => expect(screen.getByText('Editor "one"')).toBeTruthy());
    expect(screen.getByText('QGIS — ünï')).toBeTruthy();
    expect(screen.getByText('3.0')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Notebook 日本' })).toHaveAttribute('href', '/interactive/jupyter/j-named');
    expect(screen.getByRole('link', { name: 'j-plain' })).toBeTruthy();
    expect(screen.getByText('Build box')).toBeTruthy();
    expect(screen.getByText('build')).toBeTruthy();
    expect(screen.getByText('Scratch shell')).toBeTruthy();
  });

  it('launches each kind with the name typed, and without one when blank', async () => {
    createApp.mockReset().mockResolvedValue({ id: 'new', type: 'code-server', job_id: '9.0', state: 'waiting' });
    createJupyter.mockReset().mockResolvedValue({ instance_id: 'jj' });
    createTerminal.mockReset().mockResolvedValue({ job_id: '9.0' });
    await renderPage(['jupyter', 'vscode', 'desktop', 'terminal']);
    await waitFor(() => expect(screen.getByText('Launch JupyterLab')).toBeTruthy());

    const launch = async (section: string, button: string, name: string) => {
      const card = screen.getByRole('heading', { name: section }).closest('section')!;
      fireEvent.change(within(card).getByLabelText('Name (optional)'), { target: { value: name } });
      fireEvent.click(within(card).getByText(button));
    };
    await launch('VS Code', 'Launch VS Code', '  My editor  ');
    await waitFor(() => expect(createApp).toHaveBeenCalledTimes(1));
    expect(createApp.mock.calls[0][0]).toMatchObject({ display_name: 'My editor' });

    await launch('Desktop', 'Launch desktop', 'Maps');
    await waitFor(() => expect(createApp).toHaveBeenCalledTimes(2));
    expect(createApp.mock.calls[1][0]).toMatchObject({ type: 'desktop', display_name: 'Maps' });

    await launch('JupyterLab', 'Launch JupyterLab', 'Notebook');
    await waitFor(() => expect(createJupyter).toHaveBeenCalledTimes(1));
    expect(createJupyter.mock.calls[0][0]).toMatchObject({ display_name: 'Notebook' });

    await launch('Terminal', 'Launch terminal', '   ');
    await waitFor(() => expect(createTerminal).toHaveBeenCalledTimes(1));
    expect(createTerminal.mock.calls[0][0].display_name).toBeUndefined();
  });

  it('launches a desktop from a virtual machine image, keeping each choice\'s image', async () => {
    createApp.mockReset().mockResolvedValue({ id: 'vm1', type: 'desktop', job_id: '9.0', state: 'waiting', image_type: 'vm' });
    await renderPage(['desktop']);
    await waitFor(() => expect(screen.getByText('Launch desktop')).toBeTruthy());
    const card = screen.getByRole('heading', { name: 'Desktop' }).closest('section')!;

    fireEvent.change(within(card).getByRole('textbox', { name: /^Container image/ }), { target: { value: 'example/desktop:1' } });
    fireEvent.click(within(card).getByRole('radio', { name: /Virtual machine image/ }));
    expect(within(card).queryByRole('textbox', { name: /^Container image/ })).toBeNull();
    fireEvent.change(within(card).getByRole('textbox', { name: /^Disk image/ }), { target: { value: ' osdf:///a/desktop.qcow2 ' } });
    fireEvent.click(within(card).getByText('Launch desktop'));
    await waitFor(() => expect(createApp).toHaveBeenCalledTimes(1));
    expect(createApp.mock.calls[0][0]).toMatchObject({
      type: 'desktop',
      image_type: 'vm',
      image: 'osdf:///a/desktop.qcow2',
    });

    fireEvent.click(within(card).getByRole('radio', { name: /Container image/ }));
    expect((within(card).getByRole('textbox', { name: /^Container image/ }) as HTMLInputElement).value).toBe('example/desktop:1');
    fireEvent.click(within(card).getByText('Launch desktop'));
    await waitFor(() => expect(createApp).toHaveBeenCalledTimes(2));
    expect(createApp.mock.calls[1][0]).toMatchObject({ type: 'desktop', image: 'example/desktop:1' });
    expect(createApp.mock.calls[1][0].image_type).toBeUndefined();
  });
});
