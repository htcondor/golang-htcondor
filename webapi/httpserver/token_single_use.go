package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ory/fosite"
)

// tokenTableQuery is head + table + tail, for table one of the token-session
// tables the query builders already whitelist.
func tokenTableQuery(table, head, tail string) (string, error) {
	if !validTableNames[table] && !validIDPTableNames[table] {
		return "", fmt.Errorf("invalid table name: %s", table)
	}
	// Safe: table name is from whitelist
	return head + table + tail, nil
}

// deactivateOnce flips the row for signature in table from active to
// inactive; only one caller succeeds for a given signature. It returns
// fosite.ErrNotFound when there is no such row and usedErr when the row was
// already inactive.
func deactivateOnce(ctx context.Context, db *sql.DB, table, signature string, usedErr error) error {
	update, err := tokenTableQuery(table, `UPDATE `, ` SET active = 0 WHERE signature = ? AND active = 1`)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, update, signature)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	exists, err := tokenTableQuery(table, `SELECT 1 FROM `, ` WHERE signature = ?`)
	if err != nil {
		return err
	}
	var one int
	err = db.QueryRowContext(ctx, exists, signature).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fosite.ErrNotFound
	}
	if err != nil {
		return err
	}
	return usedErr
}
