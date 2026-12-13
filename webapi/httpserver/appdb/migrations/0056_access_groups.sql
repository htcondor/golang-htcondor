-- +goose Up
-- +goose StatementBegin

-- Database-managed access groups (HTTP_API_GROUP_SOURCE = db). Every name
-- is access:<name>; access:provisional needs no row here to exist.
CREATE TABLE access_groups (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);

-- One membership per (group, account). account is the full AP user
-- (user@domain). expires_at is epoch seconds, 0 for none. state is
-- 'active', 'expired', 'revoked' or 'promoted'; an ended row is kept so
-- the account is still known as having held it. record_state tracks this server's
-- writes to the owner record at expiry and renewal: '' (nothing owed),
-- 'disable' (a disable the schedd has not taken yet), 'disabled' (this
-- server disabled it), 'enable' (a re-enable not yet taken).
CREATE TABLE access_memberships (
    group_name   TEXT NOT NULL,
    account      TEXT NOT NULL,
    expires_at   INTEGER NOT NULL DEFAULT 0,
    state        TEXT NOT NULL DEFAULT 'active',
    granted_by   TEXT NOT NULL DEFAULT '',
    granted_at   INTEGER NOT NULL,
    request_id   TEXT NOT NULL DEFAULT '',
    ended_at     INTEGER NOT NULL DEFAULT 0,
    record_state TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (group_name, account)
);
CREATE INDEX access_memberships_account ON access_memberships (account);
CREATE INDEX access_memberships_expiry ON access_memberships (state, expires_at);

-- The database access groups a session's sign-in passed the access check
-- with, JSON; empty when its site groups were enough.
ALTER TABLE http_sessions ADD COLUMN access_groups_json TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE http_sessions DROP COLUMN access_groups_json;
DROP INDEX IF EXISTS access_memberships_expiry;
DROP INDEX IF EXISTS access_memberships_account;
DROP TABLE IF EXISTS access_memberships;
DROP TABLE IF EXISTS access_groups;

-- +goose StatementEnd
