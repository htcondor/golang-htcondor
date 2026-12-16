-- +goose Up
-- +goose StatementBegin

-- Accounts whose jobs asked, through this server, for a credential for
-- this access point. It is renewed for these and no others.
CREATE TABLE job_ap_token_accounts (
    account  TEXT    NOT NULL PRIMARY KEY,
    asked_at INTEGER NOT NULL
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE job_ap_token_accounts;

-- +goose StatementEnd
