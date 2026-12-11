import { describe, expect, it } from 'vitest';
import { ApiError, type AnnexCluster } from './api';
import {
  allocationLabel,
  annexesChatContext,
  LOOKUP_STALE_MS,
  lookupFollowing,
  lookupStuck,
  sentence,
  approvalNotice,
  batchArgsLabel,
  batchSystemName,
  clusterState,
  customizeFieldOf,
  customizeFormOf,
  customizeRequest,
  customizeSummary,
  EMPTY_CUSTOMIZE,
  formFor,
  installCommand,
  unavailableText,
  validateLaunch,
  withQueue,
  withUntilRemoved,
} from './annexes';
import { annexClustersFixture, annexGlideinsFixture } from './annexes.fixture';

const NOW = 1_800_000_000;
const list = annexClustersFixture(NOW);
const [anvil, delta, stampede, vista] = list.clusters;
const limits = list.limits;

function connected(c: AnnexCluster): AnnexCluster {
  return { ...c, ready: true, not_ready: undefined, tapis: { ...c.tapis!, connected: true } };
}

describe('the launch form checks the queue limits before sending', () => {
  it('fills the defaults the server would', () => {
    const { errors, request } = validateLaunch(formFor(anvil, limits), anvil, limits);
    expect(errors).toEqual({});
    expect(request).toEqual({
      cluster: 'agent:anvil',
      queue: 'shared',
      nodes: 1,
      hours: 4,
      idle_minutes: 10,
      annex_name: 'anvil-e2e',
      project: 'abc123',
    });
  });

  it('refuses more glideins than the queue allows', () => {
    const form = { ...formFor(anvil, limits), queue: 'debug', nodes: '3', hours: '1' };
    const { errors, request } = validateLaunch(form, anvil, limits);
    expect(request).toBeUndefined();
    expect(errors.nodes).toBe('Glideins on debug: a whole number from 1 to 2.');
  });

  it('refuses more hours than the queue allows, and the annex allows', () => {
    const form = { ...formFor(anvil, limits), hours: '97' };
    expect(validateLaunch(form, anvil, limits).errors.hours).toBe('Hours on shared: a whole number from 1 to 96.');
    const capped = { ...limits, max_hours: 48 };
    expect(validateLaunch({ ...form, hours: '49' }, anvil, capped).errors.hours).toMatch(/from 1 to 48/);
  });

  it('refuses cores beyond a node, and anything not a whole number', () => {
    const form = formFor(anvil, limits);
    expect(validateLaunch({ ...form, cores: '129' }, anvil, limits).errors.cores).toMatch(/from 1 to 128/);
    expect(validateLaunch({ ...form, nodes: '1.5' }, anvil, limits).errors.nodes).toBeDefined();
    expect(validateLaunch({ ...form, nodes: '0' }, anvil, limits).errors.nodes).toBeDefined();
    expect(validateLaunch({ ...form, cores: '64' }, anvil, limits).request?.cores).toBe(64);
  });

  it('refuses an allocation the cluster does not list, in any case', () => {
    const form = formFor(anvil, limits);
    expect(validateLaunch({ ...form, project: 'nope' }, anvil, limits).errors.project).toBe(
      'anvil lists no allocation nope for you.',
    );
    expect(validateLaunch({ ...form, project: 'XYZ789' }, anvil, limits).errors.project).toBeUndefined();
  });

  it('refuses a bad annex name and idle time', () => {
    const form = formFor(anvil, limits);
    expect(validateLaunch({ ...form, annexName: 'has space' }, anvil, limits).errors.annexName).toBeDefined();
    expect(validateLaunch({ ...form, idleMinutes: '1441' }, anvil, limits).errors.idleMinutes).toMatch(/1 to 1440/);
  });

  it('sends an HTCondor tarball only when one is given, and only an http(s) URL', () => {
    const form = formFor(anvil, limits);
    expect(validateLaunch(form, anvil, limits).request?.tarball_url).toBeUndefined();
    expect(
      validateLaunch({ ...form, tarballURL: ' https://example.org/condor.tar.gz ' }, anvil, limits).request?.tarball_url,
    ).toBe('https://example.org/condor.tar.gz');
    for (const bad of ['ftp://example.org/c.tgz', 'https://example.org/a b.tgz', "https://example.org/'x"]) {
      expect(validateLaunch({ ...form, tarballURL: bad }, anvil, limits).errors.tarballURL).toBeDefined();
    }
  });

  it('refuses a queue that is not up, and a cluster that is not ready', () => {
    const down: AnnexCluster = {
      ...anvil,
      queues: anvil.queues.map((q) => (q.name === 'shared' ? { ...q, available: 'drain' } : q)),
    };
    expect(validateLaunch(formFor(down, limits), down, limits).errors.queue).toBe('shared is drain, not up.');
    expect(validateLaunch(formFor(delta, limits), delta, limits).errors.cluster).toBe('delta is not ready.');
  });

  it('moves the hours down to a shorter queue', () => {
    const form = { ...formFor(anvil, limits), hours: '12' };
    expect(withQueue(form, anvil, 'debug', limits).hours).toBe('2');
    expect(withQueue({ ...form, hours: '1' }, anvil, 'debug', limits).hours).toBe('1');
  });

  it('asks for GPUs only on a queue whose nodes have them, and no more than they have', () => {
    const form = withQueue(formFor(anvil, limits), anvil, 'gpu', limits);
    expect(form.gpus).toBe('');
    expect(validateLaunch(form, anvil, limits).request?.gpus).toBeUndefined();
    expect(validateLaunch({ ...form, gpus: '0' }, anvil, limits).request?.gpus).toBeUndefined();
    expect(validateLaunch({ ...form, gpus: '2' }, anvil, limits).request).toMatchObject({ queue: 'gpu', gpus: 2 });
    expect(validateLaunch({ ...form, gpus: '5' }, anvil, limits).errors.gpus).toBe(
      'GPUs per glidein on gpu: a whole number from 0 to 4.',
    );
    expect(validateLaunch({ ...form, gpus: '1.5' }, anvil, limits).errors.gpus).toMatch(/from 0 to 4/);
    expect(validateLaunch({ ...form, gpus: '-1' }, anvil, limits).errors.gpus).toMatch(/from 0 to 4/);
    // A queue without GPUs.
    const shared = formFor(anvil, limits);
    expect(validateLaunch({ ...shared, gpus: '1' }, anvil, limits).errors.gpus).toBe('The nodes of shared have no GPUs.');
    // Moving to another queue clears the GPUs asked for.
    expect(withQueue({ ...form, gpus: '2' }, anvil, 'shared', limits).gpus).toBe('');
  });

  it('sends no GPU count where the GPUs come with the node', () => {
    const c = connected(stampede);
    const form = { ...withQueue(formFor(c, limits), c, 'pvc', limits), gpus: '9' };
    const { errors, request } = validateLaunch(form, c, limits);
    expect(errors).toEqual({});
    expect(request).toMatchObject({ queue: 'pvc' });
    expect(request?.gpus).toBeUndefined();
  });

  it('names the TACC connector, and leaves the allocation to TACC when blank', () => {
    const c = connected(stampede);
    const { request } = validateLaunch(formFor(c, limits), c, limits);
    expect(request).toMatchObject({ cluster: 'tapis:stampede3', queue: 'skx', connector: 'site:tacc' });
    expect(request?.project).toBeUndefined();
  });

  it('lets a TACC launch name an allocation the lookup did not list, as the server does', () => {
    const form = { ...formFor(vista, limits), project: 'TG-NEW000001' };
    const { errors, request } = validateLaunch(form, vista, limits);
    expect(errors.project).toBeUndefined();
    expect(request?.project).toBe('TG-NEW000001');
  });

  it('asks for a TACC allocation when the lookup found several', () => {
    const form = formFor(vista, limits);
    expect(form.project).toBe('');
    expect(validateLaunch(form, vista, limits).errors.project).toBe('Choose the allocation to charge.');
    const one = { ...vista, accounts: ['TG-ABC123456'], default_account: 'TG-ABC123456' };
    expect(validateLaunch(formFor(one, limits), one, limits).request?.project).toBe('TG-ABC123456');
  });

  it("sends a TACC launch's $SCRATCH and Tapis system, checked, and no agent launch's", () => {
    const form = { ...formFor(vista, limits), project: 'CDA24001' };
    const { request } = validateLaunch({ ...form, scratch: ' /scratch/01234/e2e/ ', tapisSystem: 'vista-test' }, vista, limits);
    expect(request).toMatchObject({ scratch: '/scratch/01234/e2e', tapis_system: 'vista-test' });
    expect(validateLaunch(form, vista, limits).request?.scratch).toBeUndefined();
    expect(validateLaunch({ ...form, scratch: 'scratch/e2e' }, vista, limits).errors.scratch).toMatch(/absolute path/);
    expect(validateLaunch({ ...form, scratch: '/scratch/$(Owner)' }, vista, limits).errors.scratch).toBeDefined();
    expect(validateLaunch({ ...form, scratch: '/scratch/../etc' }, vista, limits).errors.scratch).toBeDefined();
    expect(validateLaunch({ ...form, scratch: '/scratch//e2e' }, vista, limits).errors.scratch).toBeDefined();
    expect(validateLaunch({ ...form, tapisSystem: 'a b' }, vista, limits).errors.tapisSystem).toBeDefined();
    const agent = validateLaunch({ ...formFor(anvil, limits), scratch: '/scratch/x' }, anvil, limits).request;
    expect(agent?.scratch).toBeUndefined();
  });
});

describe('a host that runs jobs directly', () => {
  const host: AnnexCluster = {
    ...anvil,
    id: 'agent:bench',
    name: 'bench',
    title: 'bench',
    accounts: [],
    default_account: undefined,
    default_queue: 'local',
    default_annex_name: 'bench-alice',
    agent: { ...anvil.agent!, batch_system: 'local' },
    queues: [{ name: 'local', max_hours: 167, max_nodes: 1, cores: 32, max_cores: 32, indefinite: true, default: true }],
  };

  it('can keep its glideins running, idle too, until they are removed', () => {
    const form = withUntilRemoved(formFor(host, limits), true);
    expect(form.idleMinutes).toBe('');
    const { errors, request } = validateLaunch(form, host, limits);
    expect(errors).toEqual({});
    expect(request).toEqual({ cluster: 'agent:bench', queue: 'local', nodes: 1, indefinite: true, annex_name: 'bench-alice' });
  });

  it('keeps an idle limit when one is typed, and ignores the hours', () => {
    const form = { ...withUntilRemoved(formFor(host, limits), true), idleMinutes: '30', hours: '9999' };
    const { errors, request } = validateLaunch(form, host, limits);
    expect(errors).toEqual({});
    expect(request).toMatchObject({ indefinite: true, idle_minutes: 30 });
    expect(request?.hours).toBeUndefined();
  });

  it('turns back into a timed launch with the default idle limit', () => {
    const form = withUntilRemoved(withUntilRemoved(formFor(host, limits), true), false);
    expect(form.idleMinutes).toBe('10');
    expect(validateLaunch(form, host, limits).request).toMatchObject({ hours: 4, idle_minutes: 10 });
  });

  it('is not offered on a queue with a time limit', () => {
    const form = { ...formFor(anvil, limits), untilRemoved: true };
    const { request } = validateLaunch(form, anvil, limits);
    expect(request?.indefinite).toBeUndefined();
    expect(request?.hours).toBe(4);
    expect(withQueue({ ...formFor(host, limits), untilRemoved: true }, anvil, 'shared', limits).untilRemoved).toBe(false);
  });

  it("is named, and one found with no batch system waits on the server's reason", () => {
    expect(batchSystemName('local')).toBe('Jobs run on the host');
    const reason = 'The agent of cluster box found no batch system on box.example.edu.';
    const none = { ...host, ready: false, not_ready: reason, queues: [], agent: { ...host.agent!, batch_system: undefined, probed_at: '2026-12-10T00:00:00Z' } };
    expect(clusterState(none)).toEqual({ kind: 'not-ready', reason });
    expect(clusterState({ ...none, agent: { ...none.agent, probed_at: undefined } }).kind).toBe('no-partitions');
  });
});

describe('a TACC account lookup', () => {
  const withLookup = (running: boolean, submittedAgo: number, pending = false): AnnexCluster => ({
    ...vista,
    tapis: {
      ...vista.tapis!,
      account_lookup: {
        job_id: '1.0',
        cluster: vista.id,
        job_status: running ? 1 : 4,
        running,
        pending,
        message: '',
        submitted_at: new Date(NOW * 1000 - submittedAgo).toISOString(),
      },
    },
  });

  it('is followed while it runs, until the server would replace it, and while its result is read', () => {
    const now = NOW * 1000;
    expect(lookupFollowing(withLookup(true, 60_000), now)).toBe(true);
    expect(lookupStuck(withLookup(true, 60_000), now)).toBe(false);
    expect(lookupFollowing(withLookup(true, LOOKUP_STALE_MS + 1000), now)).toBe(false);
    expect(lookupStuck(withLookup(true, LOOKUP_STALE_MS + 1000), now)).toBe(true);
    expect(lookupFollowing(withLookup(false, 60_000, true), now)).toBe(true);
    expect(lookupFollowing(withLookup(false, 60_000), now)).toBe(false);
    expect(lookupFollowing(anvil, now)).toBe(false);
  });

  it('ends a message with one period', () => {
    expect(sentence('Found no allocations on Vista')).toBe('Found no allocations on Vista.');
    expect(sentence('Run echo $SCRATCH (held).')).toBe('Run echo $SCRATCH (held).');
  });
});

describe('TACC allocations', () => {
  it('read with what is left and when they end', () => {
    expect(allocationLabel({ name: 'TG-ABC123456', sus: '1234.5', expires: '2027-06-30' })).toBe(
      'TG-ABC123456 — 1234.5 SUs, expires 2027-06-30',
    );
    expect(allocationLabel({ name: 'CDA24001', expires: '2026-12-31' })).toBe('CDA24001 — expires 2026-12-31');
    expect(allocationLabel({ name: 'abc' })).toBe('abc');
  });
});

describe('cluster readiness', () => {
  it('tells apart what each cluster lacks', () => {
    expect(clusterState(anvil)).toEqual({ kind: 'ready' });
    expect(clusterState(delta)).toMatchObject({ kind: 'no-partitions', online: false });
    expect(clusterState(stampede)).toEqual({ kind: 'tacc-not-connected', connectURL: '/api/v1/connect/site:tacc' });
    expect(clusterState({ ...anvil, agent: { ...anvil.agent!, online: false } }).kind).toBe('agent-away');
    expect(
      clusterState({ ...anvil, ready: false, not_ready: 'Annexes need Slurm, and cluster anvil runs pbs.' }),
    ).toEqual({ kind: 'not-ready', reason: 'Annexes need Slurm, and cluster anvil runs pbs.' });
  });

  it("gives a cluster that is neither Slurm nor HTCondor the server's reason, not a wait for partitions", () => {
    const reason = 'Annexes need Slurm or HTCondor, and cluster delta runs pbs.';
    const pbs = { ...delta, not_ready: reason, agent: { ...delta.agent!, online: true, batch_system: 'pbs' } };
    expect(clusterState(pbs)).toEqual({ kind: 'not-ready', reason });
    expect(clusterState({ ...pbs, agent: { ...pbs.agent, batch_system: 'slurm' } }).kind).toBe('no-partitions');
    // An HTCondor pool waits for its slots as Slurm does for partitions.
    expect(clusterState({ ...pbs, agent: { ...pbs.agent, batch_system: 'htcondor' } }).kind).toBe('no-partitions');
    expect(clusterState({ ...anvil, agent: { ...anvil.agent!, batch_system: 'htcondor' } })).toEqual({ kind: 'ready' });
  });

  it('names the batch system and its extra-options field', () => {
    expect(batchSystemName('htcondor')).toBe('HTCondor');
    expect(batchSystemName('slurm')).toBe('Slurm');
    expect(batchSystemName('pbs')).toBe('pbs');
    expect(batchSystemName(undefined)).toBeUndefined();
    expect(batchArgsLabel('htcondor')).toBe('Extra submit lines');
    expect(batchArgsLabel('slurm')).toBe('Extra sbatch options');
    expect(batchArgsLabel(undefined)).toBe('Extra sbatch options');
  });

  it('names the cluster an approval added', () => {
    expect(approvalNotice(new URLSearchParams('added=anvil'))).toMatchObject({ ok: true, cluster: 'anvil' });
    expect(approvalNotice(new URLSearchParams('denied=1'))?.cluster).toBeUndefined();
  });

  it('writes the install line with the URL agents reach', () => {
    expect(installCommand('https://ap.example.edu/agent/install.sh')).toBe(
      'curl -fsSL https://ap.example.edu/agent/install.sh | sh',
    );
  });
});

describe('the page when annexes are not offered', () => {
  it('says so plainly for each refusal', () => {
    expect(unavailableText(new ApiError(503, 'Annexes are not enabled on this server (HTTP_API_ANNEX)'))).toBe(
      'Annexes are not turned on for this access point.',
    );
    expect(unavailableText(new ApiError(501, 'multi-AP'))).toMatch(/several access points/);
    expect(unavailableText(null, true)).toMatch(/several access points/);
    expect(unavailableText(new ApiError(502, 'schedd'))).toBeNull();
  });
});

describe('what the assistant is told', () => {
  it('names each cluster state and each node', () => {
    const text = annexesChatContext({ clusters: list, glideins: annexGlideinsFixture(NOW).glideins, now: NOW * 1000 });
    expect(text).toContain('anvil [own cluster, id agent:anvil, Arch X86_64]: ready.');
    expect(text).toContain('delta');
    expect(text).toContain('not ready: its agent has not reported partitions');
    expect(text).toContain('Stampede3 [TACC');
    expect(text).toContain('not ready: the TACC account is not connected');
    expect(text).toContain('Allocations: TG-ABC123456 — 1234.5 SUs, expires 2027-06-30; CDA24001 — 0 SUs, expires 2026-12-31.');
    expect(text).toContain('$SCRATCH: /scratch/01234/e2e.');
    expect(text).toContain('job 1230.0, annex anvil-e2e on anvil (debug): Glidein failed (exit 1)');
    expect(text).toContain('gpu (≤16 glideins, ≤48 h, ≤4 GPUs per glidein (a100))');
    expect(text).toContain('pvc (≤4 glideins, ≤48 h, 4 GPUs (Intel Max 1550) per node not offered to jobs that request GPUs)');
    // Nothing the page does not show.
    expect(text).not.toContain('/api/v1/');
  });
});

describe('an annex customization', () => {
  it('reads one Name = value per line, skipping blanks and comments', () => {
    const { errors, request } = customizeRequest(
      { jobAttributes: ' ProjectName = "a = b"\n\n# note\nWeight=2 ', batchArgs: ' --qos=high ', executeConfig: 'A = 1\n' },
      'agent',
    );
    expect(errors).toEqual({});
    expect(request).toEqual({
      job_attributes: { ProjectName: '"a = b"', Weight: '2' },
      batch_args: '--qos=high',
      execute_config: 'A = 1\n',
    });
    expect(customizeRequest(EMPTY_CUSTOMIZE, 'agent').request).toEqual({ job_attributes: {}, batch_args: '', execute_config: '' });
  });

  it('refuses what the server would, at its field', () => {
    const attrs = (jobAttributes: string) => customizeRequest({ ...EMPTY_CUSTOMIZE, jobAttributes }, 'agent').errors.jobAttributes;
    expect(attrs('ProjectName')).toBe('Line 1: write it as Name = value.');
    expect(attrs('\nProject-Name = 1')).toBe('Line 2: "Project-Name" is not an attribute name.');
    expect(attrs('A = 1\na = 2')).toBe('Line 2: a is already set above.');
    expect(attrs('A =')).toBe('Line 1: A has no value.');
    expect(attrs(Array.from({ length: 33 }, (_, i) => `A${i} = 1`).join('\n'))).toBe('At most 32 attributes.');
    expect(customizeRequest({ ...EMPTY_CUSTOMIZE, batchArgs: '--qos=high' }, 'tapis').errors.batchArgs).toBe(
      "Extra batch options are not supported on TACC's clusters.",
    );
    expect(customizeRequest({ ...EMPTY_CUSTOMIZE, executeConfig: 'x'.repeat(16 * 1024 + 1) }, 'agent').errors.executeConfig).toBe(
      'At most 16384 characters.',
    );
  });

  it('shows a saved one as typed, and says what it adds', () => {
    const saved = { job_attributes: { b: '2', A: '"x"' }, batch_args: '--qos=high', execute_config: 'A = 1\n' };
    expect(customizeFormOf(saved)).toEqual({ jobAttributes: 'A = "x"\nb = 2', batchArgs: '--qos=high', executeConfig: 'A = 1' });
    expect(customizeFormOf(undefined)).toEqual(EMPTY_CUSTOMIZE);
    expect(customizeSummary(saved)).toBe('2 job attributes, extra batch options, execute-point configuration');
    expect(customizeSummary({ job_attributes: {} })).toBe('none');
    expect(customizeFieldOf('batch_args')).toBe('batchArgs');
    expect(customizeFieldOf(undefined)).toBeUndefined();
  });
});
