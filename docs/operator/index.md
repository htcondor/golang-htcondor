---
title: HTTP API + MCP server
audience: operator
order: 10
---

# HTTP API + MCP server

In addition to the Go library, this repo ships two long-running servers
built on top of it:

| Binary | Purpose | Protocol |
| --- | --- | --- |
| `htcondor-api` | RESTful HTTP API for jobs, plus the web UI and admin pages | HTTP / JSON |
| `htcondor-mcp` | [Model Context Protocol](https://modelcontextprotocol.io/) server for LLM agents | MCP (stdio) |

Both share the same underlying engine — the schedd, collector and file
transfer pieces from the Go library — but expose it through different
surfaces. The HTTP API suits humans (the browser SPA), scripts (`curl`,
CI, monitoring) and other services. The MCP server is for LLM agents
that already speak MCP. `htcondor-api` can serve MCP as well, at
`/mcp`.

This page takes an administrator from a package to a running,
configured server. Each larger feature has a page of its own:

| Page | What it covers |
| --- | --- |
| [Authentication and authorization](auth.md) | Who may sign in, identity mapping, groups, superuser mode and project leads, OAuth2 clients |
| [Configuration reference](config.md) | Every `HTTP_API_*` setting |
| [API surface](../developer/api.md) | Endpoint groupings and example calls |
| [SSH gateway](ssh-gateway.md) | An SSH port that drops users into their jobs |
| [Submitting jobs over SFTP](../user/sftp-job-submit.md) | A user's walkthrough of the `+jobs` service: submit work and fetch output with an SFTP client |
| [Interactive sessions and apps](interactive.md) | JupyterLab and VS Code sessions |
| [Agents: MCP, site skills, chat](agents.md) | Enabling MCP, publishing site documentation to agents, the chat assistant |
| [Metrics and usage statistics](metrics.md) | `/metrics`, what is counted, the admin Usage page, tracing |
| [Collecting a profile](profiling.md) | Turning on pprof and capturing heap, goroutine and CPU snapshots to send to a developer |
| [Runtime and drain estimates](estimates.md) | How long a job will run; when a node would be empty |
| [Web UI branding](branding.md) | Making the pages say who runs this access point |
| [Connected accounts](connectors.md) | Letting users grant this access point files from their Drive, Box or OneDrive |
| [Data sources](data-sources.md) | Letting users and agents list public data in a Pelican federation, such as the OSDF |
| [Container builds](container-builds.md) | Building Apptainer images as jobs, and bounding what one may take |
| [Idempotent submission](idempotency.md) | Making a retried submission safe, and what bounds that |
| [Site submit policy](submit-policy.md) | Adding submit-file lines to every submission, and what that is equivalent to |
| [Site apps](site-apps.md) | Serving a lab's own web interface, to the people it belongs to |
| [Site agents](site-agent.md) | Letting users reach clusters that only they can log in to |
| [Annexes](annex.md) | Letting users add nodes of their own clusters, or TACC's, for their own jobs |
| [Outbound webhooks](webhooks.md) | Posting to a service when a user's jobs change state |
| [Reservations](reservations.md) | Holding pool capacity for a class or other scheduled work |
| [Placement](placement.md) | Onboarding users through `condor_placementd` |
| [Reaching jobs behind CCB](networking.md) | Connecting into jobs on firewalled execute nodes |
| [Multi-AP mode](multi-ap.md) | One server fronting several access points |

## Install

Three ways to get the binary. They are alternatives — pick one.

### RPM (EL8/EL9)

Every tagged release attaches an RPM per architecture:

```bash
sudo dnf install ./htcondor-api-<version>.x86_64.rpm
```

It installs the binary at `/usr/sbin/htcondor-api` and a config drop-in
at `/etc/condor/config.d/50-htcondor-api.conf`. Installing does not
enable the daemon: the `DAEMON_LIST` / `DC_DAEMON_LIST` lines ship
commented out, next to commented examples for shared port, OAuth2,
authorization and site policy. The drop-in is `%config(noreplace)`, so
your edits survive an upgrade and the package's version arrives as
`.rpmnew`.

The drop-in also documents how to generate the two secrets it names and
that neither the package nor the daemon creates: the `HTTP_API_KEK_FILE`
and the OAuth2 client secret. See [Configure it](#configure-it) and
[Sealed secrets](#sealed-secrets); the KEK file is optional.

To build one from the repo — `PKG_ARCH` is a Go arch name, so an RPM
for either architecture can be built from any host:

```bash
# nfpm's version is pinned in .github/tools, where Dependabot maintains it.
(cd .github/tools && GOWORK=off go build -o "$HOME/go/bin/nfpm" github.com/goreleaser/nfpm/v2/cmd/nfpm)

make rpm-prod                      # production binary, then package it
make rpm PKG_ARCH=arm64            # package an already-built bin/htcondor-api
```

### Container image

Pre-built, multi-arch (amd64/arm64):

```bash
docker pull ghcr.io/htcondor/golang-htcondor:latest
docker pull ghcr.io/htcondor/golang-htcondor:v1.0.0
docker pull ghcr.io/htcondor/golang-htcondor:devel  # main branch
```

Each image is about 15 MB and contains only the `htcondor-api` binary
plus minimal runtime dependencies.

### From source

```bash
make build
sudo install -m 0755 bin/htcondor-api /usr/sbin/htcondor-api
```

## Try it: demo mode

```bash
./htcondor-api -demo
```

Demo mode starts a `condor_master` of its own as a subprocess in a temp
directory, provisions an `admin` IDP user, and serves the API and the
bundled SPA — admin pages and chat assistant included — at
`https://localhost:8080`. A second, non-admin IDP user, `user`, is
provisioned the same way. Both random passwords are printed to stdout
on first start (`UserPassword:` for the second).

It needs an HTCondor installation on `PATH`: `condor_master` is looked
up there, and its directory decides the release directory. What it does
*not* need is a configured pool — no `condor_config` of your own, no
collector, and no account on an access point.

The same flag works for the MCP binary:

```bash
./htcondor-mcp -demo
```

With a `condor_placementd` on `PATH`, demo mode also starts one so the
placement features can be tried locally; see
[Placement](placement.md#trying-it-in-demo-mode).

### Running demo mode as root

Demo mode is meant to be run as an ordinary user, and as one it needs
nothing from the machine. Root is the only case in which HTCondor
changes uid, and it then needs two system accounts to exist: **`condor`**,
which the daemons open their logs as, and **`nobody`**, which every demo
identity's jobs run as (`AP_GENERIC_OS_USERS`, since `admin`, `user` and
`newbie` are IdP accounts in no passwd file). Both are checked before
`condor_master` is launched, and a missing one is reported by name.

Note that every demo identity's jobs then run as the same account and
so are not isolated from each other. Running as an ordinary user avoids
this entirely.

## Run it for real

### Under `condor_master` (recommended)

Letting `condor_master` start and supervise `htcondor-api` shares the
pool's `condor_shared_port` listener and respects the standard HTCondor
lifecycle hooks, including `condor_reconfig`.

```condor
# /etc/condor/config.d/50-htcondor-api.conf

HTTP_API       = /usr/sbin/htcondor-api
DAEMON_LIST    = $(DAEMON_LIST), HTTP_API
DC_DAEMON_LIST = +HTTP_API
HTTP_API_ARGS  = -local-name http_api
```

Restart `condor_master` after installing — a `condor_reconfig` is
insufficient, because `DC_DAEMON_LIST` is only consulted when daemons
start:

```bash
sudo condor_restart -master
```

Requests then reach the server through the shared port on the HTCondor
host:

```bash
$ curl http://localhost:9618/healthz
{"status":"ok"}
```

#### Its own HTTP port

The shared port carries HTTP, but it is the pool's CEDAR port: it is not
where you point a browser, and not where a certificate for this server's
hostname belongs. So whenever the server is behind shared port — the
endpoint `condor_master` hands down, or one it registers with
`condor_shared_port` itself when no socket is inherited — it *also* binds
its own address:

```condor
HTTP_API_LISTEN_ADDR = :443
```

Binding 443 needs the privilege, which the server re-raises for that bind
alone before going back to `condor`. The log names the address it took:

```
serving HTTP on its own address alongside the shared-port endpoint address=[::]:443
```

`-listen` on the command line overrides `HTTP_API_LISTEN_ADDR`, for trying
an address without editing the configuration. Turning `USE_SHARED_PORT`
off is not a way to get this port — it only costs the pool its shared-port
routing to this daemon.

#### Serving HTTPS

A certificate for this server's hostname goes on that own address, as
above. Two settings, and **neither alone enables TLS** — the server
needs both or it serves plain HTTP:

```condor
HTTP_API_TLS_CERT = /etc/condor/certs/ap.example.edu.pem
HTTP_API_TLS_KEY  = /etc/condor/certs/ap.example.edu.key
```

Keep the key readable only by the account the server runs as.

This is for serving HTTPS **directly**. A deployment behind a
terminating proxy — an ingress controller, a load balancer, an Apache
in front — leaves both unset and lets the proxy hold the certificate,
which is the more common shape and the one the container images
assume.

**A renewed certificate is picked up without a restart.** The keypair
is served through a reloader that re-reads both files at most once
every five minutes and swaps them together, so an ACME or
`certbot`-style renewal in place needs nothing from you. What does need
a restart is changing the *settings* — the paths themselves.

A swap is all-or-nothing, and a read that fails or does not parse
leaves the keypair already in hand serving. So catching the files
mid-write costs nothing: the next interval tries again.

**The key does not have to be readable by `condor`.** It is read
through the same privileged path the KEK and the token signing key use,
so the normal posture — a root-owned key under
`/etc/pki/tls/private/` — works with the daemon dropped to the
`condor` account. This is why the server does not hand the paths to
Go's `ServeTLS`, which would open them under the dropped identity and
fail at startup.

`HTTP_API_TLS_CA_CERT` is a separate decision: it is the CA bundle used
to **verify client certificates**, and setting it is what makes the
server ask for one at all. Unset, no client certificate is requested.
It is not needed to serve HTTPS, and it is not where the issuer of your
own certificate goes — a chain belongs in `HTTP_API_TLS_CERT` beside
the leaf.

### Standalone

```bash
# Auto-discover the schedd via the configured COLLECTOR_HOST.
./htcondor-api

# Or specify explicitly.
./htcondor-api -collector collector.example.com:9618
./htcondor-api -schedd myschedd -collector collector.example.com:9618
./htcondor-api -schedd-addr "<192.168.1.100:9618?addrs=192.168.1.100-9618>"
```

Selected flags:

| Flag | Default | Purpose |
| --- | --- | --- |
| `-listen` | `:8080` | Listen address. |
| `-collector` | from config | Override `COLLECTOR_HOST`. |
| `-schedd` | from config | Override `SCHEDD_NAME`. |
| `-schedd-addr` | — | Schedd Sinful directly (skips name lookup). |
| `-demo` | off | Start with a mini HTCondor in a temp dir. |
| `-user-header` | — | Trust the named HTTP header for the username (demo and behind-a-trusted-proxy use only). |

The server starts with minimal configuration: missing log paths fall
back to stdout, an unset `TILDE` defaults `LOCAL_DIR` to `/usr`, the
audit journal goes beside the database when the `LOG` directory does not
exist (see [The audit journal](auth.md#the-audit-journal)), and an
unspecified schedd is auto-discovered from a local address file or the
collector.

## Configure it

Settings live in HTCondor config (`condor_config_val`-readable) and are
prefixed `HTTP_API_*`. They are read from the same files the rest of
the pool uses, so a drop-in under `/etc/condor/config.d/` is the usual
place.

Set these first:

| Knob | Why |
| --- | --- |
| [`HTTP_API_KEK_FILE`](config.md#http_api_kek_file) | Optional master Key Encryption Key for the server's long-lived secrets. Unset, the server seals them with a key of its own, wrapped under the HTCondor signing keys; see [Sealed secrets](#sealed-secrets). The RPM's drop-in names one, and the daemon then refuses to start until that file exists — neither the package nor the daemon will create it: `openssl rand -hex 32 > <path> && chmod 0600 <path>`. |
| [`HTTP_API_BASE_URL`](config.md#http_api_base_url) | The externally-visible URL. OAuth2 redirects and share links are built from it. |
| [`HTTP_API_LISTEN_ADDR`](config.md#http_api_listen_addr) | Listen address; default `:8080`. Bound in addition to the shared-port endpoint under `condor_master`, and the address a browser uses — see [Its own HTTP port](#its-own-http-port). |
| [`HTTP_API_SIGNING_KEY`](config.md#http_api_signing_key) | Pool signing key, for minting per-request tokens. Defaults to `SEC_TOKEN_POOL_SIGNING_KEY_FILE`. |
| [`HTTP_API_DB_PATH`](config.md#http_api_db_path) | SQLite database holding sessions, OAuth2 state, the IDP, templates and API keys. Default `$(LOCAL_DIR)/htcondor-api.db`. |

Then decide who may sign in. Four group knobs gate the surfaces
separately, each taking a comma-separated list and admitting a user who
holds **any** of the named groups:

```
HTTP_API_WEBUI_ACCESS_GROUPS = ap2001-login, chtc_staff  # the web interface
HTTP_API_MCP_ACCESS_GROUPS   = ap2001-login              # driving the AP through MCP
HTTP_API_WEBUI_ADMIN_GROUP  = chtc_staff                 # the admin pages
HTTP_API_SUPERUSER_GROUP    = chtc_admin                 # acting as another user
```

Where those groups come from — the token, the host's account database,
or a file — and how a token's subject becomes a local account is
[Authentication and authorization](auth.md). An access point
that signs people in through an upstream OIDC provider configures it
with the `HTTP_API_OAUTH2_*` knobs described there.

Every other setting is in the [configuration
reference](config.md).

Two things commonly need no configuration at all: routing job-queue
reads to an [htcondordb](#further-reading) mirror, which is discovered
through the pool's collector, and the schedd and collector rate limits,
which this server inherits from the library. Both are covered in the
[configuration reference](config.md).

## The database

Everything the server keeps for itself -- browser sessions, OAuth2 clients
and tokens, the embedded IDP's signing keys, saved submit templates, API
keys, connector grants and webhooks -- lives in one SQLite file,
`HTTP_API_DB_PATH` (default `$(LOCAL_DIR)/htcondor-api.db`).

It runs in **WAL** mode. Two things follow for an operator:

- **There are three files, not one.** SQLite keeps `htcondor-api.db-wal`
  and `htcondor-api.db-shm` beside the database. Copy or back up all three
  together, or restore from a quiesced server; the `.db` file alone can be
  missing recently committed data. All three are kept mode 0600, because the
  database holds signing keys and refresh tokens.
- **Put it on a local disk.** WAL needs shared memory beside the database
  and working file locking. Some network filesystems provide neither. If
  WAL cannot be enabled the server still starts and logs a warning naming
  the mode it got instead -- it will work, but every read will queue behind
  every write, which shows up as unrelated pages stalling for seconds
  whenever something writes.

### Sealed secrets

The long-lived secrets in the database -- the OAuth2 and IDP signing
keys and HMAC secrets, stored refresh tokens, connector and webhook
credentials, the SSH gateway's keys -- are encrypted under a database
key-encryption key (KEK). Where that key comes from:

- **By default, the HTCondor signing keys.** On first start the server
  generates a random database KEK and stores it wrapped once under each
  signing key it can read: every key in `SEC_PASSWORD_DIRECTORY`, plus
  the `HTTP_API_SIGNING_KEY` file (which defaults to
  `SEC_TOKEN_POOL_SIGNING_KEY_FILE`). Keys are read as root, so the
  usual root-owned 0600 files work. Any one of those keys opens the
  database. A signing key added later is wrapped in on the next start,
  after which an old key can be retired. A copy of the database without
  a signing key is useless.
- **`HTTP_API_KEK_FILE`, when set.** The KEK is derived from that file
  and a per-database salt, as before. If signing keys are readable too,
  the derived key is also wrapped under them, so the file can later be
  removed: start once with both, then unset `HTTP_API_KEK_FILE`.
- **Neither.** With no KEK file and no readable signing key, secrets are
  stored in plaintext and startup logs a warning.

The server refuses to start rather than invent a new KEK when one
already exists that it cannot open: a database wrapped under signing
keys none of which is readable now (the error names the stored keys and
the available ones), a database sealed with a KEK file that is no longer
set and was never wrapped under a signing key, a KEK file set on a
database whose key was generated under the signing keys, or a KEK file
that does not match the key the signing keys hold. A fresh key would
make every sealed row unreadable; restoring the missing key or file is
always the fix.

Rows written in plaintext before a KEK existed are sealed on the first
start that has one: the OAuth2 and IDP signing keys and HMAC secrets at
startup, the rest the next time each is written.

Writes are serialized by SQLite to one at a time; reads are not, and do not
wait for a writer. A writer that finds the lock held waits up to ten seconds
rather than failing.

**Foreign keys are enforced.** SQLite ignores a `REFERENCES` clause unless
asked, so this has to be switched on per connection, and now is. One
relationship exists today -- a webhook subscription's destination, which
cascades on delete.

### Transactions, for anyone adding code

Every transaction takes the write lock when it **begins**
(`_txlock=immediate`), and that default is load-bearing:

```go
tx, err := db.BeginTx(ctx, nil)                              // write: safe
tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})   // read: concurrent
```

A transaction that begins deferred, reads, and then writes has to **upgrade**
to the write lock. If any other writer committed in between, SQLite refuses
it with `SQLITE_BUSY_SNAPSHOT` -- immediately, and the busy timeout does not
apply, so it cannot be waited out or retried into success. It is an abrupt
failure that looks like nothing else.

`ReadOnly: true` is therefore an assertion you are making, not a hint:
nothing prevents such a transaction from writing, and if it does, this is the
failure it gets. Mark a transaction read-only only when it is, and leave the
default alone otherwise -- an unclassified transaction is safe, which is the
point of that default. `TestAReadOnlyTransactionThatWritesFails` in
`appdb` demonstrates the failure if you want to see it.

## Check it works

```bash
# Liveness, no credential needed.
curl http://localhost:8080/readyz

# Ping the schedd and collector as yourself.
curl http://localhost:8080/api/v1/ping -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN")

# Submit a job.
curl -X POST http://localhost:8080/api/v1/jobs \
  -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") \
  -H "Content-Type: application/json" \
  -d '{"submit_file":"executable=/bin/echo\narguments=Hello\nqueue"}'
```

More in [API surface](../developer/api.md).

## Further reading

- [httpserver/README.md](../../webapi/httpserver/README.md) — full HTTP API
  reference, demo-mode internals, security model.
- [mcpserver/README.md](../../webapi/mcpserver/README.md) — MCP tool catalog
  and integration notes.
- [SECURITY_CONFIG.md](../../design_notes/SECURITY_CONFIG.md) — operator-facing
  security configuration guide.
- [docs/library.md](../developer/library.md) — embedding the underlying Go
  library in your own service.
- [htcondordb](https://github.com/htcondor/htcondordb) — the job-queue
  mirror several features read from, including runtime and drain
  estimates and multi-AP mode.
