package appdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// 0055 moves the access point's last question about a job from
// site_job_credentials to site_jobs, taking each grant's value, and
// puts it back on the way down.
func TestSiteJobGAHPSeenMigration(t *testing.T) {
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
	if err := goose.UpToContext(ctx, db, "migrations", 54); err != nil {
		t.Fatalf("up to 0054: %v", err)
	}
	const seen = "2026-12-13 10:00:00+00:00"
	at := func(v string) time.Time {
		tm, err := time.Parse("2006-01-02 15:04:05-07:00", v)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	for _, q := range []string{
		`INSERT INTO site_clusters (id, owner, name, created_at) VALUES (1, 'alice', 'anvil', '2026-12-01 00:00:00+00:00')`,
		`INSERT INTO site_jobs (id, cluster_id, owner, job_key, state, description, description_digest, created_at, updated_at)
			VALUES (1, 1, 'alice', 'job-key-001', 'running', '{}', 'd', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00')`,
		`INSERT INTO site_jobs (id, cluster_id, owner, job_key, state, description, description_digest, created_at, updated_at)
			VALUES (2, 1, 'alice', 'job-key-002', 'running', '{}', 'd', '2026-12-01 00:00:00+00:00', '2026-12-01 00:00:00+00:00')`,
		`INSERT INTO site_job_credentials (site_job_id, subject, levels, granted_at, gahp_seen_at)
			VALUES (1, 'alice', 'READ', '2026-12-01 00:00:00+00:00', '` + seen + `')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := goose.UpToContext(ctx, db, "migrations", 55); err != nil {
		t.Fatalf("up to 0055: %v", err)
	}
	var got sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT gahp_seen_at FROM site_jobs WHERE id = 1`).Scan(&got); err != nil || !got.Time.Equal(at(seen)) {
		t.Fatalf("a granted job's stamp: %v %v", got.Time, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT gahp_seen_at FROM site_jobs WHERE id = 2`).Scan(&got); err != nil || got.Valid {
		t.Fatalf("an ungranted job's stamp: %+v %v", got, err)
	}
	if _, err := db.ExecContext(ctx, `SELECT gahp_seen_at FROM site_job_credentials`); err == nil {
		t.Fatal("site_job_credentials still has gahp_seen_at")
	}
	const later = "2026-12-13 11:00:00+00:00"
	if _, err := db.ExecContext(ctx, `UPDATE site_jobs SET gahp_seen_at = ? WHERE id = 1`, later); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 54); err != nil {
		t.Fatalf("down to 0054: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT gahp_seen_at FROM site_job_credentials WHERE site_job_id = 1`).Scan(&got); err != nil ||
		!got.Time.Equal(at(later)) {
		t.Fatalf("the stamp back on the grant: %v %v", got.Time, err)
	}
	if err := goose.UpContext(ctx, db, "migrations"); err != nil {
		t.Fatalf("re-up: %v", err)
	}
}
