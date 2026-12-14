---
title: SCIM
audience: operator
order: 105
---

# SCIM

The server can serve SCIM 2.0 (RFC 7643, RFC 7644) at `/scim/v2/`, over
the access point's user and project records. Part of the
[HTTP API + MCP server](index.md) documentation.

SCIM keeps no directory of its own. A User is the schedd's owner record
(what `condor_qusers` lists); a Group is a placementd project and the
schedd project record of the same name. `condor_qusers -disable alice`
is `active: false` on the next authoritative `GET`, and a SCIM `PATCH`
is visible to `condor_qusers` at once.

## Turning it on

```
HTTP_API_SCIM_ENABLE = true
HTTP_API_WEBUI_ADMIN_GROUP = condor-admins
```

Every request needs a bearer credential holding `scim:read` (GETs) or
`scim:write` (everything), whose holder is an administrator:

- an API key an administrator mints on the admin page with one of the
  scopes; or
- an OAuth2 access token from a client an administrator registered with
  one of the scopes, approved by an administrator.

Neither scope appears in any `scopes_supported`, a client that registers
itself cannot request them, and they are granted only to members of
`HTTP_API_WEBUI_ADMIN_GROUP`. A grant holding one holds nothing else but
`openid`; asking for a SCIM scope with any other is refused with
`invalid_scope`, and token exchange does not carry them. An API key with
one must expire, at most
[`HTTP_API_SCIM_API_KEY_MAX_LIFETIME`](config.md#http_api_scim_api_key_max_lifetime)
after it is minted.

On every request the key's creator or the token's subject must still be
an administrator:

- where groups come from the system, a live lookup;
- otherwise, for an OAuth2 token, the groups it was approved with must
  name the administrator group; a token with no groups is refused;
- otherwise, for an API key, the last live confirmation (its mint, or a
  request whose live lookup confirmed it) must be within
  [`HTTP_API_API_KEY_ENTITLEMENT_TTL`](config.md#http_api_api_key_entitlement_ttl);
  past it the key is refused.

A service key is checked the same way. Browser session cookies are not
accepted. Refused requests are journalled as `app.request.refused`.

## Protected accounts

SCIM refuses (`403`) to create, enable, disable or delete `root`,
`condor`, the accounts in `QUEUE_SUPER_USERS`, this server's service
subjects (`HTTP_API_DBMIRROR_TOKEN_SUBJECT` and every OAuth2 client's
service subject), and the shell patterns in
[`HTTP_API_SCIM_PROTECTED_USERS`](config.md#http_api_scim_protected_users).
A User or project whose placementd entry the mapfile owns answers `409
mutability` to every state change, not only to membership changes.

## What is served

| Endpoint | |
|---|---|
| `GET /ServiceProviderConfig`, `/ResourceTypes`, `/Schemas` | The subset below, and nothing more |
| `GET`, `POST /Users`; `GET`, `PUT`, `PATCH`, `DELETE /Users/{id}` | Owner records |
| the same under `/Groups` | Projects: the placementd's (at API version 2), or with `HTTP_API_ACCOUNT_DIRECTORY = records` the project records and access groups (see [SCIM Groups on the records](accounts.md#scim-groups)) |
| `/Bulk`, `/Me`, `/.search` | 501 |

`sortBy`, `attributes` and `excludedAttributes` are ignored; lists are
ordered by `id` and paged with `startIndex` and `count`. A list that
matches more than `HTTP_API_SCIM_MAX_RESULTS` records without `count`
answers `400 tooMany`.

### Users

| SCIM | Record |
|---|---|
| `id`, `userName` | `User` without `@` and the domain (`HTTP_API_SCIM_UID_DOMAIN`, default `UID_DOMAIN`); immutable |
| `active` | `Enabled`; absent is `true` |
| `externalId` | `_htc_ScimExternalId` (`ScimExternalId` on records written before the prefix, read until the next release) |
| `groups` | the placementd account's projects; read-only, absent without a placementd |
| extension `disableReason` | `DisableReason` |
| extension `identities`, `defaultProject`, `levels`, `osUser` | `_htc_SignInIdentities`, `_htc_DefaultProject`, `_htc_TokenLevels`, `OsUser`; see [Accounts on the schedd's records](accounts.md#scim) |
| extension `provisional`, `provisionalExpires` | read-only, from `_htc_ProvisionalExpires` |
| extension `aps` | each access point's `Enabled` and `DisableReason`, in multi-AP mode |

The extension is
`urn:htcondor:params:scim:schemas:extension:access-point:2.0:User`.
Other core attributes (`name`, `emails`, ...) are accepted and not
stored.

- `POST` creates the record (`ENABLE_USERREC` with create) and, with a
  placementd and `HTTP_API_ACCOUNT_DIRECTORY = placementd`, an account
  of the same name with no grants. An existing
  user is `409 uniqueness`. The schedd keys records on the user part
  case-sensitively, so `Alice` and `alice` are two accounts; filters
  compare them case-insensitively.
- `active: false` with no `disableReason` writes `Disabled by SCIM
  provisioning`, or keeps the reason of a user already disabled.
- `DELETE` disables the record and sets `_htc_ScimDeleted = true`, with the
  reason `Deleted by SCIM provisioning` (or the user's current one). The
  user is `404` from then on; jobs and history keep their owner. A later
  `POST` of the same `userName` takes the record back. `condor_qusers
  -delete` stays the administrator's.

New `userName` and Group names are letters, digits, `.`, `_` and `-`, not
starting with `.` or `-`, at most 128 characters. String values may not
contain a backslash or a control character.

### Groups

| SCIM | Source |
|---|---|
| `id`, `displayName` | project `Name`; immutable |
| `members` | the placementd accounts granted the project, in the domain |
| extension `description` | placementd `Description` |
| extension `enabled`, `disableReason` | schedd project record |

The schedd keeps project records, and so a Group's `enabled` and
`disableReason`, only with `PERSISTENT_PROJECT_RECORDS = true` in its
configuration; without it, disabling a Group answers `500`.

`POST` onto a schedd project record that exists and is disabled is `409
uniqueness`; it is not re-enabled. An enabled record is taken up.

`PATCH` takes `add`, `remove` and `replace` on `members` (including
`members[value eq "alice"]`), and `replace` on the extension's
attributes. A member must be a User. An account the placementd's mapfile
owns cannot change here: `409 mutability`. `DELETE` removes the project
from every account and deletes it in the placementd, then disables the
schedd project record.

## Filters

`filter` takes `eq`, `ne`, `co`, `sw` and `pr`, combined with `and`,
`or`, `not ( ... )` and parentheses, over:

| Resource | Attributes |
|---|---|
| User | `id`, `userName`, `externalId`, `active` (`eq`, `ne`, `pr`), extension `disableReason` |
| Group | `id`, `displayName`, extension `enabled` (`eq`, `ne`, `pr`), extension `disableReason` |

Anything else (`gt`, `ew`, value paths, other attributes) is `400
invalidFilter`. String comparisons ignore the case of ASCII letters.

### The `constraint` extension

An administrator may add a raw ClassAd expression, ANDed with the
filter:

```
GET /scim/v2/Users?filter=active%20eq%20false&constraint=regexp(%22%5Elab-%22%2C%20Owner)
```

It is evaluated against the records as stored in the htcondordb mirror,
and never sent to the schedd: with no mirror answering it is `503`. Only
built-in functions whose result depends on their arguments are allowed;
`time()`, `random()`, `eval()`, `formatTime()`, user functions,
`TARGET.` and `PARENT.` references and `CurrentTime` are `400
invalidFilter`. At most 4 KiB. The live job counters (`NumRunning`, ...)
are not stored, so a constraint on one matches nothing. Each constraint
read is logged with its expression.

## Reads

Reads go to the htcondordb mirror's `users` table (found as job reads find
it, `HTTP_API_DBMIRROR_*`) when it is fresh, and to the schedd otherwise.
The mirror is fresh when its `syncstatus` heartbeat is caught up, knows
its lag, and

```
JobQueueLagSeconds + (time this server has seen the same HeartbeatSeq) + HeartbeatIntervalSeconds
```

is at most `HTTP_API_SCIM_MIRROR_MAX_STALENESS`, and this server has seen
`HeartbeatSeq` advance: a heartbeat seen only at one number is of unknown
age and the read goes to the schedd. The server reads the heartbeat every
5 s, and the time is measured from the last sight of the number before
the current one. A mirror-served response
carries `Age` (that sum, in seconds); a schedd-served one has none.
`Cache-Control: no-cache` on a `GET` skips the mirror. Membership and
descriptions always come from the placementd.

A `GET` right after a write may be served by the mirror before it has
read the change, and show the previous state and `meta.version`.

## Writes, ETags and conditional requests

Writes go to the schedd and the placementd. Every write answers with a
fresh read of them.

`meta.version` and the `ETag` header are a strong ETag: a hash of the
resource's JSON. The same state gives the same ETag from the mirror and
the schedd. `If-None-Match` on a `GET` answers `304`; `If-Match` on
`PUT`, `PATCH` and `DELETE` re-reads the source and answers `412`, with
the current `ETag`, when it does not match. A weak ETag never matches
`If-Match`.

The schedd has no conditional update, so between that re-read and the
write another writer (`condor_qusers`, the placementd creating a record at
login, another client) can change a record, and the write lands on top of
it. Group membership edits are not exposed to this: they carry the
placementd versions read with the group, and a mismatch is `412`. Without
`If-Match`, a membership edit that meets a concurrent change is retried
three times, then answered `409`.

## Audit

Each write is recorded in the audit journal as `app.scim.user` or
`app.scim.group`, with the operation (`create`, `replace`, `activate`,
`deactivate`, `delete`, `member_add`, `member_remove`, `retake`), the
target, the credential and its holder, the `DisableReason`, and in
multi-AP mode each access point's result. Refused writes, including a
failed `If-Match`, are recorded with the error. The placementd's history
records each batch with the comment `scim <credential>`.

## Errors

| Cause | Status |
|---|---|
| No such user or group, or a deleted user | `404` |
| Already exists | `409 uniqueness` |
| A change to `userName`, `id` or a group's name | `400 mutability` |
| A mapfile-owned account | `409 mutability` |
| Unsupported filter or refused constraint | `400 invalidFilter` |
| `constraint` from a caller not entitled to it | `403` |
| Bad value, unknown PATCH path | `400 invalidValue`, `400 invalidPath` |
| Too many results without paging | `400 tooMany` |
| `If-Match` does not match | `412` |
| Membership changed concurrently, after retries | `409` |
| Schedd or placementd unreachable; a multi-AP partial write; `constraint` with no mirror | `503` with `Retry-After: 30` |
| No credential; not an administrator, no SCIM scope, or a key past its allowed lifetime | `401`; `403` |
| A protected account | `403` |

## Multi-AP

In [multi-AP mode](multi-ap.md) a User is the records on every trusted,
present access point. `active` is `true` when the user is enabled on any
member that answered, and the extension's `aps` lists each member. Writes
go to every member; when some fail, or some member is absent, untrusted
or has no address, the answer is `503` naming each, the others keep the
write, and repeating it once they are back converges: a `PUT` or `PATCH`
creates the record on a member that lacks it. Filters are evaluated on the
combined representation. Each member is read from its schedd, so
`constraint=` answers `503` in multi-AP mode. A set of more than 64 access
points is an error. Groups are not served in multi-AP mode.

## Conformance

`webapi/scim/conformance_test.go` runs
[scim2-tester](https://github.com/python-scim/scim2-tester), which drives a
server from its discovery documents, against the SCIM handler:

```
python3 -m venv /tmp/scim2 && /tmp/scim2/bin/pip install scim2-tester httpx2
SCIM_CONFORMANCE_PYTHON=/tmp/scim2/bin/python3 go test -run SCIM2Tester -v ./webapi/scim/
```

The checks this server fails, by design of the subset:

- `attributes` and `excludedAttributes` are ignored, so a response holds
  every attribute.
- Members must be existing Users; the tester adds made-up ids.
- A Group's `externalId` is accepted and not stored, and a
  `disableReason` is stored only while the User or Group is disabled.
- `active` is required: removing it is `400`.

## Settings

| Setting | |
|---|---|
| [`HTTP_API_SCIM_ENABLE`](config.md#http_api_scim_enable) | Serve `/scim/v2/`. Default `false` |
| [`HTTP_API_SCIM_UID_DOMAIN`](config.md#http_api_scim_uid_domain) | The domain stripped from `User`. Default `UID_DOMAIN` |
| [`HTTP_API_SCIM_MAX_RESULTS`](config.md#http_api_scim_max_results) | Largest page. Default `200` |
| [`HTTP_API_SCIM_GROUPS`](config.md#http_api_scim_groups) | `auto` or `false`. Default `auto` |
| [`HTTP_API_SCIM_MIRROR`](config.md#http_api_scim_mirror) | `auto` or `false`. Default `auto` |
| [`HTTP_API_SCIM_MIRROR_MAX_STALENESS`](config.md#http_api_scim_mirror_max_staleness) | Mirror tolerance. Default `30s` |
| [`HTTP_API_SCIM_API_KEY_MAX_LIFETIME`](config.md#http_api_scim_api_key_max_lifetime) | Longest life of an API key with a SCIM scope. Default `2160h` |
| [`HTTP_API_SCIM_PROTECTED_USERS`](config.md#http_api_scim_protected_users) | Accounts SCIM must not change, as shell patterns |
