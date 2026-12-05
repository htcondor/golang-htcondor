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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testStore(t *testing.T) *CredStore {
	t.Helper()
	return &CredStore{Path: filepath.Join(t.TempDir(), "cfg", appDir, "credentials.json")}
}

func TestCredStorePermissions(t *testing.T) {
	s := testStore(t)
	dir := filepath.Dir(s.Path)
	// A directory someone made too open is tightened on save.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // deliberately too open
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // deliberately too open
		t.Fatal(err)
	}
	if err := s.Save("https://ap.example.edu", CredEntry{RefreshToken: "rt-1"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("directory mode = %o, want 700", st.Mode().Perm())
	}
	st, err = os.Stat(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %o, want 600", st.Mode().Perm())
	}
}

func TestCredStoreNewUsesXDG(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	s, err := NewCredStore()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "htcondor-site-agent", "credentials.json"); s.Path != want {
		t.Fatalf("path = %s, want %s", s.Path, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", dir)
	s, err = NewCredStore()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, ".config", "htcondor-site-agent", "credentials.json"); s.Path != want {
		t.Fatalf("path = %s, want %s", s.Path, want)
	}
}

// TestCredStoreAtomicWrite: a save leaves only the file, whole, and its
// lock file, with no temporary file beside them.
func TestCredStoreAtomicWrite(t *testing.T) {
	s := testStore(t)
	for _, tok := range []string{"rt-1", "rt-2", "rt-3"} {
		if err := s.Save("https://ap.example.edu", CredEntry{RefreshToken: tok, Cluster: "anvil", Owner: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	ents, err := os.ReadDir(filepath.Dir(s.Path))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "credentials.json credentials.json.lock" {
		t.Fatalf("directory holds %v, want only credentials.json and its lock", names)
	}
	e, err := s.Load("https://ap.example.edu")
	if err != nil || e == nil || e.RefreshToken != "rt-3" || e.Cluster != "anvil" || e.PersistedAt.IsZero() {
		t.Fatalf("entry = %+v, %v", e, err)
	}
}

func TestCredStoreCorrupt(t *testing.T) {
	s := testStore(t)
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Path, []byte(`{"version":1,"entries":{`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.Load("https://ap.example.edu")
	if err == nil || !strings.Contains(err.Error(), ".corrupt") {
		t.Fatalf("err = %v, want a message naming the .corrupt file", err)
	}
	if _, err := os.Stat(s.Path + ".corrupt"); err != nil {
		t.Fatalf("the corrupt file was not kept aside: %v", err)
	}
	// With the bad file aside, the store works again.
	if err := s.Save("https://ap.example.edu", CredEntry{RefreshToken: "rt-1"}); err != nil {
		t.Fatal(err)
	}
	if e, err := s.Load("https://ap.example.edu"); err != nil || e == nil {
		t.Fatalf("after recovery: %+v, %v", e, err)
	}
}

func TestCredStoreRotateAndCurrent(t *testing.T) {
	s := testStore(t)
	a, b := "https://a.example.edu", "https://b.example.edu"
	if cur, err := s.Current(); err != nil || cur != "" {
		t.Fatalf("empty store current = %q, %v", cur, err)
	}
	if err := s.Save(a, CredEntry{RefreshToken: "a-1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(b, CredEntry{RefreshToken: "b-1"}); err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.Current(); cur != b {
		t.Fatalf("current = %q, want the last enrolled, %q", cur, b)
	}
	if err := s.SetIdentity(a, "anvil", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.Rotate(a, "a-1", "a-2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Rotate(a, "a-1", "a-3"); !errors.Is(err, ErrCredentialsReplaced) {
		t.Fatalf("rotating a spent token: %v, want ErrCredentialsReplaced", err)
	}
	e, _ := s.Load(a)
	if e.RefreshToken != "a-2" || e.Cluster != "anvil" || e.Owner != "alice" {
		t.Fatalf("entry = %+v", e)
	}
	if err := s.Forget(b); err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.Current(); cur != a {
		t.Fatalf("with one server left, current = %q, want %q", cur, a)
	}
}

// Two processes changing the store at once, as enroll does while the
// running agent refreshes: two stores on one file, one rotating a
// server's token as a refresh does, one enrolling other servers and
// one recording identities. No change is lost, and no save writes back
// a rotated token.
func TestCredStoreConcurrentProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", appDir, "credentials.json")
	agentStore, enrollStore := &CredStore{Path: path}, &CredStore{Path: path}
	const server, n = "https://ap.example.edu", 200
	if err := agentStore.Save(server, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	ts := credTokenStore{store: agentStore, server: server}
	errs := make(chan error, 3)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 1; i <= n; i++ {
			prev, unlock, err := ts.Begin()
			if err != nil {
				errs <- err
				return
			}
			err = ts.Save(prev, fmt.Sprintf("rt-%d", i))
			unlock()
			if err != nil {
				errs <- fmt.Errorf("rotation %d: %w", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range n {
			if err := enrollStore.Save(fmt.Sprintf("https://ap%d.example.edu", i), CredEntry{RefreshToken: "x"}); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range n {
			if err := enrollStore.SetIdentity(server, fmt.Sprintf("cluster-%d", i), "alice"); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	all, err := enrollStore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n+1 {
		t.Fatalf("%d entries, want %d: enrollments were lost", len(all), n+1)
	}
	if e := all[server]; e.RefreshToken != fmt.Sprintf("rt-%d", n) || e.Cluster != fmt.Sprintf("cluster-%d", n-1) {
		t.Fatalf("the agent's entry is %+v", e)
	}
}
