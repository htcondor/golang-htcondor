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
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// jobRoot makes a job directory and opens it as a root.
func jobRoot(t *testing.T) *os.Root {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// placeInput writes body as name in root and returns its manifest entry.
func placeInput(t *testing.T, root *os.Root, name string, body []byte) siteagent.InputFile {
	t.Helper()
	if err := root.WriteFile(name, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return siteagent.InputFile{Name: name, Size: int64(len(body)), SHA256: sum(body)}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func compressible(n int) []byte {
	return bytes.Repeat([]byte("the same line, over and over again\n"), n/35+1)[:n]
}

// cacheFiles lists the names in the cache directory, but its lock.
func cacheFiles(t *testing.T, c *Cache) []string {
	t.Helper()
	ents, err := os.ReadDir(c.Dir())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if e.Name() != ".lock" {
			out = append(out, e.Name())
		}
	}
	return out
}

func readBack(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()
	b, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A file put in the cache comes back, byte for byte, into another job's
// directory, with its mode; one never put there is a miss.
func TestCacheHitAndMiss(t *testing.T) {
	c := NewCache(filepath.Join(t.TempDir(), "files"), 0, nil)
	body := compressible(100 << 10)
	src := jobRoot(t)
	in := placeInput(t, src, "data.txt", body)
	in.Mode = 0o755

	dst := jobRoot(t)
	if c.Get(dst, 0, in) {
		t.Fatal("hit in an empty cache")
	}
	c.Put(src, in)
	if !c.Get(dst, 0, in) {
		t.Fatalf("miss after Put; cache holds %v", cacheFiles(t, c))
	}
	if got := readBack(t, dst, "data.txt"); !bytes.Equal(got, body) {
		t.Fatal("the cached file came back different")
	}
	if st, _ := dst.Stat("data.txt"); st.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	other := siteagent.InputFile{Name: "other.txt", Size: 3, SHA256: sum([]byte("abc"))}
	if c.Get(dst, 1, other) {
		t.Fatal("hit for a file never cached")
	}
	// URL inputs are never cached.
	url := siteagent.InputFile{Name: "u.txt", URL: "https://example.org/u.txt"}
	c.Put(src, siteagent.InputFile{Name: "data.txt", Size: in.Size, SHA256: in.SHA256, URL: url.URL})
	if n := len(cacheFiles(t, c)); n != 1 {
		t.Fatalf("%d entries after a URL input's Put", n)
	}
}

// zstd is kept when it saves 5% or more, raw otherwise.
func TestCacheCodecChoice(t *testing.T) {
	c := NewCache(filepath.Join(t.TempDir(), "files"), 0, nil)
	root := jobRoot(t)
	text := placeInput(t, root, "text", compressible(64<<10))
	noise := placeInput(t, root, "noise", randomBytes(64<<10))
	c.Put(root, text)
	c.Put(root, noise)
	files := cacheFiles(t, c)
	if !slices.Contains(files, text.SHA256+".zst") || !slices.Contains(files, noise.SHA256+".raw") {
		t.Fatalf("entries %v", files)
	}
	st, _ := os.Stat(filepath.Join(c.Dir(), text.SHA256+".zst"))
	if st.Size() >= text.Size/2 {
		t.Fatalf("compressed text is %d of %d bytes", st.Size(), text.Size)
	}
	dst := jobRoot(t)
	if !c.Get(dst, 0, text) || !c.Get(dst, 1, noise) {
		t.Fatal("misses")
	}
	if !bytes.Equal(readBack(t, dst, "noise"), readBack(t, root, "noise")) {
		t.Fatal("raw entry came back different")
	}
}

// A file whose stored size would pass a quarter of the limit is not
// cached; one that zstd brings under it is.
func TestCacheQuarterRule(t *testing.T) {
	const limit = 400 << 10
	c := NewCache(filepath.Join(t.TempDir(), "files"), limit, nil)
	root := jobRoot(t)
	big := placeInput(t, root, "big", randomBytes(limit/4+1))
	edge := placeInput(t, root, "edge", randomBytes(limit/4))
	squeezed := placeInput(t, root, "squeezed", compressible(limit))
	c.Put(root, big)
	c.Put(root, edge)
	c.Put(root, squeezed)
	files := cacheFiles(t, c)
	if slices.Contains(files, big.SHA256+".raw") || slices.Contains(files, big.SHA256+".zst") {
		t.Fatalf("a file over a quarter of the limit was cached: %v", files)
	}
	if !slices.Contains(files, edge.SHA256+".raw") {
		t.Fatalf("a file of exactly a quarter was not cached: %v", files)
	}
	if !slices.Contains(files, squeezed.SHA256+".zst") {
		t.Fatalf("a large file zstd shrinks was not cached: %v", files)
	}
	// The server lowers the limit: the same file is then too big.
	c2 := NewCache(filepath.Join(t.TempDir(), "files"), limit, nil)
	c2.SetServerLimit(limit / 2)
	c2.Put(root, edge)
	if n := len(cacheFiles(t, c2)); n != 0 {
		t.Fatalf("the server's lower limit was not applied: %v", cacheFiles(t, c2))
	}
	// And cannot raise it.
	c3 := NewCache(filepath.Join(t.TempDir(), "files"), limit, nil)
	c3.SetServerLimit(limit * 4)
	if c3.Limit() != limit {
		t.Fatalf("the server raised the limit to %d", c3.Limit())
	}
}

// Least recently used out: an entry read is kept over one written
// earlier and not read since.
func TestCacheEvictionOrder(t *testing.T) {
	const each = 20 << 10
	// Room for four raw entries; each is a quarter of the limit.
	c := NewCache(filepath.Join(t.TempDir(), "files"), 4*each, nil)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { clock = clock.Add(time.Minute); return clock }
	root := jobRoot(t)
	var ins []siteagent.InputFile
	for i := range 6 {
		ins = append(ins, placeInput(t, root, fmt.Sprintf("f%d", i), randomBytes(each)))
	}
	for i := range 4 {
		c.Put(root, ins[i])
	}
	// f0 is used again, so f1 is now the least recently used, then f2.
	if !c.Get(jobRoot(t), 0, ins[0]) {
		t.Fatal("miss on f0")
	}
	c.Put(root, ins[4])
	c.Put(root, ins[5])
	files := cacheFiles(t, c)
	for i, want := range []bool{true, false, false, true, true, true} {
		if got := slices.Contains(files, ins[i].SHA256+".raw"); got != want {
			t.Errorf("f%d cached: %v, want %v (entries %v)", i, got, want, files)
		}
	}
}

// A damaged entry is removed and reported as a miss, and nothing of it
// is left in the job's directory.
func TestCacheDamagedEntry(t *testing.T) {
	for _, codec := range []string{codecZstd, codecRaw} {
		t.Run(codec, func(t *testing.T) {
			c := NewCache(filepath.Join(t.TempDir(), "files"), 0, nil)
			root := jobRoot(t)
			body := compressible(32 << 10)
			if codec == codecRaw {
				body = randomBytes(32 << 10)
			}
			in := placeInput(t, root, "in", body)
			c.Put(root, in)
			path := filepath.Join(c.Dir(), in.SHA256+codec)
			raw, err := os.ReadFile(path) //nolint:gosec // the test's own file
			if err != nil {
				t.Fatalf("entry not written: %v (have %v)", err, cacheFiles(t, c))
			}
			raw[len(raw)/2] ^= 0xff
			if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // the test's own file
				t.Fatal(err)
			}
			dst := jobRoot(t)
			if c.Get(dst, 0, in) {
				t.Fatal("a damaged entry was a hit")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("the damaged entry is still there")
			}
			if left, _ := os.ReadDir(dstPath(t, dst)); len(left) != 0 {
				t.Fatalf("left in the job's directory: %v", left)
			}
		})
	}
}

func dstPath(t *testing.T, root *os.Root) string {
	t.Helper()
	return root.Name()
}

// Files the agent does not know (another agent's codec, a stray file)
// are neither read nor counted nor removed.
func TestCacheUnknownSuffix(t *testing.T) {
	c := NewCache(filepath.Join(t.TempDir(), "files"), 3<<10, nil)
	root := jobRoot(t)
	body := randomBytes(512)
	in := placeInput(t, root, "in", body)
	if err := os.MkdirAll(c.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	future := filepath.Join(c.Dir(), in.SHA256+".xz")
	if err := os.WriteFile(future, randomBytes(64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if c.Get(jobRoot(t), 0, in) {
		t.Fatal("an unknown codec was read")
	}
	c.Put(root, in)
	if _, err := os.Stat(future); err != nil {
		t.Fatal("an unknown codec's entry was removed")
	}
	if !c.Get(jobRoot(t), 0, in) {
		t.Fatalf("an unknown codec's large file pushed out a known entry: %v", cacheFiles(t, c))
	}
}

// Many workers, and agents sharing the directory, write at once: every
// entry left is whole and named for its bytes, and no temporary file is
// left behind.
func TestCacheConcurrentWriters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	root := jobRoot(t)
	var ins []siteagent.InputFile
	for i := range 8 {
		ins = append(ins, placeInput(t, root, fmt.Sprintf("f%d", i), compressible(16<<10+i)))
	}
	// Two "agents" (caches on one directory), eight workers each.
	caches := []*Cache{NewCache(dir, 0, nil), NewCache(dir, 0, nil)}
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := caches[w%2]
			for i := range ins {
				in := ins[(i+w)%len(ins)]
				c.Put(root, in)
				dst, err := os.OpenRoot(t.TempDir())
				if err != nil {
					t.Error(err)
					return
				}
				if !c.Get(dst, i, in) {
					t.Errorf("worker %d: miss on %s after Put", w, in.Name)
				}
				_ = dst.Close()
			}
		}()
	}
	wg.Wait()
	files := cacheFiles(t, caches[0])
	entries := 0
	for _, f := range files {
		switch {
		case strings.HasPrefix(f, cacheTmpPrefix):
			t.Errorf("temporary file left: %s", f)
		case isEntryName(f):
			entries++
		}
	}
	if entries != len(ins) {
		t.Fatalf("%d entries for %d files: %v", entries, len(ins), files)
	}
	for _, in := range ins {
		dst := jobRoot(t)
		if !caches[1].Get(dst, 0, in) || !bytes.Equal(readBack(t, dst, in.Name), readBack(t, root, in.Name)) {
			t.Fatalf("%s did not come back whole", in.Name)
		}
	}
}

// A file that changed in the job's directory after it was checked is
// not cached under the manifest's digest.
func TestCachePutChecksDigest(t *testing.T) {
	c := NewCache(filepath.Join(t.TempDir(), "files"), 0, nil)
	root := jobRoot(t)
	in := placeInput(t, root, "in", []byte("the manifest's bytes"))
	if err := root.WriteFile("in", []byte("other bytes, same size"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.Put(root, in)
	if files := cacheFiles(t, c); len(files) != 0 {
		t.Fatalf("cached a file that does not match its digest: %v", files)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"1024": 1024, "2G": 2 << 30, "500M": 500 << 20, "1gib": 1 << 30, "64KB": 64 << 10, "0": 0} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "G", "-1", "2X", "1.5G"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) accepted", bad)
		}
	}
}

// Servers sharing the cache: the lowest positive limit any sets holds.
func TestCacheServerLimits(t *testing.T) {
	c := NewCache(t.TempDir(), 1000, nil)
	c.SetServerLimitFor("https://a.example.edu", 600)
	c.SetServerLimitFor("https://b.example.edu", 0)
	if got := c.Limit(); got != 600 {
		t.Fatalf("limit %d", got)
	}
	c.SetServerLimitFor("https://b.example.edu", 400)
	c.SetServerLimitFor("https://a.example.edu", 5000)
	if got := c.Limit(); got != 400 {
		t.Fatalf("limit %d", got)
	}
}
