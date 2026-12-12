# Identity for htcondor-iri: htcondor-api as issuer, identity links, suspension

## Status

Design only; nothing here is built. The htcondor-iri side is
[docs/design_notes/identity-linking.md](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/identity-linking.md)
in that repository.

Goal: a user reaches htcondor-iri (the DOE IRI Facility API in front of
one schedd) without an administrator writing a mapfile line for them,
and a user an administrator suspends stops reaching it within a bounded,
documented time.

Three pieces, each useful alone:

1. **htcondor-api as an OpenID provider** for its signed-in users. IRI
   logs browsers in through it and accepts its access tokens; `sub` is
   the local account.
2. **Identity connectors**: a signed-in user links an external identity
   (CILogon, AmSC Keycard) to their account. IRI asks htcondor-api,
   through IRI's existing mapping-service contract, which account an
   external `(iss, sub)` is.
3. **Suspension**: the schedd's user record (`condor_qusers -disable`)
   is the one switch. htcondor-api stops issuing, revokes what it
   issued, and stops resolving links; IRI checks the record itself.

Examples use `https://ap.example.edu` for htcondor-api and
`https://iri.example.edu` for htcondor-iri.

## What exists today

Verified in the code at the time of writing:

- The user-facing OAuth2 server (`oauth2_provider.go`) composes fosite
  without `OpenIDConnectExplicitFactory`: `openid` is accepted as a
  scope and produces no ID token, and `/.well-known/oauth-authorization-server`
  publishes no `jwks_uri`. The comment there records why: an ID token
  nobody could verify broke authlib-based clients (OpenWebUI). The
  provider already holds a persisted, KEK-sealed RSA key
  (`LoadRSAKey`/`SaveRSAKey`) and an `OpenIDConnectStrategy` built on
  it.
- The built-in IdP (`idp_provider.go`, `/idp/...`) does compose the
  OIDC handler and serves `/idp/.well-known/openid-configuration` and
  `/idp/.well-known/jwks.json`. It is htcondor-api's upstream login, a
  different issuer.
- A browser session's `Username` is set by htcondor-api's own sign-in
  (`resolveLoginIdentity` / `mapLoginIdentity`: the local strategies,
  the placementd, or the upstream claim), and placement-only sessions
  have none. Bearer identities are a separate matter: a token's `sub` is
  only an identity once `TokenCache.MarkValidated` or a schedd round
  trip says so (`ValidatedUsername`).
- Revocation oracles (`oauth2_oracles.go`) run at refresh, token
  exchange and credential renewal (`reauthorizeGrant`), not at consent,
  device approval or code exchange. `schedd-userrec` is on by default
  (`HTTP_API_OAUTH2_REVOCATION_ORACLES`), reads `QUERY_USERREC_ADS`
  through `Schedd.GetUserRecord`, fails open, and carries
  `DisableReason` into the OAuth2 error.
- `POST /api/v1/admin/oauth2/revoke` (`handleAdminRevokeTokens`)
  revokes every grant of a subject on both providers
  (`RevokeAllForSubject`). Cached opaque bearers are re-checked against
  storage every 30 s (`grantRecheckInterval`).
- `POST /api/v1/placement/records/accounts/{name}/suspend|unsuspend`
  calls `DisableUserRecord`/`EnableUserRecord` with the daemon
  credential and audits `app.placement.record`. It revokes nothing and
  ends no session.
- `SessionStore` has no per-user delete.
- The schedd refuses a disabled user's `NewCluster`
  (`qmgmt.cpp`, `NEWJOB_ERR_DISABLED_USER`). Nothing else in the schedd
  reads `Enabled`: reads, `condor_qedit`, hold, release and remove still
  work, and existing jobs keep running. The placementd refuses to mint
  a login token for a disabled user or project (`placementd.cpp`).
- Connectors (`webapi/connectors`, `kind: oauth2`) run a PKCE
  authorization-code flow bound to the starting browser and session
  (`Starter.Binding`), insist on a refresh token, and are declared with
  `HTTP_API_CONNECTOR_<NS>_<ID>_*`.
- `oauth2_token_exchange_ext.go` already verifies external JWTs against
  a JWKS fetched through the SSRF-hardened client, with kid-miss refetch
  (`verifyWithKeySet`).
- `htcondor-api token fetch` runs the device flow, keeps the refresh
  token in an encrypted store, and takes `--scopes` and `--idtoken`.

## 1. htcondor-api as an OpenID provider

### Discovery and keys

With `HTTP_API_OIDC_ENABLE = true`:

- `OpenIDConnectExplicitFactory` is composed into the user-facing
  provider.
- `GET /.well-known/openid-configuration` serves the OIDC discovery
  document for the same issuer as `/.well-known/oauth-authorization-server`
  (`HTTP_API_OAUTH2_ISSUER`), adding `jwks_uri`,
  `id_token_signing_alg_values_supported: ["RS256"]`,
  `subject_types_supported: ["public"]`, `claims_supported` and
  `response_types_supported: ["code"]`. The RFC 8414 document gains
  `jwks_uri` too.
- `GET /.well-known/jwks.json` publishes the provider's RSA public key
  with `kid` = its RFC 7638 thumbprint; every JWT it signs carries that
  `kid`.
- Rotation: `POST /api/v1/admin/oauth2/signing-key/rotate` makes a new
  key, signs with it at once, and keeps publishing the old one for the
  longest JWT lifetime (ID token or resource-server token) plus a
  margin. Relying parties refetch on an unknown `kid`.

Off, nothing changes: no ID token, no `jwks_uri`, the documents stay as
they are.

### Which clients get ID tokens

Only clients marked `oidc: true` receive an ID token for `openid`.
Every other client keeps today's behaviour (scope accepted, no ID
token), so dynamically registered MCP clients and OpenWebUI see no
change. The admin client API (`POST /api/v1/admin/oauth2/clients`,
`PATCH .../clients/{id}`) gains `oidc`, `audiences` (below) and
`first_party` (skip the consent page; the client is the facility's
own). Opening ID tokens to every client is a later decision once the
authlib case is re-tested against a published JWKS.

### The ID token

| Claim | Value |
|---|---|
| `iss` | `HTTP_API_OAUTH2_ISSUER` |
| `sub`, `preferred_username` | The session's `Username`: the local account |
| `aud` | The client id |
| `nonce` | The authorization request's |
| `auth_time` | The session's `CreatedAt` (the htcondor-api sign-in) |
| `exp` | `HTTP_API_OIDC_ID_TOKEN_LIFESPAN` (default `5m`) after issue |
| `at_hash` | As fosite computes it |

No groups or email: a relying party that needs them can ask for them
later. `prompt=login` and `max_age` send the browser through
htcondor-api's sign-in again.

An ID token is issued only when all of these hold, checked at consent
(or the first-party skip) and again at the token endpoint:

- the session is a full session (non-empty `Username`; placement-only
  sessions get none);
- the name is a plain local account name: a letter or `_`, then up to
  63 letters, digits, `_`, `.` or `-` (the rule htcondor-iri applies to
  mapping answers). A placementd account (`user@domain`) fails it;
- it is not reserved: `root`, `condor`, the account htcondor-api runs
  as, every `QUEUE_SUPER_USERS` entry without its `@domain`, and
  `HTTP_API_OIDC_RESERVED_USERS`;
- the user record is not disabled (section 3), and exists when the
  `schedd-userrec-strict` oracle is configured.

A superuser session acting as another identity still gets its own
`Username` as `sub`, never the identity it acts as.

### Registering htcondor-iri

An administrator creates one confidential client:

```json
POST /api/v1/admin/oauth2/clients
{"name": "htcondor-iri",
 "redirect_uris": ["https://iri.example.edu/login/callback"],
 "grant_types": ["authorization_code", "refresh_token"],
 "response_types": ["code"],
 "scopes": ["openid"],
 "oidc": true,
 "first_party": true}
```

The secret goes in IRI's `IRI_WEB_CLIENT_SECRET_FILE`. IRI's login
already uses PKCE (S256) and a nonce, and verifies the ID token with
the client id as audience.

### Access tokens for a resource server (IRI's audience)

htcondor-api's own access tokens are opaque and introspected against
its storage; IRI cannot verify them and must not. IRI needs a JWT with
its own audience. A resource server is declared:

```
HTTP_API_RESOURCE_SERVERS = iri
HTTP_API_RESOURCE_SERVER_IRI_AUDIENCE = https://iri.example.edu
HTTP_API_RESOURCE_SERVER_IRI_LIFESPAN = 10m
HTTP_API_RESOURCE_SERVER_IRI_GROUPS = *
```

- A client asks for it with `audience=https://iri.example.edu` (fosite's
  parameter; `resource=` per RFC 8707 is accepted as a synonym) on the
  authorization or device-authorization request. Any client may ask
  for a declared audience; `_GROUPS` decides which users may hold one.
  The consent and device pages name the resource server.
- Such a grant is for that audience only: it carries none of
  htcondor-api's own scopes, and its access tokens are RFC 9068 JWTs
  (`typ: at+jwt`) signed with the OIDC key: `iss`, `sub` (the local
  account, under the same checks as an ID token), `aud` (the one
  audience), `client_id`, `scope`, `auth_time`, `jti`, `iat`, `exp`
  (`_LIFESPAN`, default 10 minutes). The strategy is
  `idTokenAccessStrategy`'s pattern: the token's signature is still
  what fosite stores, so refresh, revocation and introspection work.
- htcondor-api's own REST and MCP refuse a bearer whose grant has a
  resource-server audience.
- Refresh runs `reauthorizeGrant` as for any grant, plus the
  fail-closed user-record gate of section 3.

The CLI:

```bash
htcondor-api token fetch "$AP" --audience https://iri.example.edu --output ~/.iri-token
```

runs the device flow with that audience, writes the access token to
`--output` (mode 0600; required with `--audience`), and keeps the
refresh token in the encrypted store keyed by access point and
audience. Rerunning it refreshes without a browser, as today.

## 2. Identity connectors

### Kind `identity`

A connector of kind `identity` proves that the signed-in user controls
an identity at an external OpenID provider and records
`(issuer, subject) -> account`. It asks for `openid` only, requires no
refresh token, and keeps no token.

```
HTTP_API_CONNECTORS = site:cilogon, site:keycard

HTTP_API_CONNECTOR_SITE_CILOGON_KIND               = identity
HTTP_API_CONNECTOR_SITE_CILOGON_ISSUER             = https://cilogon.org
HTTP_API_CONNECTOR_SITE_CILOGON_CLIENT_ID          = cilogon:/client_id/...
HTTP_API_CONNECTOR_SITE_CILOGON_CLIENT_SECRET_FILE = /etc/condor/connectors/cilogon.secret
HTTP_API_CONNECTOR_SITE_CILOGON_GROUPS             = *
HTTP_API_CONNECTOR_SITE_CILOGON_MAX_AGE            = 300
HTTP_API_CONNECTOR_SITE_CILOGON_DISPLAY_CLAIMS     = email, name
```

- `ISSUER` is required; the authorization, token and JWKS endpoints come
  from its discovery document. A provider whose
  `subject_types_supported` lacks `public` is refused at configuration:
  a pairwise `sub` differs between htcondor-api's client and the
  client that issues IRI's tokens, so the link would never match.
- The list of identity connectors is the list of linkable issuers.
  Removing one, or disabling it, stops its links resolving at once;
  the rows are kept until an administrator deletes them.
- `_MAX_AGE` (seconds, default 300) bounds how old the external login
  may be. `_DISPLAY_CLAIMS` are kept beside the link for the user's own
  listing only; they never decide anything.

### The flow

1. `GET /api/v1/connect/site:cilogon`, session-authenticated, as every
   connector. The session must be a full session no older than
   `HTTP_API_IDENTITY_LINK_SESSION_MAX_AGE` (default `15m`); an older
   one is sent through sign-in first.
2. Redirect to the provider with `scope=openid`, `state`, `nonce`, PKCE
   S256, `prompt=login` and `max_age=<_MAX_AGE>`; the flow is bound to
   the browser and session as `Starter` binds connectors today.
3. On the callback, exchange the code (confidential client) and verify
   the ID token: signature against the issuer's JWKS (RS256/ES256 and
   the other asymmetric algorithms the discovery document lists; never
   `none` or HMAC), `iss` exactly `ISSUER`, `aud` contains the client id
   (and `azp` equals it when `aud` has several values), `exp`/`iat`
   with 60 s leeway, `nonce` equal to the flow's, non-empty `sub`, and
   `auth_time` present and no earlier than the flow's start minus the
   leeway. A provider that omits `auth_time` is refused unless the
   connector sets `_REQUIRE_AUTH_TIME = false`.
4. A confirmation page, CSRF-protected, names the provider, the display
   claims and the account: "Link this CILogon identity to `alice`?"
   Only the confirmation writes the link.

### Rules

- One subject, one account: `(issuer, subject)` is unique. Linking a
  subject already linked to the same account refreshes `verified_at`;
  to another account is refused without naming it.
- An account may hold several links (one person, several institutional
  identities through CILogon).
- Reserved accounts (as for ID tokens) and disabled users are refused.
- `_GROUPS` gates who may link, as for every connector.
- The user lists and removes their links (`GET /api/v1/identity/links`,
  `DELETE /api/v1/identity/links/{id}`) on the Connections page.
  Administrators list, filter and remove anyone's
  (`GET /api/v1/admin/identity/links?user=&issuer=`,
  `DELETE /api/v1/admin/identity/links/{id}`,
  `POST /api/v1/admin/identity/links/revoke {"user": "alice"}`).
- Audited in the journal: `app.identity.linked`,
  `app.identity.unlinked` (`Reason`: `user`, `admin`,
  `connector_removed`, `account_changed`), and
  `app.identity.link_refused` (`Reason`: `reserved`, `taken`,
  `stale_login`, `disabled`, `verification`). Each carries the issuer,
  subject, account and connector id.

### Storage

App database (`appdb`), one migration:

```sql
CREATE TABLE identity_links (
  id           TEXT PRIMARY KEY,      -- random, shown to users
  connector_id TEXT NOT NULL,         -- site:cilogon
  issuer       TEXT NOT NULL,
  subject      TEXT NOT NULL,
  account      TEXT NOT NULL,
  account_uid  INTEGER,               -- when an account source can answer
  display      TEXT,                  -- JSON of _DISPLAY_CLAIMS
  created_at   INTEGER NOT NULL,
  verified_at  INTEGER NOT NULL,      -- auth_time of the latest linking login
  last_used_at INTEGER,               -- mapping hits, written at most hourly
  UNIQUE (issuer, subject)
);
CREATE INDEX identity_links_account ON identity_links (account);
```

### Exposure: the mapping endpoint (recommended)

htcondor-iri already speaks a mapping-service contract
(`IRI_AUTH_<p>_MAPPING_URL`): `POST {provider, issuer, subject, claims}`
with a bearer credential, answered `200 {"user": "alice"}` or
`{"user": null}`. htcondor-api implements it:

```
POST /api/v1/identity/map
Authorization: Bearer <service API key with scope identity:map>
```

- The credential is a service API key (`apikey_store.go`) with the new
  endpoint scope `identity:map`, minted by an administrator, written to
  IRI's `MAPPING_TOKEN_FILE`. Nothing else reaches the endpoint.
- `user` is the link's account when: a link for exactly
  `(issuer, subject)` exists; its connector is configured, enabled and
  has that `ISSUER`; the account is not reserved; its user record is not
  disabled; and, where an account source can answer authoritatively
  (`HTTP_API_IDENTITY_MAP` local strategies), the account still exists
  with the stored `account_uid`. Otherwise `null`. An account that is
  gone or has a new uid also gets `app.identity.unlinked`
  (`account_changed`) and the link is removed.
- `provider` and `claims` are logged and otherwise ignored: a Keycard's
  project does not change the answer.
- A user-record lookup that fails answers `503`, which IRI treats as a
  refusal (it caches no error).
- The answer must come well inside IRI's `MAPPING_TIMEOUT` (default
  5 s); the lookups are one indexed row plus the cached user record.

### Exposure: an htcondordb table (optional, later)

When htcondor-api and IRI share an htcondordb, htcondor-api can also
write each link to a table IRI reads directly:

| Table | Key | Ad |
|---|---|---|
| `identity_links` | `<issuer> <subject>` | `MyType = "IdentityLink"`, `Issuer`, `Subject`, `User`, `Connector`, `LinkedAt`, `VerifiedAt` |

written on link and unlink, with a full resynchronisation from the app
database at start and hourly, owned by htcondor-api's identity
(`HTCONDORDB_TABLE_IDENTITY_LINKS_OWNER`). IRI applies its own
reserved-account and user-record checks to what it reads.

Recommendation: the endpoint first. It needs no IRI change beyond
configuration, keeps one copy of the links, and answers removals and
connector changes at once. The table buys IRI independence from
htcondor-api's availability at the price of a second copy kept in step
(deletes included) and htcondor-api writing htcondordb, which it does
not do today.

### AmSC Keycard

IRI maps a Keycard by project: `PROJECT_MAP` first (and `allowed_sub`
refusals happen there), and only a project the map does not list goes
to the mapping service. So a Keycard link covers:

- Keycards whose project is not in IRI's project map, or every Keycard
  where IRI sets no `PROJECT_MAP`;
- mapping the person (`sub`), whatever their active project, to their
  own account. The project still reaches IRI as the caller's project
  and decides what they may charge (`IRI_ACCOUNT_SOURCE`).

A deployment that wants every Keycard user acting as their own account
drops `PROJECT_MAP` and relies on links. Linking needs AmSC to offer an
authorization-code client to htcondor-api whose ID tokens carry the
same `sub` as the Keycards issued for IRI.

### Token exchange

Not part of this design, noted for later: the external-issuer token
exchange (`<sub>@<identity_domain>`) could resolve a linked subject to
its account instead.

## 3. Suspension

The schedd's user record is the source of truth: disabled by
`condor_qusers -disable <user> -reason ...` or htcondor-api's admin
action below, enabled by `-enable`.

### A user-status service

One component, shared by every check below:

- Polls `QUERY_USERREC_ADS` with `Enabled == false` (projection `User`,
  `Enabled`, `DisableReason`) every `HTTP_API_SUSPENSION_POLL_INTERVAL`
  (default `30s`), with the daemon credential. One query whatever the
  number of users.
- Answers "is `alice@UID_DOMAIN` disabled?" from the latest poll. With
  the strict oracle configured it also needs the record to exist, which
  it looks up per user and caches for the same interval.
- On a user going from enabled to disabled: revokes every grant on both
  providers (`RevokeAllForSubject`), ends their browser sessions (new
  `SessionStore.DeleteForUser`), evicts their bearers from the token
  cache (new `TokenCache.RemoveUser`), and audits
  `app.user.suspended` (actor `system`, `Reason` the record's
  `DisableReason`). Back to enabled: `app.user.unsuspended`; nothing is
  restored.
- A poll that fails keeps the last answer for up to
  `HTTP_API_SUSPENSION_MAX_STALENESS` (default `2m`); past that, the
  fail-closed gates below refuse.

### Gates

| Where | Disabled user | Status unknown (stale past the bound) |
|---|---|---|
| Sign-in (SSO callback, IdP login) | refused, `app.session.signin` denied, reason `disabled` | allowed (today's behaviour) |
| Consent approve, device approve | refused | allowed |
| Token endpoint: code, device code, refresh, exchange (ordinary grants) | `invalid_grant`, grant revoked | allowed (oracles fail open, as designed) |
| ID token, resource-server token (any grant type) | refused, grant revoked | `temporarily_unavailable` (fail closed) |
| `POST /api/v1/identity/map` | `{"user": null}` | `503` (IRI refuses) |
| Introspection | `active: false` (grant revoked) | as stored |

Ordinary grants keep failing open because a token endpoint that fails
on every schedd hiccup takes the whole site down with it; tokens
for IRI fail closed because IRI itself refuses when it cannot read the
record, so a token issued then would be useless.

### Admin action

`POST /api/v1/admin/users/{name}/suspend` with
`{"reason": "..."}`, and `POST /api/v1/admin/users/{name}/unsuspend`
(admin-gated, as `handlers_admin.go`):

- suspend: `DisableUserRecord` with the daemon credential; with no
  record, creates it disabled (`condor_qusers -add`, then `-disable`)
  so a user who never submitted can be suspended. Then, without waiting
  for the poll, the revoke-and-end steps above, and
  `app.user.suspended` with the administrator as actor.
- unsuspend: `EnableUserRecord`, `app.user.unsuspended`. Revoked grants
  stay revoked; the user signs in again.
- `GET /api/v1/admin/users/{name}` shows the record, live grants,
  sessions and links.
- The placement records' suspend action calls the same code, so it
  revokes too.
- It holds no jobs. A disabled user's jobs keep running at the schedd;
  holding them is the administrator's `condor_hold`.

### Lag

| Path | Bound after the record is disabled |
|---|---|
| New grants, sign-ins, ID and resource-server tokens | Admin action: immediate. `condor_qusers`: one poll (30 s) |
| Refresh tokens | Revoked on detection: the same bounds |
| Opaque access tokens at htcondor-api | Revoked on detection, plus the 30 s cached-grant recheck |
| Browser sessions at htcondor-api | Ended on detection |
| Mapping answers | Detection, plus IRI's `MAPPING_CACHE_TTL` (set it to 60 or less) |
| Resource-server JWTs already issued | Not revocable at IRI; bounded by IRI's own record check (its note) and the token lifetime (10 min) |

### Renamed or removed accounts

- `sub` is the account name. A renamed account is a new `sub`;
  grants under the old name are revoked by the admin action or the
  existing revoke endpoint, and its links must be removed (the
  `account_uid` check removes them where an account source can answer).
- A removed account: links stop resolving where an account source says
  it is gone; otherwise the administrator removes them
  (`POST /api/v1/admin/identity/links/revoke`), and
  `condor_qusers -delete` with the strict oracle ends its grants.

## 4. Trust

| Party | Trusted to assert | Bounded by |
|---|---|---|
| htcondor-api (its OIDC key) | The local account of its signed-in user, to relying parties configured to take `sub` as the account | Reserved accounts refused at both ends; the user record |
| External IdP | `(iss, sub)` and the login's freshness | Only listed issuers; nothing else it says decides an account |
| The linking user | That their external identity is theirs, while signed in to htcondor-api within 15 min and freshly at the IdP | Uniqueness of `(iss, sub)`; audit; removable by them and by admins |
| The schedd's user record | Whether a user may act | Strict mode decides what absence means |
| IRI (the API key holder) | Nothing; it may ask the mapping question | Scope `identity:map` on a service key |

- htcondor-api's OIDC key is as sensitive as the pool signing key it
  already holds co-located: whoever holds it can act at IRI as any
  non-reserved account. It is stored sealed under the KEK.
- Replay: ID tokens are audience-bound to one client, carry the
  login's nonce and live 5 minutes. Resource-server tokens are
  audience-bound and live 10 minutes. A linking callback needs the
  single-use state, the browser binding cookie and the nonce.
- Mixing: `(iss, sub)` always travels as a pair and is compared
  exactly. An ID token (audience: the client id) is not an IRI API
  bearer; an htcondor-api access token is opaque to IRI; an IRI token
  is refused by htcondor-api's API. The built-in IdP's issuer
  (`/idp`) is distinct from the user-facing issuer and is not
  configured in IRI.
- htcondor-api unavailable: IRI keeps verifying tokens already issued
  (cached JWKS) until they expire; no new logins or tokens; link-mapped
  callers are refused once IRI's mapping cache entry expires; mapfile
  callers and IRI's suspension check are unaffected.

## Implementation plan

1. **Suspension.** The user-status service and poll, the gates (sign-in,
   consent, device approval, token endpoint), revoke-and-end on
   detection, `SessionStore.DeleteForUser`, `TokenCache.RemoveUser`,
   the admin suspend/unsuspend endpoints (placement records reuse them),
   audit types, knobs. Stands alone.
2. **OIDC.** `HTTP_API_OIDC_ENABLE`, the composed handler for clients
   with `oidc`, discovery, JWKS with `kid`, key rotation, the client
   fields (`oidc`, `audiences`, `first_party`), the `sub` checks.
   Tests: a go-oidc relying party end to end; an authlib client
   against a client without `oidc` (today's behaviour) and with it.
3. **Resource-server tokens.** `HTTP_API_RESOURCE_SERVER_*`, RFC 9068
   JWTs, `audience`/`resource` on authorize and device authorize, the
   REST refusal of foreign audiences, `token fetch --audience --output`.
4. **Identity connectors.** Kind `identity`, the flow and confirmation
   page, `identity_links`, user and admin endpoints, the Connections
   page, audit.
5. **Mapping endpoint.** `POST /api/v1/identity/map`, the
   `identity:map` scope, and an end-to-end test with htcondor-iri's
   mapping client.
6. **Optional.** The htcondordb `identity_links` table.

### Knobs

| Knob | Default | Meaning |
|---|---|---|
| `HTTP_API_OIDC_ENABLE` | `false` | ID tokens, discovery, JWKS |
| `HTTP_API_OIDC_ID_TOKEN_LIFESPAN` | `5m` | ID token lifetime |
| `HTTP_API_OIDC_RESERVED_USERS` | empty | Accounts never asserted, beyond root, condor, the service account and `QUEUE_SUPER_USERS` |
| `HTTP_API_RESOURCE_SERVERS` | empty | Resource-server names |
| `HTTP_API_RESOURCE_SERVER_<N>_AUDIENCE` | required | `aud` of its tokens |
| `HTTP_API_RESOURCE_SERVER_<N>_LIFESPAN` | `10m` | Access-token lifetime |
| `HTTP_API_RESOURCE_SERVER_<N>_GROUPS` | empty (nobody) | Who may hold one; `*` everyone |
| `HTTP_API_CONNECTOR_<NS>_<ID>_KIND = identity` | | Identity connector |
| `HTTP_API_CONNECTOR_<NS>_<ID>_ISSUER` | required | Discovery |
| `HTTP_API_CONNECTOR_<NS>_<ID>_MAX_AGE` | `300` | Seconds since the external login |
| `HTTP_API_CONNECTOR_<NS>_<ID>_REQUIRE_AUTH_TIME` | `true` | Refuse ID tokens without `auth_time` |
| `HTTP_API_CONNECTOR_<NS>_<ID>_DISPLAY_CLAIMS` | empty | Claims shown in the user's listing |
| `HTTP_API_IDENTITY_LINK_SESSION_MAX_AGE` | `15m` | htcondor-api session age allowed to link |
| `HTTP_API_SUSPENSION_POLL_INTERVAL` | `30s` | Disabled-record poll |
| `HTTP_API_SUSPENSION_MAX_STALENESS` | `2m` | Last good poll the fail-closed gates accept |

### Endpoints

| Method and path | Who |
|---|---|
| `GET /.well-known/openid-configuration`, `GET /.well-known/jwks.json` | anyone |
| `POST /api/v1/admin/oauth2/signing-key/rotate` | admin |
| `GET /api/v1/identity/links`, `DELETE /api/v1/identity/links/{id}` | the user (session) |
| `GET /api/v1/admin/identity/links`, `DELETE /api/v1/admin/identity/links/{id}`, `POST /api/v1/admin/identity/links/revoke` | admin |
| `POST /api/v1/identity/map` | service key with `identity:map` |
| `GET /api/v1/admin/users/{name}`, `POST .../suspend`, `POST .../unsuspend` | admin |

## Open questions

1. `sub` is the account name, so a removed account's name, reused,
   inherits whatever an IRI keys on it. Keep that (the account, not
   the person, is the subject), or put an opaque stable id in `sub` and
   the account in `preferred_username`?
2. Placementd accounts (`user@domain` outside `UID_DOMAIN`): no ID
   tokens for them, as proposed, or a qualified form IRI accepts?
3. ID tokens only for clients marked `oidc` (proposed), or for every
   client once the authlib case is re-tested?
4. `first_party` skipping consent for htcondor-iri: acceptable?
5. Mapping endpoint first and the htcondordb table only if asked
   (proposed), or the table first for co-located IRI?
6. Should the suspend action offer to hold the user's jobs, and should
   it create a disabled record for a user who never submitted
   (proposed)?
7. Show `DisableReason` to the user in errors (today's oracle already
   does), or a fixed message?
8. Links expire after some idle time (`last_used_at`), or live until
   removed (proposed)?
9. AmSC: does it offer htcondor-api an authorization-code client, and
   is a Keycard's `sub` the same across clients?
10. Multi-AP mode: is a user suspended when disabled on any member AP,
    or only on the AP a request reaches?
