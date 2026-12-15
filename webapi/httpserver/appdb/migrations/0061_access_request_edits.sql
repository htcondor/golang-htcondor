-- +goose Up
-- +goose StatementBegin

-- An administrator's edits of a pending access request: the projects, the
-- default project, the account and OS account the approval should use, and
-- a comment. The requester's own values on placement_access_requests never
-- change; each edit is a row here, numbered from 1 per request, with the
-- values before and after it (JSON objects). The request's values in force
-- are those of the edit numbered with its revision, or its own when the
-- revision is 0.
--
-- revision counts the request's edits. An edit, and an approval, name the
-- revision they were made from and are refused when it moved on.
--
-- No foreign key: a migration that rebuilds placement_access_requests
-- (as 0027 did) would cascade into this table. The edits are deleted with
-- their request by the server.
ALTER TABLE placement_access_requests ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS placement_access_request_edits (
    request_id    INTEGER NOT NULL,
    revision      INTEGER NOT NULL,
    edited_by     TEXT NOT NULL,
    edited_at     INTEGER NOT NULL,
    before_values TEXT NOT NULL,
    after_values  TEXT NOT NULL,
    PRIMARY KEY (request_id, revision)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS placement_access_request_edits;
ALTER TABLE placement_access_requests DROP COLUMN revision;

-- +goose StatementEnd
