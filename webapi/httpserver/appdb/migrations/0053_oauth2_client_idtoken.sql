-- +goose Up
-- +goose StatementBegin

-- Whether the client may hold the htcondor:idtoken scope, which makes a
-- grant's access token an HTCondor IDTOKEN. On unless an admin turns it
-- off for the client.
ALTER TABLE oauth2_clients ADD COLUMN allow_idtoken INTEGER NOT NULL DEFAULT 1;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE oauth2_clients DROP COLUMN allow_idtoken;

-- +goose StatementEnd
