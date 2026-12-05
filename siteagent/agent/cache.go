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

// The input cache (design_notes/SITE_AGENT.md, "The agent's cache"): a
// directory of files named by the SHA-256 of their uncompressed bytes,
// so the same input sent for a second job is taken from here instead
// of from the access point.
//
// Every agent process of the user may share the directory (login nodes
// share $HOME), so nothing here depends on one process: an entry is
// written to a temporary file and renamed into place whole, never
// changed after, and checked against its name each time it is read.
// Recency is the entry's modification time, which a hit sets.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// DefaultCacheLimit is the cache's limit on disk, after compression.
const DefaultCacheLimit int64 = 2 << 30

// Codecs: an entry's suffix says how it is stored. Readers skip
// suffixes they do not know, so a later agent can add codecs to a
// directory an older one shares.
const (
	codecZstd = ".zst"
	codecRaw  = ".raw"
)

// sha256Pattern is a digest as manifests and entry names spell it.
var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// cacheCodecs are the codecs this agent reads, in the order it looks.
var cacheCodecs = []string{codecZstd, codecRaw}

// cacheTmpPrefix starts the temporary files of entries being written.
// Their names are not entry names, so a reader never sees them.
const cacheTmpPrefix = ".tmp-"

// cacheTmpMaxAge is how old a temporary file must be before a sweep
// removes it: one older than this is from a writer that died.
const cacheTmpMaxAge = 24 * time.Hour

// zstdMinSaving is how much smaller zstd must make a file for the
// compressed copy to be kept: under 5% saved, the raw bytes are stored
// instead (archives, images, already-compressed data).
const zstdMinSavingPercent = 5

// CacheDir is $XDG_CACHE_HOME/htcondor-site-agent/files, or
// ~/.cache/htcondor-site-agent/files.
func CacheDir() (string, error) {
	dir, err := xdgDir("XDG_CACHE_HOME", ".cache")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, appDir, "files"), nil
}

// Cache is the input cache.
type Cache struct {
	dir string
	log *slog.Logger

	mu sync.Mutex
	// limit is the agent's own limit; serverLimits are the servers',
	// by server, when they have lowered it. The lowest applies.
	limit        int64
	serverLimits map[string]int64
	// now is the clock recency is kept by. Tests replace it.
	now func() time.Time
}

// NewCache returns the cache in dir, holding at most limit bytes on
// disk (DefaultCacheLimit when limit is zero or less).
func NewCache(dir string, limit int64, log *slog.Logger) *Cache {
	if limit <= 0 {
		limit = DefaultCacheLimit
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Cache{dir: dir, limit: limit, log: log, now: time.Now}
}

// Dir is the cache's directory.
func (c *Cache) Dir() string { return c.dir }

// SetServerLimit applies the server's limit: a positive one lower than
// the agent's own is used instead; anything else is ignored.
func (c *Cache) SetServerLimit(n int64) { c.SetServerLimitFor("", n) }

// SetServerLimitFor applies one server's limit, when several servers
// share the cache: the lowest positive one is used.
func (c *Cache) SetServerLimitFor(server string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.serverLimits == nil {
		c.serverLimits = map[string]int64{}
	}
	c.serverLimits[server] = n
}

// Limit is the limit in force.
func (c *Cache) Limit() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := c.limit
	for _, n := range c.serverLimits {
		if n > 0 && n < limit {
			limit = n
		}
	}
	return limit
}

func (c *Cache) entryPath(sum, codec string) string { return filepath.Join(c.dir, sum+codec) }

// errCacheDamaged is an entry whose bytes are not what its name says.
var errCacheDamaged = errors.New("the cache entry is damaged")

// Get puts the input in into the job's directory from the cache, as
// writeInput would from the server. It reports whether it did; a miss
// or an entry that fails its check (which is then removed) is false,
// and the caller fetches the input instead.
func (c *Cache) Get(root *os.Root, n int, in siteagent.InputFile) bool {
	if in.URL != "" || !sha256Pattern.MatchString(in.SHA256) {
		return false
	}
	for _, codec := range cacheCodecs {
		path := c.entryPath(in.SHA256, codec)
		f, err := os.Open(path) //nolint:gosec // our cache; the name is a checked digest
		if err != nil {
			continue
		}
		err = c.restore(root, n, in, f, codec)
		_ = f.Close()
		if err == nil {
			now := c.now()
			_ = os.Chtimes(path, now, now)
			return true
		}
		if errors.Is(err, errCacheDamaged) {
			c.log.Warn("removing a damaged cache entry", "entry", filepath.Base(path), "error", err)
			_ = os.Remove(path)
			continue
		}
		c.log.Warn("could not take an input from the cache", "input", in.Name, "error", err)
		return false
	}
	return false
}

// restore decompresses an entry into the job's directory, checking the
// digest as it streams.
func (c *Cache) restore(root *os.Root, n int, in siteagent.InputFile, f *os.File, codec string) error {
	var body io.Reader = f
	if codec == codecZstd {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		if err != nil {
			return fmt.Errorf("%w: %w", errCacheDamaged, err)
		}
		defer dec.Close()
		body = dec
	}
	src := &readErrs{r: body}
	err := writeInput(root, n, in, src)
	switch {
	case err == nil:
		return nil
	case src.err != nil:
		// The decompressor failed: the entry is bad.
		return fmt.Errorf("%w: %w", errCacheDamaged, src.err)
	case errors.Is(err, errInputChanged):
		// The bytes came out whole but are not the named ones.
		return fmt.Errorf("%w: %w", errCacheDamaged, err)
	}
	return err
}

// readErrs remembers the error its reader returned, other than EOF, so
// a failure to read the entry is told from a failure to write the job's
// file.
type readErrs struct {
	r   io.Reader
	err error
}

func (r *readErrs) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// Put adds the input, now in the job's directory, to the cache. It
// reads the file again and enters it only if its size and digest are
// still the manifest's. Not caching is never an error the job sees: Put
// logs and returns.
func (c *Cache) Put(root *os.Root, in siteagent.InputFile) {
	if in.URL != "" || !sha256Pattern.MatchString(in.SHA256) {
		return
	}
	if err := c.put(root, in); err != nil {
		c.log.Info("input not cached", "input", in.Name, "reason", err)
	}
}

func (c *Cache) put(root *os.Root, in siteagent.InputFile) error {
	if c.has(in.SHA256) {
		return nil
	}
	limit := c.Limit()
	quarter := limit / 4
	// Raw is kept when zstd saves under 5%, and only within a quarter
	// of the limit; zstd's output is cut off at whichever bound is
	// smaller, so a file that will not be kept is not compressed whole.
	rawFits := in.Size <= quarter
	zstdCap := min(quarter, in.Size-in.Size*zstdMinSavingPercent/100)
	if !rawFits && zstdCap <= 0 {
		return fmt.Errorf("%d bytes is more than a quarter of the cache's %d-byte limit", in.Size, limit)
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}

	codec := codecZstd
	tmp, size, err := c.writeTemp(root, in, func(w io.Writer) (io.WriteCloser, error) {
		return zstd.NewWriter(w, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedDefault))
	}, zstdCap)
	if errors.Is(err, errOverCap) {
		if !rawFits {
			return fmt.Errorf("compressed, it is still more than a quarter of the cache's %d-byte limit", limit)
		}
		codec = codecRaw
		tmp, size, err = c.writeTemp(root, in, nil, quarter)
	}
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp)
		}
	}()

	unlock, err := lockFile(filepath.Join(c.dir, ".lock"), 30*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	if c.has(in.SHA256) {
		return nil // another worker or agent stored it meanwhile
	}
	if err := c.evict(limit - size); err != nil {
		return err
	}
	now := c.now()
	_ = os.Chtimes(tmp, now, now)
	if err := os.Rename(tmp, c.entryPath(in.SHA256, codec)); err != nil {
		return err
	}
	committed = true
	c.log.Debug("input cached", "input", in.Name, "sha256", in.SHA256, "codec", codec, "bytes", size)
	return nil
}

// has reports whether an entry for sum exists in a codec this agent
// reads.
func (c *Cache) has(sum string) bool {
	for _, codec := range cacheCodecs {
		if _, err := os.Stat(c.entryPath(sum, codec)); err == nil {
			return true
		}
	}
	return false
}

// errOverCap is an entry that grew past what it may take on disk.
var errOverCap = errors.New("over the size this entry may take")

// capWriter fails a write that would pass max bytes.
type capWriter struct {
	w   io.Writer
	n   int64
	max int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.max {
		return 0, errOverCap
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeTemp writes the input from the job's directory to a temporary
// file in the cache, through the encoder enc makes (raw when nil),
// failing with errOverCap once it would pass capBytes. It checks the
// size and digest of what it read, and returns the file and its size.
func (c *Cache) writeTemp(root *os.Root, in siteagent.InputFile,
	enc func(io.Writer) (io.WriteCloser, error), capBytes int64) (string, int64, error) {
	src, err := root.Open(in.Name)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = src.Close() }()
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(c.dir, cacheTmpPrefix+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in our cache
	if err != nil {
		return "", 0, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	cw := &capWriter{w: f, max: capBytes}
	var w io.Writer = cw
	var closer io.Closer
	if enc != nil {
		e, err := enc(cw)
		if err != nil {
			return "", 0, err
		}
		w, closer = e, e
	}
	h := sha256.New()
	got, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(src, in.Size+1))
	if closer != nil {
		if cerr := closer.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return "", 0, err
	}
	if got != in.Size || hex.EncodeToString(h.Sum(nil)) != in.SHA256 {
		return "", 0, errors.New("the file in the job's directory no longer matches its manifest")
	}
	if err := f.Sync(); err != nil {
		return "", 0, err
	}
	if err := f.Close(); err != nil {
		return "", 0, err
	}
	ok = true
	return tmp, cw.n, nil
}

// cacheEntry is one entry on disk.
type cacheEntry struct {
	path string
	size int64
	used time.Time
}

// entries lists the entries in codecs this agent knows, and removes
// temporary files left by writers that died.
func (c *Cache) entries() ([]cacheEntry, error) {
	ents, err := os.ReadDir(c.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]cacheEntry, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if strings.HasPrefix(name, cacheTmpPrefix) {
			if c.now().Sub(info.ModTime()) > cacheTmpMaxAge {
				_ = os.Remove(filepath.Join(c.dir, name))
			}
			continue
		}
		if !isEntryName(name) {
			continue
		}
		out = append(out, cacheEntry{path: filepath.Join(c.dir, name), size: info.Size(), used: info.ModTime()})
	}
	return out, nil
}

// isEntryName reports whether name is <sha256><codec> in a codec this
// agent reads.
func isEntryName(name string) bool {
	for _, codec := range cacheCodecs {
		if sum, ok := strings.CutSuffix(name, codec); ok && sha256Pattern.MatchString(sum) {
			return true
		}
	}
	return false
}

// evict removes the least recently used entries until the cache holds
// at most target bytes. The caller holds the cache's lock.
func (c *Cache) evict(target int64) error {
	ents, err := c.entries()
	if err != nil {
		return err
	}
	var total int64
	for _, e := range ents {
		total += e.size
	}
	if total <= target {
		return nil
	}
	sort.Slice(ents, func(i, j int) bool {
		if !ents[i].used.Equal(ents[j].used) {
			return ents[i].used.Before(ents[j].used)
		}
		return ents[i].path < ents[j].path
	})
	for _, e := range ents {
		if total <= target {
			break
		}
		if err := os.Remove(e.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		total -= e.size
		c.log.Debug("cache entry evicted", "entry", filepath.Base(e.path), "bytes", e.size)
	}
	return nil
}

// ParseSize reads a size: a byte count, or a number with K, M, G or T
// (powers of 1024, with or without a trailing "B" or "iB").
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	mult := int64(1)
	if t != "" {
		switch t[len(t)-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult > 1 {
			t = t[:len(t)-1]
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
	if err != nil || n < 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("%q is not a size such as 2G, 500M or 1048576", s)
	}
	return n * mult, nil
}
