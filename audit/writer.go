package audit

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/google/uuid"
)

// Values of Found on an audit.discontinuity record.
const (
	FoundNoFiles          = "no_files"          // no journal files existed: a new stream
	FoundMissing          = "missing"           // the active file was gone
	FoundEmpty            = "empty"             // the active file held nothing
	FoundNoRecords        = "no_records"        // the active file held no readable record
	FoundPartialLine      = "partial_line"      // the active file ended in a partial line
	FoundUnparseableLines = "unparseable_lines" // lines after the last record were not records
	FoundReplaced         = "replaced"          // the path names a different file
	FoundTruncated        = "truncated"         // the file is shorter than the writer left it
	FoundGrown            = "grown"             // the file is longer than the writer left it
	FoundWriteError       = "write_error"       // a write failed part way
)

// writer owns the journal's files. Only the journal's writer goroutine uses
// it, apart from background compression, which touches only rotated files.
type writer struct {
	opts *Options
	path string
	dir  string
	base string

	f           *os.File
	offset      int64     // bytes in the file, including buf
	fileHash    hash.Hash // SHA-256 of every byte in the file, including buf
	firstSeq    int64     // Seq of the file's first record; 0 before one
	buf         []byte
	writeFailed bool

	streamID string
	seq      int64  // the last Seq written
	prevHash string // hex SHA-256 of the last line written
	rotSeq   int64

	cmu         sync.Mutex
	compressing map[int64]chan struct{}
	compressWG  sync.WaitGroup
}

func openWriter(opts *Options) (*writer, error) {
	w := &writer{
		opts:        opts,
		path:        opts.Path,
		dir:         filepath.Dir(opts.Path),
		base:        filepath.Base(opts.Path),
		compressing: map[int64]chan struct{}{},
	}
	if err := w.recover(); err != nil {
		if w.f != nil {
			_ = w.f.Close()
		}
		return nil, err
	}
	return w, nil
}

// recover opens the active file and continues the stream it holds, or the
// newest rotated file's stream when the active file holds no record, or
// starts a new stream. Anything but a clean continuation is recorded as
// audit.discontinuity.
func (w *writer) recover() error {
	rotated, err := listRotated(w.path)
	if err != nil {
		return fmt.Errorf("audit: list %s: %w", w.dir, err)
	}
	for _, rf := range rotated {
		w.rotSeq = max(w.rotSeq, rf.n)
	}
	_, statErr := os.Lstat(w.path)
	existed := statErr == nil

	res, err := w.adopt()
	if err != nil {
		return err
	}
	if res.firstAd != nil && adString(res.firstAd, AttrType) == TypeRotated &&
		adString(res.firstAd, AttrPosition) == PositionStart {
		if n, ok := adInt(res.firstAd, AttrRotationSeq); ok {
			w.rotSeq = max(w.rotSeq, n)
		}
	}
	skipped := res.tail
	if res.partial > 0 {
		skipped++ // the newline adopt wrote to end the partial line
	}

	disc := func(found string) *classad.ClassAd {
		ad := journalAd(TypeDiscontinuity, w.opts.Now())
		ad.InsertAttrString(AttrFound, found)
		ad.InsertAttrString(AttrFile, w.base)
		if skipped > 0 {
			ad.InsertAttr(AttrSkippedBytes, skipped)
		}
		ad.InsertAttr(AttrRotationSeq, w.rotSeq)
		return ad
	}

	if res.lastAd != nil {
		w.continueFrom(res.lastLine, res.lastAd)
		switch {
		case res.partial > 0:
			w.appendRecord(disc(FoundPartialLine))
		case skipped > 0:
			w.appendRecord(disc(FoundUnparseableLines))
		}
		return w.startup(rotated)
	}

	found := FoundNoRecords
	switch {
	case !existed && len(rotated) == 0:
		found = FoundNoFiles
	case !existed:
		found = FoundMissing
	case res.size == 0:
		found = FoundEmpty
	}
	prevStream := res.streamID
	for i := len(rotated) - 1; i >= 0; i-- {
		line, ad, sid, err := lastRecord(rotated[i].path())
		if err == nil {
			w.continueFrom(line, ad)
			w.appendRecord(disc(found))
			return w.startup(rotated)
		}
		if prevStream == "" {
			prevStream = sid
		}
		w.opts.Logger.Warn("audit journal: cannot read rotated file", "path", rotated[i].path(), "error", err)
	}

	w.streamID = uuid.NewString()
	w.seq = 0
	sum := sha256.Sum256([]byte(w.streamID))
	w.prevHash = hex.EncodeToString(sum[:])
	ad := disc(found)
	setString(ad, AttrPrevStreamID, prevStream)
	w.appendRecord(ad)
	return w.startup(rotated)
}

// startup finishes recovery: it resumes compression a crash interrupted,
// expires what is over the limit, and syncs.
func (w *writer) startup(rotated []rotatedFile) error {
	for _, rf := range rotated {
		switch {
		case rf.plain != "" && rf.gz != "":
			// The gzip is renamed into place only once synced.
			if err := os.Remove(rf.plain); err != nil && !errors.Is(err, fs.ErrNotExist) {
				w.opts.Logger.Warn("audit journal: cannot remove compressed file", "path", rf.plain, "error", err)
			}
		case rf.plain != "" && w.opts.Compress:
			w.startCompress(rf.n, rf.plain)
		}
	}
	w.expire()
	return w.sync()
}

func (w *writer) continueFrom(line []byte, ad *classad.ClassAd) {
	w.streamID = adString(ad, AttrStreamID)
	w.seq, _ = adInt(ad, AttrSeq)
	sum := sha256.Sum256(line)
	w.prevHash = hex.EncodeToString(sum[:])
}

// adopt opens the active file for appending, creating it if absent, and
// takes its contents as the file's starting state. A partial last line is
// ended with a newline so the next record starts on a fresh line.
func (w *writer) adopt() (scanResult, error) {
	f, err := os.OpenFile(w.path, os.O_RDWR|os.O_CREATE|os.O_APPEND|noFollow, 0o600) //nolint:gosec // G304: operator-configured journal path
	if err != nil {
		return scanResult{}, fmt.Errorf("audit: open %s: %w", w.path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return scanResult{}, fmt.Errorf("audit: chmod %s: %w", w.path, err)
	}
	res, err := scanRecords(f)
	if err != nil {
		_ = f.Close()
		return scanResult{}, fmt.Errorf("audit: read %s: %w", w.path, err)
	}
	w.f = f
	w.offset = res.size
	w.fileHash = res.hash
	w.firstSeq = 0
	if res.firstAd != nil {
		w.firstSeq, _ = adInt(res.firstAd, AttrSeq)
	}
	w.buf = w.buf[:0]
	w.writeFailed = false
	if res.partial > 0 {
		w.appendRaw([]byte{'\n'})
	}
	return res, nil
}

// appendRecord stamps ad with the envelope and buffers its line.
func (w *writer) appendRecord(ad *classad.ClassAd) {
	w.seq++
	ad.InsertAttrString(AttrStreamID, w.streamID)
	ad.InsertAttr(AttrSeq, w.seq)
	ad.InsertAttrString(AttrPrevHash, w.prevHash)
	setString(ad, AttrHost, w.opts.Host)
	setString(ad, AttrSubsys, w.opts.Subsys)
	setString(ad, AttrDaemonName, w.opts.DaemonName)
	line := formatLine(ad)
	w.appendRaw(line)
	sum := sha256.Sum256(line)
	w.prevHash = hex.EncodeToString(sum[:])
	if w.firstSeq == 0 {
		w.firstSeq = w.seq
	}
}

func (w *writer) appendRaw(b []byte) {
	w.buf = append(w.buf, b...)
	w.fileHash.Write(b)
	w.offset += int64(len(b))
}

func (w *writer) flushBuf() error {
	if len(w.buf) == 0 {
		return nil
	}
	_, err := w.f.Write(w.buf)
	w.buf = w.buf[:0]
	if err != nil {
		// The file no longer matches offset; the next batch finds that and
		// starts over on a fresh line.
		w.writeFailed = true
		return err
	}
	return nil
}

func (w *writer) sync() error {
	if err := w.flushBuf(); err != nil {
		return err
	}
	return w.f.Sync()
}

func (w *writer) head() (string, int64, int64) {
	return w.streamID, w.seq, w.rotSeq
}

// checkOutside checks that the path still names the file the writer holds
// and that the file is the size the writer left it. If not, the writer
// opens the path afresh and records audit.discontinuity.
func (w *writer) checkOutside() error {
	fi, ferr := w.f.Stat()
	pi, perr := os.Lstat(w.path)
	found := ""
	switch {
	case w.writeFailed:
		found = FoundWriteError
	case perr != nil:
		found = FoundMissing
	case ferr != nil || !os.SameFile(fi, pi):
		found = FoundReplaced
	case pi.Size() < w.offset:
		found = FoundTruncated
	case pi.Size() > w.offset:
		found = FoundGrown
	}
	if found == "" {
		return nil
	}
	expected := w.offset
	_ = w.f.Close()
	w.f = nil
	res, err := w.adopt()
	if err != nil {
		return err
	}
	ad := journalAd(TypeDiscontinuity, w.opts.Now())
	ad.InsertAttrString(AttrFound, found)
	ad.InsertAttrString(AttrFile, w.base)
	ad.InsertAttr(AttrExpectedSize, expected)
	ad.InsertAttr(AttrFoundSize, res.size)
	ad.InsertAttr(AttrRotationSeq, w.rotSeq)
	w.appendRecord(ad)
	return nil
}

func (w *writer) rotateIfFull() error {
	if w.offset < w.opts.MaxSize {
		return nil
	}
	return w.rotate()
}

// rotate closes the active file with an audit.rotated record, renames it to
// <path>.<RotationSeq>, and opens a new active file that starts with an
// audit.rotated record naming its predecessor.
func (w *writer) rotate() error {
	r := w.rotSeq + 1
	end := journalAd(TypeRotated, w.opts.Now())
	end.InsertAttrString(AttrPosition, PositionEnd)
	end.InsertAttr(AttrRotationSeq, r)
	end.InsertAttr(AttrFirstSeq, w.firstSeq)
	end.InsertAttr(AttrLastSeq, w.seq+1)
	end.InsertAttrString(AttrFileHash, hex.EncodeToString(w.fileHash.Sum(nil)))
	w.appendRecord(end)
	if err := w.sync(); err != nil {
		return err
	}
	if err := w.f.Close(); err != nil {
		w.opts.Logger.Warn("audit journal: close before rotation", "path", w.path, "error", err)
	}
	w.f = nil
	dst := fmt.Sprintf("%s.%d", w.path, r)
	renameErr := os.Rename(w.path, dst)
	if renameErr == nil {
		w.rotSeq = r
	}
	if _, err := w.adopt(); err != nil {
		return errors.Join(renameErr, err)
	}
	if renameErr != nil {
		// The file stays active. Its rotation record is now mid-file,
		// which a verifier reports.
		return fmt.Errorf("audit: rotate %s: %w", w.path, renameErr)
	}
	start := journalAd(TypeRotated, w.opts.Now())
	start.InsertAttrString(AttrPosition, PositionStart)
	start.InsertAttr(AttrRotationSeq, r)
	start.InsertAttrString(AttrPredecessor, filepath.Base(dst))
	w.appendRecord(start)
	if err := syncDir(w.dir); err != nil {
		w.opts.Logger.Warn("audit journal: sync directory", "dir", w.dir, "error", err)
	}
	if w.opts.Compress {
		w.startCompress(r, dst)
	}
	w.expire()
	return nil
}

// expire deletes the oldest rotated files beyond MaxNum, recording each
// with audit.expired.
func (w *writer) expire() {
	rotated, err := listRotated(w.path)
	if err != nil {
		w.opts.Logger.Warn("audit journal: list rotated files", "path", w.path, "error", err)
		return
	}
	for len(rotated) > w.opts.MaxNum {
		n := rotated[0].n
		rotated = rotated[1:]
		w.waitCompress(n)
		plain := fmt.Sprintf("%s.%d", w.path, n)
		gz := plain + ".gz"
		read := plain
		if _, err := os.Lstat(plain); err != nil {
			read = gz
		}
		first, last, rangeErr := seqRange(read)
		var rmErr error
		for _, p := range []string{plain, gz} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				rmErr = errors.Join(rmErr, err)
			}
		}
		if rmErr != nil {
			w.opts.Logger.Warn("audit journal: cannot expire rotated file", "path", plain, "error", rmErr)
			continue
		}
		ad := journalAd(TypeExpired, w.opts.Now())
		ad.InsertAttrString(AttrFile, filepath.Base(read))
		ad.InsertAttr(AttrRotationSeq, n)
		if rangeErr == nil {
			ad.InsertAttr(AttrFirstSeq, first)
			ad.InsertAttr(AttrLastSeq, last)
		}
		w.appendRecord(ad)
	}
}

func (w *writer) startCompress(n int64, src string) {
	done := make(chan struct{})
	w.cmu.Lock()
	if _, busy := w.compressing[n]; busy {
		w.cmu.Unlock()
		return
	}
	w.compressing[n] = done
	w.cmu.Unlock()
	w.compressWG.Add(1)
	go func() {
		defer w.compressWG.Done()
		defer func() {
			w.cmu.Lock()
			delete(w.compressing, n)
			w.cmu.Unlock()
			close(done)
		}()
		if err := compressFile(src); err != nil {
			w.opts.Logger.Warn("audit journal: compress rotated file", "path", src, "error", err)
		}
	}()
}

func (w *writer) waitCompress(n int64) {
	w.cmu.Lock()
	ch := w.compressing[n]
	w.cmu.Unlock()
	if ch != nil {
		<-ch
	}
}

// compressFile writes src.gz and removes src once the gzip is synced and in
// place.
func compressFile(src string) (err error) {
	dst := src + ".gz"
	tmp := dst + ".tmp"
	in, err := openRead(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|noFollow, 0o600) //nolint:gosec // G304: beside the journal
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = out.Chmod(0o600); err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err = io.Copy(zw, in); err != nil {
		return err
	}
	if err = zw.Close(); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, dst); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	return os.Remove(src)
}

func (w *writer) close() error {
	err := w.sync()
	if cerr := w.f.Close(); cerr != nil {
		err = errors.Join(err, cerr)
	}
	w.compressWG.Wait()
	return err
}
