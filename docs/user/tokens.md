---
title: Getting a token
audience: user
order: 11
---

# Getting a token

Every command-line example in this guide starts from the same block.
Paste it into a bash or zsh shell:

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

Each page repeats it, so you can start on any page. Pasting it again in
the same shell does no harm.

- `AP` is this access point's address.
- `TOKEN_FILE` is where `htcondor-api token fetch` keeps your token: in
  `SEC_TOKEN_DIRECTORY` if your HTCondor configuration sets one, and in
  `~/.condor/tokens.d` otherwise, in a file named after the access
  point. `token fetch` prints the path it used.
- `apcurl` is `curl` with your token attached. Every example uses it
  where it would use `curl`. It reads the token from the file on each
  call, so it picks up a renewed token without being defined again.
- `htcondor-api token fetch` signs you in, as described below.

`apcurl` needs curl 7.55 or later.

## Installing htcondor-api

```bash
curl -fsSL https://ap.example.edu/install.sh | sh
```

installs `htcondor-api` in `~/.local/bin` and signs you in, as
`htcondor-api token fetch` below does. Where the access point issues
IDTOKENs it asks for one, so the token also works with `condor_q` and
the other HTCondor tools ([below](#for-condor_q-and-the-other-htcondor-tools)).
It is the client build: the `token` and `ssh` commands without the
server, for Linux and macOS. The web UI's **Connectors** page shows this
line for your access point.

For other options, such as narrower `--scopes`, run `token fetch`
yourself once `htcondor-api` is installed.

To read the script before running it:

```bash
curl -fsSLO https://ap.example.edu/install.sh
less install.sh
sh install.sh
```

It checks the download against the SHA-256 the access point lists for
it. `HTCONDOR_API_DIR` installs somewhere other than `~/.local/bin`.

## From the command line

`htcondor-api token fetch` is the one to reach for when you are at a
shell:

```bash
htcondor-api token fetch "$AP"
```

It prints a URL and a short code, you open the URL in a browser and
enter the code, and when you have signed in the token lands in
`$TOKEN_FILE`. It is the OAuth2 device flow, so the sign-in happens in
a browser that can do whatever your site's login needs — a password, a
second factor, an institutional identity provider — while the terminal
waits.

**Run the same command again whenever you need a token.** It is not a
sign-in you have to repeat: if the token on disk is still good for at
least five more minutes it says so and stops, and if it has expired but
the refresh token has not, it refreshes without a browser. The device
flow only happens when neither is true. To renew tokens with nobody
there to sign in, see [Renewing without a browser](#renewing-without-a-browser).

### Keeping the token out of `ps`

Every user on a machine can read the command line of every process on
it with `ps`. `curl -H "Authorization: Bearer $TOKEN"` puts the token
on curl's command line, so on a shared login host it is readable by
everyone logged in while the request runs.

`apcurl` hands curl the header through a file descriptor instead:
`ps` shows `curl -sS -H @/dev/fd/63 ...`, and the token never appears.
The same form works in your own scripts, from a variable or a file:

```bash
curl -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") "$AP/api/v1/ping"
curl -H @<(printf 'Authorization: Bearer %s\n' "$(cat "$TOKEN_FILE")") "$AP/api/v1/ping"
```

`printf` is built into the shell, so it runs as no process of its own
and `ps` never lists it. A variable is safe where an argument is not:
another user cannot read your processes' environment.

### Where the refresh token is kept

The refresh token outlives the access token by weeks, so it is not kept
beside it. It goes, with the client registration `token fetch` made, to
`~/.condor/htcondor-api/tokens.json`, encrypted:

- **macOS:** with a random key kept in your login Keychain. You are not
  asked for anything.
- **Linux and elsewhere:** with a passphrase you choose the first time.
  On Linux, once you have entered it, the kernel keyring holds the key
  for about a day of that login session, so you are not asked every
  time.

`--protect` changes this. `--protect none` stores it unencrypted, which
is what a cron job or any other script that runs unattended needs,
since nothing is there to type a passphrase:

```bash
htcondor-api token fetch "$AP" --protect none
```

`--protect passphrase` (and, on macOS, `--protect keychain`) switches
back. Earlier versions kept this file unencrypted in the token
directory as `token_info`; the next `token fetch` moves it into the
encrypted store and removes the old file.

### Seeing and removing what is stored

```bash
htcondor-api token list
htcondor-api token delete "${AP#*://}"
```

`list` shows each access point you hold tokens for, when its access
token expires and whether a refresh token is held. It never needs the
passphrase. `delete` removes an access point's refresh token and its
access token file, so the next `token fetch` for it signs in through a
browser again. It does not revoke anything on the server; the refresh
token stays valid there until it expires.
`token delete --all` removes every token, the store and its key, and is
also the way out if you forget the passphrase.

By default the token asks for everything a user does — read and write
against HTCondor, and the MCP scopes an assistant uses. `--scopes`
narrows it, which is worth doing for a credential that will sit in a
script:

```bash
# Read-only: query jobs, read output, submit nothing.
htcondor-api token fetch "$AP" --scopes openid,READ
```

`--scopes` replaces the default list rather than adding to it, so keep
`openid` unless you have a reason not to. A bare `READ` or `WRITE` is
expanded to `condor:/READ` or `condor:/WRITE`; anything that already
carries a prefix, such as `mcp:read`, is passed through as written.

### For condor_q and the other HTCondor tools

`--idtoken` asks for the access token as an HTCondor IDTOKEN:

```bash
htcondor-api token fetch "$AP" --idtoken
condor_q
```

HTCondor's tools read the token directory, so with this token there
`condor_q`, `condor_submit` and the rest authenticate as you, limited to
what the token allows: reading and writing by default, or what
`--scopes` narrowed it to. `curl` takes the same token.

It expires with the access token, an hour by default. Run
`token fetch --idtoken` again to renew it. Revoking the sign-in stops
the API accepting it within a minute, but the HTCondor tools keep
working with it until it expires.

`--project <name>` has the token name one of your projects (and implies
`--idtoken`); jobs it submits must belong to that project. The sign-in
is limited to the project too: through the API it sees and changes only
your jobs in it, and cannot use DAGs, stored credentials, connected data
or annexes. Without `--project` the token names no project, even if your
account has a default project, unless the access point requires one:
then it names your default project, or your only one. Run the command again with another
`--project` to switch.
The Connectors page shows the command for each of your projects.

If the access point does not issue IDTOKENs, or your administrator has
turned them off for this client, `token fetch --idtoken` saves the token
it did get and exits with an error saying so.

### Renewing without a browser

```bash
htcondor-api token refresh
```

renews every stored token that expires within ten minutes, through its
refresh token. It never opens a browser and never asks for a
passphrase, so it can run from cron. A token store protected by a
passphrase opens only while its key is cached: on Linux, for about a
day after `token fetch` last asked for it. On macOS the Keychain opens
it.

To have every HTCondor tool run it first:

```bash
htcondor-api token autorefresh enable
```

This adds a line to your HTCondor user configuration,
`~/.condor/user_config`:

```text
include command : /home/you/.local/bin/htcondor-api token refresh --quiet
```

`condor_q`, `condor_submit` and the rest then renew an IDTOKEN from
`--idtoken` before they use it, until the refresh token itself expires.
With `--quiet` it prints nothing and never fails, and after a failed
renewal it does not try again for five minutes.
`htcondor-api token autorefresh disable` removes the line. HTCondor
reads no user configuration for root.

### How long it lasts

An access token from this server's own identity provider lives an hour
by default and its refresh token thirty days, so a week of running
`token fetch` before work costs you one browser sign-in. Your site can
set both ([`HTTP_API_IDP_ACCESS_TOKEN_LIFESPAN`](../operator/config.md#http_api_idp_access_token_lifespan),
[`HTTP_API_IDP_REFRESH_TOKEN_LIFESPAN`](../operator/config.md#http_api_idp_refresh_token_lifespan)),
and a site using an upstream identity provider instead has whatever
lifetimes that provider issues.

## A token your pool already gave you

If you already hold an HTCondor token for this pool — an IDTOKEN in
your token directory, from `condor_token_fetch` or from your
administrator — the access point accepts it as a bearer token directly.
It validates it against the schedd the same way `condor_q` would.

This is the route that needs nothing new: the credential you already
use for the command-line tools is the credential the API takes.
To send it with `apcurl`, set `TOKEN_FILE` to its path.

## In a browser

The web console signs you in with OAuth2 and keeps a session cookie, so
there is no token to manage and nothing to paste. The console is making
the same API calls this guide describes, with that session in place of
the `Authorization` header.

A few endpoints accept **only** that cookie and refuse a bearer token —
connecting a cloud account is the one you are most likely to meet, and
[Connecting an account](connectors.md) says why.

### Signing in to another service

A service run alongside this access point, such as the IRI Facility
API, may sign you in with your account here. Its consent page asks for
one thing:

> **Tell this application your account name** (required)
> It learns that you are signed in to this access point as `alice`.
> It gets no access to your jobs, files or data, and cannot act for you.

Approving tells that service your account name and nothing more. The
page appears at every sign-in. **Deny** cancels the sign-in.

## Checking that it works

```bash
apcurl "$AP/api/v1/ping"
```

answers as you: the identity the access point resolved you to, how you
authenticated, and whether it can reach the schedd and the collector on
your behalf. Without a credential it is a 401, which makes it the
quickest way to tell a broken token from a broken request.

Two failures worth telling apart. **401** means the token was not
accepted at all — expired, malformed, or issued by something this
server does not trust. **403** means it was accepted and does not carry
the scope the endpoint needs, which is what a read-only token gets when
it tries to submit.

## API keys are an operator's tool

An API key (`htca-v1-...`) is the long-lived credential for something
that runs unattended: a Prometheus scrape, a service account, CI. They
are **minted by administrators**, not by users — there is no self-serve
page — so if you need one, that is a request to your access point's
administrator rather than something to go and do.

For your own scripting, the device flow above is the intended path. It
is short-lived by design, it is tied to you rather than to a shared
secret, and renewing it is one command.

## Keeping it safe

A bearer token is you, for as long as it lives. Anything holding it can
submit jobs as you, read your output and remove your work.

- The token directory is created mode 0700 and the files in it are
  yours; leave them that way.
- A refresh token stored with `--protect none` renews your access for
  weeks to anyone who copies the file. Use it only where something
  unattended needs it, and narrow its `--scopes`.
- Keep it off command lines. An argument is in your shell history and
  in every process listing on the machine; `apcurl` and the forms in
  [Keeping the token out of `ps`](#keeping-the-token-out-of-ps) read
  it from a file or a variable instead.
- Do not commit one, and do not paste one into an issue, a log or a
  chat. There is no revocation for an OAuth2 access token short of
  waiting out its hour, so treat a leaked one as live until it expires.
- A job you submit does not get your token. If a job needs to reach a
  service, that is what [Connecting an account](connectors.md) and your
  site's credential handling are for.

## Where to go next

- [Submitting and watching a job](jobs.md) — the first thing to do with it
- [Running a workflow](workflows.md) — a graph of jobs that depend on each other
- [Connecting an account](connectors.md) — credentials for the services your jobs use
- [Authentication and authorization](../operator/auth.md) — the operator's side: which channels this server accepts, and how scopes are enforced
