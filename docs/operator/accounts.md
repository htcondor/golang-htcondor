---
title: Accounts on the schedd's records
audience: operator
order: 102
---

# Accounts on the schedd's records

The server can keep accounts and projects in the schedd's own owner and
project records instead of in condor_placementd's directory. Part of the
[HTTP API + MCP server](index.md) documentation; [Placement](placement.md)
describes the placementd back-end, which stays available.

## Choosing the account directory

| Setting | Meaning |
|---|---|
| [`HTTP_API_ACCOUNT_DIRECTORY`](config.md#http_api_account_directory) | `placementd` (the default) or `records`. Decides where SCIM, the user and project pages and access approvals write, and where SCIM Groups and project membership are read from. Any other value refuses to start. Read at startup. |

With `records`, the placementd's directory is not written: SCIM creates
no placementd account for a new User. The placementd's identity
mapping, login and placement tokens keep working for the identities it
maps.

`HTTP_API_PLACEMENT_DISABLE = true` with `HTTP_API_ACCOUNT_DIRECTORY`
at `placementd`, set or by default, refuses to start. The message names
both settings and says to set `HTTP_API_ACCOUNT_DIRECTORY = records`.

The schedd keeps project records only with
`PERSISTENT_PROJECT_RECORDS = true` in its configuration.

## What the schedd must allow

The server reads records with `QUERY_USERREC_ADS`, which the schedd
authorizes at READ. It writes them with `ENABLE_USERREC`,
`EDIT_USERREC` and `DISABLE_USERREC`, which the schedd authorizes at
ADMINISTRATOR. It reads the schedd's `QUEUE_SUPER_USERS`,
`AP_GENERIC_OS_USERS` and the knob `HTTP_API_GENERIC_OS_USERS_KNOB`
names with `DC_CONFIG_VAL`, which the schedd authorizes at READ.

These calls are not made with the daemon's own credential. The server
mints a ten-minute IDTOKEN with
[`HTTP_API_SIGNING_KEY`](config.md#http_api_signing_key), limited to
READ and ADMINISTRATOR, for the identity
[`HTTP_API_SCHEDD_ADMIN_IDENTITY`](config.md#http_api_schedd_admin_identity)
names. The default is `condor@$(UID_DOMAIN)`. The schedd's
`ALLOW_READ` and `ALLOW_ADMINISTRATOR` must both admit that identity,
and the signing key must be one the schedd verifies. At startup the
server logs the identity it uses.

Without a signing key and `TRUST_DOMAIN`, the server makes these calls
with the daemon's own credential, and the schedd must grant that
identity READ and ADMINISTRATOR instead.

A refusal appears on the Users and Projects pages as
`command 540 refused by the peer (DENIED)`, naming the identity the
schedd authenticated. A refused configuration read is
`command 60007 refused by the peer (DENIED)`, on the Generic accounts
tab and in the log line "Could not read the schedd's queue superusers".

## Record attributes

Every attribute this server creates on a schedd record starts with
`_htc_`. Other tools read these attributes and leave them alone;
`condor_qusers -long` shows them, and the htcondordb mirror carries them.

| Record | Attribute | Meaning |
|---|---|---|
| Owner | `_htc_SignInIdentities` | sign-in identities mapped to this account (list of strings) |
| Owner | `_htc_DefaultProject` | the project offered first where one is chosen; put in a token only when chosen, or when a project is required and none was chosen |
| Owner | `_htc_TokenLevels` | optional narrowing of READ and WRITE (list) |
| Owner | `_htc_ProvisionalExpires` | provisional expiry, epoch seconds (informational) |
| Owner | `_htc_ProvisionalDisabled` | set when this server disabled the record at expiry |
| Owner | `_htc_ScimExternalId`, `_htc_ScimDeleted` | SCIM's `externalId` and deletion marker |
| Project | `_htc_Members` | members, as full `User` values (list) |
| Project | `_htc_MembersVersion` | integer bumped by every membership write |
| Project | `_htc_Description` | description |
| Owner, project | `_htc_CreateTime`, `_htc_CreatedBy` | when this server created the record (epoch seconds), and who and how: `admin:<account>`, `lead:<project>:<account>`, `scim:<credential>`, or `self` |
| Owner | `_htc_ApprovedBy`, `_htc_ApprovedTime`, `_htc_AccessRequest` | on a record an access approval created: the approver (`admin:<account>` or `lead:<project>:<account>`), when, and the request's id |
| Owner, project | `_htc_CreateNonce` | present only while this server creates the record |

The creation and approval attributes are written in the same command
that creates the record, so a record this server made never lacks them,
and no later edit changes them. SCIM shows them read-only as the
extension's `created`, `createdBy`, `approved` and `approvedBy`, and
`created` as `meta.created`; a SCIM write that sets them is refused. The
admin pages show them.

Records written before the prefix carry `ScimExternalId` and
`ScimDeleted`. They are read under those names where the prefixed name
is absent, until the next release; a SCIM write that sets either moves
it to the prefixed name.

An administrator can set the owner attributes with `condor_qusers`:

```
condor_qusers -edit alice@ap.example '_htc_SignInIdentities = {"alice@idp.example"}'
```

## Mapping sign-ins (userrec)

`userrec` in [`HTTP_API_IDENTITY_MAP`](config.md#http_api_identity_map)
maps a sign-in identity to the owner record whose
`_htc_SignInIdentities` lists it. The identity is the one
[`HTTP_API_PLACEMENT_IDENTITY_CLAIMS`](config.md#http_api_placement_identity_claims)
derives from the provider's claims. Identities are stored and compared
with the domain of a scoped identity (`user@domain`) and the scheme and
host of a URL identity lower-cased; the rest, such as the user part,
compares exactly, case included.

- The list is ordered, as with `placementd`: the first strategy that
  maps the sign-in wins. `userrec` and `placementd` may both be listed.
  Listing `userrec` does not require `HTTP_API_ACCOUNT_DIRECTORY =
  records`, and the reverse.
- A record that lists the identity but cannot be signed in as stops the
  list: the record is disabled, it holds no level (`_htc_TokenLevels =
  {}`), or two records list the identity. A strategy later in the list
  is not tried. A record SCIM has deleted is ignored.
- The session signs in as the record's `User`. Its tokens carry READ and
  WRITE, or the levels `_htc_TokenLevels` names. A session starts with
  no project selected, whatever `_htc_DefaultProject` says; its tokens
  carry a `project` claim only after the person selects one in the web
  UI, and selecting "No project" removes it. With
  `HTTP_API_TOKEN_REQUIRE_PROJECT = true` the session starts with
  `_htc_DefaultProject`, else the account's only project, and "No
  project" is not offered. With neither, the session starts with none:
  its API requests, other than share links, are answered `409` with
  error `project_required` until the person selects a project. OAuth2 grants the session
  approves do not take the selection (see
  [The project claim](#the-project-claim)). A project is offered when
  its record is enabled and lists the account in `_htc_Members`;
  `_htc_DefaultProject` comes first when it is one of them.
- When the records cannot be read, the sign-in is refused with a
  message saying so; later strategies are not tried.
- The records are read at every mint, for request tokens, OAuth2 grants
  the session approves, and placement tokens. A record that is disabled,
  deleted, no longer lists the identity, or names another account ends
  the session at the next mint; changed levels apply at once. A session
  or grant bound to a project the account is no longer a member of (or
  whose record is disabled) is refused and ended with "your project
  membership changed": it never mints without its project, which the
  schedd would read as any project, nor moves to another. Sign in again
  to choose one. When the schedd cannot be asked, the mint fails and the
  session stays.
- An account of `UID_DOMAIN` may be signed in to both locally (`gecos`,
  `username`) and through its record. OAuth2 grants approved from either
  sign-in work, and carry the levels the record allows. The grants a
  local sign-in approved end when the record is disabled, not when an
  identity is removed from it.
- Groups come from the system, as for a placementd account, when
  `HTTP_API_GROUP_SOURCE` reads them there.
- Such an account has no local account behind it here, so features that
  act as a local account (the SSH gateway, superuser mode) are not
  offered to it, as for a placementd account.

## Provisional access

Database access groups give web and MCP access to people outside the
site's login groups, with an expiry. They live in this server's database.

| Setting | Meaning |
|---|---|
| [`HTTP_API_GROUP_SOURCE`](config.md#http_api_group_source) | List `db` (for example `token, db` or `system, db`) to turn database access groups on. |
| [`HTTP_API_PROVISIONAL_GROUP`](config.md#http_api_provisional_group) | The group an access approval grants. Default `access:provisional`. A name outside `access:` refuses to start. Read at startup. |
| [`HTTP_API_PROVISIONAL_DEFAULT_DURATION`](config.md#http_api_provisional_default_duration) | Expiry from approval when none is given. Default `720h` (30 days). Read at startup. |
| [`HTTP_API_PROVISIONAL_MAX_DURATION`](config.md#http_api_provisional_max_duration) | How far ahead an expiry may be set at any time. Default `2160h` (90 days). A default longer than this refuses to start. Read at startup. |

A database access group admits somebody only where an access setting
names it:

```
HTTP_API_GROUP_SOURCE = token, db
HTTP_API_WEBUI_ACCESS_GROUPS = ap-login, access:provisional
```

- **Two group sets.** Every database group is named `access:<name>`. An
  entry of `HTTP_API_WEBUI_ACCESS_GROUPS` or `HTTP_API_MCP_ACCESS_GROUPS`
  that starts with `access:` matches database groups only; any other
  entry matches site groups only. A site group whose name starts with
  `access:` matches no setting, and is logged once.
- **Access only.** An `access:` entry in any other group setting --
  `HTTP_API_WEBUI_ADMIN_GROUP`, `HTTP_API_SUPERUSER_GROUP`,
  `HTTP_API_ANYUSER_READ_GROUPS`, `HTTP_API_ANYUSER_WRITE_GROUPS`,
  `HTTP_API_PROJECT_LEADS_GROUP`, `HTTP_API_MCP_READ_GROUPS`,
  `HTTP_API_MCP_WRITE_GROUPS`, `HTTP_API_WEBUI_APP_ONLY_GROUP`,
  `HTTP_API_SITE_AGENT_GROUPS` or `HTTP_API_JOB_IDTOKEN_GROUPS` -- or a
  `%access:` group in `HTTP_API_PROJECT_LEADS_FILE`, refuses to start; a
  reconfigure that adds one is refused and the running value kept. The
  leads file skips such a group when it is re-read.
- **Memberships** belong to the account (`user@domain`), each with its
  expiry. Provisional access always has one: the default from approval,
  at most the maximum ahead. Other groups may have none.
- **At expiry**, the membership stops counting at once. Until it is
  renewed or promoted, the account's sessions end at their next lookup,
  whatever groups they signed in with, and the server mints it no token:
  no request or session token, no placement token, no IDTOKEN for an
  OAuth2 grant, and no refresh. The same holds once an administrator
  revokes provisional access. Tokens minted earlier never outlive the
  expiry they were minted under. Within 30 seconds the
  sweeper marks it expired, ends the sessions it admitted and disables
  the owner record with `DisableReason = "Provisional access expired"`
  and `_htc_ProvisionalDisabled = true`. Running jobs keep running. A
  record that was already disabled is left as it is and not marked. A
  disable the schedd does not take is retried.
- **Renewal** (a new expiry within the maximum) re-enables the record
  only when it still carries `_htc_ProvisionalDisabled` and the sweeper's
  `DisableReason`. Suspending a user here, or disabling, enabling or
  deleting one through SCIM, removes `_htc_ProvisionalDisabled`, and so
  does `condor_qusers -disable -reason "..."` by replacing the reason. A
  record an administrator disabled that way stays disabled. A renewal
  that lands while the sweeper is disabling the record has the disable
  undone.
- **Limitation.** `condor_qusers -disable` *without* `-reason` on a record
  the sweeper already disabled changes nothing the schedd keeps, so it
  cannot be told apart from the sweeper's disable, and a renewal (by an
  administrator or a lead) re-enables the record. To suspend such an
  account, pass `-reason`, or use the users page or SCIM.
- **Promotion** moves provisional access to a standing group with no
  expiry, or ends it once a site login group admits the account;
  `_htc_ProvisionalExpires` is removed. Provisional access that expired or
  was revoked can be promoted too.
- `_htc_ProvisionalExpires` on the owner record carries the expiry for
  `condor_qusers` and SCIM readers; nothing enforces it.
- `GET /api/v1/auth/me` lists the account's memberships with their
  expiry, for the pages to show.
- Every change is an audit event: `app.access.grant`, `app.access.extend`,
  `app.access.promote`, `app.access.expire`, `app.access.revoke`, with the
  actor, the role (`admin`, `scim`, `system`), the account, and the old
  and new expiry. Creating or deleting a group is `app.access.group_create`
  or `app.access.group_delete`. A refused or failed change is recorded
  with the reason.

### Administration

Administrators manage memberships at `/api/v1/admin/access-groups`:

| Request | Does |
|---|---|
| `GET /api/v1/admin/access-groups` | the groups, with current members and those expiring within 14 days |
| `POST /api/v1/admin/access-groups` `{"name": "access:staff", "description": "..."}` | create a standing group |
| `DELETE /api/v1/admin/access-groups/{group}` | delete a group with no current members |
| `GET /api/v1/admin/access-groups/{group}/members` | its memberships, ended ones included |
| `PUT /api/v1/admin/access-groups/{group}/members/{account}` `{"expires_at": "..."}` or `{"days": 30}` | grant, or move the expiry |
| `DELETE /api/v1/admin/access-groups/{group}/members/{account}` | end the membership; its sessions end at once |
| `POST /api/v1/admin/access-groups/access:provisional/members/{account}/promote` `{"to": "access:staff"}` | move provisional access to a standing group, or with no `to`, end it |

SCIM writes memberships through the User extension's `access` attribute.

## Access requests on the records

With `HTTP_API_ACCOUNT_DIRECTORY = records`, onboarding needs no
placementd: somebody whose sign-in maps to no account gets an onboarding
session, lands on `/access`, and files an access request there
(`/api/v1/me/access`). An administrator approves it on the Users page's
Requests tab (`/admin/users`) or with
`POST /api/v1/admin/access-requests/{id}/approve`.

An invite link, `/access?project=NAME`, works for everybody, and keeps its
query through sign-in. Somebody without an account gets the request form
with the project named; they can change the list, and still file the
request. Somebody with an account asks to join the project (see
[Join requests](#join-requests)), or is told they are in it already.
`project` may repeat or hold a comma-separated list, at most 10 names; a
name that is not a project name (letters, digits, `_`, `-` and `.`, not
starting with `.`, at most 64) is dropped. An administrator or the
project's lead gets the link and its QR code (PNG or SVG) from **Invite
link** on the project at `/projects`.

`GET /api/v1/admin/access-requests/{id}/proposal` is what the form
proposes: the person's own account when the local identity strategies
(`gecos`, `username`) find one for the sign-in, else an account name
suggested from the identity, numbered past the names the owner records
hold (see [Placement](placement.md) and
[`HTTP_API_PLACEMENT_PREFILL_DOMAINS`](config.md#http_api_placement_prefill_domains)),
with a generic OS account, and how many generic accounts are free.

A request keeps what the identity provider said about the person at
sign-in, from a fixed list of identity claims: `eppn`, `eptid`, `email`,
`email_verified`, `given_name`, `family_name`, `name`, `idp`, `idp_name`,
`affiliation`, `ou`, `sub`, `iss` (the request's `sign_in`). They are for
the person deciding it; nothing matches a sign-in to an account by them.
An email the provider did not mark verified shows as unverified. The list
(`GET /api/v1/admin/access-requests`) gives each pending request its
`proposed` account (at most 50 per listing): the AP account, the OS
account, and whether the account exists already. The Requests tab marks
requested projects that have no project record; approving creates them
(step 3 below). The dashboard shows administrators the requests waiting,
and a project lead those naming a project they lead.

An administrator may edit a pending request before deciding it
(`POST /api/v1/admin/access-requests/{id}/edit`, the Edit button on the
Requests tab): its projects, default project, AP account, OS account
(the site account, `"pool"`, or a name)
and a comment for the other administrators. Each value is checked as an
approval checks it. The requester's projects and note are kept as they
filed them; each edit is recorded with who made it, when, and the values
before and after (`edits`, oldest first), and audited
(`app.placement.access_request`, reason `edit`, with the fields changed).
The latest edit's values (`current`) are what the approval form starts
from, the `proposed` account, the projects marked as missing, the
projects a lead's view and approval go by, and the projects the
requester sees on `/access`, with a note that an administrator changed
the request. An edit names the `revision` it was made from, and an
approval may: either is refused with `409` when the request was edited,
decided or withdrawn since.

The approval's body names the AP account (`account`, `user@domain`), the
OS account (`os_user`: a name, `"pool"`, or empty for the person's own
account or else the pool),
`projects`, `default_project`, the provisional expiry (`expires_at`), and `attach_to_existing` to add the identity to an
account that exists already. Reserved accounts (root, condor,
`QUEUE_SUPER_USERS`, service subjects, `HTTP_API_SCIM_PROTECTED_USERS`)
are refused. The OS account is never an existing account of this host
for somebody it may not belong to: it is the one the site's identity
mapping (`gecos`, `username`) gives this identity, a generic account, or
one the administrator names and confirms is the person's own
(`os_user_verified`, audited). It must also pass the rules under
[OS accounts](#os-accounts). With none of these, the approval is refused;
the account name's local part is not used. A refused or incomplete
approval is audited with the reason. The approval writes, in order:

1. the owner record, with `_htc_SignInIdentities`, `OsUser`,
   `_htc_DefaultProject` and `_htc_ProvisionalExpires` (refused when the
   record exists, unless attaching);
2. the provisional access membership with its expiry. An account attached
   to keeps the access it has, with no expiry added or moved, unless that
   access has ended: it is then renewed;
3. the project memberships, added to each project record's
   `_htc_Members` by compare-and-set on `_htc_MembersVersion`. A project
   with no record gets one, which needs `PERSISTENT_PROJECT_RECORDS =
   true`.

The request is approved when all three have committed. A failure after
the record is written leaves the record disabled and the request
pending, with the error shown. A record the approval did not create --
one created meanwhile -- is left as it was and the approval answers
`409`. Project names match whatever their case, as the schedd keeps them,
and adding a member never enables a disabled project.

The Requests tab approves several pending requests at once: select
them, or all, then **Approve selected**, with one provisional duration
and comment. Each is approved as above, as it stands (the latest edit's
values, else the `proposed` ones), at most four at a time; a failure
shows on its row and the others go on. A request with no proposed
account, a proposed account that exists already, or no OS account cannot
be selected; approve it on its own.

## Generic accounts

| Setting | Meaning |
|---|---|
| [`HTTP_API_GENERIC_OS_USERS`](config.md#http_api_generic_os_users) | The pool: names and ranges, e.g. `gen%04d:1-500`. The accounts must exist on the access point. At most 100000 names in all, each at most 64 characters. A value that does not parse refuses to start. Read at startup. |
| [`HTTP_API_GENERIC_OS_USERS_KNOB`](config.md#http_api_generic_os_users_knob) | Read the pool from this knob of the access point's configuration instead. Not with the one above. Read at startup. |
| [`HTTP_API_GENERIC_OS_USER_QUARANTINE`](config.md#http_api_generic_os_user_quarantine) | How long a retired account stays out of the pool when nobody marks it cleaned. Unset: until marked cleaned. Read at startup. |

- **Free accounts** are the pool minus every owner record's `OsUser`
  minus the quarantine. The record holds the assignment, so it is
  visible to `condor_qusers` and SCIM at once; the database holds only
  the quarantine.
- **Never the schedd's.** Names in the schedd's own
  `AP_GENERIC_OS_USERS` (a plain list) are never assigned (logged). While
  that knob cannot be read from the access point, no generic account is
  assigned and the approval form says why. Set that knob unset
  or disjoint on these access points, and set
  `ALLOW_SUBMIT_FROM_KNOWN_USERS_ONLY = true` so every submitter was
  provisioned.
- **Assignment** happens in the approval's write (or for a SCIM User with
  `osUser: "pool"`), under a lease in the database, so replicas sharing
  it never hand out the same account. Afterwards the records are read
  again; a duplicate (an `OsUser` set by hand, which bypasses the lease)
  removes the new record and picks again, and is audited. On these
  access points administrators assign accounts through the pages or SCIM
  rather than `condor_qusers -add` with an explicit `OsUser`.
- **Exhaustion** answers `409` with the pool's size; the approval form
  shows how many are free.
- **Only through the pool.** A SCIM `osUser` naming a pool account is
  refused; ask for `"pool"`. An administrator may pick a free one on the
  approval form.
- **Release.** Expiry and disable keep the account, so a renewal finds the
  user's files where they were. Only retiring the user frees it:
  `POST /api/v1/admin/users/{account}/retire` deletes the record (the
  schedd disables it instead while jobs refer to it, and the delete is
  retried while the record stays disabled for the retire; unsuspending
  it, enabling it with `condor_qusers`, disabling it for another reason
  or writing it through SCIM drops the retire), ends the account's access
  memberships and puts the generic
  account in quarantine. `GET /api/v1/admin/generic-accounts` lists the
  pool and the quarantine; `POST
  /api/v1/admin/generic-accounts/{os_user}/cleaned` releases an account
  once its files are dealt with. A SCIM `DELETE` is a deactivation and
  releases nothing.

### Editing an account

`GET` and `POST /api/v1/admin/users/{account}/edit` (the **Edit** button on
the Users tab) change an existing account's projects, default project,
sign-in identities and expiration:
`add_projects` and `remove_projects` edit each project's `_htc_Members` by
compare-and-set, and `default_project` sets or (as `""`) clears
`_htc_DefaultProject`, which must be one of the account's projects after
the edit. Joins go first, then the default, then leaves; each step is
audited, and a failure names the step and what was done before it.
Reserved accounts are refused. With `HTTP_API_ACCOUNT_DIRECTORY =
placementd` the endpoint answers `501`.

`remove_identities` takes sign-in identities off `_htc_SignInIdentities`,
by compare-and-set. The sessions that signed in through a removed identity
end, its OAuth2 grants end at their next refresh, and the person may
request access again. The account, its jobs and its other identities are
untouched.

`expires_at` sets when the account expires, at most
`HTTP_API_PROVISIONAL_MAX_DURATION` ahead, and `""` clears it. It is the
account's [provisional access](#provisional-access), so any account may be
given one, and at that time it is disabled whichever identity or strategy
signs in to it. Clearing it leaves the account enabled, and enables one
that expired. It needs `db` in `HTTP_API_GROUP_SOURCE`.

The Unix account is shown, not changed.

## Projects

With `HTTP_API_ACCOUNT_DIRECTORY = records`, projects are the schedd's
project records (`PERSISTENT_PROJECT_RECORDS = true` on the schedd), and
the `/projects` page and `/api/v1/projects` manage them.

- **The record holds what the schedd enforces**: `_htc_Members` (full
  `User` values), `_htc_Description`, `Enabled`, `DisableReason`, and
  `_htc_MembersVersion`, which every membership write bumps by
  compare-and-set: a write whose version moved is retried on a fresh
  read. A token names a project only when its record is enabled and
  lists the account.
- **This server's database holds the rest**: each member's role
  (`member` or `lead`), expiry, and who added them. A member listed with
  no row (added by `condor_qusers` or a SCIM client) is a plain member
  with no expiry. At a member's expiry, no token names the project from
  then on, and within 30 seconds the sweeper removes the member from
  `_htc_Members`; the owner record is not touched.
- New project names are letters, digits, `_`, `-` and `.`, not starting
  with `.`, at most 64, so no project can be named like an access group. A record a job created with
  an `access:` name is flagged on the page and grants nothing.
- The page lists each project's running, idle and held jobs. An open
  project shows the schedd's usage counters for it (`HourlyJobs*` and
  `DailyJobs*` on the record: slot hours, jobs started, held, failed to
  start and requeued) for the last 24 hours and the completed days
  before them, and links to its jobs.

| Setting | Meaning |
|---|---|
| [`HTTP_API_PROJECT_MEMBER_MAX_DURATION`](config.md#http_api_project_member_max_duration) | How far ahead a lead may set a member's expiry. Unset uses `HTTP_API_PROVISIONAL_MAX_DURATION` (default `2160h`, 90 days). Administrators may set any expiry, or none. Read at startup. |

### Join requests

Somebody with an account asks to join a project from its invite link
(`/access?project=NAME`, or `POST /api/v1/projects/{project}/join`), and
may withdraw the request while it is pending. An account has at most one
open request per project.

The request is listed with the access requests naming the project, on the
project at `/projects` and on the Requests tab, marked as a join by an
existing account (`kind` is `join`, and `account` names it). An
administrator or a lead of the project approves or denies it; a denial
takes a reason, which the requester sees. Approving adds the account to
the project's members and changes nothing else. The membership expires
as provisional access does: `HTTP_API_PROVISIONAL_DEFAULT_DURATION` from
approval unless the approver sets another date. A lead's date is at most
`HTTP_API_PROJECT_MEMBER_MAX_DURATION` ahead. An administrator may clear
it afterwards on the project page. Decisions are audited as
`app.placement.access_request` with `Kind = "join"`.

### Leads

A session leads the union of three sources: `HTTP_API_PROJECT_LEADS_FILE`,
`HTTP_API_PROJECT_LEADS_GROUP` (see [Project leads](auth.md#project-leads)),
and leads an administrator appoints on the project page (`db`). Leadership
is re-checked at every action. Database access groups never make anyone a
lead.

| Action | Admin | Lead (own project) | Member |
|---|---|---|---|
| Create, delete (a project jobs still name is disabled) | yes | — | — |
| Edit description | yes | yes | — |
| Disable or enable | yes | — | — |
| Add or remove members (existing users) | yes | yes, not leads | — |
| Set or extend a member's expiry | yes | yes, within the maximum | — |
| Appoint or remove leads | yes | — | — |
| Approve requests naming the project | yes | yes | — |
| Approve or deny requests to join the project | yes | yes, expiry within the maximum | — |
| Extend provisional access of the project's members | yes | yes, within the maximum, when an approval naming the project granted it and no administrator ended it | — |
| Read members | yes | yes | the list only |

A lead may never grant administrator, superuser or anyuser powers; grant
an access group other than provisional access, and that only by
approving a request naming their project (or renewing it for a member
who held it); promote; appoint leads; create, delete or disable projects;
attach an identity to an existing account, choose an account name or an
OS account; or disable, enable or delete a user record. A lead's approval
uses the proposed account and an automatically assigned OS account (an
administrator's choices, when an edit of the request made them), and
adds the person to that project only. A request an administrator edited
no longer naming the project is out of the lead's view and refused. It needs provisional access
(`HTTP_API_GROUP_SOURCE` lists `db`), and an OS account that is the
person's own, as the local identity strategies find it, or one from the
generic pool; otherwise an administrator approves. A lead's renewal never
re-enables a record an administrator suspended. Every lead action is audited with
the role `lead:<project>`, refused attempts included.

`/projects` opens with the pending requests you may approve, by project:
an administrator's are those naming any project with a record, a lead's
those naming a project they lead. The count shows beside **Projects** in
the menu, and per project in the **Requests** column; **With requests**
keeps only the projects that have some. An administrator's **Approve**
opens the same form as the Requests tab of `/admin/users`, with every
project the request names. A lead's approves at once, for the project
the request is listed under only, and closes the request; the row says so
when the request names others. An approval is refused with `409` when the
request was edited since the page showed it. Only an administrator
denies, and that refuses the request for every project it names. The same list is
`GET /api/v1/project-requests`, and its size
`GET /api/v1/project-requests/count`.

### SCIM Groups

With the records as the directory, SCIM Groups are the project records and
the database access groups, in one namespace, typed by the extension's
`type`: `access:<name>` is an access group, anything else a project.
`filter=urn:htcondor:params:scim:schemas:extension:access-point:2.0:Group:type eq "project"`
selects one type. Project members come from `_htc_Members` (membership
writes are a compare-and-set; an `If-Match` write that lost the race is
`412`), with each member's `role` and `expires` in `memberDetails`. An
access group's members are its memberships; adding a member grants it
(provisional access with the default expiry), removing one ends it.

## Pages

| Page | For |
|---|---|
| `/access` | An onboarding session lands here to request access and follow its request; a provisional account sees when its access ends. Every page shows provisional access ending within 14 days. |
| `/admin/users` | Administrators: **Users** (owner records: edit projects and default project, suspend, unsuspend, retire), **Requests** (access requests), **Generic accounts** (the pool and its quarantine). |
| `/projects` | Administrators, leads and members; see [Projects](#projects). |
| `/admin/placement` | **Placement tokens**: the placementd's tokens, authorizations and directory, offered only where a placementd answers. |

## OS accounts

An OS account named for a user -- a SCIM `osUser`, or an approval's --
may not be root, condor, condor_pool, nobody or one of the schedd's
`QUEUE_SUPER_USERS`. When this host knows the account (through SSSD,
systemd-userdb or `/etc/passwd`), its uid must be at least
[`HTTP_API_OS_USER_MIN_UID`](config.md#http_api_os_user_min_uid)
(default 1000); a name this host does not know is accepted. One no other record already runs jobs as:
a second user naming it is `409 uniqueness`. The default minimum refuses
typical macOS user accounts, whose uids start at 501; lower it on such
hosts.

## Placement tokens

For an identity the records map, `/api/v1/placement/me` and
`/api/v1/placement/me/token` answer from the record, and this server
mints the token itself with the pool signing key: the record's account,
the asked-for levels among the record's, and the chosen project, which
must be one offered above. An account with no project gets a token with
no `project` claim. The device flow (`placement-client`) works the same
way.

| Setting | Meaning |
|---|---|
| [`HTTP_API_PLACEMENT_TOKEN_LIFETIME`](config.md#http_api_placement_token_lifetime) | How long such a token lives. Default `24h`, placementd's own lifetime. A token never outlives the account's access. A value without a unit refuses to start. Read at startup. |

`HTTP_API_PLACEMENT_DISABLE = true` turns off the placementd, not these:
for records accounts the placement token endpoints, the device flow,
`htcondor:idtoken` grants and `htcondor-api token fetch --idtoken` stay
on. Every mint reads the record; a disabled or SCIM-deleted record gets
no token of any kind.

## The project claim

An IDTOKEN this server issues -- a placement token, the token of an
`htcondor:idtoken` grant (so `htcondor-api token fetch --idtoken`), the
tokens presented to the schedd for web, REST, MCP and SSH gateway
requests, and the [credential for the access
point](interactive.md#submitting-from-inside-a-job) stored for jobs --
carries a `project` claim when a project was asked for:

- a placement token's project;
- a grant's project limit: the project chosen on the consent page, or
  its `htcondor:project.<name>` scope, which `token fetch --project
  <name>` adds;
- for the web UI's own requests, the project the session selected.

With none asked for, the token carries no claim, so the schedd's
transforms and policy decide a job's `ProjectName`.
`_htc_DefaultProject` is not used. With
`HTTP_API_TOKEN_REQUIRE_PROJECT = true`, a token with none asked for
names the account's `_htc_DefaultProject` when the account may use it,
else the account's only project; with neither the mint is refused.

Every mint checks the project: its record is enabled and lists the
account in `_htc_Members` (exactly, as the schedd compares owner names)
with a membership that has not expired, or the account leads it (by the
leads file or the projects page, where a bare name is an account in
`UID_DOMAIN`), and the account's own record is enabled. A project that fails the check refuses
the mint, and a grant asking for it is refused at the token endpoint.
With no project known the token carries no claim. An account the
placementd maps carries the placementd's project; a project scope may
only repeat it. A session or grant bound to a project the account leaves
is ended, never re-minted without the claim (see
[Mapping sign-ins](#mapping-sign-ins-userrec)).

| Setting | Meaning |
|---|---|
| [`HTTP_API_TOKEN_REQUIRE_PROJECT`](config.md#http_api_token_require_project) | `true` puts a project in every token: placement and grant tokens, the short-lived tokens this server presents to the schedd for each web request and for credential renewal, and the credential for the access point, for records and local accounts alike. With none asked for, a token names the account's `_htc_DefaultProject`, else its only project; an account with neither gets no token. Default `false`. A value that is not a boolean refuses to start. Read at startup. |

HTCondor enforces the claim: `condor_auth_passwd` reads it into the
connection's `TokenProject`, and the schedd requires a job's
`ProjectName` to match it. The check of `ProjectName` after submit needs
`PERSISTENT_PROJECT_RECORDS = true` on the schedd, which these access
points should set.

### Sign-ins limited to a project

A sign-in is limited to a project in either of two ways:

- The person approving it chooses a project on the consent page. The page
  offers the choice to an account that is a member or lead of two or more
  enabled projects, in the browser and device flows. The default is no
  limit. The client needs no project scope.
- The client asks for an `htcondor:project.<name>` scope, as
  `token fetch --project` does.

In the REST API and MCP, such a sign-in is held to the project:

- It sees and changes only the account's jobs whose `ProjectName` is the
  project. Jobs with no project are hidden from it. A project lead's
  grant also reads the other members' jobs in that project, over the REST
  API.
- Jobs it submits get the project. A submit file or an edit naming
  another project is refused, and so are scheduler and local universe
  jobs, jobs that ask for
  [a credential for the access point](interactive.md#submitting-from-inside-a-job),
  and edits of a job's OAuth services.
- `mcp:admin`, `anyuser:*` scopes and administrator groups do not widen
  it.
- DAGs, stored credentials, connected data, annexes and clusters, job
  apps, templates, the assistant, webhooks, the live streams of every
  job, SSH certificates, project and account pages and administration
  answer `403`. Their MCP tools are not offered.
- Watches, share URLs and interactive sessions it creates keep the limit
  for as long as they last.

Membership is read again every minute. When the account leaves the
project, requests answer `403` and open streams end. Refreshing or
exchanging the token keeps the limit, and an administrator can revoke the
grant but not remove the limit. `GET /api/v1/whoami` and the MCP `whoami`
tool name the project, as do the Connectors page and the administrator's
token list.

The choice is not offered for an SSH login, for a sign-in that only
identifies the account, or where the placement service maps the account.

An HTCondor token from such a grant, used directly with the schedd,
submits only to the project. The schedd does not limit which of the
account's jobs it reads or changes.

A default project does not limit a sign-in. This limit is not available
in multi-AP mode, where such a grant answers `403`.

## SCIM

SCIM Users read and write the owner attributes through the extension
`urn:htcondor:params:scim:schemas:extension:access-point:2.0:User`:

| Extension attribute | Record |
|---|---|
| `identities` | `_htc_SignInIdentities`. An identity maps to one account: naming one another record holds, in any domain, is `409 uniqueness`. |
| `defaultProject` | `_htc_DefaultProject` |
| `levels` | `_htc_TokenLevels`; absent means READ and WRITE. Only READ and WRITE are accepted. |
| `osUser` | `OsUser`, set when the User is created; without it the schedd chooses. Later writes may only repeat it. `"pool"` assigns a generic account (see [Generic accounts](#generic-accounts)), and is refused while no pool is configured. |
| `provisional`, `provisionalExpires` | read-only, from `_htc_ProvisionalExpires` |
| `access` | the database access groups the user holds, each `{"group", "expires"}`, with `db` in `HTTP_API_GROUP_SOURCE`. Writing `{"group": "access:provisional", "expires": ...}` grants or extends provisional access (no `expires` is the default); a held group left out ends. The rules above apply. |

A `PUT` that leaves out `identities`, `defaultProject` or `levels`
leaves the record's value as it is. See [SCIM](scim.md) for the rest.
