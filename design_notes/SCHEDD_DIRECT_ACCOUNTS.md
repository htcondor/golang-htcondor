# Accounts and projects on the schedd's records, without condor_placementd

## Status

Design only; nothing here is built.

htcondor-api uses `condor_placementd` for four things: mapping a
sign-in identity to an AP account, holding project membership,
minting the IDTOKENs users take home, and recording access-request
approvals. Upstream placementd (HTCondor main) has a mapfile and a login
command. The directory commands htcondor-api's admin pages, access
requests and SCIM Groups use (`PLACEMENT_QUERY`, `PLACEMENT_EDIT`,
`PlacementdApiVersion` 2) exist only in
[htcondor/htcondor#4942](https://github.com/htcondor/htcondor/pull/4942),
which is open, unreviewed and conflicting with main.

This note moves all four onto the schedd's owner and project records,
with htcondor-api (and its SCIM façade) as the only writer besides
`condor_qusers`. Everything in the recommended path works against
HTCondor main as it is. The HTCondor changes listed at the end make it
better; none blocks it, except one for sites that pre-create records
and let the schedd pick generic OS accounts.

References are to HTCondor `origin/main` at `08e104eecb` and
golang-htcondor `main` at `c3daf4c4`.

## What placementd does, and what the schedd already does

### (a) User and project lifecycle

- placementd: at login (`PLACEMENT_USER_LOGIN`) it queries the local
  schedd for the account's owner record and the requested project's
  record, refuses a token when either is disabled, and creates either
  when missing (`placementd.cpp:500-590`). It talks to one schedd,
  `DCSchedd::locate()` with no name (`placementd.cpp:500`).
- schedd: owner records keyed by `User`, project records keyed by
  `Name`, in the job queue. `ENABLE_USERREC` creates (with
  `_userrec_opt_create` / `_userrec_opt_create_project`), enables, or
  with `_userrec_opt_update` merges attributes; `DISABLE_USERREC`,
  `EDIT_USERREC`, `DELETE_USERREC` (`schedd.cpp:3093-3290`). All are
  ADMINISTRATOR (`schedd.cpp:17505-17529`); `QUERY_USERREC_ADS` is READ.
- One command carries any number of record ads and applies them in one
  transaction (`command_act_on_user_ads`, `schedd.cpp:3296`, the `acts`
  loop and `TransactionWatcher`).
- An ad may select its records with `Requirements` instead of naming
  one (`schedd.cpp:3357-3378`, `IsAConstraintMatch`). A `Requirements`
  that matches nothing is not an error: the reply says `NumAds = 0`.
  This is a compare-and-set: `Requirements = TARGET.Name == "physics"
  && TARGET.MembersVersion =?= 7` together with `MembersVersion = 8`
  applies only if nobody changed the record since version 7. The
  `TARGET.` prefix is required: unscoped names resolve in the command
  ad first, and the command ad carries the new values. (Read from the
  code, not yet tested.)
- `EDIT_USERREC` merges any attribute except the key, `Enabled`, the
  live counters, `Requirements` and `TargetType`
  (`aSpecialUserRecAttrs`, `qmgmt.cpp:6713-6738`). `OsUser` is not
  reserved.
- Project records exist only with `PERSISTENT_PROJECT_RECORDS = true`
  (`schedd.cpp:16550`, default false, undocumented). Without it a
  project command answers success with `NumAds = 0`, which the SCIM
  code already turns into an error (`webapi/scim/apdir.go:617-628`).
- `ALLOW_SUBMIT_FROM_KNOWN_USERS_ONLY = true` makes `NewCluster` refuse
  a user with no record (`qmgmt.cpp:3829-3837`); otherwise the first
  submit creates one.
- golang-htcondor already wraps every command (`userrec.go:392-470`:
  `CreateUserRecord`, `CreateProjectRecord`, `UpdateUserRecord`,
  `EditUserRecord`, `DeleteUserRecord`), and SCIM Users are built on
  them.

Schedd-direct today: yes for users. For projects, yes for the record;
membership is missing (see (d) of the matrix and Projects below).

### (b) Identity to account

- placementd: `PLACEMENTD_MAPFILE` lines `identity account authz
  expiry [projects]` (`placementd.cpp:257-303`), re-read every 300 s.
- htcondor-api: `HTTP_API_IDENTITY_MAP` strategies `gecos`, `username`,
  `placementd` (`idmap/idmap.go:146-160`). The `placementd` strategy
  asks the placementd for the identity's account
  (`placement_identity_map.go:159-245`) and revalidates every 5 minutes
  (`placement_identity_map.go:306-352`).
- schedd: nothing. Records carry no identity.

Schedd-direct today: no. Needs a record attribute and an
htcondor-api strategy that reads it (golang-htcondor only).

### (c) Token minting

- placementd mints an IDTOKEN with `generate_token`
  (`placementd.cpp:603`) for the mapped account, scope = the requested
  subset of the account's grants, `project` claim, lifetime
  `PLACEMENTD_TOKEN_DURATION` (24 h) capped at the mapping's expiry,
  and logs it in `placementd_tokens` (`placementd.cpp:137, 616`).
- htcondor-api already mints IDTOKENs itself with the pool key:
  - per request, for its own schedd calls (`mintGrantIDToken`,
    `mcp_handlers.go:3627`);
  - for placementd-mapped sessions, with the account as subject, its
    READ/WRITE grants as scope and the project claim
    (`mintPlacementSessionToken`, `placement_identity_map.go:356`);
  - as OAuth2 access tokens for grants holding `htcondor:idtoken`
    (`oauth2_idtoken_strategy.go`), which `htcondor-api token fetch
    --idtoken` writes where HTCondor's tools look
    (`webapi/usercli/token_fetch.go`; `docs/operator/auth.md:1015-1045`).
    These live as long as the access token (1 h by default) and renew
    through the refresh token, where the revocation oracles run.
- What still calls placementd's login: `/api/v1/placement/me/token`
  (`handlers_placement_me.go:393`), the pdwebapp-compatible device
  shim behind it (`placement_device.go`), and the admin mint
  (`handlers_placement.go:309`).

Schedd-direct today: yes, the minting code exists. Missing: project
selection for non-placementd grants, and re-pointing the three
placementd login callers at the local mint.

### (d) Authorization levels per account

- placementd: the account's grant list (READ, WRITE, and display-only
  names such as INSTRUCTOR with label and colour from
  `PLACEMENTD_AUTHORIZATIONS_MAPFILE`, `placementd.cpp:305-333`).
  INSTRUCTOR enables third-party requests (`placementd.cpp:420-445`),
  which htcondor-api keeps off (`placement_onboarding.go:19-24`).
- htcondor-api mints only READ and WRITE from them
  (`placementJobLevels`, `placement_identity_map.go:45`).
- schedd: nothing per account beyond `Enabled`.

Schedd-direct today: an enabled record means READ and WRITE. Narrowing
needs an optional record attribute read by htcondor-api.

### (e) OS account

- placementd: nothing. It creates the owner record with no `OsUser`
  (`schedd.addUsers`, `placementd.cpp:555`); the schedd chooses. CHTC's
  placement-webapp reads `AP_GENERIC_OS_USERS` from the schedd's config
  (`RemoteParam`, `pdwebapp/qusers.py:375-397`) only to log how many
  are free (`pages/token_pages/gettoken.py:420-424`) and then adds the
  record without `OsUser`. Its `QUsers.add` can send an explicit
  `OsUser` (`qusers.py:163-167`); that flow does not use it.
- schedd: see Unix accounts below.

Schedd-direct today: yes, the same as with placementd.

### (f) Access requests

- htcondor-api keeps requests in its own database; approval is one
  `PLACEMENT_EDIT` batch (`placement_access_requests.go:15-25`,
  `handlers_placement_access_requests.go:583-725`). It needs
  `PlacementdApiVersion` 2, i.e. #4942.

Schedd-direct today: the request store is htcondor-api's already. Only
the approval's write moves, to records.

## Capability matrix

| PlacementD feature | Schedd-direct equivalent | Gap | Owner |
|---|---|---|---|
| Create/enable/disable account record at login | SCIM Users / `CreateUserRecord`, `UpdateUserRecord` | none | done (golang-htcondor) |
| Refuse token for disabled account or project | htcondor-api checks the records at mint | check at every mint, not only at refresh | golang-htcondor |
| Mapfile identity → account | owner-record attribute `SignInIdentities`; `HTTP_API_IDENTITY_MAP=userrec` | attribute + strategy + uniqueness check | golang-htcondor |
| Mapping expiry | optional `AccessExpires` on the owner record, or the provisioner disables | decide (open question 6) | golang-htcondor |
| Account grants READ/WRITE | enabled record = READ+WRITE; optional `TokenLevels` narrows | read it at mint | golang-htcondor |
| Display-only grants (INSTRUCTOR, label, colour) | dropped; admin comes from `HTTP_API_WEBUI_ADMIN_GROUP` | none, unless wanted (open question 8) | — |
| Project directory (name, description) | project record `Name`, `Description` | `PERSISTENT_PROJECT_RECORDS = true` | site config |
| Project membership | project-record attribute `Members` | attribute, CAS writes, SCIM Groups over it | golang-htcondor |
| Default project | owner-record attribute `DefaultProject` | read it at mint | golang-htcondor |
| Membership enforced on jobs | token `project` claim (as placementd does) | none for token users; FS/local logins unconstrained (as today) | optional HTCondor |
| IDTOKEN for `~/.condor` (`condor_login`) | `htcondor:idtoken` grants via `token fetch --idtoken`; placement endpoints minting locally | project scope for grants; re-point `/placement/me/token` and the device shim | golang-htcondor |
| Token log (`placementd_tokens`) | audit journal `app.token.issued` with jti (already written) | a "my tokens" listing reads the journal | golang-htcondor |
| Token revocation | none in placementd; here: short lifetimes, refresh oracles, mint-time record check | immediate revocation of issued tokens | optional HTCondor |
| OS account assignment | schedd `AP_GENERIC_OS_USERS`, or explicit `OsUser` at create | write-back for pre-created records (path a), or one assigner in htcondor-api (path b) | HTCondor (a) / golang-htcondor (b) |
| Access-request approval | records write instead of `PLACEMENT_EDIT` | port the approval | golang-htcondor |
| Admin directory CRUD (`/placement/admin/*`) | the SCIM `Directory` code | port the pages | golang-htcondor |
| Multi-AP | placementd serves one AP; AP choice is `apassign` | Groups in SCIM multi-AP | golang-htcondor |
| Project list for IRI allocations | SCIM Groups (`IRI_ACCOUNT_DIRECTORY = scim`) | none beyond SCIM Groups | htcondor-iri |

## Unix accounts

### What the schedd does today

- **Default.** A new owner record's `OsUser` is the local part of
  `User` (`qmgmt.cpp:7047`, implicit owners `schedd.cpp:5207-5235`).
  The domain is ignored, so every account should be in `UID_DOMAIN`.
- **Validation.** When the schedd can switch uids, `OsUser` must
  resolve through the passwd cache (`schedd.cpp:5283-5292`;
  `qmgmt.cpp:7254-7270` at submit). HTCondor never creates accounts or
  chooses uid or gid numbers.
- **Explicit `OsUser`.** `ENABLE_USERREC` with `_userrec_opt_create`
  carrying `OsUser = "x"` stores `x`: `MakeUserRec` writes the default
  and `UpdateUserRecAttributes` overwrites it in the same transaction
  (`qmgmt.cpp:7051-7058`). ADMINISTRATOR, like every record write. The
  account is not checked at that point, only at submit.
  `EDIT_USERREC` changes `OsUser` in the job queue, but the schedd's
  in-memory value is filled only when empty (`qmgmt.cpp:1941`), so it
  takes effect at the next restart.

### Path (a): the schedd assigns from `AP_GENERIC_OS_USERS`

htcondor-api or SCIM sends `ENABLE_USERREC` with create and no
`OsUser`; it needs to know nothing about the accounts.

- **Configuration.** A comma/space list of account names
  (`configGenericOsUsers`, `schedd.cpp:17717-17736`). Undocumented and
  not in `param_info.in`. No range syntax; HTCondor config has no range
  expansion, though `include command : seq -f 'gen%04g' 1 500 | paste
  -sd,` can generate the list.
- **When.** Records created after the job queue is loaded get the
  placeholder `<tmp_ap_user>` (`qmgmt.cpp:7049-7051`,
  `schedd.cpp:5237-5239`). The account is chosen at the user's first
  `NewCluster` (`solidify_os_user`, `schedd.cpp:5252-5296`), not at
  `ENABLE_USERREC`. Until then `condor_qusers`, the htcondordb mirror
  and SCIM show the placeholder.
- **Which.** The first open name of a `std::set`: lexical order, not
  random.
- **Persistence.** When the first submit also creates the record, the
  chosen account is written with it (`MakeUserRec(owni)`,
  `qmgmt.cpp:6872-6879`). For a record created beforehand with
  `ENABLE_USERREC`, writing the assignment back to the record is one of
  the HTCondor changes below.
- **Release.** Never on `DELETE_USERREC` or disable. The claimed set is
  recomputed from the records at startup and reconfig, so a deleted
  record's account is free again only then. Pending creations that
  abort release theirs (`schedd.cpp:5158-5162`). An account handed out
  again is handed out as it was left.
- **Exhaustion.** `NewCluster` fails with "No OS user available for AP
  user ..." (ENOSPC).
- **Several schedds.** Each keeps its own sets. Schedds sharing account
  names hand the same account to different users, and one user gets a
  different account on each AP.

### Path (b): htcondor-api assigns

htcondor-api reads the account pool, picks a free account, and creates
the record with an explicit `OsUser`.

- **Pool source.** A dedicated knob read from the AP's own config over
  `DC_CONFIG_VAL` (READ, `daemon_core_main.cpp:4346`), as
  placement-webapp reads `AP_GENERIC_OS_USERS`; or an htcondor-api knob.
  It must not be `AP_GENERIC_OS_USERS` itself: the schedd would also
  assign from it, and its claimed set does not see explicit assignments
  until reconfig. htcondor-api can accept a range syntax in its own
  knob (`gen%04d:1-500`).
- **Free list.** Pool minus every record's `OsUser`
  (`QUERY_USERREC_ADS`, READ). In multi-AP mode, minus every member's,
  so a user gets the same account everywhere.
- **Races.** The schedd has no create-only command, so two writers can
  pick one account. htcondor-api serializes assignments (one lock in its
  database, which also covers several replicas), re-reads after the
  write, and on a duplicate disables and retries the later record. A
  `condor_qusers -add` with an explicit `OsUser` bypasses the lock;
  admins should not do that on a path-(b) AP.
- **Schedd settings.** `AP_GENERIC_OS_USERS` unset and
  `ALLOW_SUBMIT_FROM_KNOWN_USERS_ONLY = true`, so the schedd never
  assigns and every submitter was provisioned.
- **What it gives.** The assignment is in the record from creation:
  persisted, mirrored, shown by `condor_qusers` and returned by the SCIM
  write. Release and reuse are htcondor-api's policy (for example: an
  account returns to the pool only after its record is deleted and an
  admin confirms cleanup).

### Sites with per-user Unix accounts (SSSD, LDAP)

`OsUser` is the user's own login. The AP account name should be the
login (CHTC: `bbockelm`, not the eppn's `bockelman`); the sign-in
identity mapping bridges the two, as the GECOS strategy does today.
Where names differ for other reasons, set `OsUser` at creation.
Creating the Unix account and its uid belongs to the site's directory
(COmanage → LDAP); htcondor-api does not write uid or gid. SCIM may show
`osUser` read-only, and uid/gid looked up through NSS as an
informational extension (open question 4).

### Recommendation

- SSSD/LDAP sites (CHTC ap2001, ap2002): no assignment; the default
  `OsUser`, or an explicit one at creation.
- Generic-account sites: path (b) now. It needs no HTCondor change,
  survives restarts, is consistent across APs and is visible to SCIM.
- Path (a) remains right for an AP whose users arrive by first submit
  (no pre-created records). For pre-created records it needs the
  write-back change below.

## Token issuance without placementd

- **Request tokens** (htcondor-api's own schedd calls): as today, the
  session's account as subject. Levels are READ and WRITE, narrowed by
  `TokenLevels` when present. The `project` claim is the session's
  selected project when the user is a member and the project record is
  enabled.
- **User tokens for `~/.condor`.** `htcondor-api token fetch --idtoken`
  is the replacement for `condor_login`. To match placementd, a grant
  needs a project: a `project:<name>` scope (not advertised), checked
  against membership at approval and at every mint and refresh, and put
  in the token's `project` claim. Without one, the token carries
  `DefaultProject`, or no claim.
- **placement-client compatibility.** `/api/v1/placement/me/token` and
  the pdwebapp device shim keep their wire format and mint locally:
  same subject, levels and claim, lifetime
  `HTTP_API_PLACEMENT_TOKEN_LIFETIME` (default 24 h, placementd's
  value).
- **Checks at every mint.** Owner record present and enabled; project
  record present and enabled; user in `Members`; `AccessExpires` not
  passed. Today the record is checked at refresh, by the revocation
  oracle (`oauth2_oracles.go:28-128`); placement mints add it at mint.
  With records provisioned up front, set the oracle to
  `schedd-userrec-strict` (`oauth2_oracles.go:371`), so a missing record
  is a revocation.
- **Token log.** placementd's `placementd_tokens` is an inventory
  (`PLACEMENT_QUERY_TOKENS`); no daemon consults it when a token is
  presented. htcondor-api already journals each issue with its jti
  (`AppTokenIssued`, `handlers_placement_me.go:453-462`). A per-user
  listing reads that.
- **The user record as revocation point.** Disabling a record stops new
  tokens at once and makes the schedd refuse `NewCluster`
  (`qmgmt.cpp:3857-3871`). Tokens already issued keep authenticating for
  everything else until they expire: queries, edits, removes, other
  daemons. That is placementd's behaviour too. The levers are short
  lifetimes (1 h for `htcondor:idtoken`) and, for more, an HTCondor
  change (below) or `SEC_TOKEN_REVOCATION_EXPR`.

## Projects and membership

- The schedd keeps no membership. `ProjectName` on a job is the user's
  choice, except that a token with a `project` claim sets it
  (`AddSessionAttributes`, `qmgmt.cpp:7286-7288`) and refuses a
  different one (`qmgmt.cpp:5444-5456`). A job naming an unknown project
  creates its record (`AddImplicitProjectRecords`, `qmgmt.cpp:7147`).
  Submit requirements see the schedd ad and the job, not the user's or
  project's record (`checkSubmitRequirements`, `schedd.cpp:21604`).
- So membership is enforced where placementd enforces it: when a token
  is minted. Users who reach the schedd another way (FS, SSH to the AP)
  are not constrained, as today.
- **Proposed: membership on the project record.** `Members = {
  "alice@chtc.wisc.edu", ... }` (full `User` values), `Description`, and
  `MembersVersion` for compare-and-set. Owner record ≈ passwd entry,
  project record ≈ group entry. A Group write is one record; a user's
  projects are `member(User, Members)` over project records. Both are
  in the htcondordb mirror's `users` table, so Groups read mirror-first
  and `members`/`groups` become filterable (AP_SCIM open questions 10
  and 11 go away).
- The alternative, `Projects` on the owner record (AP_SCIM open
  question 5), spreads a Group write over its members (one command,
  one transaction, but one compare-and-set per member) and makes a
  future in-schedd check look up two records. Open question 1.
- **SCIM Groups** come from project records, with no placementd:
  `members` ↔ `Members`, extension `description`, `enabled`,
  `disableReason`. `PATCH`/`PUT` use the compare-and-set above;
  `If-Match` maps to the version. `DELETE` disables the record and
  clears `Members`. Groups are served when the schedd keeps project
  records.
- The same compare-and-set closes the race AP_SCIM describes for
  conditional writes to Users: the preconditions go into `Requirements`
  over the attributes the ETag covers. The `_userrec_opt_require`
  change AP_SCIM proposes is not needed.

## Multi-AP

- placementd does not choose an AP. It serves the one it runs on (it
  locates the local schedd, and htcondor-api looks for the placementd
  belonging to its own AP, `placementd_discovery.go`). Choosing an AP is
  golang-htcondor's `apassign`, which is unaffected.
- With schedd-direct, each AP's records are its own. SCIM multi-AP
  already fans Users out to every member (`webapi/scim/multiap.go`);
  Groups do not yet (`multiap.go:168-169`) and would fan out the same
  way.
- CHTC now: ap2001 and ap2002 each run a schedd with their own
  htcondor-api; the multi-AP server is not deployed. Per-AP directories
  are enough. Generic accounts shared across APs (not CHTC's case) are
  where path (b)'s single assigner matters.

## Recommended architecture

```
 COmanage / admin UI ──SCIM──▶ htcondor-api ──ENABLE/EDIT/DISABLE_USERREC──▶ schedd records
                                   │   ▲                                         │
 browser / CLI ──OIDC / device──▶  │   └──── mirror-first reads ◀── htcondordb ◀─┘
                                   │
                                   └──mints IDTOKENs (pool key) for the record's account
```

- **Records are the directory.** Owner record: `User`, `Enabled`,
  `DisableReason`, `OsUser`, `SignInIdentities`, `DefaultProject`,
  optional `TokenLevels`, `AccessExpires`, and SCIM's `ScimExternalId`,
  `ScimDeleted`. Project record: `Name`, `Enabled`, `DisableReason`,
  `Description`, `Members`, `MembersVersion`. Attribute names to be
  agreed with HTCondor (open question 2).
- **htcondor-api is the writer**, through one `Directory` (the SCIM
  code) used by SCIM, the admin pages and access approvals. Every write
  uses the daemon credential, as SCIM does today.
- **Sign-in.** `HTTP_API_IDENTITY_MAP=userrec`: compute the sign-in
  identity with the existing placement-identity rules
  (`placement_identity.go`, so existing mapfile lines carry over), find
  the one enabled owner record whose `SignInIdentities` holds it
  (authoritative read at sign-in, mirror for later revalidation), and
  sign in as that account. None: an onboarding session (today's
  placement-only session). Several: refuse, as for ambiguous GECOS.
  Revalidate every 5 minutes, as now.
- **Tokens** as in the section above, all minted by htcondor-api.
- **Site settings.** `PERSISTENT_PROJECT_RECORDS = true`;
  `ALLOW_SUBMIT_FROM_KNOWN_USERS_ONLY = true` where every user is
  provisioned; on generic-account sites, path (b)'s settings.

## Migration off placementd

Each step ships behind `HTTP_API_ACCOUNT_DIRECTORY = records |
placementd` (default `placementd` until step 6), so CHTC switches when
ready.

1. **Records Directory.** Groups over project records with
   compare-and-set; SCIM extension attributes `identities`, `osUser`
   (write at create, read after), `defaultProject`, `levels`;
   path-(b) assigner. Tests against the harness schedd, including the
   `Requirements` compare-and-set.
2. **`userrec` identity strategy** next to `gecos`, `username`,
   `placementd`; same session handling, `placement_owner_scope.go`
   unneeded for UID_DOMAIN accounts.
3. **Local mint for the placement endpoints.** `/placement/me`,
   `/placement/me/token`, `/placement/me/project`, the device shim and
   the fosite device flow with the `placement` scope read records and
   mint locally. Placement-only sessions and their gate stay; they are
   renamed onboarding sessions in the UI only.
4. **Access-request approval** writes records: create the owner record
   (refusing one that exists, unless the admin chose to attach to that
   account), with `SignInIdentities` and `OsUser` per site policy, then
   the project records' `Members` with compare-and-set. The request
   becomes approved when both committed.
5. **Import.** `htcondor-api directory import` reads a placementd
   mapfile (and, where #4942's database exists, its tables) and writes
   records: identities, default project, projects and memberships.
   Dry run by default; reports conflicts (an identity on two accounts,
   an account in another domain).
6. **Switch CHTC**, then make `records` the default. `HTTP_API_IDENTITY_MAP
   = placementd`, the placementd client and the `/placement/admin/*`
   directory routes are deprecated for a release and removed.

## HTCondor changes

None is needed for the recommended path. In order of value:

1. **Generic accounts for pre-created records** (needed only for path
   (a) with `ENABLE_USERREC`-created records): write the account chosen
   at first submit into the record; release an account when its record
   is deleted; refresh the in-memory `OsUser` and the claimed set when
   `EDIT_USERREC` changes `OsUser`; document `AP_GENERIC_OS_USERS`.
   Optional with it: assign at `ENABLE_USERREC` (an option) and return
   the account in the reply; random rather than lexical selection.
2. **Create-only** for `ENABLE_USERREC` (`_userrec_opt_create_only`:
   fail if the record exists). Today create on an existing record
   enables it.
3. **Membership at submit** (optional): when a project record has
   `Members`, refuse a `ProjectName` whose record does not list the
   job's `User`, next to the existing disabled-project check
   (`qmgmt.cpp:5463-5479`). Covers FS and local logins.
4. **Disabled users** (optional): a knob to refuse a disabled user's
   commands beyond `NewCluster`.
5. **Document `PERSISTENT_PROJECT_RECORDS`.**

Each is small. #4942 adds 8,385 lines (a SQLite directory, mapfile
reconcile, two commands, bindings and tests). Its capability-token
change in `daemon_command.cpp` is independent of the placementd and
can go upstream on its own.

## Risks

- **Identities become record attributes**, readable by anyone with READ
  at the schedd and by every htcondordb reader until per-table ACLs
  ([htcondordb#520](https://github.com/htcondor/htcondordb/pull/520))
  land.
- **htcondor-api holds ADMINISTRATOR at the schedd** for record writes,
  as SCIM already requires.
- **Two writers.** `condor_qusers` can change any attribute; a hand edit
  of `Members` or `SignInIdentities` bypasses htcondor-api's checks and
  its compare-and-set.
- **Attribute names** could collide with ones HTCondor adds later;
  agreeing names (or a prefix) avoids it.
- **The `Requirements` compare-and-set is read from the code**, not yet
  exercised; step 1 tests it before anything depends on it.
- **Membership is enforced only at token issuance**, as with
  placementd, until HTCondor change 3.
- **Path (b) depends on one assigner.** A second tool assigning accounts
  on the same AP breaks the free list.
- **Divergence from upstream placementd.** HTCondor may develop
  placementd further; placement-client keeps working through the
  compatibility endpoints either way.

## Open questions for Brian

1. Membership on the project record (proposed) or on the owner record?
2. Attribute names: bare (`Members`, `DefaultProject`) or prefixed, and
   should they be proposed to HTCondor first?
3. After migration, keep placementd as an optional backend or remove
   the integration?
4. Generic accounts: path (b) as the default? Pool knob read from the
   AP's config or kept in htcondor-api's? Show uid/gid in SCIM?
5. User-token lifetime: 1 h refreshable (`htcondor:idtoken`) for new
   clients, 24 h only on the placement-client endpoints?
6. Mapping expiry: an `AccessExpires` attribute, or leave expiry to the
   provisioning system disabling users?
7. #4942: close it, or cut it down to the capability-token change?
8. Drop the display-only authorizations (INSTRUCTOR, labels, colours)?
9. Make sign-in identities provisionable through SCIM (AP_SCIM open
   question 7)? This design assumes yes.
10. Which HTCondor changes to file now: 1 and 2, or also 3 and 4?
