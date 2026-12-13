-- +goose Up
-- +goose StatementBegin

-- Generic OS accounts an administrator retired: never assigned again
-- until cleaned_at is set (an administrator marked the account cleaned) or
-- release_at passes (HTTP_API_GENERIC_OS_USER_QUARANTINE); 0 for neither.
CREATE TABLE generic_os_user_quarantine (
    os_user    TEXT PRIMARY KEY,
    account    TEXT NOT NULL DEFAULT '',
    retired_by TEXT NOT NULL DEFAULT '',
    retired_at INTEGER NOT NULL,
    release_at INTEGER NOT NULL DEFAULT 0,
    cleaned_at INTEGER NOT NULL DEFAULT 0,
    cleaned_by TEXT NOT NULL DEFAULT ''
);

-- The lease that serializes generic account assignment across replicas
-- sharing this database.
CREATE TABLE generic_os_user_lock (
    name       TEXT PRIMARY KEY,
    holder     TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);

-- An account retire the schedd answered by disabling (jobs still name the
-- record); the delete is retried until it is taken.
CREATE TABLE account_retirements (
    account    TEXT PRIMARY KEY,
    os_user    TEXT NOT NULL DEFAULT '',
    retired_by TEXT NOT NULL DEFAULT '',
    requested  INTEGER NOT NULL
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS account_retirements;
DROP TABLE IF EXISTS generic_os_user_lock;
DROP TABLE IF EXISTS generic_os_user_quarantine;

-- +goose StatementEnd
