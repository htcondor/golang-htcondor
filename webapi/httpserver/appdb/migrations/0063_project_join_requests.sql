-- +goose Up
-- +goose StatementBegin

-- Requests to join a project from somebody who has an account (kind
-- 'join'), next to the access requests from people who have none (kind
-- 'access'): one id space, one list, the same decisions. A join request's
-- account is the requester's, set when it is filed; requested_projects
-- holds the one project, as its record names it; identity is the session's
-- sign-in identity, or ''.
--
-- An identity has at most one open access request, as before; an account
-- has at most one open join request per project.
ALTER TABLE placement_access_requests ADD COLUMN kind TEXT NOT NULL DEFAULT 'access';
DROP INDEX IF EXISTS idx_placement_access_requests_pending;
CREATE UNIQUE INDEX IF NOT EXISTS idx_placement_access_requests_pending
    ON placement_access_requests(identity) WHERE status IN ('pending', 'approving') AND kind = 'access';
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_join_requests_open
    ON placement_access_requests(account, lower(requested_projects))
    WHERE status IN ('pending', 'approving') AND kind = 'join';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DELETE FROM placement_access_request_edits
    WHERE request_id IN (SELECT id FROM placement_access_requests WHERE kind = 'join');
DELETE FROM placement_access_requests WHERE kind = 'join';
DROP INDEX IF EXISTS idx_project_join_requests_open;
DROP INDEX IF EXISTS idx_placement_access_requests_pending;
CREATE UNIQUE INDEX IF NOT EXISTS idx_placement_access_requests_pending
    ON placement_access_requests(identity) WHERE status IN ('pending', 'approving');
ALTER TABLE placement_access_requests DROP COLUMN kind;

-- +goose StatementEnd
