---
title: Interactive sessions
audience: user
order: 25
---

# Interactive sessions

A terminal, a JupyterLab notebook, a VS Code window or a Linux desktop,
running on a machine in the pool rather than on the access point. You start one from
**Interactive** in the web console, or through the API.

The thing to understand before anything else: **an interactive session
is a job.** It queues like a job, waits for a slot like a job, and is
charged like a job. Starting one is not like opening a terminal on a
login node — nothing happens the instant you ask, and what you get is a
share of a machine somebody else may also be waiting for.

That has three consequences worth knowing up front, and the rest of
this page is mostly those three.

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

`jq` reads the responses.

## It waits, and then it is still not ready

A session goes through two waits, not one.

1. **Waiting for a slot.** The job is idle in the queue until the pool
   matches it to a machine. On a busy pool this is the long one.
2. **Starting.** The job is running, but the thing inside it — the
   notebook server, the editor server, the desktop — has not finished
   starting and bound its socket yet. A few more seconds, sometimes more on a first
   run that has to pull a container image.

The API reflects this honestly, and the distinction costs something, so
the two reads differ:

```bash
# Lists your sessions. Does NOT check whether each is reachable --
# that would mean opening a connection into every job.
apcurl "$AP/api/v1/apps"

# Reads one, and DOES probe. Reports "starting" until the server
# inside is actually listening.
apcurl "$AP/api/v1/apps/$APP"
```

`$APP` is a session's `id`: from the list, or set by starting one as in
[VS Code](#vs-code) below.

So a session the list calls `running` may not answer yet. If you are
polling for "can I open this", poll the single-session read, not the
list.

## It ends on a clock, not when you stop using it

Your site sets the limits; these are the defaults, and yours may be
shorter.

| What | Default | What it means for you |
| --- | --- | --- |
| Session lifetime | 8 hours | Wall clock from when the job starts running. The session goes away then, whatever you are doing in it. |
| Jupyter kernel idle | 1 hour | A kernel that has run nothing for this long is culled. |
| Waiting to start | 4 hours | A session that never gets a slot is given up on. |
| Reconnect grace | 5 minutes | If the connection drops, the session is held this long for it to come back. |

The lifetime ceiling is enforced by the scheduler, not by the browser,
so leaving the tab open does not extend it — and the idle cull measures
*kernel execution*, not HTTP traffic, so a notebook tab polling quietly
in the background does not count as busy. **Save your work as you go,
and treat the session as something that will end.**

If you need hours of compute, that is a batch job, not a session. A
session is for deciding what the batch job should be.

## Your site may not offer all of them

Terminals, JupyterLab, VS Code and desktops are each switchable, and a site may
offer any subset. An application that is not offered simply has no
section on the **Interactive** page.

What a disabled application turns off is **starting a new session**.
Listing, reaching, and ending existing ones keep working — so if your
site switches something off while you have a session in it, you are not
locked out of your own work. Go and save it.

## Starting one

### Terminal

```bash
RESPONSE=$(apcurl -X POST -H 'Content-Type: application/json' \
  -d '{"cpus": 2, "memory_mb": 4096}' \
  "$AP/api/v1/interactive/terminal")
echo "$RESPONSE"
JOB=$(jq -r .job_id <<<"$RESPONSE")
```

Everything in the body is optional. Alongside the resource fields you
can ask for GPUs (`gpus`, and the `gpus_minimum_*` constraints), and
pass extra submit commands as `submit_lines` — a `+ProjectName`, an
`environment` line. Submit commands that would redefine the session
itself, such as `executable` or `universe`, are rejected, and your
site's own policy is applied after yours.

Attach to it with the SSH gateway, if your site runs one. Its address
comes from the access point:

```bash
export GATEWAY=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_host // empty')
export GATEWAY_PORT=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_port // 22')
echo "SSH gateway: ${GATEWAY:-not published, ask your site} port $GATEWAY_PORT"
```

If it prints `not published`, your site has not told the access point
the gateway's address; set `GATEWAY` and `GATEWAY_PORT` to the address
they give you. Read in the web console while signed in, the commands
on this page already carry the address, when the access point has one.

```bash
ssh -p "$GATEWAY_PORT" "$JOB@$GATEWAY"
```

Or through the API at `/api/v1/jobs/{id}/ssh`. The web console does the
latter for you and gives you a terminal in the page.

### JupyterLab

```bash
apcurl -X POST "$AP/api/v1/jupyter/instances"
```

You reach it through the access point rather than connecting to the
execute machine directly: the job dials a tunnel back, and
`/api/v1/jupyter/instances/{id}/proxy/...` is the door. That is why a
notebook works from a machine that could never route to the execute
node.

There is a lifecycle event stream at
`/api/v1/jupyter/instances/{id}/events` if you want to know when it is
ready without polling.

### VS Code

```bash
RESPONSE=$(apcurl -X POST "$AP/api/v1/apps")
echo "$RESPONSE"
APP=$(jq -r .id <<<"$RESPONSE")
apcurl "$AP/api/v1/apps/$APP"
```

A container job running a VS Code server on a socket in its sandbox,
reached through the same job proxy. `POST` returns before the job has a
slot, so repeat the second command — the read that probes — until it
stops saying `starting`.

### Desktop

```bash
RESPONSE=$(apcurl -X POST -H 'Content-Type: application/json' \
  -d '{"type": "desktop"}' "$AP/api/v1/apps")
echo "$RESPONSE"
APP=$(jq -r .id <<<"$RESPONSE")
```

A Linux desktop in a container job, for graphical applications such as
QGIS. Open it from **Interactive** in the web console, which shows the
desktop in the page; the API starts and ends it but does not display it.

The container image decides which applications the desktop has. Your
site may set a default; otherwise, or to use your own, name one with
`"image"` in the body. The image needs TurboVNC and a desktop
environment such as Xfce.

In the page, **Scale to fit** shrinks the desktop to the window instead
of resizing it, **Clipboard** sends text to the desktop and shows what
was last copied there, and the page reconnects by itself if the
connection drops. **Type** enters the text as key presses, as a US
keyboard would, in the window that has focus; **Send to clipboard**
puts it on the desktop's clipboard, which works only on desktops that
accept clipboard text.

Besides the lifetime limit, a desktop ends 15 minutes after you last
had it open, and when you log out of it.

#### From a virtual machine image

A desktop can also be a whole virtual machine, booted from a disk image
(in the web console, choose **Virtual machine image** under **Runs
from**):

```bash
apcurl -X POST -H 'Content-Type: application/json' \
  -d '{"type": "desktop", "image_type": "vm",
       "image": "osdf:///path/to/desktop.qcow2",
       "cpus": 2, "memory_mb": 4096, "disk_mb": 20480}' \
  "$AP/api/v1/apps"
```

- `"image"` is a URL the execute machine downloads (`osdf://`,
  `pelican://`, `https://`), naming a `.qcow2`, `.img` or `.raw` file.
  Your site may set a default.
- The image must boot straight into a desktop with a user already
  logged in: what the machine shows on its screen is what you see, and
  nothing in it is set up for you.
- `cpus` and `memory_mb` are the virtual machine's. `disk_mb` must hold
  the image.
- The machine has no network.
- To get text into it, use **Type** in the **Clipboard** panel: the
  machine is given no channel for clipboard text.
- Changes made inside it are not kept: the image is a copy, and nothing
  comes back when the session ends.
- It runs only on execute machines that offer virtual machines, and
  starting takes longer than a container: the image is downloaded and
  the machine boots. Its screen is shown from the moment it starts, so
  you see it boot.

It ends when the machine shuts down, at the lifetime limit, or when you
end it. It does not end on its own for being left unwatched.

### Naming a session

Every create above takes an optional `display_name`, shown in the web
console in place of the session's id and returned as `display_name` by
the list and single-session reads:

```bash
apcurl -X POST -H 'Content-Type: application/json' \
  -d '{"type": "desktop", "display_name": "QGIS: river survey"}' \
  "$AP/api/v1/apps"
```

It is at most 100 characters, on one line, with no invisible
formatting characters. A name is refused if it contains `$$`, a dollar
sign followed by a name (or by nothing) and an opening parenthesis,
such as `$(` or `$INT(`, or a connector file reference such as
`google+gdrive://...`, or if it has a backslash at its end or before a
double quote. It is kept on the job as the attribute
`SessionDisplayName`, so `condor_q -af SessionDisplayName` shows it
too.

### Opening one on its own

Each session page in the web console —
`/interactive/{jupyter,vscode,desktop,terminal}/{id}` — also opens with
`?frame=full`, which shows the session alone, filling the window,
without the console's navigation. A small link in the corner goes back
to the normal page.

### A desktop in your own job

Any job can show a VNC desktop on its page in the web console. Declare
the socket in the submit file:

```
+VNCSocket = "vnc.sock"
```

and start a VNC server on that socket, in the job's working directory:

```bash
umask 077
# TigerVNC
Xvnc :1 -rfbunixpath vnc.sock -rfbport -1 -SecurityTypes None &
# TurboVNC (-rfbunixpath alone turns TCP off; it refuses -rfbport -1)
/opt/TurboVNC/bin/Xvnc :1 -rfbunixpath vnc.sock -SecurityTypes None &
# x11vnc, for an X display the job already has
x11vnc -display :1 -unixsock vnc.sock -rfbport 0 -rfbportv6 -1 -forever -shared &
```

- `VNCSocket` is a file name in the job's scratch directory: no
  directory, no `..`.
- The socket's file permissions are the only access control, so set
  `umask 077` before the server starts. Do not let the server listen on
  TCP: without the flags above, TigerVNC listens on port 5901 and
  x11vnc on 5900 as well as on the socket.
- Where the scratch directory's path is too long for a Unix socket
  (over about 100 bytes), bind the socket somewhere shorter and write
  its absolute path to `vnc.sock.path` in the scratch directory.

While the job runs, its page has a **Desktop** section. **Show desktop**
waits for the server to answer and then shows the desktop, scaled to the
page; nothing connects until you click it. The page stops waiting after
about nine minutes (about half an hour for a virtual machine), and
**Try again** starts over. A server that speaks
plain RFB works, and so does one that accepts WebSocket. Desktop
sessions started from **Interactive** declare their socket the same
way, so they show on their job's page too.

A virtual machine job (`universe = vm`) with `vm_vnc = true` shows its
machine's screen there without declaring a socket.

**Clipboard** works as it does for a desktop session, except that the
job page does not show what was copied on the desktop. A virtual
machine's desktop takes clipboard text only if the virtual machine has
a clipboard agent installed and a channel for it; **Type** needs
neither.

`GET /api/v1/jobs/{id}/vnc` reports the state: `declared`, then `state`
(`not_running`, `waiting`, `ready` or `invalid`) and, when ready, the
WebSocket path in `url`.

### Submitting jobs from a session

Where your site has turned it on, a session can use the access point it
came from. Run HTCondor's commands as you would there:

```bash
condor_submit job.sub
condor_q
condor_transfer_data 1234
```

`condor_submit` sends your input files with the job, and the job is yours
like any other. Two things differ from a login on the access point:

- **Output waits on the access point.** Fetch it with
  `condor_transfer_data` and the cluster number, into the directory you
  submitted from. It is kept for ten days after the job completes.
- **`condor_submit_dag` does not work from a session.** Submit a workflow
  [through the API](workflows.md).

The commands have to be installed where the session runs. A container
image often leaves them out, and `condor_submit` then says so.

In a web terminal or an SSH shell whose session runs in a container, first
run:

```bash
. "$_CONDOR_SCRATCH_DIR/.htcondor-ap/env.sh"
```

[An ordinary job](jobs.md#a-job-that-uses-the-access-point) can ask for
the same access.

### From a profile

Your site may offer profiles: a named image and set of resources, such
as "QGIS desktop, 2 CPUs, 8 GB". In the web console they are under
**Profiles** on the **Interactive** page, one **Launch** button each.
From the API, list the ones you may use:

```bash
apcurl "$AP/api/v1/interactive/profiles" | jq .
```

Each has an `id` and a `type`. Start one by naming it in the launch
request for its type:

| `type` | Request |
| --- | --- |
| `jupyter` | `POST /api/v1/jupyter/instances` with `{"profile": "<id>"}` |
| `vscode` | `POST /api/v1/apps` with `{"profile": "<id>"}` |
| `desktop` | `POST /api/v1/apps` with `{"profile": "<id>"}` |
| `terminal` | `POST /api/v1/interactive/terminal` with `{"profile": "<id>"}` |

```bash
apcurl -X POST -H 'Content-Type: application/json' \
  -d '{"profile": "qgis"}' "$AP/api/v1/apps"
```

The session gets the profile's image and resources, and the site's
defaults for any the profile does not set. A request with a profile
must leave out `image`, `cpus`, `memory_mb`, `disk_mb`, `gpus`, the GPU
constraints and `submit_lines` (or leave them at zero or empty);
`workdir` works as usual. To choose those yourself, launch without a
profile.
`POST /api/v1/apps` also accepts the `type` alongside `profile`, and
refuses one that disagrees with the profile.

## Ending one

```bash
apcurl -X DELETE "$AP/api/v1/apps/$APP"
```

That removes the job. Do it when you are finished rather than leaving
the session to time out: until it ends it is holding a slot somebody
else is queued for, and on a pool that charges, it is still charging.

## Where to go next

- [Submitting and watching a job](jobs.md) — for work that does not need you watching
- [Shell access over SSH](ssh.md) — a terminal inside a job you already submitted
- [Interactive sessions and apps](../operator/interactive.md) — the operator's side: which applications a site offers, and the limits it sets
