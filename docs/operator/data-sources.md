---
title: Data sources
audience: operator
order: 79
---

# Data sources

A **data source** is a collection in a Pelican federation, such as the
OSDF, that this server lists for its users. A user or an agent can see
what is there and get each object's `pelican://` URL for a submit file,
without submitting a job to run `ls`, and a user can download objects
from it.

## Configuring one

```
HTTP_API_DATA_SOURCES = osdf
HTTP_API_DATA_SOURCE_OSDF_FEDERATION = osg-htc.org
HTTP_API_DATA_SOURCE_OSDF_ROOT       = /ospool/uc-shared/public
```

A listing starts at the root and cannot go above it. Every signed-in
user can list every source.

A root may be per-user: `{user}` expands to the caller's username and
`{initial}` to its first letter, so
`HTTP_API_DATA_SOURCE_HOME_ROOT = /ospool/ap40/data/{user}` gives each
user their own area. A placement account from outside this access
point's `UID_DOMAIN` has no per-user area.

## What is listed

This server asks the federation's director where the collection lives
and lists it at the origin. Without a connector it sends no credential,
and a collection that needs a token is reported as not public.

## Data that needs a token

A source can name an `oauth2` [connector](connectors.md) for the
federation's token issuer. Each caller's listing then carries their own
access token from that connector, so they see what their token allows:

```
HTTP_API_CONNECTORS = site:ospool
HTTP_API_CONNECTOR_SITE_OSPOOL_KIND              = oauth2
HTTP_API_CONNECTOR_SITE_OSPOOL_CLIENT_ID         = <client id>
HTTP_API_CONNECTOR_SITE_OSPOOL_CLIENT_SECRET_FILE = /etc/condor/connectors/ospool.secret
HTTP_API_CONNECTOR_SITE_OSPOOL_AUTHORIZATION_URL = https://issuer.example.org/authorize
HTTP_API_CONNECTOR_SITE_OSPOOL_TOKEN_URL         = https://issuer.example.org/token
HTTP_API_CONNECTOR_SITE_OSPOOL_SCOPES            = offline_access storage.read:/
HTTP_API_CONNECTOR_SITE_OSPOOL_GROUPS            = *

HTTP_API_DATA_SOURCES = home
HTTP_API_DATA_SOURCE_HOME_FEDERATION = osg-htc.org
HTTP_API_DATA_SOURCE_HOME_ROOT       = /ospool/ap40/data/{user}
HTTP_API_DATA_SOURCE_HOME_CONNECTOR  = site:ospool
```

The director names a namespace's issuer in its
`X-Pelican-Token-Generation` header, and the issuer's
`/.well-known/openid-configuration` has the two endpoints. Register
the client with the callback `<server>/api/v1/connect/site:ospool/callback`.

An OA4MP 5.3 issuer returns a new refresh token on each renewal and
then refuses it. For one, set
`HTTP_API_CONNECTOR_<instance>_KEEP_REFRESH_TOKEN = true`, so renewals
keep using the token from the original grant.

A caller who has not connected the account gets 403 naming where to
connect it, and `GET /api/v1/data` reports `connected` and `connect`
for each such source. The token goes only to the origin the director
names, never to the director. A connector that is not configured, is
turned off or is not `oauth2` makes the source answer 503.

## The API and MCP

| Request | Answer |
|---------|--------|
| `GET /api/v1/data` | The sources the caller can list, each with the caller's root |
| `GET /api/v1/data/<name>/list?path=...` | One collection's entries, each with its `pelican://` URL; `path` defaults to the root |
| `GET /api/v1/data/<name>/object?path=...` | One object's content, as an attachment |
| `GET /api/v1/data/<name>/archive?path=...` | Every object under a collection, as a zip of at most 5000; with `format=tar.gz`, as a tar.gz of any number |
| `GET /api/v1/share/data?t=...` | The object or tar.gz a `create_data_download_url` URL names, with no other credential |

`path` may be a path in the federation, a path relative to the root, or
a `pelican://` URL in the source's federation, such as an entry's `url`;
for the OSDF, `osdf:///` and `stash:///` URLs too. It must stay under
the root. A download is read with the same token a listing would be, so
a connector's scopes need `storage.read` for it. A job page uses these
to list and download what the job wrote under its `output_destination`.

Each takes a bearer token or API key as well as a browser session. A
grant made in a browser serves the same account's bearer and API key
callers. An
entry's URL goes into `transfer_input_files` as it is, and the execute
point fetches it with the Pelican transfer plugin.

The MCP tool `list_data` answers the first two. It is offered
while at least one data source is configured, and is allowed on a
read-only token.

The MCP tool `create_data_download_url` returns a URL for one object,
or for everything under a collection as a tar.gz, that downloads with
no credential. The path is checked when the URL is made, and checked
again when it is used, as the user who made it and with their grant of
the source's connector at that time. The source, path and format are
signed into the URL. It is valid for 10 minutes by default and at most
an hour; a download started before then runs to the end. The tool is
offered while a data source is configured, the pool signing key is
readable and `HTTP_API_BASE_URL` is set, and is not allowed on a
read-only token.

Data sources are not served in [multi-AP mode](multi-ap.md).
