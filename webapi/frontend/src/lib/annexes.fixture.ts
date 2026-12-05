// Annex API answers for the component tests and the smoke suite, typed
// as the page consumes them. Shaped after docs/user/annex.md and the
// handlers in webapi/httpserver/annex.go.
//
// Three clusters, one in each state the page treats differently: an
// own cluster ready to launch, an own cluster whose agent is away and
// never reported partitions, and a TACC cluster whose account is not
// connected. Timestamps are relative to `now` (seconds).

import type { AnnexClusterList, AnnexGlideinList, AnnexTestJob, SiteEnrollment } from './api';

const iso = (secs: number) => new Date(secs * 1000).toISOString();

export function annexClustersFixture(now: number): AnnexClusterList {
  return {
    clusters: [
      {
        id: 'agent:anvil',
        kind: 'agent',
        name: 'anvil',
        title: 'anvil',
        arch: 'X86_64',
        ready: true,
        queues: [
          {
            name: 'shared',
            label: 'shared: 1000 nodes, 128 cores each, 250 GB, at most 96 hours',
            max_hours: 96,
            max_nodes: 32,
            cores: 128,
            max_cores: 128,
            memory_mb: 256000,
            default: true,
            available: 'up',
            nodes: [{ count: 1000, cpus: 128, memory_mb: 256000 }],
          },
          {
            name: 'debug',
            label: 'debug: 8 nodes, 128 cores each, 250 GB, at most 2 hours',
            max_hours: 2,
            max_nodes: 2,
            cores: 128,
            max_cores: 128,
            memory_mb: 256000,
            available: 'up',
          },
          {
            name: 'gpu',
            label: 'gpu: 16 nodes, 128 cores each, 500 GB, 4 GPUs each (a100), at most 48 hours',
            max_hours: 48,
            max_nodes: 16,
            cores: 128,
            max_cores: 128,
            memory_mb: 512000,
            gpus: 4,
            max_gpus: 4,
            gpu_type: 'a100',
            available: 'up',
            nodes: [{ count: 16, cpus: 128, memory_mb: 512000, gres: 'gpu:a100:4(S:0-1)', gpus: 4, gpu_type: 'a100' }],
          },
        ],
        default_queue: 'shared',
        accounts: ['abc123', 'xyz789'],
        default_account: 'abc123',
        default_annex_name: 'anvil-e2e',
        agent: {
          online: true,
          last_seen: iso(now - 20),
          host: 'login03.anvil.rcac.purdue.edu',
          probed_at: iso(now - 3600),
        },
      },
      {
        id: 'agent:delta',
        kind: 'agent',
        name: 'delta',
        title: 'delta',
        arch: 'X86_64',
        ready: false,
        not_ready:
          "The agent has not reported cluster delta's partitions; probe it (POST /api/v1/clusters/delta/probe) once its agent is running.",
        queues: [],
        default_annex_name: 'delta-e2e',
        agent: { online: false, last_seen: iso(now - 3 * 3600), host: 'dt-login01.delta.ncsa.illinois.edu' },
      },
      {
        id: 'tapis:stampede3',
        kind: 'tapis',
        name: 'stampede3',
        title: 'Stampede3',
        arch: 'X86_64',
        ready: false,
        not_ready:
          'Your TACC account is not connected to this access point: connect it at /api/v1/connect/site:tacc.',
        queues: [
          { name: 'skx', label: 'skx: Skylake, 48 cores', max_hours: 24, max_nodes: 20, cores: 48, max_cores: 48, default: true, memory_unrecorded: true },
          { name: 'skx-dev', label: 'skx-dev: Skylake, 48 cores, at most 2 hours, starts quickly', max_hours: 2, max_nodes: 3, cores: 48, max_cores: 48, memory_unrecorded: true },
          { name: 'pvc', label: 'pvc: 96 cores and 4 Intel GPUs', max_hours: 48, max_nodes: 4, cores: 96, max_cores: 96, gpus: 4, max_gpus: 4, gpu_type: 'Intel Max 1550', whole_node: true, gpus_not_advertised: true, memory_unrecorded: true },
        ],
        default_queue: 'skx',
        default_annex_name: 'stampede3-e2e',
        tapis: {
          connector: 'site:tacc',
          connected: false,
          connect_url: '/api/v1/connect/site:tacc',
          tenant: 'https://tacc.tapis.io',
          system: 'stampede3-tapis',
        },
      },
    ],
    limits: { max_nodes: 32, max_idle_minutes: 1440, max_hours: 168, max_token_lifetime_seconds: 604800 },
  };
}

export function annexGlideinsFixture(now: number): AnnexGlideinList {
  return {
    glideins: [
      {
        job_id: '1234.0',
        annex_name: 'anvil-e2e',
        cluster: 'agent:anvil',
        kind: 'agent',
        title: 'anvil',
        queue: 'shared',
        submitted_at: iso(now - 25 * 60),
        job_status: 2,
        message: 'Running on anvil',
        launcher: 'server',
        joined: true,
        machine: 'a345.anvil.rcac.purdue.edu',
      },
      {
        job_id: '1230.0',
        annex_name: 'anvil-e2e',
        cluster: 'agent:anvil',
        kind: 'agent',
        title: 'anvil',
        queue: 'debug',
        submitted_at: iso(now - 5 * 3600),
        job_status: 4,
        message: 'Glidein failed (exit 1): condor_master: cannot write /scratch/anvil-e2e: Disk quota exceeded',
        error: 'condor_master: cannot write /scratch/anvil-e2e: Disk quota exceeded',
        launcher: 'server',
      },
    ],
  };
}

export const annexTestFixture: AnnexTestJob = {
  job_id: '1240.0',
  annex_name: 'anvil-e2e',
  cluster: 'agent:anvil',
  job_status: 4,
  done: true,
  message: 'Test job 1240.0 ran on your annex',
  output: 'Ran on a345.anvil.rcac.purdue.edu, slot1_1@a345.anvil.rcac.purdue.edu (Arch X86_64, 1 core)',
};

export function siteEnrollmentFixture(now: number): SiteEnrollment {
  return {
    user_code: 'BCDF-GHJK',
    report: {
      platform: {
        host: 'login05.expanse.sdsc.edu',
        user: 'e2e',
        os: 'linux',
        arch: 'amd64',
        distro: 'Rocky Linux 9.4',
        batch_system: 'slurm',
        agent_version: '0.31.0',
      },
      suggested_cluster: 'expanse',
    },
    expires_at: iso(now + 540),
  };
}
