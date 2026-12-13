-- +goose Up
-- +goose StatementBegin

-- A remote job whose pod moves its own files: the cluster's agent asked
-- for a transfer token for it. Output requests for it go to the pod, and
-- its end waits for the pod's list of outputs (listing: JSON), which is
-- for generation.
CREATE TABLE site_job_pods (
    site_job_id INTEGER PRIMARY KEY REFERENCES site_jobs (id) ON DELETE CASCADE,
    generation INTEGER NOT NULL,
    listing TEXT,
    listed_at TIMESTAMP
);

-- A job's transfer tokens, by the SHA-256 of the token: each good for
-- the job's file endpoints, for generation, until expires_at. Never a
-- token.
CREATE TABLE site_job_transfer_tokens (
    token_hash TEXT PRIMARY KEY,
    site_job_id INTEGER NOT NULL REFERENCES site_jobs (id) ON DELETE CASCADE,
    generation INTEGER NOT NULL,
    issued_at TIMESTAMP NOT NULL,
    expires_at TIMESTAMP NOT NULL
);

CREATE INDEX site_job_transfer_tokens_job ON site_job_transfer_tokens (site_job_id);

-- When the access point last asked after a job: a job's credential and
-- its transfer token are issued only while that is recent. NULL is the
-- job's creation. It replaces site_job_credentials.gahp_seen_at, which
-- held the same for jobs granted a credential, and takes its values.
ALTER TABLE site_jobs ADD COLUMN gahp_seen_at TIMESTAMP;
UPDATE site_jobs SET gahp_seen_at =
    (SELECT c.gahp_seen_at FROM site_job_credentials c WHERE c.site_job_id = site_jobs.id)
    WHERE id IN (SELECT site_job_id FROM site_job_credentials);
ALTER TABLE site_job_credentials DROP COLUMN gahp_seen_at;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE site_job_credentials ADD COLUMN gahp_seen_at TIMESTAMP NOT NULL DEFAULT '1970-01-01 00:00:00';
UPDATE site_job_credentials SET gahp_seen_at =
    COALESCE((SELECT j.gahp_seen_at FROM site_jobs j WHERE j.id = site_job_credentials.site_job_id), granted_at);
ALTER TABLE site_jobs DROP COLUMN gahp_seen_at;
DROP TABLE site_job_transfer_tokens;
DROP TABLE site_job_pods;

-- +goose StatementEnd
