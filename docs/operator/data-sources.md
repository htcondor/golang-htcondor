---
title: Data sources
audience: operator
order: 79
---

# Data sources

A **data source** is a collection in a Pelican federation, such as the
OSDF, that this server lists for its users. A user or an agent can see
what is there and get each object's `pelican://` URL for a submit file,
without submitting a job to run `ls`.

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
and lists it at the origin, without a credential. A collection that
needs a token is reported as not public, so only public data can be
listed.

## The API and MCP

| Request | Answer |
|---------|--------|
| `GET /api/v1/data` | The sources the caller can list, each with the caller's root |
| `GET /api/v1/data/<name>/list?path=...` | One collection's entries, each with its `pelican://` URL; `path` defaults to the root |

Both take a bearer token or API key as well as a browser session. An
entry's URL goes into `transfer_input_files` as it is, and the execute
point fetches it with the Pelican transfer plugin.

The MCP tool `list_data` answers the same two questions. It is offered
while at least one data source is configured, and is allowed on a
read-only token.

Data sources are not served in [multi-AP mode](multi-ap.md).
