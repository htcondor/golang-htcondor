---
title: Adding glideins to this access point (annexes)
audience: user
order: 39
---

# Adding glideins to this access point (annexes)

Running your own jobs on a cluster where you have an allocation,
through glideins that join this access point. Part of the
[User guide](index.md).

An **annex** is a set of glideins: batch jobs on the cluster, one per
node, each of which starts HTCondor on its node and attaches it to your
schedd on this access point. Only your jobs run there. Each glidein is
charged to your allocation from the moment it starts until it exits:
after it has been idle for the idle time you chose, five minutes before
its hours are up, or when you remove it.

Three kinds of cluster can take an annex:

| Kind | Cluster | How the glidein gets there |
|---|---|---|
| `agent` | any Slurm cluster, or HTCondor access point, where you run a site agent | `grid_resource = batch site`, through [your site agent](site-jobs.md) |
| `tapis` | TACC's Stampede3 and Vista | `grid_resource = batch tapis`, through TACC's Tapis with your TACC account |
| `ce` | an HTCondor-CE this access point's administrator set up | `grid_resource = condor`, to the CE, which runs it in its own batch system |

A `ce` cluster is listed only to the groups the administrator chose. Its
one queue, `default`, is the CE's default route: a launch asks it for
cores (one by default), 2 GB of memory a core, and hours, and for no
allocation or GPUs. The CE has to know you: ask its administrator to map
your account on this access point to one of theirs. Each glidein carries
a SciToken for you, issued by this access point, valid for the glidein's
hours plus three days in the CE's queue; the CE is not sent it.

The SciToken is not renewed, so a launch on a CE is limited to the hours
it can cover: 96 with this access point's default limit. If a glidein
is still in the CE's queue when its token expires, this access point
can no longer see it, bring back its logs or remove it at the CE, and
if it starts it cannot join your schedd. Remove it here with
`condor_rm`, adding `-forcex` if it stays in the removed state.

## Before you start

Paste this into a bash or zsh shell. It is the same on every page,
so pasting it again does no harm, and [Getting a token](tokens.md)
explains each line.

```bash
export AP=https://ap.example.edu
TOKEN_DIR=$(condor_config_val SEC_TOKEN_DIRECTORY 2>/dev/null) ||
  TOKEN_DIR=~/.condor/tokens.d
TOKEN_FILE=$TOKEN_DIR/$(printf %s "${AP#*://}" | tr : _)
apcurl() {
  curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")") "$@"
}
htcondor-api token fetch "$AP"
```

The examples launch on `agent:anvil`, a cluster of the `agent` kind.
Put one of yours, from [Which clusters you can use](#which-clusters-you-can-use),
in its place.

## On the web

The **Annexes** page of this access point's web interface does all of
this without the API: it lists your clusters of both kinds with what
each one lacks (an agent to start again, a TACC account to connect),
adds a cluster of your own, looks up your allocations on TACC's
clusters, launches an annex within the queue's limits, lists your
annexes with their state, customizes them, removes them, and runs the
test job. It is in the navigation when this access point launches
annexes or offers site agents.

## Which clusters you can use

```
apcurl "$AP/api/v1/annexes/clusters"
```

```json
{
  "clusters": [
    {
      "id": "agent:anvil", "kind": "agent", "name": "anvil", "title": "anvil",
      "arch": "X86_64", "ready": true,
      "queues": [
        {"name": "shared", "label": "shared: 1000 nodes, 128 cores each, 250 GB, at most 96 hours",
         "max_hours": 96, "max_nodes": 32, "cores": 128, "max_cores": 128, "memory_mb": 256000,
         "default": true, "available": "up",
         "nodes": [{"count": 1000, "cpus": 128, "memory_mb": 256000}]}
      ],
      "default_queue": "shared",
      "accounts": ["abc123", "xyz789"], "default_account": "abc123",
      "default_annex_name": "anvil-alice",
      "agent": {"online": true, "host": "login03.anvil.rcac.purdue.edu"}
    }
  ],
  "notes": [{"code": "tapis_needs_browser",
             "text": "TACC's clusters are offered to a browser session only: ..."}],
  "limits": {"max_nodes": 32, "max_idle_minutes": 1440, "max_hours": 168,
             "max_token_lifetime_seconds": 604800}
}
```

- Your own clusters come with the partitions, node sizes and accounts
  your agent last reported. A cluster whose agent has reported no
  partitions is listed with `ready: false` and how to probe it
  (`POST /api/v1/clusters/<name>/probe`).
- TACC's clusters are listed when this access point has a Tapis
  connector open to you, and only to a signed-in browser: a launch there
  stores your TACC token in the access point's credential store, which
  this server does only for a browser session. `tapis.connected` says
  whether you have connected your TACC account
  ([Connecting an account](connectors.md)); `tapis.connect_url` is where
  to do it.
- A connected TACC cluster lists what your newest
  [account lookup](#your-tacc-account) found: `accounts` and
  `allocations` (each with the SUs left and its expiry),
  `default_account` when there is only one, `tapis.scratch`, and
  `tapis.account_checked_at`. `tapis.account_lookup` is the newest
  lookup, with `running` while it runs and a `message`.
- `arch` is HTCondor's `Arch` of the nodes. For your own cluster it is
  the compute nodes', as the agent finds them; it is absent when the
  partitions differ, and each queue then has its own `arch`. Until the
  agent reports them, it is the login node's.
- On an HTCondor access point (`agent.batch_system` is `htcondor`), the
  queues are the pool's CPU architectures (`x86_64`, `aarch64`), from
  the slots the agent reports. Each slot shape is a kind of node in
  `nodes`, and `max_cores` is the largest slot. `cores` is 8, or the
  typical slot's when smaller: a shared pool rarely has a whole machine
  free. The pool sets no time limit, so `max_hours` is the annex's own,
  and there are no `accounts`.
- On a host whose agent runs jobs directly (`agent.batch_system` is
  `local`), there is one queue, `local`: the host, with its cores,
  memory and GPUs, one glidein at a time, no `accounts`, and
  `indefinite: true`.
- A cluster whose agent found no batch system, and was not told to run
  jobs on its host, is `ready: false`, and says so.

## Launch

```
apcurl -X POST -H "Content-Type: application/json" \
     "$AP/api/v1/annexes" \
     -d '{"cluster": "agent:anvil", "queue": "shared", "nodes": 2, "hours": 6}'
```

```json
{"cluster_id": 1234, "job_ids": ["1234.0", "1234.1"], "cluster": "agent:anvil",
 "annex_name": "anvil-alice", "queue": "shared", "nodes": 2, "hours": 6, "cores": 128,
 "token_expires_at": "2026-12-10T18:00:00Z", "token_scopes": ["READ", "WRITE", "ADVERTISE_STARTD"]}
```

| Field | Default | |
|---|---|---|
| `cluster` | required | An `id` from the listing. A bare name works when only one cluster has it. |
| `queue` | the cluster's default | A partition (or TACC queue) from the listing. |
| `nodes` | 1 | How many glideins, one node each, at most the queue's `max_nodes`. |
| `hours` | 4 | How long each glidein runs, at most the queue's `max_hours`. |
| `idle_minutes` | 10 | A glidein with no job for this long exits. At most 1440. |
| `project` | your default account | The allocation charged (Slurm `--account`). On your own cluster it must be one of `accounts`. Refused on an HTCondor pool; set `accounting_group` or `+ProjectName` in `batch_args` there. |
| `annex_name` | `<cluster>-<you>` | The slots' `AnnexName`. |
| `require_target` | false | Run only jobs that name this annex (below). |
| `cores` | a whole node | Cores each glidein asks for, at most the queue's `max_cores`. On your own cluster the glidein also asks for that share of the node's memory, and offers what it gets. |
| `gpus` | none | GPUs each glidein asks for on its node, at most the queue's `max_gpus` ([GPUs](#gpus)). |
| `indefinite` | false | Keep the glideins running until you remove them, on a queue with `indefinite: true`. Leave out `hours`; with no `idle_minutes` they stay up idle too. |
| `tarball_url` | the current HTCondor release for the node's OS | The HTCondor tarball the glidein runs. |
| `connector` | the TACC connector | Which Tapis connector, where there are several. |
| `scratch` | found by Tapis | TACC only: your `$SCRATCH` directory, to make your Tapis system on the cluster with. Needed only when Tapis cannot find it. |
| `tapis_system` | `stampede3-tapis`, `vista-tapis` | TACC only: the public Tapis system your own is copied from. |
| `customize` | what is saved for the annex | Job attributes, batch options and configuration for the glideins ([Customizing an annex](#customizing-an-annex)). |

Each glidein is a grid job in your queue, with the glidein script and
an HTCondor token for you, valid for its hours plus up to three days of
waiting in the cluster's queue, in its sandbox. A glidein that runs
until removed gets the longest token the access point allows (a week
unless it says otherwise). On your own cluster, unless it is an HTCondor
pool, the agent renews the token of a glidein that may outlast it,
while the glidein is queued or running (`token_renewed` in the answer),
where the access point allows it when the glidein is submitted to the
cluster; where it does not, the glidein keeps the token it was launched
with. A glidein whose renewed token has expired stops. A token not
renewed expires; launch again then. An `Idempotency-Key`
header works as it does for `POST /api/v1/jobs`: the same key again
answers 409 rather than launching a second annex.

A launch is refused, and nothing is submitted, when it is outside the
queue's limits, when your cluster's agent has reported no partitions or slots,
when your TACC account is not connected, or when this access point does
not mint glidein tokens for you; the message says which, and names the
setting an administrator would change.

## Customizing an annex

Some access points and clusters need more on every glidein. A
customization has three parts, each optional:

| Field | |
|---|---|
| `job_attributes` | ClassAd expressions by attribute name, set on each glidein job as `+Name = value`. At most 32, each value at most 1 KiB. |
| `batch_args` | Extra `sbatch` options for each glidein's batch job, as `batch_extra_submit_args` takes them. Your own clusters only. At most 1 KiB. On an HTCondor pool, extra submit lines for each glidein's job there instead, one `name = value` per line, such as `+ProjectName = "x"`; [Running jobs on your own cluster](site-jobs.md#on-an-htcondor-access-point) lists those refused. |
| `execute_config` | HTCondor configuration for each glidein's execute point, read after the glidein's own, so it can override it. At most 16 KiB. |

A customization is saved for the annex: its cluster and annex name. A
launch that brings `customize` saves it in place of what was saved
(`{}` clears it); a launch without it uses what is saved. The access
point at PATh, for example, requires a `ProjectName` on every job:

```
apcurl -X POST -H "Content-Type: application/json" \
     "$AP/api/v1/annexes" \
     -d '{"cluster": "agent:anvil", "customize": {
           "job_attributes": {"ProjectName": "\"PATh-Thing\""},
           "batch_args": "--qos=high",
           "execute_config": "STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\nProjectName = \"PATh-Thing\""}}'
```

`GET /api/v1/annexes/customize?cluster=<id>&annex=<name>` answers the
saved customization, with empty fields and no `updated_at` when there
is none. `annex` defaults to `<cluster>-<you>`, and `cluster` is one
of yours from the listing. `PUT` to the same address with the three
fields replaces it (all three empty clear it):

```
apcurl -X PUT -H "Content-Type: application/json" \
     "$AP/api/v1/annexes/customize?cluster=agent:anvil&annex=anvil-alice" \
     -d '{"job_attributes": {"ProjectName": "\"PATh-Thing\""}}'
```

```json
{"cluster": "agent:anvil", "annex_name": "anvil-alice",
 "job_attributes": {"ProjectName": "\"PATh-Thing\""}, "batch_args": "", "execute_config": "",
 "updated_at": "2026-12-05T18:00:00Z", "queued_updated": 2, "note": "..."}
```

What a change applies to:

- The job attributes are set on the annex's glideins that have not
  started (`queued_updated` says how many), and on every glidein
  launched after.
- The batch options and the configuration apply to glideins launched
  after.
- Running glideins keep what they started with.
- An attribute taken out of the set stays on queued glideins.

The server keeps at most 200 customizations for you.

The server refuses these in a launch's `customize` and in a `PUT`, with
a message naming the field (`field` in the error):

- Attributes the server sets on glidein jobs (`TargetAnnexName`,
  `Requirements`, `GridResource`, the `SiteAnnex*` markers and the
  like), attributes starting with `remote_`, and attributes the schedd
  sets.
- Values that are not one ClassAd expression, or that hold `$`.
- Batch options the launch or the server sets: `-p`/`--partition`,
  `-A`/`--account`, `-t`/`--time`, `-N`/`--nodes`, `-n`/`--ntasks`,
  `-c`/`--cpus-per-task`, `--cpus-per-gpu`, `--mem`, `--mem-per-cpu`,
  `--mem-per-gpu`, `-G`/`--gpus`, `--gpus-per-*`, `--gres=gpu…`,
  `-J`/`--job-name`, `-o`/`--output`, `-e`/`--error`, `-D`/`--chdir`;
  and `-a`/`--array`, `-W`/`--wait`, `-M`/`--clusters`, `--wrap`,
  `--test-only`, `-Q`/`--quiet`, `-H`/`--hold`, `-h`/`--help`,
  `-u`/`--usage` and `-V`/`--version`.
- Batch options on TACC's clusters.

On the web, the launch form's **Customize** section shows what is saved
for the cluster and annex name chosen, and each annex under **Your
annexes** has a **Customize** button.

## Your TACC account

On TACC's clusters the access point does not know your allocations
until it looks them up:

```
apcurl -X POST -H "Content-Type: application/json" \
     "$AP/api/v1/annexes/account" -d '{"cluster": "tapis:stampede3"}'
apcurl "$AP/api/v1/annexes/account?cluster=tapis:stampede3"
```

```json
{"job_id": "1250.0", "cluster": "tapis:stampede3", "job_status": 4, "running": false,
 "message": "Found 2 allocations on Stampede3", "finished_at": "2026-12-04T17:02:11Z",
 "scratch": "/scratch/01234/alice",
 "allocations": [{"name": "TG-ABC123456", "sus": "1234.5", "expires": "2027-06-30"},
                 {"name": "CDA24001", "sus": "0", "expires": "2026-12-31"}]}
```

The lookup is a short job, `tacc-account` in your queue, that runs on a
login node of the cluster outside Slurm and charges no allocation. It
stores your TACC token first, as a launch does, and makes your Tapis
system on the cluster if you have none, so a first launch afterwards
has nothing left to set up. `scratch` and `tapis_system` work as they do
for a launch. Like a TACC launch, it needs a signed-in browser session.

A finished lookup stays in your queue, finished, until the next one
replaces it: it is the record of what was found, and the cluster
listing reads it. A new lookup keeps the newest finished one until it
finishes itself, and if it fails, the listing still shows what the
finished one found. Removing a lookup
(`DELETE /api/v1/annexes/<job id>`) takes it out of the listing, which
then shows the next finished one, if any.

A second `POST` while one is waiting or running answers that one
(`existing: true`) and ignores the new request's `scratch` and
`tapis_system`. A lookup still waiting or running after 15 minutes is
replaced by the next `POST`. A lookup that finished moments ago may
come back with `pending: true` while its output is read; ask again
shortly. The listing keeps at most 32 allocations from one lookup.

When TACC's own list of your allocations cannot be read, the lookup
lists what Slurm has in `slurm_accounts`. Slurm spells them in
lowercase, which TACC's batch system refuses; give the allocation as
TACC spells it, such as `TG-ABC123456`.

## Your jobs on the annex

Your idle jobs that fit run on the annex's glideins, alongside the rest of
the pool. To keep a job on the annex, or off other annexes:

```
+TargetAnnexName = "anvil-alice"
```

With `require_target`, only such jobs run there.

A job runs only on glideins of its `Arch`. Without one in its
requirements, submit asks for this access point's own, so a job meant
for Vista's Arm nodes says so:

```
requirements = (Arch == "aarch64")
```

## GPUs

A queue whose nodes have GPUs says how many: `gpus` on a typical node,
`max_gpus` on the node with the most, and `gpu_type` as the cluster
names them (`a100`). Each kind of node in `nodes` has its own `gpus`,
from the `gres` Slurm reports for it. The label says it too: `4 GPUs
each (a100)`, or `up to 4 GPUs` where the nodes differ.

On your own cluster, a launch asks for GPUs with `gpus`, per glidein:

```
apcurl -X POST -H "Content-Type: application/json" \
     "$AP/api/v1/annexes" \
     -d '{"cluster": "agent:anvil", "queue": "gpu", "gpus": 2}'
```

Slurm gives each glidein that many GPUs, and the glidein offers those
and no others to your jobs, as `GPUs` in its slots. Without `gpus` a
glidein asks for none and offers none, even on a GPU node. Without
`cores`, a launch with `gpus` asks for the whole of a typical node that
has that many GPUs. A launch is refused when the queue's nodes have no
GPUs, when it asks for more than `max_gpus`, or when no node has both
the cores and the GPUs it asks for.

On TACC's clusters a node comes whole (`whole_node`), with its GPUs:
Vista's `gh` and `gh-dev` nodes have one NVIDIA GPU, which the glidein
offers. `gpus` there may be left out; more than the node has is
refused. Stampede3's `pvc` nodes have four Intel GPUs, which the
glidein does not offer (`gpus_not_advertised`): a job that requests
GPUs does not run there, though a job that runs there may use them.

A job that needs GPUs asks for them as usual, and runs only on a
glidein that offers them:

```
request_gpus = 1
```

## Your glideins

```
apcurl "$AP/api/v1/annexes"
```

Each glidein has its job id, annex, cluster, queue, `job_status` and a
`message`:

| Message | Meaning |
|---|---|
| Submitting to *cluster* / Setting up TACC and submitting | the GAHP is passing the glidein to the cluster |
| In *cluster*'s queue | waiting in Slurm |
| Running on *cluster* | the glidein is up; run a test job to check it takes jobs |
| Glidein failed (exit N): *error* | the glidein stopped; `error` is its last error, from `glidein.err` |
| Uploading the glidein | the glidein's files are being sent to the cluster |
| Stopped: *reason* | the job is held; see [the site job holds](site-jobs.md#holds), or for TACC the reason Tapis gave |
| Finished | the glidein exited normally |

A running glidein also says whether it has joined the pool:
`joined` is true or false, and `machine` is the node's name once it
has. It is absent for a glidein that is not running.

Glideins launched from the TACC Annex site app are listed too
(`launcher: "site-app"`).

`DELETE /api/v1/annexes/<job id>` removes a glidein: a running one
stops and its batch job is cancelled, and a finished one leaves the
list. The glidein's output is `glidein.out` and `glidein.err`, and
HTCondor's logs come back as `glidein-logs.tar.gz`, through
`GET /api/v1/jobs/<job id>/output`.

## A test job

```
apcurl -X POST -H "Content-Type: application/json" \
     "$AP/api/v1/annexes/test" -d '{"cluster": "agent:anvil"}'
apcurl "$AP/api/v1/annexes/test"
```

The test job asks for one core, and only a slot of your annex
(`annex_name`, default `<cluster>-<you>`) on the cluster's `Arch` can
run it. It prints where it ran and the slot it had. `GET` answers its
state, and once it has finished, `done` and its `output`. A second
`POST` while one is waiting or running answers that one
(`existing: true`); one that finished is cleared by the next.
