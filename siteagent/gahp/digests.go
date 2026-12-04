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

package gahp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"sync"
	"time"
)

// maxDigests bounds the digest cache; the least recently used go first.
const maxDigests = 20000

// digestCache remembers input files' SHA-256 by (device, inode, size,
// modification time), so a file many jobs send is read once. It lives
// in the state directory.
type digestCache struct {
	path string

	mu      sync.Mutex
	loaded  bool
	entries map[string]digestEntry
	dirty   bool
	// hashed counts files read through, for tests.
	hashed int
}

type digestEntry struct {
	SHA256 string `json:"sha256"`
	// Used is when the entry was last used, in Unix seconds.
	Used int64 `json:"used"`
}

func (c *digestCache) load() {
	if c.loaded {
		return
	}
	c.loaded = true
	c.entries = map[string]digestEntry{}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &c.entries)
	if c.entries == nil {
		c.entries = map[string]digestEntry{}
	}
}

// Sum returns the size, permission bits and SHA-256 of the regular
// file at p.
func (c *digestCache) Sum(p string) (int64, fs.FileMode, string, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return 0, 0, "", err
	}
	if !fi.Mode().IsRegular() {
		return 0, 0, "", fmt.Errorf("%s is not a regular file", p)
	}
	key := statKey(p, fi)
	c.mu.Lock()
	c.load()
	if e, ok := c.entries[key]; ok {
		e.Used = time.Now().Unix()
		c.entries[key] = e
		c.dirty = true
		c.mu.Unlock()
		return fi.Size(), fi.Mode().Perm(), e.SHA256, nil
	}
	c.mu.Unlock()

	f, err := os.Open(p) //nolint:gosec // an input the job names, inside its directory
	if err != nil {
		return 0, 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	_ = f.Close()
	if err != nil {
		return 0, 0, "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	after, err := os.Stat(p)
	if err != nil {
		return 0, 0, "", err
	}
	if n != fi.Size() || statKey(p, after) != key {
		return 0, 0, "", errors.New(p + " changed while it was being read; submit again")
	}
	c.mu.Lock()
	c.entries[key] = digestEntry{SHA256: sum, Used: time.Now().Unix()}
	c.dirty = true
	c.hashed++
	c.mu.Unlock()
	return n, fi.Mode().Perm(), sum, nil
}

// Save writes the cache if it changed, keeping the newest maxDigests.
func (c *digestCache) Save() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty {
		return nil
	}
	if len(c.entries) > maxDigests {
		keys := make([]string, 0, len(c.entries))
		for k := range c.entries {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return c.entries[keys[i]].Used > c.entries[keys[j]].Used })
		for _, k := range keys[maxDigests:] {
			delete(c.entries, k)
		}
	}
	raw, err := json.Marshal(c.entries)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(c.path, raw, 0o600); err != nil {
		return err
	}
	c.dirty = false
	return nil
}

// Hashed is how many files the cache has read through.
func (c *digestCache) Hashed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hashed
}

// writeFileAtomic writes data to p through a temporary file in its
// directory and a rename.
func writeFileAtomic(p string, data []byte, perm os.FileMode) error {
	dir, base := splitDir(p)
	f, err := os.CreateTemp(dir, "."+base+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
