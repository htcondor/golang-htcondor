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
cluster's Slurm, or the login node's HTCondor pool, for its user: the server queues each job's submit,
cancel, hold and release for the agent, and relays the job's files
between the access point and the agent without storing them. See
[Remote jobs through a site agent](../developer/site-agent-jobs.md) for
the endpoints, and `design_notes/SITE_AGENT.md` in the source tree for
the design.

The agent keeps each job in its own directory,
`$SCRATCH/htcondor-site-agent/<server>/<key>` (or under `$HOME` where
there is no `$SCRATCH`), where `<server>` is the API server's host, with
`_<port>` for a port and a hash of its path for one. Jobs from an agent
older than this layout stay in `$SCRATCH/htcondor-site-agent/<key>`, and
the server the agent was enrolled with then keeps finding them there.
The agent limits what it asks of Slurm whatever the server asks:
one `squeue` a minute for all its jobs, from every server it serves,
`sacct` every two minutes for those that left the queue, a submit every two seconds, and a pause of
every Slurm command, from 30 seconds doubling to 10 minutes, when Slurm
times out or says it is busy. On a cluster without Slurm accounting
(no `slurmdbd`), it judges how a job ended from `squeue` and the job's
exit status file.

## Slurm commands

The agent runs `sbatch`, `squeue`, `sacct`, `sstat`, `scontrol`,
`scancel` and `sinfo` from `PATH`. It reads jobs and partitions in
hidden partitions too (`squeue -a`, `sinfo -a`).

Its queries run without the variables that change what those commands
print (`SQUEUE_*`, `SACCT_*`, `SINFO_*`, `SSTAT_*`, `SCONTROL_*`,
`SCANCEL_*`, `SLURM_CLUSTERS`, `SLURM_TIME_FORMAT`). `sbatch` runs
without what Slurm sets inside a job or an `salloc` shell
(`SLURM_JOB_*`, `SLURM_STEP_*`, `SLURM_MEM_PER_*`, `SLURM_NTASKS`,
`SLURM_NODELIST` and the like) and without `SBATCH_CLUSTERS`,
`SBATCH_ARRAY_INX` and `SBATCH_WAIT`. The user's other `SBATCH_*`
defaults, such as `SBATCH_ACCOUNT`, apply.

`sbatch` output is read for the `--parsable` job id or `Submitted batch
job N` on any line, so a site's wrapper that prints more is fine. When
`sbatch` prints no single id, times out, or finds Slurm busy, the agent
looks for a pending or running job of its name in the job's directory,
submitted since `sbatch` began, and takes a single match. A failed
command is reported by its first `error:` line.

`--slurm-bin-dir DIR` runs the Slurm commands from `DIR` instead,
bypassing a wrapper that breaks the agent:

```
htcondor-site-agent start --slurm-bin-dir /usr/bin
```

`run`, `start`, `enroll` and `keepalive` take it, as they take
`--cache-limit`; `keepalive` also finds `scrontab` there.

GPUs go to `sbatch` as `--gpus=[type:]N`. Where Slurm's select plugin is
not `select/cons_tres` (`scontrol show config`, asked once), they go as
`--gres=gpu[:type]:N`, `N` per node. A whole-node job gets
`--exclusive`. A hold of a job that has started uses `scontrol
requeuehold`.

Each job's directory keeps `.htcondor_site_agent.json`, which records
the `sbatch` command line it ran.

## HTCondor access points

A login node with `condor_submit` and no Slurm is an HTCondor cluster;
`--batch-system htcondor` (or `slurm`) chooses where a login node has
both, and `run`, `start`, `enroll` and `keepalive` take it. The agent
runs no HTCondor tool: it talks to the login node's schedd and the
pool's collector over CEDAR with the golang-htcondor library, as its
own user, with the security the HTCondor configuration sets for a client
(normally `FS` on the login node).

It reads the configuration files itself (`$CONDOR_CONFIG`, or the
default places) and leaves out the `_CONDOR_*` environment overrides, so
an agent started from a shell that sets `_CONDOR_SCHEDD_NAME` and one
`keepalive` restarts from cron reach the same schedd. It finds the
schedd as `condor_q` does: the one `SCHEDD_HOST` names, else the one
whose address file is on the login node, else the local schedd's ad in
the collector.

Each job becomes one vanilla job in that schedd, from a submit
description in its directory (`.htcondor_condor.sub`) that the library's
submit parser reads before anything is sent, so a line it refuses fails
the submit plainly. Nothing is spooled: the schedd reads the job's files
in its directory, as for `condor_submit` without `-spool`. The job is
marked `+SiteAgentKey`, `+SiteAgentGeneration` and `+SiteAgentSubmitId`.
Before submitting, the agent takes a job of the same key and generation
still in the queue, one an agent before it submitted without recording;
when a submit times out or cannot reach the schedd, it looks for the job
by its submit's marks.

The agent assumes nothing of shared filesystems: with
`should_transfer_files = IF_NEEDED` and the login node's
`FILESYSTEM_DOMAIN` in the job, it runs in its directory where an
execute node has the same `FileSystemDomain`, and elsewhere HTCondor
copies its inputs and wrapper there and its new files back. The job's
output and error are the pool job's `output` and `error`, so HTCondor
brings them back either way. The job runs with the environment the pool
gives it, not the login node's; `getenv` in the extra submit lines
changes that. A job's walltime is `allowed_execute_duration`; the pool
holds a job that runs past it.

It follows jobs with one queue query a cycle for all of them, as it does
`squeue`, and queries the schedd's history (at most 20000 records
scanned) only for jobs that left the queue unseen; a job the queue
showed ended needs none. A schedd without history (`HISTORY` unset) is
treated as a Slurm without accounting; other history failures count as
no record, so the job is decided from its directory after three. Holds,
releases and cancels are one job action a second for up to 100 jobs,
each job's result read from the schedd's answer; a job already gone
counts as cancelled. The same pause applies when a call times out or
cannot reach the schedd.

The `batch.htcondor` probe first checks that the agent can authenticate
to the schedd and would be let submit there (`WRITE`); when not, it says
why in `not_ready`, and the server shows the cluster not ready with that
reason. It then reads the pool's slots from the collector (partitionable
and static slots, the partitionable slot's whole size): architecture,
OS, cores, memory, disk, GPUs and GPU model, grouped into shapes, the
most common first. The server offers one queue per architecture of the
Linux slots.

## Hosts with no batch system

With `--batch-system local`, the agent runs jobs on its own host. When
`enroll` finds no batch system and is run from a terminal, it explains
this and asks, before it shows the code; without a terminal it says how
to choose. The answer, or `enroll --batch-system`, is kept in the state
directory (`batch-system`), so the agent `enroll` starts, `keepalive`'s
and an updated build all use it; `--batch-system` on `run` or `start`
overrides it, and `enroll --batch-system auto` forgets it. A changed
choice restarts a running agent.

The agent keeps a queue of the jobs in the state directory
(`local-batch-<host>.json`) and starts them in the order submitted, each
when the host's free cores, memory and GPUs cover it; the job at the
head waits for room, and those behind it wait for it. A job asking for
more than the host has, or for more than one node, is refused at submit.
Each job runs in its directory as its own process group, under `sh`
and not as a child of the agent, so an agent that restarts or updates
leaves it running, and finds it again by its process ID and start time.
`CUDA_VISIBLE_DEVICES` names the GPUs it was given; `SLURM_*` and the
GPU variables of the agent's own environment are left out.

A job past its walltime gets `SIGTERM`, and `SIGKILL` two minutes later;
a job with no walltime runs until it ends or is cancelled. A process
group is signalled only while the job's process, told by its start time
(`/proc`, or the kernel's process table on macOS), is still there. Memory
is not enforced. Records that are not valid JSON are set aside
(`.unreadable-<time>`) and a new registry started; records that cannot
be read stop the local batch system, and are not written over, until
they can. A cancel stops the process group the same way; hold and
release are refused. A job whose process is gone with no exit status
recorded (the host restarted) ends as `LOST` and is held; releasing it
submits it again.

## Kubernetes namespaces

With `--batch-system kubernetes`, the agent runs in a Kubernetes
namespace as a one-replica Deployment and runs each job as a pod there.
It needs no storage shared with the job pods, and moves none of their
files: each pod fetches its inputs from this server and sends its
outputs to it, so job pods need HTTPS egress to this server.

```
htcondor-site-agent kubernetes manifest --server https://ap.example.edu \
    [--namespace NS] [--default-image IMAGE] [--image AGENT_IMAGE] \
    [--storage-size 1Gi] [--storage-class CLASS] [--job-user stager|UID[:GID]] > agent.yaml
kubectl apply -f agent.yaml
kubectl exec -it deploy/htcondor-site-agent -- /htcondor-site-agent enroll --server https://ap.example.edu
```

The manifests hold:

- a ServiceAccount, and a Role and RoleBinding granting it, in the
  namespace, `create`, `get`, `list`, `patch` and `delete` on every pod
  and `create`, `get`, `list`, `update` and `delete` on every Secret;
- a ReadWriteOnce claim, `htcondor-site-agent-state`, for the agent's
  credentials and state (`HOME` is on it);
- a Deployment with one replica and the `Recreate` strategy, running
  `run --batch-system kubernetes --stager-image <image>` as a non-root
  user.

The Role is namespace-wide: the agent can read every Secret in the
namespace, and, since it can create pods, can run a pod under any
ServiceAccount there. Give the agent a namespace of its own, holding
nothing else.

The user applies them with their own `kubectl`; the agent uses only its
ServiceAccount's token, which Kubernetes rotates. Until it is enrolled,
`run` waits and says so in its log. The image is
`ghcr.io/htcondor/golang-htcondor/site-agent`, tagged as the server's
image is.

For each job the agent makes a Secret and a pod, both named
`htcondor-job-<hash>-<generation>` and labelled
`app.kubernetes.io/managed-by=htcondor-site-agent`:

| | |
|---|---|
| Secret | `transfer-token`, the job's transfer token; `manifest.json`, the job's inputs, outputs and wrapper; `credential`, the job's IDTOKEN when it asked for one. |
| `stage-in` (init container, the agent's image) | Fetches each input from this server, and each URL input, checking sizes and SHA-256; writes the wrapper; links the credential into the job's directory. |
| `job` (the job's image) | Runs the wrapper with `sh` in the job's directory, an `emptyDir`. Mounts the credential and nothing else of the Secret. |
| `stage-out` (the agent's image) | Waits for the agent's `htcondor.org/job-ended` annotation, lists the outputs to this server, and sends each one the access point asks for, until the pod is deleted. |

The agent lists its pods by label every status cycle. The job's exit
status is the `job` container's termination message, which its command
writes from the wrapper's record. `OOMKilled` is a memory hold (34);
a job past its walltime gets a pod deadline that has already passed,
and is held with code 47; an evicted pod, a failed `stage-in` (13), an
image that cannot be pulled, or a pod deleted at the site is a hold
that `condor_release` submits again. Hold and release of a running pod
are refused. Cleanup and `condor_rm` delete the job's pods and Secrets.

Resources: `+remote_RequestCpus` as a CPU request, `request_memory` as
a memory request and limit, `request_gpus` as `nvidia.com/gpu` (`run
--gpu-resource` for another), and `+remote_RequestDisk` as an
`ephemeral-storage` request and the `emptyDir`'s size limit. The image
is the job's `+remote_k8s_image`, else `run --default-image`.

The job runs as its image's user and the stagers as 65532. `stage-out`
cannot read an output the job left private to its own user (mode 0600,
a 0700 directory, umask 077); such an output holds the job with code 12
and a reason that says it could not be read. `kubernetes manifest
--job-user` (`run --job-user`) runs the job and both stagers as one
user instead, with the pod's `fsGroup` its group: `stager` for 65532,
or a UID or UID:GID the job's image can run as. UID 0 and GID 0 are refused.

Each job's transfer token is good for one hour, on that job's file
endpoints only, and only while the job is being submitted, queued,
running, or finished with outputs to fetch. The agent obtains it by
token exchange while it holds the cluster's lease, and replaces it in
the Secret at half its life for as long as the pod is there. A finished
job's end waits for its pod's output list; if the `stage-out` container
stops, the pod is gone, or the list does not come within 15 minutes of
the agent marking the job ended, the job is held with code 12. The agent
marks a job ended on its pod again each cycle until the mark is made.
After the end, the agent watches the pod until its clean-up: a pod that
is gone, or whose `stage-out` stopped, before the access point fetched
every output holds the job with code 12, saying the pod and its outputs
are gone; `condor_release` runs it again. The agent adopts or writes
only pods and Secrets that carry its own labels for the job; a pod or
Secret of the same name that does not is a refused submit.

A finished job's pod keeps its CPU, memory and GPU requests until the
access point has fetched its outputs and the job is cleaned up.

Run the agent outside the cluster, for testing, with `run --batch-system
kubernetes --kube-api URL --kube-token-file FILE --kube-ca-file FILE
--namespace NS`.

## Inputs: the agent's cache and URLs

The agent keeps the inputs it receives in a cache in the user's home
directory, `~/.cache/htcondor-site-agent/files` (`$XDG_CACHE_HOME` if
set), so a file sent for one job is not sent again for the next. Entries
are named by the file's SHA-256 and compressed with zstd when that saves
5% or more. The cache holds 2 GiB on disk, least recently used out, and
takes no file that would fill more than a quarter of it. Each entry is
checked against its digest when it is used; a damaged one is removed and
the file is sent again. Agents on several login nodes may share it.

`HTTP_API_SITE_AGENT_CACHE_LIMIT` lowers every agent's limit; a user can
lower their own with `--cache-limit` (`htcondor-site-agent start
--cache-limit 500M`). Neither can raise it.

`http://` and `https://` inputs are fetched by the agent itself, from the
login node, and are not cached. It fetches two at once and one per host,
at most 30 requests a minute to a host and 25 MiB/s in all, tries three
more times with backoff (longer when the server sends `Retry-After`),
and refuses a file larger than `HTTP_API_SITE_AGENT_MAX_INPUT_BYTES`. It
sends `User-Agent: htcondor-site-agent/<version>`. A URL it cannot fetch
holds the job, naming the URL and the error.

## When an agent is away

The server keeps each job's last reported state while its agent is away:
a running job stays running. Once the agent has been silent for
`HTTP_API_SITE_AGENT_HOLD_AFTER` (24 hours), its jobs are held with
`HoldReasonCode` 40, saying when and where the agent was last seen and
how to start it again. A job submitted to the cluster meanwhile waits as
long, then is held too.

When the agent comes back, its jobs go back to where they were.
Releasing a job does the same: one already in Slurm resumes; one that
never reached it is submitted again. An agent too old to work that
cannot update itself counts as away.

## One agent, several servers

One agent per login node serves every API server its user enrolls it
with, each with its own session, lease, cluster name and jobs. Running
the install line of a second access point, or `enroll --server URL`,
adds that server: an agent already running on the node picks it up
within seconds, without a restart. An agent from before this version
serves one server; enroll restarts it to serve them all.

```
htcondor-site-agent servers                    # each server, its cluster and session
htcondor-site-agent remove --server URL        # forget a server and stop serving it
htcondor-site-agent run --server URL           # serve that one alone
```

A server that refuses the agent stops only its own part: `servers`
shows why, and `enroll --server URL` again resumes it. A server whose
cluster another agent holds is tried again when that agent's lease
runs out. The agent exits only when no server is left to serve: with
status 4 when every server refused it or `--server` names one it is
not enrolled with. It no longer exits with status 3 when another agent
serves the cluster; it waits instead. An agent that keepalive starts on
a second login node therefore stays running, as a standby that takes
over when the first stops. The servers share one input cache and one
set of Slurm limits.

## Agent updates

`HTTP_API_SITE_AGENT_MIN_VERSION` is the oldest agent the server gives
work to. An older agent downloads its platform's build from
`/agent/manifest`, checks its SHA-256, puts it in place of its own
binary and restarts. An agent serving several servers takes the newest
build any of them offers, never one older than its own, and restarts
once. If it cannot (no build for its platform, a
directory it cannot write, a failed download), it does no work, tries
again every 30 minutes, and reports why: `GET /api/v1/clusters/<name>`
shows it as the agent's `update_error`.

## Keeping the agent running

```
htcondor-site-agent keepalive
```

adds an entry that runs `htcondor-site-agent start --if-not-running`,
which serves every enrolled server, every 10 minutes: to the login node's `crontab`, otherwise to Slurm's
`scrontab`, otherwise it prints the line to add by hand. `--use crontab` or `--use scrontab` chooses; `keepalive
--remove` takes it out. Running it again replaces the entry rather than
adding another, and other entries are left as they were. The entry runs
a script in `~/.local/state/htcondor-site-agent/` that carries the
`PATH`, `$SCRATCH`, proxy settings and `SBATCH_*` variables of the shell
that ran `keepalive`.

A scrontab entry runs as a Slurm job, usually on a compute node, and
the agent it starts ends with that job. It is the fallback for clusters
that turn crontab off.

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
`/usr/share/htcondor-api/site-agent`, which is the default
`HTTP_API_SITE_AGENT_DIR` of the RPM's server. A release tarball's binary carries the same two builds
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
enrollment. On a node where the agent already runs for another server,
it adds this server to that agent. The agent prints a code. The user approves it as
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

The link the agent prints is the server's device verification page;
for an agent's code it redirects to the web interface's Annexes page,
which shows the report and asks for the cluster's name. The generic
device approval page does not approve an agent's code, and without the
web interface the code is approved through the endpoint above.

## Jobs from the access point

HTCondor's gridmanager runs `grid_resource = batch site` jobs through
`siteagent_gahp`, which calls the job's server as the job's owner; see
[Running jobs on your own cluster](../user/site-jobs.md) for the submit
file. The package installs it and names it:

```
SITE_GAHP         = /usr/libexec/condor/siteagent_gahp
SITE_GAHP_SERVERS = https://ap.example.edu
```

`SITE_GAHP_SERVERS` lists the API servers jobs may use, separated by
commas or spaces. Each is an `http` or `https` URL with a host and an
optional path, without a user name, query or fragment; no two may share
a host and port. A job names its server in `+remote_SiteServer`; one
that names none goes to the first listed. An access point with more
than one server, such as a development and a production server, lists
each:

```
SITE_GAHP_SERVERS = https://ap.example.edu, https://hub.example.edu
```

A job names the server its cluster's agent is enrolled with. A job
naming a server not listed is held with `SiteServer "..." is not one of
this access point's site servers`, and that server is not contacted.

Jobs submitted before this version have ids that name no server, and go
to the first listed. Keep that server first while any of them is in the
queue.

Unset, every such job is held with `The site GAHP is not set up:
SITE_GAHP_SERVERS is not set`. `SITE_GAHP_SERVER_URL` is not read; set
without `SITE_GAHP_SERVERS`, every such job is held saying to set
`SITE_GAHP_SERVERS` instead.

The gridmanager runs one GAHP per user, as that user. To authenticate,
the GAHP asks the local schedd for an IDTOKEN naming its user, as
`condor_token_fetch` does, over FS, and presents it as a bearer token;
it fetches the next one before each expires. That needs:

- `SEC_ENABLE_TOKEN_FETCH` true on the schedd (the default);
- the schedd able to sign tokens: a signing key, `POOL` by default, in
  `SEC_PASSWORD_DIRECTORY`;
- this server accepting them: it checks a bearer IDTOKEN with its schedd,
  so its `TRUST_DOMAIN` must be the schedd's. A server running under
  this access point's `condor_master` has both.

On an access point whose schedd issues users no tokens, the GAHP can read
one the credd keeps for the user instead:

```
SITE_GAHP_USE_CREDD     = true
SITE_GAHP_CREDD_SERVICE = siteagent
```

The GAHP keeps a record of each job (where its inputs are, where its
outputs go) in `SITE_GAHP_STATE_DIR`, by default `~/.siteagent_gahp` in
the user's home directory, and logs warnings to its stderr, which the
gridmanager copies into its own log.

| Setting | Default | |
|---|---|---|
| `SITE_GAHP_SERVERS` | | the servers jobs may name, the first the default |
| `SITE_GAHP_STATE_DIR` | `~/.siteagent_gahp` | job records and the input digest cache |
| `SITE_GAHP_LOG` | stderr | a log file instead |
| `SITE_GAHP_LOG_LEVEL` | `warn` on stderr, `info` to a file | `debug`, `info`, `warn`, `error` |
| `SITE_GAHP_STATUS_CACHE_TTL` | 30 | seconds a job's status is reused; one request refreshes every job's |
| `SITE_GAHP_SUBMIT_WAIT` | 60 | seconds a submit waits for the agent's answer, at most 60 |
| `SITE_GAHP_MAX_TRANSFERS` | 4 | files sent or fetched at once |
| `SITE_GAHP_MAX_REQUESTS_PER_SECOND` | 10 | requests to the servers, together |
| `SITE_GAHP_MAX_REQUESTS_IN_FLIGHT` | 32 | |
| `SITE_GAHP_TOKEN_LIFETIME` | 3600 | seconds each IDTOKEN lasts |
| `SITE_GAHP_TOKEN_AUTHZ` | | authorization levels each IDTOKEN is limited to, such as `READ, WRITE` |
| `SITE_GAHP_USE_CREDD` | false | read the token from the credd |
| `SITE_GAHP_CREDD_SERVICE`, `SITE_GAHP_CREDD_HANDLE` | `siteagent`, none | which credd credential |
| `SITE_GAHP_TOKEN_FILE` | | read the token from this file |
| `SITE_GAHP_CA_FILE` | | certificates to trust for the servers, besides the system's |

Each is also read from the environment, and from a flag of the same name
without the prefix (`siteagent_gahp -servers ...`).

The GAHP sends only the files each job's record lists, and writes
outputs only to the paths the job declares, inside its initial
directory. A request for anything else is refused and logged.

## Job credentials

A job may ask for an IDTOKEN for this access point, which the cluster's
agent keeps in the job's directory while the job is queued or running
(`+remote_SiteCredential`; see
[Running jobs on your own cluster](../user/site-jobs.md#a-token-for-the-access-point)).
Annex glideins use it where one token may not last
([Annexes](annex.md)).

- The request is checked when the GAHP creates the job, as
  [an IDTOKEN in a job's sandbox](auth.md#an-idtoken-in-a-jobs-sandbox)
  is: `HTTP_API_JOB_IDTOKEN_SCOPES`, `HTTP_API_JOB_IDTOKEN_GROUPS`, and
  the signing key. The GAHP's request has no browser session, so the
  owner's groups are read from this machine's accounts, unless the
  groups are `*`. Refused, the job is not created, and is held with the
  reason. A request marked optional (`+remote_SiteCredentialOptional`)
  creates the job without a credential instead. The GAHP asking again
  for a job it created is not checked again.
- Not on a cluster whose agent sends jobs to an HTCondor pool.
- The agent gets each token by OAuth2 token exchange (RFC 8693) at the
  token endpoint: its access token is the `actor_token`, and the
  `subject_token` is the job, `<key>.<generation>`, of type
  `urn:htcondor:params:oauth:token-type:site-job`. The agent must hold
  the cluster's lease. No refresh token is issued.
- A token is issued while the job is submitting, queued or running, for
  its current generation, and while the GAHP has asked for the job's
  status (`POST /api/v1/clusters/jobs/status`), or created it again, in
  the last 15 minutes. A job that ends, or whose GAHP stops asking, gets
  no more.
- Each lasts four hours, within `HTTP_API_JOB_IDTOKEN_MAX_LIFETIME`; the
  agent gets the next when half is gone. One job gets at most three at
  once, then one per five minutes.
- Each holds the granted levels that `HTTP_API_JOB_IDTOKEN_SCOPES` still
  lists, for the job's owner. An owner the groups now exclude gets none;
  groups that cannot be read do not refuse.
- Each is logged and audited as a job IDTOKEN (`app.token.issued`,
  `Kind` `job_idtoken`), without the token.

## What an agent's token can do

An agent's token works only on `/api/v1/agent/`, for the one cluster it
was approved for, and as the actor in a job's credential exchange
(above). Every other endpoint refuses it, and it cannot be exchanged for
another token. Removing the cluster, or replacing its agent, revokes it.

One agent serves a cluster at a time. It holds a lease that it renews;
a second agent for the same cluster is turned away until the lease
lapses (`HTTP_API_SITE_AGENT_LEASE`, 90 seconds). The second agent
keeps running and asks again as the lease runs out.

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
| `HTTP_API_SITE_AGENT_HOLD_AFTER` | 24h | agent silence before its jobs are held |
| `HTTP_API_SITE_AGENT_CACHE_LIMIT` | unset | lowers every agent's input cache below 2 GiB |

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
starts, each remote job's submit, cancel, hold and release, holds for an
agent's absence, and agents that cannot update are logged to the
security log. Approvals, denials, refused enrollments, removals, agent
sessions and remote job actions are also recorded in the
[audit journal](auth.md#the-audit-journal).
