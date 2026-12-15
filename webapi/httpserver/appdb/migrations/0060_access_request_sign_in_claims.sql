-- +goose Up
-- +goose StatementBegin

-- What the provider said about the person at sign-in, from a fixed list of
-- identity claims (eppn, idp_name, given_name, ...): a JSON object of
-- strings. Kept on a session with a placement identity, and copied onto the
-- access request it files, for the administrators deciding it. Never used
-- to match anybody to an account. '' or '{}' when there was none, and on
-- rows from before this column existed.
ALTER TABLE http_sessions ADD COLUMN sign_in_claims TEXT NOT NULL DEFAULT '';
ALTER TABLE placement_access_requests ADD COLUMN sign_in_claims TEXT NOT NULL DEFAULT '{}';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE placement_access_requests DROP COLUMN sign_in_claims;
ALTER TABLE http_sessions DROP COLUMN sign_in_claims;

-- +goose StatementEnd
