-- +goose Up
-- +goose StatementBegin

-- The values of an uploaded app's declared settings: the ones its
-- app.yaml lists, which a configuration-published app reads as
-- HTTP_API_SITE_APP_<ID>_<NAME>. A JSON object of name to value; empty
-- when none is set.
ALTER TABLE site_app_uploads ADD COLUMN settings TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE site_app_uploads DROP COLUMN settings;

-- +goose StatementEnd
