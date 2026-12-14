-- +goose Up
-- +goose StatementBegin

-- What only htcondor-api keeps about a project's members; the member list
-- itself is the project record's _htc_Members. A member listed there with
-- no row here is a plain member with no expiry (added by condor_qusers or
-- a SCIM client that sets no extension). role is 'member' or 'lead'; a
-- lead appointed here is the db lead source. expires_at is epoch seconds,
-- 0 for none.
CREATE TABLE project_members (
    project    TEXT NOT NULL,
    account    TEXT NOT NULL,
    role       TEXT NOT NULL DEFAULT 'member',
    expires_at INTEGER NOT NULL DEFAULT 0,
    added_by   TEXT NOT NULL DEFAULT '',
    added_at   INTEGER NOT NULL,
    PRIMARY KEY (project, account)
);
CREATE INDEX project_members_account ON project_members (account);
CREATE INDEX project_members_expiry ON project_members (expires_at);

-- The projects of the access request whose approval granted a membership,
-- space-separated: their leads may renew it.
ALTER TABLE access_memberships ADD COLUMN granted_projects TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE access_memberships DROP COLUMN granted_projects;
DROP INDEX IF EXISTS project_members_expiry;
DROP INDEX IF EXISTS project_members_account;
DROP TABLE IF EXISTS project_members;

-- +goose StatementEnd
