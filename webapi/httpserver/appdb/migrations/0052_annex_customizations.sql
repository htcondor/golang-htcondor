-- +goose Up
-- +goose StatementBegin

-- What a user adds to an annex's glideins, saved for the annex: one row
-- per (owner, cluster, annex name). cluster is the annex API's cluster
-- id ("agent:anvil", "tapis:vista"). A launch of that annex uses the row
-- unless it brings its own, which replaces it.
--
-- job_attributes is a JSON object of ClassAd expressions by attribute
-- name, as they go into the glidein's submit file; batch_args the extra
-- sbatch options; execute_config HTCondor configuration for the
-- glidein's execute point.
CREATE TABLE annex_customizations (
    owner TEXT NOT NULL,
    cluster TEXT NOT NULL,
    annex_name TEXT NOT NULL,
    job_attributes TEXT NOT NULL DEFAULT '{}',
    batch_args TEXT NOT NULL DEFAULT '',
    execute_config TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMP NOT NULL,
    PRIMARY KEY (owner, cluster, annex_name)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE annex_customizations;

-- +goose StatementEnd
