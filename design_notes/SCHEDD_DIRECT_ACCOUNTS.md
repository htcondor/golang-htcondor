# Accounts and projects on the schedd's records, alongside condor_placementd

## Status

Approved design; nothing here is built yet.

htcondor-api uses `condor_placementd` for four things: mapping a
sign-in identity to an AP account, holding project membership,
minting the IDTOKENs users take home, and recording access-request
approvals. Upstream placementd (HTCondor main) has a mapfile and a login
command. The directory commands htcondor-api's admin pages, access
requests and SCIM Groups use (`PLACEMENT_QUERY`, `PLACEMENT_EDIT`,
`PlacementdApiVersion` 2) exist only in
[htcondor/htcondor#4942](https://github.com/htcondor/htcondor/pull/4942),
which is open.

This note adds a second back-end for all four: the schedd's owner and
project records, written by htcondor-api (its SCIM façade, admin pages,
project pages and access approvals) and `condor_qusers`. The placementd
integration stays as it is and remains selectable; nothing here removes
it. The records back-end works against HTCondor main as it is.

It also adds what the records back-end makes possible:

- provisional web access for people outside the site's login groups,
  with expiry, renewal and promotion;
- access approvals for people with no Unix account, who get a generic
  OS account from a pool htcondor-api manages;
- project management in the browser, with members, roles, per-member
  expiry and project leads who manage their own projects;
- SCIM for all of it, and user and project pages whose names no longer
  say "placement".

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
  && TARGET._htc_MembersVersion =?= 7` together with `_htc_MembersVersion = 8`
  applies only if nobody changed the record since version 7. The
  `TARGET.` prefix is required: unscoped names resolve in the command
  ad first, and the command ad carries the new values. Verified against
  a running schedd, which also keeps `_htc_` attributes across a
  restart.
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

Records back-end today: yes for users. For projects, yes for the record;
membership is missing (see Projects).

### (b) Identity to account

- placementd: `PLACEMENTD_MAPFILE` lines `identity account authz
  expiry [projects]` (`placementd.cpp:257-303`), re-read every 300 s.
- htcondor-api: `HTTP_API_IDENTITY_MAP` strategies `gecos`, `username`,
  `placementd` (`idmap/idmap.go:146-160`). The `placementd` strategy
  asks the placementd for the identity's account
  (`placement_identity_map.go:159-245`) and revalidates every 5 minutes
  (`placement_identity_map.go:306-352`).
- schedd: nothing. Records carry no identity.

Records back-end today: no. Needs a record attribute and an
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

Records back-end today: yes, the minting code exists. Missing: project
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

Records back-end today: an enabled record means READ and WRITE. Narrowing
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

Records back-end today: yes, the same as with placementd.

### (f) Access requests

- htcondor-api keeps requests in its own database; approval is one
  `PLACEMENT_EDIT` batch (`placement_access_requests.go:15-25`,
  `handlers_placement_access_requests.go:583-725`). It needs
  `PlacementdApiVersion` 2, i.e. #4942.

Records back-end today: the request store is htcondor-api's already. Only
the approval's write moves, to records.

## Capability matrix

| PlacementD feature | Records back-end equivalent | Gap | Owner |
|---|---|---|---|
| (a) Create/enable/disable account record | SCIM Users / `CreateUserRecord` etc. (already merged) | none | done |
| Refuse a token for a disabled user or project | htcondor-api checks the records when it mints | check at every mint, not only at refresh | golang-htcondor |
| (b) Mapfile identity → account | `_htc_SignInIdentities` on the owner record, read by a new `HTTP_API_IDENTITY_MAP` strategy `userrec` | attribute, strategy, uniqueness check | golang-htcondor |
| Mapping expiry | provisional access with expiry (below) | new | golang-htcondor |
| (d) READ/WRITE grants | enabled record = READ+WRITE; optional `_htc_TokenLevels` narrows | read it at mint | golang-htcondor |
| INSTRUCTOR, labels, colours | not carried over; project leads (below) cover the delegation INSTRUCTOR was for | — | — |
| Projects | project records (need `PERSISTENT_PROJECT_RECORDS = true`, default false and undocumented) | site config | site |
| Membership | `_htc_Members` on the project record; role and expiry in htcondor-api's database | attribute, CAS writes, member metadata | golang-htcondor |
| Membership enforced on jobs | token `project` claim (as placementd does) | local/FS logins unconstrained (as today) | optional HTCondor |
| (c) IDTOKEN for `~/.condor` | `htcondor:idtoken` + `token fetch --idtoken`; placement endpoints mint locally | project scope for grants; re-point `/placement/me/token` and the device shim | golang-htcondor |
| Token log | audit journal `AppTokenIssued` with jti (already written) | a listing | golang-htcondor |
| Token revocation | none in placementd; here: short lifetimes, refresh oracles, mint-time checks, record disabled at expiry | immediate revocation of issued tokens | optional HTCondor |
| (e) OS account | own Unix account, or a generic account htcondor-api assigns at approval (explicit `OsUser`) | pool knob, assigner, quarantine | golang-htcondor |
| (f) Access-request approval | records write instead of `PLACEMENT_EDIT`; admins and leads | port it, lead scope | golang-htcondor |
| Admin directory CRUD (`/placement/admin/*`) | user and project pages over the SCIM `Directory` code | new pages | golang-htcondor |
| Web access for people outside login groups | `db` group source, `access:provisional` | new | golang-htcondor |
| Multi-AP | placementd serves one AP; AP choice is `apassign` | Groups in SCIM multi-AP | golang-htcondor |
| Project list for IRI allocations | SCIM Groups of type project (`IRI_ACCOUNT_DIRECTORY = scim`) | ignore access groups | htcondor-iri |

## Two back-ends

- **`HTTP_API_ACCOUNT_DIRECTORY = placementd | records`**, default
  `placementd`: today's behaviour, unchanged. It decides where directory
  writes go (SCIM, the user and project pages, access approvals) and
  where SCIM Groups and project membership are read from.
- **No placementd daemon.** `HTTP_API_PLACEMENT_DISABLE = true` means
  htcondor-api uses no placementd. With `HTTP_API_ACCOUNT_DIRECTORY` at
  `placementd`, set or by default, the server refuses to start; the
  message names both knobs and says to set
  `HTTP_API_ACCOUNT_DIRECTORY = records`. Records accounts keep every
  token path: placement tokens, the device flow's `placement` scope,
  `htcondor:idtoken` and `token fetch --idtoken`, each checked against
  the record (Tokens below).
- **Identity mapping stays an ordered list.** `HTTP_API_IDENTITY_MAP`
  gains `userrec` next to `gecos`, `username` and `placementd`. Both
  `placementd` and `userrec` may be listed; the first strategy that
  answers wins, and an ambiguous answer stops the chain, as today.
  Listing `userrec` does not require `records`, and the reverse.
- **A session keeps the back-end that mapped it.** A placementd-mapped
  session mints within the placementd's bounds and calls the
  placementd's login for `/placement/me/token`, exactly as now. A
  `userrec`-mapped session mints within its record's bounds and mints
  placement tokens locally.
- **When both are configured** (`records` plus a placementd that
  htcondor-api finds): directory writes go to the records only;
  placementd's directory is read-only from htcondor-api (its admin
  tab stays, under its own name); placement login and the placementd
  identity strategy keep working for the identities its mapfile or
  database holds. The import tool reports identities both back-ends map
  and the account each names; at sign-in the order of
  `HTTP_API_IDENTITY_MAP` decides.
- **Nothing in the placementd paths changes**: its client, the
  `/api/v1/placement/*` routes, the device shim, placement-only
  sessions, and the version-2 directory code for when #4942 merges.

## Record attributes

Every attribute htcondor-api creates on a schedd owner or project record
starts with `_htc_`. The prefix marks it as owned by htcondor-api: other
tools read it and leave it alone, and it keeps these names apart from
HTCondor's own attributes.

| Record | Attribute | Meaning |
|---|---|---|
| Owner | `_htc_SignInIdentities` | sign-in identities mapped to this account (list of strings) |
| Owner | `_htc_DefaultProject` | the project tokens name when none is chosen |
| Owner | `_htc_TokenLevels` | optional narrowing of READ and WRITE |
| Owner | `_htc_ProvisionalExpires` | provisional expiry, epoch seconds (informational) |
| Owner | `_htc_ProvisionalDisabled` | set when htcondor-api disabled the record because provisional access ended |
| Owner | `_htc_CreateNonce` | present only while htcondor-api is creating the record (below) |
| Owner | `_htc_ScimExternalId`, `_htc_ScimDeleted` | SCIM's `externalId` and deletion marker; the merged SCIM code writes `ScimExternalId` and `ScimDeleted` today and moves to the prefixed names, reading the old ones until the next release |
| Project | `_htc_Members` | members, as full `User` values |
| Project | `_htc_MembersVersion` | integer bumped by every membership write, for compare-and-set |
| Project | `_htc_Description` | description |
| Owner, Project | `_htc_CreateTime`, `_htc_CreatedBy` | when and by whom htcondor-api created the record: `admin:<account>`, `lead:<project>:<account>`, `scim:<credential>` or `self` |
| Owner | `_htc_ApprovedBy`, `_htc_ApprovedTime`, `_htc_AccessRequest` | the approval that created the account and its request id |

**Creating a record.** The schedd's create on an existing record enables
it without applying the command's attributes. So htcondor-api creates a
record disabled, carrying a fresh `_htc_CreateNonce`, then enables it
with a compare-and-set on that nonce, which it removes in the same
write. A create that finds the record already there leaves it alone and
answers 409 (a SCIM `uniqueness` conflict). The create and approval
stamps are written in the disabled create and never by an edit; SCIM
shows them read-only (`created`, `createdBy`, `approved`, `approvedBy`,
`meta.created`). Every project create goes through the same path.

Checked against HTCondor main:

- ClassAd identifiers may start with `_` (`src/classad/lexer.cpp:259`;
  golang-classads' lexer accepts the same).
- The record commands merge any attribute except the key, `Enabled`,
  the live counters, `Requirements`, `TargetType` and names starting
  with `_userrec_opt_` (`UpdateUserRecAttributes`,
  `qmgmt.cpp:6713-6767`); golang-htcondor's `checkUserRecordAttrName`
  (`userrec.go:513`) refuses the same set. `_htc_` names pass both.
- HTCondor's only special `_` names are private attributes: those
  starting with `_condor_priv` (`ClassAdAttributeIsPrivateV2`,
  `compat_classad.cpp:2245-2248`), which are left out when an ad is sent
  without private attributes. `_htc_` names are not private: they are
  returned by `QUERY_USERREC_ADS`, written to the job queue log and so
  mirrored to htcondordb, and shown by `condor_qusers -long`.

## Onboarding and provisional access

### Who this is for

A person who signs in with an identity the site accepts
(`HTTP_API_OAUTH2_REQUIREMENTS`) but who is in none of
`HTTP_API_WEBUI_ACCESS_GROUPS` / `HTTP_API_MCP_ACCESS_GROUPS`. Today
they get the access-denied page, or a placement-only session when
`HTTP_API_IDENTITY_MAP` names `placementd`. With this design they get an
onboarding session (today's placement-only session, renamed in the UI),
file an access request, and once approved hold provisional access.

### Database-managed access groups

- **A new group source, `db`**, listed in `HTTP_API_GROUP_SOURCE`
  (`token, db` or `system, db`). It contributes the access groups
  htcondor-api keeps in its own database, with each membership's expiry.
- **Reserved namespace `access:`.** Every database-managed group's name
  is `access:<name>`; the provisional group is `access:provisional`
  (`HTTP_API_PROVISIONAL_GROUP`, default `access:provisional`).
- **Kept apart from site groups.** A session holds two group sets: site
  groups (`token`, `system`, `file:`) and database groups (`db`). A knob
  entry starting with `access:` matches database groups only; any other
  entry matches site groups only. A site group whose name happens to
  start with `access:` (COmanage-style names contain `:`) therefore
  never matches an `access:` entry, cannot be named in these knobs, and
  is logged once when seen. This is also why `db` combines with `token`
  as well as with local sources: the set it fills is separate, so it
  cannot add anyone to a site group.
- **Access only.** Database groups are matched by
  `HTTP_API_WEBUI_ACCESS_GROUPS` and `HTTP_API_MCP_ACCESS_GROUPS` and by
  nothing else. htcondor-api refuses to start (and a reconfigure is
  refused) when an `access:` entry appears in
  `HTTP_API_WEBUI_ADMIN_GROUP`, `HTTP_API_SUPERUSER_GROUP`, the
  `HTTP_API_ANYUSER_*` entitlement knobs, `HTTP_API_PROJECT_LEADS_GROUP`
  or a `%group` in `HTTP_API_PROJECT_LEADS_FILE`.
- **Granting access is a config decision.** `access:provisional` admits
  someone to the web UI only if the operator lists it:
  `HTTP_API_WEBUI_ACCESS_GROUPS = ap2001-login, access:provisional`.
- **Projects never confer groups.** Project membership is never a
  session group from any source, so a project named like an access
  group grants nothing.

### Why `:` and why the namespace cannot be a project

- The schedd accepts any `ProjectName` that is a string with no `"`
  (`qmgmt.cpp:5428-5434`), so no character is excluded there.
- Projects created through htcondor-api (SCIM, the project pages,
  approvals) go through the create path above and compare names
  case-insensitively, as the schedd's project map does, so a case
  variant of an existing project is a conflict. They use the placement
  token path's character set: Unicode word
  characters, `_` and `-`, at most 64 (`sanitizePlacementProject`,
  `handlers_placement_me.go:470`; placement-webapp's rule). `:` is not
  in it, and every `access:` name contains it. SCIM Group create and the
  project pages refuse other names with `400 invalidValue`.
- A job can still create a project record with any name
  (`AddImplicitProjectRecords`, `qmgmt.cpp:7147`). Such a record named
  `access:...` is left out of SCIM Groups, flagged on the project pages,
  and grants nothing: access groups are read from htcondor-api's
  database, never from project records.
- `:` is valid where these names appear: in a SCIM `id`, in a URL path
  segment (RFC 3986 `pchar`), in a comma-separated group knob, and in
  JSON audit records. It is not the knob list separator (`,`), the leads
  file's group marker (`%`) or comment (`#`), or a ClassAd quote.

### Provisional membership

- **Expiry per membership**, required for `access:provisional`. Default
  `HTTP_API_PROVISIONAL_DEFAULT_DURATION` (30 days) from approval, at
  most `HTTP_API_PROVISIONAL_MAX_DURATION` (90 days) ahead at any time.
- **Where the state lives.**
  - htcondor-api's database is authoritative for access-group
    membership and its expiry: it decides web and MCP access and token
    minting.
  - The owner record is authoritative for suspension: `Enabled` and
    `DisableReason`, which the schedd and htcondor-iri read. It also
    carries `_htc_ProvisionalExpires` (epoch seconds), written with each
    grant and renewal, for `condor_qusers` and SCIM readers. It is
    informational; nothing enforces it.
- **When provisional access ends** (expiry, or revocation by an
  administrator), every session lookup and every mint refuses the
  account at once, without waiting for the sweeper. Within a minute the
  sweeper also applies the rest:
  - the membership ends, and with it the web and MCP sessions whose
    access rested on it;
  - htcondor-api stops minting for the account; tokens already issued
    to a provisional account are never longer-lived than its expiry
    (the lifetime is capped, as placementd caps at mapping expiry);
  - the owner record is disabled with `DisableReason = "Provisional
    access expired"` (or `"... revoked"`) and
    `_htc_ProvisionalDisabled = true`, so submits, and
    htcondor-iri, stop as well. Running jobs keep running, as with any
    disable.
- **Reconciling.** The sweeper retries a disable the schedd did not
  take. After a renewal it re-enables a record only when both its
  marker `_htc_ProvisionalDisabled` and its own `DisableReason` are
  still there: a record an administrator disabled or re-disabled for
  another reason stays disabled. Suspending a user, and SCIM enable,
  disable or delete, clear the marker. A record disabled by hand while
  provisional keeps the membership (which still expires on time).
- **`condor_qusers -disable` without `-reason`** on a record the
  sweeper disabled cannot be told apart from the sweeper's own disable:
  `DISABLE_USERREC` writes only `Enabled` and an optional
  `DisableReason`. A renewal can then re-enable it. Admins pass
  `-reason`, or suspend through the users page or SCIM, which clear the
  marker.
- **Membership states**: `active`, `expired`, `revoked`, `promoted`.
  Each membership records `granted_projects`, the projects named by the
  approval that granted it.
- **Extension and renewal.** An administrator sets a new expiry within
  the maximum. A lead may renew only access granted for one of their
  projects (`granted_projects`), current or expired, and never access
  an administrator revoked. A renewal of an ended membership re-enables
  the record as above.
- **Promotion** (administrators only): the provisional membership
  becomes `promoted`, and the person either joins a standing access
  group (`access:<name>` with no required expiry) or relies on a site
  login group they are now in; `_htc_ProvisionalExpires` is removed. Moving a generic-account user to a personal Unix account
  is a separate account change (Still open, 5).
- **Notifications.** The user's pages show the expiry from 14 days
  before it, and the access page explains an expired one. Admins and
  leads see pending requests and memberships expiring within 14 days as
  counts on their pages. Every change is an audit event a site can
  forward. htcondor-api sends no email.
- **Audit.** `app.access.grant`, `app.access.extend`,
  `app.access.promote`, `app.access.expire`, `app.access.revoke`, with
  the actor, the actor's role (`admin` or `lead:<project>`), the target
  account and identity, old and new expiry, and the request id.
  Refused attempts are audited with the reason.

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
  account is checked only at submit. `EDIT_USERREC` changes `OsUser` in
  the job queue, but the schedd's in-memory value is filled only when
  empty (`qmgmt.cpp:1941`), so it takes effect at the next restart.

### Path (a): the schedd assigns from `AP_GENERIC_OS_USERS`

htcondor-api sends `ENABLE_USERREC` with create and no `OsUser`.

- **Configuration.** A comma/space list of account names
  (`configGenericOsUsers`, `schedd.cpp:17717-17736`). Undocumented and
  not in `param_info.in`. No range syntax; `include command : seq -f
  'gen%04g' 1 500 | paste -sd,` can generate the list.
- **When.** Records created after the job queue is loaded get the
  placeholder `<tmp_ap_user>` (`qmgmt.cpp:7049-7051`,
  `schedd.cpp:5237-5239`). The account is chosen at the user's first
  `NewCluster` (`solidify_os_user`, `schedd.cpp:5252-5296`). Until then
  `condor_qusers`, the htcondordb mirror and SCIM show the placeholder.
- **Which.** The first open name of a `std::set`: lexical, not random.
- **Write-back.** When the first submit also creates the record, the
  chosen account is written with it (`MakeUserRec(owni)`,
  `qmgmt.cpp:6872-6879`). For a record created beforehand with
  `ENABLE_USERREC`, the account chosen at first submit is not written to
  the record, which keeps the placeholder. Path (b) does not depend on
  this.
- **Release.** Never on `DELETE_USERREC` or disable; the claimed set is
  recomputed from the records at startup and reconfig. Aborted pending
  creations release theirs (`schedd.cpp:5158-5162`).
- **Exhaustion.** `NewCluster` fails with "No OS user available for AP
  user ..." (ENOSPC).
- **Several schedds** keep separate sets: schedds sharing account names
  hand the same account to different users, and one user gets a
  different account on each AP.

### Path (b): htcondor-api assigns at approval

The records back-end uses this path for anyone without their own Unix
account.

- **Pool.** `HTTP_API_GENERIC_OS_USERS` in htcondor-api's config, or
  `HTTP_API_GENERIC_OS_USERS_KNOB = <name>` to read that knob from the
  AP's config over `DC_CONFIG_VAL` (READ, `daemon_core_main.cpp:4346`),
  as placement-webapp reads `AP_GENERIC_OS_USERS`. Either takes names
  and ranges (`gen%04d:1-500`); a range expands to at most 100000
  names, each at most 64 characters.
- **No overlap with the schedd's pool.** htcondor-api reads the
  schedd's `AP_GENERIC_OS_USERS` from the AP, as a plain list (no
  ranges), and never assigns a name in it. If it cannot read that knob,
  it assigns nothing.
- **Which accounts qualify**, for a pool account and for any explicit
  `OsUser` (approval or SCIM): resolvable on the host through the
  server's own account lookup (SSSD, systemd-userdb, `/etc/passwd`), so
  builds without cgo see directory users; a uid of at least
  `HTTP_API_OS_USER_MIN_UID` (default 1000, which refuses macOS user
  uids such as 501); not root, condor,
  condor_pool, nobody or a `QUEUE_SUPER_USERS` name; not the `OsUser` of
  another record. An explicit SCIM `osUser` may not be a pool account:
  pool accounts are assigned only with `"pool"`.
- **Free list, owned by htcondor-api.** Pool minus every record's
  `OsUser` (`QUERY_USERREC_ADS`; in multi-AP mode, every member's) minus
  quarantined accounts. The record holds the assignment; htcondor-api's
  database holds only the quarantine.
- **Assignment** happens in the approval's write: the owner record is
  created with an explicit `OsUser`, so the assignment is persisted,
  mirrored and visible to `condor_qusers` and SCIM at once.
- **Collisions.** Assignments are serialized by one lock in
  htcondor-api's database (covering several replicas). After the write,
  htcondor-api re-reads records with that `OsUser`; on a duplicate it
  disables the newer record, picks again and audits the retry.
  `condor_qusers -add` with an explicit `OsUser` bypasses the lock, so
  admins use the pages or SCIM on these APs.
- **Release.** Expiry and disable do not release: the record keeps its
  account, so a renewal finds the user's files where they were. An
  administrator retires an account (user page: Retire). Retire first
  disables the record with its own reason, then deletes the record (`DELETE_USERREC`; the schedd disables instead while jobs
  refer to it, and htcondor-api retries the delete) and puts the OS
  account in quarantine until an administrator marks it cleaned
  (`HTTP_API_GENERIC_OS_USER_QUARANTINE`, default: until marked). A
  pending retire is dropped when the user is unsuspended or a SCIM
  write touches the record. SCIM `DELETE` is a deactivation and does not
  release.
- **Exhaustion.** Approval answers 409 with the pool size, and the
  approval form shows how many accounts are free.
- **Schedd settings** for these APs: `AP_GENERIC_OS_USERS` unset or
  disjoint, and `ALLOW_SUBMIT_FROM_KNOWN_USERS_ONLY = true` so every
  submitter was provisioned.

### Sites with per-user Unix accounts (SSSD, LDAP)

`OsUser` is the user's own login. The AP account name is the login
(CHTC: `bbockelm`, not the eppn's `bockelman`); the sign-in identity
mapping bridges the two. Creating the Unix account and its uid belongs
to the site's directory. htcondor-api does not write uid or gid; SCIM
shows `osUser`, and may show uid/gid looked up through NSS (Still open,
1).

## Access requests and approval

- **Filing** is unchanged: an onboarding session files a request naming
  projects and a note (`/api/v1/me/access`, alias of
  `/api/v1/placement/me/request`).
- **Who approves.** An administrator, any request. A lead, a request
  that names one of their projects; the approval adds the person to
  that project only, and needs `db` in `HTTP_API_GROUP_SOURCE` and an
  account that is either the person's own (found by the identity
  strategies) or a pool account.
- **The OS account** must be one of: the identity mapping's account, a
  pool account, or one an admin names and confirms with
  `os_user_verified` (audited). The identity's local part is never used
  as a fallback, and every OS account must resolve on the host.
- **The account.** The approval form proposes, in order:
  1. **Site account**: the account `gecos` or `username` finds for the
     identity (the strategies already configured). Shown to admins and
     leads; only admins may change it.
  2. **Generic account** when there is none. The AP account name
     (`User`) is suggested from the identity (`suggestedPlacementAccount`,
     with `HTTP_API_PLACEMENT_PREFILL_DOMAINS`) and editable by admins;
     `OsUser` is auto-assigned from the pool by default. Admins may pick
     a specific free account from a list; leads get auto-assignment
     only.
  3. **Attach to an existing account**: admins only, chosen explicitly;
     the identity is added to that record's `_htc_SignInIdentities`.
  Reserved accounts (root, condor, `QUEUE_SUPER_USERS`, service
  subjects, `HTTP_API_SCIM_PROTECTED_USERS`) are refused in every case.
- **The write**, in order, each step audited:
  1. owner record created disabled with a `_htc_CreateNonce`, then
     enabled through it (refused if the record exists, unless
     attaching), with `_htc_SignInIdentities`, `OsUser`, `_htc_DefaultProject`,
     `_htc_ProvisionalExpires`;
  2. `access:provisional` membership with its expiry and
     `granted_projects`;
  3. project memberships (`_htc_Members` compare-and-set, plus the member's
     metadata).
  The request is approved when all three committed. A failure after
  step 1 leaves a disabled record and the request back in pending, with
  the error shown.
- **Unmapped users** take path 2 and are approved like anyone else; the
  record's `User` is the suggested name and `OsUser` the pool account.
- **Identities** are stored and matched with the domain (for an
  `user@domain` identity) or the URL scheme and host (for a URL-shaped
  one) case-folded; the rest is compared exactly.

## Tokens

- **Which accounts get tokens.** A records account gets every token
  path: placement tokens (`/api/v1/placement/me/token` and the pdwebapp
  device shim, same names and wire format), the device flow's
  `placement` scope, `htcondor:idtoken` grants and `htcondor-api token
  fetch --idtoken`, which replaces `condor_login`. Each mint checks the
  record: a disabled record, a SCIM-deleted one, or an account whose
  provisional access ended gets no token. This holds with
  `HTTP_API_PLACEMENT_DISABLE = true`, which only means there is no
  placementd daemon.
- **The `project` claim.** An IDTOKEN carries `project` when one is
  known, in this order: the grant's `htcondor:project.<name>` scope
  (`token fetch --project <name>`; not advertised), the project chosen
  for a placement token, or `_htc_DefaultProject`. Membership in that
  project, and the project record being enabled, are verified at every
  mint and refresh.
- **`HTTP_API_TOKEN_REQUIRE_PROJECT`** (default false) refuses every
  mint that would carry no project, including web session and request
  tokens, for records and local accounts alike. Turning it on requires
  every account to have a resolvable project. A placementd account
  keeps the placementd's project, as today.
- **Bound to the project.** A session or grant bound to a project ends
  ("your project membership changed") when that membership ends. It is
  never re-minted without the claim and never moved to another
  project.
- **How HTCondor applies the claim.** The schedd puts the token's
  project in the session (`AuthTokenProject`) and sets each new cluster's
  `ProjectName` from it (`qmgmt.cpp:7286-7288`). Its check that a later
  `ProjectName` change matches the token's project runs only with
  `PERSISTENT_PROJECT_RECORDS = true` (`qmgmt.cpp:5425-5456`), which the
  records back-end requires anyway.
- **Levels.** READ and WRITE, narrowed by `_htc_TokenLevels` when
  present.
- **Lifetimes.** Placement tokens live
  `HTTP_API_PLACEMENT_TOKEN_LIFETIME` (default 24 h, placementd's
  value); `htcondor:idtoken` tokens live as long as the access token
  (1 h by default). Both are capped at provisional expiry. With records
  provisioned up front, set the refresh oracle to
  `schedd-userrec-strict` (`oauth2_oracles.go:371`).
- **Token log.** placementd's `placementd_tokens` is an inventory; no
  daemon consults it when a token is presented. htcondor-api journals
  each issue with its jti (`AppTokenIssued`,
  `handlers_placement_me.go:453-462`).
- **Revocation.** A disabled record stops new tokens at once and makes
  the schedd refuse `NewCluster` (`qmgmt.cpp:3857-3871`). Tokens already
  issued keep authenticating for everything else until they expire,
  with or without placementd. The levers are short lifetimes, the
  expiry cap above, and optionally an HTCondor change (below).

## Projects

### Records

- The schedd keeps no membership. `ProjectName` on a job is the user's
  choice, except that a token with a `project` claim sets it
  (`AddSessionAttributes`, `qmgmt.cpp:7286-7288`) and refuses a
  different one (`qmgmt.cpp:5444-5456`). Submit requirements see the
  schedd ad and the job, not records (`checkSubmitRequirements`,
  `schedd.cpp:21604`). So membership is enforced where placementd
  enforces it: when a token is minted.
- **What the schedd enforces lives in the record**: `_htc_Members = {
  "alice@chtc.wisc.edu", ... }` (full `User` values), `_htc_Description`,
  `Enabled`, `DisableReason`, and `_htc_MembersVersion` for compare-and-set.
  Owner record ≈ passwd entry, project record ≈ group entry. Both are in
  the htcondordb mirror's `users` table, so project reads go mirror-first
  and membership is filterable.
- **Names.** Project names compare case-insensitively; members compare
  exactly, as the schedd compares owner names.
- **What only htcondor-api uses lives in its database**: per member,
  role (`member` or `lead`), expiry, who added them and when. A member
  in `_htc_Members` with no row is a plain member with no expiry (added by
  `condor_qusers` or a SCIM client that sets no extension); a row whose
  member is no longer in `_htc_Members` is removed by the sweeper.
- **Compare-and-set.** A record ad can select its record with
  `Requirements` instead of naming it (`schedd.cpp:3357-3378`), and a
  `Requirements` that matches nothing gives `NumAds = 0`, not an error.
  `Requirements = TARGET.Name == "physics" && TARGET._htc_MembersVersion =?=
  7` plus `_htc_MembersVersion = 8` applies only if the record is still at
  version 7. `TARGET.` is required because unscoped names resolve in the
  command ad first. One command carrying several ads is one transaction
  (`command_act_on_user_ads`, `schedd.cpp:3296`). Verified against a
  running schedd. The same mechanism gives SCIM
  conditional writes on Users without the `_userrec_opt_require` change
  AP_SCIM proposes.
- **Member expiry.** The sweeper removes an expired member from
  `_htc_Members` (compare-and-set) and ends their tokens' use of the project
  at the next mint. The owner record is not touched.

### Project pages

- **`/projects`** (admins: every project; leads: theirs; members:
  theirs, read-only). Search by name, description, member or lead;
  filters for enabled, disabled, and expiring members. Columns: name,
  description, members, leads, state, running and idle jobs (from the
  record's live counters).
- **`/projects/<name>`**: description and state; Members tab with role,
  expiry, added by, and the member's account state (enabled, disabled,
  provisional until ...); Requests tab (pending requests naming the
  project); History tab (the audit events for the project).
- **Actions by role:**

  | Action | Admin | Lead (own project) | Member |
  |---|---|---|---|
  | Create, delete | yes (delete disables a project in use) | — | — |
  | Edit description | yes | yes | — |
  | Disable / enable project | yes | — | — |
  | Add / remove member (existing users) | yes | yes | — |
  | Set or extend member expiry | yes | yes, within `HTTP_API_PROJECT_MEMBER_MAX_DURATION` | — |
  | Appoint / remove leads | yes | — | — |
  | Approve / deny requests naming the project | yes | yes | — |
  | Renew provisional access granted for the project | yes | yes, within the maximum; current or expired, never admin-revoked | — |
  | Promote provisional → standing | yes | — | — |
  | Assign generic account at approval | choose or auto | auto only | — |
  | Read members and history | yes | yes | members list only |

- **The same `Directory` code serves SCIM Groups**, so a project page
  and `GET /scim/v2/Groups/<name>` always agree; the page adds the
  database metadata (roles, expiry), which SCIM shows in the Group
  extension.

### Project leads

**Today** (`webapi/httpserver/project_leads.go`, `docs/operator/auth.md`
"Project leads"): two sources, used together, a session leading the
union:

- `HTTP_API_PROJECT_LEADS_FILE`: one project per line, then its leads,
  separated by whitespace or commas; `%name` is a group (sudoers'
  convention); `#` starts a comment. Re-read within 5 s of a change.
- `HTTP_API_PROJECT_LEADS_GROUP`: a pattern containing `{project}`
  (fixed text required around it); members of the group it names for P
  lead P.
- A bare name in the file matches only the account of that name in
  `UID_DOMAIN`; a qualified one only that account. Leads count only
  under their full account name. Groups are the session's,
  from `HTTP_API_GROUP_SOURCE`, as of login. Leadership is re-checked on
  every action.
- What a lead can do today: superuser mode confined to jobs whose
  `ProjectName` is theirs (hold, release, remove, tail, ssh), and list
  their projects' jobs.

**Added:** a third source, `db`: leads appointed on the project page
(role `lead` in htcondor-api's database). A session leads the union of
all three. The page shows each lead's source; only `db` leads can be
removed there. `access:` groups never make anyone a lead (the startup
check above).

**What a lead may do with membership**, in addition to today's job
powers: the Lead column of the table above, for their own projects
only. A lead may never:

- grant administrator, superuser or any `HTTP_API_ANYUSER_*` power;
- grant any access group other than `access:provisional`, and only by
  approving a request naming their project (with `db` in
  `HTTP_API_GROUP_SOURCE`, for the person's own account or a pool
  account);
- renew provisional access that was not granted for one of their
  projects (the membership's `granted_projects`), or access an
  administrator revoked;
- promote, appoint leads, create, delete or disable projects;
- attach an identity to an existing account, choose an AP account name
  or `OsUser`, or touch a reserved account;
- disable, enable or delete a user record (removing a member from their
  project is the most they can do).

Every lead action is audited with `lead:<project>` as the role and
re-checks leadership at the time of the action.

## SCIM

- **Users**: as merged, plus the extension
  `urn:htcondor:params:scim:schemas:extension:access-point:2.0:User`
  gaining:
  - `identities` (multi-valued string; read-write, admin): the record's
    `_htc_SignInIdentities`;
  - `osUser` (string): written at create only (an explicit account, or
    `"pool"` to have one assigned); read-only after;
  - `defaultProject` (string);
  - `levels` (multi-valued; READ, WRITE);
  - `access` (multi-valued complex: `group`, `expires`): the person's
    database access groups; writing `{"group":
    "access:provisional", "expires": ...}` grants or extends
    provisional access;
  - `provisional` (boolean, read-only), `provisionalExpires` (dateTime,
    read-only).
- **Groups**: one namespace with two types, told apart by the reserved
  prefix and an extension
  `urn:htcondor:params:scim:schemas:extension:access-point:2.0:Group`
  with `type` (`project` or `access`, read-only, set from the id).
  - Projects: `id` and `displayName` are the project name; `members`
    from `_htc_Members`; extension `description`, `enabled`, `disableReason`,
    and per-member `role` and `expires` in a `memberDetails` list.
  - Access groups: `id` and `displayName` are `access:<name>`;
    `members` from htcondor-api's database, each with `expires`.
  - `POST /Groups` decides the type from the name: `access:...` creates
    an access group, anything else a project, which must be a valid
    project name.
  - `filter=urn:...:Group:type eq "project"` (or `"access"`) selects one
    type; htcondor-iri reads projects with it.
- **Why one namespace with a prefix rather than a separate resource
  type:** off-the-shelf provisioning clients manage `/Groups` only, and
  granting provisional access is something they should be able to push.
  The prefix makes the two types disjoint by name (no project can be
  called `access:...`, above), so neither can shadow the other, and the
  extension states the type for clients that read it.
- Writes to access groups need `scim:write` and the per-request admin
  check, like every SCIM write.

## Browser naming

User and group management stops saying "placement". Placement keeps its
name only where it issues placement tokens (`condor_login`, `~/.condor`)
and for the placementd's own directory.

| Today | Becomes | Notes |
|---|---|---|
| Page `/placement` (token, access request) | `/access` (onboarding: request status, provisional expiry) and `/placement` (Placement token, unchanged) | onboarding sessions land on `/access` with either directory |
| Page `/placement/device` | unchanged | token issuance |
| Admin page `/admin/placement`, nav label "Placement" | `/admin/users` ("Users": accounts, Requests tab), `/projects` ("Projects"), `/admin/placement` ("Placement tokens": tokens, authorizations, placementd directory; shown only with a placementd) | |
| Sidebar "Placement token" | unchanged | |
| "Placement-only session" (UI text) | "Onboarding session" | the code and logs keep their names |
| `PlacementRecordDrawer`, "account record" labels | "User" drawer | |
| `/api/v1/placement/me/request` | `/api/v1/me/access` | old path: deprecated alias |
| `/api/v1/placement/me/project` | `/api/v1/me/project` | deprecated alias |
| `/api/v1/placement/admin/requests[...]` | `/api/v1/admin/access-requests[...]` | deprecated alias |
| `/api/v1/placement/records/accounts/{name}[/suspend\|/unsuspend]` | `/api/v1/admin/users/{name}[/suspend\|/unsuspend]` | deprecated alias |
| `/api/v1/placement/records/projects[...]`, `/api/v1/placement/admin/projects[...]` | `/api/v1/projects[...]` (members, leads, requests) | deprecated aliases |
| — | `/api/v1/admin/access-groups[...]` | new |
| `/api/v1/placement/me`, `/me/token`, `/me/device/*`, `status`, `users`, `tokens`, `authorizations`, `login`, `admin/{identities,accounts,authorizations,batch,adopt,adopt-all,history,mapfile-status}` | unchanged, not deprecated | placement-token issuance, and the placementd's own directory, which has no successor; both move with the planned PlacementD rename |
| OpenAPI tag `placement` | `access` (onboarding, requests, access groups), `users`, `projects`; `placement` keeps token issuance and the placementd directory | deprecated aliases listed under the new tags |

**Deprecated paths.** The old user and group management paths above are
deprecated. They keep working, with the same behaviour, as aliases of
their successors. Each is:

- marked `deprecated: true` in the OpenAPI document, with its successor
  named in the operation's description, and listed as deprecated in the
  operator and API docs;
- answered with a `Deprecation` header (RFC 9745), whose value is the
  date the successor shipped (`Deprecation: @1767225600`), and a `Link`
  to the successor (`Link: </api/v1/me/access>;
  rel="successor-version"`);
- logged at most once an hour per path and client, and counted in a
  metric, so operators can see who still uses it.

No `Sunset` header is sent until a removal date is set; removal goes
with the PlacementD rename. Placement-token issuance (`/placement`,
`/placement/device`, `/api/v1/placement/me`, `/me/token`, `/me/device/*`
and the pdwebapp device shim) is not deprecated.

## Multi-AP

- placementd serves the AP it runs on; choosing an AP is
  golang-htcondor's `apassign`, which is unaffected.
- One htcondor-api fronts the set and holds one database: access groups,
  provisional expiry, member metadata, leads and the generic-account
  quarantine are set-wide.
- Record writes (owner records, `Enabled` at expiry, `OsUser`,
  `_htc_Members`) fan out to every member, as SCIM writes do; the sweeper
  retries members that missed one. A generic account is chosen free on
  every member, so a user has the same `OsUser` everywhere.
- Project records exist per AP; SCIM Groups in multi-AP mode (not served
  yet, `webapi/scim/multiap.go:168-169`) merge them by name.
- CHTC now: ap2001 and ap2002 each run their own htcondor-api; per-AP
  directories are enough.

## Plan

Each step ships behind `HTTP_API_ACCOUNT_DIRECTORY = records`; the
default stays `placementd` and no placementd code is removed.

1. **Records Directory**: project records with `_htc_Members` and
   compare-and-set, member metadata, SCIM Group types and User extension
   attributes; tests against the harness schedd.
2. **`userrec` identity strategy** and local minting for
   `userrec`-mapped sessions, including the placement token endpoints.
3. **`db` group source**, `access:` groups, provisional membership with
   the sweeper.
4. **Approvals on records**, generic-account pool and quarantine, lead
   approvals.
5. **Pages**: `/access`, `/admin/users`, `/projects`; route aliases and
   OpenAPI tags; leads' `db` source.
6. **Import**: `htcondor-api directory import` from a placementd mapfile
   or #4942's database into records (identities, default project,
   projects, memberships); dry run by default, reporting identities both
   back-ends would map.

## HTCondor changes

None is needed for this design. In order of value:

1. **Generic accounts for pre-created records**: write the account
   chosen at first submit into the record; release an account when its
   record is deleted; refresh the in-memory `OsUser` and the claimed set
   when `EDIT_USERREC` changes `OsUser`; document `AP_GENERIC_OS_USERS`.
   Optional with it: assign at `ENABLE_USERREC` and return the account in
   the reply; random selection.
2. **Create-only** for `ENABLE_USERREC`: today create on an existing
   record enables it.
3. **Membership at submit** (optional): when a project record has
   `_htc_Members`, refuse a `ProjectName` whose record does not list the
   job's `User`, next to the disabled-project check
   (`qmgmt.cpp:5463-5479`).
4. **Disabled users** (optional): a knob to refuse a disabled user's
   commands beyond `NewCluster`.
5. **Document `PERSISTENT_PROJECT_RECORDS`.**

## Risks

- **Identities become record attributes**, readable by anyone with READ
  at the schedd and by every htcondordb reader until per-table ACLs
  ([htcondordb#520](https://github.com/htcondor/htcondordb/pull/520))
  land.
- **htcondor-api holds ADMINISTRATOR at the schedd** for record writes,
  as SCIM already requires.
- **Two writers.** `condor_qusers` can change any attribute; a hand edit
  of `_htc_Members`, `_htc_SignInIdentities` or `OsUser` bypasses htcondor-api's
  checks, compare-and-set and pool lock.
- **Two back-ends** can map one identity to different accounts; the
  identity-map order decides and the import tool reports the overlap.
- **Lead powers rest on the lead sources.** The pattern source trusts
  whoever names groups at the identity provider (as documented today);
  with membership and approval powers added, that trust covers more.
- **Provisional expiry depends on the sweeper** reaching the schedd;
  web access and minting stop on time regardless, the record disable
  follows when the schedd answers.

## Decisions

Approved:

- Membership: the member list on the project record (`_htc_Members`),
  role and expiry in htcondor-api's database.
- Attribute prefix `_htc_` for every attribute htcondor-api creates on
  schedd records.
- The `access:` namespace with `:` as separator.
- Lead powers as listed, for leads from every source (file, pattern,
  `db`).
- Provisional access: 30 days by default, at most 90 ahead.
- Generic accounts: released only when an administrator retires the
  account, then held in quarantine.
- Notifications in the web UI only.
- SCIM `osUser: "pool"` to have an account assigned.
- The old user and group management paths are deprecated aliases;
  placement-token issuance paths are unchanged.
- `HTTP_API_PLACEMENT_DISABLE = true` means no placementd daemon; with
  `HTTP_API_ACCOUNT_DIRECTORY = placementd` it refuses to start. Records
  accounts keep every token path, checked against the record.
- IDTOKENs carry `project` when known (`htcondor:project.<name>` scope,
  the placement token's chosen project, or `_htc_DefaultProject`),
  membership is verified at every mint, and
  `HTTP_API_TOKEN_REQUIRE_PROJECT` (default false) refuses every mint
  with none.

## Still open

1. Pool knob in htcondor-api's config or read from the AP's? Show
   uid/gid in SCIM?
2. User-token lifetime: 1 h refreshable for new clients, 24 h only on
   the placement token endpoints?
3. Should a lead's extension of provisional access be capped lower than
   an admin's?
4. Drop the display-only authorizations (INSTRUCTOR, labels, colours) in
   the records back-end?
5. Promotion of a generic-account user to a personal Unix account:
   rename the AP account, or a new account with history kept apart?
6. Which HTCondor changes to file now: 1 and 2, or also 3 and 4?
