---
title: Getting a token
audience: user
order: 11
---

# Getting a token

Every REST example in this guide begins the same way:

```bash
AP=https://ap.example.edu
AUTH="Authorization: Bearer $TOKEN"
```

This page is about `$TOKEN`. There are three ways to be holding one,
and which applies to you depends on what you are doing rather than on
how the access point is configured.

## From the command line

`htcondor-api token fetch` is the one to reach for when you are at a
shell and want to run `curl`:

```bash
htcondor-api token fetch "$AP"
```

It prints a URL and a short code, you open the URL in a browser and
enter the code, and when you have signed in the token lands on disk. It
is the OAuth2 device flow, so the sign-in happens in a browser that can
do whatever your site's login needs — a password, a second factor, an
institutional identity provider — while the terminal waits.

The token is written to your HTCondor token directory, which is
`SEC_TOKEN_DIRECTORY` if your configuration sets one and
`~/.condor/tokens.d` otherwise, in a file named after the access point:

```bash
TOKEN=$(cat ~/.condor/tokens.d/"${AP#https://}")
```

**Run the same command again whenever you need a token.** It is not a
sign-in you have to repeat: if the token on disk is still good for at
least five more minutes it says so and stops, and if it has expired but
the refresh token has not, it refreshes without a browser. The device
flow only happens when neither is true. Nothing refreshes in the
background; a token is only renewed when you run `token fetch`.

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
htcondor-api token delete ap.example.edu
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

### How long it lasts

An access token from this server's own identity provider lives an hour
by default and its refresh token thirty days, so a week of running
`token fetch` before work costs you one browser sign-in. Your site can
set both ([`HTTP_API_IDP_ACCESS_TOKEN_LIFESPAN`](../operator/config.md#http_api_idp_access_token_lifespan),
[`HTTP_API_IDP_REFRESH_TOKEN_LIFESPAN`](../operator/config.md#http_api_idp_refresh_token_lifespan)),
and a site using an upstream identity provider instead has whatever
lifetimes that provider issues.

### An IDTOKEN for HTCondor's own tools

The access token is for the REST API; HTCondor's own tools —
`condor_q`, `condor_submit`, `condor_rm` — cannot use it. `--idtoken`
also gets an HTCondor IDTOKEN for the access point's schedd:

```bash
htcondor-api token fetch "$AP" --idtoken
```

It is written beside the access token, as `<access point>.idtoken`, in
the same token directory, where those tools find it. It carries `READ`
and `WRITE`, narrowed to what your access token holds and the access
point grants, and lasts a day unless `--lifetime` says otherwise
(`--lifetime 8h`) or the access point's limit is shorter. Run the
command again to replace it once it is within five minutes of expiring.
`token delete` removes it with the rest.

The tools still have to be pointed at the access point, by your
configuration or by `-name` and `-pool` on the command line. The access
point's administrator has to enable this; until then the command says
which setting it needs.

An IDTOKEN cannot be revoked short of the access point's administrator
blocking it, so it is valid until it expires wherever it is copied.

## A token your pool already gave you

If you already hold an HTCondor token for this pool — an IDTOKEN in
your token directory, from `condor_token_fetch` or from your
administrator — the access point accepts it as a bearer token directly.
It validates it against the schedd the same way `condor_q` would.

This is the route that needs nothing new: the credential you already
use for the command-line tools is the credential the API takes.

## In a browser

The web console signs you in with OAuth2 and keeps a session cookie, so
there is no token to manage and nothing to paste. The console is making
the same API calls this guide describes, with that session in place of
the `Authorization` header.

A few endpoints accept **only** that cookie and refuse a bearer token —
connecting a cloud account is the one you are most likely to meet, and
[Connecting an account](connectors.md) says why.

## Checking that it works

```bash
curl -s -H "$AUTH" "$AP/api/v1/ping"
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
- Pass it through the environment or read it from the file at the point
  of use. A token on a command line is in your shell history and in
  every process listing on the machine.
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
