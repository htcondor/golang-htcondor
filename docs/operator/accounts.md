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

## Record attributes

Every attribute this server creates on a schedd record starts with
`_htc_`. Other tools read these attributes and leave them alone;
`condor_qusers -long` shows them, and the htcondordb mirror carries them.

| Record | Attribute | Meaning |
|---|---|---|
| Owner | `_htc_SignInIdentities` | sign-in identities mapped to this account (list of strings) |
| Owner | `_htc_DefaultProject` | the project tokens name when none is chosen |
| Owner | `_htc_TokenLevels` | optional narrowing of READ and WRITE (list) |
| Owner | `_htc_ProvisionalExpires` | provisional expiry, epoch seconds (informational) |
| Owner | `_htc_ProvisionalDisabled` | set when this server disabled the record at expiry |
| Owner | `_htc_ScimExternalId`, `_htc_ScimDeleted` | SCIM's `externalId` and deletion marker |
| Project | `_htc_Members` | members, as full `User` values (list) |
| Project | `_htc_MembersVersion` | integer bumped by every membership write |
| Project | `_htc_Description` | description |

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
  WRITE, or the levels `_htc_TokenLevels` names, and the selected
  project in the `project` claim. A project is offered when its record
  is enabled and lists the account in `_htc_Members`;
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
- Groups come from the system, as for a placementd account, when
  `HTTP_API_GROUP_SOURCE` reads them there.
- Such an account has no local account behind it here, so features that
  act as a local account (the SSH gateway, superuser mode) are not
  offered to it, as for a placementd account.

## OS accounts

An OS account named for a user -- a SCIM `osUser` -- must be one this
host knows (looked up through SSSD, systemd-userdb and `/etc/passwd`),
with a uid of at least
[`HTTP_API_OS_USER_MIN_UID`](config.md#http_api_os_user_min_uid)
(default 1000), and not root, condor, condor_pool, nobody or one of the
schedd's `QUEUE_SUPER_USERS`. One no other record already runs jobs as:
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

## SCIM

SCIM Users read and write the owner attributes through the extension
`urn:htcondor:params:scim:schemas:extension:access-point:2.0:User`:

| Extension attribute | Record |
|---|---|
| `identities` | `_htc_SignInIdentities`. An identity maps to one account: naming one another record holds, in any domain, is `409 uniqueness`. |
| `defaultProject` | `_htc_DefaultProject` |
| `levels` | `_htc_TokenLevels`; absent means READ and WRITE. Only READ and WRITE are accepted. |
| `osUser` | `OsUser`, set when the User is created; without it the schedd chooses. Later writes may only repeat it. `"pool"` asks for a generic account from a pool this server assigns from, and is refused while none is configured. |
| `provisional`, `provisionalExpires` | read-only, from `_htc_ProvisionalExpires` |

A `PUT` that leaves out `identities`, `defaultProject` or `levels`
leaves the record's value as it is. See [SCIM](scim.md) for the rest.
