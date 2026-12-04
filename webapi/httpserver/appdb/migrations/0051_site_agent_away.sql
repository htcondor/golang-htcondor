-- +goose Up
-- +goose StatementBegin

-- Site agents that are away, and agents that cannot update themselves.
-- See design_notes/SITE_AGENT.md, "Agent away" and "Self-update".
--
-- A remote job whose cluster's agent has been silent for
-- HTTP_API_SITE_AGENT_HOLD_AFTER is held with hold_kind 'away';
-- held_from is the state it was in, which releasing it (or the agent
-- coming back) puts it back to.
ALTER TABLE site_jobs ADD COLUMN held_from TEXT NOT NULL DEFAULT '';

-- Why the cluster's agent, older than the server's minimum version,
-- could not update itself, as it last said; empty when it has nothing
-- to say.
ALTER TABLE site_clusters ADD COLUMN agent_update_error TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE site_clusters DROP COLUMN agent_update_error;
ALTER TABLE site_jobs DROP COLUMN held_from;

-- +goose StatementEnd
