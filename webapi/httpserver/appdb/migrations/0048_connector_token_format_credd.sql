-- +goose Up
-- +goose StatementBegin

-- Two settings a connector stored from the admin pages could not carry.
--
-- token_format is how the provider's token endpoint shapes its answers:
-- '' for RFC 6749, 'tapis' for the Tapis v3 Authenticator.
--
-- credd is whether users may keep the connector's access token in their
-- credd. Until now that was spelled transfer = 'direct', so a row that
-- said so keeps the behaviour it had.
ALTER TABLE connectors ADD COLUMN token_format TEXT NOT NULL DEFAULT '';
ALTER TABLE connectors ADD COLUMN credd BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE connectors SET credd = TRUE WHERE transfer = 'direct';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE connectors DROP COLUMN credd;
ALTER TABLE connectors DROP COLUMN token_format;

-- +goose StatementEnd
