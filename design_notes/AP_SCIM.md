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
- a **façade** over the schedd and placementd records, with no directory
  state of its own, so `condor_qusers -disable` and SCIM always agree;
- reads served from the htcondordb mirror of those records when it is
  fresh, and from the schedd and placementd otherwise; writes always go
  to the schedd and placementd;
- a first subset: discovery, Users (active/inactive) and Groups
  (projects and their members), standard SCIM filters, strong ETags,
  and one HTCondor extension, a raw ClassAd `constraint=` for
  administrators;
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
- A record with no `Enabled` is enabled. The schedd writes `Enabled` as
  an integer, `1` or `0`. The schedd refuses a disabled user's
  `NewCluster` and nothing else: reads, edits, holds and removes still
  work, and running jobs keep running.
- The schedd creates an owner record at a user's first submit. Records
  carry no membership: nothing in a record says which projects an owner
  belongs to.
- No command is conditional: none takes an expected version or a
  precondition, and records carry no version.
- `QUERY_USERREC_ADS` adds the live counters and daily statistics
  (`Num*`, `Jobs*`, `HourlyStats*`) from memory at query time; they are
  not stored in the record.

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

### The htcondordb mirror

From htcondordb (`cmd/htcondordb/scheddsync_manager.go`,
`scheddsync/jobsync.go`, `syncstatus/`, `docs/federation.md`):

- Schedd sync's job_queue.log tailer maintains `jobQueueTables`, which
  include `users`. Every key `0.N` with `N > 0` routes there
  (`isUserKey`). The schedd keeps owner and project records in that one
  namespace (`USERRECID_qkey1`), so **both owner records and schedd
  project records are mirrored**, in the same table. A row's `MyType`
  (`Owner` or `Project`, from the log's NewClassAd line) tells them
  apart.
- A row carries what the schedd writes to job_queue.log. Owner records:
  `User`, `Owner`, `OsUser` (and `NTDomain` on Windows), `Enabled`,
  `DisableReason`, the `SCHEDD_USER_DEFAULT_PROPERTIES` defaults, and
  every attribute `EDIT_USERREC` merged in (so `ScimExternalId` and
  `ScimDeleted` below would be mirrored). Project records: `Name`,
  `Enabled`, `DisableReason`, the `SCHEDD_PROJECTREC_DEFAULT_PROPERTIES`
  defaults and edited attributes. The live counters and daily statistics
  are not in the log and so not in the mirror.
- `users` has no index configured (the index set is for `jobs`); it is
  read by scan, which is cheap at the size of an AP's user list.
- **Nothing in htcondordb reads the placementd**: there is no table and
  no sync source for it. Placementd accounts, projects (descriptions,
  membership), identities and authorizations exist only in the
  placementd.
- Freshness: schedd sync rewrites one row in the `syncstatus` table (key
  `status`) every `HTCONDORDB_SYNCSTATUS_INTERVAL` seconds (default 5).
  It carries `HeartbeatSeq` (increases by one per row, across restarts),
  `HeartbeatIntervalSeconds`, `JobQueueCaughtUp`, and
  `JobQueueLagSeconds`, an upper bound on how old the newest job_queue.log
  state the mirror holds is; it is absent while the lag is unknown.
  `HeartbeatTime` is the mirror host's clock and is informational: a
  reader on another host must not subtract it from its own clock. The
  mirror's collector ad carries the same JobQueue fields, and
  htcondor-api's `dbmirror.JobsDecision` already gates job reads on them
  (caught up, and at most 60 s behind).
- No per-row version: the store's commit sequence is per shard, used
  for MVCC and watch cursors, and is not an attribute a reader gets back;
  a cursor is per shard and per watch epoch, and a resync rewrites rows.
  Nothing in a `users` row changes exactly when its content does.
- Federation: a hub fans in `jobs`, `history` and `syncstatus` by
  default, and `epoch_history` and `job_metrics` on request
  (`HTCONDORDB_FEDERATE_TABLES`). `users`, with `clusters`, `jobsets`
  and `header`, is a spoke-internal table and **is not replicated to a
  hub today**. The hub reports each AP's freshness in
  `federation_sources` (`State`, `StalenessSeconds`).
- Access control: every READ session reads every table today. The
  table-privileges and row-level-security design
  ([htcondordb#520](https://github.com/htcondor/htcondordb/pull/520),
  `docs/design/table-acl.md`) adds per-table `SELECT` grants, ClassAd
  row policies, and (its phase 2) a service acting for a user, whose
  privileges and policies then apply. Its rules for a policy expression
  (§5.6): pure and deterministic built-ins only; no `time()` or other
  clock or random functions, no `eval()`, no stored or configured user
  functions, no references outside the row (`TARGET.`, `parent`), no
  subqueries, at most 4 KiB.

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
  creator. The `anyuser:*` entitlements are re-verified on use for an
  ordinary key (`verifyEntitlement`: live group membership where groups
  come from the system, else a staleness window and the revocation
  oracles) and held for the key's life on a service key.
- OAuth2 scope advertisement: `advertisedScopes()` returns
  `oauth2AdvertisedScopes` (less `mcp:*` where MCP is off, less
  `mcp:write` where MCP is read-only), and is the `scopes_supported` of
  both the authorization-server metadata and the protected-resource
  metadata. The `/idp/` metadata lists only `openid`, `profile` and
  `email`. What a registered client may request is a separate list,
  `supportedClientScopes`; `placement` and `htcondor:idtoken` are
  requestable there and not advertised. A CIMD client's requestable set
  (`cimdClientScopes`) is the advertised, deprecated and superseded
  scopes, so a scope that is not advertised is not requestable by one.
  `getScopesForGroups` decides what is granted; its default branch
  grants an unrecognised scope unconditionally.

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
    wrappers in `userrec.go`, and that schedd's htcondordb mirror for
    reads;
  - `placementDirectory`: a `scheddDirectory` plus a placementd at API
    version 2, for membership and project metadata;
  - `multiAPDirectory`: fans out to every trusted member of the AP set.
- Package `webapi/scim/scimclient`: a small client for the subset (get
  by id, filter, patch `active`), used by htcondor-iri and tests.
- **Mounted by htcondor-api** at `/scim/v2/` when `HTTP_API_SCIM_ENABLE`
  is true, using its schedd, mirror, placementd and AP registry.
- **Standalone**: `htcondor-scim`, a small daemon built from the same
  package, for an AP without htcondor-api. It runs under
  `condor_master` with a credential the schedd accepts at
  ADMINISTRATOR, and authenticates clients with bearer secrets from a
  file.

### A façade, with no directory state

Every read is a record query, against the mirror or the source; every
write is a record command against the source. The component keeps no
user table, no cache of records and no mapping of SCIM ids. The one
thing it holds between requests is its observation of the mirror's
heartbeat (below), which says how far to trust the mirror, not what any
record says. What SCIM needs to remember is written into the records
themselves:

| SCIM needs | Kept as |
|---|---|
| `externalId` | owner record attribute `ScimExternalId` (`EDIT_USERREC`) |
| A deleted user (404 from then on) | owner record attribute `ScimDeleted = true`, with the record disabled |
| A group's description | placementd project `Description` |
| Membership | placementd account `Projects` |

So `condor_qusers -disable alice -reason "..."` is `active: false` on the
next authoritative `GET` (and on a mirror-served one once the mirror has
read the change), `condor_qusers -enable alice` is `active: true`, and a
SCIM `PATCH` is visible to `condor_qusers` at once. There is nothing to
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
| `meta.resourceType`, `meta.location` | | |
| `meta.version` | | The strong ETag (see ETags); `meta.created` and `meta.lastModified` are omitted |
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
          "location": "https://ap.example.edu/scim/v2/Users/alice",
          "version": "\"q0Zb1d0mJ7Q4xJmKc1pGkw\""}}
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
| `meta.version` | | The strong ETag |
| extension `description` | placementd `Description` | |
| extension `enabled`, `disableReason` | schedd project record | Read-write: a disabled project refuses jobs that name it |

## Discovery

- `GET /scim/v2/ServiceProviderConfig`: `patch.supported: true`,
  `bulk.supported: false`, `filter.supported: true` with `maxResults`
  (`HTTP_API_SCIM_MAX_RESULTS`, default 200), `etag.supported: true`,
  `changePassword` and `sort` `false`, and `authenticationSchemes`
  naming the bearer scheme. Its `documentationUri` names the subset
  below, including the filter attributes and the `constraint`
  extension.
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
| `GET /Users/{id}` | The record, or `404` (no record, or `ScimDeleted`). `If-None-Match` with the current ETag answers `304` |
| `GET /Users?filter=...` | The filter (below) as a ClassAd constraint, against the mirror or the schedd |
| `GET /Users?constraint=...` | HTCondor extension, administrators only (below); may be combined with `filter` |
| `GET /Users` | every record, paged with `startIndex` and `count` |
| `POST /Users` | Creates the owner record (`ENABLE_USERREC` with create) with `Enabled` from `active` (default `true`), `ScimExternalId`, and, with a placementd, an account of the same name with no grants. A record that exists is `409 uniqueness`; one marked `ScimDeleted` is taken back: the marker is cleared and the request's values applied |
| `PUT /Users/{id}` | Sets `active`, `externalId` and the extension's `disableReason` to the request's values; other attributes as for POST. Conditional with `If-Match` |
| `PATCH /Users/{id}` | `replace`/`add` on `active`, `externalId`, the extension's `disableReason`; `remove` on `externalId`. Conditional with `If-Match` |
| `DELETE /Users/{id}` | Deactivates: `DISABLE_USERREC` (reason `Deleted by SCIM provisioning`, or the extension's if set) and `ScimDeleted = true`. From then on the user is `404`, as RFC 7644 section 3.6 requires. Jobs and history keep their owner; `condor_qusers -delete` remains the administrator's. Conditional with `If-Match` |
| `GET /Groups/{id}`, `GET /Groups?filter=...`, `GET /Groups?constraint=...`, `GET /Groups` | The project with its members |
| `POST /Groups` | Creates the placementd project and the schedd project record (`_userrec_opt_create_project`), then adds `members`. A schedd project record that exists and is disabled is `409 uniqueness`, never re-enabled; an enabled one is taken up |
| `PATCH /Groups/{id}` | `add`/`remove` on `members` (edits each account's `Projects`, using `ExpectedVersion` and retrying a version mismatch); `replace` on the extension's `description`, `enabled`, `disableReason`. Conditional with `If-Match` |
| `PUT /Groups/{id}` | Replaces `members` and the extension's attributes. Conditional with `If-Match` |
| `DELETE /Groups/{id}` | Removes the project from every account and deletes the placementd project (`Cascade`), then disables the schedd project record (the schedd refuses to delete one in use) |
| `/Bulk`, `/Me`, `/.search`, `sortBy`, `attributes`/`excludedAttributes` | `501` for Bulk, `/Me` and `.search`; the parameters are ignored |

List responses are ordered by `id` and paged after the match: the
component reads the matching records, sorts them, and returns
`totalResults` and the requested slice.

## Filters

### The SCIM filter subset

`filter` takes the RFC 7644 section 3.4.2.2 grammar, restricted to:

- operators `eq`, `ne`, `co`, `sw`, `pr`;
- `and`, `or`, `not ( ... )` and parentheses;
- the attributes below. Anything else (`gt`, `ge`, `lt`, `le`, `ew`,
  value paths such as `emails[type eq "work"]`, other attributes) is
  `400 invalidFilter`, naming the construct.

| Resource | SCIM attribute | Record attribute | Operators |
|---|---|---|---|
| User | `id`, `userName` | `User` for `eq`/`ne` (`"<v>@<domain>"`); `Owner` for `co`/`sw`/`pr` | all five |
| User | `externalId` | `ScimExternalId` | all five |
| User | `active` | `Enabled` | `eq`, `ne` with `true`/`false`; `pr` |
| User | extension `disableReason` | `DisableReason` | all five |
| Group | `id`, `displayName` | `Name` | all five |
| Group | extension `enabled` | `Enabled` | `eq`, `ne`; `pr` |
| Group | extension `disableReason` | `DisableReason` | all five |

`members`, `groups` and the extension `description` live in the
placementd and are not filterable in the subset (open question 10).
Attribute names and operators are case-insensitive, and every string
attribute here is `caseExact: false` in the Schemas document, which is
what ClassAd `==` and a case-insensitive `regexp` do.

### Translation to a ClassAd constraint

The filter becomes one ClassAd expression. Each comparison translates to
an expression that is always `true` or `false`, never `undefined`, so
`not`, `and` and `or` keep SCIM's two-valued meaning over records that
lack an attribute:

| SCIM | ClassAd |
|---|---|
| `A eq "v"` | `(isString(A) && A == "v")` |
| `A ne "v"` | `!(isString(A) && A == "v")` (an absent attribute is not equal) |
| `A co "v"` | `(isString(A) && regexp("<v quoted as a literal>", A, "i"))` |
| `A sw "v"` | `(isString(A) && regexp("^<v quoted as a literal>", A, "i"))` |
| `A pr` | `(isString(A) && A != "")` |
| `active eq true` | `!(Enabled =?= false \|\| Enabled =?= 0)` (absent is enabled) |
| `active eq false` | `(Enabled =?= false \|\| Enabled =?= 0)` |
| `active pr` | `true` |
| `and`, `or`, `not (x)` | `&&`, `\|\|`, `!(x)` |

String values are written with the ClassAd library's literal quoting,
and regexp metacharacters in `co` and `sw` values are escaped, so a value
can only ever be compared, never interpreted. A filter is at most 4 KiB
and 32 levels deep.

The same expression runs against the mirror's `users` table and as the
`QUERY_USERREC_ADS` constraint at the schedd, so the two engines
(golang classads, libclassad) must agree on every translation; the tests
check that over the same records.

### The `constraint` extension

HTCondor-aware clients may pass a raw ClassAd expression:

```
GET /scim/v2/Users?constraint=DisableReason%20%3D%3D%20%22Account%20review%22
GET /scim/v2/Users?filter=active%20eq%20false&constraint=regexp(%22%5Elab-%22%2C%20Owner)
```

- **Administrators only.** It is honoured only for a caller that passed
  the administrator check on this request (see Authentication). In
  htcondor-api every SCIM caller does today; a narrower credential, such
  as the per-project write of open question 9, would not, and gets
  `403`. In the standalone daemon a client gets it only when its entry
  in the clients file is marked `constraint`.
- **Pure expressions only**, by the rules htcondordb applies to its row
  policies (table-acl §5.6): built-in functions that depend only on
  their arguments; no `time()` or other clock or random functions, no
  `eval()`, no stored or configured user functions, no `TARGET.` or
  `parent` references, no subqueries; at most 4 KiB and the store's
  depth cap. A refused construct is `400 invalidFilter` with the
  construct in `detail`. The validator is htcondordb's once it is
  exported; until then the same rules are implemented here and pinned by
  tests to that list.
- **Evaluated against the record as stored**: the attributes listed for
  the mirror above. The live counters are not stored, so a constraint
  on `NumRunning` matches nothing. (The schedd injects them before
  evaluating its own constraint, but a `constraint` never reaches the
  schedd.)
- **Subject to htcondordb's access rules.** A `constraint` request is
  served by the mirror only, never sent to the schedd, so it can see
  only what htcondordb lets the caller see. Before table-acl's phase 2
  that is htcondor-api's own identity; with phase 2 the request carries
  the caller as the acting user (`WithActingUser`), and the caller's
  `SELECT` privilege on `users` and its row policies apply. A mirror
  that answers but is stale still serves it, with `Age` set (below);
  with no mirror answering it is `503`.

### Combining them

The records a request returns are those for which

```
(<resource scope>) && (<translated filter>) && (<constraint>)
```

is `true`, with each part parenthesised and an absent part `true`.
`<resource scope>` is the component's own: `MyType == "Owner"`, a `User`
in `<domain>`, and `ScimDeleted =!= true` for Users; `MyType ==
"Project"` for Groups (and, at the schedd, the query's `TargetType`).
`filter` and `constraint` are ANDed: a constraint can only narrow what
the filter selects, and neither can widen the resource scope. A filter
the subset refuses is `400` whether or not a constraint is given.

## Reads: mirror first

### Where a read goes

| Data | First choice | Fallback |
|---|---|---|
| Owner records (Users) | the mirror's `users` table, `MyType == "Owner"` | `QUERY_USERREC_ADS` at the schedd |
| Schedd project records (Group `enabled`, `disableReason`) | the mirror's `users` table, `MyType == "Project"` | `QUERY_USERREC_ADS` at the schedd |
| Membership, descriptions (Group `members`, `description`; User `groups`) | the placementd (`PLACEMENT_QUERY`) | none: not mirrored |

htcondor-api finds the mirror as it does for job reads (`dbmirror`,
`HTTP_API_DBMIRROR_NAME`, `HTTP_API_DBMIRROR_ADDRESS`) and uses the same
connection.

Placementd projects are not in htcondordb. Two ways forward, as a
separate step after this one:

1. **Read the placementd directly** (this design). One `PLACEMENT_QUERY`
   per request that needs membership; the placementd is local to the AP
   and its directory is small.
2. **Mirror the placementd directory into htcondordb**: tables for
   accounts and projects, carrying each entity's `Version`, filled from
   the placementd's history or by polling, with their own `syncstatus`
   source. Groups would then read mirror-first like Users, and
   membership would become filterable. This is an htcondordb (or
   placementd) change and is open question 11.

### Freshness

The mirror is used when it is fresh, measured from its `syncstatus`
row, read in the same session just before the data query:

- `JobQueueCaughtUp` is true and `JobQueueLagSeconds` is present;
- the component has seen `HeartbeatSeq` advance. A number seen for the
  first time is of unknown age (a mirror whose heartbeat stopped shows
  the same row forever), so it is not fresh. When the number advances,
  the new one was written no earlier than the last time the old one was
  seen, on the component's own clock;
- staleness = `JobQueueLagSeconds` + (now − the last sight of the
  previous `HeartbeatSeq`) + `HeartbeatIntervalSeconds`; a heartbeat
  that stops advancing ages;
- fresh when staleness ≤ `HTTP_API_SCIM_MIRROR_MAX_STALENESS` (default
  30 s).

htcondor-api reads the heartbeat every 5 s while it runs, so the advance
is seen between SCIM requests; without that, only requests closer
together than the tolerance would find the mirror fresh.

`users` is filled by the same tailer as `jobs`, so the job queue's lag
is the right measure. `HeartbeatTime` is never compared with the local
clock. A missing `JobQueueLagSeconds`, a `syncstatus` row that cannot be
read, or a mirror that does not answer is not fresh.

A read that is not fresh goes to the schedd (and the placementd), as
today, except `constraint` requests (above). Every mirror-served
response carries `Age: <staleness>` (RFC 9111), and a schedd-served one
carries no `Age`, so a client can see what it was given. A client that
needs the authoritative answer sends `Cache-Control: no-cache` on the
`GET`, which skips the mirror.

Within the tolerance, a change made by `condor_qusers`, the placementd
or another client is visible through the mirror after the sync delay:
the time for the schedd's commit to reach job_queue.log and the tailer
to read it, normally a few seconds, and never more than the tolerance
while the mirror counts as fresh. htcondor-iri's suspension check
inherits that bound.

## Writes and read-after-write

- Writes go to the schedd and the placementd, never to the mirror (whose
  tables are owned by schedd sync and refuse other writers).
- After a write the component re-reads the record from the schedd (and
  the placementd where the resource has membership) and builds the
  response and its ETag from that answer. The response to `POST`, `PUT`
  and `PATCH` is therefore the state the write produced, with no `Age`.
- A `GET` straight after a write may be served by the mirror before it
  has read the change. Within the sync delay it shows the previous
  state and the previous `meta.version`. A client sees this as a `GET`
  whose ETag differs from the one its write returned; it can wait and
  retry, or send `Cache-Control: no-cache`. A conditional write sent
  with the write's own ETag is unaffected: conditional writes always
  compare against the source (below).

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
(`PlacementErrOwnedBySource`): a membership change on it, and any change
to the state of its User (create, activate, deactivate, `externalId`,
delete), answers `409` with `scimType: mutability` and says the mapfile
owns it. The same holds for a mapfile-owned project's description,
`enabled`, `disableReason` and deletion. Adopting is an administrator's
decision, not SCIM's.

### Protected accounts

SCIM refuses to create, enable, disable or delete the records of system
and service accounts, answering `403`:

- `root` and `condor`;
- the names in the schedd's `QUEUE_SUPER_USERS`;
- htcondor-api's service subjects: `HTTP_API_DBMIRROR_TOKEN_SUBJECT` and
  every OAuth2 client's service subject (`htcondor-scim`: the account it
  runs as);
- `HTTP_API_SCIM_PROTECTED_USERS` (`HTCONDOR_SCIM_PROTECTED_USERS`):
  shell patterns over the account name or the name with its domain.

Reads of them are served as for any user. Their state is changed with
`condor_qusers`.

## Multi-AP

The component sits where htcondor-api already manages several APs: next
to the placementd and the AP registry, in one htcondor-api fronting the
set. One push reaches every AP.

- Writes go to every reachable member's schedd, in parallel (bounded as
  `multiAPOracle` is). A write succeeds only when every member of the
  set applied it. When some did not, or some member could not be
  reached (absent from the collector, untrusted, no address), the answer
  is `503` with a SCIM error whose `detail` names each one and why; the
  members that applied it keep it. Every write sets a state, so the
  client repeating it once those members are back converges: a `PUT` or
  `PATCH` creates the record on a member that lacks it.
- The set is at most 64 members; a larger one is an error on every
  request rather than a set silently cut short.
- Members are read from their schedds; htcondor-api gives them no
  mirror, so `constraint=` answers `503` in multi-AP mode.
- Placementd writes go to the placementd htcondor-api is configured with
  (`HTTP_API_PLACEMENTD_NAME`); whether a multi-AP site runs one
  placementd or one per AP is open question 6.
- Reads ask every member, each mirror-first by the rules above. `active`
  is `true` when the user is enabled on any member that answered,
  matching the revocation oracle: a user disabled on one AP of fifty can
  still act on the other forty-nine. The extension's `aps` lists each
  member's `Enabled` and `DisableReason`, so a client or htcondor-iri
  can read one AP's state. A provisioning client that re-sends its
  intended state on a schedule repairs a member that missed a
  deactivation.
- A member added to the set later has only the records it already had.
  Nothing in the component copies records to it (it keeps no state to
  copy from); the provisioning client's next full push does.

**Option: one federated mirror for the set.** With htcondordb hub/spoke
federation, one hub can answer for every AP. It needs `users` added to
the tables a hub may federate (an htcondordb change: it is spoke-internal
today). A hub row carries `ScheddName`, overwritten from the spoke's
validated identity, so one query on the hub's `users` returns every
member's record for a user, and `aps` is those rows grouped by
`ScheddName`. Freshness is per AP from `federation_sources`: an AP whose
`State` is `fresh` and whose `StalenessSeconds` is within the tolerance
is read from the hub, any other AP from its own schedd, as a multi-AP
read of one job already falls back to its AP when the hub's copy is not
fresh (`webapi/multiap/hub.go`). Writes still go to each
member's schedd. `Age` is the largest staleness among the APs the hub
answered for.

## Authentication and authorization

- Two scopes: `scim:read` (GETs) and `scim:write` (everything). They
  name an endpoint and carry no identity: a credential holding one
  cannot act as its holder anywhere else.
- **Not advertised.** Neither appears in any `scopes_supported`. Some
  command-line OAuth2 clients request every scope a server advertises,
  and would end up asking every user to approve directory access. They
  are granted only when explicitly requested, and only to
  administrators.
- **Two ways to hold one**, each re-checked on use:
  - an **API key** minted by an administrator with `scim:read` or
    `scim:write` (added to `validScopes`). It must have an expiry, at most
    `HTTP_API_SCIM_API_KEY_MAX_LIFETIME` (default 90 days) after it is
    minted;
  - an **OAuth2 access token** from a client whose registration names
    the scope, for a user who is an administrator and approved it.
- **Not mixed.** A grant holding a SCIM scope holds no other scope but
  `openid`: an authorization, device or token request asking for
  `scim:*` with anything else is refused with `invalid_scope`, as for
  `placement`, and token exchange neither accepts a subject token
  holding `scim:*` nor issues one.
- **Admin check on use, on both paths.** At every request on
  `/scim/v2/`, the key's creator or the token's subject must be an
  administrator (the `HTTP_API_WEBUI_ADMIN_GROUP` decision `requireAdmin`
  makes), not only when the key was minted or the grant approved:
  - where groups come from the system, a live lookup: someone removed
    from the admin group loses SCIM on their next request, and a key
    whose creator is confirmed has its verification time moved on;
  - otherwise, for an OAuth2 token, the groups its grant was approved
    with must name the admin group; a token with no groups is refused;
  - otherwise, for an API key, the last live confirmation (its mint, or
    a request a live lookup confirmed) must be within
    `HTTP_API_API_KEY_ENTITLEMENT_TTL`; past it the key is refused.
  The revocation oracles are not consulted: they say whether the holder
  is still a user, not whether they are an administrator. Unlike
  `anyuser:*`, a service key gets no exemption: its creator is
  re-checked too, so a key handed to htcondor-iri stops when the
  administrator who minted it stops being one.
- Browser session cookies are not accepted on `/scim/v2/`. The admin
  pages call the `Directory` code directly.
- htcondor-iri gets a `scim:read` credential; a provisioning system a
  `scim:write` one.
- `htcondor-scim` standalone: `HTCONDOR_SCIM_CLIENTS_FILE` lists client
  names with the SHA-256 of their secret, `read` or `write`, and
  optionally `constraint`. It is opened without following a symbolic
  link, must be a regular file owned by the daemon's account or root
  with no group or other permissions, and is parsed again when its
  content changes. Started as root, the daemon switches to
  `HTCONDOR_SCIM_USER` and refuses to run without one; it refuses to
  start when its audit configuration is in error.
- Toward the schedd and the placementd, the component uses the daemon's
  credential (`WithDaemonCredential`), as the record views do today.
  Toward the mirror, see the `constraint` extension above.

What changes in golang-htcondor's OAuth2 code:

| Where | Today | Change |
|---|---|---|
| `oauth2AdvertisedScopes`, `advertisedScopes()` | the advertised list behind every `scopes_supported` | none: `scim:*` is not added, and a test pins that no discovery document lists it |
| `supportedClientScopes` | what an admin-registered client may request | gains `scim:read`, `scim:write` |
| `cimdClientScopes` | advertised, deprecated and superseded scopes | none: a CIMD client cannot request `scim:*`; only a client an administrator registered can |
| `getScopesForGroups` | default branch grants an unrecognised scope | an explicit case grants `scim:*` only to an administrator, so they never reach the default branch |
| consent page | `privilegedScopes` render unchecked, marked "affects other users" | `scim:*` join `privilegedScopes`, described as "Read the access point's user and project directory" and "Change the access point's user and project directory: create, suspend and delete users and projects" |
| bearer validation for `/scim/v2/` | none | the per-request admin check above |

## Audit

- One journal event per write: `app.scim.user` or `app.scim.group`, with
  `Op` (`create`, `replace`, `activate`, `deactivate`, `delete`,
  `member_add`, `member_remove`, `retake`), the target, the
  `DisableReason` where there is one, the credential (API key id or
  OAuth2 client) and its holder, and in multi-AP mode each member's
  result. Refused writes, including a failed `If-Match`, a protected
  account, a malformed body and a read-only credential, are audited
  with the SCIM error (`Op` `refused` when the write never reached the
  directory).
- A refused authorization (no or a bad credential, no SCIM scope, not an
  administrator, an over-long key) is journalled as
  `app.request.refused` with a `scim_*` reason, at most once a minute per
  client address for an unidentified caller and once an hour per holder
  and reason for an identified one.
- The placementd's own history records each batch with
  `ChangeComment = "scim <credential id>"`.
- Reads are logged as requests (`app.api.request`), not audited
  individually. A `constraint` read records the expression in the
  request log.

## Concurrency, idempotency, ETags

### ETags

- Neither source has a version to derive one from: the schedd records
  carry none, and htcondordb has only per-shard commit sequences and
  cursors, not a per-row version (see What exists today). The
  placementd's entity `Version` covers only its own part of a Group.
- `meta.version` and the `ETag` header are a **strong** ETag: a hash of
  the resource's canonical SCIM JSON representation. Canonical means the
  full representation (every attribute the subset serves, including
  `groups`, `members` and `aps`) without `meta`, serialised per RFC 8785
  (JSON Canonicalization Scheme); the ETag is the first 128 bits of its
  SHA-256, base64url, in quotes.
- That is a valid strong validator: it changes exactly when the
  representation does, and two reads of the same state, one from the
  mirror and one from the schedd, give the same ETag. The resource has
  one representation (`attributes` and `excludedAttributes` are ignored
  in the subset; if they are added later the ETag stays that of the
  full representation).
- It must be strong. `If-Match` uses the strong comparison (RFC 9110
  section 13.1.1), under which a weak ETag (`W/"..."`) never matches, so
  a weak ETag would make every conditional write fail.
- Served on `GET`, `POST`, `PUT` and `PATCH` responses; `If-None-Match`
  on a `GET` of one resource answers `304` when it matches.

### Conditional writes

`PUT`, `PATCH` and `DELETE` with `If-Match`:

1. Re-read the resource from the source (schedd, and placementd where
   it has membership), never the mirror.
2. Recompute its ETag and compare. No match is `412 Precondition
   Failed`, with the current ETag in the response's `ETag` header.
3. Apply the write, then build the response from a fresh source read
   (as for any write).

Without `If-Match` the write is unconditional, as before.

The schedd has no conditional update, so between steps 1 and 3 another
writer (`condor_qusers`, the placementd creating a record at login, a
second SCIM client) can change the record and the write lands on top of
it. The window is one schedd round trip. For Groups, the placementd part
is not exposed to this: the write carries the `ExpectedVersion`s read in
step 1, and a mismatch is a `412`. Multi-AP widens the window to the
slowest member.

Proposed HTCondor change, separate from this work: a precondition on
the user-record commands, for example an `_userrec_opt_require`
expression in the command ad that the schedd evaluates against the
record inside the edit's transaction and refuses the edit when it is not
`true`. The component would send the attribute values the ETag was
computed from, and the race would close.

### Idempotency

- Every write sets state, so repeating one is harmless. `POST` of an
  existing user is `409 uniqueness`, after which a client looks the user
  up by `userName` or `externalId`; a retried `POST` whose first attempt
  succeeded is detected that way.
- Membership edits are read-modify-write of each account's `Projects`
  under the placementd's `ExpectedVersion`; without `If-Match` a
  mismatch is retried up to three times, then answered `409`.
- `Idempotency-Key` is not used on SCIM routes.

## Errors

SCIM error responses (`urn:ietf:params:scim:api:messages:2.0:Error`),
`application/scim+json`:

| Cause | Status, `scimType` |
|---|---|
| No such user or group, or a deleted user | `404` |
| User or project already exists | `409 uniqueness` |
| Change to `userName`, `id`, a group's name, or a mapfile-owned account | `400 mutability` / `409 mutability` |
| Unsupported filter; a `constraint` that does not parse or uses a refused construct | `400 invalidFilter` |
| `constraint` from a caller not entitled to it | `403` |
| Bad value, unknown PATCH path | `400 invalidValue` / `400 invalidPath` |
| More results than `maxResults` without paging | `400 tooMany` |
| `If-Match` does not match | `412` |
| Membership version conflict after retries | `409` |
| Bulk, `/Me`, `.search` | `501` |
| Schedd or placementd unreachable; multi-AP partial write; `constraint` with no mirror | `503`, `Retry-After: 30` |
| Missing or wrong credential; not an admin | `401`; `403` |
| A protected account (root, condor, `QUEUE_SUPER_USERS`, service subjects, `HTTP_API_SCIM_PROTECTED_USERS`) | `403` |
| A write in multi-AP mode with a member absent, untrusted or failing | `503`, naming each |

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

- Go unit tests against fake record, mirror and placementd clients (the
  `placementRecordClient` pattern): each mapping, PATCH paths, DELETE
  then 404 then POST taking the user back, mapfile-owned accounts,
  version-mismatch retries, error mapping.
- Filters: the parser accepts the subset and refuses each excluded
  construct with `invalidFilter`; every translation, evaluated by
  golang classads and by libclassad (through a test schedd) over the
  same records, including ones lacking the attribute and ones with
  `Enabled` as `1`, `0`, `true`, `false` and absent, selects the same
  set; `filter` and `constraint` together select the intersection;
  `constraint` with `time()`, `eval()`, a user function, `TARGET.` or
  over 4 KiB is refused; `constraint` from a non-entitled caller is
  `403`; `constraint` never reaches the schedd.
- Mirror-first reads: a fresh fake mirror serves with `Age`; a mirror
  with `JobQueueCaughtUp` false, no `JobQueueLagSeconds`, a
  `HeartbeatSeq` that stops advancing past the tolerance, or no answer,
  falls back to the schedd with no `Age`; `Cache-Control: no-cache`
  skips the mirror.
- ETags: the same state from the mirror and the schedd gives the same
  ETag; any change to an attribute served changes it; a weak or stale
  `If-Match` is `412` carrying the current ETag; a matching one writes;
  `If-None-Match` gives `304`; a write's response ETag equals that of
  the next authoritative `GET`.
- Scopes: no `scopes_supported` lists `scim:*`; a CIMD client cannot
  request them; a registered client's non-admin user is not granted
  them; an admin's key or token stops working on the request after the
  admin leaves the admin group, including a service key.
- Integration tests with the test harness's schedd and htcondordb:
  `condor_qusers -disable` then `GET` shows `active: false` and the
  reason (authoritatively at once, through the mirror within the
  tolerance); `PATCH active false` then a submit is refused
  (`NewCluster`); `POST` then `condor_qusers` lists the record; DELETE
  keeps the record disabled; the mirror's `users` row for a project
  record has `MyType == "Project"`.
- An open-source conformance suite run in CI against a test server, for
  the subset its discovery documents claim. Candidates: `scim2-tester`
  (the python-scim project, which drives a server from its
  ServiceProviderConfig, ResourceTypes and Schemas), WSO2's
  `scim2-compliance-test-suite`, and `scim2-compliance-test-utility`
  (suvera). License and maintenance to be checked before choosing.
- A COmanage-style push, scripted: read the discovery documents; look
  up by `userName` and by `externalId`; `POST` a user; `PATCH active
  false` with a reason; `PUT` the full user with `If-Match`; `DELETE`;
  `POST` again; create a group, add and remove members, delete it.
  Interleave `condor_qusers -disable` and `-enable` between steps and
  check each `GET` reflects them.
- Multi-AP: three fake members, one down: a write answers `503` naming
  it, a retry after it returns succeeds; `aps` shows each member.
- htcondor-iri's differential test (its note) compares its `schedd` and
  `scim` directory answers over the same records.

## Implementation plan

1. `userrec.go`: create, edit and delete wrappers.
2. `webapi/scim` with `scheddDirectory` reading the schedd: discovery,
   Users, the filter subset and its translation, strong ETags and
   conditional writes, the error model, the scopes, the admin check on
   use, audit. Mounted behind `HTTP_API_SCIM_ENABLE`. `scimclient`.
3. Mirror-first reads for `scheddDirectory`: the `syncstatus` freshness
   check, `Age`, `Cache-Control: no-cache`; the `constraint` extension
   with its validator.
4. `placementDirectory`: Groups, `groups` on Users, accounts created
   with users.
5. `multiAPDirectory`.
6. Admin pages on the `Directory` code; deprecations.
7. `htcondor-scim` standalone daemon.
8. Removal of the deprecated routes.

Separate changes elsewhere, not blocking the above: `users` as a
federatable table in htcondordb (for the federated-mirror option);
mirroring the placementd directory into htcondordb (open question 11);
a precondition on the schedd's user-record commands; acting-user reads
(table-acl phase 2) used for `constraint`.

### Knobs

| Knob | Default | Meaning |
|---|---|---|
| `HTTP_API_SCIM_ENABLE` | `false` | Serve `/scim/v2/` |
| `HTTP_API_SCIM_UID_DOMAIN` | `$(UID_DOMAIN)` | The domain stripped from `User` to make `userName` |
| `HTTP_API_SCIM_MAX_RESULTS` | `200` | Largest page; `maxResults` in ServiceProviderConfig |
| `HTTP_API_SCIM_GROUPS` | `auto` | Serve Groups: `auto` (with a placementd at API version 2), `false` |
| `HTTP_API_SCIM_MIRROR` | `auto` | Read from the htcondordb mirror when it is fresh: `auto`, `false` (always the schedd; `constraint` then answers `503`) |
| `HTTP_API_SCIM_MIRROR_MAX_STALENESS` | `30` | Seconds of mirror staleness at or under which reads use it |
| `HTTP_API_SCIM_API_KEY_MAX_LIFETIME` | `2160h` | Longest an API key carrying `scim:*` may live; such a key must expire |
| `HTTP_API_SCIM_PROTECTED_USERS` | | Shell patterns of accounts SCIM refuses to change, beyond root, condor, `QUEUE_SUPER_USERS` and service subjects |
| `HTCONDOR_SCIM_CLIENTS_FILE` | | Standalone only: client names, secret hashes, `read`/`write`, `constraint` |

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
9. Should a `scim:write` credential be limited to a set of projects (a
   delegated provisioning client for one collaboration)?
10. Filtering Groups by `members` and Users by `groups`: worth
    translating into a placementd lookup now, or only once the
    placementd directory is mirrored?
11. Mirror the placementd directory into htcondordb (so Groups read
    mirror-first and membership becomes filterable), or keep reading the
    placementd directly? If mirrored, filled by htcondordb from the
    placementd, or pushed by the placementd?
12. Should an administrator be able to opt a `constraint` request into
    the schedd fallback when no mirror answers, accepting that the
    schedd applies none of htcondordb's access rules?
13. Is 30 s the right default for `HTTP_API_SCIM_MIRROR_MAX_STALENESS`,
    given that htcondor-iri's suspension check reads through it?
