-- +goose Up
-- +goose StatementBegin

-- Which account directory a bound came from: '' for condor_placementd,
-- 'records' for the schedd's owner records (HTTP_API_IDENTITY_MAP =
-- userrec). A records bound is re-read from the record at every mint.
ALTER TABLE placement_oauth_subjects ADD COLUMN directory TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE placement_oauth_subjects DROP COLUMN directory;

-- +goose StatementEnd
