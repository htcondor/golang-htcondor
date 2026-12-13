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

//go:build unix

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// A job that leaves a FIFO as its stdout or a declared output is held
// with a reason that names it; nothing opens the FIFO, which would
// wait for a writer that never comes.
func TestListOutputsRefusesFIFOs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"_condor_stdout", "result.fifo"} {
		if err := syscall.Mkfifo(filepath.Join(dir, name), 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "result.txt"), []byte("r"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	type listing struct {
		outs                []siteagent.OutputFile
		missing, unreadable []string
		err                 error
	}
	done := make(chan listing, 1)
	go func() {
		outs, missing, unreadable, err := listOutputs(root, siteagent.OutputSpec{Stdout: "_condor_stdout",
			Files: []string{"result.txt", "result.fifo"}}, nil)
		done <- listing{outs, missing, unreadable, err}
	}()
	var l listing
	select {
	case l = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("listing the outputs blocked on a FIFO")
	}
	if l.err != nil || len(l.outs) != 1 || l.outs[0].Name != "result.txt" || len(l.missing) != 0 ||
		strings.Join(l.unreadable, ",") != "_condor_stdout (not a regular file),result.fifo (not a regular file)" {
		t.Fatalf("listing %+v", l)
	}
	if why := outputTrouble(l.missing, l.unreadable, "on the cluster"); !strings.Contains(why, "could not be read on the cluster: _condor_stdout (not a regular file)") {
		t.Fatalf("hold reason %q", why)
	}
	if _, err := openOutput(root, siteagent.OutputFile{Name: "result.fifo"}); !errors.Is(err, errNotRegular) {
		t.Fatalf("opening a FIFO as an output: %v", err)
	}
}

// The open itself does not wait on a FIFO, so one put in a file's place
// after it was looked at is refused too.
func TestOpenNoWaitRefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "swapped"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	done := make(chan error, 1)
	go func() {
		f, _, err := openNoWait(root, "swapped")
		if f != nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errNotRegular) {
			t.Fatalf("opening a FIFO: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("opening a FIFO waited for a writer")
	}
}
