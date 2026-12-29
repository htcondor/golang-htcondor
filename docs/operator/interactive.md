---
title: Interactive sessions and apps
audience: operator
order: 60
---

# Interactive sessions and apps

Browser terminals, JupyterLab, VS Code and Linux desktops are ordinary
HTCondor jobs reached through this server. Part of the
[HTTP API + MCP server](index.md) documentation.

## Sites that forbid condor_ssh_to_job

Some sites do not allow anyone into a running job, by policy. At such a
site every feature here that reaches into a sandbox is dead on arrival:
it submits a job, waits for it, and fails at the connect with a
permission error that reads like a bug in this server. One setting says
so:

```
HTTP_API_SSH_TO_JOB = false
```

It withdraws:

- the **SSH gateway** — no listener is started, and the certificate and
  consent endpoints that serve it refuse;
- `/api/v1/jobs/{id}/ssh`, the **terminal on the job page**, which the
  console then leaves out rather than offering one that cannot connect;
- `/api/v1/jobs/{id}/proxy/…`, the **job proxy**, which rides the same
  transport — and with it the **VS Code** and **Desktop** applications,
  which are reached through it;
- the **Terminal** application;
- `/api/v1/share/jobfile` and `/api/v1/jobs/{id}/jobfile/share`, the
  **job-file download URLs**, which read a file over the same transport;
- `exec_in_job`, `create_job_file_download_url`,
  `interactive_session_start` and `interactive_session_exec` over
  **MCP**, and with them `stdout=url` on the two exec tools. `interactive_session_list`
  and `_stop` stay: they read the queue and remove a job, touching no
  sandbox, and withdrawing them would leave an agent holding sessions it
  could not clean up.

**JupyterLab is not withdrawn.** Its traffic goes through a tunnel the
job dials back to this server — a connection out of the sandbox rather
than into it — so it works at a site that forbids `condor_ssh_to_job`
entirely.

Nothing that only *reads* a job is affected: the queue, the history,
output files and the live tail all go through the schedd and the
starter's peek interface, not through a shell.

Setting this leaves `HTTP_API_INTERACTIVE_VSCODE`,
`HTTP_API_INTERACTIVE_DESKTOP` and `HTTP_API_INTERACTIVE_TERMINAL` with
nothing to decide; they are forced off and need not be set, and a
reconfigure cannot turn them back on. Unlike those three, this one is
**read at startup**: the gateway's listener is built then, and a setting that
closed the tool surface while leaving the port open would be the worst
of both. Changing it needs a restart, and a reconfigure says so.

## Which applications this access point offers

All four are offered unless the installation says otherwise:

```
# Offer notebooks and terminals, but not VS Code.
HTTP_API_INTERACTIVE_VSCODE = false
```

| Knob | Default | What it governs |
| --- | --- | --- |
| `HTTP_API_INTERACTIVE_JUPYTER` | `true` | JupyterLab sessions |
| `HTTP_API_INTERACTIVE_VSCODE` | `true` | VS Code sessions |
| `HTTP_API_INTERACTIVE_DESKTOP` | `true` | Desktop sessions |
| `HTTP_API_INTERACTIVE_TERMINAL` | `true` | Terminal sessions, wherever they are started from |

What a disabled application refuses is the **creation** of a session.
Listing, fetching, the proxy and the tunnel, and deleting all keep
working, so sessions already running drain on their own lifetimes
instead of being stranded holding slots, and their owners can still
reach and stop them. An operator who needs them gone sooner removes the
jobs, which was always the tool for that.

In the web console, an application that is not offered has no section on
the **Interactive** page — unless the user still has a session in it,
which is listed without the launch form. With none of them offered
the page says so and the **Interactive** item leaves the navigation
altogether; the page itself stays reachable if typed, so a leftover
session can still be found.

A terminal session has three front doors — the web console, the MCP
`interactive_session_start` tool, and `ssh` to the
[gateway](ssh-gateway.md), which makes one for a user who has none —
and `HTTP_API_INTERACTIVE_TERMINAL` closes all three, because they are
one thing: a long-lived job the caller runs commands in. A site that turns terminals off because its policy forbids
interactive shells, and then finds an agent starting them, has been
given a setting that does not mean what it says. Only starting is
withdrawn on each: `interactive_session_list`, `_exec` and `_stop` keep
working on a session that already exists, and `ssh` still attaches to
one — and to any job, as `ssh 12345.0@gateway` always did. Tools a site
wants gone for other reasons remain
[`HTTP_API_MCP_DISABLED_TOOLS`](agents.md#disabling-tools)'
business.

All four are applied on SIGHUP (or `condor_reconfig`). Restarting the
daemon to stop new notebooks being made would drop every notebook
already running, which is precisely what these settings take care not to
do.

## Submitting from inside a job

```
HTTP_API_JOB_AP_TOKEN = true
```

lets a session use the access point it came from. `condor_submit`,
`condor_q` and the other HTCondor tools, run in a terminal, a notebook,
VS Code, a desktop or a shell over the [SSH gateway](ssh-gateway.md),
reach this schedd as the session's owner, with nothing to configure and
no login. It is off by default and read at startup.

The credential is an IDTOKEN for the job's owner with `READ` and `WRITE`,
and no project claim unless the access point requires one
([`HTTP_API_TOKEN_REQUIRE_PROJECT`](accounts.md#the-project-claim)).
This server stores it in the credd as the OAuth service `htcondor_ap`,
and HTCondor delivers it to `$_CONDOR_CREDS/htcondor_ap.use` as it does
any other OAuth credential. While its owner has a job in the queue that
asks for it, the server replaces it at half its life, and the starter
fetches the replacement within `SEC_CREDENTIAL_REFRESH` seconds. A job
held for more than a day does not count until it is released.

| Knob | Default | What it governs |
| --- | --- | --- |
| `HTTP_API_JOB_AP_TOKEN` | `false` | Whether jobs may have the credential |
| `HTTP_API_JOB_AP_TOKEN_LIFETIME` | `2h` | How long one is valid; at least `30m` |

It needs:

- a `condor_credd` with `SEC_CREDENTIAL_DIRECTORY_OAUTH`, which is the
  directory the schedd on this access point uses;
- `HTTP_API_SIGNING_KEY`, `TRUST_DOMAIN` and `UID_DOMAIN`;
- execute nodes that can reach the schedd, and the collectors in the
  schedd ad's `CollectorHost`;
- HTCondor's command-line tools where the session runs. A container image
  has to include them, and its shells need
  [one more command](../user/interactive.md#submitting-jobs-from-a-session).

**What it grants.** Anyone who can read the file on the execute node, its
administrator included, can act as that user on this access point until
the token expires. A user may name `htcondor_ap` in any job, not only in
a session.

A token is renewed only for a user whose session or job asked for it
through this server, and then for as long as that user has such a job in
the queue, whatever the lifetime of the credential the job was submitted
with. Remove the jobs, or disable the user with `condor_qusers -disable`,
to stop it; a token already issued is valid until it expires.

No token is issued for:

- `root` or `condor`;
- a user disabled on the schedd;
- an account outside `UID_DOMAIN`, or one a placementd or account records
  assigned;
- an account whose name is also in use in another domain on this access
  point;
- a sign-in [limited to a project](accounts.md#sign-ins-limited-to-a-project).

The setting is for an access point whose users are all in `UID_DOMAIN`,
and does nothing in multi-AP mode. Where a session cannot be given the
credential it starts without it, and the log says why. Any other job that
asks is refused at submission. The nodes of a workflow are submitted by
DAGMan and not by this server: one that asks relies on a token its owner
already has, and is held without one.

Each token issued is in the [audit journal](auth.md#the-audit-journal) as
`app.token.issued` with `Kind` `job_ap_token`.

## Profiles

A profile is a named launch of one application: its image, its
resources, and who is offered it. A user picks "QGIS desktop" instead of
typing an image and resource requests.

```
HTTP_API_INTERACTIVE_PROFILES = qgis, jupyter_gpu

HTTP_API_INTERACTIVE_PROFILE_QGIS_TYPE         = desktop
HTTP_API_INTERACTIVE_PROFILE_QGIS_LABEL        = QGIS desktop
HTTP_API_INTERACTIVE_PROFILE_QGIS_DESCRIPTION  = A Linux desktop with QGIS, in your browser.
HTTP_API_INTERACTIVE_PROFILE_QGIS_IMAGE        = docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214
HTTP_API_INTERACTIVE_PROFILE_QGIS_CPUS         = 2
HTTP_API_INTERACTIVE_PROFILE_QGIS_MEMORY       = 8192
HTTP_API_INTERACTIVE_PROFILE_QGIS_DISK         = 30000
HTTP_API_INTERACTIVE_PROFILE_QGIS_GROUPS       = gis_lab

HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_TYPE         = jupyter
HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_LABEL        = Notebook with a GPU
HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_IMAGE        = quay.io/jupyter/pytorch-notebook:cuda12-latest
HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_GPUS         = 1
HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_EXTRA_SUBMIT = gpus_minimum_capability = 8.0
```

Here the QGIS desktop is listed only for members of `gis_lab`, and the
GPU notebook asks for a recent GPU on everyone's behalf.

- The id is the name in the list, lower-cased: letters, digits, `-`
  and `_`. The list's order is the order users see.
- `TYPE` and `LABEL` are required. `TYPE` is one of `jupyter`, `vscode`,
  `desktop` or `terminal`.
- A profile sets only what its application's launch takes: `IMAGE` for
  `jupyter`, `vscode` and `desktop`, `GPUS` for `jupyter` and
  `terminal`. A bare image name is given `docker://`; whitespace is
  refused.
- A profile's `IMAGE` takes precedence over `HTTP_API_VSCODE_IMAGE` and
  `HTTP_API_DESKTOP_IMAGE`.
- `MEMORY` and `DISK` are MB, and take `request_memory`'s units: `8G`
  is 8192.
- A setting the profile leaves out gets the server's default: the
  application's default resources, and `HTTP_API_VSCODE_IMAGE` or
  `HTTP_API_DESKTOP_IMAGE` for the image. A `desktop` profile with no
  `IMAGE` needs `HTTP_API_DESKTOP_IMAGE`.
- `EXTRA_SUBMIT` is added after `HTTP_API_INTERACTIVE_EXTRA_SUBMIT`, so
  a line in both is the profile's.

`GET /api/v1/interactive/profiles` lists the profiles the caller may
use. A launch request names one with `"profile": "<id>"`; the server
then takes the image and resources from the profile and adds its
`EXTRA_SUBMIT`. A profile is the whole launch. A request naming one must
leave `image`, `cpus`, `memory_mb`, `disk_mb`, `gpus`, the GPU
constraints and `submit_lines` out, or at zero or empty; otherwise it is
refused, whether or not the profile sets that field. A user who wants
to choose those launches without a profile. A profile of another
application is refused, naming the request that launches it, and one
the caller may not use is refused as one that does not exist.

**Groups.** Without `GROUPS`, a profile is offered to everyone who may
start its application. With it, only to members of a group it names,
read as `HTTP_API_SITE_APP_<ID>_GROUPS` is: comma-separated, or a JSON
array; `*` is every signed-in user. Membership comes from the caller's
sign-in session, else from this machine's account database; a caller
whose groups neither can read is offered only the profiles without
`GROUPS`.

`GROUPS` decides who sees and can launch that preset, and nothing more.
It does not control access to what the profile's image, resources or
`EXTRA_SUBMIT` select: any user can submit a job with the same image,
requests and submit lines, through a launch without a profile or an
ordinary submit. To restrict who may run on particular machines or use
particular attributes, use HTCondor policy: the execute nodes' `START`
expressions, or schedd submit transforms.

**Disabled applications.** A profile whose application is turned off
(`HTTP_API_INTERACTIVE_<APP> = false`, or forced off by
`HTTP_API_SSH_TO_JOB = false`) is not listed and cannot be launched.
Turning the application back on offers it again.

**Invalid profiles.** A profile is checked when the configuration is
read. One that is not valid — a missing `TYPE` or `LABEL`, a setting its
application does not take, a value its launch would refuse, a `GROUPS`
that names no group, an `EXTRA_SUBMIT` that discards
`HTTP_API_INTERACTIVE_REQUIREMENTS` or sets an attribute
`HTTP_API_SUBMIT_FILE_OVERRIDES` controls — is left out, with an error in the
log naming the setting. The others load, and the server starts.

All of these are re-read on SIGHUP (or `condor_reconfig`).

## VS Code sessions

A VS Code session is an ordinary job running a `code-server` inside its sandbox,
reached through the job proxy. Users launch one from **Interactive** in the web
UI, or through `POST /api/v1/apps`; `GET /api/v1/apps` lists their own.

There is no registry and nothing persisted. A session *is* a job, marked by its
`JobBatchName`, so a restarted daemon finds them again with a query and a user
sees them in `condor_q -batch` alongside their real work.

### The image

The server is roughly a 220 MB download, which belongs on the execute node and
is cached there — so it comes from a container image, never from
`transfer_input_files`. This project ships no image and builds none for you.

Point `HTTP_API_VSCODE_IMAGE` at one you trust. `codercom/code-server` is
code-server's own, tracks its releases and publishes amd64 and arm64; pin a
version rather than `latest`, or a session's editor changes under it between one
day and the next. Note that `linuxserver/code-server`, though the most popular on
Docker Hub, is built around s6-overlay, which wants to be PID 1 supervising
services — a poor shape for a job's executable.

Building your own is worth it for a group with its own toolchain: extensions
baked into an image are present in every session at no cost, while extensions a
user installs by hand are reinstalled each time unless the session has a home
directory mounted. The `build_container` MCP tool builds from a definition file
or a Dockerfile inside a job and stages the `.sif` to your object store, which
`HTTP_API_VSCODE_IMAGE` can then name.

### How it is reached, and why that matters on a glidein

The server listens on a **Unix socket** in the job's scratch directory, not a TCP
port. A port bound to `127.0.0.1` in a sandbox is reachable by any local user on
the execute node unless the job has its own network namespace, which no pool can
be assumed to configure. The socket's permissions are the authorization, which is
what makes running the server with its own authentication disabled safe.

A Unix socket address is capped at about 100 bytes, for binding as much as for
connecting, and an HTCondor scratch directory routinely exceeds that on its own —
a glidein nests its `execute/dir_N` under the host batch system's.

So a session whose sandbox path fits keeps its socket inside the sandbox, where
HTCondor cleans it up with everything else; one whose path does not gets a socket
in a short private directory under `/tmp` (mode 0700, owned by the job's user),
and publishes where it put it. Nothing is required of an operator either way, but
it explains why a session works in a sandbox far too deep to name, and why you
may see a `/tmp/.condor-app-<pid>` directory on an execute node. The job cannot
remove that directory itself — it `exec`s the server, so no cleanup of its own
can run — so a killed session leaves one behind holding a dead socket.

`/tmp` is used rather than `$TMPDIR`, because HTCondor commonly points `TMPDIR`
at the job's scratch directory, which is the one place guaranteed not to work.

### Lifetime

`HTTP_API_JUPYTER_MAX_LIFETIME_SEC` applies to these too: both are a browser app
in a job, and an operator who has decided how long one may live has decided for
the other. It is enforced by the schedd with `periodic_remove`, so it holds
whatever the sandbox or the browser are doing — which matters, because an editor
left open in a tab talks to its server indefinitely and so never looks idle.

`HTTP_API_INTERACTIVE_REQUIREMENTS` is ANDed into the job's requirements, to keep
sessions off machines where attaching to them cannot work.


## Desktop sessions

A desktop session is a container job running a Linux desktop under
TurboVNC. The web console shows it in the page with noVNC, through the
job proxy; there is no VNC client to install and no port to open. Users
launch one from **Interactive**, or with `POST /api/v1/apps` and
`"type": "desktop"`; it is listed with the VS Code sessions under
`GET /api/v1/apps`, and its `JobBatchName` begins
`htcondor-api-desktop-`.

| Knob | Default | Purpose |
| --- | --- | --- |
| `HTTP_API_INTERACTIVE_DESKTOP` | `true` | Whether desktop sessions are offered. Applied on reconfigure. |
| `HTTP_API_DESKTOP_IMAGE` | unset | The image for a user who does not name one. A user's own image is used when given. With neither, the request is refused with a message naming this setting. Read at startup. |
| `HTTP_API_DESKTOP_VM_IMAGE` | unset | The VM disk image for a user who chooses a VM image and names none, as a URL the execute point downloads. Read at startup. |

### The image

This project ships no desktop image. One needs:

- **TurboVNC**, at `/opt/TurboVNC/bin/vncserver` or as the `vncserver`
  on `PATH`. Other VNC servers are refused: the session relies on
  TurboVNC's server accepting the browser's WebSocket on its Unix
  socket.
- **A desktop environment.** The first found of `xfce4-session`,
  `startplasma-x11`, `mate-session`, `openbox-session` and `xterm` is
  started, under `dbus-launch` when the image has it. A user's own
  `~/.vnc/xstartup` is used instead when present.
- **A passwd entry for the job's UID.** Apptainer provides one. Docker
  does not: the image needs nss_wrapper (`libnss_wrapper.so` under
  `/usr/lib`), through which the session supplies an entry. An image
  with neither fails at startup and says so in the job's error output.

An Apptainer image (`.sif`) is the simplest choice. A Docker image's
entrypoint is not run; the job's executable starts the desktop.

The desktop's home directory is the job's `HOME` when that is a writable
directory, and the scratch directory otherwise. Where execute nodes
mount users' real home directories, desktop state (`~/.config`, `~/.vnc`,
application profiles such as QGIS's) is written there and persists from
one session to the next. Otherwise it goes with the sandbox.

### How it is reached

As with [VS Code](#how-it-is-reached-and-why-that-matters-on-a-glidein),
the desktop listens on a Unix socket, `desktop.sock`, in the sandbox or
in a private directory under `/tmp` when the sandbox path is too long.
The VNC server asks for no password: the socket's permissions are the
authorization: only the job's user can connect, which is how this
server reaches it through the job.
The job proxy refuses a WebSocket opened by a page from another site.

Several desktops can run on one execute node, including in a shared
network namespace. A desktop that fails within its first 30 seconds,
before anyone has connected, is started again, up to three attempts.

### From a VM image

A user can choose a VM image instead (`"image_type": "vm"`). The session
is then a VM-universe job (`vm_type = kvm`, `vm_vnc = true`,
`vm_networking = false`, `vm_no_output_vm = true`) that boots the disk
image and shows the VM's own display. Its requirements include
`TARGET.HasVM =?= True`, so it matches only execute points that offer
the VM universe.

- The image is a URL in `transfer_input_files`, downloaded by the
  execute point; its file name, ending in `.qcow2`, `.img` or `.raw`,
  becomes the `vm_disk`. A small `desktop-session.txt` is spooled with
  it, since a remote submission spools at least one file.
- The image must boot straight into a logged-in desktop. Nothing of
  this project runs inside the VM.
- The job declares `+VNCSocket = "vnc.sock"`. Where the execute point
  publishes the VM's display on that socket, the session is reached
  like a container desktop. Elsewhere the server finds the display of
  the job's own VM through the job's ssh-to-job connection. The same
  submit file works on both.
- `"image_type": "vm"` cannot be combined with a profile.

A VM desktop has no idle timeout. It ends when the guest powers off, at
`HTTP_API_JUPYTER_MAX_LIFETIME_SEC`, or when the user ends it.

### Idle and lifetime

A desktop session ends:

- when the user logs out of the desktop;
- 15 minutes after its last viewer disconnected, checked every 30
  seconds. The clock starts only once a viewer has connected, so a
  session waiting for its user is not ended for that;
- at `HTTP_API_JUPYTER_MAX_LIFETIME_SEC` from when the job started
  running, enforced by the schedd;
- when the user ends it, or the job is removed.

`HTTP_API_INTERACTIVE_REQUIREMENTS` applies, as for every interactive
job.

## JupyterLab

A JupyterLab session is a job too, started from **Interactive** in the
web UI or with `POST /api/v1/jupyter/instances`, and reached through a
tunnel the job dials back. Four knobs bound its life; the full text of
each is in [Configuration](config.md).

| Knob | Default | Purpose |
| --- | --- | --- |
| `HTTP_API_JUPYTER_MAX_LIFETIME_SEC` | `28800` (8h) | Wall-clock ceiling from when the job starts running, enforced by the schedd's `periodic_remove`. Applies to VS Code and desktop sessions too. `0` disables. |
| `HTTP_API_JUPYTER_KERNEL_IDLE_SEC` | `3600` | How long a kernel may sit without executing before it is culled. Measured from kernel execution, not HTTP traffic, so a tab polling in the background does not look busy. `0` disables. |
| `HTTP_API_JUPYTER_START_GRACE_SEC` | `14400` (4h) | How long the job may wait to start before the schedd removes it. Cannot be turned off; out-of-range values fall back or clamp, each with a warning. |
| `HTTP_API_JUPYTER_RECONNECT_GRACE_SEC` | `300` | How long a session whose tunnel dropped is kept for its helper to dial back. Cannot be turned off. |

`HTTP_API_INTERACTIVE_REQUIREMENTS` is ANDed into the requirements of
every interactive job, to keep sessions off machines where attaching to
them cannot work.

### Where the session starts

By default JupyterLab starts in the job's scratch directory, and its
file browser cannot go above it. A site whose execute nodes mount each
user's home directory can start sessions there instead by setting the
job attribute `JupyterStartDir`:

```
HTTP_API_INTERACTIVE_EXTRA_SUBMIT = +JupyterStartDir = "home"
```

| Value | Starts in | File browser root |
| --- | --- | --- |
| absent, or `"scratch"` | the scratch directory | the scratch directory |
| `"home"` | `$HOME` | `/` |

Under `"home"`, new terminals and kernels also start in `$HOME`. The job
fails at startup if `$HOME` is unset or not a directory inside the job;
it does not fall back to scratch. Any other value also fails the job.

The starter sets `$HOME` from the execute node's account database, and
Docker passes it into the container. Under Apptainer, `$HOME` is the
scratch directory, so use `HTTP_API_INTERACTIVE_REQUIREMENTS` to keep
sessions on Docker execute nodes that mount the home directory.
Terminal, VS Code and desktop sessions ignore the attribute.
