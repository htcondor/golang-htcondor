// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestDefaultJobsDir(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	if got, _ := DefaultJobsDir(env(map[string]string{"SCRATCH": "/scratch/u", "HOME": "/home/u"})); got != "/scratch/u/htcondor-site-agent" {
		t.Errorf("with SCRATCH: %s", got)
	}
	if got, _ := DefaultJobsDir(env(map[string]string{"SCRATCH": "relative", "HOME": "/home/u"})); got != "/home/u/htcondor-site-agent" {
		t.Errorf("relative SCRATCH: %s", got)
	}
}

// Every name from the server is a plain relative path, and the job's
// directory cannot be left through a symlink.
func TestJobPathConfinement(t *testing.T) {
	for _, bad := range []string{"/etc/passwd", "../x", "a/../../x", "a//b", "./a", "a/", "", ".htcondor_job.sh",
		"x\x00y", `a\b`, "a/.."} {
		if err := checkJobPath(bad); err == nil {
			t.Errorf("checkJobPath(%q) accepted", bad)
		}
	}
	for _, good := range []string{"a", "data/input.txt", ".hidden", "a.htcondor_x"} {
		if err := checkJobPath(good); err != nil {
			t.Errorf("checkJobPath(%q): %v", good, err)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	base := t.TempDir()
	outside := t.TempDir()
	d := jobDirs{base: base}
	if _, err := d.open("../escape", true); err == nil {
		t.Fatal("a key that is a path was opened")
	}
	// A job directory that is a symlink out of the base is refused.
	if err := os.Symlink(outside, filepath.Join(base, "linked-key-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.open("linked-key-1", true); err == nil {
		t.Fatal("a job directory symlinked out of the base was opened")
	}
	root, err := d.open("job-key-0001", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	// A symlink the job made, pointing out: neither written through
	// nor read as an output.
	if err := os.Symlink(outside, filepath.Join(base, "job-key-0001", "data")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := siteagent.InputFile{Name: "data/input.txt", Size: 2, SHA256: sum([]byte("hi"))}
	if err := writeInput(root, 0, in, strings.NewReader("hi")); err == nil {
		t.Fatal("an input was written through a symlink out of the job's directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "input.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file appeared outside: %v", err)
	}
	outs, missing, _, err := listOutputs(root, siteagent.OutputSpec{Files: []string{"data/secret"}}, nil)
	if err != nil || len(outs) != 0 || len(missing) != 1 {
		t.Fatalf("an output through a symlink: %+v %v %v", outs, missing, err)
	}
	if _, err := openOutput(root, siteagent.OutputFile{Name: "data/secret", Size: 1}); err == nil {
		t.Fatal("an output was opened through a symlink")
	}
	// Removing the job's directory leaves what its symlink points at.
	if err := d.remove("job-key-0001"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret")); err != nil {
		t.Fatalf("the clean-up followed a symlink: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "job-key-0001")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the job's directory is still there: %v", err)
	}
}

// An input is checked against the manifest's size and digest before it
// takes its name.
func TestWriteInputChecks(t *testing.T) {
	root, err := jobDirs{base: t.TempDir()}.open("job-key-0001", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	body := []byte("#!/bin/sh\necho hi\n")
	in := siteagent.InputFile{Name: "bin/run.sh", Size: int64(len(body)), SHA256: sum(body), Mode: 0o755}
	for _, bad := range [][]byte{bytes.ToUpper(body), body[:5], append(append([]byte{}, body...), 'x')} {
		err := writeInput(root, 0, in, bytes.NewReader(bad))
		if !errors.Is(err, errInputChanged) || !strings.Contains(err.Error(), "bin/run.sh") {
			t.Fatalf("mismatched input %q: %v", bad, err)
		}
		if _, err := root.Stat(in.Name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a mismatched input took its name: %v", err)
		}
	}
	if err := writeInput(root, 0, in, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	st, err := root.Stat(in.Name)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("written input: %v %v", st, err)
	}
	if !inputMatches(root, in) {
		t.Fatal("the written input does not match its manifest entry")
	}
	in.SHA256 = sum([]byte("other"))
	if inputMatches(root, in) {
		t.Fatal("a different digest matched")
	}
}

// The outputs of a finished job: stdout and stderr if there, the
// declared files (missing ones counted), and the new top-level files.
func TestListOutputs(t *testing.T) {
	base := t.TempDir()
	root, err := jobDirs{base: base}.open("job-key-0001", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	dir := filepath.Join(base, "job-key-0001")
	for name, content := range map[string]string{
		"_condor_stdout": "out", "result.txt": "r", "new.dat": "n", "input.txt": "i", "zzz": "z",
		siteagent.ExitStatusName: "0", siteagent.WrapperName: "#!/bin/sh", "sub/deep.txt": "d",
	} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outs, missing, _, err := listOutputs(root, siteagent.OutputSpec{Stdout: "_condor_stdout", Stderr: "_condor_stderr",
		Files: []string{"result.txt", "absent.txt", "sub/deep.txt"}, NewFiles: true}, []string{"input.txt"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for i, o := range outs {
		if o.N != i {
			t.Fatalf("output %d numbered %d", i, o.N)
		}
		names = append(names, o.Name)
	}
	if strings.Join(names, ",") != "_condor_stdout,result.txt,sub/deep.txt,new.dat,zzz" {
		t.Fatalf("outputs %v", names)
	}
	if len(missing) != 1 || missing[0] != "absent.txt" {
		t.Fatalf("missing %v", missing)
	}
	if outs[0].Size != 3 || outs[0].SHA256 != sum([]byte("out")) {
		t.Fatalf("stdout listed as %+v", outs[0])
	}
	// An output that changes after it is listed is not sent as listed.
	if err := os.WriteFile(filepath.Join(dir, "result.txt"), []byte("longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openOutput(root, outs[1]); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("a changed output: %v", err)
	}
}

// A job directory an older agent left in the legacy directory is found
// there, by path, open and remove; a new job, or a directory there the
// agent never submitted from, goes to the server's own directory.
func TestJobDirsLegacy(t *testing.T) {
	legacy := t.TempDir()
	d := jobDirs{base: filepath.Join(legacy, "ap.example.edu"), legacy: legacy}
	old := filepath.Join(legacy, "job-key-0001")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, recordName), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(legacy, "job-key-0002"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := d.path("job-key-0001"); got != old {
		t.Fatalf("legacy job at %s", got)
	}
	root, err := d.open("job-key-0001", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(recordName); err != nil {
		t.Fatalf("opened another directory: %v", err)
	}
	_ = root.Close()
	for _, key := range []string{"job-key-0002", "job-key-0003"} {
		if got := d.path(key); got != filepath.Join(d.base, key) {
			t.Fatalf("%s at %s", key, got)
		}
		root, err := d.open(key, true)
		if err != nil {
			t.Fatal(err)
		}
		_ = root.Close()
	}
	if err := d.remove("job-key-0001"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the legacy directory is still there: %v", err)
	}
	// Another server's dirs never look in the legacy directory.
	other := jobDirs{base: filepath.Join(legacy, "ap2.example.edu")}
	if got := other.path("job-key-0002"); got != filepath.Join(other.base, "job-key-0002") {
		t.Fatalf("another server's job at %s", got)
	}
}
