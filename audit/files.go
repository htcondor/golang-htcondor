package audit

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/klauspost/compress/zstd"

	"github.com/htcondor/golang-htcondor/config"
)

// Compression is how rotated journal files are compressed. The zero value
// is CompressZstd.
type Compression uint8

const (
	// CompressZstd writes rotated files as <name>.<N>.zst.
	CompressZstd Compression = iota
	// CompressGzip writes rotated files as <name>.<N>.gz.
	CompressGzip
	// CompressNone leaves rotated files uncompressed.
	CompressNone
)

// String returns the AUDIT_LOG_COMPRESS spelling of c.
func (c Compression) String() string {
	switch c {
	case CompressZstd:
		return "zstd"
	case CompressGzip:
		return "gzip"
	case CompressNone:
		return "none"
	}
	return fmt.Sprintf("Compression(%d)", uint8(c))
}

// suffix is the file name suffix c gives a rotated file.
func (c Compression) suffix() string {
	switch c {
	case CompressZstd:
		return zstdSuffix
	case CompressGzip:
		return gzipSuffix
	}
	return ""
}

// ParseCompression parses an AUDIT_LOG_COMPRESS value: zstd, gzip, none,
// or a boolean, where true means zstd and false means none.
func ParseCompression(s string) (Compression, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "zstd":
		return CompressZstd, nil
	case "gzip":
		return CompressGzip, nil
	case "none":
		return CompressNone, nil
	}
	b, ok := config.StringIsBooleanParam(s)
	if !ok {
		return 0, fmt.Errorf("%q is not zstd, gzip, none or a boolean", s)
	}
	if b {
		return CompressZstd, nil
	}
	return CompressNone, nil
}

const (
	zstdSuffix = ".zst"
	gzipSuffix = ".gz"
)

// compressedSuffixes are the suffixes of a compressed rotated file, in the
// order a reader looks for them. Every reader reads every form, whatever
// the journal writes now: a site that changes AUDIT_LOG_COMPRESS keeps
// files of the old form.
var compressedSuffixes = []string{zstdSuffix, gzipSuffix}

// Bounds on what decoding a zstd file may allocate. A frame's window is the
// memory its decoder needs; one that declares a larger window is refused
// rather than allocated. The journal writes 8 MiB windows, as does the
// zstd command at every level below --ultra.
const zstdMaxWindow = 16 << 20

// zstdEncoderOptions compress rotated files in the background, one
// goroutine each, in bounded memory: daemons run many journals on shared
// hosts.
var zstdEncoderOptions = []zstd.EOption{
	zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
	zstd.WithEncoderConcurrency(1),
	zstd.WithWindowSize(8 << 20),
	zstd.WithLowerEncoderMem(true),
}

var zstdDecoderOptions = []zstd.DOption{
	zstd.WithDecoderConcurrency(1),
	zstd.WithDecoderLowmem(true),
	zstd.WithDecoderMaxWindow(zstdMaxWindow),
	zstd.WithDecoderMaxMemory(zstdMaxWindow),
}

// rotatedFile is one rotated journal file, Path.<N>, compressed or not.
// When the plain file and a compressed one both exist, the compressed one
// is complete (it is renamed into place only after it is synced), and the
// plain file is about to be removed.
type rotatedFile struct {
	n     int64
	plain string // path, or "" when absent
	zst   string // path, or "" when absent
	gz    string // path, or "" when absent
}

func (rf rotatedFile) path() string {
	if rf.plain != "" {
		return rf.plain
	}
	return rf.compressed()
}

// compressed returns a compressed form of the file, or "".
func (rf rotatedFile) compressed() string {
	if rf.zst != "" {
		return rf.zst
	}
	return rf.gz
}

// parseRotatedName reports whether name is <base>.<N>, <base>.<N>.zst or
// <base>.<N>.gz. suffix is the compressed suffix, or "".
func parseRotatedName(base, name string) (n int64, suffix string, ok bool) {
	rest, found := strings.CutPrefix(name, base+".")
	if !found {
		return 0, "", false
	}
	for _, sfx := range compressedSuffixes {
		if r, cut := strings.CutSuffix(rest, sfx); cut {
			rest, suffix = r, sfx
			break
		}
	}
	if rest == "" || strings.TrimLeft(rest, "0123456789") != "" {
		return 0, "", false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 {
		return 0, "", false
	}
	return n, suffix, true
}

// compressedSuffix returns path's compressed suffix, or "".
func compressedSuffix(path string) string {
	for _, sfx := range compressedSuffixes {
		if strings.HasSuffix(path, sfx) {
			return sfx
		}
	}
	return ""
}

// listRotated returns the rotated files beside active, oldest first.
func listRotated(active string) ([]rotatedFile, error) {
	dir, base := filepath.Split(active)
	if dir == "" {
		dir = "."
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byN := map[int64]*rotatedFile{}
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		n, sfx, ok := parseRotatedName(base, e.Name())
		if !ok {
			continue
		}
		rf := byN[n]
		if rf == nil {
			rf = &rotatedFile{n: n}
			byN[n] = rf
		}
		p := filepath.Join(dir, e.Name())
		switch sfx {
		case zstdSuffix:
			rf.zst = p
		case gzipSuffix:
			rf.gz = p
		default:
			rf.plain = p
		}
	}
	out := make([]rotatedFile, 0, len(byN))
	for _, rf := range byN {
		out = append(out, *rf)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].n < out[b].n })
	return out, nil
}

// findRotated returns rotated file n of the journal whose active file is
// active, uncompressed or compressed. It looks the names up rather than
// listing the directory: the writer renames a compressed file into place
// before removing the plain one, so one of them is always there, where a
// listing taken meanwhile can miss both.
func findRotated(active string, n int64) (string, bool) {
	p := fmt.Sprintf("%s.%d", active, n)
	if _, err := os.Lstat(p); err == nil {
		return p, true
	}
	for _, sfx := range compressedSuffixes {
		if _, err := os.Lstat(p + sfx); err == nil {
			return p + sfx, true
		}
	}
	return "", false
}

// openRead opens a journal file for reading, decompressing a .zst or .gz
// file.
func openRead(path string) (io.ReadCloser, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0) //nolint:gosec // G304: a journal file the caller named
	if err != nil {
		return nil, err
	}
	switch compressedSuffix(path) {
	case zstdSuffix:
		zr, err := zstd.NewReader(f, zstdDecoderOptions...)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return &zstdFile{Decoder: zr, f: f}, nil
	case gzipSuffix:
		gz, err := gzip.NewReader(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return &gzipFile{Reader: gz, f: f}, nil
	}
	return f, nil
}

// openReadMoved opens a journal file, or, when a rotated file named
// uncompressed is gone, the compressed file it became since it was named.
// It returns the path it opened.
func openReadMoved(path string) (io.ReadCloser, string, error) {
	rc, err := openRead(path)
	if !errors.Is(err, fs.ErrNotExist) || compressedSuffix(path) != "" {
		return rc, path, err
	}
	for _, sfx := range compressedSuffixes {
		if crc, cerr := openRead(path + sfx); cerr == nil {
			return crc, path + sfx, nil
		}
	}
	return nil, path, err
}

type gzipFile struct {
	*gzip.Reader
	f *os.File
}

func (g *gzipFile) Close() error {
	return errors.Join(g.Reader.Close(), g.f.Close())
}

type zstdFile struct {
	*zstd.Decoder
	f *os.File
}

func (z *zstdFile) Close() error {
	z.Decoder.Close()
	return z.f.Close()
}

// newCompressor returns a writer that compresses to w as c says.
func newCompressor(c Compression, w io.Writer) (io.WriteCloser, error) {
	switch c {
	case CompressZstd:
		return zstd.NewWriter(w, zstdEncoderOptions...)
	case CompressGzip:
		return gzip.NewWriter(w), nil
	}
	return nil, fmt.Errorf("audit: no compressor for %v", c)
}

// forEachLine calls fn with each line of r, newline included. complete is
// false for a last line with no newline.
func forEachLine(r io.Reader, fn func(line []byte, complete bool) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			complete := line[len(line)-1] == '\n'
			if ferr := fn(line, complete); ferr != nil {
				return ferr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// parseRecord parses a line and reports whether it is a journal record:
// a ClassAd with a StreamId and a Seq.
func parseRecord(line []byte) (*classad.ClassAd, bool) {
	ad, err := ParseLine(line)
	if err != nil || ad == nil {
		return nil, false
	}
	if _, ok := adInt(ad, AttrSeq); !ok {
		return ad, false
	}
	if adString(ad, AttrStreamID) == "" {
		return ad, false
	}
	return ad, true
}

// scanResult describes a journal file's contents.
type scanResult struct {
	size     int64
	hash     hash.Hash // SHA-256 of every byte
	firstAd  *classad.ClassAd
	lastLine []byte // the last complete record line, newline included
	lastAd   *classad.ClassAd
	// tail is the bytes after lastLine (or the whole file when there is no
	// record): complete lines that are not records, and a partial last line.
	tail int64
	// partial is the length of a last line with no newline.
	partial int64
	// streamID is a StreamId seen in the file, even on a line that is not
	// otherwise a record.
	streamID string
	// maxRot is the highest RotationSeq any record names.
	maxRot int64
}

func scanRecords(r io.Reader) (scanResult, error) {
	res := scanResult{hash: sha256.New()}
	err := forEachLine(r, func(line []byte, complete bool) error {
		res.size += int64(len(line))
		res.hash.Write(line)
		if !complete {
			res.partial = int64(len(line))
			res.tail += int64(len(line))
			return nil
		}
		ad, ok := parseRecord(line)
		if ad != nil {
			if s := adString(ad, AttrStreamID); s != "" {
				res.streamID = s
			}
		}
		if !ok {
			res.tail += int64(len(line))
			return nil
		}
		if r, ok := adInt(ad, AttrRotationSeq); ok {
			res.maxRot = max(res.maxRot, r)
		}
		if res.firstAd == nil {
			res.firstAd = ad
		}
		res.lastLine = bytes.Clone(line)
		res.lastAd = ad
		res.tail = 0
		return nil
	})
	return res, err
}

// lastRecord returns the last record line of the file at path.
func lastRecord(path string) ([]byte, *classad.ClassAd, string, error) {
	r, err := openRead(path)
	if err != nil {
		return nil, nil, "", err
	}
	defer func() { _ = r.Close() }()
	res, err := scanRecords(r)
	if err != nil {
		return nil, nil, res.streamID, err
	}
	if res.lastAd == nil {
		return nil, nil, res.streamID, errors.New("no records")
	}
	return res.lastLine, res.lastAd, res.streamID, nil
}

// seqRange returns the first and last Seq of the records in the file at path.
func seqRange(path string) (first, last int64, err error) {
	r, err := openRead(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = r.Close() }()
	res, err := scanRecords(r)
	if err != nil {
		return 0, 0, err
	}
	if res.firstAd == nil {
		return 0, 0, errors.New("no records")
	}
	first, _ = adInt(res.firstAd, AttrSeq)
	last, _ = adInt(res.lastAd, AttrSeq)
	return first, last, nil
}
