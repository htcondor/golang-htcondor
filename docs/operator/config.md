---
title: Configuration reference
audience: operator
order: 30
---

# Configuration reference

Every `HTTP_API_*` setting, with the sections that explain them. Part of
the [HTTP API + MCP server](index.md) documentation.

Settings live in HTCondor config (`condor_config_val`-readable) and are
prefixed `HTTP_API_*`. The handful an access point usually has to set is
on the [server page](index.md#configure-it).

## The htcondordb mirror

Job-queue routing to an [htcondordb](index.md#further-reading) mirror needs no
configuration in the common case, **including when this server runs on a
different host or pod from the mirror and the schedd**: discovery goes
through the pool's collector, which spans hosts. The local address file is
only a fallback for a co-located mirror whose ad is not getting through.
With neither a collector nor `HTTP_API_DBMIRROR_ADDRESS`, routing is simply
off rather than failing — an address file that resolves on every host would
otherwise switch it on for deployments that never asked.

## Settings

Generated from the table the server declares its settings in, so the
type, the default and what it takes to install a change are the ones the
code uses rather than a second copy of them. Alphabetical by parameter.

<!-- BEGIN GENERATED SETTINGS: edit webapi/knobs/knobs.yaml, then run `make knobs` -->

### `HTTP_API_ACCOUNT_DIRECTORY`

**String.** Default `placementd`. Changing it needs a restart.

Where accounts, projects and access approvals are written: placementd
(condor_placementd's directory) or records (the schedd's owner and
project records). It decides where SCIM, the user and project pages
and access approvals write, and where SCIM Groups and project
membership are read from. With records, the placementd's directory is
not written. Set it to records when `HTTP_API_PLACEMENT_DISABLE` is
true: the server refuses to start with placement off and this at
placementd. Any other value refuses to start.

See [Accounts on the schedd's records](accounts.md).

### `HTTP_API_ADVERTISE`

**Boolean.** Default `true`. Changing it needs a restart.

Advertise this API server to the collector, as an HTCondorAPI ad
carrying the endpoint, the schedd, mirror health and versions. On by
default, and a no-op without COLLECTOR_HOST -- so this only matters as
a way to opt OUT where a collector is configured. A non-boolean
refuses to start.

### `HTTP_API_ANNEX`

**Boolean.** Default `false`. Changing it needs a restart.

Let users launch annexes from this server: glideins on their
site-agent clusters and on TACC's clusters through a Tapis connector,
submitted as the user, each with an IDTOKEN minted under
`HTTP_API_JOB_IDTOKEN_SCOPES` and _GROUPS. Off by default. With it off
the /api/v1/annexes endpoints answer 503 naming this setting. A value
that is not a boolean refuses to start.

See [Annexes](annex.md).

### `HTTP_API_ANNEX_CES`

**Comma-separated list.** Unset by default. Changing it needs a restart.

Names the HTCondor-CEs users may launch annexes on (`HTTP_API_ANNEX`).
Each is then configured by the `HTTP_API_ANNEX_CE_<instance>_*`
settings. A name is 1 to 32 lower-case letters, digits or '-'.

### `HTTP_API_ANNEX_CE_<instance>_*`

An HTCondor-CE that annex glideins are sent to as grid jobs
(grid_resource = condor), each authenticated with a SciToken this
server signs for the job's owner with its built-in identity provider's
key. Needs `HTTP_API_ENABLE_IDP` and an https issuer. A CE whose
settings are not valid is left out, with an error in the log.

#### `HTTP_API_ANNEX_CE_<instance>_AUDIENCE`

**String.** Unset by default. Changing it needs a restart.

The aud of the SciToken the CE is sent. Defaults to the collector as
host:port, which is HTCondor-CE's own default
SCITOKENS_SERVER_AUDIENCE.

#### `HTTP_API_ANNEX_CE_<instance>_COLLECTOR`

**String.** Unset by default. Changing it needs a restart.

The CE's collector, host or host:port; the port defaults to 9619,
HTCondor-CE's. Required.

#### `HTTP_API_ANNEX_CE_<instance>_GROUPS`

**String.** Unset by default. Changing it needs a restart.

Group(s) whose members may see and launch on the CE, read as
`HTTP_API_JOB_IDTOKEN_GROUPS` is: comma-separated, or a JSON array;
"*" is every signed-in user. Unset offers it to nobody.

#### `HTTP_API_ANNEX_CE_<instance>_LABEL`

**String.** Unset by default. Changing it needs a restart.

What the Annexes page calls the CE. Defaults to its name.

#### `HTTP_API_ANNEX_CE_<instance>_SCHEDD`

**String.** Unset by default. Changing it needs a restart.

The CE's schedd name. Defaults to the collector's host, which is what
HTCondor-CE names its schedd.

### `HTTP_API_ANYUSER_READ_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members may request the anyuser:read entitlement, which
reads every user's jobs on this access point rather than only the
caller's own. Comma-separated, or a JSON array to spell a group name
containing a comma. Unset means nobody may request it, so the
entitlement is off until this or `HTTP_API_ANYUSER_READ_USERS` names
somebody. Membership is permission to ask for the entitlement, never
the entitlement itself: a credential holds it only by requesting it
and being granted it.

### `HTTP_API_ANYUSER_READ_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users who may request the anyuser:read entitlement, named individually
rather than through a group -- which is the only half that works where
`HTTP_API_GROUP_SOURCE` is token and the token carries no groups.
Identities are compared the way HTCondor compares two users: the
domain case-insensitively, the part before the @ exactly, and a bare
name matches only a bare name. Write alice@example.org, not alice,
where the access point reports fully-qualified users.

### `HTTP_API_ANYUSER_WRITE_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members may request the anyuser:write entitlement, which
removes, holds, releases and edits any user's jobs on this access
point. Deliberately not implied by anyuser:read and not implying it:
seeing every job and being able to remove every job are different
privileges, and the group that should hold the second is usually much
smaller. Unset means nobody may request it, here or in
`HTTP_API_ANYUSER_WRITE_USERS`.

### `HTTP_API_ANYUSER_WRITE_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users who may request the anyuser:write entitlement, named
individually rather than through a group. Identities are compared as
for `HTTP_API_ANYUSER_READ_USERS`.

### `HTTP_API_API_KEY_ENTITLEMENT_TTL`

**Duration.** Unset keeps an unconfirmed entitlement for an hour. Changing it needs a restart.

How long an ordinary API key keeps an entitlement that nothing has
been able to confirm, after which it lapses. It does not apply to a
service key, which carries its entitlement until it expires.

See [Service keys and
entitlements](auth.md#service-keys-and-entitlements).

### `HTTP_API_AP_ASSIGNMENT`

**List, separated by commas or spaces.** Unset is the static backend alone. Changing it needs a restart.

The ordered chain of assignment backends: static, mapfile and rest.
The first to answer wins. An unknown name refuses to start, because a
chain with a backend silently dropped from it would send users to the
wrong access point rather than fail.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_AP_ASSIGNMENT_DEFAULT`

**String.** Unset means a user no backend answered for cannot submit, and is refused with 403. Changing it needs a restart.

The access point for a user no backend has an answer for, and the one
the static backend assigns to everybody.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_AP_ASSIGNMENT_MAPFILE`

**String.** Unset by default. Changing it needs a restart.

The mapfile backend's file, in HTCondor mapfile syntax. Re-read when
it changes and on a reconfigure. One that does not parse at startup
refuses to start; a bad edit afterwards keeps the last good map rather
than emptying it, since a map that suddenly matches nobody would look
exactly like a map that matched nobody on purpose.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_AP_ASSIGNMENT_REST_TOKEN_FILE`

**String.** Unset sends no Authorization header. Changing it needs a restart.

A file whose contents are sent to the assignment service as
Authorization: Bearer. Re-read when it changes, so rotating the token
does not need a restart.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_AP_ASSIGNMENT_REST_URL`

**String.** Unset by default. Changing it needs a restart.

Base URL of the site's assignment service, for the rest backend.
/v1/assignment is appended. https unless it is loopback.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_AP_ASSIGNMENT_STALE_SECONDS`

**Whole number.** Unset keeps a last known good assignment for an hour. Changing it needs a restart.

How long a user's last known good assignment is used while a backend
is failing. A literal 0 never uses one, so a failing backend refuses
the submission instead; anything that is not a whole non-negative
number refuses to start.

See [AP assignment](multi-ap.md#ap-assignment).

### `HTTP_API_BASE_URL`

**String.** Unset builds each URL from the requesting client's own Host header, which is right whenever the client reached this server directly. Changing it needs a restart.

The externally-visible URL of this server. OAuth2 redirects, share
links and the address a job's helper is told to call back on are built
from it. Set it where a proxy or a load balancer means the Host a
client sends is not the name others must use.

### `HTTP_API_BUILD_DEFAULT_CPUS`

**Whole number.** Unset requests 8 CPUs. Changing it needs a restart.

CPUs a container build requests when the caller does not say. A value
that is not a whole number, or is negative, is reported and ignored
rather than refusing to start: the rest of the server has nothing to
do with container builds, and a typo in a build setting should not
take the API down.

### `HTTP_API_BUILD_DEFAULT_DISK_MB`

**Whole number.** Unset requests 30720 MiB (30 GiB). Changing it needs a restart.

Disk in MiB a container build requests when the caller does not say.
Ignored with a report when it is not a non-negative whole number, as
above.

### `HTTP_API_BUILD_DEFAULT_MEMORY_MB`

**Whole number.** Unset requests 16384 MiB (16 GiB). Changing it needs a restart.

Memory in MiB a container build requests when the caller does not say.
Ignored with a report when it is not a non-negative whole number, as
above.

### `HTTP_API_BUILD_EXTRA_SUBMIT`

**String.** Unset by default. Changing it needs a restart.

Extra submit-file lines added to every container build job, for
whatever else a site's build slots need.

### `HTTP_API_BUILD_MAX_CPUS`

**Whole number.** Unset leaves CPUs uncapped. Changing it needs a restart.

Most CPUs one container build may request; a larger request is clamped
to it rather than refused. Worth setting, because build slots are
large -- CHTC's are 128-core, 256 GB machines -- and an agent asking
for plenty should not be able to claim a whole one.

### `HTTP_API_BUILD_MAX_DISK_MB`

**Whole number.** Unset leaves disk uncapped. Changing it needs a restart.

Most disk in MiB one container build may request, clamped rather than
refused, for the reason above.

### `HTTP_API_BUILD_MAX_MEMORY_MB`

**Whole number.** Unset leaves memory uncapped. Changing it needs a restart.

Most memory in MiB one container build may request, clamped rather
than refused, for the reason above.

### `HTTP_API_BUILD_REQUIREMENTS`

**String.** Unset by default. Changing it needs a restart.

ClassAd expression selecting the slots a container build may run on,
for a site where no schedd transform does it. A site picks its build
machines by its own convention and the tool cannot guess it, so an
unconfigured server submits an ordinary job and relies on the caller
naming a destination.

### `HTTP_API_BUILD_STAGING_BASE`

**String.** Unset by default. Changing it needs a restart.

Where built images are published when the caller gives a bare name.
Unset means every call has to name its own destination. It may be a
template: {user} expands to the authenticated caller and {initial} to
the first letter of that name, so a per-user staging area can be
written osdf:///chtc/staging/{initial}/{user}. A base with no
placeholder is used verbatim.

### `HTTP_API_BULK_FRESH_SECONDS`

**Whole number.** Unset, or 0, contacts every access point and never skips one on the hub's word. Changing it needs a restart.

Opt in to letting a bulk action skip an access point when the hub says
nothing there matches, as long as the hub's copy of that access point
is at most this many seconds behind. It trades a round trip for the
chance of missing a job the hub has not heard about yet, which is why
it is off until a site asks for it.

See [Multi-AP mode](multi-ap.md).

### `HTTP_API_CCB_LEARNED_TTL`

**Duration.** Unset keeps a learned route for 15 minutes. Changing it needs a restart.

How long what this server learned about a broker -- whether execute
nodes can reach it, whether it can relay -- is reused before being
rechecked. A value that is not a POSITIVE duration refuses to start: a
bare number is ambiguous by a factor of sixty, and zero would mean
rechecking on every dial.

See [Reaching jobs behind CCB](networking.md).

### `HTTP_API_CCB_STREAMING`

**Boolean.** Unset streams when this server runs standalone and does not when condor_master started it. Changing it needs a restart.

Allow asking the broker to relay a CCB connection instead of being
dialed back. Unset follows how the server was started -- on
standalone, off under condor_master -- which is the right answer for
both; set it only to work around a reachability problem the default
gets wrong. With `HTTP_API_SHARED_PORT` set, relaying is the FALLBACK
rather than the first choice. A non-boolean refuses to start.

See [Reaching jobs behind CCB](networking.md).

### `HTTP_API_CLIENT_DIR`

**String.** Unset, the RPM's server reads /usr/share/htcondor-api/client, where the RPM installs the builds; any other build of the server serves only builds compiled into it and, for its own platform, its own binary. Changing it needs a restart.

A directory of command-line client builds,
htcondor-api-client-<os>-<arch>, as the release ships them, which
/install.sh and /install-ssh.sh install on users' machines. A build
found here is served before one compiled into this server.

See [The command-line client](auth.md#the-command-line-client).

### `HTTP_API_COMMAND_LISTEN_ADDR`

**String.** Unset by default. Changing it needs a restart.

A host:port to serve HTCondor commands on: condor_ping,
condor_reconfig and condor_off sent to this daemon, and AUDIT_READ of
its audit journal. Unset, the default, binds nothing. It is a TCP port
of its own, never the HTTP listener or a shared-port endpoint.
ALLOW_DAEMON and the other ALLOW_ and DENY_ settings, with their
_HTTP_API variants, decide who may send each command; AUDIT_READ needs
READ and ALLOW_AUDIT, or DAEMON while ALLOW_AUDIT is unset. While it
is set, the collector ad's MyAddress is this address.

See [The audit journal](auth.md#the-audit-journal).

### `HTTP_API_CONNECTORS`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Names the external accounts this access point offers to connect. Each
is then configured by the `HTTP_API_CONNECTOR_<instance>_*` settings.

### `HTTP_API_CONNECTOR_<instance>_*`

An external account users may connect, so a job can read their files
from it. `HTTP_API_CONNECTORS` names the connectors offered; each is
configured by the settings below with its id folded in, e.g.
`HTTP_API_CONNECTOR_BUILTIN_GDRIVE_GROUPS` for builtin:gdrive.

#### `HTTP_API_CONNECTOR_<instance>_AUTHORIZATION_URL`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The provider's authorization endpoint, for a connector that is not a
shipped one.

#### `HTTP_API_CONNECTOR_<instance>_CLIENT_ID`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The OAuth2 client id this access point registered with the provider.

#### `HTTP_API_CONNECTOR_<instance>_CLIENT_SECRET_FILE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

File holding the OAuth2 client secret, re-read on each use so a
rotated secret at an unchanged path needs no restart. A connector may
instead carry a secret stored through the admin pages; this setting
wins where both exist. A connector whose secret cannot be read is
still LISTED, and fails when somebody tries to connect it with a 503
naming it -- so check a new connector with the admin test rather than
waiting for a user to find it. Holds or names a credential: keep it
readable only by the account the server runs as.

#### `HTTP_API_CONNECTOR_<instance>_CREDD`

**Boolean.** Default `false`. A change is installed by `condor_reconfig`.

Whether users may keep this account's access token in their credd,
under this connector's service name, for a GAHP or a transfer plugin
to read. A user stores it with POST /api/v1/connect/<id>/credd; while
they keep using it, this server replaces it before it expires. A job
that names the service in use_oauth_services gets the token on its
execute point.

#### `HTTP_API_CONNECTOR_<instance>_ENABLED`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Whether the connector is offered at all. Default true, so a connector
is turned off by setting this rather than by removing its
configuration.

#### `HTTP_API_CONNECTOR_<instance>_GROUPS`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Group(s) whose members may connect this account. A connector with none
may be connected by NOBODY, the same way a site app with no groups is
not published: an empty value is far more often a mistake than a
deliberate "nobody". Write "*" for every signed-in user. Membership is
re-read on each use rather than recorded when the account was
connected, so removing somebody from the group takes their access
away.

#### `HTTP_API_CONNECTOR_<instance>_KEEP_REFRESH_TOKEN`

**Boolean.** Default `false`. A change is installed by `condor_reconfig`.

Keep renewing with the refresh token from the user's original grant
and ignore any new one the provider returns. For a provider that
issues a new refresh token on each renewal and then refuses it, as the
OA4MP 5.3 token issuer does. Leave it false for any other provider:
one that rotates refresh tokens may revoke the whole grant when an old
token is reused.

#### `HTTP_API_CONNECTOR_<instance>_KIND`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Which shipped connector definition to use, for an id that is not
itself one.

#### `HTTP_API_CONNECTOR_<instance>_SCOPES`

**List, separated by commas or spaces.** Unset by default. A change is installed by `condor_reconfig`.

The scopes requested when a user connects this account, separated by
spaces as RFC 6749 delimits them -- the spelling a provider's own
documentation uses, so it can be pasted. `HTTP_API_OAUTH2_SCOPES` is
read the same way.

#### `HTTP_API_CONNECTOR_<instance>_TOKEN_FORMAT`

**String.** Unset by default. A change is installed by `condor_reconfig`.

How the provider's token endpoint shapes its answers. oauth2 (the
default) is RFC 6749. tapis is the Tapis v3 Authenticator, which wraps
its tokens in a result envelope; with it, the client credentials go in
a Basic Authorization header.

#### `HTTP_API_CONNECTOR_<instance>_TOKEN_URL`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The provider's token endpoint, for a connector that is not a shipped
one.

#### `HTTP_API_CONNECTOR_<instance>_TRANSFER`

**String.** Unset by default. A change is installed by `condor_reconfig`.

How files a job names from this account reach it. spool (the default):
this server fetches them and spools them as job input, and no token
leaves it. direct: the transfer plugin on the execute point fetches
them with the user's token from the credd, which needs CREDD = true.

### `HTTP_API_CONNECTOR_CREDD_KEEPALIVE`

**Duration.** Default `168h`. A change is installed by `condor_reconfig`.

How long after a user last stored a direct connector's token in the
credd this server keeps replacing it before it expires. A store
request restarts the clock. The server also stops once the credd no
longer holds the token, which is what the credd does for a user with
no jobs, so this bounds the work for a user who keeps a job queued
without storing again. Long, because an HPC pilot can wait in a batch
queue for days.

### `HTTP_API_CONNECTOR_OUTPUT_SWEEP_INTERVAL`

**Duration.** Unset leaves the sweep off. Changing it needs a restart.

How often finished jobs are swept for output to deliver to a connected
account, as a duration with a unit. A bare number is refused rather
than guessed at, and anything under a minute is raised to one with a
message: sweeping faster asks the queue and the provider about the
same finished jobs more often than they can change, and a provider's
rate limit is a real consequence. Read at startup; the running ticker
does not re-read it, so a change needs a restart even though the rest
of the connector configuration reloads.

### `HTTP_API_CONNECTOR_PREFIX`

**String.** Default `webapi`. Changing it needs a restart.

The prefix of the credd service names this server stores
connected-account credentials under. Change it only to keep two
servers sharing one credd from seeing each other's credentials.

### `HTTP_API_CREDD_ADDRESS`

**String.** Unset by default. Changing it needs a restart.

Pin the credd this server talks to, as a sinful address, overriding
discovery. Single-AP mode only -- refused in multi-AP mode, where each
access point's schedd names its own. Normally unnecessary: the credd
is read from the schedd itself, which publishes CredDIpAddr in its ad
and address file, the same binding DCSchedd::getCreddAddress uses. Set
it when fronting a remote schedd that does not advertise one, since a
credd that is not the submitting schedd's accepts credentials and
leaves jobs held anyway.

### `HTTP_API_DAGMAN_ENVIRONMENT`

**String.** Unset by default. Changing it needs a restart.

Extra environment for the DAGMan manager job, as whitespace-separated
KEY=VALUE pairs. A scheduler-universe job gets only the environment
its ad carries, and getenv cannot help because it would capture THIS
server's environment rather than the access point's. PATH is set for
you. Set CONDOR_CONFIG here if the access point keeps its
configuration somewhere other than the default. A DAG's own ENV SET
pairs merge in underneath, so what is configured here wins and a
workflow cannot redirect CONDOR_CONFIG by writing one line of DAG. A
malformed entry is logged and skipped rather than fatal: losing one
variable is a smaller failure than an access point that will not
start.

### `HTTP_API_DAGMAN_PATH`

**String.** Unset asks the schedd for BIN once and uses $(BIN)/condor_dagman, falling back to /usr/bin/condor_dagman when that query is refused. Changing it needs a restart.

An absolute path to condor_dagman on the ACCESS POINT. Normally
unnecessary: set it only where the schedd refuses the READ-level
config query that discovery uses.

### `HTTP_API_DATA_SOURCES`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Names the data sources this server lists on its users' behalf. Each is
then configured by the `HTTP_API_DATA_SOURCE_<instance>_*` settings.

### `HTTP_API_DATA_SOURCE_<instance>_*`

A collection in a Pelican federation that users of this server can
list, through GET /api/v1/data/<name>/list and the list_data MCP tool.
Without a CONNECTOR, listing is anonymous, so only public data can be
listed.

#### `HTTP_API_DATA_SOURCE_<instance>_CONNECTOR`

**String.** Unset by default. A change is installed by `condor_reconfig`.

An oauth2 connector, one of `HTTP_API_CONNECTORS` such as site:ospool,
whose token this source is listed with: each caller's own, so they see
what their token allows. A caller who has not connected that account
is told to. Unset lists anonymously.

#### `HTTP_API_DATA_SOURCE_<instance>_FEDERATION`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The discovery host of the federation, such as osg-htc.org for the
OSDF.

#### `HTTP_API_DATA_SOURCE_<instance>_ROOT`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The collection a listing starts at and cannot go above, such as
/ospool/uc-shared/public. It may be a template: {user} expands to the
authenticated caller and {initial} to the first letter of that name,
so a per-user area can be written /ospool/ap40/data/{user}.

### `HTTP_API_DBMIRROR_ADDRESS`

**String.** Unset by default. Changing it needs a restart.

Dial this sinful string instead of the mirror's advertised MyAddress,
for a mirror reachable only over NAT, a tunnel, or a Kubernetes
Service. Freshness still comes from the collector ad -- this changes
where to connect, not whether the mirror is current enough to trust --
and it applies whether the mirror was found through the collector or
not.

### `HTTP_API_DBMIRROR_MAX_LIMIT`

**Whole number.** Default `2000`. Changing it needs a restart.

The most records one mirror-served response carries when the request
asks for whole records. A larger match set is not an error: the
response sets has_more and the rest is fetched a page at a time. Raise
it for a reporting client that would rather make one big request than
many small ones.

### `HTTP_API_DBMIRROR_MAX_PROJECTED_LIMIT`

**Whole number.** Default `10000`. Changing it needs a restart.

The same ceiling for a request that names a projection. Higher than
the one above because a projected row is a few hundred bytes rather
than tens of kilobytes.

### `HTTP_API_DBMIRROR_NAME`

**String.** Unset by default. Changing it needs a restart.

Pin job-queue routing to the htcondordb mirror advertising this Name.
Set it when more than one mirror advertises to the pool: nothing in
the ad says which schedd each one mirrors, so without a pin the
freshest is chosen, which is a guess.

See [Mirror routing](../../webapi/httpserver/README.md#configuration).

### `HTTP_API_DBMIRROR_REQUIRED`

**Boolean.** Default `false`. Changing it needs a restart.

Never fall back to the schedd. A read the mirror cannot serve fails
instead of becoming load on the access point it was meant to spare.

See [Which failures are 503 and which are
400](../../webapi/httpserver/README.md#configuration).

### `HTTP_API_DBMIRROR_TOKEN_SUBJECT`

**String.** Unset asserts condor@<trust domain>. Changing it needs a restart.

The identity the token this server presents to the htcondordb mirror
asserts. Set it when the mirror authorizes a different name.

### `HTTP_API_DB_PATH`

**String.** Unset uses $(LOCAL_DIR)/htcondor-api.db. Changing it needs a restart.

The unified SQLite database holding sessions, OAuth2 and IDP state,
templates and API keys. It runs in WAL mode, so expect -wal and -shm
files beside it: back up or copy all three together, and put it on a
filesystem with working locking -- a local disk rather than NFS.

See [The database](index.md#the-database).

### `HTTP_API_DESKTOP_IMAGE`

**String.** Unset, a desktop session needs the caller to name an image. Changing it needs a restart.

The container image a desktop session runs when the caller names none.
Unlike `HTTP_API_VSCODE_IMAGE`, a caller's image is honoured: a
desktop's applications come from its image, and a caller can already
submit a job with any image. It needs TurboVNC, a desktop environment,
and a passwd entry for the job's UID (Apptainer adds one; under Docker
the image needs nss_wrapper). With neither this nor a caller's image,
creating a desktop is refused. A profile's IMAGE wins over it for
sessions launched with that profile.

See [Desktop sessions](interactive.md#desktop-sessions).

### `HTTP_API_DESKTOP_VM_IMAGE`

**String.** Unset, a desktop from a VM image needs the caller to name one. Changing it needs a restart.

The VM disk image a desktop session boots when the caller chooses a VM
image and names none. It is a URL the execute point downloads
(osdf://, pelican://, https://), and its file name ends in .qcow2,
.img or .raw. The image must start straight into a logged-in desktop.
A caller's image is honoured, as for `HTTP_API_DESKTOP_IMAGE`. The
session runs in the VM universe, on execute points that offer it.

See [Desktop sessions](interactive.md#desktop-sessions).

### `HTTP_API_ENABLE_IDP`

**Boolean.** Default `false`. Changing it needs a restart.

Run the built-in identity provider, so this server signs users in
itself instead of sending them to an external one. Off by default. The
provider shares the unified application database; the separate
`HTTP_API_IDP_DB_PATH` it once had is no longer read.

### `HTTP_API_ENABLE_MCP`

**Boolean.** Default `false`. Changing it needs a restart.

Serve the MCP endpoint at /mcp, the /mcp/oauth2/* spelling of the
OAuth2 endpoints, and the mcp:read and mcp:write scopes in OAuth2
metadata. Required by the chat assistant. OAuth2 itself is served
whenever the web UI OR MCP is on, so a web UI with this off still logs
people in and serves the device flow.

See [Agents: MCP, site skills, chat](agents.md).

### `HTTP_API_GENERIC_OS_USERS`

**String.** Unset by default. Changing it needs a restart.

The pool of generic OS accounts this server assigns, at access
approval or for a SCIM User with osUser "pool", to somebody with no
Unix account of their own: names and ranges separated by commas or
spaces, a range being a format with one integer verb followed by
:lo-hi (gen%04d:1-500 is gen0001 to gen0500). The accounts must exist
on the access point. Names the schedd's own AP_GENERIC_OS_USERS holds
are never assigned. Unset means no pool. A value that does not parse
refuses to start, as does setting this and
`HTTP_API_GENERIC_OS_USERS_KNOB` together.

See [Generic accounts](accounts.md#generic-accounts).

### `HTTP_API_GENERIC_OS_USERS_KNOB`

**String.** Unset by default. Changing it needs a restart.

Read the generic account pool from this knob of the access point's
configuration instead, in the same format as
`HTTP_API_GENERIC_OS_USERS`, each time it is needed.

See [Generic accounts](accounts.md#generic-accounts).

### `HTTP_API_GENERIC_OS_USER_QUARANTINE`

**Duration.** Unset keeps a retired account in quarantine until an administrator marks it cleaned. Changing it needs a restart.

How long a generic account stays out of the pool after its user is
retired, when no administrator marks it cleaned first. A value without
a unit refuses to start.

See [Generic accounts](accounts.md#generic-accounts).

### `HTTP_API_GROUP_SOURCE`

**String.** Unset keeps the groups the token carried, as "token" does. Changing it needs a restart.

Where group membership comes from, as a comma-separated list: token
(or oidc) keeps the groups the token carried, system (or unix) reads
the account database, and file:<path> reads a groups file. Local
sources are unioned, but token may NOT be mixed with one: groups come
either from the token or from this machine, and a list naming both
refuses to start rather than picking. db adds the database access
groups (access:<name>, provisional access among them) as a separate
set, matched only by access: entries of `HTTP_API_WEBUI_ACCESS_GROUPS`
and `HTTP_API_MCP_ACCESS_GROUPS`; it combines with token or with local
sources. Unset means token, which is the default and the only option
in a container, where there is no account database to read.
Independent of `HTTP_API_IDENTITY_MAP`.

See [Local identity mapping](auth.md#local-identity-mapping) and
[Provisional access](accounts.md#provisional-access).

### `HTTP_API_HUB_ADDRESS`

**String.** Unset by default. Changing it needs a restart.

Dial one hub at this sinful string rather than finding it in the
collector. It goes with at most one name: an address with several
names is refused rather than guessed at.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_HUB_FAIL_AFTER`

**Whole number.** Default `2`. Changing it needs a restart.

How many federation_sources reads of the active hub must fail in a row
before reads move to another.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_HUB_NAME`

**List, separated by commas or spaces.** Unset by default. Changing it needs a restart.

Name the federation hubs to read from, instead of discovering every
HTCondorDB ad that carries FederationConstraint.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_HUB_SETTLE_SECONDS`

**Whole number.** Default `90`. Changing it needs a restart.

How long after a switch the new hub's access points are reported
settling rather than fresh, and a by-id miss on it is asked of the
access point as well. The default is htcondordb's own fresh threshold
of 60 seconds and a margin.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_HUB_SWITCH_MARGIN`

**Whole number.** Default `1`. Changing it needs a restart.

How many more fresh access points another hub must hold to count as
fresher.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_HUB_SWITCH_SECONDS`

**Whole number.** Default `120`. Changing it needs a restart.

How long another hub must hold more fresh access points before reads
move to it, and the least time between two such switches.

See [Two hubs](multi-ap.md#two-hubs).

### `HTTP_API_IDEMPOTENCY_KEY_CHECK`

**String.** Unset is AUTO. Changing it needs a restart.

How much of the idempotency-key guarantee this access point enforces.
NONE does not check at all; QUEUE checks the live job queue; FULL
checks the queue and the mirrored history, which is what makes a key
reused after its job finished still a duplicate; AUTO is FULL where an
htcondordb mirror is configured and QUEUE where none is. OFF and FALSE
read as NONE, TRUE as FULL. Anything else is reported and AUTO
applies.

### `HTTP_API_IDEMPOTENCY_KEY_HISTORY_WINDOW`

**Whole number.** Unset consults the whole history. Changing it needs a restart.

How far back, in whole seconds, the history lookup reads, as a floor
on EnteredHistoryTime. It trades the guarantee for the cost of the
read: a key reused after the window reads as unused. Unset consults
the whole history, which is what the index is there for, so set this
only where that read is measurably too expensive.

### `HTTP_API_IDEMPOTENCY_KEY_RETENTION`

**Whole number.** Unset keeps a key claimed for one hour. Changing it needs a restart.

How long, in whole seconds, a key this server submitted stays claimed
in memory. It covers the window in which a finished job is in neither
the live queue nor the mirrored history yet, so it wants to be longer
than the gap between the schedd writing a job out and the mirror
carrying it. A value that is not a non-negative whole number is
reported and the default applies.

### `HTTP_API_IDEMPOTENCY_KEY_TIMEOUT`

**Whole number.** Unset bounds the lookups at 10 seconds. Changing it needs a restart.

How long, in whole seconds, the queue and history lookups get between
them. A keyed submission waits on them, so this is also the longest
the check can delay one. Reported and defaulted the same way as above
when it is not a non-negative whole number.

### `HTTP_API_IDENTITY_MAP`

**String.** Unset by default. Changing it needs a restart.

Ordered strategies for turning a token subject into a local account,
separated by commas; the first to answer wins. gecos matches the
subject against accounts' GECOS names, username treats it as a login
name, placementd asks condor_placementd, and userrec finds the schedd
owner record whose _htc_SignInIdentities lists the sign-in identity.
Unset does no mapping. An unparseable list refuses to start rather
than falling back to an unmapped identity, which would own no jobs.

See [Local identity mapping](auth.md#local-identity-mapping) and
[Mapping sign-ins through the
records](accounts.md#mapping-sign-ins-userrec).

### `HTTP_API_IDENTITY_MAP_PASSWD_FILE`

**String.** Unset by default. Changing it needs a restart.

Read accounts from this file instead of /etc/passwd. Both the index
and the re-check use it, so the two cannot disagree. Read only when
subject mapping or a local group source is configured.

### `HTTP_API_IDENTITY_MAP_REQUIREMENTS`

**String.** Unset offers the local strategies to every sign-in. Changing it needs a restart.

Which sign-ins the gecos and username strategies of
`HTTP_API_IDENTITY_MAP` may match to a local account, as a ClassAd
expression over the token's claims, for example idp ==
"https://login.wisc.edu/idp/shibboleth". A sign-in it is not true for
goes on to the other strategies. Who may sign in at all is
`HTTP_API_OAUTH2_REQUIREMENTS`. It may name the claims eppn, eptid,
email, email_verified, given_name, family_name, name, idp, idp_name,
affiliation, ou, sub and iss; one that names another, or does not
parse, stops the server at startup.

See [Local identity mapping](auth.md#local-identity-mapping).

### `HTTP_API_IDENTITY_MAP_STRIP_DOMAIN`

**Boolean.** Default `false`. Changing it needs a restart.

Also try the local part of a scoped subject, so bockelman@wisc.edu
matches a GECOS of bockelman. The full subject is tried first, so this
only ever adds a fallback. Which providers' sign-ins are matched is
decided by `HTTP_API_IDENTITY_MAP_REQUIREMENTS`, not here. Refuses to
start on a non-boolean.

### `HTTP_API_IDENTITY_MAP_TTL`

**Duration.** Default `5m`. Changing it needs a restart.

How long the account index, group answers and GECOS answers are
reused. The index is rebuilt in the background on this interval. A
login that finds it older than this is answered from it while a
rebuild runs, and waits for a rebuild only when there is no index or
it is more than ten times this old. After a failed rebuild, logins
start another at most once a minute. When a group or GECOS answer has
expired and the lookup replacing it fails or takes longer than one
second, the expired answer is used, for up to one hour after it was
read; a slow lookup finishes in the background. A value that is not a
positive duration is reported and the default kept, rather than
refusing to start: a stale index is a performance question, not a
correctness one.

### `HTTP_API_IDLE_TIMEOUT`

**Duration.** Default `120s`. Changing it needs a restart.

How long a keep-alive connection may sit idle before the server closes
it, as a Go duration.

### `HTTP_API_IDP_ACCESS_TOKEN_LIFESPAN`

**Duration.** Unset issues access tokens that live one hour. Changing it needs a restart.

How long an access token the built-in identity provider issues stays
valid, as a Go duration. A value that is not a duration, or is not
positive, refuses to start rather than being quietly ignored -- a
token lifetime is not something to get wrong silently. Read only when
`HTTP_API_ENABLE_IDP` is on.

### `HTTP_API_IDP_ISSUER`

**String.** Unset by default. Changing it needs a restart.

The issuer the built-in identity provider names in its own documents.
Unset derives it the same way `HTTP_API_OAUTH2_ISSUER` is derived,
from the externally-visible URL. Read only when `HTTP_API_ENABLE_IDP`
is on.

### `HTTP_API_IDP_REFRESH_TOKEN_LIFESPAN`

**Duration.** Unset issues refresh tokens that live 30 days. Changing it needs a restart.

How long a refresh token the built-in identity provider issues stays
valid. It has to be at least the access token lifespan, or the
provider refuses to start: a refresh token that dies first makes every
refresh fail after the access token expires. Read only when
`HTTP_API_ENABLE_IDP` is on, and refused the same way as above when it
is not a positive duration.

### `HTTP_API_INTERACTIVE_DESKTOP`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Offer desktop sessions (a Linux desktop in the browser). On by
default, and otherwise exactly as above.

### `HTTP_API_INTERACTIVE_EXTRA_SUBMIT`

**String.** Unset by default. Changing it needs a restart.

Extra submit-file lines added to every interactive session job --
terminal, VS Code, desktop and JupyterLab. Operator-only
configuration, spliced in as written, as with the submit-file settings
above.

### `HTTP_API_INTERACTIVE_JUPYTER`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Offer JupyterLab sessions. On by default. Turning it off refuses new
ones while sessions already running keep working, so they drain rather
than being dropped -- which is why it is applied by a reconfigure and
not by a restart. A value that is not a boolean refuses to start.

See [Which applications this access point
offers](interactive.md#which-applications-this-access-point-offers).

### `HTTP_API_INTERACTIVE_PROFILES`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Names the interactive session profiles this access point offers, in
the order they are listed. Each is then configured by the
`HTTP_API_INTERACTIVE_PROFILE_<instance>_*` settings. A profile's id
is its name lower-cased: letters, digits, '-' and '_'.

### `HTTP_API_INTERACTIVE_PROFILE_<instance>_*`

A named launch of one interactive application -- its image and
resources, and who is offered it -- listed by GET
/api/v1/interactive/profiles and started by naming it in the
application's launch request. A profile is the whole launch: a request
naming it must leave image, cpus, memory_mb, disk_mb, gpus, the GPU
constraints and submit_lines out, or at zero or empty, and what the
profile leaves unset gets the server's default. A profile whose
settings are not valid is left out, with an error in the log naming
the setting; the others still load.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_CPUS`

**Whole number.** Unset leaves the application's default. A change is installed by `condor_reconfig`.

CPU cores requested.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_DESCRIPTION`

**String.** Unset by default. A change is installed by `condor_reconfig`.

One sentence saying what the profile is for.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_DISK`

**String.** Unset leaves the application's default. A change is installed by `condor_reconfig`.

Scratch disk requested, in MB, with the same units as MEMORY.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_EXTRA_SUBMIT`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Submit-file lines added to every session the profile starts, after
`HTTP_API_INTERACTIVE_EXTRA_SUBMIT`. Operator-only configuration,
spliced in as written. Not shown to users. A block that
`HTTP_API_SUBMIT_FILE_OVERRIDES` would refuse leaves the profile out.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_GPUS`

**Whole number.** Unset leaves the application's default. A change is installed by `condor_reconfig`.

GPUs requested, for an application that takes them (jupyter,
terminal).

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_GROUPS`

**String.** Unset offers the profile to everyone who may use its application. A change is installed by `condor_reconfig`.

Group(s) whose members may see and launch the profile, read as
`HTTP_API_SITE_APP_<instance>_GROUPS` is: comma-separated, or a JSON
array; "*" is every signed-in user. A value naming no group leaves the
profile out. It decides who is offered the preset, not who may use
what the preset selects: any user can submit a job with the same
image, requests and submit lines. Restrict those with HTCondor policy
(START expressions, schedd submit transforms).

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_IMAGE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The container image, for an application that takes one (jupyter,
vscode, desktop). A bare name is given docker://, as the launch
request's image is; whitespace is refused. It takes precedence over
`HTTP_API_VSCODE_IMAGE` and `HTTP_API_DESKTOP_IMAGE`. Unset runs the
application's default image; a desktop profile with neither this nor
`HTTP_API_DESKTOP_IMAGE` is left out.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_LABEL`

**String.** Unset by default. A change is installed by `condor_reconfig`.

What the profile is called on the launch page. Required.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_MEMORY`

**String.** Unset leaves the application's default. A change is installed by `condor_reconfig`.

Memory requested, read as request_memory is: a bare number is MB, and
K, M, G or T scale it.

#### `HTTP_API_INTERACTIVE_PROFILE_<instance>_TYPE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The interactive application the profile starts: jupyter, vscode,
desktop or terminal. Required. A profile is not offered while its
application is turned off.

### `HTTP_API_INTERACTIVE_REQUIREMENTS`

**String.** Unset by default. Changing it needs a restart.

ClassAd expression ANDed into the Requirements of every interactive
session job. A terminal is only worth starting on a machine it can be
attached to, and whether that works is a property of the machine. An
expression that does not parse refuses to start rather than being
dropped, since a dropped requirement sends sessions to machines they
cannot be used on.

### `HTTP_API_INTERACTIVE_TERMINAL`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Offer terminal sessions. On by default, and otherwise as above.
Turning it off also withdraws the MCP interactive_session_start tool,
which starts the same thing.

### `HTTP_API_INTERACTIVE_VSCODE`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Offer VS Code sessions. On by default, and otherwise exactly as above.

### `HTTP_API_JOB_AP_TOKEN`

**Boolean.** Default `false`. Changing it needs a restart.

Give a job that names htcondor_ap in use_oauth_services an IDTOKEN for
its owner, and replace it while the job is in the queue. The
terminals, interactive sessions, notebooks and applications this
server starts ask for one and are set up to use it, so condor_submit
and condor_q in them reach this access point. The token carries READ
and WRITE, and is on the execute node while the job runs. Needs a
condor_credd with SEC_CREDENTIAL_DIRECTORY_OAUTH, and does nothing in
multi-AP mode.

See [Submitting from inside a
job](interactive.md#submitting-from-inside-a-job).

### `HTTP_API_JOB_AP_TOKEN_LIFETIME`

**Duration.** Default `2h`. Changing it needs a restart.

How long such a token is valid, as a Go duration. It is replaced at
half of that, so a job always holds one with time left. Less than 30m
is raised to 30m.

See [Submitting from inside a
job](interactive.md#submitting-from-inside-a-job).

### `HTTP_API_JOB_FILE_SHARE_MAX_BYTES`

**Size.** Default `256M`. Changing it needs a restart.

The largest file a job-file download URL serves: one file read out of
a running job's scratch directory over condor_ssh_to_job, as
create_job_file_download_url and POST /api/v1/jobs/{id}/jobfile/share
mint them. A bigger file is refused with 413 when the URL is fetched,
and the tool refuses to mint a URL for one. It also bounds the output
an exec_in_job or interactive_session_exec call with stdout=url keeps:
past it the output is discarded and the call reports the overflow. The
earlier outputs a job keeps come to no more than this between them, so
url mode holds at most twice it in a job. Written as a byte count or a
size -- 64M, 1G -- in powers of 1024. The file is streamed from the
job and never stored here. At most 2 downloads of one URL and 4 from
one job run at once (more get 429); each download may take 2 minutes
plus a second per 256 KiB of the file, and is ended if the job sends
nothing for a minute.

### `HTTP_API_JOB_IDTOKEN_GROUPS`

**String.** Unset lets nobody have a token minted, whatever HTTP_API_JOB_IDTOKEN_SCOPES says. Changing it needs a restart.

Group(s) whose members may have an IDTOKEN minted into their job's
input sandbox. Comma-separated, or a JSON array to spell a group name
containing a comma; "*" is every signed-in user. Unset means nobody,
as for a connector's or a site app's GROUPS: an empty value is far
more often a mistake than a deliberate "everyone". The groups are read
from the caller's sign-in session, or from this machine's account
database for a request made without one; a caller whose membership
neither can report is refused.

See [An IDTOKEN in a job's
sandbox](auth.md#an-idtoken-in-a-jobs-sandbox).

### `HTTP_API_JOB_IDTOKEN_MAX_LIFETIME`

**Whole number.** Unset allows up to seven days (604800 seconds). Changing it needs a restart.

The longest, in whole seconds, an IDTOKEN minted into a job's input
sandbox may be valid. A request for longer is refused rather than
shortened. A pilot can wait in a batch queue for days before it
starts, so this wants to cover that wait. A value that is not a
positive whole number is reported and the default applies.

See [An IDTOKEN in a job's
sandbox](auth.md#an-idtoken-in-a-jobs-sandbox).

### `HTTP_API_JOB_IDTOKEN_SCOPES`

**List, separated by commas or spaces.** Unset disables the feature, and a request for a token is refused. Changing it needs a restart.

The HTCondor authorization levels an IDTOKEN minted into a job's input
sandbox may carry, separated by commas or whitespace, e.g. "READ,
ADVERTISE_STARTD, ADVERTISE_MASTER" for a pilot startd reporting to
this access point. A request names the levels it wants, and each must
be in this list and held by the credential the request was made with.
Only READ, WRITE, ADVERTISE_MASTER, ADVERTISE_STARTD and
ADVERTISE_SCHEDD may be listed; any other entry is reported and
ignored. The token is the user's own, readable by them in the job's
spool, so this is what they could get from condor_token_fetch, bounded
by this list.

See [An IDTOKEN in a job's
sandbox](auth.md#an-idtoken-in-a-jobs-sandbox).

### `HTTP_API_JOB_ID_CODEC`

**String.** Unset uses "at". Changing it needs a restart.

The text form of a job id in URLs and SSH gateway usernames. The one
built-in codec is "at", which spells a job 123.0@ap40.example.org. An
unknown name refuses to start.

See [Multi-AP mode](multi-ap.md).

### `HTTP_API_JOB_QUEUE_LOG`

**String.** Unset uses JOB_QUEUE_LOG when that file is actually present. Changing it needs a restart.

The schedd's job queue log, tailed to serve the job change stream, or
the word none to switch the stream off. Unset falls back to
JOB_QUEUE_LOG where the file is there, which is the case when this
server shares a host with its schedd; where it does not -- an API
server in its own container, the usual deployment -- there is nothing
to tail and that is not a misconfiguration. Named explicitly and
absent is an operator error, and is reported as one.

### `HTTP_API_JUPYTER_KERNEL_IDLE_SEC`

**Whole number.** Default `3600`. Changing it needs a restart.

How long in whole seconds a JupyterLab kernel may sit without
executing before it is culled and the server shuts down. Measured from
kernel execution rather than HTTP traffic, so a tab polling in the
background does not look busy. Zero disables it, and an unreadable
value is reported as above.

### `HTTP_API_JUPYTER_MAX_LIFETIME_SEC`

**Whole number.** Default `28800`. Changing it needs a restart.

Wall-clock ceiling on a JupyterLab session in whole seconds, counted
from when it starts running. Enforced by the schedd through
periodic_remove, so it holds whatever the sandbox or the browser are
doing. It bounds the other browser applications too, VS Code among
them: both are a browser app in a job, and an operator who has decided
how long one may live has decided for the other. Zero disables it. A
value that is not a non-negative whole number is reported and the
default applies.

### `HTTP_API_JUPYTER_RECONNECT_GRACE_SEC`

**Whole number.** Default `300`. Changing it needs a restart.

How long in whole seconds a session whose tunnel dropped is kept for
its helper to dial back. Meanwhile the session stays listed and its
proxy answers 503 with Retry-After; past it the session is closed and
a late redial is refused, which ends the job. Not turnable off either:
zero, negative and unreadable values fall back to the default and
anything above 3600 is clamped, each with a report.

### `HTTP_API_JUPYTER_START_GRACE_SEC`

**Whole number.** Default `14400`. Changing it needs a restart.

How long in whole seconds a JupyterLab job may wait to start
executing, counted from submission. Past it the schedd removes the job
and the token it would have connected with expires ten minutes later,
so a job never starts holding a token that is already dead. A job that
ran and went back to the queue -- evicted, or held and released -- is
removed too, because it would rerun with a token its first run spent.
This cannot be turned off: zero, negative and unreadable values fall
back to the default and anything above 604800 (seven days) is clamped,
each with a report.

### `HTTP_API_JUPYTER_WORK_DIR`

**String.** Unset uses a directory under the system temporary directory. Changing it needs a restart.

Where the helper binary and token files for JupyterLab submissions are
staged. The helper itself is built into this binary, so nothing has to
be found on disk; this is only where it is written out to be
transferred.

### `HTTP_API_KEK_FILE`

**String.** Unset generates the database key once and wraps it under the HTCondor signing keys. Changing it needs a restart.

A file holding the master key-encryption key the application
database's secrets are sealed with: 32 raw bytes or 64 hex characters,
mode 0600 or 0400. Generate one with "openssl rand -hex 32 > <path> &&
chmod 0600 <path>". Set it only to supply the key from somewhere
staged out of band; the contents are checked when the key is loaded,
not when this is read, so a bad file is reported by the server that
needs it rather than here.

See [Sealed secrets](index.md#sealed-secrets).

### `HTTP_API_LISTEN_ADDR`

**String.** Default `:8080`. Changing it needs a restart.

The address to listen on. Bound in addition to the shared-port
endpoint when condor_master started this server, not instead of it.
The -listen command-line flag overrides it, for trying a port without
editing configuration. An older spelling of this setting is still
honoured and names this one in the log when it is used.

### `HTTP_API_LLM_API_KEY_FILE`

**String.** Unset by default. Changing it needs a restart.

File holding the API key for the model this server talks to. Setting
it is what enables the chat assistant. The file must not be
world-accessible: 0600, 0400 or 0440, the last being what a Kubernetes
secret volume is under fsGroup. Holds or names a credential: keep it
readable only by the account the server runs as.

### `HTTP_API_LLM_API_URL`

**String.** Unset by default. Changing it needs a restart.

The full URL of the upstream messages endpoint, for a proxy or gateway
in place of the vendor's own. Unset talks to the vendor directly.

### `HTTP_API_LLM_AUTH_SCHEME`

**String.** Unset sends the key as x-api-key. Changing it needs a restart.

How the key is presented upstream: x-api-key, which is what the
vendor's own API reads, or bearer, which is what an OpenAI-style
gateway fronting it authenticates.

### `HTTP_API_LLM_MODEL`

**String.** Unset by default. Changing it needs a restart.

The model to use, as the upstream knows it -- which behind a gateway
is the gateway's name for it rather than the vendor's. Unset uses the
built-in default.

### `HTTP_API_LLM_OPERATOR_INSTRUCTIONS_FILE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

File of site-policy text appended to every chat system prompt, last,
so that it outranks the standard prompts. Re-read on reconfigure
whether or not the path changed, and a read that fails keeps the
previous text rather than dropping the policy. Like the key file it
must not be world-accessible. Holds or names a credential: keep it
readable only by the account the server runs as.

### `HTTP_API_LOG`

**String.** Unset logs to stdout. Changing it needs a restart.

Where this daemon writes its log: a file, or the words stdout or
stderr. A named file that cannot be written falls back to stdout with
a message -- except under condor_master, where stdout is discarded and
there would be nowhere to report anything, so the daemon refuses to
start and the reason goes to the master's log instead.

### `HTTP_API_MCP_ACCESS_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members may reach /mcp at all. Comma-separated, or a JSON
array to spell a group name containing a comma. Unset, with
`HTTP_API_MCP_ACCESS_USERS` unset too, places no requirement on the
surface and every authenticated caller reaches it; naming anybody in
either half restricts it to the people named.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_MCP_ACCESS_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users who may reach /mcp, named individually rather than through a
group -- which is the only half that decides anything where
`HTTP_API_GROUP_SOURCE` is token and the token carries no groups.
Identities are compared the way HTCondor compares two users: the
domain case-insensitively, the part before the @ exactly, and a bare
name matches only a bare name. Write alice@example.org, not alice,
where the access point reports fully-qualified users. Naming somebody
here restricts the surface to the people named, here or in
`HTTP_API_MCP_ACCESS_GROUPS`.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_MCP_BASE_URL`

**String.** Unset by default. Changing it needs a restart.

The externally-visible base URL of the MCP listener, for a deployment
that serves MCP on an address of its own. Unset, MCP is reached at
`HTTP_API_BASE_URL` like everything else.

### `HTTP_API_MCP_CIMD`

**Boolean.** Default `true`. Changing it needs a restart.

Resolve an https:// MCP client_id as a Client ID Metadata Document,
making the client a public one. On by default, which is the
open-ecosystem posture: the SSRF guards apply whatever this is set to,
and `HTTP_API_MCP_CIMD_ALLOWED_HOSTS` narrows which hosts a document
may be fetched from. Set false to require dynamic client registration
instead.

See [MCP OAuth2 clients](auth.md#mcp-oauth2-clients).

### `HTTP_API_MCP_CIMD_ALLOWED_HOSTS`

**List, separated by commas or spaces.** Unset by default. Changing it needs a restart.

Host or .domain patterns a CIMD client_id may point at, separated by
commas or whitespace. Empty allows any host, with the SSRF guards
still applying. Worth setting in production: without it,
unauthenticated callers choose which public hosts this server fetches
from. Read as a raw string and split downstream, on whitespace as well
as commas, so a list written either way keeps working.

### `HTTP_API_MCP_CONFIRM_REMOVE_OVER`

**Whole number.** Default `0`. A change is installed by `condor_reconfig`.

The same, for the number of jobs remove_jobs would remove. Zero is
off. Counting the matches costs one extra queue query per gated call,
which is why it is not on by default.

### `HTTP_API_MCP_CONFIRM_SUBMIT_OVER`

**Whole number.** Default `0`. A change is installed by `condor_reconfig`.

Ask the person running the client to confirm before submit_job submits
more than this many jobs. Zero, the default, is off. This is a prompt
and not a limit: a client that cannot present the question --
including any client older than MCP protocol 2026-07-28 -- proceeds
unasked, logged at WARN.

See [Asking a person before a bulk
operation](agents.md#asking-a-person-before-a-bulk-operation).

### `HTTP_API_MCP_DCR`

**Boolean.** Default `true`. Changing it needs a restart.

Accept dynamic client registration (RFC 7591) at /oauth2/register, and
at /mcp/oauth2/register where MCP is on. On by default. Set false for
a deployment whose clients are all seeded, operator-provisioned or
CIMD: registration is then refused with 403 and the endpoint is not
advertised.

See [MCP OAuth2 clients](auth.md#mcp-oauth2-clients).

### `HTTP_API_MCP_DISABLED_TOOLS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

MCP tools this access point does not offer, as glob patterns separated
by commas or whitespace.

See [Disabling tools](agents.md#disabling-tools).

### `HTTP_API_MCP_LISTEN_ADDR`

**String.** Unset by default. Changing it needs a restart.

A second address to serve MCP on, separate from
`HTTP_API_LISTEN_ADDR`. Unset serves MCP on the one listener, which is
what almost every deployment wants; this is for separating the agent
surface onto its own port or interface.

### `HTTP_API_MCP_MAX_REQUEST_DURATION`

**Duration.** Unset stops an MCP request at 15 minutes. Changing it needs a restart.

Hard stop on an MCP request that is still making progress. While one
runs its write deadline is moved forward, so `HTTP_API_WRITE_TIMEOUT`
-- an absolute deadline meant for ordinary replies -- does not decide
how long a deliberately waiting tool may wait. A request that stops
making progress is still cut off on its last window; this is the
backstop for one that never finishes at all. It needs a unit, and a
value without one refuses to start.

### `HTTP_API_MCP_OAUTH2`

**Boolean.** Default `true`. Changing it needs a restart.

Whether MCP offers OAuth2 at all. False serves MCP by the
forwarded-HTCondor-token path alone: no authorize, token or
registration endpoint, no protected-resource document for /mcp, no
/mcp/oauth2/* spelling, and an OAuth2 token presented to /mcp is
refused. For a deployment behind a gateway that forwards a per-user
IDTOKEN on every request and holds no pool signing key. A web UI keeps
its own OAuth2 either way.

See [MCP without OAuth2](auth.md#mcp-without-oauth2).

### `HTTP_API_MCP_READ_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members are granted the mcp:read scope, which reads the
caller's own jobs through /mcp. Unset, with `HTTP_API_MCP_READ_USERS`
unset too, the scope follows the access gate instead: whoever may
reach /mcp may read through it.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_MCP_READ_ONLY`

**Boolean.** Default `false`. A change is installed by `condor_reconfig`.

Serve MCP with no tool that changes anything, for every caller
whatever their scopes. Off by default. While it is on, mcp:write is
neither advertised nor granted.

See [A read-only access point](agents.md#a-read-only-access-point).

### `HTTP_API_MCP_READ_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users granted the mcp:read scope, named individually rather than
through a group. Identities are compared as for
`HTTP_API_MCP_ACCESS_USERS`.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_MCP_REDACT_DISABLED_RULES`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Masking rules to turn off, as glob patterns over rule ids separated by
commas or whitespace.

### `HTTP_API_MCP_REDACT_SECRETS`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Mask credential-shaped text in MCP tool results. On by default, and
worth leaving on: a tool result is read by a model and then often by a
log.

See [Masking credentials in tool
results](agents.md#masking-credentials-in-tool-results).

### `HTTP_API_MCP_SKILLS_DIR`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Directory of site-authored Markdown skills published to agents.
Re-read periodically and on reconfigure, so a checkout updated in
place is noticed without either.

See [Site skills](agents.md#site-skills).

### `HTTP_API_MCP_SKILLS_RELOAD_INTERVAL`

**Duration.** Default `5m`. Changing it needs a restart.

How often that directory is re-read, so a checkout updated underneath
the daemon is noticed without a reconfigure. Zero disables the poll
and leaves reloads to condor_reconfig. The check is stat-only until
something actually changes. A value under one second is raised to one
second rather than honoured: it would stat the tree hundreds of times
a minute to learn nothing.

### `HTTP_API_MCP_TOKEN_EXCHANGE_ISSUERS`

**String.** Unset by default. Changing it needs a restart.

External issuers whose tokens this server will exchange, as a JSON
array of objects. Each needs issuer, jwks_uri and audience; jwks_uri
must be https, and identity_domain is optional and defaults to the
issuer's host. Unset disables external exchange entirely.

See [Token exchange (RFC 8693)](auth.md#token-exchange-rfc-8693).

### `HTTP_API_MCP_TRANSPORT`

**String.** Unset serves the built-in transport. Changing it needs a restart.

Which MCP transport serves /mcp: builtin or sdk. The SDK transport is
stricter about the request -- notably it requires an Accept header
naming both application/json and text/event-stream, which a
spec-compliant client sends and a hand-written curl usually does not.
An unrecognised value refuses to start rather than silently choosing,
because which transport is serving decides what a client must send.

### `HTTP_API_MCP_WATCH_MAX_WAIT`

**Duration.** Unset blocks for at most 45 seconds, or less where HTTP_API_MCP_MAX_REQUEST_DURATION is tight enough to derive something smaller. Changing it needs a restart.

Cap on how long the MCP check_watches and watch_jobs tools may block
in-call before returning. This number is advertised to the agent in
the tool schema, so it has to be one the whole path can deliver and
not just this server. 45 seconds is not a server limit -- the server
will hold a request far longer -- it is what an MCP client is observed
to wait for before abandoning the call, which returns nothing at all
to the agent rather than a timeout it could act on. Set it lower where
a gateway or proxy with a tighter timeout sits in front of this
server, and higher only where the clients reaching this deployment are
known to be configured for a longer tool timeout. It needs a unit, as
above.

### `HTTP_API_MCP_WRITE_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members are granted the mcp:write scope -- and
condor:/WRITE, which mints an IDTOKEN carrying the same authorization,
so the two follow one policy rather than offering the same power under
two names. Unset, with `HTTP_API_MCP_WRITE_USERS` unset too, the scope
follows the access gate.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_MCP_WRITE_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users granted the mcp:write scope, named individually rather than
through a group. Identities are compared as for
`HTTP_API_MCP_ACCESS_USERS`.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_METRICS_PUBLIC`

**Boolean.** Default `false`. Changing it needs a restart.

Remove the API-key gate on /metrics. Off by default, so Prometheus
must present an API key carrying the metrics scope.

See [Metrics and usage statistics](metrics.md).

### `HTTP_API_MULTI_AP_STALE`

**String.** Unset includes them, as "include" does. Changing it needs a restart.

Whether a degraded access point's rows are included in or excluded
from list reads: "include" or "exclude". Either way the access point
is named in the response's sources.degraded, so a caller that cares
can tell -- this decides only whether the rows it did return come with
it.

See [Multi-AP mode](multi-ap.md).

### `HTTP_API_OAUTH2_ACCESS_TOKEN_LIFESPAN`

**Duration.** Unset issues access tokens that live one hour. Changing it needs a restart.

How long an access token this server issues as an OAuth2 authorization
server stays valid, as a Go duration. Refused the same way as the
identity provider's when it is not a positive duration.

### `HTTP_API_OAUTH2_AUTH_URL`

**String.** Unset by default. Changing it needs a restart.

The provider's authorization endpoint, used when discovery is not
configured or did not answer.

### `HTTP_API_OAUTH2_CLIENT_ID`

**String.** Unset by default. Changing it needs a restart.

The client id this server registered with that identity provider.

### `HTTP_API_OAUTH2_CLIENT_SECRET_FILE`

**String.** Unset by default. Changing it needs a restart.

File holding the client secret for that registration. Read as root
where the ordinary read is denied, since a secret staged on an access
point is usually root-owned and this daemon has dropped privilege by
then. An unreadable file is a warning and no secret, not a refusal to
start. Holds or names a credential: keep it readable only by the
account the server runs as.

### `HTTP_API_OAUTH2_DB_PATH`

**String.** Unset by default. Changing it needs a restart.

Deprecated and ignored. The application database is
`HTTP_API_DB_PATH`; the legacy oauth.db schema conflicts with the
unified migration, so setting this is reported and has no effect.

### `HTTP_API_OAUTH2_GROUPS_CLAIM`

**String.** Default `groups`. Changing it needs a restart.

Which claim in the token carries the user's groups, for the settings
that gate access on group membership.

### `HTTP_API_OAUTH2_IDP`

**String.** Unset by default. Changing it needs a restart.

An external identity provider to sign users in through, as the base
URL of its OIDC discovery document. Discovery supplies the
authorization, token and userinfo endpoints; the explicit
`HTTP_API_OAUTH2_*`_URL settings are the fallback when it fails, which
is logged as a warning rather than refused.

### `HTTP_API_OAUTH2_ISSUER`

**String.** Unset by default. Changing it needs a restart.

The issuer this server names in its own OAuth2 documents. Unset, it is
derived from the externally-visible URL, assuming https.

### `HTTP_API_OAUTH2_MAX_GRANT_LIFETIME`

**Duration.** Unset lets a grant go 30 days unused. Changing it needs a restart.

How long a grant may go unused before the user has to consent again.
Measured from the grant's last use rather than from consent, so a
client that refreshes inside the window keeps its grant indefinitely,
which is what lets an unattended integration keep working; an
abandoned grant still expires. What bounds a grant in active use is
the revocation oracles, not this.

See [Refresh-grant
re-authorization](auth.md#refresh-grant-re-authorization).

### `HTTP_API_OAUTH2_REDIRECT_URL`

**String.** Unset by default. Changing it needs a restart.

Where the provider sends the user back to, which has to be a redirect
URI registered with it. Unset, it is the issuer followed by this
server's callback path, which is the right answer whenever the issuer
is how users reach it: /mcp/oauth2/callback on a server whose only
surface is MCP, /oauth2/callback everywhere else. Both paths are
served wherever MCP is on, so an authorization started before an
upgrade still lands; but what has to be registered at the provider is
the URI this server sends, so a build that gains the web UI needs
/oauth2/callback added there -- or this set, to keep sending the old
one.

### `HTTP_API_OAUTH2_REFRESH_TOKEN_LIFESPAN`

**Duration.** Unset issues refresh tokens that live 30 days. Changing it needs a restart.

How long one refresh token this server issues stays valid. Every
refresh resets it, which is why `HTTP_API_OAUTH2_MAX_GRANT_LIFETIME`
exists: without a cap, a client that keeps refreshing keeps its grant
forever.

See [Refresh-grant
re-authorization](auth.md#refresh-grant-re-authorization).

### `HTTP_API_OAUTH2_REQUIREMENTS`

**String.** Unset by default. Changing it needs a restart.

Login policy as a ClassAd expression over the token's claims; a login
proceeds only where it evaluates true. Which logins are matched to
local accounts is `HTTP_API_IDENTITY_MAP_REQUIREMENTS`. It is parsed
at startup and a malformed one stops the server, rather than failing
at somebody's first login.

See [Local identity mapping](auth.md#local-identity-mapping).

### `HTTP_API_OAUTH2_REVOCATION_ORACLES`

**String.** Unset consults schedd-userrec, and nothing else. Changing it needs a restart.

Which oracles are consulted to decide whether a grant is still good,
when an authorization code or device code is exchanged for its first
tokens and on every refresh, as a comma-separated list. The names this
setting accepts are schedd-userrec, which honours condor_qusers
-disable by reading the schedd's per-user record;
schedd-userrec-strict, which is the same but treats a missing record
as a denial rather than as no opinion; and schedd-acl, which probes
the schedd's ALLOW_READ and ALLOW_WRITE and strips what they refuse.
Only schedd-userrec runs by default: it costs one indexed lookup, it
fires only on an explicit administrative decision, and it cannot
misfire on a pool that has never used user records. The ACL probe is
opt-in because it costs extra round trips per refresh and tells you
nothing in a pool whose ACLs are wildcards. The literal "none"
disables all of them, and exists because a configuration file cannot
otherwise express "empty" as distinct from "unset"; mixing it with a
real name honours the real one and logs the contradiction. An
unrecognised name is logged and skipped rather than refusing to start,
since an oracle is defence in depth and a typo should not stop the
server serving.

### `HTTP_API_OAUTH2_SCOPES`

**Space-separated list.** Unset by default. Changing it needs a restart.

Scopes requested at sign-in, space separated as RFC 6749 writes them,
e.g. "openid profile email org.cilogon.userinfo". Unset uses the
built-in defaults. Every scope has to be approved for this client at
the provider: CILogon rejects an unapproved scope outright, where it
used to ignore it silently, and that refusal fails every login.
offline_access is added to whatever is set here unless
`HTTP_API_UPSTREAM_REFRESH` is off; that one this server adds itself,
so a refusal of it is absorbed rather than failing logins.

### `HTTP_API_OAUTH2_TOKEN_URL`

**String.** Unset by default. Changing it needs a restart.

The provider's token endpoint, used when discovery is not configured
or did not answer.

### `HTTP_API_OAUTH2_USERINFO_URL`

**String.** Unset by default. Changing it needs a restart.

The provider's userinfo endpoint, used when discovery is not
configured or did not answer.

### `HTTP_API_OAUTH2_USERNAME_CLAIM`

**String.** Unset uses the sub claim. Changing it needs a restart.

Which claim names the account that owns the jobs, e.g. eppn, where the
provider's subject is not it. Unset uses the subject.

See [Local identity mapping](auth.md#local-identity-mapping).

### `HTTP_API_OS_USER_MIN_UID`

**Whole number.** Default `1000`. Changing it needs a restart.

The lowest uid an OS account named for a user may have (a SCIM osUser,
an approval's OS account), when this host knows the account (through
SSSD, systemd-userdb or /etc/passwd): accounts below it are system
accounts, and are refused, as are root, condor, condor_pool, nobody
and the schedd's QUEUE_SUPER_USERS. The default refuses typical macOS
user accounts, whose uids start at 501; lower it there. A value that
is not a positive integer is reported and the default kept.

See [OS accounts](accounts.md#os-accounts).

### `HTTP_API_OTEL_ENDPOINT`

**String.** Unset by default. Changing it needs a restart.

The OTLP/HTTP base URL to send traces to, e.g.
http://otel-collector:4318; spans are posted to v1/traces under it, as
with OTEL_EXPORTER_OTLP_ENDPOINT. Unset or empty turns tracing OFF:
nothing is installed and requests pay nothing for it. Set, every HTTP
request gets a server span named by its route, and a sampled request's
trace context is passed to htcondordb on each dbrpc call so the
database's work appears under it. A value that is not an http:// or
https:// URL with a host refuses to start.

See [Tracing](metrics.md#tracing).

### `HTTP_API_OTEL_SAMPLE_RATIO`

**String.** Default `0.1`. Changing it needs a restart.

The fraction of requests traced when `HTTP_API_OTEL_ENDPOINT` is set,
from 0 to 1. A traceparent header sent by a client does not decide it:
the server is reachable from the internet, so an incoming trace is
recorded as a link on a new trace rather than as its parent, and only
this ratio chooses what is recorded. A value that is not a number in
[0,1] refuses to start.

See [Tracing](metrics.md#tracing).

### `HTTP_API_PICKERS`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Names the file choosers this access point offers. Each is then
configured by the `HTTP_API_PICKER_<instance>_*` settings.

### `HTTP_API_PICKER_<instance>_*`

A file chooser the submit page offers, so a user can pick input files
out of a connected account instead of uploading them.
`HTTP_API_PICKERS` names the choosers that exist; a chooser is
configured by the settings below with its name folded in, e.g.
`HTTP_API_PICKER_LAB_A_API_KEY` for the chooser named lab-a.

#### `HTTP_API_PICKER_<instance>_API_KEY`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The provider's developer key, where its chooser needs one to run in
the browser. Holds or names a credential: keep it readable only by the
account the server runs as.

#### `HTTP_API_PICKER_<instance>_APP_ID`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The provider's application id, where its chooser needs one alongside
the developer key.

#### `HTTP_API_PICKER_<instance>_CONNECTOR`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The connector whose credential the chooser shows files with. Without
one the chooser is not offered.

#### `HTTP_API_PICKER_<instance>_ORIGIN`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The origin the chooser is loaded from, when it is not the provider's
default.

#### `HTTP_API_PICKER_<instance>_PROVIDER`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Which shipped chooser to run. Defaults to the chooser's own name, so
the common case needs one line.

#### `HTTP_API_PICKER_<instance>_SOURCE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

For a pelican chooser, the data source it browses, one of
`HTTP_API_DATA_SOURCES`. Defaults to the chooser's own name.

### `HTTP_API_PING_INTERVAL`

**Duration.** Default `1m`. Changing it needs a restart.

How often the daemon pings the pool to decide what /readyz reports, as
a duration with a unit. A bare 0 switches the ping off and is the one
value exempt from the unit rule, since there is no ambiguity in zero.
Switching it off is what a deployment holding no local HTCondor
credential needs: where every request authenticates with a forwarded
token and the daemon itself has nothing to ping with, the ping can
only fail and drag /readyz down with it. A value with no unit, or one
that does not parse, refuses to start rather than being guessed at --
5 could be seconds or minutes.

### `HTTP_API_PLACEMENTD_NAME`

**String.** Unset uses PLACEMENTD_HOST if that is set, else this access point's own placementd -- its address file, then a collector ad from this host. Changing it needs a restart.

The placementd to use, by the Name in its collector ad or as a sinful
string. Set it only for a placementd that serves this access point
from another host; discovery otherwise accepts only this access
point's own.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_COLLECTOR_HOST`

**String.** Unset shows this pool's COLLECTOR_HOST. Changing it needs a restart.

The COLLECTOR_HOST shown to a user alongside their token, for the same
reason as the schedd host above.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_DEVICE_CLIENTS`

**String.** Unset accepts placement_client, curl, and an empty client_id. Changing it needs a restart.

The client_ids the placement device flow accepts, separated by commas
only. Set it to the empty string to accept none. The default keeps
pdwebapp's, trailing comma included: that empty entry admits a client
that sends no client_id at all, which is what curl does by default, so
dropping it would turn away callers that work today.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_DISABLE`

**Boolean.** Default `false`. Changing it needs a restart.

Stop using the placementd, whether or not one is running: no
placementd is looked for, the admin Placement page is not offered, and
onboarding (onboarding sessions and access requests) runs on the
schedd's records instead. Tokens for accounts the schedd's records map
stay on: the placement token endpoints, the device flow's placement
scope and htcondor:idtoken grants, each checked against the record.
`HTTP_API_IDENTITY_MAP` naming placementd, or
`HTTP_API_ACCOUNT_DIRECTORY` at placementd (its default), refuses to
start with this true. A value that is not a boolean refuses to start.

See [Placement](placement.md#turning-placement-off).

### `HTTP_API_PLACEMENT_DISPLAY_NAME_CLAIMS`

**List, separated by commas or spaces.** Unset greets a user by name. Changing it needs a restart.

The claims, in order, a placement user is greeted by. The first that
answers wins.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_IDENTITY_CLAIMS`

**List, separated by commas or spaces.** Unset takes the identity from sub. Changing it needs a restart.

The userinfo claims, in order, a session's placement identity is taken
from. The first that answers wins.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_PREFILL_DOMAINS`

**List, separated by commas or spaces.** Unset by default. Changing it needs a restart.

Identity domains where the part of an identity before its last "@" is
the same person as that name in UID_DOMAIN. An access request from an
identity in one of these is suggested that account, whether or not it
exists; any other request is suggested a name no account has. Unset
lists no domain.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_REQUEST_RETENTION`

**Duration.** Unset keeps them for 90 days. Changing it needs a restart.

How long an approved, denied or withdrawn access request is kept
before it is swept. A value without a unit refuses to start, since a
bare number is ambiguous by a factor of sixty and this one decides how
long a record of somebody's request survives.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_SCHEDD_HOST`

**String.** Unset shows this server's own schedd name. Changing it needs a restart.

The SCHEDD_HOST shown to a user alongside their token, for
~/.condor/user_config. It is what the user will put in a config file,
so it is separate from how this server reaches the schedd.

See [Placement](placement.md).

### `HTTP_API_PLACEMENT_TOKEN_LIFETIME`

**Duration.** Default `24h`. Changing it needs a restart.

How long a placement token this server mints itself lives: one for an
account the schedd's owner records map (`HTTP_API_IDENTITY_MAP` =
userrec). The default is placementd's own token lifetime. A token
never outlives the account's access. Tokens the placementd issues keep
the placementd's lifetime.

See [Placement tokens for records
accounts](accounts.md#placement-tokens).

### `HTTP_API_POOL_QUERY_EXTRA_ATTRS`

**List, separated by commas or spaces.** Unset by default. Changing it needs a restart.

Machine attributes to add to the allowlist used under "restricted". It
is an allowlist rather than a list to strip, because a site advertises
whatever it likes through STARTD_ATTRS and no denylist could be
complete; an attribute nobody listed is withheld, which is the safe
direction to be wrong in. Has no effect under the other two modes.

See [Pool queries and other users'
identities](agents.md#pool-queries-and-other-users-identities).

### `HTTP_API_POOL_QUERY_IDENTITY`

**String.** Unset is "open": every authorized caller reads what condor_status would show them, so upgrading changes nothing until this is set. Changing it needs a restart.

How much of the pool a caller may read: "open", "restricted" or
"admin". Restricted confines callers WITHOUT the cross-user read
privilege to attributes that describe machines rather than the people
on them; admin requires that privilege for any pool query at all. A
value this server does not understand restricts pool queries to
administrators until it is corrected, rather than falling back to
open: this setting exists to withhold data, so a typo that left the
pool readable is the one failure that matters. Refusing is noticed and
fixed in minutes; quietly publishing identities is not noticed at all.

See [Pool queries and other users'
identities](agents.md#pool-queries-and-other-users-identities).

### `HTTP_API_PPROF_LISTEN_ADDR`

**String.** Unset by default. A change is installed by `condor_reconfig`.

An address to serve Go's pprof profiling endpoints on, for diagnosing
a CPU or memory problem in this daemon. Unset, the default, binds
nothing. A reconfigure starts and stops the profiler, so it can be
turned on without restarting the process whose memory is in question.
There is no authentication in front of these endpoints: whoever
reaches this address can read profiles and make the daemon spend CPU
producing them. Bind it to loopback -- 127.0.0.1:6060 -- and reach it
through an SSH tunnel. A non-loopback address is bound as asked and
logged as a warning. An address that cannot be bound stops the daemon
at startup, and is logged as an error on a reconfigure.

See [Collecting a profile](profiling.md).

### `HTTP_API_PROJECT_LEADS_FILE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A file naming each project's leads. Re-read when it changes and on a
reconfigure, since editing it is the usual reason to send one.

See [Project leads](auth.md#project-leads).

### `HTTP_API_PROJECT_LEADS_GROUP`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A group-name pattern containing {project}, such as "{project}-leads":
members of the group it names for a project lead that project. A
pattern rather than a list, which is why it is one setting and not a
groups-and-users pair.

See [Project leads](auth.md#project-leads).

### `HTTP_API_PROJECT_MEMBER_MAX_DURATION`

**Duration.** Unset uses HTTP_API_PROVISIONAL_MAX_DURATION. Changing it needs a restart.

How far ahead a project lead may set a member's expiry, on the project
pages and when approving a join request. Administrators may set any
expiry, or none. A value without a unit refuses to start.

See [Projects](accounts.md#projects).

### `HTTP_API_PROVISIONAL_DEFAULT_DURATION`

**Duration.** Default `720h`. Changing it needs a restart.

How long provisional access lasts from approval when no expiry is
given. Longer than `HTTP_API_PROVISIONAL_MAX_DURATION` refuses to
start.

See [Provisional access](accounts.md#provisional-access).

### `HTTP_API_PROVISIONAL_GROUP`

**String.** Default `access:provisional`. Changing it needs a restart.

The database access group an access approval grants, with a required
expiry. It must be in the access: namespace. It admits somebody to the
web interface only when `HTTP_API_WEBUI_ACCESS_GROUPS` (or
`HTTP_API_MCP_ACCESS_GROUPS`) lists it, and only with db in
`HTTP_API_GROUP_SOURCE`. A name outside access: refuses to start.

See [Provisional access](accounts.md#provisional-access).

### `HTTP_API_PROVISIONAL_MAX_DURATION`

**Duration.** Default `2160h`. Changing it needs a restart.

How far ahead provisional access may be set, at any time: a grant or
extension past it is refused.

See [Provisional access](accounts.md#provisional-access).

### `HTTP_API_READ_TIMEOUT`

**Duration.** Default `30s`. Changing it needs a restart.

How long a request may take to arrive in full, as a Go duration. A
value that cannot be parsed is logged and the default applies.

### `HTTP_API_REQUIRED_CREDENTIALS`

**String.** Unset by default. Changing it needs a restart.

OAuth service credentials that must exist before a job may be
submitted, separated by commas or whitespace. Some access points hold
every job submitted without them, whatever the job actually uses. Each
submit path checks the caller's credentials first and stores a
placeholder for any that is missing, so somebody using the web UI does
not get a held job for a reason unrelated to what they asked for; a
real credential obtained later through the OAuth flow replaces the
placeholder. Presence is cached per user for five minutes. Best
effort: if the credd is unavailable or refuses, the submit still
proceeds and the reason is logged. Unset requires nothing.

### `HTTP_API_RESERVATIONS`

**Boolean.** Default `false`. Changing it needs a restart.

Run the reservations subsystem: the admin API, the admin page and the
controller. Off by default. With it off the endpoints answer 503
naming this setting and the admin page is not offered at all. A value
that is not a boolean refuses to start rather than being read as off
-- the two ways to misread it are "offered" and "not offered", and a
daemon that guesses should not come up.

### `HTTP_API_RESERVATION_CLAIMS`

**Boolean.** Default `false`. Changing it needs a restart.

Hold always-on reservations as persistent claims (OCUs) on this access
point's schedd, instead of by pushing machine attributes. Off by
default and separate from `HTTP_API_RESERVATIONS`, because it changes
where a running reservation's capacity comes from and needs the schedd
to accept the request: this access point has to be a queue super user
there, or be named in OCU_SUPER_USERS. Scheduled reservations are
unaffected. Refuses to start on a non-boolean, as above.

### `HTTP_API_RESERVATION_EP_CONSTRAINT`

**String.** Unset by default. Changing it needs a restart.

ClassAd expression over the slot ad limiting which execute points
reservations may draw seats from. Empty means every startd the
collector reports, which is rarely what a site wants: a class should
take the teaching nodes rather than whatever the collector happens to
hold.

### `HTTP_API_RESERVATION_STAMP_BUDGET`

**Whole number.** Unset writes at most 2000 cluster ads a pass. Changing it needs a restart.

How many cluster ads one stamping pass writes. The write is per
cluster rather than per job, so the default covers an idle queue far
larger than most access points have; this exists for a queue that is
pathological rather than merely large. A value that is not a
non-negative whole number refuses to start.

### `HTTP_API_REST_STATS`

**Boolean.** Default `true`. Changing it needs a restart.

Count REST API requests. On by default; false turns off the REST
counting while leaving the MCP counting alone.

See [REST API requests](metrics.md#rest-api-requests).

### `HTTP_API_RUNTIME_ESTIMATE_BACKFILL`

**Duration.** Unset reads a week of history. Changing it needs a restart.

How much job history runtime estimates read at startup, and how long a
group of similar jobs is remembered without a new completion. At most
500,000 of the newest records are read however far back this reaches;
the log says when that cap is hit. A malformed value refuses to start,
as above.

See [Runtime estimates](estimates.md#runtime-estimates).

### `HTTP_API_RUNTIME_ESTIMATE_INTERVAL`

**Duration.** Unset refreshes every 5 minutes. Changing it needs a restart.

How often runtime estimates read newly completed jobs from the
htcondordb mirror. A literal 0 turns runtime estimates off entirely,
and is the one value exempt from the unit rule since there is no
ambiguity in zero; anything else malformed refuses to start, as
`HTTP_API_PING_INTERVAL` does. WITHOUT A MIRROR THEY ARE OFF whatever
this says, so setting it on a deployment that has none changes
nothing.

See [Runtime estimates](estimates.md#runtime-estimates).

### `HTTP_API_SANDBOX_CACHE_DIR`

**String.** Unset by default. Changing it needs a restart.

Where the +jobs file service keeps sandbox output it has already
fetched. Unset means no cache and every read fetches the sandbox
again. It has to be real local storage with room for the budget below:
on tmpfs the cache is memory the kernel cannot reclaim. Its contents
are discarded at every start and may be deleted by hand while the
server runs.

### `HTTP_API_SANDBOX_CACHE_MB`

**Whole number.** Unset budgets the cache at 4096 MiB. Changing it needs a restart.

That cache's budget in MiB. A negative number disables the cache. A
value that is not a whole number refuses to start.

### `HTTP_API_SANDBOX_MAX_GB`

**Whole number.** Unset serves a sandbox up to 8 GiB. Changing it needs a restart.

The largest job sandbox the +jobs file service will serve, in GiB. A
negative number means no limit. Refused the same way as above when it
is not a whole number.

### `HTTP_API_SCHEDD_ADMIN_IDENTITY`

**String.** Unset uses condor@$(UID_DOMAIN). Changing it needs a restart.

The identity this server presents to its schedd when it reads or
writes user and project records and when it reads the access point's
configuration (QUEUE_SUPER_USERS, AP_GENERIC_OS_USERS), in a token it
mints with `HTTP_API_SIGNING_KEY` limited to READ and ADMINISTRATOR.
The schedd must grant it both: ADMINISTRATOR for ENABLE_USERREC,
EDIT_USERREC and DISABLE_USERREC. A name with no domain gets
UID_DOMAIN. Without a signing key and TRUST_DOMAIN, these calls use
the daemon's own credential instead.

See [Accounts on the schedd's
records](accounts.md#what-the-schedd-must-allow).

### `HTTP_API_SCHEDD_CONSTRAINT`

**String.** Unset serves one schedd, which is single-AP mode. Changing it needs a restart.

A ScheddAd constraint selecting the access points this server serves.
Setting it IS what turns multi-AP mode on, so naming a single schedd
as well is a contradiction and is refused rather than resolved in
either direction.

See [Multi-AP mode](multi-ap.md).

### `HTTP_API_SCIM_API_KEY_MAX_LIFETIME`

**Duration.** Default `2160h`. Changing it needs a restart.

The longest an API key carrying scim:read or scim:write may live. A
key with one of those scopes must have an expiry, at most this far
after it is minted.

### `HTTP_API_SCIM_ENABLE`

**Boolean.** Default `false`. Changing it needs a restart.

Serve SCIM 2.0 at /scim/v2/: Users are the schedd's owner records,
Groups the placementd's projects. Callers need an administrator's API
key or OAuth2 token holding scim:read or scim:write.

See [SCIM](scim.md).

### `HTTP_API_SCIM_GROUPS`

**String.** Default `auto`. Changing it needs a restart.

Serve SCIM Groups: auto serves them when a placementd at API version 2
is available; false never does.

### `HTTP_API_SCIM_MAX_RESULTS`

**Whole number.** Default `200`. Changing it needs a restart.

The largest page a SCIM list returns, advertised as maxResults. A list
that matches more without paging answers 400 tooMany.

### `HTTP_API_SCIM_MIRROR`

**String.** Default `auto`. Changing it needs a restart.

Read SCIM Users and project records from the htcondordb mirror when it
is fresh: auto uses the mirror `HTTP_API_DBMIRROR_*` finds; false
always reads the schedd, and the constraint extension then answers
503.

### `HTTP_API_SCIM_MIRROR_MAX_STALENESS`

**Duration.** Default `30s`. Changing it needs a restart.

How far behind the htcondordb mirror may be and still serve a SCIM
read: its job queue lag, plus how long its heartbeat has stood still,
plus one heartbeat interval.

### `HTTP_API_SCIM_PROTECTED_USERS`

**List, separated by commas or spaces.** Unset by default. Changing it needs a restart.

Accounts SCIM refuses to create, enable, disable or delete, as shell
patterns over the account name or the name with its domain, beyond
root, condor, QUEUE_SUPER_USERS and this server's service subjects.

### `HTTP_API_SCIM_UID_DOMAIN`

**String.** Unset uses UID_DOMAIN. Changing it needs a restart.

The domain stripped from a record's User to make a SCIM userName.
Records in other domains are not served.

### `HTTP_API_SERVICE_KEY_MAX_LIFETIME`

**Duration.** Unset allows a year. Changing it needs a restart.

The furthest out a service key carrying an entitlement may set its
expires_at. A request for longer is refused rather than quietly
shortened, so whoever asked finds out.

See [Service keys and
entitlements](auth.md#service-keys-and-entitlements).

### `HTTP_API_SESSION_IDLE_TIMEOUT`

**Duration.** Unset signs a browser out after 7 days without a request. Changing it needs a restart.

How long a web interface sign-in lasts without a request. Requests
extend it, at most once an hour, after re-checking the user's access;
a user no longer admitted is signed out.
`HTTP_API_SESSION_MAX_LIFETIME` bounds it however it is used.

See [Browser sessions](auth.md#browser-sessions).

### `HTTP_API_SESSION_MAX_LIFETIME`

**Duration.** Unset ends every web interface sign-in 30 days after it began. Changing it needs a restart.

How long a web interface sign-in may last from sign-in, however it is
used. After it the user signs in again through the identity provider.

See [Browser sessions](auth.md#browser-sessions).

### `HTTP_API_SHARED_PORT`

**String.** Unset by default. Changing it needs a restart.

Open an inbound HTCondor port, as a port or host:port, so this server
can be reached by execute nodes behind a Condor Connection Broker. Off
by default. With it set, relaying through the broker becomes the
fallback rather than the first choice.

See [Reaching jobs behind CCB](networking.md).

### `HTTP_API_SHARED_PORT_ADDRESS`

**String.** Unset by default. Changing it needs a restart.

The host or host:port execute nodes should dial to reach that port,
for when it differs from what this process binds -- behind NAT, a
container port map, or a Kubernetes Service. Unset uses
TCP_FORWARDING_HOST, else FULL_HOSTNAME, paired with the listen port.

See [Reaching jobs behind CCB](networking.md).

### `HTTP_API_SIGNING_KEY`

**String.** Unset uses SEC_TOKEN_POOL_SIGNING_KEY_FILE. Changing it needs a restart.

The pool signing key this server mints per-request tokens with. It is
the pool's own key, so the default is the one HTCondor already names;
set this only where the server reads a different copy of it.

See [Sealed secrets](index.md#sealed-secrets).

### `HTTP_API_SITE_AGENT`

**Boolean.** Default `false`. Changing it needs a restart.

Let users enroll site agents: a program run on a cluster's login node
that connects back to this server and does work there for its user.
Off by default. With it off the agent and cluster endpoints answer 503
naming this setting. A value that is not a boolean refuses to start.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_CACHE_LIMIT`

**Size.** Unset leaves each agent its own limit, 2 GiB unless its user set less. Changing it needs a restart.

The most disk each agent's input cache may use on its cluster, written
as a byte count or a size -- 500M, 2G -- in powers of 1024. It can
only lower an agent's own limit, never raise it.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_DIR`

**String.** Unset, the RPM's server reads /usr/share/htcondor-api/site-agent, where the RPM installs the builds; any other build of the server serves only builds compiled into it and, for its own platform, its own binary. Changing it needs a restart.

A directory of agent builds, htcondor-site-agent-<os>-<arch>, as the
release ships them. A build found here is served before one compiled
into this server.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_GROUPS`

**String.** Unset lets nobody enroll an agent, whatever HTTP_API_SITE_AGENT says. Changing it needs a restart.

Group(s) whose members may enroll site agents. Comma-separated, or a
JSON array to spell a group name containing a comma; "*" is every
signed-in user. Unset means nobody, as for a connector's or a site
app's GROUPS.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_HOLD_AFTER`

**Duration.** Default `24h`. Changing it needs a restart.

How long a cluster's agent may be silent before its remote jobs are
held. The hold reason says when the agent was last seen and how to
start it again; a job submitted to such a cluster waits this long for
the agent, then is held too. An agent that comes back lifts these
holds, and releasing a job puts it back as it was.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_LEASE`

**Duration.** Default `90s`. Changing it needs a restart.

How long an agent's session holds its cluster without renewing. One
agent serves a cluster at a time; another that connects while the
lease holds is turned away, and takes over once it lapses.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS`

**Whole number.** Default `10000`. Changing it needs a restart.

How many remote jobs one user may have that have not ended and been
cleaned up, across all of their clusters. Creating one past this is
refused with 429.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_CLUSTERS`

**Whole number.** Default `5000`. Changing it needs a restart.

How many clusters this server holds in all.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_CLUSTERS_PER_USER`

**Whole number.** Default `50`. Changing it needs a restart.

How many clusters one user may have. Approving an enrollment past this
is refused.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_INPUT_BYTES`

**Size.** Default `1G`. Changing it needs a restart.

The largest input file this server relays to a site agent. Creating a
remote job that lists a bigger one is refused with 413. Written as a
byte count or a size -- 500M, 2G -- in powers of 1024. The server
streams files and stores none of them, so this bounds how long one
transfer holds a connection, not disk.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_PENDING_ENROLLMENTS`

**Whole number.** Default `500`. Changing it needs a restart.

How many enrollments may wait for approval at once, across all users.
A new one past this is refused with 429; anyone can start an
enrollment, so this bounds what an anonymous caller can make the
server hold.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_PENDING_TASKS`

**Whole number.** Default `1000`. Changing it needs a restart.

How many tasks may wait for one cluster's agent. Queuing past this is
refused with 429.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_TRANSFERS`

**Whole number.** Default `512`. Changing it needs a restart.

How many remote-job file transfers this server relays at once, across
all users.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MAX_TRANSFERS_PER_USER`

**Whole number.** Default `16`. Changing it needs a restart.

How many file transfers one user's remote jobs may have under way at
once, inputs and outputs together. A transfer past this is refused
with 429 and asked for again.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_AGENT_MIN_VERSION`

**String.** Unset accepts any agent version. Changing it needs a restart.

The oldest agent version this server accepts. An older agent is told
to update itself before it is given work.

See [Site agents](site-agent.md).

### `HTTP_API_SITE_APPS_DIR`

**String.** Unset leaves site apps out of the server entirely; no /site/ routes are registered. Changing it needs a restart.

A directory of <id>.zip bundles, each with an <id>.yaml policy file
beside it naming the groups that may see it.

See [Site apps](site-apps.md).

### `HTTP_API_SITE_APPS_GITHUB`

**Boolean.** Default `true`. Changing it needs a restart.

Whether a bundle may be fetched from a GitHub release instead of
attached. On by default: it publishes nothing the upload grant above
does not already allow, and it is only consulted where that grant is
on -- with `HTTP_API_SITE_APPS_UPLOAD` false there is no publishing of
either kind and this says nothing. The reason to turn it off while
uploads stay on is an access point with no egress, where the
alternative is a button that only ever times out.

See [Site apps](site-apps.md).

### `HTTP_API_SITE_APPS_RELOAD_INTERVAL`

**Duration.** Unset rescans every minute. Changing it needs a restart.

How often that directory is rescanned. Deploying a bundle is an scp by
somebody who is about to reload the page, and nothing outside this
process can signal the daemon, so the daemon looks. A value that is
not a positive duration is reported and the default kept.

See [Site apps](site-apps.md).

### `HTTP_API_SITE_APPS_UPLOAD`

**Boolean.** Default `false`. Changing it needs a restart.

Whether an administrator may publish a bundle through the web
interface. Off unless the site says otherwise: an uploaded app is
served same-origin and can do anything its visitor can, so this is a
grant separate from administering the server. Has no effect without
`HTTP_API_SITE_APPS_DIR`.

See [Site apps](site-apps.md).

### `HTTP_API_SITE_APP_<instance>_*`

A lab's own web interface, published to the people it belongs to. Each
bundle in `HTTP_API_SITE_APPS_DIR` is configured by the settings below
with its id folded in, e.g. `HTTP_API_SITE_APP_CRYOEM_GROUPS` for the
bundle cryoem. GROUPS is what declares an app: a bundle nobody has
given groups to is not published. A bundle may also declare settings
of its own in its app.yaml; each is read as
`HTTP_API_SITE_APP_<ID>_<NAME>`, re-read on every reconfigure, and
handed to the app's pages.

The instances are discovered rather than listed in a parameter, so there is no setting that names them.

#### `HTTP_API_SITE_APP_<instance>_DESCRIPTION`

**String.** Unset by default. A change is installed by `condor_reconfig`.

One line about the app, shown beside its name.

#### `HTTP_API_SITE_APP_<instance>_ENABLED`

**Boolean.** Default `true`. A change is installed by `condor_reconfig`.

Whether the app is served. Default true when the setting is present at
all, so an app is turned off by setting this to false rather than by
removing its groups.

#### `HTTP_API_SITE_APP_<instance>_GROUPS`

**Comma-separated list.** Unset by default. A change is installed by `condor_reconfig`.

Group(s) whose members this app is published to. An app with none is
not published at all -- an empty value is far more often a mistake
than a deliberate "nobody".

#### `HTTP_API_SITE_APP_<instance>_HOME`

**Boolean.** Default `false`. A change is installed by `condor_reconfig`.

Whether this app is what its people land on instead of the dashboard.

#### `HTTP_API_SITE_APP_<instance>_ICON`

**String.** Unset by default. A change is installed by `condor_reconfig`.

The icon shown beside the app's name.

#### `HTTP_API_SITE_APP_<instance>_NAME`

**String.** Unset by default. A change is installed by `condor_reconfig`.

What the app is called in the navigation, instead of its bundle id.

### `HTTP_API_SPOOL_BUFFER_DIR`

**String.** Unset by default. Changing it needs a restart.

Where an archive dropped in the SSH gateway's /submit/, or posted to
the REST upload endpoints, is buffered while it is unpacked. Unset
holds it in memory instead, under a much smaller ceiling.

### `HTTP_API_SPOOL_MAX_UPLOAD_BYTES`

**Size.** Unset caps one upload at 1000 MiB. Changing it needs a restart.

The most bytes one upload command may transfer: a PUT or POST to a
job's input, a redeemed upload URL, or an upload_job_input tool call.
A cluster-wide upload counts the archive once per proc it serves, so a
10 MiB archive spooled to 50 procs is 500 MiB against this and not 10.
Written as a byte count or a size -- 1000M, 2G, 1000MiB all work, and
units are powers of 1024. A cluster-wide call that cannot fit spools
what it can and reports the remainder, so the limit costs an extra
call rather than failing; a single-proc upload over it is refused. A
value that is zero, negative or unreadable is reported and the default
applies: the cap can be raised but not turned off, because reading a
typo as "no ceiling" would turn one bad line into an unbounded
fan-out, which is the thing the limit is for.

### `HTTP_API_SSH_CA_KEY_FILE`

**String.** Unset by default. Changing it needs a restart.

The CA key user certificates are signed with. Unset, one is generated
and sealed as above. Without a CA key certificates are simply
unavailable and the device flow still works. Holds or names a
credential: keep it readable only by the account the server runs as.

### `HTTP_API_SSH_GATEWAY_ADDRESS`

**String.** Unset by default. Changing it needs a restart.

Where the SSH gateway listens, e.g. :2222. Unset disables the gateway
entirely.

See [The SSH gateway](ssh-gateway.md).

### `HTTP_API_SSH_GATEWAY_HOST`

**String.** Unset by default. Changing it needs a restart.

The name or names users actually ssh to, e.g. ap.example.edu,
separated by commas. It is what the web interface prints as the ssh
command, and also what the host certificate and the published
known_hosts line are narrowed to, so list every name and alias in use.
It cannot be derived: the listen address is usually not what anybody
types, since a container listening on :2222 sits behind a service
publishing 22 somewhere else. Unset prints no command and falls host
verification back to a wildcard pattern.

### `HTTP_API_SSH_GATEWAY_ISSUER`

**String.** Unset by default. Changing it needs a restart.

The OAuth2 issuer the gateway's device flow runs against. Unset uses
this server's own issuer; set it where this process cannot reach its
own public URL. A login that fails with "could not start the login
flow" is usually this, left pointing at the default
http://localhost:8080.

### `HTTP_API_SSH_GATEWAY_LOCKOUT_DISABLE`

**Boolean.** Default `false`. Changing it needs a restart.

Turn the lockout off. Written true, t, 1, yes or on -- the last two
are accepted here although HTCondor configuration does not take them
generally, because this setting always has. It is on by default,
because the gateway listens on a public SSH port where unauthenticated
traffic from people who are not users is the background noise rather
than an exception, and a default of counting nothing would mean nobody
gets the protection unless they went looking for it.

### `HTTP_API_SSH_GATEWAY_LOCKOUT_MAX_TIME`

**Duration.** Unset stops the doubling at 24 hours. Changing it needs a restart.

Where the doubling stops. Needs a unit, as above.

### `HTTP_API_SSH_GATEWAY_LOCKOUT_NET_THRESHOLD`

**Whole number.** Unset allows four times the host threshold. Changing it needs a restart.

The same budget for the network around a host, shared by every address
in it, so a spray across a handful of addresses is caught where each
one alone would not be.

### `HTTP_API_SSH_GATEWAY_LOCKOUT_THRESHOLD`

**Whole number.** Unset allows 10 failed logins from one host. Changing it needs a restart.

How many failed logins one host may accumulate inside the window
before new connections from it are refused.

See [Locking out what keeps
knocking](ssh-gateway.md#locking-out-what-keeps-knocking).

### `HTTP_API_SSH_GATEWAY_LOCKOUT_TIME`

**Duration.** Unset locks out for 15 minutes the first time. Changing it needs a restart.

How long the first lockout of a source lasts. Each subsequent one
doubles. Needs a unit, as above.

### `HTTP_API_SSH_GATEWAY_LOCKOUT_TRUSTED`

**String.** Unset by default. Changing it needs a restart.

Addresses and CIDR blocks that are never counted and never locked out,
separated by commas or spaces or both. Put the office and the
monitoring host here so that testing the gateway cannot lock you out
of it, and put a load balancer here if one fronts the port --
otherwise every client behind it shares one source address and one
budget. A value that does not parse refuses to start rather than being
ignored: the setting exists so an operator cannot be shut out of their
own gateway, and passing over a typo in it would leave them believing
they are safe.

See [Behind a load balancer](ssh-gateway.md#behind-a-load-balancer).

### `HTTP_API_SSH_GATEWAY_LOCKOUT_WINDOW`

**Duration.** Unset remembers a failure for 10 minutes. Changing it needs a restart.

How long a failed login is remembered against its source. Needs a
unit, and a value without one refuses to start rather than being
guessed at.

### `HTTP_API_SSH_GATEWAY_SESSION_CPUS`

**Whole number.** Unset requests 1 CPU. Changing it needs a restart.

CPUs requested by a session the gateway creates on demand, for a
caller who connected by name rather than to a job they already have.

### `HTTP_API_SSH_GATEWAY_SESSION_DISK_MB`

**Whole number.** Unset requests 8192 MiB. Changing it needs a restart.

Disk in MiB for the same session. The default is 8 GiB rather than
something batch-sized because a VS Code Remote server installs itself
into the sandbox and dies unpacking it in less -- as a kernel
out-of-space error deep in a client log, not as anything HTCondor
reports.

### `HTTP_API_SSH_GATEWAY_SESSION_MEMORY_MB`

**Whole number.** Unset requests 1024 MiB. Changing it needs a restart.

Memory in MiB for the same session.

### `HTTP_API_SSH_HOST_KEY_FILE`

**String.** Unset by default. Changing it needs a restart.

The host key clients pin. Unset, one is generated and kept sealed in
the application database, which is what most deployments want. Holds
or names a credential: keep it readable only by the account the server
runs as.

### `HTTP_API_SSH_TO_JOB`

**Boolean.** Default `true`. Changing it needs a restart.

Whether anything may reach into a running job. False withdraws the SSH
gateway, the job page's terminal, the job proxy, the VS Code and
Terminal applications, and the MCP tools that run commands in a job.
JupyterLab, job output and the live tail are unaffected, since none of
them enters the job.

See [Sites that forbid
condor_ssh_to_job](interactive.md#sites-that-forbid-condor_ssh_to_job).

### `HTTP_API_SUBMIT_FILE_DEFAULTS`

**String.** Unset by default. Changing it needs a restart.

Submit-file lines added to every submission, but only where the submit
file is silent, so a user who sets the same command keeps their own
value. Written as HTCondor configuration, so several lines need that
syntax for a multi-line value. Operator-only configuration, spliced in
as written.

### `HTTP_API_SUBMIT_FILE_OVERRIDES`

**String.** Unset by default. Changing it needs a restart.

Submit-file lines added to every submission that win over whatever the
submit file says. For requirements that are not the user's to opt out
of -- an access point that will not have a log written outside the
home directory, say. Otherwise as above: HTCondor configuration
syntax, operator-only, spliced in as written.

### `HTTP_API_SUPERUSER_FALLBACK_IDENTITY`

**String.** Unset uses condor@$(UID_DOMAIN). Changing it needs a restart.

The identity superuser mode acts under when the operator is not
themselves a usable queue superuser. The default suits a schedd
running as the condor user, where real_owner_is_condor matches the
daemon's own OS user. It does NOT suit a personal condor, where that
branch is disabled and the equivalent identity is the user the pool
runs as -- so a deployment running the schedd as anything else needs
this.

See [Superuser mode](auth.md#superuser-mode).

### `HTTP_API_SUPERUSER_GROUP`

**String.** Unset leaves superuser mode off unless project leads are configured, which enable it for their own projects. A change is installed by `condor_reconfig`.

Group(s) whose members may use superuser mode, acting on another
user's jobs AS that user. Distinct from the anyuser entitlements,
which act as the caller: superuser mode mints a credential for the
other identity, so it also needs a pool signing key and stays off
without one however this is set. It is ignored in multi-AP mode.

See [Superuser mode](auth.md#superuser-mode).

### `HTTP_API_TEMPLATE_GLOBAL_PATH`

**String.** Unset by default. Changing it needs a restart.

A YAML file of operator-curated batch-submission templates. Unset
offers only the built-in templates, which always ship whatever this
says.

### `HTTP_API_TLS_CA_CERT`

**String.** Unset by default. Changing it needs a restart.

CA bundle used to verify client certificates. Unset asks for no client
certificate.

### `HTTP_API_TLS_CERT`

**String.** Unset by default. Changing it needs a restart.

PEM certificate for serving HTTPS directly, rather than behind a
terminating proxy. Needs `HTTP_API_TLS_KEY`; neither alone enables
TLS. The restart above is for this SETTING, the path: the file at that
path is re-read about every five minutes and swapped, so a certificate
renewed in place takes effect on its own. Put the chain here beside
the leaf.

### `HTTP_API_TLS_KEY`

**String.** Unset by default. Changing it needs a restart.

Private key for `HTTP_API_TLS_CERT`, re-read with it. Keep it readable
only by the account that OWNS it: it is read through the privileged
path, like the KEK, so a root-owned key works with the daemon dropped
to condor and does not need widening.

### `HTTP_API_TOKEN_REQUIRE_PROJECT`

**Boolean.** Default `false`. Changing it needs a restart.

Put a project in every token: placement tokens, htcondor:idtoken
grants' tokens (htcondor-api token fetch --idtoken), the short-lived
tokens presented to the schedd for each web request, and the
credential for the access point (`HTTP_API_JOB_AP_TOKEN`), for records
and local accounts alike. A token names the project that was asked
for: a placement token's, a grant's project limit, or the one a web
session selected. With none asked for, true names the account's
_htc_DefaultProject, else its only project, and refuses the token when
it has neither; false leaves the token without a project claim. A
named project is always checked against the account's membership. A
value that is not a boolean refuses to start.

See [The project claim](accounts.md#the-project-claim).

### `HTTP_API_TOKEN_RETENTION`

**String.** Unset keeps dead token rows for 90 days. Changing it needs a restart.

How long rows for dead OAuth2 tokens are kept before being swept, as a
duration with a unit, or off (equivalently 0) to keep them forever. A
bare number is refused rather than read as nanoseconds, which is what
parsing "90" would otherwise mean and is never what anybody intends;
so is anything else that does not parse, and the server refuses to
start rather than sweeping on a figure nobody chose. Only rows that
are already dead -- revoked or expired -- are ever removed, because a
live grant is somebody's session whatever its age.

### `HTTP_API_TOOL_STATS_FLUSH_INTERVAL`

**Duration.** Unset writes them every 5 minutes. Changing it needs a restart.

How often the usage counters are written to the application database.
They are also written at shutdown whatever this says, so this decides
how much a crash loses rather than whether the numbers are kept.

See [Usage statistics](metrics.md#usage-statistics).

### `HTTP_API_TOOL_STATS_MAX_LABEL_VALUES`

**Whole number.** Unset allows 1000 values per label. Changing it needs a restart.

The most distinct values any single /metrics label may take. Past it
the quietest values render as "other". The durable table is unaffected
and keeps every one, so this narrows the scrape and not the record.

See [Usage statistics](metrics.md#usage-statistics).

### `HTTP_API_TOOL_STATS_MAX_SERIES`

**Whole number.** Unset holds 10000 per kind. Changing it needs a restart.

The most distinct call combinations held per kind, in memory and in
the database alike. Past it a new combination folds into "other". This
is the cap that bounds memory and disk, rather than just what a scrape
renders.

See [Usage statistics](metrics.md#usage-statistics).

### `HTTP_API_TOOL_STATS_OMIT_USER`

**Boolean.** Default `false`. Changing it needs a restart.

Render every /metrics user label as a single placeholder, for a site
that does not want account names on a scrapeable endpoint. The
database still records the real name, so this is about who can read
them rather than whether they are kept.

See [Usernames on /metrics](metrics.md#usernames-on-metrics).

### `HTTP_API_TRUSTED_PROXIES`

**String.** Unset by default. Changing it needs a restart.

CIDRs, or bare addresses, whose forwarding headers this server
believes when recording a client's address -- a bare address needs no
/32, which is the common case for one ingress. Unset trusts none of
them and records the peer address. With it set, the X-Forwarded-For
chain is walked from the right, and X-Real-IP is honored only as a
fallback and only from a trusted peer. Separated by commas OR
whitespace, unlike `HTTP_API_USER_HEADER_TRUSTED_PROXIES` below, which
is comma-only.

### `HTTP_API_UPSTREAM_REFRESH`

**String.** Unset behaves as auto. Changing it needs a restart.

Whether to ask the identity provider for offline_access and keep the
refresh token it returns, which is what lets group membership be
re-checked between logins where groups come from the token. auto asks
and keeps one when offered; on is auto plus a warning per login when
the provider returns none; off neither asks nor stores.

### `HTTP_API_USER_HEADER`

**String.** Unset by default. Changing it needs a restart.

Trust this HTTP header to carry the authenticated username. For demo
mode and for a deployment sitting behind a proxy that authenticates,
and nothing else: anything that can reach this server directly can
then claim to be any user. Setting it requires
`HTTP_API_USER_HEADER_TRUSTED_PROXIES`, or the explicit unsafe
override, or the server refuses to start. A value here overrides the
-user-header command-line flag.

### `HTTP_API_USER_HEADER_TRUSTED_PROXIES`

**String.** Unset by default. Changing it needs a restart.

CIDRs the username header above is accepted from, separated by COMMAS
ONLY -- whitespace does not separate here, though it does in
`HTTP_API_TRUSTED_PROXIES`. An entry that is not a valid CIDR refuses
to start, naming the value, so a list written space-separated fails
loudly rather than trusting nobody in silence.

### `HTTP_API_USER_HEADER_TRUST_ANY`

**Boolean.** Default `false`. Changing it needs a restart.

Accept the user header from any source address. Written true, t, 1,
yes or on -- the last two are accepted here although HTCondor
configuration does not take them generally, because this setting
always has. For demonstration and testing only: with it on, anything
that can reach this server can claim to be any user, so it undoes
authentication rather than relaxing it. Off by default, and the server
logs a warning for as long as it is on. Leave it off anywhere a real
person has an account.

### `HTTP_API_UTILIZATION_MAX_JOBS`

**Whole number.** Unset reads at most a million jobs. Changing it needs a restart.

The most finished jobs one utilization analysis may read; a larger
limit in the request is clamped to it. An analysis holds roughly 250
bytes per job while it runs, so the default peaks around a quarter of
a gigabyte; what is cached afterwards is the answer, not the jobs.

See [Usage statistics](metrics.md#usage-statistics).

### `HTTP_API_VSCODE_IMAGE`

**String.** Unset by default. Changing it needs a restart.

The container image a VS Code session runs. Any transfer scheme works,
so a .sif staged on OSDF can be named directly. Set, it wins outright
and a caller cannot override it; unset, a caller may name an image,
which grants them nothing new since they can already submit a job with
any image. Unset otherwise runs a published code-server image. A
profile's IMAGE (`HTTP_API_INTERACTIVE_PROFILE_<instance>_IMAGE`) wins
over it for sessions launched with that profile.

See [VS Code sessions](interactive.md#vs-code-sessions).

### `HTTP_API_WEBHOOKS`

**Boolean.** Default `true`. Changing it needs a restart.

Whether this access point offers outbound webhooks at all. On by
default. Set false where the deployment permits no egress: the
endpoints then answer 503 and neither the evaluator nor the delivery
worker runs.

See [Outbound webhooks](webhooks.md).

### `HTTP_API_WEBHOOK_FANOUT_LIMIT`

**Whole number.** Unset caps the fan-out at 500 jobs. Changing it needs a restart.

Most jobs one webhook subscription may deliver for in a single pass.
Past the cap it sends one summary a day and withholds the per-job
deliveries until the selection drops back under it. Unset, or any
value that is not positive, leaves the evaluator's own default of 500
-- deliberately well above a normal batch and well below a large
cluster. A bad value is reported and ignored rather than refusing to
start, because it costs a noisier page and not a wrong answer.

### `HTTP_API_WEBUI_ACCESS_GROUPS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Groups whose members may log in to the web interface. Separate from
the MCP gate because the two answer different questions: somebody may
be entitled to open this access point's pages without being entitled
to drive it through an agent, and the reverse. Unset, with
`HTTP_API_WEBUI_ACCESS_USERS` unset too, the MCP access gate applies
instead -- which is what gated the browser before these were separate
settings.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_WEBUI_ACCESS_USERS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Users who may log in to the web interface, named individually rather
than through a group. Identities are compared as for
`HTTP_API_MCP_ACCESS_USERS`. Naming somebody here is enough to make
the web interface answer to its own gate rather than the MCP one.

See [Authorization groups](auth.md#authorization-groups).

### `HTTP_API_WEBUI_ADMIN_GROUP`

**String.** Unset disables the admin pages entirely. A change is installed by `condor_reconfig`.

Group(s) whose members reach the web UI's admin pages. Read as a raw
string and split downstream. On a deployment that has configured
NEITHER `HTTP_API_ANYUSER_READ_*` nor `HTTP_API_ANYUSER_WRITE_*`,
membership also carries cross-user job access -- its members read and
change every user's job -- which is what this setting has always done
and is kept so that upgrading takes nothing away. Setting either
anyuser pair ends that, and this then gates the admin pages alone. The
startup log says which of the two a deployment is on.

See [What the admin group
carries](auth.md#what-the-admin-group-carries).

### `HTTP_API_WEBUI_APP_ONLY_GROUP`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Group(s) whose members land in their site app rather than the
dashboard, with the console navigation collapsed. Presentation only:
it restricts nothing, and a member who navigates to a console page
reaches it.

See [App-only sessions](site-apps.md#app-only-sessions).

### `HTTP_API_WEBUI_BRANDING_DIR`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A directory of the site's images, served read-only under /branding/.
Only image types are served from it.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_CUSTOM_CSS`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A stylesheet served at /branding.css and loaded after the app's own,
so the --color-brand-* custom properties can be redefined.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_FAVICON`

**String.** Unset by default. A change is installed by `condor_reconfig`.

URL for the browser tab icon.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_FOOTER_LOGOS`

**String.** Unset keeps the shipped CHTC/Morgridge/UW band. A change is installed by `condor_reconfig`.

The footer's institutional band, as a JSON array of objects with src,
alt and href. Unset keeps the shipped CHTC/Morgridge/UW band; an empty
array removes it entirely, which is the way to have no band rather
than somebody else's.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_PRIVACY_FILE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A Markdown privacy policy, served at /privacy. The literal "default"
serves the shipped template. Unset serves no page and puts no link in
the footer: a policy page nobody has written is worse than none. An
unreadable file does NOT fall through to the URL below -- the two say
different things about where a site's policy lives, and publishing the
other one because the first had a typo is how a site ends up pointing
at the wrong document. It warns and serves neither.

See [Policy pages](branding.md#policy-pages).

### `HTTP_API_WEBUI_PRIVACY_URL`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Where /privacy redirects instead, for a site whose policy lives
elsewhere. Site-relative or http(s); the file above wins when both are
set.

See [Policy pages](branding.md#policy-pages).

### `HTTP_API_WEBUI_SITE_NAME`

**String.** Unset calls the site "HTCondor". A change is installed by `condor_reconfig`.

What the pages call this access point.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_SITE_TAGLINE`

**String.** Unset uses "Access Point", and nothing once HTTP_API_WEBUI_SITE_NAME is set. A change is installed by `condor_reconfig`.

A line under the name, for whatever a site wants said beside it.
Setting the site name alone clears it rather than leaving the shipped
one: a site that calls itself an analysis facility does not also want
"Access Point" underneath, and would otherwise have to set this to a
space to be rid of it.

See [Web UI branding](branding.md).

### `HTTP_API_WEBUI_TERMS_FILE`

**String.** Unset by default. A change is installed by `condor_reconfig`.

A Markdown terms document, served at /terms. As for the privacy file
above, including that an unreadable one serves nothing rather than
falling through to the URL.

See [Policy pages](branding.md#policy-pages).

### `HTTP_API_WEBUI_TERMS_URL`

**String.** Unset by default. A change is installed by `condor_reconfig`.

Where /terms redirects instead. As for the privacy URL above.

See [Policy pages](branding.md#policy-pages).

### `HTTP_API_WRITE_TIMEOUT`

**Duration.** Default `30s`. Changing it needs a restart.

How long a response may take to write, as a Go duration. This bounds a
slow client, so it also bounds a deliberately long poll; see the note
on streaming endpoints before lowering it.

<!-- END GENERATED SETTINGS -->

## More settings

Settings the table does not carry yet, documented by hand. The same
prose, without the type, the default and what a change takes stated for
each one.

| Knob | Purpose |
| --- | --- |
| `PRIVATE_NETWORK_NAME` | This host's private network name. When it equals a daemon's advertised `PrivNet`, that daemon is dialed directly instead of through its CCB broker. Defaults to `$(FULL_HOSTNAME)`, as in C++. See [Reaching jobs behind CCB](networking.md). |
| `HOST_ALIAS` | The host name a client verifies this server's SSL certificate against, published as `alias=` on the advertised address. Defaults to `$(FULL_HOSTNAME)`, as in C++. Behind a shared port the address itself carries only the shared-port server's IP, and HTCondor host certificates have no IP SANs, so without the alias SSL authentication from another host fails the certificate check. Set it only when the certificate names something else — a load balancer, a CNAME. |

## Rate limiting

Schedd and collector rate limits apply to this server too, since it
reuses the library:

```
SCHEDD_QUERY_RATE_LIMIT          = 10
SCHEDD_QUERY_PER_USER_RATE_LIMIT = 5
COLLECTOR_QUERY_RATE_LIMIT          = 20
COLLECTOR_QUERY_PER_USER_RATE_LIMIT = 10
```

See [design_notes/RATE_LIMITING.md](../../design_notes/RATE_LIMITING.md)
for full semantics.
