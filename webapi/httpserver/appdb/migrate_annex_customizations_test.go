package appdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// 0052 makes annex_customizations, one row per (owner, cluster, annex
// name), and takes it away again.
func TestAnnexCustomizationsMigration(t *testing.T) {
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
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("up: %v", err)
	}
	insert := `INSERT INTO annex_customizations (owner, cluster, annex_name, batch_args, updated_at)
		VALUES ('alice', 'agent:anvil', 'anvil-alice', '--qos=high', CURRENT_TIMESTAMP)`
	if _, err := db.ExecContext(ctx, insert); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := db.ExecContext(ctx, insert); err == nil {
		t.Error("two rows for one (owner, cluster, annex name)")
	}
	var attrs string
	if err := db.QueryRowContext(ctx, `SELECT job_attributes FROM annex_customizations`).Scan(&attrs); err != nil || attrs != "{}" {
		t.Errorf("job_attributes defaults to %q (%v), want {}", attrs, err)
	}

	if err := goose.DownToContext(ctx, db, "migrations", 51); err != nil {
		t.Fatalf("down to 0051: %v", err)
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM annex_customizations`); err == nil {
		t.Error("annex_customizations is still there after the down migration")
	}
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("re-up: %v", err)
	}
}
