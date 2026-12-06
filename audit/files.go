package audit

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// rotatedFile is one rotated journal file, Path.<N>, compressed or not. When
// both forms exist the gzip is complete (it is renamed into place only after
// it is synced), and the plain file is about to be removed.
type rotatedFile struct {
	n     int64
	plain string // path, or "" when absent
	gz    string // path, or "" when absent
}

func (rf rotatedFile) path() string {
	if rf.plain != "" {
		return rf.plain
	}
	return rf.gz
}

// parseRotatedName reports whether name is <base>.<N> or <base>.<N>.gz.
func parseRotatedName(base, name string) (n int64, gz bool, ok bool) {
	rest, found := strings.CutPrefix(name, base+".")
	if !found {
		return 0, false, false
	}
	rest, gz = strings.CutSuffix(rest, ".gz")
	if rest == "" || strings.TrimLeft(rest, "0123456789") != "" {
		return 0, false, false
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n <= 0 {
		return 0, false, false
	}
	return n, gz, true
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
		n, gz, ok := parseRotatedName(base, e.Name())
		if !ok {
			continue
		}
		rf := byN[n]
		if rf == nil {
			rf = &rotatedFile{n: n}
			byN[n] = rf
		}
		p := filepath.Join(dir, e.Name())
		if gz {
			rf.gz = p
		} else {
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

// openRead opens a journal file for reading, decompressing a .gz file.
func openRead(path string) (io.ReadCloser, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0) //nolint:gosec // G304: a journal file the caller named
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(path, ".gz") {
		return f, nil
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &gzipFile{Reader: gz, f: f}, nil
}

type gzipFile struct {
	*gzip.Reader
	f *os.File
}

func (g *gzipFile) Close() error {
	return errors.Join(g.Reader.Close(), g.f.Close())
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
