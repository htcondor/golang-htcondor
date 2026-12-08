package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cedaraudit "github.com/htcondor/cedar/audit"

	"github.com/htcondor/golang-htcondor/audit"
)

func writeJournal(t *testing.T, maxSize int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "CliAuditLog")
	appendJournal(t, path, maxSize, audit.CompressZstd)
	return path
}

// appendJournal writes 20 events to the journal at path.
func appendJournal(t *testing.T, path string, maxSize int64, c audit.Compression) {
	t.Helper()
	j, err := audit.Open(audit.Options{Path: path, MaxSize: maxSize, MaxNum: 100, Compression: c, SessionKey: []byte("k")})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		j.Record(context.Background(), cedaraudit.Event{
			Type: cedaraudit.SessionCreated, Outcome: cedaraudit.Success,
			Peer: fmt.Sprintf("192.0.2.%d:9618", i),
		})
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestVerifyAndCat(t *testing.T) {
	path := writeJournal(t, 600)
	var out, errb bytes.Buffer
	if code := run(append([]string{"verify"}, files(t, path)...), &out, &errb); code != 0 {
		t.Fatalf("verify exit %d:\n%s%s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), " 0 breaks") {
		t.Errorf("verify output:\n%s", out.String())
	}

	out.Reset()
	if code := run([]string{"cat", path}, &out, &errb); code != 0 {
		t.Fatalf("cat exit %d: %s", code, errb.String())
	}
	all := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if n := strings.Count(out.String(), "session.created"); n != 20 {
		t.Errorf("cat printed %d events, want 20", n)
	}

	out.Reset()
	if code := run([]string{"cat", "-from", "5", path}, &out, &errb); code != 0 {
		t.Fatalf("cat -from exit %d: %s", code, errb.String())
	}
	some := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(some) != len(all)-4 || !strings.Contains(some[0], "Seq = 5;") {
		t.Errorf("cat -from 5 printed %d of %d lines, first %q", len(some), len(all), some[0])
	}
}

// verify and cat read rotated files of every form, as a site that changed
// AUDIT_LOG_COMPRESS has them.
func TestVerifyAndCatMixedCompression(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CliAuditLog")
	for _, c := range []audit.Compression{audit.CompressGzip, audit.CompressZstd, audit.CompressNone} {
		appendJournal(t, path, 600, c)
	}
	seen := map[string]int{}
	for _, f := range files(t, path) {
		seen[filepath.Ext(f)]++
	}
	if seen[".gz"] == 0 || seen[".zst"] == 0 {
		t.Fatalf("files %v", files(t, path))
	}
	var out, errb bytes.Buffer
	if code := run(append([]string{"verify"}, files(t, path)...), &out, &errb); code != 0 || !strings.Contains(out.String(), " 0 breaks") {
		t.Fatalf("verify exit %d:\n%s%s", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"cat", path}, &out, &errb); code != 0 {
		t.Fatalf("cat exit %d: %s", code, errb.String())
	}
	if n := strings.Count(out.String(), "session.created"); n != 60 {
		t.Errorf("cat printed %d events, want 60", n)
	}
}

func TestVerifyReportsBreak(t *testing.T) {
	path := writeJournal(t, 1<<20)
	b, err := os.ReadFile(path) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(b, []byte("\n"))
	if len(lines) < 3 {
		t.Fatalf("active file has %d lines", len(lines))
	}
	if err := os.WriteFile(path, bytes.Join(append(lines[:1:1], lines[2:]...), nil), 0o600); err != nil { //nolint:gosec // G703: test file
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run(append([]string{"verify"}, files(t, path)...), &out, &errb); code != 1 {
		t.Fatalf("verify exit %d after a deleted line:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "BREAK: ") {
		t.Errorf("verify output:\n%s", out.String())
	}
	if code := run([]string{"bogus"}, &out, &errb); code != 2 {
		t.Errorf("unknown command exit %d", code)
	}
	if code := run([]string{"cat", "-follow", path}, &out, &errb); code != 2 {
		t.Errorf("cat -follow of a file exit %d, want a usage error", code)
	}
}
