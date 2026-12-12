# Identity for htcondor-iri: a login client and whoami

## Status

Design only; nothing here is built. The htcondor-iri side is
[docs/design_notes/identity-linking.md](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/identity-linking.md)
in that repository. The account directory and suspension are
[AP_SCIM.md](AP_SCIM.md).

htcondor-iri (the DOE IRI Facility API in front of one schedd) logs
browsers in with the site's own account: the account a user signs in to
htcondor-api with. Everything else about identity lives in htcondor-iri:
the external identities a user links to that account (CILogon, AmSC
Keycards), the rules for linking, the link table, and the per-request
suspension check.

htcondor-api's part is small on purpose, so that nothing needs undoing
if htcondor-iri is retired:

1. An OAuth2 client for htcondor-iri, registered through the existing
   admin API.
2. A narrow scope whose token answers "who is this?" and nothing else.
3. `GET /api/v1/whoami` answering for such a token, as it already does
   for any token this server issued.

No ID tokens, no JWKS, no JWT access tokens, no identity connectors, no
mapping endpoint, no refresh tokens. The earlier version of this note
proposed all of those; they are dropped.

Examples use `https://ap.example.edu` for htcondor-api and
`https://iri.example.edu` for htcondor-iri.

## What exists today

Verified in the code at the time of writing:

- The user-facing OAuth2 server (`oauth2_provider.go`, fosite) is an
  OAuth2 authorization server, not an OpenID provider: `openid` is
  accepted and produces no ID token, and the discovery document
  (`/.well-known/oauth-authorization-server`) publishes no `jwks_uri`.
  `getScopesForGroups` grants `openid` only when it was asked for.
- Its access tokens are opaque. A bearer that does not parse as a JWT is
  introspected against storage (`IntrospectAccessToken`), cached as
  validated with the grant's subject (`TokenCache.AddValidated`), and
  the username is the grant's subject or the configured claim
  (`extractUsernameFromToken`, `HTTP_API_OAUTH2_USERNAME_CLAIM`).
- `GET /api/v1/whoami` (`handleWhoAmI`) authenticates the request and
  answers `{"authenticated": true, "user": "alice", "schedd": ...}`, or
  `{"authenticated": false}` when nobody is named. A forged JWT names
  nobody (`TestForgedTokenResolvesToNobody`); an opaque token this
  server issued names its grant's subject. In multi-AP mode whoami is on
  the allowlist (`multiAPAllowed`) and also reports the caller's
  assignment.
- A grant holding neither `mcp:*` nor `condor:/*` (for example `openid`
  alone) is refused by `requireCondorScope` on every route that reaches
  the schedd, the collector, the mirror or a job
  (`TestEmptyOAuth2GrantIsRefusedOnREST`); whoami still answers for it.
- The placement scope is the precedent for a confined scope:
  `placementBearerGate` (run before the mux in `ServeHTTP`) keeps a
  bearer holding `placement` to the two endpoints it is for, deciding
  from introspection cached by the token's hash
  (`placementBearerCache`). `placement_client` is seeded with only
  `placement` and `offline_access`, and `allow_idtoken = 0`.
- `POST /api/v1/admin/oauth2/clients` (`handleAdminCreateClient`) creates
  a confidential or public client with any grant types, response types
  and redirect URIs, and scopes from `supportedClientScopes`; the secret
  is shown once. `PATCH /api/v1/admin/oauth2/clients/{id}` can turn
  `idtoken_allowed` off. `htcondor:idtoken`, held by every client unless
  an admin turns it off, makes a grant's access tokens HTCondor IDTOKENs
  when it is requested.
- `POST /oauth2/revoke` (RFC 7009) and `POST /oauth2/introspect`
  (RFC 7662) are served; both authenticate the caller.
- Revocation oracles (`oauth2_oracles.go`, `schedd-userrec` on by
  default) run at refresh, token exchange and credential renewal, not at
  consent or code exchange. A disabled user can therefore complete a
  code exchange; the relying party checks the account itself.
- `Session.AuthTime` records when the user signed in and consented.

## The client

An administrator registers htcondor-iri once, with the existing API:

```json
POST /api/v1/admin/oauth2/clients
{"name": "htcondor-iri",
 "notes": "IRI Facility API login; identity only",
 "redirect_uris": ["https://iri.example.edu/login/callback"],
 "grant_types": ["authorization_code"],
 "response_types": ["code"],
 "scopes": ["htcondor:whoami"]}
```

then `PATCH /api/v1/admin/oauth2/clients/{id}` with
`{"idtoken_allowed": false}`. The secret goes in htcondor-iri's
`IRI_WEB_CLIENT_SECRET_FILE`.

- No `refresh_token` grant: htcondor-iri uses the access token once, at
  login, and keeps nothing.
- Confidential, with PKCE (S256) on top; htcondor-iri already sends
  both.
- The consent page is shown as for any client (open question 2).

Until the scope below exists, the same registration with
`"scopes": ["openid"]` works with no code change: whoami answers for an
`openid`-only grant, and `requireCondorScope` refuses it everywhere
HTCondor data is reached. The new scope is what makes the token good for
whoami and nothing else.

## The `htcondor:whoami` scope

One scope, handled the way `placement` is:

- `supportedClientScopes` gains `htcondor:whoami`, so the admin API (and
  dynamic registration) can register a client for it.
  `getScopesForGroups` grants it to every signed-in user who is asked.
  It is not advertised in the discovery documents.
- Consent text: "Tell this application your account name on this access
  point." It is rendered with the sign-in scopes, as a fixed line.
- A grant whose scopes are all within `{htcondor:whoami, openid}` is a
  whoami grant. A gate beside `placementBearerGate` (same cache, keyed by
  the token's hash) refuses such a bearer with `403` on every route but
  `GET /api/v1/whoami`. The MCP endpoint is behind the same gate.
- Asking for `htcondor:whoami` together with any other scope except
  `openid` is refused at the authorization endpoint
  (`invalid_scope`), as `placementScopeMixError` does for `placement`.
  A whoami grant is never widened by the admin scope editor.
- whoami answers a whoami grant from introspection alone: `user` is
  `extractUsernameFromToken` of the grant, and nothing is minted, no
  schedd is contacted, and no assignment is looked up. The response is
  the existing shape with `authenticated` and `user`.
- A placement-only session has no `Username`; its grant names nobody and
  whoami answers `{"authenticated": false}`.

What changes in the code, in full: one scope constant and its consent
text, the gate (a generalisation of `placementBearerGate` to a table of
confined scopes and their allowed routes), the mix check, and the
short-circuit in `handleWhoAmI`. Retiring htcondor-iri leaves a scope
nobody requests.

## The login, from htcondor-api's side

1. `GET /oauth2/authorize?response_type=code&client_id=...&scope=htcondor:whoami&state=...&code_challenge=...&code_challenge_method=S256&redirect_uri=https://iri.example.edu/login/callback`.
   The user signs in to htcondor-api as usual (its SSO, local
   strategies or placementd mapping) and approves.
2. htcondor-iri redeems the code at `POST /oauth2/token` with its client
   secret and verifier, and receives an opaque access token (no refresh
   token).
3. `GET /api/v1/whoami` with that bearer answers
   `{"authenticated": true, "user": "alice"}`.
4. htcondor-iri revokes the access token (`POST /oauth2/revoke`).

htcondor-api asserts only that the person who just signed in is the
account in `user`. Whether that account may act, whether its name is
acceptable to htcondor-iri, and which external identities it holds, are
htcondor-iri's decisions against the account directory
([AP_SCIM.md](AP_SCIM.md)).

`POST /oauth2/introspect` with the client's credentials would give the
same subject; whoami is used because it applies the username claim and
the validation rules every other route applies.

## Suspension

A suspended user is one whose schedd user record is disabled
(`condor_qusers -disable`, or a SCIM `active: false`). htcondor-iri reads
the record itself, through the directory described in
[AP_SCIM.md](AP_SCIM.md), at login and on every request after it.
htcondor-api needs no change for htcondor-iri's sake: the login token is
used once, within seconds, and revoked.

What htcondor-api itself does when a user is disabled (its own grants,
sessions and cached bearers) is unchanged by this note; it is listed as
an open question in [AP_SCIM.md](AP_SCIM.md).

## Trust

| Party | Trusted to assert | Bounded by |
|---|---|---|
| htcondor-api | The account its signed-in user holds, to a client registered for `htcondor:whoami` | The client registration; the token's confinement to whoami; htcondor-iri's own name, reserved-account and directory checks |
| htcondor-iri (the client) | Nothing at htcondor-api; it may ask whoami with a token its user approved | `htcondor:whoami` only; no refresh token |

- The access token is opaque, bound to htcondor-iri's client, lives for
  the provider's access-token lifetime at most, and is revoked after the
  one whoami call. Held by anyone, it answers whoami and nothing else.
- The code is bound to the client, the redirect URI and the PKCE
  verifier, as for every client.
- htcondor-api never sees external identities in this design.

## Implementation plan

1. Document the registration (`openid` today) in the operator docs for
   htcondor-iri deployments. No code.
2. `htcondor:whoami`: the scope, its consent text, the confined-scope
   gate, the mix check, the whoami short-circuit.
   Tests: a whoami grant answers whoami; is refused on `/api/v1/jobs`,
   `/api/v1/templates`, `/api/v1/ssh/certificate`, `/mcp` and the
   placement routes; `htcondor:whoami mcp:read` is refused at authorize;
   the admin scope editor cannot widen it; a placement-only session's
   grant answers `authenticated: false`; whoami contacts no schedd for
   it.

## Open questions

1. Scope name: `htcondor:whoami` (proposed, after `htcondor:idtoken`) or
   something more general such as `htcondor:identity`?
2. Should a client an administrator created for whoami skip the consent
   page? It would need a per-client flag that does not exist today;
   proposed: no, keep consent.
3. Should a whoami grant also carry `auth_time` (from `Session.AuthTime`)
   in the whoami answer, so a relying party can demand a recent sign-in?
   htcondor-iri does not need it for login, since it ran the flow itself
   seconds earlier.
4. Should whoami refuse (answer `authenticated: false`) for a user whose
   record is disabled, so a relying party that skips its own check is
   still covered? It would add a schedd query to whoami for these
   grants.
