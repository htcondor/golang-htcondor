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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// appDir is the directory name under the XDG config, state and cache
// homes.
const appDir = "htcondor-site-agent"

// ErrCredentialsReplaced means the stored credentials changed under a
// refresh in a way taking turns should prevent: they were removed, or
// another process wrote between this one's read and write. This process
// stops rather than write over them.
var ErrCredentialsReplaced = errors.New("the agent's stored credentials were removed or replaced while it was using them")

// CredStore keeps the agent's refresh tokens on disk, one per server,
// so the agent signs in once.
//
// The file is $XDG_CONFIG_HOME/htcondor-site-agent/credentials.json
// ($HOME/.config when XDG_CONFIG_HOME is unset), mode 0600 in a 0700
// directory. It is not encrypted: the threat is another user on the
// login node, which the modes handle.
//
//	{
//	  "version": 1,
//	  "current": "https://ap.example.edu",
//	  "entries": {
//	    "https://ap.example.edu": {
//	      "refresh_token": "...",
//	      "cluster": "anvil",
//	      "owner": "alice",
//	      "persisted_at": "2026-12-03T...Z"
//	    }
//	  }
//	}
//
// Writes go to a temporary file in the same directory, which is synced
// and renamed into place, so a crash leaves the old file or the new
// one. Every change by any process (an enroll, a remove, an agent's
// refresh) is made under a lock file next to it, so none is lost; a
// refresh holds it from reading the token to writing the next (see
// credTokenStore), and Rotate writes only over the token it expects.
type CredStore struct {
	// Path is the file. NewCredStore sets it; tests set it directly.
	Path string

	mu sync.Mutex
}

// CredEntry is one server's credentials.
type CredEntry struct {
	RefreshToken string    `json:"refresh_token"`
	Cluster      string    `json:"cluster,omitempty"`
	Owner        string    `json:"owner,omitempty"`
	PersistedAt  time.Time `json:"persisted_at"`
}

type credFile struct {
	Version int                  `json:"version"`
	Current string               `json:"current,omitempty"`
	Entries map[string]CredEntry `json:"entries"`
}

const credFileVersion = 1

// NewCredStore returns the store at its XDG location. Nothing is
// created until the first save.
func NewCredStore() (*CredStore, error) {
	dir, err := xdgDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return nil, err
	}
	return &CredStore{Path: filepath.Join(dir, appDir, "credentials.json")}, nil
}

// xdgDir returns $env, or $HOME/fallback when it is unset.
func xdgDir(env, fallback string) (string, error) {
	if v := os.Getenv(env); v != "" && filepath.IsAbs(v) {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("cannot find the home directory to keep the agent's files in (set HOME or %s)", env)
	}
	return filepath.Join(home, fallback), nil
}

// Load returns server's entry, or nil when there is none.
func (c *CredStore) Load(server string) (*CredEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, err := c.readLocked()
	if err != nil {
		return nil, err
	}
	e, ok := cf.Entries[server]
	if !ok || e.RefreshToken == "" {
		return nil, nil
	}
	return &e, nil
}

// List returns every enrolled server's entry.
func (c *CredStore) List() (map[string]CredEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, err := c.readLocked()
	if err != nil {
		return nil, err
	}
	for s, e := range cf.Entries {
		if e.RefreshToken == "" {
			delete(cf.Entries, s)
		}
	}
	return cf.Entries, nil
}

// Current returns the server the agent last enrolled with: the
// remembered --server. With no record of one, a store holding exactly
// one server returns that one.
func (c *CredStore) Current() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, err := c.readLocked()
	if err != nil {
		return "", err
	}
	if _, ok := cf.Entries[cf.Current]; ok {
		return cf.Current, nil
	}
	if len(cf.Entries) == 1 {
		for s := range cf.Entries {
			return s, nil
		}
	}
	return "", nil
}

// credLockWait is how long a change waits for another process's.
const credLockWait = 30 * time.Second

// lock takes the lock file every change to the store is made under.
func (c *CredStore) lock() (func(), error) {
	return lockFile(c.Path+".lock", credLockWait)
}

// modify reads the file, lets fn change it, and writes it back when fn
// says to, under the lock file and the store's mutex.
func (c *CredStore) modify(fn func(cf *credFile) (bool, error)) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, err := c.readLocked()
	if err != nil {
		return err
	}
	write, err := fn(&cf)
	if err != nil || !write {
		return err
	}
	return c.writeLocked(cf)
}

// Save replaces server's entry and makes it the current server.
func (c *CredStore) Save(server string, e CredEntry) error {
	return c.modify(func(cf *credFile) (bool, error) {
		e.PersistedAt = time.Now().UTC()
		cf.Entries[server] = e
		cf.Current = server
		return true, nil
	})
}

// Rotate replaces server's refresh token prev with next, keeping the
// rest of the entry. It returns ErrCredentialsReplaced, and writes
// nothing, when the stored token is not prev. The caller holds the lock
// file, from reading prev (credTokenStore.Begin).
func (c *CredStore) Rotate(server, prev, next string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cf, err := c.readLocked()
	if err != nil {
		return err
	}
	e, ok := cf.Entries[server]
	if !ok || e.RefreshToken != prev {
		return ErrCredentialsReplaced
	}
	e.RefreshToken = next
	e.PersistedAt = time.Now().UTC()
	cf.Entries[server] = e
	return c.writeLocked(cf)
}

// SetIdentity records the cluster and owner the server reported for
// server's entry, keeping its refresh token.
func (c *CredStore) SetIdentity(server, cluster, owner string) error {
	return c.modify(func(cf *credFile) (bool, error) {
		e, ok := cf.Entries[server]
		if !ok {
			return false, ErrCredentialsReplaced
		}
		if e.Cluster == cluster && e.Owner == owner {
			return false, nil
		}
		e.Cluster, e.Owner = cluster, owner
		cf.Entries[server] = e
		return true, nil
	})
}

// Forget removes server's entry.
func (c *CredStore) Forget(server string) error {
	return c.modify(func(cf *credFile) (bool, error) {
		if _, ok := cf.Entries[server]; !ok {
			return false, nil
		}
		delete(cf.Entries, server)
		if cf.Current == server {
			cf.Current = ""
		}
		return true, nil
	})
}

// readLocked reads the file. A missing or empty file is an empty
// store. A file that does not parse is renamed aside, so the agent can
// enroll again and a person can still look at it, and is reported.
func (c *CredStore) readLocked() (credFile, error) {
	cf := credFile{Version: credFileVersion, Entries: map[string]CredEntry{}}
	body, err := os.ReadFile(c.Path)
	if errors.Is(err, os.ErrNotExist) {
		return cf, nil
	}
	if err != nil {
		return cf, fmt.Errorf("reading %s: %w", c.Path, err)
	}
	if st, err := os.Stat(c.Path); err == nil && st.Mode().Perm()&0o077 != 0 {
		// Someone loosened it; it holds a bearer credential.
		_ = os.Chmod(c.Path, 0o600)
	}
	if len(body) == 0 {
		return cf, nil
	}
	if err := json.Unmarshal(body, &cf); err != nil {
		aside := c.Path + ".corrupt"
		if rerr := os.Rename(c.Path, aside); rerr != nil {
			return credFile{}, fmt.Errorf("%s is not valid JSON (%w), and could not be moved aside: %w", c.Path, err, rerr)
		}
		return credFile{}, fmt.Errorf("%s was not valid JSON and was moved to %s; enroll the agent again: %w", c.Path, aside, err)
	}
	if cf.Entries == nil {
		cf.Entries = map[string]CredEntry{}
	}
	canonicalKeys(&cf)
	return cf, nil
}

// canonicalKeys keys each entry by its server as NormalizeServer has it
// now (an older build kept a scheme's own port), so one server has one
// entry: the newer, when two meet.
func canonicalKeys(cf *credFile) {
	for k, e := range cf.Entries {
		n, err := NormalizeServer(k)
		if err != nil || n == k {
			continue
		}
		delete(cf.Entries, k)
		if have, ok := cf.Entries[n]; !ok || e.PersistedAt.After(have.PersistedAt) {
			cf.Entries[n] = e
		}
	}
	if n, err := NormalizeServer(cf.Current); err == nil {
		cf.Current = n
	}
}

// writeLocked writes cf atomically, creating the directory 0700 and
// tightening it if it is looser.
func (c *CredStore) writeLocked(cf credFile) error {
	cf.Version = credFileVersion
	dir := filepath.Dir(c.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	if st, err := os.Stat(dir); err == nil && st.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs x to be used; 0700 is owner only
			return fmt.Errorf("making %s private: %w", dir, err)
		}
	}
	body, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(c.Path, body, 0o600)
}

// writeFileAtomic writes body to a temporary file next to path, syncs
// it and renames it over path.
func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if _, err := tmp.Write(body); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
