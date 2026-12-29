# Site agent: HTCondor jobs on clusters reachable only by SSH

Status: implemented in phases 1 to 4, in review (2026-12-04).

## Goal

A user of an access point (AP) can run HTCondor grid-universe jobs on any HPC cluster where they have a login, including clusters that only accept SSH with MFA. Annexes (glideins that join the AP) are the first application, but the mechanism is a faithful GAHP for general jobs.

The user installs an agent with one command on a login node:

```
curl -fsSL https://ap.example.edu/agent/install.sh | sh
```

The agent signs in with a device code, reports what it finds (batch system, partitions, accounts, filesystems), and keeps an outbound HTTPS connection to the HTCondor API server. Nothing connects in to the cluster.

On the AP, a GAHP run by the gridmanager turns `grid_resource = batch site` jobs into calls on the API server. The server queues work for the user's agent, which runs `sbatch`, `squeue`, `sacct` and `scancel`. File contents stream from the GAHP through the server to the agent and back; the server stores none of them.

```
condor_schedd ── gridmanager ── siteagent_gahp ──HTTPS──▶ HTCondor API server ◀──HTTPS── htcondor-site-agent ── sbatch/squeue/…
      (AP, as the job owner)                               (work queue, relay)            (login node, as the user)
```

A later built-in page will show these clusters and TACC's (Tapis) clusters together, and the annex launcher will move from the site app into the server.

## Decisions

- Everything lives in golang-htcondor: protocol, server, agent and GAHP.
- No file store on the server: transfers stream GAHP → server → agent and back.
- The agent keeps a small content-addressed cache in the home directory.
- The agent has its own OAuth scope, `site-agent`.
- Inputs come through the server or straight from `http(s)` URLs.
- Jobs are held after 24 h of agent silence.
- No HTCondor changes: the cluster is a job attribute.
- The agent updates itself when the server's minimum agent version rises above its own.
- Agent binaries are found as golang-ccb finds its remote builds: a directory, then builds compiled in, then the server binary itself for its own platform.
- Limits on everything a user, an agent or an anonymous client can create or hold open.

## Layout

A new module, `siteagent`, in golang-htcondor:

| Package or command | |
|---|---|
| `siteagent` | Protocol types and the Go client for every endpoint below. The server, the agent and the GAHP all import it. |
| `siteagent/agent` | The agent: enrollment, session, tasks, probes, batch systems, transfers, cache, self-update. |
| `siteagent/gahp` | The GAHP backend on golang-gahp's `blah` server, with the job translation (`jobspec`), wrapper and staging logic taken from tapis-gahp. |
| `siteagent/cmd/htcondor-site-agent` | The agent binary (static, `CGO_ENABLED=0`). |
| `siteagent/cmd/siteagent_gahp` | The GAHP binary. |
| `webapi/httpserver` (existing) | The endpoints, the task queue and the transfer relay. `htcondor-api site-agent …` runs the agent too, so the server binary is itself an agent for its own platform. |

The agent is extracted from htgoose's `htgoose-remote-agent`; see "Extraction from htgoose".

## The GAHP

### How jobs reach it

`SITE_GAHP = /usr/libexec/condor/siteagent_gahp`; jobs say `grid_resource = batch site`. Words after the batch type would make the gridmanager use its SSH remote-GAHP path and `condor_ft-gahp`, so the cluster is a job attribute:

```
universe              = grid
grid_resource         = batch site
+remote_SiteCluster   = "anvil"
+remote_RequestCpus   = 4
executable            = analyze.sh
transfer_input_files  = data.csv, https://example.org/ref.fa
output                = out.txt
error                 = err.txt
batch_queue           = shared
batch_project         = abc123
batch_runtime         = 3600
queue
```

The gridmanager copies every `REMOTE_<attr>` to `<attr>` in the ad it sends with BLAH_JOB_SUBMIT, alongside the attributes `buildSubmitAd` copies (`infnbatchjob.cpp`). `RequestCpus` is not among those, hence `+remote_RequestCpus`. A job transform on the AP can fill in both; the annex does it itself.

One GAHP process serves all of one user's `batch site` jobs on one schedd, for every cluster. It must not exit while the gridmanager runs: a GAHP that exits takes the gridmanager down with it.

### BLAH semantics

The GAHP behaves like blahpd for a batch system, with the differences noted.

| Command | blahpd | Here |
|---|---|---|
| BLAH_JOB_SUBMIT | Writes the batch script, runs `sbatch`, returns the batch id. | Creates the remote job on the server and waits up to 60 s for the agent's submit result. A refusal in that time (bad partition, account, limits) is a submit failure, as with blahpd. If the agent has not answered by then, the GAHP returns the job's id anyway, and a later refusal comes back as a hold through STATUS. |
| BLAH_JOB_STATUS | `squeue`, then `sacct` for finished jobs; returns an ad. | The agent's last report, from the server. Same ad (below). |
| BLAH_JOB_CANCEL | `scancel`; succeeds when the command does. | Queues `job.cancel`; waits up to 60 s for the agent. Succeeds when the agent cancelled, or when the cancel is queued for an agent that is away. The server then cleans up the job directory. |
| BLAH_JOB_HOLD / RESUME | `scontrol hold` / `release`. | `job.hold` / `job.release`. The gridmanager does not send these today; they are offered for completeness. |
| BLAH_JOB_REFRESH_PROXY | Copies the X.509 proxy. | Not offered. |
| BLAH_PING | Checks the batch system is configured. | Succeeds when the server answers. All clusters share one resource, `batch site`, so a failed ping would stop every cluster; an agent that is away is reported per job instead. |

**Job ids.** `site/<cluster>/<key>`, where the key is golang-gahp's `SubmitKey` (a hash of the JobDirectory the gridmanager saves before it submits). A gridmanager that re-submits after a restart gets the same remote job back. The id contains no spaces.

**Status ad.** JobStatus (1 queued, 2 running, 3 removed outside HTCondor, 4 completed with outputs in place, 5 held), and from the batch system's accounting where it has them: `ExitCode`, `ExitBySignal`, `ExitSignal`, `ExitReason`, `RemoteWallClockTime`, `RemoteUserCpu`, `RemoteSysCpu`, `CpusProvisioned`, `MemoryProvisioned`, `NumRestarts`, plus `HoldReason` and `HoldReasonCode` with status 5. These are the attributes `ProcessRemoteAd` copies into the job.

- The gridmanager propagates a remote hold on the first status reply for a job it submitted. A job it reloads after a restart ignores a first HELD, taking it for an old hold already reflected in the job, and propagates one from the second reply on.
- A job cancelled at the site (`scancel` by hand) is reported as 3, which the gridmanager holds as "removed from batch queue manually".
- Batch-system holds (Slurm `JobHeldUser`, `JobHeldAdmin`) are reported as 5 with the batch system's reason.
- A job that never ran (refused, or failed before the wrapper started) is held with the batch system's reason.

**Walltime and memory.** blahpd's `slurm_status.py` maps `TIMEOUT`, `FAILED`, `NODE_FAIL`, `BOOT_FAIL` and `PREEMPTED` to 4, takes `ExitCode` from the first half of sacct's `N:S` (dropping the signal), and does not map `OUT_OF_MEMORY` at all. A job killed for its walltime therefore looks like a success with exit code 0. Here, as HTCondor does for vanilla jobs its starter stops:

| Slurm end | Reported |
|---|---|
| `TIMEOUT`, `DEADLINE` | 5, `HoldReasonCode` 47 (JobExecuteExceeded): "Ran past its batch_runtime of N minutes; Slurm ended it (TIMEOUT)." |
| `OUT_OF_MEMORY` | 5, `HoldReasonCode` 34 (JobOutOfResources), subcode 102 (memory): "Used more than the N MB it was given (peak M MB); Slurm ended it (OUT_OF_MEMORY)." |
| `PREEMPTED`, `NODE_FAIL`, `BOOT_FAIL` | 5 with the state and Slurm's reason. Releasing the job submits it again. |
| `CANCELLED` by someone at the site | 3 |
| Finished, with `.htcondor_exit_status` | 4, `ExitCode` from the file |
| Finished, killed by a signal | 4, `ExitBySignal` and `ExitSignal` from the second half of sacct's `ExitCode` |

**Usage.** From `sacct` for every finished job, and from `sstat` for running ones at most every 10 minutes:

| Slurm | Job ad | How it gets there |
|---|---|---|
| `Elapsed` | `RemoteWallClockTime` | status ad (the gridmanager copies it) |
| `UserCPU`, `SystemCPU` | `RemoteUserCpu`, `RemoteSysCpu` | status ad |
| `AllocCPUS`, `ReqMem` | `CpusProvisioned`, `MemoryProvisioned` | status ad |
| `MaxRSS` | `ResidentSetSize`, `ImageSize` (KiB) | The gridmanager does not copy these, so the GAHP sets them on the job itself, as its owner, through the schedd. Job ads already define `MemoryUsage` from `ResidentSetSize`. They are also in the status ad, for a gridmanager that copies them someday. |

**Completion.** The wrapper (tapis-gahp's `.htcondor_job.sh`) runs the job with its environment, arguments and redirections, records the exit code in `.htcondor_exit_status`, and exits 0. When the agent reports the batch job finished, the GAHP fetches the outputs into the Iwd: `Out`, `Err` and `TransferOutput` with `TransferOutputRemaps`, or with no `TransferOutput`, the new top-level files. Only then does STATUS report 4. A declared output that is missing is a hold.

**Agent away.** The server keeps each job's last reported state, so a running job stays Running. Once the agent has been silent for `HTTP_API_SITE_AGENT_HOLD_AFTER` (24 h), the job is held with a reason that says when the agent was last seen and how to restart it. Submits to such a cluster wait at the server for the same time.

- The rule: a job waiting on the agent (created, submitting, queued, running, finished) is held when both the agent's last sign of life and the job's last change are older than the limit. A sweep checks every 1/48 of the limit (10 s to 10 min).
- `HoldReasonCode` 40. HTCondor has no code for an unreachable grid resource; 40 (EC2ConnectionProblem) is the gridmanager's for a remote service it cannot contact.
- The hold records the state it interrupted (`held_from`). The agent's return, or a release, puts the job back there. A job with no batch job is submitted again with the same generation, so an agent that did submit it answers with the batch job recorded in its directory. A held job's waiting submit is failed, so a returning agent does not run it before the hold is lifted.
- An agent below the minimum version that cannot update counts as away: its jobs are held with its update error, and its sessions lift nothing.
- Removing a held job that has, or may have, a batch job queues a cancel for the agent's return.

### Authenticating to the server

The GAHP fetches a short-lived IDTOKEN from the local schedd (FS authentication, as `condor_token_fetch` does) and presents it as a bearer token. The server asks the schedd who it names, as it already does for IDTOKENs. Nothing is stored for the GAHP. Fallback for an AP whose schedd does not issue tokens to users: a token the server keeps in the user's credd entry, read with CREDD_GET_TOKEN, as connectors do.

## Files

### Streaming through the server

The server never writes file contents to disk. Each transfer is one file. The server pairs the sending request with the receiving request and copies between them through a fixed buffer, with bounded waits:

- **Inputs.** The agent, running `job.submit`, asks for each input with `GET /api/v1/agent/jobs/{key}/inputs/{n}`. The server tells the GAHP through the GAHP's one long-poll (`POST /api/v1/clusters/transfers/wanted`), and the GAHP answers with `PUT /api/v1/clusters/{cluster}/jobs/{key}/inputs/{n}?transfer={id}`, streaming the file.
- **Outputs.** The GAHP asks with `GET /api/v1/clusters/{cluster}/jobs/{key}/outputs/{n}`. The server gives the agent a `job.send_output` task, and the agent answers with `PUT /api/v1/agent/jobs/{key}/outputs/{n}?transfer={id}`.

A side that waits longer than 120 s for its peer gets 504 and tries again later. A broken transfer starts over; ranges can come later.

The input manifest lists each file's size and SHA-256. The agent checks both, and a mismatch holds the job ("input changed after submit"). The GAHP keeps digests by (device, inode, size, mtime) in its state directory so a file is hashed once.

**The GAHP sends only what it listed.** It keeps each job's manifest in its own state directory and refuses any request for a path not in it, or outside the job's Iwd. Likewise it writes outputs only to the paths the job declares, after remaps, inside the Iwd. A compromised server cannot use the GAHP to read or write other files of the user's.

The agent also confines every path to the job's directory: it refuses absolute paths, `..`, and symlinks that leave it.

### URL inputs

`http(s)` entries in `transfer_input_files` go to the agent as URLs, and it fetches them itself, within the limits under "Limits". That needs network access from the login node, which the glidein needs anyway.

Redirects are followed only to `http(s)`. Network errors, 5xx, 408 and 429 are retried; other answers are not. "Per host" is the host name, without the port. A URL that cannot be fetched fails the submit with `HoldReasonCode` 13 and a message naming the URL; URL inputs are fetched again for each submission.

### The agent's cache

Inputs are cached in `~/.cache/htcondor-site-agent/files/` (`$XDG_CACHE_HOME`), default limit 2 GiB of disk, least recently used out first.

- **Keys.** An entry's name is the SHA-256 of the file's uncompressed bytes, which is the digest the manifest carries.
- **Compression.** Each entry is stored with a codec and named for it: `<sha256>.zst` (zstd, from `klauspost/compress`, which golang-htcondor already depends on) or `<sha256>.raw` (none). The agent compresses each entry with zstd and keeps the raw copy instead when zstd saves less than 5% (tarballs, images, already-compressed data). New codecs are new suffixes; readers skip suffixes they do not know.
- **Limit.** The limit counts bytes on disk, after compression. A file whose stored size would pass a quarter of the limit is not cached.
- **Checks.** A file enters the cache only after its digest is checked. On a hit, the agent decompresses it into the job directory, checking the digest again as it streams, so a damaged entry is removed and fetched again rather than used.
- **Scope.** The cache is per user. URL inputs are not cached.
- **Sharing.** Agents on several login nodes share the directory. An entry is written to a temporary file (`.tmp-*`) and renamed into place, under a lock (`.lock`) held only for eviction and the rename, and never changed after; readers need no lock. Recency is the entry's modification time, set when it is used. Temporary files a dead writer left are removed after a day.

The limit is `--cache-limit` on `run`, `start`, `enroll` and `keepalive`; the server can lower it with `HTTP_API_SITE_AGENT_CACHE_LIMIT`, sent in the session settings.

## The agent

### Binaries

The server finds the build for a platform the way golang-ccb's `remotebin` does:

1. `HTTP_API_SITE_AGENT_DIR`, holding `htcondor-site-agent-<os>-<arch>` files from the release.
2. Gzipped builds compiled into the server with the `embed_site_agent` build tag.
3. The server binary itself, for its own platform, run as `htcondor-api site-agent`. It is larger than the dedicated build, so it comes last.

`GET /agent/manifest` lists, per platform: version, size, SHA-256, and how to run it (`htcondor-site-agent …` or `htcondor-api site-agent …`).

### Install

`GET /agent/install.sh` (no authentication) serves a POSIX `sh` script with the server's external URL written into it. The script:

1. Maps `uname -s` and `uname -m` to a platform (`linux-amd64`, `linux-arm64`). Anything else stops with a message naming what it found.
2. Uses `curl`, else `wget`.
3. Reads `/agent/manifest` and fetches `/agent/download?platform=…`.
4. Checks the SHA-256 with `sha256sum` or `shasum -a 256`, and stops on a mismatch.
5. Installs to `~/.local/bin/` (or `$HTCONDOR_SITE_AGENT_DIR`) and runs `… enroll --server <url>`.

`HTTPS_PROXY` and `NO_PROXY` are honored by the script's tools and by the agent.

### Enroll

1. The agent runs its probes.
2. It starts the server's device-authorization grant (RFC 8628, `/oauth2/device/authorize`) as the built-in public client `htcondor-site-agent`, asking for scopes `site-agent` and `offline_access` (without the second, the grant cannot be refreshed). The request carries its report: login host, remote user, platform, batch system, and a suggested cluster name (`anvil` from `login03.anvil.rcac.purdue.edu`).
3. It prints the user code and verification URL, and polls.
4. The approval page shows what the agent reported. The person approving confirms or changes the cluster name; approving binds the agent to them.
5. The token response carries an access token and a refresh token. The agent keeps the refresh token in `~/.config/htcondor-site-agent/credentials.json` (directory 0700, file 0600).
6. It sends its probe report and starts in the background.

### Scopes

| Caller | Credential | Reaches |
|---|---|---|
| Agent | OAuth token with scopes `site-agent` and `offline_access`; the cluster is recorded against the grant | Only `/api/v1/agent/*`, for its own cluster. Every other endpoint refuses it, with a test over all routes, as the OpenAPI route tests do. The built-in client can ask for nothing else. Without this, a grant with no `condor:` scope would be minted READ as its user by the legacy MCP mapping. |
| GAHP | IDTOKEN from the schedd, as the user | The cluster and job endpoints, for the user's own clusters and jobs. |
| User | Browser session, OAuth token or IDTOKEN | The cluster endpoints. An OAuth client can be given `site:read` / `site:write` instead of `condor:` scopes, for automation that should manage remote jobs and nothing else. |

Agent access tokens last 1 h; refresh tokens rotate on use and are revoked with the cluster.

### Run

```
htcondor-site-agent run          # foreground
htcondor-site-agent start        # background (setsid); log in ~/.local/state/htcondor-site-agent/
htcondor-site-agent stop | status
htcondor-site-agent keepalive    # crontab entry, else scrontab, else print what to run
```

The keepalive entry runs `start --if-not-running` every 10 minutes. A table "works" when its `-l` succeeds or answers "no crontab for"; `--use crontab|scrontab` overrides the order. The entry runs `~/.local/state/htcondor-site-agent/keepalive.sh`, which carries `PATH`, `$SCRATCH`, `SLURM_CONF`, the XDG directories and proxy settings from the shell that ran `keepalive`, since cron provides none of them; it logs only a failed start. The agent's lines are a marker comment, any `#SCRON` lines, and the entry; nothing else in the table is touched. The table is written through `crontab -` / `scrontab -`.

crontab comes first: a scrontab entry is a Slurm job, usually on a compute node, and the agent it starts ends with the job. scrontab is the fallback where crontab is off.

One agent per (user, cluster) is active. A session holds a lease that it renews; another agent, for example on a second login node, is told the cluster is served and exits. When the lease runs out, the next agent to connect takes over. The agent keeps no state the server cannot give back: on start, it asks for its cluster's active jobs and resumes tracking them.

### Self-update

The session response carries the server's minimum agent version. An agent older than that:

1. Downloads its platform's build from the manifest and checks its SHA-256.
2. Writes it next to itself and renames it into place.
3. Re-executes itself with the same arguments.

If it cannot (read-only install directory, failed download), it keeps running only long enough to say why in its log and in its session, and the cluster page shows it.

- The new build is written next to the executable with symlinks resolved, checked against the manifest's size and SHA-256, and renamed over it. A build whose version is below the minimum is refused, so an agent cannot loop.
- The re-exec keeps `os.Args` and hands the session to the new process (`HTCONDOR_SITE_AGENT_SESSION_ID`), so it does not find the cluster held by its own old session. Both programs accept both spellings: the agent takes a leading `site-agent`, and `htcondor-api` installed under a name starting `htcondor-site-agent` runs as the agent. Either build can replace the other.
- An agent that cannot update keeps renewing its session without claiming work, reports `update_error` in each renewal, and tries again every 30 minutes. A server that lowers its minimum lets it work again.

### Batch systems

Each batch command runs with an argument list, never through a shell.

| Field | Slurm |
|---|---|
| queue | `--partition` |
| project | `--account` |
| nodes, cpus, memory, gpus | `--nodes`, `--ntasks` / `--cpus-per-task`, `--mem` (or `1` where the probe finds nodes recorded with 1 MB of memory, as on Vista), `--gpus` |
| walltime | `--time` |
| extra arguments | appended as given (`batch_extra_submit_args`) |
| name, output | `--job-name`, `--output` / `--error` in the job directory |

Slurm comes first, then PBS Pro/Torque, LSF and HTCondor-as-batch. For Slurm the agent runs one `squeue --me --states=all --jobs=…` per cycle for its jobs, and `sacct` for jobs that have left the queue. `--states=all` shows a job that has just ended (for `MinJobAge`, 300 s by default) with its end state. Where sacct answers "accounting storage is disabled", the agent stops asking and judges a job's end from that state and the wrapper's exit status.

The wrapper starts in the job's directory (`--chdir`). It cannot find the directory from `$0`: Slurm runs a copy of the script from slurmd's spool directory.

### Probes

A fixed set:
- host, CPU and memory;
- filesystems (`$HOME`, `$SCRATCH`, `$WORK`, `df`) and an allow-list of environment variables;
- NVIDIA GPUs;
- which batch system is present (telling PBS from SGE by more than `qsub`);
- per batch system: partitions, accounts and limits. For Slurm that is `sinfo`, `sacctmgr show assoc`, and node memory as Slurm records it.

## Server

### State

Migration `0049_site_agent`:

| Table | Holds |
|---|---|
| `site_clusters` | owner, name, kind (`agent`; `tapis` later), the agent's grant, the enrollment and last probe reports; and the session: its id, lease expiry, last seen, login host, remote user, agent version |
| `site_agent_tasks` | cluster, kind, payload, state (`pending`/`leased`/`done`/`failed`), lease expiry, attempts, result |
| `site_jobs` | cluster, key, owner, state, batch id, exit and accounting attributes, manifests, timestamps |

Remote job states:

```
created → submitting → queued → running → finished → fetching_outputs → completed → cleaned
                    └→ refused                          (held, with the reason)
held ⇄ queued                                           (job.hold / job.release)
cancel_requested → cancelled → cleaned                   (from any state before finished)
```

### Tasks

The server asks the agent for operations, never commands:

| Task | Agent does |
|---|---|
| `probe` | Runs the probes and posts the report. |
| `job.submit` | Creates the job directory; takes inputs from the cache, the server, or URLs; writes the wrapper; submits. Repeating it returns the batch id recorded in the directory. |
| `job.cancel` | Cancels the batch job. Safe to repeat. |
| `job.hold` / `job.release` | Holds or releases the batch job. Safe to repeat. |
| `job.send_output` | Sends one output file. |
| `job.cleanup` | Removes the job directory. |

When a job finishes, the agent's status report carries the exit status and the list of new files, so the GAHP knows what to fetch.

Status is not a task: each cycle, the agent reports changes for all of its cluster's active jobs at once.

Tasks are leased. A claim takes up to N pending tasks and sets each one's lease to its time limit. An expired lease puts the task back, up to a retry limit, after which it fails with the last error. The agent retries a result until the server accepts it; a result for a task no longer leased to that session is ignored. Claims are long-polls (the `watchpoll` contract: up to 60 s, heartbeat every 15 s), woken in memory when a task is queued. The server stays single-instance with SQLite.

### Endpoints

**Anyone:**

| | |
|---|---|
| `GET /agent/install.sh` | the install script |
| `GET /agent/manifest` | builds per platform |
| `GET /agent/download?platform=` | a build |

**The user:**

| | |
|---|---|
| `GET /api/v1/clusters` | the user's clusters: kind, agent online and last seen, version, batch system, partitions and accounts |
| `GET /api/v1/clusters/{cluster}` | one cluster, with the full probe report |
| `DELETE /api/v1/clusters/{cluster}` | revoke the agent and forget the cluster; refused while it has active jobs unless `?force=true` |
| `POST /api/v1/clusters/{cluster}/probe` | queue a probe |
| `POST /api/v1/clusters/enrollments/{user_code}` | approve an enrollment, naming the cluster |

**The GAHP, as the user:**

| | |
|---|---|
| `PUT /api/v1/clusters/{cluster}/jobs/{key}` | create the remote job: normalized description, wrapper, input manifest (paths, sizes, digests, URLs). Repeating it with the same description returns the existing job. `?wait=60s` waits for the agent's submit result. |
| `POST /api/v1/clusters/transfers/wanted` | long-poll: which inputs agents are waiting for |
| `PUT /api/v1/clusters/{cluster}/jobs/{key}/inputs/{n}?transfer=` | stream one input |
| `GET /api/v1/clusters/{cluster}/jobs/{key}` | state, batch id, status ad, output list |
| `POST /api/v1/clusters/jobs/status` | up to 1,000 jobs at once, across clusters |
| `GET /api/v1/clusters/{cluster}/jobs/{key}/outputs/{n}` | stream one output |
| `POST /api/v1/clusters/{cluster}/jobs/{key}/hold`, `/release` | hold or release in the batch system |
| `DELETE /api/v1/clusters/{cluster}/jobs/{key}` | cancel if active; after outputs are fetched, clean up |

**The agent (scope `site-agent`, its cluster only):**

| | |
|---|---|
| `POST /api/v1/agent/session` | hello: version, host, remote user. Takes or renews the lease. Returns settings: base directory, poll intervals, cache limit, minimum agent version. 409 when another session holds the lease. |
| `POST /api/v1/agent/probe` | the probe report |
| `POST /api/v1/agent/tasks/claim` | long-poll for tasks |
| `POST /api/v1/agent/tasks/{id}/result` | one task's result |
| `POST /api/v1/agent/jobs/status` | batch states of the cluster's active jobs |
| `GET /api/v1/agent/jobs/{key}/inputs/{n}` | receive one input |
| `PUT /api/v1/agent/jobs/{key}/outputs/{n}?transfer=` | send one output |

## Limits

The server is reachable by every agent and every anonymous client, and every agent can reach a site's batch system. So each thing that can be created or held open has a limit, every limit has a knob, and a request over one gets 429 with `Retry-After`. The agent and the GAHP honor `Retry-After`; golang-gahp's rate limiter already does.

| What | Default | |
|---|---|---|
| Clusters per user | 50 | |
| Clusters in all | 5,000 | |
| Pending enrollments | 500 in all; per address, the device grant's existing limits | |
| Agent sessions | 1 per cluster | the lease |
| Claim long-polls | 1 per session | |
| GAHP `wanted` long-polls | 2 per user | |
| Active remote jobs | 10,000 per user | |
| Job creation | 20/s per user, bursts of 200 | |
| Pending tasks | 1,000 per cluster | |
| Bulk status | 1,000 ids per call | |
| Concurrent transfers | 16 per user, 512 in all | separate from the existing stream limits |
| Transfer peer wait | 120 s | |
| Transfer idle | 60 s without a byte | |
| Request bodies | task results 1 MiB, probe reports 4 MiB, job descriptions 256 KiB | |
| Agent API requests | 10/s per session, bursts of 50 | |
| Install, manifest, download | per-address rate limits; downloads with `ETag` and caching headers | |

**When the server comes back** after a restart, every agent reconnects. Agents back off exponentially with full jitter, from 1 s up to 5 min, so they do not all return at once.

**Being a good citizen of the site.** The agent limits itself, whatever the server asks. These limits bound what a fault, or a compromised server, can make one agent do to a site's scheduler and network. A site's own guidance can lower them (`htcondor-site-agent` settings); nothing the server sends can raise them.

| Command | Limit |
|---|---|
| `sbatch` | 1 every 2 s, bursts of 5; 2 at once |
| `squeue` | one call per cycle for all of the agent's jobs (`squeue --me --jobs=…`), cycles at least 60 s apart |
| `sacct` | only for jobs that have left the queue, up to 100 per call, calls at least 120 s apart |
| `sstat` | running jobs' usage, up to 100 per call, every 10 min at most |
| `scancel`, `scontrol hold` / `release` | many ids per call, 1 call per second |
| `sinfo`, `sacctmgr` (probes) | at enrollment and on request, every 10 min at most |
| every command | a 60 s timeout; when one times out or Slurm reports itself busy ("Socket timed out", "Resource temporarily unavailable"), all Slurm commands pause, starting at 30 s and doubling up to 10 min |
| jobs | the agent submits no more than the server's per-user active-job limit, nor more than the user's Slurm association allows (`MaxSubmitJobs`, from the probe) |

| URL inputs | Limit |
|---|---|
| fetches at once | 2, and 1 per host |
| request rate | 30 per minute per host |
| bandwidth | 25 MiB/s in all |
| retries | 3, with exponential backoff, honoring `Retry-After` |
| size | the server's per-file input limit |

URL fetches send `User-Agent: htcondor-site-agent/<version>`.

## Security

- **What an agent can do.** Its token works only on the agent endpoints, for its own cluster. The server can ask it only for the operations listed above. A batch job runs the user's code on the cluster as the user, which is what the user asked for. Nothing else runs on the login node.
- **What the server can do.** Whoever controls the server can submit batch jobs as every enrolled user on every enrolled cluster. Mitigations:
  - the closed, versioned list of operations;
  - the agent's own limits;
  - the GAHP and the agent refusing paths outside their jobs;
  - per-user revocation;
  - the agent's log of every operation.
- **Approval binds the agent to the approver.** The approval page shows the reported host, remote user and platform, so a code pasted from someone else is visibly not one's own. Codes expire after 10 minutes.
- **Install integrity.** The script checks each build's SHA-256 against the manifest. Authenticity comes from TLS to the server.
- **Accounts in UID_DOMAIN only.** Clusters and annexes are filed under Owner. An account assigned in another domain can share its Owner with a local user; the cluster, remote-job and annex endpoints answer 403 to it.
- **Credentials at rest.** The refresh token is in a 0600 file in the user's home.
- **Audit.** Security-log lines for enrollment requests, approvals, session takeovers, revocations, self-updates, and each submit, cancel, hold and release.

## Extraction from htgoose

| htgoose | Here |
|---|---|
| Device-code activation with its own endpoints, approved by an admin | The server's RFC 8628 grant with a built-in client; users approve their own agents |
| An API key per client, with no expiry | `site-agent` OAuth tokens with refresh, revoked with the cluster |
| `credstore.go` | Moved, paths renamed |
| Probe registry | Moved; PBS and SGE told apart; Slurm node memory added |
| Task claims with no lease, results not retried | Leased tasks with expiry and a retry limit; results retried |
| `submit_glidein`, `submit_test` | `job.submit` for general jobs; a glidein is a job like any other |
| No cancel | `job.cancel`, `job.hold`, `job.release` |
| Slurm tracking by wckey | One `squeue` per cycle for the agent's jobs, `sacct` for jobs that left the queue |
| `/dl/htgoose` serving the daemon binary or embedded builds | golang-ccb's order: directory, embedded, the server itself |
| `glidein` subcommand, `internal/glidein`, HTCondor schedd submit path, SSH dial, log archive upload, rate gate | Not carried over |
| Real `slurmctld`/`slurmd` test harness | Carried over for integration tests (`siteagent/agent/minislurm_test.go`); CI runs it on Debian bookworm's Slurm 22.05, since Ubuntu 24.04's 23.11.4 leaves jobs pending (InvalidAccount) without accounting storage. It runs only with `SITE_AGENT_REQUIRE_SLURM=1`, which only CI's real-Slurm job sets: its daemons bind ports picked in advance, so it needs that job's own container network |

htgoose's server side (its store and factory API) is not carried over; the endpoints follow golang-htcondor's conventions.

## Annex on top

`POST /api/v1/annexes` takes cluster, queue, nodes, hours, idle time and allocation. The server writes the glidein's grid job (`batch site` for agent clusters, `batch tapis` for TACC), mints its IDTOKEN, and submits it as the user. The test job, the failure messages and the per-cluster choices from the TACC Annex site app move with it. Behind `HTTP_API_ANNEX`, off by default.

- Every schedd and collector call is made with the caller's credentials. The server signs only the glidein's IDTOKEN (under the `HTTP_API_JOB_IDTOKEN_*` policy) and, for TACC, the short-lived WRITE token that stores the caller's Tapis token in the credd.
- A queue offers no more hours than the IDTOKEN lifetime limit covers, with an hour to spare.
- Glideins are marked `+SiteAnnex`; the default annex name is `<cluster>-<owner>`.
- The built-in page, `/annexes`, lists both kinds of cluster, launches, lists and removes glideins, runs the test job, and offers the install line; `/annexes/approve` approves an agent's enrollment code, and the device verification page sends an agent's code there.

## Plan

1. **Protocol and enrollment.** `siteagent` types and client; install script, manifest and builds; enrollment; session lease; probes; limits. Example: enroll an agent on a Slurm login node and read its probe with `GET /api/v1/clusters`.
2. **Remote jobs.** Job tables, tasks and the transfer relay; Slurm submit, status, cancel, hold, outputs and cleanup in the agent; the cache. Examples, driving the endpoints as the GAHP would:
   - a hello-world job;
   - a job with inputs, a URL input, outputs and remaps;
   - the same input twice (a cache hit);
   - cancel, hold and release;
   - an agent killed mid-job and restarted on another login node;
   - an agent below the minimum version updating itself.
3. **The GAHP.** `siteagent_gahp`. Examples with `condor_submit`:
   - the jobs from step 2;
   - a gridmanager restart mid-job;
   - `scancel` at the site;
   - golang-gahp's conformance tests against the real gridmanager.
4. **Annex API**, then the built-in page with Tapis.

Tests use golang-htcondor's fakes for the server, a fake `sbatch`/`squeue`/`sacct` for agent units, and the real Slurm harness for integration.

## Open questions

- What are the right default limits? The numbers above are first guesses for hundreds to thousands of agents.
- An HTCondor change, later: the gridmanager could copy `ResidentSetSize` and `ImageSize` from the status ad, which would let the GAHP stop setting them itself.
