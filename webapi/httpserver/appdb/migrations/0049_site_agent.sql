-- +goose Up
-- +goose StatementBegin

-- Site agents: a user's program on a cluster's login node, connecting
-- back to this server. See design_notes/SITE_AGENT.md.
--
-- One row per (owner, cluster). The agent signs in with the device grant
-- of the built-in htcondor-site-agent client; grant_id is that grant's
-- request id, which fosite keeps across refreshes, so a token is this
-- cluster's agent exactly when its request id is the one recorded here.
-- Approving a new enrollment for the same cluster replaces grant_id, and
-- the old grant's tokens stop working at once.
--
-- The session columns are the agent's lease: one agent serves a cluster
-- at a time, and session_id names the process that holds it.
CREATE TABLE site_clusters (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner TEXT NOT NULL,
    name TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'agent',
    grant_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,

    -- What the agent reported when it enrolled, as JSON.
    enrollment_report TEXT NOT NULL DEFAULT '',

    -- The last probe report, as JSON, and when it came.
    probe_report TEXT NOT NULL DEFAULT '',
    probed_at TIMESTAMP,
    batch_system TEXT NOT NULL DEFAULT '',
    probe_requested BOOLEAN NOT NULL DEFAULT FALSE,

    session_id TEXT NOT NULL DEFAULT '',
    session_since TIMESTAMP,
    lease_expires TIMESTAMP,
    last_seen TIMESTAMP,
    agent_host TEXT NOT NULL DEFAULT '',
    agent_user TEXT NOT NULL DEFAULT '',
    agent_version TEXT NOT NULL DEFAULT '',

    UNIQUE (owner, name)
);
CREATE UNIQUE INDEX site_clusters_grant ON site_clusters (grant_id) WHERE grant_id != '';

-- Work queued for a cluster's agent. A claim leases a task to one
-- session until lease_expires; a lease that runs out puts the task back,
-- until max_attempts, after which it fails with the last error.
CREATE TABLE site_agent_tasks (
    id TEXT PRIMARY KEY,
    cluster_id INTEGER NOT NULL REFERENCES site_clusters (id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    payload TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL,
    lease_seconds INTEGER NOT NULL,
    lease_session TEXT NOT NULL DEFAULT '',
    lease_expires TIMESTAMP,
    result TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    finished_at TIMESTAMP
);
CREATE INDEX site_agent_tasks_claim ON site_agent_tasks (cluster_id, state, created_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX site_agent_tasks_claim;
DROP TABLE site_agent_tasks;
DROP INDEX site_clusters_grant;
DROP TABLE site_clusters;

-- +goose StatementEnd
