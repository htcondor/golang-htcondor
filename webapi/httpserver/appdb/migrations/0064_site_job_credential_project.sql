-- +goose Up
-- +goose StatementBegin

-- The project claim a remote job's tokens carry, or ''.
ALTER TABLE site_job_credentials ADD COLUMN project TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE site_job_credentials DROP COLUMN project;

-- +goose StatementEnd
