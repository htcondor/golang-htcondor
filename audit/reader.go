package audit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/PelicanPlatform/classad/classad"
)

// Line is one line of a journal file.
type Line struct {
	// Raw is the line's exact bytes, newline included. Its SHA-256 is the
	// next record's PrevHash.
	Raw []byte
	// Ad is the parsed record, or nil when the line is not a record.
	Ad *classad.ClassAd
	// Seq is the record's Seq, or 0 when the line is not a record.
	Seq int64
	// File and LineNo locate the line (LineNo counts from 1).
	File   string
	LineNo int
}

// Reader iterates a journal's lines in order: the rotated files oldest
// first, then the active file. A partial last line (one the writer has not
// finished) is not returned.
type Reader struct {
	active  string
	files   []string
	lastRot int64 // highest rotated file number queued
	next    int
	from    int64
	reached bool // a record with Seq >= from has been returned

	cur    io.ReadCloser
	br     *bufio.Reader
	file   string
	lineNo int
}

// NewReader returns a reader over the journal whose active file is active,
// starting at the first record with Seq >= fromSeq. Lines that are not
// records are returned only once that record has been reached.
func NewReader(active string, fromSeq int64) (*Reader, error) {
	rotated, err := listRotated(active)
	if err != nil {
		return nil, err
	}
	r := &Reader{active: active, from: fromSeq}
	for _, rf := range rotated {
		r.files = append(r.files, rf.path())
		r.lastRot = rf.n
	}
	r.files = append(r.files, active)
	if fromSeq > 1 {
		// Start from the newest file whose first record is at or before
		// fromSeq.
		for i := len(r.files) - 1; i > 0; i-- {
			if first, ok := firstSeq(r.files[i]); ok && first <= fromSeq {
				r.next = i
				break
			}
		}
	}
	if fromSeq <= 1 {
		r.reached = true
	}
	return r, nil
}

func firstSeq(path string) (int64, bool) {
	rc, err := openRead(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = rc.Close() }()
	var seq int64
	var found bool
	errStop := errors.New("stop")
	_ = forEachLine(rc, func(line []byte, complete bool) error {
		if !complete {
			return errStop
		}
		if ad, ok := parseRecord(line); ok {
			seq, _ = adInt(ad, AttrSeq)
			found = true
			return errStop
		}
		return nil
	})
	return seq, found
}

// Next returns the next line, or io.EOF when there are no more.
func (r *Reader) Next() (Line, error) {
	for {
		if r.br == nil {
			if err := r.openNext(); err != nil {
				return Line{}, err
			}
		}
		raw, err := r.br.ReadBytes('\n')
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			r.lineNo++
			l := Line{Raw: raw, File: r.file, LineNo: r.lineNo}
			if ad, ok := parseRecord(raw); ok {
				l.Ad = ad
				l.Seq, _ = adInt(ad, AttrSeq)
			}
			if !r.reached {
				if l.Ad == nil || l.Seq < r.from {
					continue
				}
				r.reached = true
			}
			return l, nil
		}
		if err != nil && err != io.EOF {
			return Line{}, fmt.Errorf("audit: read %s: %w", r.file, err)
		}
		// End of this file; a partial last line is left for later.
		_ = r.cur.Close()
		r.cur, r.br = nil, nil
	}
}

func (r *Reader) openNext() error {
	for r.next < len(r.files) {
		p := r.files[r.next]
		if p == r.active {
			// A rotation since NewReader leaves files the list lacks.
			if rotated, err := listRotated(r.active); err == nil {
				var newer []string
				for _, rf := range rotated {
					if rf.n > r.lastRot {
						newer = append(newer, rf.path())
						r.lastRot = rf.n
					}
				}
				if len(newer) > 0 {
					r.files = append(r.files[:r.next], append(newer, r.files[r.next:]...)...)
					p = r.files[r.next]
				}
			}
		}
		r.next++
		rc, err := openRead(p)
		if errors.Is(err, fs.ErrNotExist) && p != r.active {
			// Compressed since it was listed.
			p += ".gz"
			rc, err = openRead(p)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("audit: open %s: %w", p, err)
		}
		r.cur, r.br, r.file, r.lineNo = rc, bufio.NewReaderSize(rc, 64<<10), p, 0
		return nil
	}
	return io.EOF
}

// Close releases the file the reader has open.
func (r *Reader) Close() error {
	if r.cur == nil {
		return nil
	}
	err := r.cur.Close()
	r.cur, r.br = nil, nil
	r.next = len(r.files)
	return err
}
