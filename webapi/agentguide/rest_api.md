## The REST API

Everything is under `/api/v1` on the same host as this server's web pages
and MCP endpoint.

- `/openapi.json` -- the OpenAPI document. It is large (over 100 paths);
  fetch it and select the paths you need rather than reading it whole.
- `/docs` -- the same document as browsable HTML.
- `GET /api/v1/ping` -- answers as the caller: the identity the request
  authenticated as, and whether the schedd and collector are reachable.
  401 means the credential was not accepted; 403 means it was accepted
  but lacks the scope the endpoint needs.

### Choosing how to authenticate

Decide by what is making the requests.

- **A web page for a group's users: a site app.** Static HTML, CSS and
  JavaScript, built into a zip that an administrator of this access point
  installs; it is served at `/site/<id>/`. The page runs on this server's
  origin with the visitor's own session, so it contains no login code and
  needs no OAuth2 client. Start from
  https://github.com/bbockelm/htcondor-site-app-template (`make bundle`
  builds the zip). Its constraints: static files only, no hardcoded
  `/site/<id>/` (use the injected `<base href>`), no external scripts,
  fonts or images (`Content-Security-Policy: default-src 'self'`), and
  nothing secret in the bundle.
- **A web application hosted somewhere else.** A browser page on another
  origin cannot call this API: CORS is granted only to this server's own
  origin. Make the calls from the application's server with a bearer
  token, obtained by the OAuth2 authorization-code flow with PKCE. The
  metadata is at `/.well-known/oauth-authorization-server`. Register the
  client with dynamic client registration (`POST /oauth2/register`), use
  an `https://` URL serving a client metadata document as the
  `client_id`, or have a user create one under `/connectors`.
- **A script or command-line tool: a bearer token.**
  `htcondor-api token fetch https://<host>` runs the device flow and
  writes the token to `~/.condor/tokens.d/<host>`. An HTCondor IDTOKEN the
  pool already issued is accepted as a bearer token too. Long-lived API
  keys for unattended services are minted by administrators only.

Send the token as `Authorization: Bearer <token>`.

### Submitting

`POST /api/v1/jobs` with `{"submit_file": "<submit description>"}`.

- **Submission is two steps when the job has inputs.** Such a job is
  created held (HoldReasonCode 16, "Spooling input data files") and the
  POST still answers 201. It stays held until the inputs arrive with
  `PUT /api/v1/jobs/{id}/input` (a tar) or
  `POST /api/v1/jobs/{id}/input/multipart` (form data). A job with
  nothing to receive is released at submit.
- The input is `transfer_input_files` (URLs excluded; the execute node
  fetches those), the executable by its base name unless
  `transfer_executable = false` or it is a system path such as
  `/bin/sleep`, and the stdin file if one is named. **Anything else in
  the tar is silently dropped.**
- Send an `Idempotency-Key` header so a retry cannot submit twice. A
  reused key answers 409 naming the job the first attempt created; treat
  that as success.
- A DAGMan workflow is `POST /api/v1/jobs/dag`, with every file the
  workflow will need in that one request: its input cannot be added to
  later.

### Reading

- `GET /api/v1/jobs?constraint=<ClassAd expression>&projection=<attrs>`
  lists queued jobs; `GET /api/v1/jobs/{id}` returns one.
- Jobs are owner-scoped: another user's job answers 404, not 403.
- `GET /api/v1/jobs/watch?constraint=...` streams job changes as
  Server-Sent Events. It answers 503 on an access point that is not
  following its queue; poll `GET /api/v1/jobs` at a modest interval
  there.
- Finished jobs: `GET /api/v1/jobs/{id}/stdout`, `/stderr`, `/output`
  (a tar of the output sandbox) and `/files/{name}`. Jobs that have left
  the queue are in `GET /api/v1/jobs/archive`.
- `POST /api/v1/jobs/{id}/hold`, `/release`; `PATCH /api/v1/jobs/{id}`
  edits attributes; `DELETE /api/v1/jobs/{id}` removes the job.

### Requests from another site

A state-changing request (anything but GET, HEAD and OPTIONS) whose
`Origin` header names another site is refused with 403 unless it carries
an `Authorization` header.
