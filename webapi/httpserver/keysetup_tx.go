package httpserver

import (
	"context"
	"database/sql"
	"fmt"
)

// sqlQuerier is what the key-setup helpers need from the database: both
// *sql.DB and *sql.Tx satisfy it, so a helper can run inside the setup
// transaction or, in tests, against the database directly.
type sqlQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// keySetupReadHook, when set, runs inside a key-setup transaction after
// the stored key rows are read and before anything is generated or
// written. Tests use it to hold two concurrent first starts at exactly
// the point where, without the transaction, both would have seen an
// empty table. Nil in production.
var keySetupReadHook func(which string)

func afterKeyRowsRead(which string) {
	if h := keySetupReadHook; h != nil {
		h(which)
	}
}

// inKeySetupTx runs fn in one write transaction and commits it.
//
// Key setup reads the stored rows, decides from them whether to open an
// existing key or generate one, and writes any new wrappings. Run as
// separate statements, two processes starting together on a fresh
// database can each see no rows, each generate a key, and each store
// it -- leaving two keys, only one of which anything is sealed under.
// One transaction closes that: appdb opens every connection with
// _txlock=immediate, so BEGIN takes the write lock, and a second starter
// waits (busy_timeout) until the first has committed, then reads its
// rows and opens the same key.
//
// fn must do all of its database work through tx: a statement on
// another connection would wait on the lock this transaction holds.
func inKeySetupTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning key setup transaction: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing key setup: %w", err)
	}
	return nil
}
