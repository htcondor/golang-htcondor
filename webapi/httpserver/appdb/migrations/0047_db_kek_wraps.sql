-- +goose Up
-- +goose StatementBegin

-- The DB-instance KEK, wrapped once per HTCondor signing key.
--
-- Without HTTP_API_KEK_FILE the server generates a random DB KEK once
-- and stores it here, wrapped under each available signing key (the
-- shape master_keys and the session cache use). With the file set, the
-- KEK derived from it is wrapped here too, so the file can later be
-- removed. Either way the KEK seals the per-row DEKs exactly as before;
-- see httpserver/appdb/seal.
--
-- One row per wrapping. key_id is not unique: a key replaced under the
-- same name gets a second row rather than overwriting the one an older
-- copy of that key, elsewhere, may still need. Rows are matched to keys
-- by trying them, so the name is for messages only.
CREATE TABLE db_kek_wraps (
    id         INTEGER   PRIMARY KEY AUTOINCREMENT,
    -- Signing key name, e.g. "POOL".
    key_id     TEXT      NOT NULL,
    -- Per-row HKDF salt deriving the wrapping key from the signing key.
    salt       BLOB      NOT NULL,
    nonce      BLOB      NOT NULL,
    -- AES-256-GCM(wrapping key, DB KEK)
    wrapped    BLOB      NOT NULL,
    created_at TIMESTAMP NOT NULL
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE db_kek_wraps;
-- +goose StatementEnd
