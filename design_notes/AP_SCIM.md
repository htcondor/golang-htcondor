# SCIM for the access point: users and projects

## Status

Design only; nothing here is built.

An access point's users and projects are kept today as schedd records
(`condor_qusers`) and, where a `condor_placementd` runs, in the
placementd's directory. htcondor-api changes them through endpoints of
its own (`/api/v1/placement/records/...`, `/api/v1/placement/admin/...`),
and every new consumer (htcondor-iri, a site's identity system) would
otherwise get another set.

This note makes SCIM 2.0 (RFC 7643, RFC 7644) the AP's provisioning and
directory interface:

- a standalone SCIM component in golang-htcondor, mounted by
  htcondor-api or run on its own;
- a **façade** over the schedd and placementd records, with no state of
  its own, so `condor_qusers -disable` and SCIM always agree;
- a first subset: discovery, Users (active/inactive) and Groups
  (projects and their members);
- the record CRUD moves to SCIM; placement decisions stay with the
  placementd;
- the ad-hoc record endpoints retire.

Consumers: a site's provisioning system (COmanage and the like) pushes
users and projects; htcondor-iri reads them
([its note](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/identity-linking.md),
setting `IRI_ACCOUNT_DIRECTORY = scim`); htcondor-api's own admin pages
use the same code.

Examples use `https://ap.example.edu` for htcondor-api.

## What exists today

Verified in the code at the time of writing.

### Schedd records (HTCondor)

- Two kinds, both in the job queue: owner records keyed by `User`
  (`alice@example.edu`) and project records keyed by `Name`.
  `QUERY_USERREC_ADS` reads them (`TargetType` `Owner`, `Project`, or
  both), with a constraint and a projection.
- `ENABLE_USERREC` enables an existing record, or creates it when the
  command ad sets `_userrec_opt_create` (owner) or
  `_userrec_opt_create_project` (project); with `_userrec_opt_update` it
  also merges the ad's attributes. `DISABLE_USERREC` clears `Enabled`
  and sets `DisableReason`. `EDIT_USERREC` merges arbitrary attributes
  into the record, except the key, `Enabled`, the live counters and a
  few reserved names (`UpdateUserRecAttributes`). `DELETE_USERREC`
  destroys an owner record, or disables it when jobs still refer to it;
  a project in use is refused (`SC_ERR_OBJECT_IN_USE`). All but the
  query are ADMINISTRATOR commands. `condor_qusers` drives all of them.
- A record with no `Enabled` is enabled. The schedd refuses a disabled
  user's `NewCluster` and nothing else: reads, edits, holds and removes
  still work, and running jobs keep running.
- The schedd creates an owner record at a user's first submit. Records
  carry no membership: nothing in a record says which projects an owner
  belongs to.

### The placementd

- At login (`PLACEMENT_USER_LOGIN`) it queries the schedd for the user's
  and the project's records, refuses a token when either is disabled
  (error 12, `PlacementErrSchedd`), and creates the records when they
  are missing. It talks to one schedd (`DCSchedd::locate`, the local
  one).
- From `PlacementdApiVersion` 2 it keeps a directory with
  `PLACEMENT_QUERY` and `PLACEMENT_EDIT` (golang-htcondor
  `placementd_edit.go`): identities (an IdP-derived name mapped to one
  account), accounts (`Authorizations`, `Projects`, `DefaultProject`),
  projects (`Name`, `Description`, and the accounts granted them) and
  authorizations. Every entity has a uuid, a `Version` usable as
  `ExpectedVersion`, a `Source` (`mapfile` or `internal`) and a history.
  An edit is an atomic batch.

### golang-htcondor and htcondor-api

- `userrec.go`: `QueryUserRecords`, `QueryProjectRecords`,
  `GetUserRecord`, `EnableUserRecord`, `DisableUserRecord`. There is no
  wrapper for create, `EDIT_USERREC` or `DELETE_USERREC`.
- `/api/v1/placement/records/{accounts|projects}/{name}[/suspend|/unsuspend]`
  (`handlers_placement_records.go`, admin-gated): reads one record with
  its counters and members, and calls `DisableUserRecord` or
  `EnableUserRecord` with the daemon credential, auditing
  `app.placement.record`. Only names the placementd knows are served.
  In multi-AP mode it answers `503`: `placementRecords()` returns nil
  there.
- `/api/v1/placement/admin/{identities,accounts,projects,authorizations}`
  plus `batch`, `adopt`, `adopt-all`, `history` and `mapfile-status`
  (`handlers_placement_admin.go`, admin-gated, API version 2): CRUD over
  the placementd directory.
- Multi-AP mode (`MULTI_AP_DESIGN.md`) keeps the AP set in
  `webapi/apregistry`. The user-record revocation oracle already asks
  every trusted, present member (`multiAPOracle`) and treats a user as
  revoked only when every member that answered says so.
- API keys (`apikey_store.go`) are admin-minted with a closed scope set
  (`validScopes`). Endpoint scopes such as `metrics` name one endpoint
  and carry no identity; only `condor:/*` scopes let a key act as its
  creator.

## Why SCIM

- One standard interface for the identity systems sites already run.
  COmanage, Keycloak-based registries and commercial IdPs provision
  SCIM; none of them speak `condor_qusers` or the placementd's edit
  batches.
- One directory for every consumer, read the same way: htcondor-iri's
  suspension check, htcondor-api's admin pages, a site's audit.
- The alternative, a projects API, a suspension API and a placementd
  CRUD API each shaped for its first caller, is what exists now.

## The component

### Shape

- Package `webapi/scim`: an `http.Handler` serving SCIM under a base
  path, over a `Directory` interface with three implementations:
  - `scheddDirectory`: one schedd's records, with the calls above plus
    new `CreateUserRecord`, `EditUserRecord` and `CreateProjectRecord`
    wrappers in `userrec.go`;
  - `placementDirectory`: a `scheddDirectory` plus a placementd at API
    version 2, for membership and project metadata;
  - `multiAPDirectory`: fans out to every trusted member of the AP set.
- Package `webapi/scim/scimclient`: a small client for the subset (get
  by id, filter, patch `active`), used by htcondor-iri and tests.
- **Mounted by htcondor-api** at `/scim/v2/` when `HTTP_API_SCIM_ENABLE`
  is true, using its schedd, placementd and AP registry.
- **Standalone**: `htcondor-scim`, a small daemon built from the same
  package, for an AP without htcondor-api. It runs under
  `condor_master` with a credential the schedd accepts at
  ADMINISTRATOR, and authenticates clients with bearer secrets from a
  file.

### A façade, with no state

Every read is a record query; every write is a record command. The
component keeps nothing between requests: no user table, no cache, no
mapping of SCIM ids. What SCIM needs to remember is written into the
records themselves:

| SCIM needs | Kept as |
|---|---|
| `externalId` | owner record attribute `ScimExternalId` (`EDIT_USERREC`) |
| A deleted user (404 from then on) | owner record attribute `ScimDeleted = true`, with the record disabled |
| A group's description | placementd project `Description` |
| Membership | placementd account `Projects` |

So `condor_qusers -disable alice -reason "..."` is `active: false` on the
next `GET`, `condor_qusers -enable alice` is `active: true`, and a SCIM
`PATCH` is visible to `condor_qusers` at once. There is nothing to
resynchronise.

## Resources

### Users

A SCIM User is an owner record.

| SCIM | Record | Notes |
|---|---|---|
| `id` | `User` without `@<domain>` | The account name. Stable while the account is; see open question 1 |
| `userName` | the same | Immutable here: a change is `400 mutability` |
| `active` | `Enabled` | Absent `Enabled` is `true` |
| `externalId` | `ScimExternalId` | Set by the client; filterable |
| `groups` | placementd account `Projects` | Read-only; absent without a placementd |
| `meta.resourceType`, `meta.location` | | `meta.created`, `meta.lastModified` and `meta.version` are omitted |
| extension `disableReason` | `DisableReason` | Written with `active: false`; cleared on enable |
| extension `aps` | per-AP `Enabled` and `DisableReason` | Read-only; multi-AP only |

`<domain>` is `HTTP_API_SCIM_UID_DOMAIN` (default `UID_DOMAIN`). Records
in other domains are not served.

Other core attributes (`name`, `displayName`, `emails`, ...) are
accepted in a request and not stored; the Schemas document does not list
them, so a client can see they are not kept. A site that wants them kept
can say so (open question 4).

The extension schema is
`urn:htcondor:params:scim:schemas:extension:access-point:2.0:User`:

```json
{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User",
             "urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"],
 "id": "alice",
 "userName": "alice",
 "active": false,
 "externalId": "comanage:1234",
 "groups": [{"value": "physics-lab", "display": "physics-lab"}],
 "urn:htcondor:params:scim:schemas:extension:access-point:2.0:User": {
   "disableReason": "Account review, ticket 5678"},
 "meta": {"resourceType": "User",
          "location": "https://ap.example.edu/scim/v2/Users/alice"}}
```

### Groups

A SCIM Group is a project: a placementd project and the schedd project
record of the same name. Groups are served only with a placementd at API
version 2 (`ResourceTypes` omits Group otherwise): without one, nothing
records who belongs to a project.

| SCIM | Source | Notes |
|---|---|---|
| `id`, `displayName` | project `Name` | Immutable here |
| `members` | the accounts whose `Projects` hold it | `value` is the User `id`; `type` is `User` |
| `externalId` | not kept | Accepted and dropped; see open question 5 |
| extension `description` | placementd `Description` | |
| extension `enabled`, `disableReason` | schedd project record | Read-write: a disabled project refuses jobs that name it |

## Discovery

- `GET /scim/v2/ServiceProviderConfig`: `patch.supported: true`,
  `bulk.supported: false`, `filter.supported: true` with `maxResults`
  (`HTTP_API_SCIM_MAX_RESULTS`, default 200), `changePassword`, `sort`
  and `etag` `false`, and `authenticationSchemes` naming the bearer
  scheme. Its `documentationUri` names the subset below.
- `GET /scim/v2/ResourceTypes`: `User` with the extension (required:
  false), and `Group` only where Groups are served.
- `GET /scim/v2/Schemas`: the core User and Group schemas reduced to the
  attributes the subset keeps, with this server's mutability
  (`userName` and the Group `displayName` immutable, `groups` read-only),
  and the two extensions.

A conformance tool reading these documents tests what is claimed and no
more.

## Operations

| Request | Behaviour |
|---|---|
| `GET /Users/{id}` | The record, or `404` (no record, or `ScimDeleted`) |
| `GET /Users?filter=userName eq "alice"` | `QUERY_USERREC_ADS` with `User == "alice@<domain>"` |
| `GET /Users?filter=externalId eq "x"` | constraint on `ScimExternalId` |
| `GET /Users?filter=active eq false` | constraint `Enabled == false`; one query for every disabled user |
| `GET /Users` | every record, paged with `startIndex` and `count` |
| `POST /Users` | Creates the owner record (`ENABLE_USERREC` with create) with `Enabled` from `active` (default `true`), `ScimExternalId`, and, with a placementd, an account of the same name with no grants. A record that exists is `409 uniqueness`; one marked `ScimDeleted` is taken back: the marker is cleared and the request's values applied |
| `PUT /Users/{id}` | Sets `active`, `externalId` and the extension's `disableReason` to the request's values; other attributes as for POST |
| `PATCH /Users/{id}` | `replace`/`add` on `active`, `externalId`, the extension's `disableReason`; `remove` on `externalId` |
| `DELETE /Users/{id}` | Deactivates: `DISABLE_USERREC` (reason `Deleted by SCIM provisioning`, or the extension's if set) and `ScimDeleted = true`. From then on the user is `404`, as RFC 7644 section 3.6 requires. Jobs and history keep their owner; `condor_qusers -delete` remains the administrator's |
| `GET /Groups/{id}`, `GET /Groups?filter=displayName eq "x"`, `GET /Groups` | The project with its members |
| `POST /Groups` | Creates the placementd project and the schedd project record (`_userrec_opt_create_project`), then adds `members` |
| `PATCH /Groups/{id}` | `add`/`remove` on `members` (edits each account's `Projects`, using `ExpectedVersion` and retrying a version mismatch); `replace` on the extension's `description`, `enabled`, `disableReason` |
| `PUT /Groups/{id}` | Replaces `members` and the extension's attributes |
| `DELETE /Groups/{id}` | Removes the project from every account and deletes the placementd project (`Cascade`), then disables the schedd project record (the schedd refuses to delete one in use) |
| `/Bulk`, `/Me`, `/.search`, `sortBy`, `attributes`/`excludedAttributes` | `501` for Bulk, `/Me` and `.search`; the parameters are ignored |

Filters are the forms above only: one `eq` on `userName`, `externalId`,
`active` or (Groups) `displayName`. Anything else is
`400 invalidFilter`. The filter becomes a ClassAd constraint with `==`,
which ignores case, so the Schemas document marks `userName` and
`externalId` `caseExact: false`.

## Lifecycle and placement

SCIM takes over the records' lifecycle; the placementd keeps deciding
placement.

| Moves to SCIM | Stays with the placementd (and htcondor-api's placement pages) |
|---|---|
| Creating a user record and its placementd account | Identities: which IdP login maps to which account |
| Suspend and unsuspend (`active`) | Authorizations and which are requestable at login |
| Creating and deleting projects; enabling and disabling a project | Login tokens (`PLACEMENT_USER_LOGIN`), `DefaultProject` |
| Project membership (account `Projects`) | AP assignment (`apassign`), OCUs and reservations |
| `externalId` | Access requests, the mapfile and `adopt` |

The placementd reads the same records: it refuses a login token to a
disabled user or project, so `active: false` stops new placement tokens
with no change to the placementd.

A placementd account whose `Source` is `mapfile` cannot be edited
(`PlacementErrOwnedBySource`): a membership change on it answers
`409` with `scimType: mutability` and says the mapfile owns it. Adopting
is an administrator's decision, not SCIM's.

## Multi-AP

The component sits where htcondor-api already manages several APs: next
to the placementd and the AP registry, in one htcondor-api fronting the
set. One push reaches every AP.

- Writes go to every trusted, present member's schedd, in parallel
  (bounded as `multiAPOracle` is). A write succeeds when every member
  applied it. When some did not, the answer is `503` with a SCIM error
  whose `detail` names the members that failed; the members that applied
  it keep it. Every write is idempotent (it sets a state), so the client
  retrying converges.
- Placementd writes go to the placementd htcondor-api is configured with
  (`HTTP_API_PLACEMENTD_NAME`); whether a multi-AP site runs one
  placementd or one per AP is open question 6.
- Reads ask every member. `active` is `true` when the user is enabled on
  any member that answered, matching the revocation oracle: a user
  disabled on one AP of fifty can still act on the other forty-nine. The
  extension's `aps` lists each member's `Enabled` and `DisableReason`,
  so a client or htcondor-iri can read one AP's state. A provisioning
  client that re-sends its intended state on a schedule repairs a member
  that missed a deactivation.
- A member added to the set later has only the records it already had.
  Nothing in the component copies records to it (it keeps no state to
  copy from); the provisioning client's next full push does.

## Authentication and authorization

- htcondor-api: a bearer **service API key** with the new endpoint
  scope `scim:read` (GETs) or `scim:write` (everything), added to
  `validScopes`. Like `metrics`, they name an endpoint and carry no
  identity: such a key cannot act as its creator anywhere else.
- **Admin check on use:** the key's creator must be an administrator
  (the `requireAdmin` decision) at every request, not only when the key
  was minted. Removing someone from the admin group stops their keys.
- htcondor-iri gets a `scim:read` key; a provisioning system a
  `scim:write` key.
- `htcondor-scim` standalone: `HTCONDOR_SCIM_CLIENTS_FILE` lists client
  names with the SHA-256 of their secret and `read` or `write`; reread
  when it changes; must not be readable by others.
- Toward the schedd and the placementd, the component uses the daemon's
  credential (`WithDaemonCredential`), as the record views do today.
- Browser sessions and OAuth2 grants are not accepted on `/scim/v2/`.
  The admin pages call the `Directory` code directly.

## Audit

- One journal event per write: `app.scim.user` or `app.scim.group`, with
  `Op` (`create`, `replace`, `activate`, `deactivate`, `delete`,
  `member_add`, `member_remove`, `retake`), the target, the
  `DisableReason` where there is one, the API key id and its creator,
  and in multi-AP mode each member's result. Refused writes are audited
  with the SCIM error.
- The placementd's own history records each batch with
  `ChangeComment = "scim <key id>"`.
- Reads are logged as requests (`app.api.request`), not audited
  individually.

## Concurrency, idempotency, ETags

- ETags are not supported in the subset (`etag.supported: false`): the
  schedd records have no version to derive one from.
- Every write sets state, so repeating one is harmless. `POST` of an
  existing user is `409 uniqueness`, after which a client looks the user
  up by `userName` or `externalId`; a retried `POST` whose first attempt
  succeeded is detected that way.
- Membership edits are read-modify-write of each account's `Projects`
  under the placementd's `ExpectedVersion`; a mismatch is retried up to
  three times, then answered `409`.
- `If-Match` is ignored; `Idempotency-Key` is not used on SCIM routes.

## Errors

SCIM error responses (`urn:ietf:params:scim:api:messages:2.0:Error`),
`application/scim+json`:

| Cause | Status, `scimType` |
|---|---|
| No such user or group, or a deleted user | `404` |
| User or project already exists | `409 uniqueness` |
| Change to `userName`, `id`, a group's name, or a mapfile-owned account | `400 mutability` / `409 mutability` |
| Unsupported filter | `400 invalidFilter` |
| Bad value, unknown PATCH path | `400 invalidValue` / `400 invalidPath` |
| More results than `maxResults` without paging | `400 tooMany` |
| Membership version conflict after retries | `409` |
| Bulk, `/Me`, `.search` | `501` |
| Schedd or placementd unreachable; multi-AP partial write | `503`, `Retry-After: 30` |
| Missing or wrong credential; not an admin | `401`; `403` |

The schedd's `ErrorString` and the placementd's error name go into
`detail`.

## Retiring the ad-hoc endpoints

1. Ship SCIM. The admin record and project pages switch to the
   `Directory` code, so they and SCIM behave the same.
2. Mark as deprecated (OpenAPI `deprecated`, a `Deprecation` header and
   a log line per use): `POST /api/v1/placement/records/.../suspend` and
   `.../unsuspend`; `POST`, `PATCH` and `DELETE` on
   `/api/v1/placement/admin/projects`; and `PATCH` of `projects` on
   `/api/v1/placement/admin/accounts`.
3. After a release in which no request reached them, remove them. The
   read views stay. Identities, authorizations, `batch`, `adopt` and
   `history` are placement's own and stay.

## Testing

- Go unit tests against fake record and placementd clients (the
  `placementRecordClient` pattern): each mapping, each filter, PATCH
  paths, DELETE then 404 then POST taking the user back, mapfile-owned
  accounts, version-mismatch retries, error mapping.
- Integration tests with the test harness's schedd: `condor_qusers
  -disable` then `GET` shows `active: false` and the reason; `PATCH
  active false` then a submit is refused (`NewCluster`); `POST` then
  `condor_qusers` lists the record; DELETE keeps the record disabled.
- An open-source conformance suite run in CI against a test server, for
  the subset its discovery documents claim. Candidates: `scim2-tester`
  (the python-scim project, which drives a server from its
  ServiceProviderConfig, ResourceTypes and Schemas), WSO2's
  `scim2-compliance-test-suite`, and `scim2-compliance-test-utility`
  (suvera). License and maintenance to be checked before choosing.
- A COmanage-style push, scripted: read the discovery documents; look
  up by `userName` and by `externalId`; `POST` a user; `PATCH active
  false` with a reason; `PUT` the full user; `DELETE`; `POST` again;
  create a group, add and remove members, delete it. Interleave
  `condor_qusers -disable` and `-enable` between steps and check each
  `GET` reflects them.
- Multi-AP: three fake members, one down: a write answers `503` naming
  it, a retry after it returns succeeds; `aps` shows each member.
- htcondor-iri's differential test (its note) compares its `schedd` and
  `scim` directory answers over the same records.

## Implementation plan

1. `userrec.go`: create, edit and delete wrappers.
2. `webapi/scim` with `scheddDirectory`: discovery, Users, the error
   model, API-key scopes and the admin check, audit. Mounted behind
   `HTTP_API_SCIM_ENABLE`. `scimclient`.
3. `placementDirectory`: Groups, `groups` on Users, accounts created
   with users.
4. `multiAPDirectory`.
5. Admin pages on the `Directory` code; deprecations.
6. `htcondor-scim` standalone daemon.
7. Removal of the deprecated routes.

### Knobs

| Knob | Default | Meaning |
|---|---|---|
| `HTTP_API_SCIM_ENABLE` | `false` | Serve `/scim/v2/` |
| `HTTP_API_SCIM_UID_DOMAIN` | `$(UID_DOMAIN)` | The domain stripped from `User` to make `userName` |
| `HTTP_API_SCIM_MAX_RESULTS` | `200` | Largest page; `maxResults` in ServiceProviderConfig |
| `HTTP_API_SCIM_GROUPS` | `auto` | Serve Groups: `auto` (with a placementd at API version 2), `false` |
| `HTCONDOR_SCIM_CLIENTS_FILE` | | Standalone only: client names, secret hashes, `read`/`write` |

## Open questions

1. `id` is the account name, so a removed account's name, reused, is the
   same SCIM resource. Keep that, or give records a stable uuid
   (`ScimId`, written at creation) and make the name only `userName`?
2. Should `DELETE` stay a deactivation (proposed), or delete the record
   when no job refers to it, as `condor_qusers -delete` does?
3. What should htcondor-api do itself when a user becomes inactive:
   nothing beyond today's refresh-time oracle (proposed for the subset),
   or revoke the user's grants, end their sessions and evict their
   cached bearers, as an earlier draft of `IRI_IDENTITY.md` described?
4. Keep `displayName`, `name` and `emails` as record attributes, for
   administrators and notifications?
5. Groups without a placementd: is an owner-record attribute holding the
   user's projects worth adding, given that a schedd submit requirement
   cannot read it today and the site's `CLASSAD_USER_MAPFILE` is what
   enforces `ProjectName`?
6. Multi-AP: one placementd for the set or one per AP? With one per AP,
   membership writes fan out like record writes.
7. Should placementd identities be provisionable through SCIM (an
   extension listing them), or stay with the placementd's own pages and
   mapfile? htcondor-iri's linked identities are a separate list kept in
   htcondor-iri (its note); the two describe different things (a
   sanitised IdP name versus an issuer and subject).
8. `active` across APs: enabled on any member (proposed, as the oracle
   reads it), or on every member?
9. Should a `scim:write` key be limited to a set of projects (a
   delegated provisioning client for one collaboration)?
