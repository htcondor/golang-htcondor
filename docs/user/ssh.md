---
title: Shell access over SSH
audience: user
order: 20
---

# Shell access over SSH

This access point runs an SSH gateway: `ssh` to it, approve the login in
a browser, and you land in a shell inside one of your own running jobs.
You need no account on the access point itself.

Your site has to have switched it on — what that involves is
[SSH gateway](../operator/ssh-gateway.md) in the operator guide. Reading
and writing files, and submitting work, is
[Files and jobs over SFTP](files.md).

## Setting it up

```bash
curl -fsSL https://ap.example.edu/install-ssh.sh | sh
```

installs `htcondor-api` ([Installing htcondor-api](tokens.md#installing-htcondor-api)),
signs you in, and runs `htcondor-api ssh add`, which:

- makes a key for this gateway alone and gets a week-long certificate
  for it;
- writes `~/.ssh/htcondor/<name>/`: the key, the certificate, the
  gateway's CA in a `known_hosts` of its own, and a `config` with a
  `Host <name>` block;
- the first time, adds `Include htcondor/*/config` at the top of
  `~/.ssh/config`.

The web UI's **Connectors** page shows this line for your access point.

`<name>` is the first part of the access point's host name, `ap` for
`ap.example.edu`. A name that is already a host you can reach gets
`-gw` added, and one your `~/.ssh/config` already uses is refused. To
choose the name, run `ssh add` yourself once `htcondor-api` is
installed:

```bash
htcondor-api ssh add https://ap.example.edu --name ap-ssh
```

Then:

```bash
ssh ap               # your default session
ssh +work@ap         # your session called "work"
ssh 12345.0@ap       # job 12345.0
```

`ssh` renews the certificate itself: the gateway's `config` runs
`htcondor-api ssh refresh` before each connection, which renews it in
the last quarter of its life through your stored refresh token. When it
cannot, because you have not signed in for longer than the refresh
token lasts, the gateway asks you to sign in through a browser instead,
and `htcondor-api ssh add https://ap.example.edu` renews it.

Each access point is set up the same way, under a name of its own:

```bash
htcondor-api ssh list
htcondor-api ssh remove ap
```

`remove` deletes the gateway's directory. Its certificate keeps working
until it expires unless you revoke it on the **Connectors** page.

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

The SSH gateway's address comes from the access point:

```bash
export GATEWAY=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_host // empty')
export GATEWAY_PORT=$(apcurl "$AP/api/v1/ssh/ca" | jq -r '.gateway_port // 22')
echo "SSH gateway: ${GATEWAY:-not published, ask your site} port $GATEWAY_PORT"
```

If it prints `not published`, your site has not told the access point
the gateway's address; set `GATEWAY` and `GATEWAY_PORT` to the address
they give you. Read in the web console while signed in, the commands
on this page already carry the address, when the access point has one.

Then connect, and approve the login in the browser it sends you to:

```bash
ssh -p "$GATEWAY_PORT" "$GATEWAY"
```

## What the username selects

The username carries no identity — the OAuth2 grant does — so it names the
target instead:

| `ssh <this>@gateway` | reaches |
| --- | --- |
| `12345.0`, or `12345` | that job, proc 0 if omitted |
| `+work` | your interactive session called `work`, **started if you have none** |
| `+jobs` | the **file service**: your finished jobs' output over SFTP |
| anything else, including a bare `ssh gateway` | your **default** session |

The `+` is required to name a session, and a bare `ssh gateway` reaches the
same `default` session from every machine you own. That is the point: the
username is whatever your local machine calls you, and your laptop login has
nothing to do with your HTCondor session — reading it as one would give you a
different session from a laptop, a login node and a container.

`+` is used because a POSIX username cannot contain it, so no local login can
be mistaken for an explicit request. A word like `session-` would need an
escape hatch for the account actually called `session-manager`; this needs
none.

It also reaches a session whose name looks like a job id, which is otherwise
unreachable because job ids are tried first: `ssh +12345.0@gateway`.

`+jobs` is **reserved**: a session cannot be created with that name, so the
service can never shadow somebody's shell. The reservation is
case-insensitive, and it covers every spelling that would derive the same name
— `+-jobs` reaches the service rather than asking for a session that cannot
exist. A bare `ssh jobs@gateway` is unaffected and still means your default
session, because the prefix is what makes a request explicit.

While a newly created session waits in the queue, the terminal shows what it is
waiting for and how long it has been waiting. Ctrl-C stops waiting; it does
**not** remove the job, so reconnecting picks the session up once it starts.

Where your site has turned it on, `condor_submit` and `condor_q` work in
a session's shell as they do on the access point: see
[Submitting jobs from a session](interactive.md#submitting-jobs-from-a-session).

## Certificates, for scripts and for not approving every connection

`BatchMode=yes` refuses keyboard-interactive outright, so a script cannot use
the device flow at all — and nobody wants a browser prompt per connection
either. A certificate is obtained once and then works until it expires, or
until its owner withdraws it.

[Setting it up](#setting-it-up) does all of this. Without the
installer, the same files by hand, from the block in
[Before you start](#before-you-start):

```bash
NAME=ap
DIR=~/.ssh/htcondor/$NAME
mkdir -p -m 700 ~/.ssh/htcondor "$DIR"
ssh-keygen -t ed25519 -N '' -C "htcondor $NAME" -f "$DIR/id_ed25519"

# The gateway's address and CA. The CA goes in a known_hosts of the
# gateway's own, trusted for the gateway's name alone.
CA=$(apcurl "$AP/api/v1/ssh/ca")
GATEWAY=$(jq -er '.gateway_host' <<<"$CA")
GATEWAY_PORT=$(jq -r '.gateway_port // 22' <<<"$CA")
printf '@cert-authority %s,[%s]:* %s\n' "$GATEWAY" "$GATEWAY" \
  "$(jq -r .public_key <<<"$CA")" > "$DIR/known_hosts"

# A certificate. lifetime_seconds is optional, defaults to 12 hours,
# and is clamped to the 7-day cap rather than refused.
apcurl -X POST \
     -d "$(jq -n --arg key "$(cat "$DIR/id_ed25519.pub")" \
            '{public_key: $key, lifetime_seconds: 604800}')" \
     "$AP/api/v1/ssh/certificate" |
  jq -er '.certificate' > "$DIR/id_ed25519-cert.pub.new" &&
  mv "$DIR/id_ed25519-cert.pub.new" "$DIR/id_ed25519-cert.pub"

cat > "$DIR/config" <<EOF
Host $NAME
    HostName $GATEWAY
    Port $GATEWAY_PORT
    IdentityFile $DIR/id_ed25519
    CertificateFile $DIR/id_ed25519-cert.pub
    IdentitiesOnly yes
    UserKnownHostsFile $DIR/known_hosts
EOF
```

and once, at the top of `~/.ssh/config`, before any `Host` or `Match`
line:

```text
Include htcondor/*/config
```

Run the `POST` again to renew the certificate. A later
`htcondor-api ssh add --name ap` takes these files over, key included,
and renews from then on.

The gateway presents a host certificate signed by the same CA, so
trusting the CA verifies it without pinning its host key by hand.
Certificates last 12 hours by default and never more than 7 days.

**Every issued certificate is now recorded, and its owner can withdraw it.** The
record is held in the access point's application database (`ssh_certificates`),
and the gateway consults it on every certificate login, so a withdrawn one stops
working at once rather than at its expiry. Users see their own certificates — and
the Revoke button — on the web UI's **Connectors** page; the same listing is at
`GET /api/v1/ssh/certificates`, and withdrawal at
`POST /api/v1/ssh/certificates/revoke` with `{"serial": "..."}`. Both are
**session-only**: a bearer token that could enumerate and revoke the credentials
beside it is a stolen token that locks its owner out.

Where the certificate comes from, what it is valid for, and why it works
the way it does is [Certificates](../operator/ssh-gateway.md#certificates)
in the operator guide.

## Limits worth knowing

- **`scp` and `sftp` work**, and so does anything else that asks for a
  subsystem: the gateway forwards the request to the job, whose sshd serves its
  own `Subsystem` directive. This was documented as impossible, on the belief
  that the forced command in `condor_ssh_to_job_shell_setup` turns a subsystem
  request into `eval sftp`. It does not — a probe against a real job gets a
  genuine `SSH_FXP_VERSION` reply from a real `sftp-server`.
- **The device flow needs somewhere to prompt.** `BatchMode=yes` declines
  keyboard-interactive outright, and a client with no terminal has nowhere to
  show the code; both want a certificate instead. A remote terminal is not
  required — `ssh -T` is fine, as long as the *local* end can prompt.
- **Ten sessions per job.** The sshd HTCondor starts uses OpenSSH's default
  `MaxSessions`, and every terminal for one job shares it. Port and socket
  forwards do not count against it.
- Each `ssh` is its own device authorization, so each asks for approval.
- **Port forwards reach whatever the job can.** `ssh -L` and socket
  forwards are dialled from inside the job, as `condor_ssh_to_job -L`
  does, to any host and port or socket path the job could reach itself.
  They carry the user's own authority over their own job, not the
  server's.
