package appdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// Until migration 0048, a connector's tokens went to the credd when its
// transfer was direct. The upgrade gives those rows credd = TRUE, so a
// stored connector keeps doing what it did, and leaves the rest off.
func TestConnectorCreddMigrationKeepsDirectConnectors(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = db.Close() }()

	goose.SetBaseFS(migrationFS)
	goose.SetTableName("htcondor_api_db_version")
	goose.SetLogger(quietLogger{})
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("dialect: %v", err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 47); err != nil {
		t.Fatalf("migrate to 0047: %v", err)
	}
	for id, transfer := range map[string]string{"site:direct": "direct", "site:spool": "spool"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO connectors
			(id, kind, client_id, authorization_url, token_url, scopes, groups, transfer, enabled,
			 created_at, updated_at)
			VALUES (?, 'oauth2', 'c', '', '', '', '*', ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
			id, transfer); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("migrate to head: %v", err)
	}

	for id, want := range map[string]bool{"site:direct": true, "site:spool": false} {
		var credd bool
		var format string
		if err := db.QueryRowContext(ctx,
			`SELECT credd, token_format FROM connectors WHERE id = ?`, id).Scan(&credd, &format); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if credd != want {
			t.Errorf("%s: credd = %v, want %v", id, credd, want)
		}
		if format != "" {
			t.Errorf("%s: token_format = %q, want empty", id, format)
		}
	}
}
