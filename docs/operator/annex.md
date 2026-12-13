---
title: Annexes
audience: operator
order: 82
---

# Annexes

Letting users add glideins on their own clusters to this access point,
for their own jobs. Part of the [HTTP API + MCP server](index.md)
documentation; the user's side is
[Adding glideins to this access point](../user/annex.md).

An annex is a set of glideins: grid jobs, one per node, each of which
starts an HTCondor execute point that attaches directly to the user's
schedd (`STARTD_DIRECT_ATTACH`) and runs only that user's jobs. The
server submits them as the user, to the schedd it submits to:

- on the user's [site-agent](site-agent.md) clusters, with
  `grid_resource = batch site`, through `siteagent_gahp`;
- on TACC's Stampede3 and Vista, with `grid_resource = batch tapis`,
  through `tapis_gahp` and the user's TACC token from a Tapis
  connector;
- on [HTCondor-CEs](#htcondor-ces) the operator names, with
  `grid_resource = condor`, through the gridmanager and a SciToken this
  server signs for the user.

## Turning it on

```
HTTP_API_ANNEX = true
HTTP_API_JOB_IDTOKEN_SCOPES = READ, WRITE, ADVERTISE_STARTD
HTTP_API_JOB_IDTOKEN_GROUPS = *
```

- `HTTP_API_ANNEX` turns on `/api/v1/annexes`; off, those endpoints
  answer 503 naming it. It is read at startup.
- Every glidein gets an IDTOKEN for its user, minted as
  [an IDTOKEN in a job's sandbox](auth.md#an-idtoken-in-a-jobs-sandbox)
  is, under the same three settings. `HTTP_API_JOB_IDTOKEN_GROUPS` is who
  may launch annexes; unset, nobody may. A launch these settings refuse
  fails with a message naming the setting.
- The token is valid for the glidein's hours plus up to three days of
  queue wait, within `HTTP_API_JOB_IDTOKEN_MAX_LIFETIME` (default seven
  days). A launch whose hours plus one hour the limit cannot cover is
  refused.
- On an agent cluster that is not an HTCondor pool, the agent renews
  the token of a launch it may not cover: one that runs until removed,
  or whose hours plus three days are past the limit
  ([Job credentials](site-agent.md#job-credentials)). The GAHP's request
  carries no browser session, so that needs `HTTP_API_JOB_IDTOKEN_GROUPS
  = *`, or the user's groups readable from this machine's accounts.
  Otherwise the launch gets one token, as elsewhere. The glideins ask
  for renewal as optional: where the GAHP's own token holds fewer
  levels (`SITE_GAHP_TOKEN_AUTHZ`), the request is refused and they keep
  the token they were launched with.
- Not available in multi-AP mode.

| Level | Where | For |
|---|---|---|
| `READ` | collector | the startd finds the schedd (`STARTD_DIRECT_ATTACH_SCHEDD_POOL`) |
| `WRITE` | schedd | `DIRECT_ATTACH` |
| `ADVERTISE_STARTD` | collector | the startd's ads, and `CCB_REGISTER` |

The server reads its schedd's `Name` and `CollectorHost` from the
collector (`COLLECTOR_HOST`), as the user. The
glidein's `--pool` and `--ccb` are the access point's annex collector
when the schedd reports to one (`use feature:HPC_ANNEX`, which names it
with `?sock=ap_collector`); otherwise its `--pool` is every collector the
schedd reports to.

## Users' own clusters

Needs [site agents](site-agent.md) on (`HTTP_API_SITE_AGENT`) and the
site GAHP set up for the schedd ([Jobs from the access
point](site-agent.md#jobs-from-the-access-point)). A cluster's
partitions, node sizes, time limits and accounts come from its agent's
probe report; a launch is held to them. Each glidein asks Slurm for the
cores asked (a whole node by default) and that share of the node's
memory, and offers HTCondor 90% of the memory it gets. Where Slurm
records no memory for the nodes, it asks for 1 MB, which the agent
passes as `--mem=1`, and the glidein offers the node's.

A partition's GPUs come from the GRES its agent reports for each kind
of node (`gpu:a100:4(S:0-1)`); other GRES, such as `shard` and `mps`,
are not counted. A launch that asks for GPUs carries them as
`+remote_RequestGPUs`, which the agent passes as `--gpus`, and tells
the glidein `--gpus N`: HTCondor's GPU discovery on the node then offers
the GPUs in `CUDA_VISIBLE_DEVICES` (or `ROCR_VISIBLE_DEVICES`), which
Slurm sets to the ones it gave the job. A launch without GPUs tells the
glidein `--gpus 0`, and it offers none.

A cluster whose agent runs on an HTCondor access point offers one queue
per architecture of its pool's Linux slots, from the agent's
`batch.htcondor` probe. A glidein there is a vanilla job in that pool
([HTCondor access points](site-agent.md#htcondor-access-points)): it asks
for 8 cores by default, the slot's share of memory, the GPUs asked, and
the launch's hours as `allowed_execute_duration`; no allocation. The
customization's batch options are extra submit lines for that job.

A cluster whose agent runs jobs on its own host (`--batch-system
local`) offers one queue, `local`, from the agent's `cpu`, `memory` and
`gpu.nvidia` probes: the host, one glidein per launch. Nothing there
limits a glidein's time, so a launch may run until removed
(`indefinite`): the glidein gets no `--lifetime`, no `batch_runtime`,
and `--idle 0` unless the launch sets an idle limit. It has no
allocation and no batch options. Its IDTOKEN lasts
`HTTP_API_JOB_IDTOKEN_MAX_LIFETIME`, renewed as above; one not renewed
expires, and the glidein's slots then no longer reach the access point.

## TACC's clusters

Needs `tapis_gahp` on the access point (`TAPIS_GAHP`), the credd, and a
connector with Tapis token responses kept in the credd
([Tokens in the credd](connectors.md#tokens-in-the-credd)):

```
HTTP_API_CONNECTORS = $(HTTP_API_CONNECTORS) site:tacc
HTTP_API_CONNECTOR_SITE_TACC_KIND = oauth2
HTTP_API_CONNECTOR_SITE_TACC_CLIENT_ID = <client id>
HTTP_API_CONNECTOR_SITE_TACC_CLIENT_SECRET_FILE = /etc/condor/connectors/tacc.secret
HTTP_API_CONNECTOR_SITE_TACC_AUTHORIZATION_URL = https://tacc.tapis.io/v3/oauth2/authorize
HTTP_API_CONNECTOR_SITE_TACC_TOKEN_URL = https://tacc.tapis.io/v3/oauth2/tokens
HTTP_API_CONNECTOR_SITE_TACC_TOKEN_FORMAT = tapis
HTTP_API_CONNECTOR_SITE_TACC_CREDD = true
HTTP_API_CONNECTOR_SITE_TACC_GROUPS = *
```

- A launch stores the user's Tapis access token in the credd as the
  user, under the connector's credd service, before it submits; the
  glidein names that service (`+remote_TapisCreddService`) and the
  tenant from the connector's token URL (`+remote_TapisBaseUrl`).
- TACC's clusters are offered only to a browser session, as the
  connector endpoints are.
- The queues and their limits are those of the Tapis systems
  `stampede3-tapis` and `vista-tapis`, which Tapis enforces; the server
  holds launches to them.
- A user's account lookup is a Tapis FORK job (`+remote_TapisJobType =
  "FORK"`) marked `+SiteAnnexAccountLookup = true`, which prints the
  user's `$SCRATCH` and allocations (from `taccinfo`, or Slurm's
  `sacctmgr`). It is submitted and read as the user, and kept in the
  user's queue once finished (`leave_in_queue = JobStatus == 4`) until
  the user's next lookup replaces it. The server keeps no record of its own.
- A TACC glidein has the whole node. It offers the node's NVIDIA GPUs
  (Vista's `gh` nodes have one), found by their device files. It does
  not offer Stampede3 `pvc`'s Intel GPUs.

## HTCondor-CEs

A CE glidein is a Condor-C job: the access point's gridmanager, running
as the user, submits it to the CE's schedd, and the CE routes it to its
own batch system. The gridmanager authenticates with a SciToken this
server signs for the user and spools beside the glidein.

```
HTTP_API_ENABLE_IDP = true
HTTP_API_IDP_ISSUER = https://ap.example.edu
HTTP_API_ANNEX_CES = osg
HTTP_API_ANNEX_CE_OSG_COLLECTOR = ce.example.org
HTTP_API_ANNEX_CE_OSG_LABEL = OSG CE
HTTP_API_ANNEX_CE_OSG_GROUPS = physics
```

| Setting | |
|---|---|
| `HTTP_API_ANNEX_CE_<name>_COLLECTOR` | the CE's collector, `host` or `host:port`; the port defaults to 9619. Required. |
| `HTTP_API_ANNEX_CE_<name>_SCHEDD` | the CE's schedd name; defaults to the collector's host. |
| `HTTP_API_ANNEX_CE_<name>_AUDIENCE` | the token's `aud`; defaults to the collector, `host:port`, which is the CE's default `SCITOKENS_SERVER_AUDIENCE`. |
| `HTTP_API_ANNEX_CE_<name>_LABEL` | the CE's name on the Annexes page; defaults to `<name>`. |
| `HTTP_API_ANNEX_CE_<name>_GROUPS` | who sees and may launch on the CE, read as `HTTP_API_JOB_IDTOKEN_GROUPS` is; `*` is everyone, unset is nobody. |

All are read at startup. A CE whose settings are not valid is left out,
with an error in the log. Launching on a CE also needs the IDTOKEN
settings above, for the glidein's way back.

**The issuer.** The token is signed with the built-in identity
provider's RSA key, so CEs are offered only with `HTTP_API_ENABLE_IDP`
on, and only when its issuer (`HTTP_API_IDP_ISSUER`) is https; otherwise the cluster listing says which setting to
turn on and a launch is refused. Read [The built-in identity
provider](auth.md#the-built-in-identity-provider) before turning it on. The token's issuer is that URL with
`/scitokens` added, e.g. `https://ap.example.edu/scitokens`. The server
answers `https://ap.example.edu/scitokens/.well-known/openid-configuration`
with the identity provider's JWKS (`/idp/.well-known/jwks.json`), and the
CE must be able to reach both over https.

**The token.** Per glidein: `sub` is the user's account on this access
point, `aud` the CE's audience, `scope` `compute.create compute.read
compute.modify compute.cancel`, `wlcg.ver` `1.0`. It is valid for the
glidein's hours plus three days of queue wait, as the glidein's IDTOKEN
is. It is spooled as `ce.scitoken`, readable by the user alone, and the
job's `ScitokensFile` names it in the job's spool directory. The CE is
sent neither the token nor its path.

**The token is not renewed.** A CE launch whose hours plus three days
are more than `HTTP_API_JOB_IDTOKEN_MAX_LIFETIME` is refused, naming
that setting: with the default seven days, at most 96 hours. Under three
days and an hour, no CE is listed, and the cluster listing says why. Once the
token expires the gridmanager can no longer authenticate to the CE for
that glidein, so it cannot see its state, bring back its logs or
remove it there. A glidein still queued at the CE then stays in the
CE's hands, and if it starts it cannot join, because its IDTOKEN has
expired too. Removing it from the user's queue may then need
`condor_rm -forcex`.

**What the CE is asked for.** `xcount` (the cores asked, one by
default), `maxMemory` (2048 MB a core) and `maxWallTime` (the hours, in
minutes), which HTCondor-CE's job router reads. A CE takes no
allocation, GPUs, batch options or `indefinite`; its glideins run in
the CE's default route.

### On the CE

The CE admin trusts this server's issuer by mapping its subjects in a
file under `/etc/condor-ce/mapfiles.d/`, one line per user:

```
SCITOKENS /^https:\/\/ap\.example\.edu\/scitokens,alice$/ alice
```

or every user of this access point to one account:

```
SCITOKENS /^https:\/\/ap\.example\.edu\/scitokens,/ apannex
```

HTCondor-CE's defaults do the rest: its schedd accepts `SCITOKENS` for
`WRITE`, its audience is `$(COLLECTOR_HOST)`, and a mapped user is
`<account>@users.htcondor.org`, which `ALLOW_WRITE` admits. Where the
CE's audience is not the token's, set `HTTP_API_ANNEX_CE_<name>_AUDIENCE`
to the CE's, or add the token's on the CE:

```
SCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) ce.example.org:9619
```

The mapped account is the one the CE runs the glidein as in its batch
system, which must let the glidein connect out to this access point's
collector and schedd.

## What each glidein is

```
universe              = grid
grid_resource         = batch site            # or: batch tapis
+remote_SiteServer    = "https://ap.example.edu"   # batch site only: this server
+remote_SiteCluster   = "anvil"                    # batch site only
executable            = glidein.sh
arguments             = "--schedd 'ap.example.edu' --pool '<annex collector>' --owner 'alice' --token idtoken ..."
transfer_input_files  = idtoken
transfer_output_files = glidein-logs.tar.gz
batch_queue           = shared
batch_project         = abc123
batch_runtime         = 21600                 # absent when run until removed
+remote_RequestCpus   = 128
+remote_RequestMemory = 256000
+remote_RequestGPUs   = 2                     # when the launch asks for GPUs
+SiteAnnex            = true
+SiteAnnexName        = "anvil-alice"
+SiteAnnexCluster     = "agent:anvil"
+SiteAnnexKind        = "agent"
+SiteAnnexRequestId   = "annex-mk3x2a-1q9z"
queue 2
```

A user's [customization](../user/annex.md#customizing-an-annex) of an
annex adds its job attributes as more `+Name = value` lines, its batch
options as `batch_extra_submit_args`, and its configuration as the
input file `annex-config`, which `glidein.sh --config` writes into the
execute point's configuration directory after its own. Customizations
are kept in the application database (`annex_customizations`), one per
user, cluster and annex name.

Each glidein's slots carry `hpc_annex_request_id = "<SiteAnnexRequestId>.<ProcId>"`,
from `--request-id`, so the server can tell which glideins have joined
the pool. It reads the slots from the collector as the user.

`glidein.sh` is tapis-gahp's annex glidein, built into the server: it
downloads an HTCondor tarball (checked against the release's
`sha256sum.txt`), configures the execute point as HTCondor's own annex
glideins do, and runs it until it is idle or its batch job is about to
end. Glideins launched by the TACC Annex site app carry `TapisAnnex`
instead of `SiteAnnex`; the server lists those too.

A CE glidein differs where the CE needs it to:

```
grid_resource         = condor ce.example.org ce.example.org:9619
+ScitokensFile        = strcat(Iwd, "/ce.scitoken")
+remote_ScitokensFile = undefined
+remote_TransferInput = "idtoken"
transfer_input_files  = idtoken, ce.scitoken
+xcount               = 8
+maxMemory            = 16384
+maxWallTime          = 360
+SiteAnnexKind        = "ce"
```

with no `batch_*` or `+remote_Request*` lines. `Iwd` is the job's spool
directory once its input is spooled, so the gridmanager reads the token
there; `remote_TransferInput` keeps it off the CE.

## Authorization at the access point

The same as for the TACC Annex site app:

- The collector admits the users' identities for `ADVERTISE_STARTD` and
  `READ`, e.g.
  `COLLECTOR.ALLOW_ADVERTISE_STARTD = $(ALLOW_ADVERTISE_STARTD) *@$(UID_DOMAIN)`.
- The schedd admits them for `WRITE`, and **not** for `DAEMON`: a
  startd authorized at `DAEMON` gets slots any user's jobs may use.
- A user's token can advertise any startd ad to that collector. Where a
  negotiator reads it, keep users' slots from it with
  `NEGOTIATOR_SLOT_CONSTRAINT`, or give the glideins an annex collector
  (`use feature:HPC_ANNEX`).
- The clusters' compute nodes connect out to the collector and the
  schedd, so those ports must be open to them.
