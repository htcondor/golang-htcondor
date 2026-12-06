package audit

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// suffixCounts counts the journal's rotated files by compressed suffix
// ("" for plain).
func suffixCounts(t *testing.T, path string) map[string]int {
	t.Helper()
	rotated, err := listRotated(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, rf := range rotated {
		for _, p := range []string{rf.plain, rf.zst, rf.gz} {
			if p != "" {
				out[compressedSuffix(p)]++
			}
		}
	}
	return out
}

// checkAll reads the whole journal and verifies it: every record once, in
// order, the chain intact, and n events.
func checkAll(t *testing.T, path string, n int) []Line {
	t.Helper()
	lines := readLines(t, path, 0)
	checkContiguous(t, lines)
	checkChain(t, lines)
	if lines[0].Seq != 1 {
		t.Fatalf("first Seq %d", lines[0].Seq)
	}
	if got := len(ofType(lines, "session.created")); got != n {
		t.Fatalf("read %d events, want %d", got, n)
	}
	rep := Verify(journalFiles(t, path)...)
	requireOK(t, rep)
	if rep.Records != len(lines) {
		t.Errorf("Verify checked %d records, the reader returned %d", rep.Records, len(lines))
	}
	return lines
}

// A site that changes AUDIT_LOG_COMPRESS keeps the files already written.
// Every reader reads the mix in order, and the chain verifies.
func TestCompressionSettingChanged(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	events := 0
	for _, c := range []Compression{CompressZstd, CompressGzip, CompressNone} {
		opts.Compression = c
		rotatingJournal(t, opts, 25)
		events += 25
	}
	counts := suffixCounts(t, opts.Path)
	if counts[zstdSuffix] < 2 || counts[gzipSuffix] < 2 || counts[""] < 2 {
		t.Fatalf("rotated files by suffix %v, want zstd, gzip and plain", counts)
	}
	lines := checkAll(t, opts.Path, events)

	// Reading from a later Seq starts there.
	from := lines[len(lines)/2].Seq
	if tail := readLines(t, opts.Path, from); tail[0].Seq != from || len(tail) != len(lines)-len(lines)/2 {
		t.Errorf("reading from %d: first %d, %d lines", from, tail[0].Seq, len(tail))
	}

	// A following reader reads the mix, then what is written next, with
	// zstd again: the plain files left are compressed on Open.
	opts.Compression = CompressZstd
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	rotateTwice(t, j)
	readAllFollowing(t, r, j, 1)
}

// The oldest files are expired whatever their form, and OldestSeq is the
// first record of the oldest file kept.
func TestExpiryAcrossForms(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	for _, c := range []Compression{CompressGzip, CompressNone} {
		opts.Compression = c
		rotatingJournal(t, opts, 20)
	}
	if counts := suffixCounts(t, opts.Path); counts[gzipSuffix] < 2 || counts[""] < 2 {
		t.Fatalf("rotated files by suffix %v", counts)
	}
	// The files Open expires: all but the newest two, gzip and plain.
	rotated, err := listRotated(opts.Path)
	if err != nil {
		t.Fatal(err)
	}
	var before []string
	for _, rf := range rotated[:len(rotated)-2] {
		before = append(before, rf.path())
	}
	if !strings.HasSuffix(before[0], gzipSuffix) || compressedSuffix(before[len(before)-1]) != "" {
		t.Fatalf("expected to expire gzip and plain files: %v", before)
	}
	opts.Compression = CompressZstd
	opts.MaxNum = 2
	j := mustOpen(t, opts)
	rotateTwice(t, j)
	flush(t, j)
	oldest := j.Stats().OldestSeq
	mustClose(t, j)

	counts := suffixCounts(t, opts.Path)
	if counts[zstdSuffix] != 2 || len(counts) != 1 {
		t.Fatalf("rotated files by suffix %v, want the 2 newest, as zstd: %v", counts, journalFiles(t, opts.Path))
	}
	rotated, err = listRotated(opts.Path)
	if err != nil {
		t.Fatal(err)
	}
	if first, _, ok := firstRecord(rotated[0].path()); !ok || first != oldest {
		t.Errorf("OldestSeq %d, want %d, the first record of %s", oldest, first, rotated[0].path())
	}
	lines := readLines(t, opts.Path, 0)
	checkContiguous(t, lines)
	// The files expired on Open are named, in the form they had: a plain
	// one may have been compressed first.
	expired := map[string]bool{}
	for _, ad := range ofType(lines, TypeExpired) {
		expired[adString(ad, AttrFile)] = true
	}
	for _, f := range before {
		if !expired[filepath.Base(f)] && !expired[filepath.Base(f)+zstdSuffix] {
			t.Errorf("no expiry record names %s: %v", filepath.Base(f), expired)
		}
	}
	requireOK(t, Verify(journalFiles(t, opts.Path)...))
}

// Files listed uncompressed and compressed before they are opened are read
// from their compressed form.
func TestReaderReadsCompressedSinceListed(t *testing.T) {
	for _, c := range []Compression{CompressZstd, CompressGzip} {
		t.Run(c.String(), func(t *testing.T) {
			opts := testOptions(t)
			opts.MaxSize = 800
			opts.MaxNum = 100
			rotatingJournal(t, opts, 30)
			all := readLines(t, opts.Path, 0)
			from := all[len(all)/2].Seq
			r, err := NewReader(opts.Path, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			rotated, err := listRotated(opts.Path)
			if err != nil {
				t.Fatal(err)
			}
			for _, rf := range rotated {
				if err := compressFile(rf.plain, c); err != nil {
					t.Fatal(err)
				}
			}
			if counts := suffixCounts(t, opts.Path); counts[c.suffix()] != len(rotated) || counts[""] != 0 {
				t.Fatalf("rotated files by suffix %v", counts)
			}
			var got []Line
			for {
				l, err := r.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, l)
			}
			if len(got) != len(all) {
				t.Fatalf("read %d lines, want %d", len(got), len(all))
			}
			checkContiguous(t, got)
			if tail := readLines(t, opts.Path, from); tail[0].Seq != from {
				t.Errorf("reading from %d starts at %d", from, tail[0].Seq)
			}
		})
	}
}

// A crash part way through compression leaves a temporary file, or a
// complete compressed file beside the plain one. Open removes the first,
// keeps the second and removes the plain file, and compresses what is
// left plain.
func TestRecoverInterruptedCompression(t *testing.T) {
	for _, c := range []Compression{CompressZstd, CompressGzip} {
		t.Run(c.String(), func(t *testing.T) {
			opts := testOptions(t)
			opts.MaxSize = 800
			opts.MaxNum = 100
			rotatingJournal(t, opts, 30)
			// 1: compressed, but the plain file not yet removed.
			p1 := opts.Path + ".1"
			b := readFile(t, p1)
			var zb bytes.Buffer
			zw, err := newCompressor(c, &zb)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := zw.Write(b); err != nil {
				t.Fatal(err)
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			writeFile(t, p1+c.suffix(), zb.Bytes())
			// 2: half written.
			tmp := opts.Path + ".2" + c.suffix() + ".tmp"
			writeFile(t, tmp, zb.Bytes()[:zb.Len()/2])
			// Not a temporary file the journal writes.
			other := opts.Path + ".2.tmp"
			writeFile(t, other, []byte("keep"))

			opts.Compression = c
			j := mustOpen(t, opts)
			mustClose(t, j)

			if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s survived Open: %v", tmp, err)
			}
			if _, err := os.Stat(other); err != nil {
				t.Errorf("%s removed: %v", other, err)
			}
			if err := os.Remove(other); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(readAll(t, p1+c.suffix()), b) {
				t.Errorf("%s changed", p1+c.suffix())
			}
			counts := suffixCounts(t, opts.Path)
			if counts[""] != 0 || counts[c.suffix()] < 3 {
				t.Fatalf("rotated files by suffix %v, want all %s", counts, c.suffix())
			}
			checkAll(t, opts.Path, 30)
		})
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	r, err := openRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// zstdFrame returns a zstd frame whose header declares the window size of
// desc (see RFC 8878, section 3.1.1.1), holding one raw byte.
func zstdFrame(desc []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 0xFD2FB528)
	b = append(b, desc...)
	// One last raw block of one byte: Last_Block 1, Block_Type 0, size 1.
	b = append(b, 1|1<<3, 0, 0, 'x')
	return b
}

// A zstd file whose frame declares a window over the decoder's bound is
// refused before the window is allocated.
func TestZstdDecoderBoundsWindow(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		desc []byte
	}{
		// Window_Descriptor exponent 31: a 2 TiB window.
		{"window descriptor", []byte{0x00, 31 << 3}},
		// Exponent 20: 1 GiB.
		{"1 GiB window", []byte{0x00, 20 << 3}},
		// Single segment, 8-byte content size 2^40: the window is the
		// content size.
		{"single segment", binary.LittleEndian.AppendUint64([]byte{0xE0}, 1<<40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".1.zst")
			writeFile(t, path, zstdFrame(tc.desc))
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			r, err := openRead(path)
			if err == nil {
				_, err = io.ReadAll(r)
				_ = r.Close()
			}
			runtime.ReadMemStats(&after)
			if err == nil {
				t.Fatal("read a frame with an oversized window")
			}
			if !errors.Is(err, zstd.ErrWindowSizeExceeded) && !errors.Is(err, zstd.ErrDecoderSizeExceeded) {
				t.Errorf("error %v, want the window refused", err)
			}
			alloc := after.TotalAlloc - before.TotalAlloc
			if alloc > 1<<20 {
				t.Errorf("allocated %d bytes refusing the frame", alloc)
			}
			t.Logf("refused after allocating %d bytes: %v", alloc, err)
		})
	}
	// A window within the bound is read.
	path := filepath.Join(dir, "small.1.zst")
	writeFile(t, path, zstdFrame([]byte{0x00, 0}))
	if b := readAll(t, path); string(b) != "x" {
		t.Errorf("read %q from a 1 KiB-window frame", b)
	}
}
