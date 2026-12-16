-- +goose Up
-- +goose StatementBegin

-- The project a watch is limited to, or ''. A session limited to a project
-- registers watches that follow only that project's jobs, and sees only
-- those.
ALTER TABLE job_watches ADD COLUMN project TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE job_watches DROP COLUMN project;

-- +goose StatementEnd
