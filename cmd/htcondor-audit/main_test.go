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
	j, err := audit.Open(audit.Options{Path: path, MaxSize: maxSize, MaxNum: 10, Compress: true, SessionKey: []byte("k")})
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
	return path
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
