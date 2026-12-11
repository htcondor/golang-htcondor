-- +goose Up
-- +goose StatementBegin

-- A remote job's credential, granted when the job was created: an
-- IDTOKEN for subject holding levels (space-separated), which the
-- cluster's agent obtains by token exchange while the job is queued or
-- running. Never a token.
--
-- gahp_seen_at is when the GAHP last asked after the job; the grant
-- lapses while that is too long ago, as it does once the job ends.
-- issued_at is when a token was last issued for it.
CREATE TABLE site_job_credentials (
    site_job_id INTEGER PRIMARY KEY REFERENCES site_jobs (id) ON DELETE CASCADE,
    subject TEXT NOT NULL,
    levels TEXT NOT NULL,
    granted_at TIMESTAMP NOT NULL,
    gahp_seen_at TIMESTAMP NOT NULL,
    issued_at TIMESTAMP
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE site_job_credentials;

-- +goose StatementEnd
