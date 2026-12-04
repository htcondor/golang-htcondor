-- +goose Up
-- +goose StatementBegin

-- Remote jobs: HTCondor jobs a site agent runs in its cluster's batch
-- system. See design_notes/SITE_AGENT.md, "Remote job states".
--
-- One row per (cluster, key). The key is the GAHP's, stable across a
-- gridmanager restart, so creating a job again with the same key and
-- description returns this row; description_digest is how "the same"
-- is told.
--
-- state is the server's view (created, submitting, queued, running,
-- held, refused, finished, completed, cancel_requested, cancelled,
-- removed, cleaning, cleaned). hold_kind says what releasing a held job
-- does: 'batch' is held in the batch system and is released there;
-- 'ended' and a refused job are submitted again, with the next
-- generation.
--
-- ad is the status the agent last reported, as the JSON of
-- siteagent.StatusAd; outputs the finished job's output list, each with
-- whether it has been fetched. File contents are never stored here.
CREATE TABLE site_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    cluster_id INTEGER NOT NULL REFERENCES site_clusters (id) ON DELETE CASCADE,
    owner TEXT NOT NULL,
    job_key TEXT NOT NULL,
    state TEXT NOT NULL,
    hold_kind TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 1,
    description TEXT NOT NULL,
    description_digest TEXT NOT NULL,
    batch_job_id TEXT NOT NULL DEFAULT '',
    ad TEXT NOT NULL DEFAULT '',
    outputs TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    reported_at TIMESTAMP,

    UNIQUE (cluster_id, job_key)
);
CREATE INDEX site_jobs_owner_state ON site_jobs (owner, state);
CREATE INDEX site_jobs_cluster_state ON site_jobs (cluster_id, state);

-- The job a task is for, so its result can move the job along. No
-- foreign key: SQLite cannot drop a column that has one, and a job's
-- tasks go with its cluster's anyway.
ALTER TABLE site_agent_tasks ADD COLUMN job_id INTEGER;
CREATE INDEX site_agent_tasks_job ON site_agent_tasks (job_id) WHERE job_id IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX site_agent_tasks_job;
ALTER TABLE site_agent_tasks DROP COLUMN job_id;
DROP INDEX site_jobs_cluster_state;
DROP INDEX site_jobs_owner_state;
DROP TABLE site_jobs;

-- +goose StatementEnd
