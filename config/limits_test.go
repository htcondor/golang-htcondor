package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// chainFS is n files, f0 to f(n-1), each including the next, and f(n),
// which sets END.
func chainFS(n int) fstest.MapFS {
	fsys := fstest.MapFS{}
	for i := 0; i < n; i++ {
		fsys[fmt.Sprintf("f%d", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("include : f%d\n", i+1))}
	}
	fsys[fmt.Sprintf("f%d", n)] = &fstest.MapFile{Data: []byte("END = 1\n")}
	return fsys
}

// readChain reads root text that includes f0, with opts and fsys.
func readChain(opts ConfigOptions, fsys fstest.MapFS) (*Config, error) {
	opts.SkipDefaults, opts.NoEnvOverrides, opts.FS = true, true, fsys
	c := NewEmptyWithOptions(opts)
	return c, c.ReadSource("root", strings.NewReader("include : f0\n"))
}

// An included file is read one deeper than the text that names it, as
// HTCondor's Parse_macros reads it, so includes stop at
// CONFIG_MAX_NESTING_DEPTH: the root is depth 0, and text at depth 19 may not
// include.
func TestIncludeNestingDepth(t *testing.T) {
	// f0 is read at depth 1 and f17 at depth 18, which includes f18 at
	// depth 19; f18 could include nothing more.
	c, err := readChain(ConfigOptions{}, chainFS(18))
	if err != nil {
		t.Fatalf("18 includes: %v", err)
	}
	if _, ok := c.Get("END"); !ok {
		t.Fatal("18 includes: END is not set")
	}
	for _, n := range []int{19, 30} {
		if _, err := readChain(ConfigOptions{}, chainFS(n)); err == nil || !strings.Contains(err.Error(), "includes nested too deep") {
			t.Fatalf("%d includes: err = %v, want includes nested too deep", n, err)
		}
	}
	// After an include, the text that named it is at its own depth again:
	// g, read twice at depth 1, has 17 includes below it each time.
	fsys := chainFS(17)
	fsys["g"] = &fstest.MapFile{Data: []byte("include : f0\n")}
	c = NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, NoEnvOverrides: true, FS: fsys})
	if err := c.ReadSource("root", strings.NewReader("include : g\ninclude : g\n")); err != nil {
		t.Fatalf("g twice: %v", err)
	}
}

func TestMaxNestingDepth(t *testing.T) {
	opts := ConfigOptions{MaxNestingDepth: 3}
	if _, err := readChain(opts, chainFS(1)); err != nil {
		t.Fatalf("1 include below f0 with 3: %v", err)
	}
	if _, err := readChain(opts, chainFS(2)); err == nil || !strings.Contains(err.Error(), "includes nested too deep") {
		t.Fatalf("2 includes below f0 with 3: err = %v", err)
	}
}

func TestMaxSourceBytes(t *testing.T) {
	root := "include : f0\n"
	fsys := chainFS(2) // f0 and f1 are 13 bytes each, f2 is 8
	total := int64(len(root) + 13 + 13 + 8)
	read := func(limit int64) error {
		c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, NoEnvOverrides: true, FS: fsys, MaxSourceBytes: limit})
		return c.ReadSource("root", strings.NewReader(root))
	}
	if err := read(total); err != nil {
		t.Fatalf("limit %d, exactly the text: %v", total, err)
	}
	if err := read(total - 1); !errors.Is(err, ErrMaxSourceBytes) {
		t.Fatalf("limit %d: err = %v, want ErrMaxSourceBytes", total-1, err)
	}
	if err := read(0); err != nil {
		t.Fatalf("no limit: %v", err)
	}
	// It counts across ReadSource calls.
	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, NoEnvOverrides: true, MaxSourceBytes: 10})
	if err := c.ReadSource("a", strings.NewReader("A = 12345\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadSource("b", strings.NewReader("B = 1\n")); !errors.Is(err, ErrMaxSourceBytes) {
		t.Fatalf("second text: err = %v, want ErrMaxSourceBytes", err)
	}
}

// A file included twice by each of a chain of files is read 2^n times;
// MaxSourceBytes stops it after the limit's worth of text, not after all of
// them.
func TestMaxSourceBytesStopsFanOut(t *testing.T) {
	fsys := fstest.MapFS{}
	const depth = 18
	for i := 0; i < depth; i++ {
		fsys[fmt.Sprintf("f%d", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("include : f%d\ninclude : f%d\n", i+1, i+1))}
	}
	fsys[fmt.Sprintf("f%d", depth)] = &fstest.MapFile{Data: []byte("END = 1\n")}
	start := time.Now()
	_, err := readChain(ConfigOptions{MaxSourceBytes: 64 << 10}, fsys)
	if !errors.Is(err, ErrMaxSourceBytes) {
		t.Fatalf("err = %v, want ErrMaxSourceBytes", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}
