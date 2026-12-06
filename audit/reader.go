package audit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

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
//
// A Reader made to follow a journal (Follow, Journal.Follow) does not end
// at the end of the active file: it waits for the journal to write more and
// continues. Woken for records the file it has open does not hold, it
// goes on with the files rotated after the last closing rotation record it
// read, looked up by name, then the active file: the writer finishes a file
// before renaming it. A file whose opening rotation record names a
// predecessor the reader did not finish (the writer rotated again between
// the reader choosing a file and opening it) sends the reader back for the
// files it missed. So the reader neither skips nor repeats a record. A file truncated,
// replaced or appended to from outside is started over, skipping the
// records already read, by Seq.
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

	// Follow mode.
	wait        func(ctx context.Context, afterSeq int64) error
	partial     []byte // an unfinished line at the end of the active file
	lastSeq     int64  // Seq of the last record read
	lastEndRot  int64  // RotationSeq of the last closing rotation record read
	skipThrough int64  // after starting files over, the last Seq already read
	woke        bool   // waited for records, and none read since
	restarted   bool   // started over on a non-record line, and no record since

	// Gaps between files (see line).
	fileRecords int   // records read from the open file
	predChecked int64 // the RotationSeq whose predecessor was last gone back for
	goBack      int64 // set by line: go back to rotated file goBack

	// beforeOpen, when set, is called before the reader opens a file.
	beforeOpen func(path string)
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
			if first, _, ok := firstRecord(r.files[i]); ok && first <= fromSeq {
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

// Follow makes the reader follow a journal: at the end of the active file,
// NextContext calls wait(ctx, seq), which must return once records after
// Seq seq are written, then continues. Journal.Wait is such a function.
func (r *Reader) Follow(wait func(ctx context.Context, afterSeq int64) error) {
	r.wait = wait
}

// firstRecord returns the Seq and StreamId of the first record in the file
// at path, or of path.gz if path has since been compressed.
func firstRecord(path string) (seq int64, stream string, ok bool) {
	rc, err := openRead(path)
	if errors.Is(err, fs.ErrNotExist) {
		rc, err = openRead(path + ".gz")
	}
	if err != nil {
		return 0, "", false
	}
	defer func() { _ = rc.Close() }()
	errStop := errors.New("stop")
	_ = forEachLine(rc, func(line []byte, complete bool) error {
		if !complete {
			return errStop
		}
		if ad, isRec := parseRecord(line); isRec {
			seq, _ = adInt(ad, AttrSeq)
			stream = adString(ad, AttrStreamID)
			ok = true
			return errStop
		}
		return nil
	})
	return seq, stream, ok
}

// Next returns the next line, or io.EOF when there are no more. A reader
// following a journal waits for more instead, as NextContext does without
// a deadline.
func (r *Reader) Next() (Line, error) {
	return r.NextContext(context.Background())
}

// NextContext returns the next line. A reader that follows a journal waits
// for one until ctx ends; one that does not returns io.EOF at the end.
func (r *Reader) NextContext(ctx context.Context) (Line, error) {
	for {
		l, ok, err := r.TryNext()
		if ok || err != nil {
			return l, err
		}
		if err := r.WaitMore(ctx); err != nil {
			return Line{}, err
		}
	}
}

// TryNext returns the next line without waiting. ok is false when there is
// none yet: a following reader has caught up with the journal (WaitMore
// waits for more), and any other reader returns io.EOF.
func (r *Reader) TryNext() (l Line, ok bool, err error) {
	for {
		if r.br == nil {
			err := r.openNext()
			if errors.Is(err, io.EOF) && r.wait != nil {
				// The active file is between rotation and creation.
				r.requeue(r.resumeFrom())
				return Line{}, false, nil
			}
			if err != nil {
				return Line{}, false, err
			}
		}
		raw, rerr := r.br.ReadBytes('\n')
		if len(r.partial) > 0 {
			raw = append(r.partial, raw...)
			r.partial = nil
		}
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			l, ok := r.line(raw)
			if r.goBack > 0 {
				// A file before this one was skipped (see line).
				from := r.goBack
				r.goBack = 0
				r.closeCur()
				r.requeue(from)
				continue
			}
			if l.Ad == nil && r.wait != nil && r.file == r.active && r.lastSeq > 0 && !r.restarted {
				// Not a record where one was expected: the file was
				// truncated or replaced under the reader, which may now
				// be mid-line. Start over, once until the next record.
				r.restarted = true
				r.closeCur()
				r.requeue(r.resumeFrom())
				continue
			}
			if ok {
				return l, true, nil
			}
			continue
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return Line{}, false, fmt.Errorf("audit: read %s: %w", r.file, rerr)
		}
		// The end of this file.
		if r.wait == nil || r.file != r.active {
			// A partial last line is left for later, or was never
			// finished.
			r.closeCur()
			continue
		}
		r.partial = raw
		if r.woke {
			// Woken for records this file does not hold: the writer
			// rotated it (and finished it first), or it was truncated or
			// replaced. Go on with what follows.
			r.closeCur()
			r.requeue(r.resumeFrom())
			continue
		}
		return Line{}, false, nil
	}
}

// WaitMore waits until the journal a following reader follows has written
// past the last record read. A reader that does not follow returns io.EOF.
func (r *Reader) WaitMore(ctx context.Context) error {
	if r.wait == nil {
		return io.EOF
	}
	if err := r.wait(ctx, r.lastSeq); err != nil {
		return err
	}
	r.woke = true
	return nil
}

// line accounts for a complete line and reports whether to return it.
//
// It also catches a file the reader skipped. Every file after the first
// rotation opens with an audit.rotated record naming RotationSeq R: its
// predecessor is <name>.R, which closes with the record for R. Reaching
// that opening record without having read the closing one means a file was
// missed: the active path was opened just after the writer renamed the file
// it named, or a directory listing missed a file being compressed. line
// then sets goBack to the first missed file, and TryNext reads from there,
// skipping by Seq what it has already read.
func (r *Reader) line(raw []byte) (Line, bool) {
	r.lineNo++
	l := Line{Raw: raw, File: r.file, LineNo: r.lineNo}
	ad, isRec := parseRecord(raw)
	if isRec {
		l.Ad = ad
		l.Seq, _ = adInt(ad, AttrSeq)
		r.fileRecords++
		if r.fileRecords == 1 {
			if from := r.missedBefore(ad); from > 0 {
				r.goBack = from
				return l, false
			}
		}
		if rot, ok := isRotation(ad, PositionEnd); ok {
			r.lastEndRot = max(r.lastEndRot, rot)
		}
		if l.Seq <= r.skipThrough {
			return l, false
		}
		r.skipThrough = 0
		r.lastSeq = l.Seq
		r.woke = false
		r.restarted = false
	} else if r.skipThrough > 0 {
		return l, false
	}
	if !r.reached {
		if l.Ad == nil || l.Seq < r.from {
			return l, false
		}
		r.reached = true
	}
	return l, true
}

// missedBefore returns the first rotated file to go back to when ad, the
// first record of the open file, shows that files before it were missed;
// zero when none were. The first file a reader reads is where NewReader put
// it, so a rotated file is checked only once a record has been read.
func (r *Reader) missedBefore(ad *classad.ClassAd) int64 {
	rot, ok := isRotation(ad, PositionStart)
	if !ok || rot <= r.lastEndRot || rot == r.predChecked {
		return 0
	}
	if r.lastSeq == 0 && r.file != r.active {
		return 0
	}
	r.predChecked = rot
	from := r.resumeFrom()
	if from > rot {
		from = rot
	}
	if _, ok := r.rotatedPath(from); !ok {
		from = rot
	}
	if _, ok := r.rotatedPath(from); !ok {
		// Expired, or never there: nothing to go back to.
		return 0
	}
	return from
}

// resumeFrom is the first rotated file that can hold records the reader
// has not read: the one after the last file it read to its closing
// record, or else the first rotated after NewReader listed them.
func (r *Reader) resumeFrom() int64 {
	if r.lastEndRot > 0 {
		return r.lastEndRot + 1
	}
	return r.lastRot + 1
}

// rotatedPath returns rotated file n, uncompressed or compressed. It looks
// the names up rather than listing the directory: the writer renames a
// file's gzip into place before removing the file, so one of the two is
// always there, where a listing taken meanwhile can miss both.
func (r *Reader) rotatedPath(n int64) (string, bool) {
	p := fmt.Sprintf("%s.%d", r.active, n)
	for _, c := range []string{p, p + ".gz"} {
		if _, err := os.Lstat(c); err == nil {
			return c, true
		}
	}
	return "", false
}

// requeue sets the files to read next: rotated files from number from on,
// by name, then the active file. Records already read are skipped by Seq.
func (r *Reader) requeue(from int64) {
	r.files = r.files[:0]
	r.next = 0
	r.woke = false
	r.partial = nil
	r.skipThrough = r.lastSeq
	for n := from; n > 0; n++ {
		p, ok := r.rotatedPath(n)
		if !ok {
			break
		}
		r.files = append(r.files, p)
		r.lastRot = max(r.lastRot, n)
	}
	r.files = append(r.files, r.active)
}

func (r *Reader) closeCur() {
	if r.cur != nil {
		_ = r.cur.Close()
	}
	r.cur, r.br = nil, nil
}

func (r *Reader) openNext() error {
	for r.next < len(r.files) {
		p := r.files[r.next]
		r.next++
		if r.beforeOpen != nil {
			r.beforeOpen(p)
		}
		rc, err := openRead(p)
		if errors.Is(err, fs.ErrNotExist) && p != r.active && !strings.HasSuffix(p, ".gz") {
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
		r.cur, r.br, r.file, r.lineNo, r.fileRecords = rc, bufio.NewReaderSize(rc, 64<<10), p, 0, 0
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
