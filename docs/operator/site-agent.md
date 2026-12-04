---
title: Site agents
audience: operator
order: 81
---

# Site agents

Letting users reach clusters that only they can log in to. Part of the
[HTTP API + MCP server](index.md) documentation.

A **site agent** is a program a user runs on the login node of a
cluster: a university's Slurm cluster, a national facility, anything
they reach by SSH. It connects out to this server over HTTPS and does
work there on the user's behalf. Nothing connects in to the cluster, so
SSH with multi-factor authentication is no obstacle.

An agent signs in, reports what it finds on the cluster (batch system,
partitions, accounts, filesystems, GPUs), and runs jobs in the
cluster's Slurm for its user: the server queues each job's submit,
cancel, hold and release for the agent, and relays the job's files
between the access point and the agent without storing them. See
[Remote jobs through a site agent](../developer/site-agent-jobs.md) for
the endpoints, and `design_notes/SITE_AGENT.md` in the source tree for
the design.

The agent keeps each job in its own directory,
`$SCRATCH/htcondor-site-agent/<key>` (or under `$HOME` where there is no
`$SCRATCH`), and limits what it asks of Slurm whatever the server asks:
one `squeue` a minute for all its jobs, `sacct` every two minutes for
those that left the queue, a submit every two seconds, and a pause of
every Slurm command, from 30 seconds doubling to 10 minutes, when Slurm
times out or says it is busy.

## Turning it on

```
HTTP_API_SITE_AGENT = true
HTTP_API_SITE_AGENT_GROUPS = *
```

`HTTP_API_SITE_AGENT_GROUPS` names who may enroll agents: groups,
comma-separated, or `*` for every signed-in user. Unset, nobody may.

Agents sign in with this server's OAuth2 device grant, so OAuth2 must be
configured (`HTTP_API_OAUTH2_ISSUER`); agents reach the server at the
issuer URL. The server creates the agent's OAuth2 client,
`htcondor-site-agent`, at startup.

## Agent builds

The server hands out the agent. For each platform it serves the first
build it finds:

1. a file `htcondor-site-agent-<os>-<arch>` in
   `HTTP_API_SITE_AGENT_DIR`, as the release ships them;
2. a build compiled into the server (`-tags embed_site_agent`);
3. for its own platform, the server's own binary, which runs as
   `htcondor-api site-agent`.

The RPM installs the linux/amd64 and linux/arm64 builds in
`/usr/share/htcondor-api/site-agent`, and its configuration names that
directory. A release tarball's binary carries the same two builds
compiled in. `make build-site-agent` builds them from source.

`GET /agent/manifest` lists what is available, with each build's
SHA-256.

## What a user does

On the cluster's login node:

```
curl -fsSL https://ap.example.edu/agent/install.sh | sh
```

The script picks the build for the node's platform, checks it against
the manifest's SHA-256, installs it in `~/.local/bin`, and starts
enrollment. The agent prints a code. The user approves it as
themselves, naming the cluster; the approval shows the login host,
account and platform the agent reported, so the user can tell it is
theirs:

```
GET  /api/v1/clusters/enrollments/<code>
POST /api/v1/clusters/enrollments/<code>   {"action": "approve", "cluster": "anvil"}
```

`GET /api/v1/clusters` then lists the cluster and its agent.
`DELETE /api/v1/clusters/<name>` removes it and signs the agent out.
Approving a new enrollment for an existing cluster replaces its agent.

The generic device approval page does not approve an agent's code.

## What an agent's token can do

An agent's token works only on `/api/v1/agent/`, for the one cluster it
was approved for. Every other endpoint refuses it, and it cannot be
exchanged for another token. Removing the cluster, or replacing its
agent, revokes it.

One agent serves a cluster at a time. It holds a lease that it renews;
a second agent for the same cluster is turned away until the lease
lapses (`HTTP_API_SITE_AGENT_LEASE`, 90 seconds).

## Limits

| Setting | Default | |
|---|---|---|
| `HTTP_API_SITE_AGENT_MAX_CLUSTERS_PER_USER` | 50 | clusters one user may have |
| `HTTP_API_SITE_AGENT_MAX_CLUSTERS` | 5000 | clusters in all |
| `HTTP_API_SITE_AGENT_MAX_PENDING_ENROLLMENTS` | 500 | enrollments waiting for approval, across all users |
| `HTTP_API_SITE_AGENT_MAX_PENDING_TASKS` | 1000 | tasks waiting for one cluster's agent |
| `HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS` | 10000 | remote jobs one user may have active |
| `HTTP_API_SITE_AGENT_MAX_INPUT_BYTES` | 1 GiB | the largest input relayed to an agent |
| `HTTP_API_SITE_AGENT_MAX_TRANSFERS_PER_USER` | 16 | one user's file transfers under way |
| `HTTP_API_SITE_AGENT_MAX_TRANSFERS` | 512 | file transfers under way in all |

Fixed limits: each cluster's agent may make 10 requests a second
(bursts of 50) and hold two task claims open; the install script,
manifest and builds are limited to 30 requests a minute per address.
`HTTP_API_SITE_AGENT_MIN_VERSION` turns away agents older than a
version. Each user may create 20 remote jobs a second (bursts of 200)
and hold two `wanted` long-polls; a transfer waits 120 seconds for its
other side and is cut after 60 seconds without a byte.
`DELETE /api/v1/clusters/<name>` is refused while the cluster has
active jobs, unless `?force=true`.

Enrollments, approvals, denials, removals, each agent session that
starts, and each remote job's submit, cancel, hold and release are
logged to the security log.
