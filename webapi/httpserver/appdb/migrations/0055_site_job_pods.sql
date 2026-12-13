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

-- When the access point last asked after a job; a transfer token is
-- issued only while that is recent. NULL is the job's creation.
ALTER TABLE site_jobs ADD COLUMN gahp_seen_at TIMESTAMP;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE site_jobs DROP COLUMN gahp_seen_at;
DROP TABLE site_job_transfer_tokens;
DROP TABLE site_job_pods;

-- +goose StatementEnd
