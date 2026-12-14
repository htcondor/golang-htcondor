## Reaching the access point from outside

@INFO@ lists this access point's addresses and which of the options below it
offers: the install scripts, the SSH gateway, IDTOKENs, the outside issuers
token exchange accepts, site agents, annexes and the accounts the person may
connect. Each option names the page of the user guide with the full
procedure; @DOCS@

Never ask a person to paste a token into a conversation, and never put a
person's token or refresh token in a CI secret or a repository.

### By what will make the requests

- **A person at a terminal** -- scripts, curl, the HTCondor tools. The
  command-line client's install script installs `htcondor-api` and signs the
  person in with the device flow; the token is saved in `~/.condor/tokens.d`.
  Where this access point issues IDTOKENs, `htcondor-api token fetch
  https://<host> --idtoken` gets one that `condor_q`, `condor_submit` and the
  other HTCondor tools accept, and `htcondor-api token autorefresh enable`
  keeps it renewed. (user/tokens)
- **SSH** -- into the access point or a running job. The SSH install script
  installs the client, signs in and configures ssh for the gateway. (user/ssh)
- **CI: GitHub Actions, GitLab CI and other unattended jobs.**
  - Where token exchange accepts the CI system's OIDC issuer (GitHub
    Actions: `https://token.actions.githubusercontent.com`), the CI job asks
    its platform for an OIDC token with that issuer's audience and exchanges
    it at the token endpoint (grant type
    `urn:ietf:params:oauth:grant-type:token-exchange`, subject_token_type
    `urn:ietf:params:oauth:token-type:jwt`). The exchange needs a
    confidential client with the token_exchange grant, created by an
    administrator; its client secret is the CI secret. The job acts as
    `<sub>@<identity domain>`. (operator/auth, section "Token exchange")
  - Otherwise, an API key (`htca-v1-...`), which only an administrator can
    mint: ask for one with the narrowest scopes the job needs, and store it
    as the CI secret.
  - The job then calls the REST API with `Authorization: Bearer <token>`:
    submit with `POST /api/v1/jobs` and an `Idempotency-Key` header so a
    retried step cannot submit twice, upload the inputs, and wait with
    `GET /api/v1/jobs/watch` or a modest poll. (developer/api)
- **A cron job on a machine the person controls.** `htcondor-api token fetch
  https://<host> --protect none` stores a refresh token with no passphrase,
  and `htcondor-api token refresh` renews from it. (user/tokens, section
  "Renewing without a browser")
- **A web application hosted elsewhere.** OAuth2 authorization code with
  PKCE (S256), from the application's server. Register a client with dynamic
  client registration, use an https:// client metadata document URL as the
  client_id where that is accepted, or have the person create one on the
  Connectors page of the web console.
- **A web page for a group's users.** A site app, installed by an
  administrator. (operator/site-apps)

### Running jobs elsewhere through this access point

- **A cluster where the person has a login** (Slurm, another HTCondor access
  point, or one machine): a site agent. The person runs the site agent's
  install script on the cluster's login node; the agent prints a link, which
  they open signed in to approve it and name the cluster. Jobs then use
  `grid_resource = batch site` and that name. (user/site-jobs)
- **Glideins on an allocation, joining this access point**: an annex,
  launched from the Annexes page of the web console or the REST API, onto a
  site agent's cluster, TACC through Tapis, or an HTCondor-CE. (user/annex)
- **A pilot that must authenticate back as the person**: an IDTOKEN spooled
  into the job's sandbox by the multipart input upload, where this access
  point mints them. (operator/auth, section "An IDTOKEN in a job's sandbox")

### Accounts elsewhere

The connectors are the accounts (Google Drive, Box and the like) a person may
connect, each with a connect URL. Connecting works only in a signed-in
browser: give the person the URL to open. A connected account lets this
access point read inputs from it and write results to it on the person's
behalf. (user/connectors)
