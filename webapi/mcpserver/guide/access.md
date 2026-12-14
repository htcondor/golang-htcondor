# Reaching this access point from outside

get_access_point_info has this access point's addresses and which of the
options below it offers. doc_page has the full procedure for each; the page
is named in parentheses.

Never ask a person to paste a token into this conversation, and never put a
person's token or refresh token in a CI secret or a repository.

## By what will make the requests

- **A person at a terminal** -- scripts, curl, the HTCondor tools. Install
  the command-line client with `curl -fsSL <command_line_client.install> | sh`;
  it signs the person in with the device flow and saves the token in
  `~/.condor/tokens.d`. `htcondor-api token fetch https://<host> --idtoken` gets an
  IDTOKEN, which `condor_q`, `condor_submit` and the other HTCondor tools
  accept, where `idtokens.from_sign_in` is true; `htcondor-api token
  autorefresh enable` keeps it renewed. (user/tokens)
- **SSH** -- into the access point or a running job. `curl -fsSL
  <command_line_client.install_ssh> | sh` installs the client, signs in and
  configures ssh for the gateway at `ssh_gateway.host` and `ssh_gateway.port`.
  (user/ssh)
- **CI: GitHub Actions, GitLab CI and other unattended jobs.**
  - If `oauth2.token_exchange_issuers` lists the CI system's OIDC issuer
    (GitHub Actions: `https://token.actions.githubusercontent.com`), the
    CI job asks its platform for an OIDC token with that entry's audience
    and exchanges it at `oauth2.token_endpoint` (grant type
    `urn:ietf:params:oauth:grant-type:token-exchange`, subject_token_type
    `urn:ietf:params:oauth:token-type:jwt`). The exchange needs a
    confidential client with the token_exchange grant, created by an
    administrator; its client secret is the CI secret. The job acts as
    `<sub>@<identity_domain>`. (operator/auth, section "Token exchange")
  - Otherwise, an API key (`htca-v1-...`), which only an administrator can
    mint: ask for one with the narrowest scopes the job needs, and store it
    as the CI secret.
  - Then call the REST API with `Authorization: Bearer <token>`: submit
    with `POST /api/v1/jobs` and an `Idempotency-Key` header so a retried
    step cannot submit twice, upload inputs, and wait with
    `GET /api/v1/jobs/watch` or a modest poll. See the "rest_api" topic.
- **A cron job on a machine the person controls.** `htcondor-api token fetch
  https://<host> --protect none` stores a refresh token with no passphrase, and
  `htcondor-api token refresh` renews from it. (user/tokens, section
  "Renewing without a browser")
- **A web application hosted elsewhere.** OAuth2 authorization code with
  PKCE (S256), from the application's server. Register a client at
  `oauth2.registration_endpoint`, use an https:// client metadata document
  URL as the client_id where `oauth2.client_id_metadata_documents` is true,
  or have the person create one under /connectors in the web console. See
  the "rest_api" topic.
- **A web page for a group's users.** A site app, installed by an
  administrator. See the "rest_api" topic. (operator/site-apps)

## Running jobs elsewhere through this access point

- **A cluster where the person has a login** (Slurm, another HTCondor
  access point, or one machine): a site agent. On the cluster's login node,
  `curl -fsSL <site_agents.install> | sh`; the agent prints a link, which the
  person opens signed in to approve it and name the cluster. Jobs then use
  `grid_resource = batch site` and that name. (user/site-jobs)
- **Glideins on an allocation, joining this access point** (where `annexes`
  is true): an annex, launched from the Annexes page of the web console or
  the REST API, onto a site agent's cluster, TACC through Tapis, or an
  HTCondor-CE. (user/annex)
- **A pilot that must authenticate back as the person**: an IDTOKEN spooled
  into the job's sandbox by the multipart input upload, where
  `idtokens.job_sandbox_levels` is set. (operator/auth, section "An IDTOKEN
  in a job's sandbox")

## Accounts elsewhere

`connectors` lists the accounts (Google Drive, Box and the like) a person
may connect, each with a `connect_url`. Connecting works only in a browser
session: give the person the URL to open. A connected account lets this
access point read inputs from it and write results to it on the person's
behalf. (user/connectors)
