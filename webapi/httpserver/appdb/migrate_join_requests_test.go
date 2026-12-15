package appdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// Join requests share the access requests' table without changing what an
// access request may do, and leave it as it was on the way down.
func TestJoinRequestMigration(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	insert := func(kind, account, identity, projects, status string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO placement_access_requests
			(kind, account, identity, requested_projects, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 1, 1)`,
			kind, account, identity, projects, status)
		return err
	}
	for _, c := range []struct {
		kind, account, identity, projects, status string
		ok                                        bool
	}{
		{"access", "", "a@x", `["lab"]`, "pending", true},
		{"access", "", "a@x", `["cs"]`, "approving", false}, // one open access request per identity
		{"access", "", "a@x", `["cs"]`, "denied", true},
		{"join", "a@ap", "a@x", `["lab"]`, "pending", true}, // and any join requests
		{"join", "a@ap", "", `["LAB"]`, "pending", false},   // one per account and project
		{"join", "a@ap", "", `["cs"]`, "pending", true},
		{"join", "b@ap", "", `["lab"]`, "pending", true},
		{"join", "a@ap", "", `["lab"]`, "withdrawn", true},
	} {
		if err := insert(c.kind, c.account, c.identity, c.projects, c.status); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}

	goose.SetBaseFS(migrationFS)
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 62); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM placement_access_requests`); n != 2 {
		t.Errorf("%d access requests left, want 2", n)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO placement_access_requests (identity, created_at, updated_at) VALUES ('a@x', 1, 1)`); err == nil {
		t.Error("a second open access request was accepted after the downgrade")
	}
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM placement_access_requests WHERE kind = 'access'`); n != 2 {
		t.Errorf("%d access requests after upgrading again, want 2", n)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
