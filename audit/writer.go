package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// seqSpan is an inclusive range of Seq.
type seqSpan struct{ first, last int64 }

// bufLine locates one buffered record line.
type bufLine struct {
	end  int    // offset in buf just past the line
	hash string // hex SHA-256 of the line
}

// writer owns the journal's files. Only the journal's writer goroutine uses
// it, apart from background compression, which touches only rotated files.
type writer struct {
	opts *Options
	path string
	dir  string
	base string

	rename    func(oldpath, newpath string) error
	writeFile func(f *os.File, b []byte) (int, error)

	f           *os.File
	offset      int64     // bytes in the file, including buf
	fileHash    hash.Hash // SHA-256 of every byte in the file, including buf
	firstSeq    int64     // Seq of the file's first record; 0 before one
	buf         []byte
	bufLines    []bufLine
	writeFailed bool

	// What is known to be in the file, as opposed to buffered: its size,
	// and the hash of its last record line.
	durOffset int64
	durSeq    int64
	durHash   string

	streamID  string
	seq       int64  // the last Seq assigned
	prevHash  string // hex SHA-256 of the last line buffered
	rotSeq    int64  // the highest RotationSeq used
	oldestSeq int64  // see refreshOldest

	// lost are the Seq ranges assigned to records a failed write never
	// put in the file, for the journal to account for. discLost is the
	// range the next write_error discontinuity names.
	lost     []seqSpan
	discLost seqSpan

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
		rename:      os.Rename,
		writeFile:   (*os.File).Write,
		compressing: map[int64]chan struct{}{},
	}
	if opts.rename != nil {
		w.rename = opts.rename
	}
	if opts.writeFile != nil {
		w.writeFile = opts.writeFile
	}
	if err := w.recover(); err != nil {
		if w.f != nil {
			_ = w.f.Close()
		}
		return nil, err
	}
	return w, nil
}

func isRotation(ad *classad.ClassAd, position string) (int64, bool) {
	if ad == nil || adString(ad, AttrType) != TypeRotated || adString(ad, AttrPosition) != position {
		return 0, false
	}
	return adInt(ad, AttrRotationSeq)
}

// recover opens the active file and continues the stream it holds, or the
// newest rotated file's stream when the active file holds no record, or
// starts a new stream. A rotation that a crash interrupted is completed.
// Anything else but a clean continuation is recorded as
// audit.discontinuity.
func (w *writer) recover() error {
	rotated, err := listRotated(w.path)
	if err != nil {
		return fmt.Errorf("audit: list %s: %w", w.dir, err)
	}
	w.removeStaleTemps()
	for _, rf := range rotated {
		w.rotSeq = max(w.rotSeq, rf.n)
	}
	_, statErr := os.Lstat(w.path)
	existed := statErr == nil

	res, err := w.adopt()
	if err != nil {
		return err
	}
	w.rotSeq = max(w.rotSeq, res.maxRot)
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
		if r, ok := isRotation(res.lastAd, PositionEnd); ok && skipped == 0 {
			// The file was closed for rotation r but not renamed.
			if err := w.finishRotation(r); err != nil {
				w.opts.Logger.Error("audit journal: cannot complete rotation", "path", w.path, "error", err)
			}
			return w.startup(rotated)
		}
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
			r, closed := isRotation(ad, PositionEnd)
			if closed && r == rotated[i].n && i == len(rotated)-1 && (found == FoundMissing || found == FoundEmpty) {
				// Renamed, but the new file was not started.
				w.appendStart(r)
			} else {
				w.appendRecord(disc(found))
			}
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
	w.durHash = w.prevHash
	ad := disc(found)
	setString(ad, AttrPrevStreamID, prevStream)
	w.appendRecord(ad)
	return w.startup(rotated)
}

// removeStaleTemps removes compressed files a crash left half written.
func (w *writer) removeStaleTemps() {
	ents, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".tmp")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if _, sfx, ok := parseRotatedName(w.base, name); !ok || sfx == "" {
			continue
		}
		p := filepath.Join(w.dir, e.Name())
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			w.opts.Logger.Warn("audit journal: cannot remove partial compressed file", "path", p, "error", err)
		}
	}
}

// startup finishes recovery: it resumes compression a crash interrupted,
// expires what is over the limit, and syncs.
func (w *writer) startup(rotated []rotatedFile) error {
	for _, rf := range rotated {
		switch {
		case rf.plain != "" && rf.compressed() != "":
			// A compressed file is renamed into place only once synced.
			if err := os.Remove(rf.plain); err != nil && !errors.Is(err, fs.ErrNotExist) {
				w.opts.Logger.Warn("audit journal: cannot remove compressed file", "path", rf.plain, "error", err)
			}
		case rf.plain != "" && w.opts.Compression != CompressNone:
			w.startCompress(rf.n, rf.plain)
		}
	}
	w.expire()
	err := w.sync()
	w.refreshOldest()
	return err
}

func (w *writer) continueFrom(line []byte, ad *classad.ClassAd) {
	w.streamID = adString(ad, AttrStreamID)
	w.seq, _ = adInt(ad, AttrSeq)
	sum := sha256.Sum256(line)
	w.prevHash = hex.EncodeToString(sum[:])
	w.durHash = w.prevHash
	w.durSeq = w.seq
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
	w.durOffset = res.size
	w.fileHash = res.hash
	w.firstSeq = 0
	if res.firstAd != nil {
		w.firstSeq, _ = adInt(res.firstAd, AttrSeq)
	}
	w.buf = w.buf[:0]
	w.bufLines = w.bufLines[:0]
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
	w.bufLines = append(w.bufLines, bufLine{end: len(w.buf), hash: w.prevHash})
	if w.firstSeq == 0 {
		w.firstSeq = w.seq
	}
}

func (w *writer) appendRaw(b []byte) {
	w.buf = append(w.buf, b...)
	w.fileHash.Write(b)
	w.offset += int64(len(b))
}

// flushBuf writes the buffer. If the write fails, the records it did not
// write entirely are lost: their Seq range is noted, the chain is taken
// back to the last record in the file, and the next batch starts over on
// a fresh line with a discontinuity.
func (w *writer) flushBuf() error {
	if len(w.buf) == 0 {
		return nil
	}
	n, err := w.writeFile(w.f, w.buf)
	if err == nil && n < len(w.buf) {
		err = io.ErrShortWrite
	}
	n = max(n, 0)
	w.durOffset += int64(n)
	lostFrom := int64(0)
	firstBuffered := w.seq - int64(len(w.bufLines)) + 1
	for i, bl := range w.bufLines {
		if bl.end <= n {
			w.durHash = bl.hash
			w.durSeq = firstBuffered + int64(i)
		} else if lostFrom == 0 {
			lostFrom = firstBuffered + int64(i)
		}
	}
	w.buf = w.buf[:0]
	w.bufLines = w.bufLines[:0]
	if err == nil {
		return nil
	}
	w.writeFailed = true
	w.prevHash = w.durHash
	if lostFrom != 0 {
		r := seqSpan{lostFrom, w.seq}
		w.lost = append(w.lost, r)
		if w.discLost.first == 0 {
			w.discLost = r
		} else {
			w.discLost.last = r.last
		}
	}
	return err
}

// takeLost returns and clears the Seq ranges lost since the last call.
func (w *writer) takeLost() []seqSpan {
	l := w.lost
	w.lost = nil
	return l
}

func (w *writer) sync() error {
	if err := w.flushBuf(); err != nil {
		return err
	}
	return w.f.Sync()
}

// headState is what the writer has made durable.
type headState struct {
	streamID string
	seq      int64 // the last Seq in the file
	rotSeq   int64
	oldest   int64 // the first Seq of the stream still retained
}

func (w *writer) head() headState {
	return headState{streamID: w.streamID, seq: w.durSeq, rotSeq: w.rotSeq, oldest: w.oldestSeq}
}

// refreshOldest finds the first Seq of the stream still on disk: the first
// record of the oldest rotated file of this stream, or of the active file.
func (w *writer) refreshOldest() {
	if rotated, err := listRotated(w.path); err == nil {
		for _, rf := range rotated {
			if seq, sid, ok := firstRecord(rf.path()); ok && sid == w.streamID {
				w.oldestSeq = seq
				return
			}
		}
	}
	w.oldestSeq = w.firstSeq
}

// checkOutside checks that the path still names the file the writer holds,
// that the file is the size the writer left it, and that no write failed.
// If not, the writer opens the path afresh and records audit.discontinuity.
func (w *writer) checkOutside() error {
	found := ""
	var fi, pi os.FileInfo
	var ferr, perr error
	if w.f != nil {
		fi, ferr = w.f.Stat()
	}
	pi, perr = os.Lstat(w.path)
	switch {
	case w.writeFailed:
		found = FoundWriteError
	case perr != nil:
		found = FoundMissing
	case w.f == nil || ferr != nil || !os.SameFile(fi, pi):
		found = FoundReplaced
	case pi.Size() < w.durOffset:
		found = FoundTruncated
	case pi.Size() > w.durOffset:
		found = FoundGrown
	}
	if found == "" {
		return nil
	}
	expected := w.durOffset
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	res, err := w.adopt()
	if err != nil {
		w.writeFailed = true
		return err
	}
	ad := journalAd(TypeDiscontinuity, w.opts.Now())
	ad.InsertAttrString(AttrFound, found)
	ad.InsertAttrString(AttrFile, w.base)
	ad.InsertAttr(AttrExpectedSize, expected)
	ad.InsertAttr(AttrFoundSize, res.size)
	ad.InsertAttr(AttrRotationSeq, w.rotSeq)
	if w.discLost.first != 0 {
		ad.InsertAttr(AttrLostFirstSeq, w.discLost.first)
		ad.InsertAttr(AttrLostLastSeq, w.discLost.last)
		w.discLost = seqSpan{}
	}
	w.appendRecord(ad)
	w.refreshOldest()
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
// audit.rotated record naming its predecessor. A RotationSeq whose closing
// record reached the file is never used again, even if the rename fails.
func (w *writer) rotate() error {
	r := w.rotSeq + 1
	end := journalAd(TypeRotated, w.opts.Now())
	end.InsertAttrString(AttrPosition, PositionEnd)
	end.InsertAttr(AttrRotationSeq, r)
	end.InsertAttr(AttrFirstSeq, w.firstSeq)
	end.InsertAttr(AttrLastSeq, w.seq+1)
	end.InsertAttrString(AttrFileHash, hex.EncodeToString(w.fileHash.Sum(nil)))
	w.appendRecord(end)
	endSeq := w.seq
	if err := w.sync(); err != nil {
		if w.durSeq >= endSeq {
			// The closing record is in the file; r is used.
			w.rotSeq = r
		}
		return err
	}
	return w.finishRotation(r)
}

// finishRotation renames the active file, whose last record closes
// rotation r, to <path>.<r>, and opens the next active file.
func (w *writer) finishRotation(r int64) error {
	w.rotSeq = max(w.rotSeq, r)
	if w.f != nil {
		if err := w.f.Close(); err != nil {
			w.opts.Logger.Warn("audit journal: close before rotation", "path", w.path, "error", err)
		}
		w.f = nil
	}
	renameErr := w.rename(w.path, fmt.Sprintf("%s.%d", w.path, r))
	if _, err := w.adopt(); err != nil {
		w.writeFailed = true
		return errors.Join(renameErr, err)
	}
	if renameErr != nil {
		// The file stays active, with its closing record mid-file, which a
		// verifier reports.
		return fmt.Errorf("audit: rotate %s: %w", w.path, renameErr)
	}
	w.appendStart(r)
	if err := syncDir(w.dir); err != nil {
		w.opts.Logger.Warn("audit journal: sync directory", "dir", w.dir, "error", err)
	}
	if w.opts.Compression != CompressNone {
		w.startCompress(r, fmt.Sprintf("%s.%d", w.path, r))
	}
	w.expire()
	w.refreshOldest()
	return nil
}

// appendStart opens a file with the record that names its predecessor.
func (w *writer) appendStart(r int64) {
	start := journalAd(TypeRotated, w.opts.Now())
	start.InsertAttrString(AttrPosition, PositionStart)
	start.InsertAttr(AttrRotationSeq, r)
	start.InsertAttrString(AttrPredecessor, fmt.Sprintf("%s.%d", w.base, r))
	w.appendRecord(start)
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
		read, ok := findRotated(w.path, n)
		if !ok {
			read = plain
		}
		first, last, rangeErr := seqRange(read)
		var rmErr error
		for _, p := range []string{plain, plain + zstdSuffix, plain + gzipSuffix} {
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
		if err := compressFile(src, w.opts.Compression); err != nil {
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

// compressFile writes src compressed as c says, to src.zst or src.gz, and
// removes src once the compressed file is synced and in place.
func compressFile(src string, c Compression) (err error) {
	dst := src + c.suffix()
	if dst == src {
		return fmt.Errorf("audit: no compressor for %v", c)
	}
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
	zw, err := newCompressor(c, out)
	if err != nil {
		return err
	}
	if _, err = io.Copy(zw, in); err != nil {
		_ = zw.Close()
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
