import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, type Session } from '@/lib/api';
import {
  annexClustersFixture,
  annexGlideinsFixture,
  annexLookupFixture,
} from '@/lib/annexes.fixture';
import { chatPanelProps, resetChatPanelSpy } from '@/test/chatPanelSpy';

// The Annexes page against a mocked API: what each cluster state shows,
// the plain message when annexes are not offered, the launch form's
// checks and its Idempotency-Key, removing a glidein, the three panels, and
// what an agent's approval did.

const nav = vi.hoisted(() => ({ search: '', replace: vi.fn() }));
vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: nav.replace, push: vi.fn() }),
  useSearchParams: () => new URLSearchParams(nav.search),
  usePathname: () => '/annexes',
}));
vi.mock('@/components/ChatPanel', async () => (await import('@/test/chatPanelSpy')).chatPanelMock());

const session = vi.hoisted(() => ({ current: {} as Session }));
const m = vi.hoisted(() => ({
  clusters: vi.fn(),
  list: vi.fn(),
  launch: vi.fn(),
  remove: vi.fn(),
  test: vi.fn(),
  startTest: vi.fn(),
  lookUpAccount: vi.fn(),
  probe: vi.fn(),
  removeCluster: vi.fn(),
  customization: vi.fn(),
  saveCustomization: vi.fn(),
}));

vi.mock('@/lib/api', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api')>('@/lib/api');
  return {
    ...actual,
    api: {
      ...actual.api,
      auth: { ...actual.api.auth, me: () => Promise.resolve(session.current) },
      chat: { ...actual.api.chat, info: () => Promise.resolve({ enabled: false }) },
      annexes: {
        clusters: (opts?: unknown, signal?: AbortSignal) => m.clusters(opts, signal),
        list: () => m.list(),
        launch: (b: unknown, k: string) => m.launch(b, k),
        remove: (id: string) => m.remove(id),
        test: (id?: string) => m.test(id),
        startTest: (b: unknown) => m.startTest(b),
        lookUpAccount: (b: unknown) => m.lookUpAccount(b),
        customization: (c: string, a: string) => m.customization(c, a),
        saveCustomization: (c: string, a: string, b: unknown) => m.saveCustomization(c, a, b),
      },
      clusters: {
        probe: (n: string) => m.probe(n),
        remove: (n: string) => m.removeCluster(n),
      },
    },
  };
});

const NOW = Math.floor(Date.now() / 1000);
const INSTALL = 'https://ap.example.edu/agent/install.sh';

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
  resetChatPanelSpy();
  session.current = {
    authenticated: true,
    username: 'e2e',
    is_admin: false,
    annexes: true,
    site_agent_install_url: INSTALL,
  };
  m.clusters.mockResolvedValue(annexClustersFixture(NOW));
  m.list.mockResolvedValue(annexGlideinsFixture(NOW));
  m.test.mockRejectedValue(new ApiError(404, 'You have no annex test job'));
  m.customization.mockImplementation((cluster: string, annex: string) =>
    Promise.resolve({ cluster, annex_name: annex, job_attributes: {}, batch_args: '', execute_config: '' }),
  );
});

// fieldError is a server refusal of one field of a customization.
function fieldError(field: string, message: string): ApiError {
  const err = new ApiError(400, message);
  err.field = field;
  return err;
}

describe('the clusters', () => {
  it('shows each state and what to do about it', async () => {
    await renderPage();
    const anvil = await screen.findByTestId('cluster-agent:anvil');
    expect(within(anvil).getByText('Ready')).toBeInTheDocument();
    expect(anvil).toHaveTextContent('Agent online on login03.anvil.rcac.purdue.edu');

    // An agent away that never reported: when it was last seen, and the
    // install line with this server's URL -- not the API path the
    // server's own reason names.
    const delta = screen.getByTestId('cluster-agent:delta');
    expect(within(delta).getByText('Not ready')).toBeInTheDocument();
    expect(delta).toHaveTextContent('Agent last seen 3h ago on dt-login01.delta.ncsa.illinois.edu');
    expect(delta).toHaveTextContent('Start it again on dt-login01.delta.ncsa.illinois.edu with htcondor-site-agent start');
    expect(delta).toHaveTextContent(`curl -fsSL ${INSTALL} | sh`);
    expect(delta).not.toHaveTextContent('/api/v1/');

    // TACC not connected: the link that connects it.
    const stampede = screen.getByTestId('cluster-tapis:stampede3');
    expect(within(stampede).getByText('Not connected')).toBeInTheDocument();
    expect(within(stampede).getByRole('link', { name: 'Connect TACC' })).toHaveAttribute(
      'href',
      '/api/v1/connect/site:tacc',
    );
    expect(within(stampede).getByRole('link', { name: 'Connectors' })).toHaveAttribute('href', '/connectors');
  });

  it('offers to ask an online agent again when it has not reported', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[1].agent!.online = true;
    m.clusters.mockResolvedValue(list);
    m.probe.mockResolvedValue({ task_id: 't1' });
    await renderPage();
    const delta = await screen.findByTestId('cluster-agent:delta');
    expect(delta).toHaveTextContent("The agent has not reported this cluster's partitions yet.");
    fireEvent.click(within(delta).getByRole('button', { name: 'Check again' }));
    await waitFor(() => expect(m.probe).toHaveBeenCalledWith('delta'));
  });

  it("says a cluster that is neither Slurm nor HTCondor cannot have annexes, in the server's words", async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[1] = {
      ...list.clusters[1],
      not_ready: 'Annexes need Slurm or HTCondor, and cluster delta runs pbs.',
      agent: { ...list.clusters[1].agent!, online: true, batch_system: 'pbs' },
    };
    m.clusters.mockResolvedValue(list);
    await renderPage();
    const delta = await screen.findByTestId('cluster-agent:delta');
    expect(delta).toHaveTextContent('Annexes need Slurm or HTCondor, and cluster delta runs pbs.');
    expect(delta).not.toHaveTextContent('partitions yet');
  });

  it('shows an HTCondor pool with queues as ready, and one without as waiting for its slots', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[0] = {
      ...list.clusters[0],
      accounts: undefined,
      default_account: undefined,
      agent: { ...list.clusters[0].agent!, batch_system: 'htcondor' },
    };
    list.clusters[1] = { ...list.clusters[1], agent: { ...list.clusters[1].agent!, online: true, batch_system: 'htcondor' } };
    m.clusters.mockResolvedValue(list);
    await renderPage();
    const anvil = await screen.findByTestId('cluster-agent:anvil');
    expect(within(anvil).getByText('Ready')).toBeInTheDocument();
    expect(anvil).toHaveTextContent('HTCondor pool · 3 queues');
    const delta = screen.getByTestId('cluster-agent:delta');
    expect(delta).toHaveTextContent("The agent has not reported the slots of this cluster's HTCondor pool yet.");
    expect(within(delta).getByRole('button', { name: 'Check again' })).toBeInTheDocument();
  });

  it('shows an HTCondor-CE as ready, with its collector and nothing to remove', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters.push({
      id: 'ce:osg',
      kind: 'ce',
      name: 'osg',
      title: 'OSG CE',
      ready: true,
      queues: [{ name: 'default', label: "The CE's default route", max_hours: 167, max_nodes: 32, cores: 1, max_cores: 4096, default: true }],
      default_queue: 'default',
      default_annex_name: 'osg-e2e',
      ce: { schedd: 'ce.example.org', collector: 'ce.example.org:9619' },
    });
    m.clusters.mockResolvedValue(list);
    await renderPage();
    const ce = await screen.findByTestId('cluster-ce:osg');
    expect(within(ce).getByText('Ready')).toBeInTheDocument();
    expect(ce).toHaveTextContent('HTCondor-CE');
    expect(ce).toHaveTextContent('ce.example.org:9619 · 1 queue');
    expect(within(ce).queryByRole('button', { name: 'Remove' })).toBeNull();
  });

  it('waits for an agent that has never connected, with what to do if it does not', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[1].agent = { online: false };
    m.clusters.mockResolvedValue(list);
    await renderPage();
    const delta = await screen.findByTestId('cluster-agent:delta');
    expect(delta).toHaveTextContent('Waiting for the agent to connect. If it does not, start it on the login node with htcondor-site-agent start');
    expect(delta).toHaveTextContent(`curl -fsSL ${INSTALL} | sh`);
  });

  it('offers no install line to someone who may not enroll', async () => {
    session.current = { ...session.current, site_agent_install_url: undefined };
    await renderPage();
    const delta = await screen.findByTestId('cluster-agent:delta');
    expect(delta).not.toHaveTextContent('curl');
    expect(screen.queryByRole('heading', { name: 'Add a cluster' })).not.toBeInTheDocument();
  });

  it('shows why a kind of cluster is missing, but not that site agents are off', async () => {
    m.clusters.mockResolvedValue({
      ...annexClustersFixture(NOW),
      notes: [
        { code: 'site_agents_off', text: 'Your own clusters need site agents (HTTP_API_SITE_AGENT).' },
        { code: 'no_tapis_connector', text: 'This access point has no Tapis connector open to you.' },
      ],
    });
    await renderPage();
    expect(await screen.findByText('This access point has no Tapis connector open to you.')).toBeInTheDocument();
    expect(screen.queryByText(/HTTP_API_SITE_AGENT/)).not.toBeInTheDocument();
  });

  it('tells the assistant what it shows', async () => {
    await renderPage();
    await screen.findByTestId('cluster-agent:anvil');
    await waitFor(() => expect(chatPanelProps().pageContext).toContain('Annexes (2 glideins'));
    expect(chatPanelProps().page).toBe('annexes');
    expect(chatPanelProps().pageContext).toContain('not ready: the TACC account is not connected');
  });
});

describe('a TACC account', () => {
  it('shows what the lookup found, and looks it up again', async () => {
    m.lookUpAccount.mockResolvedValue(annexLookupFixture(NOW));
    await renderPage();
    const vista = await screen.findByTestId('tacc-account-vista');
    expect(vista).toHaveTextContent('TG-ABC123456 — 1234.5 SUs, expires 2027-06-30');
    expect(vista).toHaveTextContent('CDA24001 — 0 SUs, expires 2026-12-31');
    expect(vista).toHaveTextContent('$SCRATCH /scratch/01234/e2e · Looked up 2d ago');
    // Not connected: nothing to look up.
    expect(screen.queryByTestId('tacc-account-stampede3')).not.toBeInTheDocument();

    fireEvent.click(within(vista).getByRole('button', { name: 'Look up again' }));
    await waitFor(() => expect(m.lookUpAccount).toHaveBeenCalledWith({ cluster: 'tapis:vista', connector: 'site:tacc' }));
    expect(await within(vista).findByText(/Looking up your allocations on Vista/)).toBeInTheDocument();
    expect(within(vista).queryByRole('button', { name: /Look up/ })).not.toBeInTheDocument();
  });

  it('follows a running lookup: asks again with the version it has, and shows what the server answers', async () => {
    const running = annexClustersFixture(NOW);
    running.clusters[3].tapis!.account_lookup = annexLookupFixture(NOW);
    running.version = 'v1';
    let answer: (l: typeof running) => void = () => {};
    m.clusters.mockReturnValue(new Promise(() => {}));
    m.clusters.mockResolvedValueOnce(running);
    m.clusters.mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
    await renderPage();
    expect(await screen.findByTestId('tacc-account-vista')).toHaveTextContent('Looking up your allocations on Vista');
    await waitFor(() => expect(m.clusters).toHaveBeenCalledTimes(2));
    expect(m.clusters.mock.calls[0][0]).toBeUndefined();
    expect(m.clusters.mock.calls[1][0]).toEqual({ wait: '30s', after: 'v1' });

    const done = annexClustersFixture(NOW);
    done.version = 'v2';
    act(() => answer(done));
    await waitFor(() => expect(screen.getByTestId('tacc-account-vista')).toHaveTextContent('Looked up 2d ago'));
    await waitFor(() => expect(m.clusters).toHaveBeenCalledTimes(3));
    expect(m.clusters.mock.calls[2][0]).toEqual({ wait: '30s', after: 'v2' });
  });

  it('offers a way out of a lookup the server would replace', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[3].tapis!.account_lookup = {
      ...annexLookupFixture(NOW),
      submitted_at: new Date((NOW - 7200) * 1000).toISOString(),
    };
    m.clusters.mockResolvedValue(list);
    m.lookUpAccount.mockResolvedValue(annexLookupFixture(NOW));
    await renderPage();
    const row = await screen.findByTestId('tacc-account-vista');
    expect(row).toHaveTextContent('The lookup on Vista has not finished after 2h. Looking up again replaces it.');
    expect(row).not.toHaveTextContent('This takes about a minute');
    fireEvent.click(within(row).getByRole('button', { name: 'Look up again' }));
    await waitFor(() => expect(m.lookUpAccount).toHaveBeenCalledWith({ cluster: 'tapis:vista', connector: 'site:tacc' }));
  });

  it('offers the lookup on a connected cluster never looked up, and says why one failed', async () => {
    const list = annexClustersFixture(NOW);
    const vista = list.clusters[3];
    vista.accounts = undefined;
    vista.allocations = undefined;
    vista.tapis = {
      ...vista.tapis!,
      scratch: undefined,
      account_checked_at: undefined,
      account_lookup: {
        job_id: '1201.0',
        cluster: 'tapis:vista',
        job_status: 5,
        running: false,
        failed: true,
        message: 'Log in to Vista over SSH once, then look up your account again',
      },
    };
    m.clusters.mockResolvedValue(list);
    await renderPage();
    const row = await screen.findByTestId('tacc-account-vista');
    expect(row).toHaveTextContent('Your allocations on Vista have not been looked up.');
    expect(row).toHaveTextContent('Log in to Vista over SSH once');
    expect(within(row).getByRole('button', { name: 'Look up my allocations' })).toBeInTheDocument();
  });
});

describe('when annexes are not offered', () => {
  it('says so for a server with annexes off (503)', async () => {
    m.clusters.mockRejectedValue(new ApiError(503, 'Annexes are not enabled on this server (HTTP_API_ANNEX)'));
    await renderPage();
    expect(await screen.findByTestId('annexes-unavailable')).toHaveTextContent(
      'Annexes are not turned on for this access point.',
    );
    expect(screen.queryByRole('heading', { name: 'Launch' })).not.toBeInTheDocument();
    expect(screen.queryByText(/HTTP_API_ANNEX/)).not.toBeInTheDocument();
  });

  it('says so in multi-AP mode (501)', async () => {
    m.clusters.mockRejectedValue(new ApiError(501, "Annexes are not available in multi-AP mode: a glidein's token..."));
    await renderPage();
    expect(await screen.findByTestId('annexes-unavailable')).toHaveTextContent(
      'Annexes are not available on this server: it serves several access points.',
    );
    expect(screen.queryByText(/token/)).not.toBeInTheDocument();
  });

  it('asks nothing when the session says they are off, and still offers the install line', async () => {
    session.current = { ...session.current, annexes: false };
    await renderPage();
    expect(await screen.findByTestId('annexes-unavailable')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Add a cluster' })).toBeInTheDocument();
    expect(m.clusters).not.toHaveBeenCalled();
    expect(m.list).not.toHaveBeenCalled();
  });
});

describe('launching', () => {
  async function form() {
    await renderPage();
    return screen.findByRole('form', { name: 'Launch an annex' });
  }

  it('refuses values beyond the queue before sending anything', async () => {
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Queue'), { target: { value: 'debug' } });
    fireEvent.change(within(f).getByLabelText('Glideins'), { target: { value: '5' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText('Glideins on debug: a whole number from 1 to 2.')).toBeInTheDocument();
    expect(m.launch).not.toHaveBeenCalled();
  });

  it('offers GPUs per glidein only on a queue with GPUs, held to what its nodes have', async () => {
    m.launch.mockResolvedValue({
      cluster_id: 1251,
      job_ids: ['1251.0'],
      cluster: 'agent:anvil',
      annex_name: 'anvil-e2e',
      queue: 'gpu',
      nodes: 1,
      hours: 4,
      cores: 128,
      gpus: 2,
    });
    const f = await form();
    expect(within(f).queryByLabelText('GPUs per glidein')).not.toBeInTheDocument();
    fireEvent.change(within(f).getByLabelText('Queue'), { target: { value: 'gpu' } });
    const gpus = within(f).getByLabelText('GPUs per glidein');
    expect(gpus).toHaveAttribute('max', '4');
    expect(f).toHaveTextContent('At most 4 GPUs (a100).');
    fireEvent.change(gpus, { target: { value: '5' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText('GPUs per glidein on gpu: a whole number from 0 to 4.')).toBeInTheDocument();
    expect(m.launch).not.toHaveBeenCalled();

    fireEvent.change(gpus, { target: { value: '2' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText(/Launched 1 glidein with 2 GPUs each of annex/)).toBeInTheDocument();
    expect(m.launch.mock.calls[0][0]).toMatchObject({ cluster: 'agent:anvil', queue: 'gpu', gpus: 2 });
  });

  it('says a whole-node queue comes with its GPUs, and asks for no count', async () => {
    const list = annexClustersFixture(NOW);
    const stampede = list.clusters[2];
    list.clusters[2] = { ...stampede, ready: true, not_ready: undefined, tapis: { ...stampede.tapis!, connected: true } };
    m.clusters.mockResolvedValue(list);
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'tapis:stampede3' } });
    fireEvent.change(within(f).getByLabelText('Queue'), { target: { value: 'pvc' } });
    expect(f).toHaveTextContent('4 GPUs (Intel Max 1550) per node, which come with it. Jobs that request GPUs do not run here.');
    expect(within(f).queryByLabelText('GPUs per glidein')).not.toBeInTheDocument();
  });

  it('sends a key per submission, the same one for a retry, and shows the refusal', async () => {
    m.launch.mockRejectedValueOnce(new ApiError(502, 'Could not reach the schedd'));
    m.launch.mockRejectedValueOnce(new ApiError(400, 'Partition shared on anvil is down, not up'));
    m.launch.mockResolvedValueOnce({
      cluster_id: 1250,
      job_ids: ['1250.0', '1250.1'],
      cluster: 'agent:anvil',
      annex_name: 'anvil-e2e',
      queue: 'shared',
      nodes: 2,
      hours: 4,
      cores: 128,
    });
    const f = await form();
    const launch = () => fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));

    launch();
    expect(await within(f).findByText('Could not reach the schedd')).toBeInTheDocument();
    // The same submission again: it may have launched, so the same key.
    launch();
    expect(await within(f).findByText('Partition shared on anvil is down, not up')).toBeInTheDocument();
    const [first, second] = m.launch.mock.calls;
    expect(first[1]).toMatch(/^annex-/);
    expect(second[1]).toBe(first[1]);
    expect(first[0]).toMatchObject({ cluster: 'agent:anvil', queue: 'shared', nodes: 1, hours: 4, project: 'abc123' });

    // Refused outright, then changed: a new submission, a new key.
    fireEvent.change(within(f).getByLabelText('Glideins'), { target: { value: '2' } });
    launch();
    expect(await within(f).findByText(/Launched 2 glideins of annex/)).toHaveTextContent('jobs 1250.0, 1250.1');
    const third = m.launch.mock.calls[2];
    expect(third[1]).not.toBe(first[1]);
    expect(third[0]).toMatchObject({ nodes: 2 });
  });

  it('offers TACC allocations as a choice, and sends the $SCRATCH and Tapis system given', async () => {
    m.launch.mockResolvedValue({
      cluster_id: 1251,
      job_ids: ['1251.0'],
      cluster: 'tapis:vista',
      annex_name: 'vista-e2e',
      queue: 'gh',
      nodes: 1,
      hours: 4,
      cores: 72,
    });
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'tapis:vista' } });
    const allocation = within(f).getByLabelText('Allocation');
    expect(within(allocation).getByRole('option', { name: 'TG-ABC123456 — 1234.5 SUs, expires 2027-06-30' })).toBeInTheDocument();
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText('Choose the allocation to charge.')).toBeInTheDocument();
    expect(m.launch).not.toHaveBeenCalled();

    fireEvent.change(allocation, { target: { value: 'TG-ABC123456' } });
    expect(within(f).getByLabelText('$SCRATCH directory')).toHaveAttribute('placeholder', '/scratch/01234/e2e');
    expect(within(f).getByLabelText('Tapis system to copy')).toHaveAttribute('placeholder', 'vista-tapis');
    fireEvent.change(within(f).getByLabelText('$SCRATCH directory'), { target: { value: '/scratch/09876/e2e/' } });
    fireEvent.change(within(f).getByLabelText('Tapis system to copy'), { target: { value: 'vista-tapis-test' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).toMatchObject({
      cluster: 'tapis:vista',
      connector: 'site:tacc',
      project: 'TG-ABC123456',
      scratch: '/scratch/09876/e2e',
      tapis_system: 'vista-tapis-test',
    });
  });

  it('takes a TACC allocation the lookup did not list', async () => {
    m.launch.mockResolvedValue({
      cluster_id: 1253, job_ids: ['1253.0'], cluster: 'tapis:vista', annex_name: 'vista-e2e',
      queue: 'gh', nodes: 1, hours: 4, cores: 72,
    });
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'tapis:vista' } });
    fireEvent.change(within(f).getByLabelText('Allocation'), { target: { value: '\u0000another' } });
    const typed = within(f).getByLabelText('Allocation');
    expect(typed.tagName).toBe('INPUT');
    fireEvent.change(typed, { target: { value: 'TG-NEW000001' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).toMatchObject({ cluster: 'tapis:vista', project: 'TG-NEW000001' });
    fireEvent.click(within(f).getByRole('button', { name: 'Choose from your allocations' }));
    expect(within(f).getByLabelText('Allocation').tagName).toBe('SELECT');
  });

  it('takes the only allocation a lookup finds while the form is open', async () => {
    const before = annexClustersFixture(NOW);
    const vista = before.clusters[3];
    vista.accounts = undefined;
    vista.allocations = undefined;
    vista.tapis = { ...vista.tapis!, account_checked_at: undefined, account_lookup: undefined };
    before.version = 'v1';
    let answer: (l: typeof before) => void = () => {};
    m.clusters.mockReturnValue(new Promise(() => {}));
    m.clusters.mockResolvedValueOnce(before);
    m.clusters.mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'tapis:vista' } });
    expect(within(f).getByLabelText('Allocation')).toHaveValue('');

    const after = annexClustersFixture(NOW);
    after.clusters[3].accounts = ['TG-ABC123456'];
    after.clusters[3].default_account = 'TG-ABC123456';
    after.clusters[3].allocations = [{ name: 'TG-ABC123456', sus: '1234.5', expires: '2027-06-30' }];
    after.version = 'v2';
    act(() => answer(after));
    await waitFor(() => expect(screen.getByTestId('tacc-account-vista')).toHaveTextContent('Looked up 2d ago'));
    m.launch.mockResolvedValue({
      cluster_id: 1252, job_ids: ['1252.0'], cluster: 'tapis:vista', annex_name: 'vista-e2e',
      queue: 'gh', nodes: 1, hours: 4, cores: 72,
    });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).toMatchObject({ cluster: 'tapis:vista', project: 'TG-ABC123456' });
  });

  it('says a repeated launch was already sent, without the key', async () => {
    const dup = new ApiError(409, 'idempotency key "annex-x" is already in use by job 1250.0, which is queued');
    dup.duplicate = { job_id: '1250.0' };
    m.launch.mockRejectedValue(dup);
    const f = await form();
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText(/This launch was already sent \(job 1250\.0\)/)).toBeInTheDocument();
    expect(within(f).queryByText(/idempotency/)).not.toBeInTheDocument();
  });
});

describe('customizing at launch', () => {
  const launched = {
    cluster_id: 1252,
    job_ids: ['1252.0'],
    cluster: 'agent:anvil',
    annex_name: 'anvil-e2e',
    queue: 'shared',
    nodes: 1,
    hours: 4,
    cores: 128,
  };
  async function form() {
    await renderPage();
    return screen.findByRole('form', { name: 'Launch an annex' });
  }

  it('customizes an annex on an HTCondor-CE: what is saved, without batch options or an allocation', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters.push({
      id: 'ce:osg',
      kind: 'ce',
      name: 'osg',
      title: 'OSG CE',
      ready: true,
      queues: [{ name: 'default', max_hours: 96, max_nodes: 32, cores: 1, max_cores: 4096, default: true }],
      default_queue: 'default',
      default_annex_name: 'osg-e2e',
      ce: { schedd: 'ce.example.org', collector: 'ce.example.org:9619' },
    });
    m.clusters.mockResolvedValue(list);
    m.customization.mockImplementation((cluster: string, annex: string) =>
      Promise.resolve({ cluster, annex_name: annex, job_attributes: { ProjectName: '"PATh"' }, batch_args: '', execute_config: '' }),
    );
    m.launch.mockResolvedValue({ ...launched, cluster: 'ce:osg', annex_name: 'osg-e2e', queue: 'default', cores: 1 });
    const f = await form();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'ce:osg' } });
    const attrs = within(f).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toHaveValue('ProjectName = "PATh"'));
    expect(m.customization).toHaveBeenCalledWith('ce:osg', 'osg-e2e');
    expect(attrs).toBeEnabled();
    expect(within(f).getByLabelText('Execute-point configuration')).toBeEnabled();
    expect(within(f).queryByLabelText('Extra sbatch options')).toBeNull();
    expect(within(f).queryByLabelText('Allocation')).toBeNull();
    expect(within(f).queryByText(/Could not read what is saved/)).toBeNull();
    fireEvent.change(within(f).getByLabelText('Execute-point configuration'), { target: { value: 'A = 1' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).toMatchObject({
      cluster: 'ce:osg',
      customize: { job_attributes: { ProjectName: '"PATh"' }, batch_args: '', execute_config: 'A = 1' },
    });
    expect(m.launch.mock.calls[0][0]).not.toHaveProperty('project');
  });

  it("fills Customize with what is saved for the annex, and sends nothing of it unchanged", async () => {
    m.customization.mockImplementation((cluster: string, annex: string) =>
      Promise.resolve({
        cluster,
        annex_name: annex,
        job_attributes: annex === 'anvil-e2e' ? { ProjectName: '"PATh-Thing"' } : {},
        batch_args: annex === 'anvil-e2e' ? '--qos=high' : '',
        execute_config: annex === 'anvil-e2e' ? 'A = 1\n' : '',
        updated_at: annex === 'anvil-e2e' ? '2026-12-01T00:00:00Z' : undefined,
      }),
    );
    m.launch.mockResolvedValue({ ...launched, customize: { job_attributes: { ProjectName: '"PATh-Thing"' }, batch_args: '--qos=high' } });
    const f = await form();
    await waitFor(() => expect(within(f).getByLabelText('Glidein job attributes')).toHaveValue('ProjectName = "PATh-Thing"'));
    expect(m.customization).toHaveBeenCalledWith('agent:anvil', 'anvil-e2e');
    expect(within(f).getByLabelText('Extra sbatch options')).toHaveValue('--qos=high');
    expect(within(f).getByLabelText('Execute-point configuration')).toHaveValue('A = 1');
    expect(f).toHaveTextContent('Customize (saved for anvil-e2e: 1 job attribute, extra batch options, execute-point configuration)');

    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText(/With this annex's customization: 1 job attribute, extra batch options/)).toBeInTheDocument();
    expect(m.launch.mock.calls[0][0]).not.toHaveProperty('customize');

    // Another annex name has its own, here none.
    fireEvent.change(within(f).getByLabelText('Annex name'), { target: { value: 'other' } });
    await waitFor(() => expect(within(f).getByLabelText('Glidein job attributes')).toHaveValue(''));
    expect(m.customization).toHaveBeenCalledWith('agent:anvil', 'other');
  });

  it('sends a changed customization whole, checked first', async () => {
    m.launch.mockResolvedValue(launched);
    const f = await form();
    const attrs = within(f).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toBeEnabled());
    fireEvent.change(attrs, { target: { value: 'ProjectName "x"' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    expect(await within(f).findByText('Line 1: write it as Name = value.')).toBeInTheDocument();
    expect(attrs).toHaveAttribute('aria-invalid', 'true');
    expect(m.launch).not.toHaveBeenCalled();

    fireEvent.change(attrs, { target: { value: 'ProjectName = "PATh-Thing"\n\n# a note\nWeight = 2' } });
    fireEvent.change(within(f).getByLabelText('Extra sbatch options'), { target: { value: ' --qos=high ' } });
    fireEvent.change(within(f).getByLabelText('Execute-point configuration'), { target: { value: 'A = 1' } });
    expect(f).toHaveTextContent('Customize (changed; saved for this annex when you launch)');
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0].customize).toEqual({
      job_attributes: { ProjectName: '"PATh-Thing"', Weight: '2' },
      batch_args: '--qos=high',
      execute_config: 'A = 1',
    });
  });

  it("shows the server's refusal at the field it names", async () => {
    m.launch.mockRejectedValueOnce(fieldError('batch_args', 'Extra batch options: --partition is not allowed: set the queue with the launch\'s queue'));
    const f = await form();
    const batch = within(f).getByLabelText('Extra sbatch options');
    await waitFor(() => expect(batch).toBeEnabled());
    fireEvent.change(batch, { target: { value: '--partition=debug' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    const msg = await within(f).findByText(/--partition is not allowed/);
    expect(msg).toHaveAttribute('role', 'alert');
    expect(msg.closest('label')).toContainElement(batch);
    expect(batch).toHaveAttribute('aria-invalid', 'true');
    // Changing the field clears it.
    fireEvent.change(batch, { target: { value: '--qos=high' } });
    expect(within(f).queryByText(/--partition is not allowed/)).not.toBeInTheDocument();
  });

  it('lets nothing be changed or sent until what is saved has been read', async () => {
    m.customization.mockRejectedValue(new ApiError(500, 'database locked'));
    m.launch.mockResolvedValue(launched);
    const f = await form();
    expect(await within(f).findByText('Could not read what is saved for annex anvil-e2e: database locked')).toHaveAttribute(
      'role',
      'alert',
    );
    const attrs = within(f).getByLabelText('Glidein job attributes');
    expect(attrs).toBeDisabled();
    expect(within(f).getByLabelText('Extra sbatch options')).toBeDisabled();
    expect(within(f).getByLabelText('Execute-point configuration')).toBeDisabled();
    fireEvent.change(attrs, { target: { value: 'ProjectName = "x"' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).not.toHaveProperty('customize');
  });

  it('takes an empty customization where the server saves none (503)', async () => {
    m.customization.mockRejectedValue(new ApiError(503, 'This server has no application database'));
    m.launch.mockResolvedValue(launched);
    const f = await form();
    const attrs = within(f).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toBeEnabled());
    expect(within(f).queryByText(/Could not read what is saved/)).not.toBeInTheDocument();
    fireEvent.change(attrs, { target: { value: 'ProjectName = "x"' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0].customize).toEqual({ job_attributes: { ProjectName: '"x"' }, batch_args: '', execute_config: '' });
  });

  it('starts over when the annex name changes', async () => {
    m.customization.mockImplementation((cluster: string, annex: string) =>
      Promise.resolve({
        cluster,
        annex_name: annex,
        job_attributes: annex === 'other' ? { ProjectName: '"Other"' } : {},
        batch_args: '',
        execute_config: '',
      }),
    );
    m.launch.mockResolvedValue(launched);
    const f = await form();
    const attrs = within(f).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toBeEnabled());
    fireEvent.change(attrs, { target: { value: 'Typed = 1' } });
    expect(f).toHaveTextContent('Customize (changed; saved for this annex when you launch)');
    fireEvent.change(within(f).getByLabelText('Annex name'), { target: { value: 'other' } });
    await waitFor(() => expect(attrs).toHaveValue('ProjectName = "Other"'));
    expect(f).not.toHaveTextContent('(changed; saved for this annex when you launch)');
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0]).toMatchObject({ annex_name: 'other' });
    expect(m.launch.mock.calls[0][0]).not.toHaveProperty('customize');
  });

  it('offers extra submit lines, not sbatch options, on an HTCondor pool', async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[0] = { ...list.clusters[0], agent: { ...list.clusters[0].agent!, batch_system: 'htcondor' } };
    m.clusters.mockResolvedValue(list);
    m.launch.mockResolvedValue(launched);
    const f = await form();
    const lines = within(f).getByLabelText('Extra submit lines');
    expect(lines.tagName).toBe('TEXTAREA');
    expect(within(f).queryByLabelText('Extra sbatch options')).not.toBeInTheDocument();
    await waitFor(() => expect(lines).toBeEnabled());
    fireEvent.change(lines, { target: { value: '+ProjectName = "chtc"\naccounting_group = group_physics' } });
    fireEvent.click(within(f).getByRole('button', { name: 'Launch' }));
    await waitFor(() => expect(m.launch).toHaveBeenCalled());
    expect(m.launch.mock.calls[0][0].customize).toMatchObject({
      batch_args: '+ProjectName = "chtc"\naccounting_group = group_physics',
    });
  });

  it("offers no sbatch options on TACC's clusters", async () => {
    const list = annexClustersFixture(NOW);
    list.clusters[3] = { ...list.clusters[3], ready: true, not_ready: undefined, tapis: { ...list.clusters[3].tapis!, connected: true } };
    m.clusters.mockResolvedValue(list);
    const f = await form();
    expect(within(f).getByLabelText('Extra sbatch options')).toBeInTheDocument();
    fireEvent.change(within(f).getByLabelText('Cluster'), { target: { value: 'tapis:vista' } });
    expect(within(f).queryByLabelText('Extra sbatch options')).not.toBeInTheDocument();
    expect(within(f).getByLabelText('Execute-point configuration')).toBeInTheDocument();
  });
});

describe('customizing an annex', () => {
  it('loads what is saved, saves the change, and says how many queued glideins took it', async () => {
    m.customization.mockResolvedValue({
      cluster: 'agent:anvil',
      annex_name: 'anvil-e2e',
      job_attributes: { ProjectName: '"Old"' },
      batch_args: '',
      execute_config: '',
      updated_at: '2026-12-01T00:00:00Z',
    });
    m.saveCustomization.mockResolvedValue({
      cluster: 'agent:anvil',
      annex_name: 'anvil-e2e',
      job_attributes: { ProjectName: '"PATh-Thing"' },
      batch_args: '',
      execute_config: '',
      updated_at: '2026-12-05T00:00:00Z',
      queued_updated: 2,
      note: 'Glideins already running keep what they started with.',
    });
    await renderPage();
    const section = await screen.findByRole('region', { name: 'Customize an annex' });
    const row = await within(section).findByTestId('customize-anvil-e2e');
    fireEvent.click(within(row).getByRole('button', { name: 'Customize annex anvil-e2e' }));
    const editor = within(row).getByRole('form', { name: 'Customize annex anvil-e2e' });
    const attrs = within(editor).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toHaveValue('ProjectName = "Old"'));
    expect(m.customization).toHaveBeenCalledWith('agent:anvil', 'anvil-e2e');

    expect(attrs).toBeEnabled();
    fireEvent.change(attrs, { target: { value: 'ProjectName = "PATh-Thing"' } });
    fireEvent.click(within(editor).getByRole('button', { name: 'Save' }));
    expect(await within(editor).findByRole('status')).toHaveTextContent('Saved; 2 queued glideins updated.');
    expect(m.saveCustomization).toHaveBeenCalledWith('agent:anvil', 'anvil-e2e', {
      job_attributes: { ProjectName: '"PATh-Thing"' },
      batch_args: '',
      execute_config: '',
    });
  });

  it('edits an annex on an HTCondor-CE without batch options', async () => {
    const glideins = annexGlideinsFixture(NOW);
    glideins.glideins.push({
      job_id: '1260.0',
      annex_name: 'osg-e2e',
      cluster: 'ce:osg',
      kind: 'ce',
      title: 'OSG CE',
      submitted_at: new Date((NOW - 600) * 1000).toISOString(),
      job_status: 1,
      message: 'In OSG CE’s queue',
      launcher: 'server',
    });
    m.list.mockResolvedValue(glideins);
    await renderPage();
    const row = await screen.findByTestId('customize-osg-e2e');
    expect(row).toHaveTextContent('osg-e2e on osg');
    fireEvent.click(within(row).getByRole('button', { name: 'Customize annex osg-e2e' }));
    const editor = within(row).getByRole('form', { name: 'Customize annex osg-e2e' });
    await waitFor(() => expect(within(editor).getByLabelText('Glidein job attributes')).toBeEnabled());
    expect(m.customization).toHaveBeenCalledWith('ce:osg', 'osg-e2e');
    expect(within(editor).queryByLabelText('Extra sbatch options')).toBeNull();
    expect(within(editor).getByLabelText('Execute-point configuration')).toBeEnabled();
  });

  it("shows the server's refusal at the field it names", async () => {
    m.saveCustomization.mockRejectedValue(fieldError('job_attributes', 'TargetAnnexName cannot be set on glidein jobs: the server sets it on every glidein job'));
    await renderPage();
    const row = await screen.findByTestId('customize-anvil-e2e');
    fireEvent.click(within(row).getByRole('button', { name: 'Customize annex anvil-e2e' }));
    const editor = within(row).getByRole('form', { name: 'Customize annex anvil-e2e' });
    const attrs = within(editor).getByLabelText('Glidein job attributes');
    await waitFor(() => expect(attrs).toBeEnabled());
    fireEvent.change(attrs, { target: { value: 'TargetAnnexName = "x"' } });
    fireEvent.click(within(editor).getByRole('button', { name: 'Save' }));
    const msg = await within(editor).findByText(/TargetAnnexName cannot be set/);
    expect(msg.closest('label')).toContainElement(attrs);
    expect(within(editor).queryByRole('status')).not.toBeInTheDocument();
  });
});

describe('customizing an annex that cannot be read', () => {
  it('shows why, and offers nothing to change or save', async () => {
    m.customization.mockRejectedValue(new ApiError(500, 'database locked'));
    await renderPage();
    const row = await screen.findByTestId('customize-anvil-e2e');
    fireEvent.click(within(row).getByRole('button', { name: 'Customize annex anvil-e2e' }));
    const editor = within(row).getByRole('form', { name: 'Customize annex anvil-e2e' });
    expect(await within(editor).findByText('Could not read what is saved for annex anvil-e2e: database locked')).toBeInTheDocument();
    expect(within(editor).getByLabelText('Glidein job attributes')).toBeDisabled();
    expect(within(editor).getByLabelText('Execute-point configuration')).toBeDisabled();
    const save = within(editor).getByRole('button', { name: 'Save' });
    expect(save).toBeDisabled();
    fireEvent.submit(editor);
    expect(m.saveCustomization).not.toHaveBeenCalled();
  });
});

describe('your annexes', () => {
  it('shows a failed glidein with its error, and removes only after confirming', async () => {
    m.remove.mockResolvedValue(undefined);
    await renderPage();
    const failed = await screen.findByTestId('annex-1230.0');
    expect(failed).toHaveTextContent('Disk quota exceeded');
    expect(within(failed).getByText('Failed')).toBeInTheDocument();

    const running = screen.getByTestId('annex-1234.0');
    fireEvent.click(within(running).getByRole('button', { name: 'Remove glidein 1234.0' }));
    expect(m.remove).not.toHaveBeenCalled();
    fireEvent.click(within(running).getByRole('button', { name: 'Stop glidein' }));
    await waitFor(() => expect(m.remove).toHaveBeenCalledWith('1234.0'));
    // A finished glidein is cleared, not stopped.
    expect(within(failed).getByRole('button', { name: 'Clear glidein 1230.0' })).toBeInTheDocument();
  });

  it('says whether a running glidein has joined', async () => {
    const list = annexGlideinsFixture(NOW);
    list.glideins.push({ ...list.glideins[0], job_id: '1234.1', joined: false, machine: undefined });
    m.list.mockResolvedValue(list);
    await renderPage();
    expect(await screen.findByTestId('annex-1234.0')).toHaveTextContent('Joined as a345.anvil.rcac.purdue.edu');
    expect(screen.getByTestId('annex-1234.1')).toHaveTextContent('Not joined yet');
    expect(screen.getByTestId('annex-1230.0')).not.toHaveTextContent(/joined/i);
    await waitFor(() => expect(chatPanelProps().pageContext).toContain('Joined as a345.anvil.rcac.purdue.edu.'));
  });

  it('runs a test job on an annex and shows its output', async () => {
    m.startTest.mockResolvedValue({
      job_id: '1240.0',
      annex_name: 'anvil-e2e',
      cluster: 'agent:anvil',
      job_status: 4,
      done: true,
      message: 'Test job 1240.0 ran on your annex',
      output: 'Ran on a345.anvil',
    });
    await renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Run test job' }));
    await waitFor(() => expect(m.startTest).toHaveBeenCalledWith({ cluster: 'agent:anvil', annex_name: 'anvil-e2e' }));
    expect(await screen.findByText('Ran on a345.anvil')).toBeInTheDocument();
    const status = within(screen.getByTestId('annex-test')).getByRole('status');
    expect(status).toHaveTextContent('Test job 1240.0 ran on your annex:');
    expect(within(status).getByRole('link', { name: '1240.0' })).toHaveAttribute('href', '/jobs/1240.0');
  });

  it('links a test job whose message does not name it', async () => {
    m.startTest.mockResolvedValue({
      job_id: '1241.0',
      annex_name: 'anvil-e2e',
      cluster: 'agent:anvil',
      job_status: 1,
      message: 'Waiting for a glidein',
    });
    await renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Run test job' }));
    const status = await within(await screen.findByTestId('annex-test')).findByRole('status');
    expect(within(status).getByRole('link', { name: '1241.0' })).toHaveAttribute('href', '/jobs/1241.0');
  });

  it('links each glidein to its job page', async () => {
    await renderPage();
    const row = await screen.findByTestId('annex-1234.0');
    expect(within(row).getByRole('link', { name: '1234.0' })).toHaveAttribute('href', '/jobs/1234.0');
  });
});

describe('adding a cluster', () => {
  it('is part of Clusters, with the install line and no code box', async () => {
    await renderPage();
    const clustersPanel = await screen.findByRole('region', { name: 'Clusters' });
    const add = within(clustersPanel).getByRole('region', { name: 'Add a cluster' });
    expect(within(add).getByRole('heading', { level: 3, name: 'Add a cluster' })).toBeInTheDocument();
    expect(add).toHaveTextContent(`curl -fsSL ${INSTALL} | sh`);
    expect(within(add).queryByRole('textbox')).not.toBeInTheDocument();
  });

  it('says what an approval did, then takes it out of the address bar', async () => {
    nav.search = 'added=expanse-gpu&replaced=1';
    await renderPage();
    expect(await screen.findByRole('status')).toHaveTextContent(
      'Cluster expanse-gpu added, replacing its previous agent.',
    );
    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/annexes'));
  });

  it('says nothing for a name that is not a cluster name', async () => {
    nav.search = 'added=' + encodeURIComponent('Your account is locked');
    await renderPage();
    await screen.findByRole('region', { name: 'Clusters' });
    expect(screen.queryByText(/account is locked/)).not.toBeInTheDocument();
  });
});

describe('the layout', () => {
  it('groups the page into Clusters, Launch and Your annexes, with the test under annexes', async () => {
    await renderPage();
    const panels = (await screen.findAllByRole('heading', { level: 2 })).map((h) => h.textContent);
    expect(panels).toEqual(['Clusters', 'Launch', 'Your annexes']);
    const annexesPanel = screen.getByRole('region', { name: 'Your annexes' });
    expect(within(annexesPanel).getByRole('heading', { level: 3, name: 'Test an annex' })).toBeInTheDocument();
    expect(within(annexesPanel).getByRole('heading', { level: 3, name: 'Customize an annex' })).toBeInTheDocument();
  });
});
