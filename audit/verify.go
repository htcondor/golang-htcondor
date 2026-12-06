package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// Problem is one finding of Verify, located by file, line and Seq.
type Problem struct {
	File   string
	Line   int   // from 1; 0 for the file as a whole
	Seq    int64 // 0 when the line is not a record
	Kind   string
	Detail string
}

func (p Problem) String() string {
	loc := p.File
	if p.Line > 0 {
		loc += ":" + strconv.Itoa(p.Line)
	}
	if p.Seq > 0 {
		loc += fmt.Sprintf(" (Seq %d)", p.Seq)
	}
	return fmt.Sprintf("%s: %s: %s", loc, p.Kind, p.Detail)
}

// Kinds of Problem.
const (
	// Breaks: the files are not what the writer wrote.
	BreakUnreadable       = "unreadable"        // a file could not be read
	BreakUnparseable      = "unparseable"       // lines that are not records, not explained by a discontinuity
	BreakPartialLine      = "partial_line"      // a rotated file ends in a partial line
	BreakHash             = "hash"              // PrevHash does not match the previous line
	BreakSeq              = "seq"               // Seq does not follow the previous record's
	BreakStream           = "stream"            // StreamId changes without starting a new stream
	BreakRotationSeq      = "rotation_seq"      // RotationSeq skips or repeats
	BreakFileHash         = "file_hash"         // a file's contents do not match its rotation record
	BreakFirstSeq         = "first_seq"         // a rotation record's FirstSeq is not the file's first record
	BreakRotationPosition = "rotation_position" // a rotation record is not where it belongs in its file
	BreakMissingRotation  = "missing_rotation"  // a file before the last ends without a rotation record
	BreakMissingFile      = "missing_file"      // the oldest file's predecessor is neither given nor expired

	// Notices: the journal recorded a gap or a change itself.
	NoticeDiscontinuity = "discontinuity" // an audit.discontinuity record
	NoticeExpired       = "expired"       // an audit.expired record
	NoticeMidStream     = "mid_stream"    // the first record checked is not its stream's first
	NoticeNewStream     = "new_stream"    // a new stream starts
	NoticePartialLine   = "partial_line"  // the active file ends in a partial line
	NoticeLost          = "lost"          // records a write error lost, named by a discontinuity
)

// Report is the result of Verify.
type Report struct {
	Files   int
	Records int
	// Breaks are evidence that records were changed, removed, reordered
	// or lost.
	Breaks []Problem
	// Notices are gaps and changes the journal recorded about itself.
	Notices []Problem
}

// OK reports whether Verify found no break.
func (r *Report) OK() bool { return len(r.Breaks) == 0 }

var rotatedSuffix = regexp.MustCompile(`^(.*)\.(\d+)(\.gz)?$`)

// orderPaths sorts journal files into stream order: rotated files
// (<name>.<N>, <name>.<N>.gz) by N, then the active files. Names are judged
// by their base name in their directory. A file that another file in the
// set is a rotation of is an active file, whatever its name; a file whose
// name only looks rotated is one. Of a rotated file named both ways, the
// uncompressed one is kept.
func orderPaths(paths []string) []string {
	type entry struct {
		path   string
		stem   string // the active file's path
		n      int64
		gz     bool
		active bool
	}
	isActiveOfAnother := map[string]bool{}
	for _, p := range paths {
		dir, base := filepath.Split(p)
		for _, q := range paths {
			if q == p {
				continue
			}
			qdir, qbase := filepath.Split(q)
			if qdir == dir {
				if _, _, ok := parseRotatedName(base, qbase); ok {
					isActiveOfAnother[p] = true
					break
				}
			}
		}
	}
	var es []entry
	seen := map[string]int{}
	for _, p := range paths {
		e := entry{path: p, active: true}
		dir, base := filepath.Split(p)
		if m := rotatedSuffix.FindStringSubmatch(base); m != nil && !isActiveOfAnother[p] {
			if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
				e = entry{path: p, stem: dir + m[1], n: n, gz: m[3] != ""}
			}
		}
		if !e.active {
			key := e.stem + "." + strconv.FormatInt(e.n, 10)
			if i, dup := seen[key]; dup {
				if es[i].gz && !e.gz {
					es[i] = e
				}
				continue
			}
			seen[key] = len(es)
		}
		es = append(es, e)
	}
	sort.SliceStable(es, func(a, b int) bool {
		if es[a].active != es[b].active {
			return !es[a].active
		}
		if es[a].active {
			return false
		}
		if es[a].n != es[b].n {
			return es[a].n < es[b].n
		}
		return es[a].stem < es[b].stem
	})
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.path
	}
	return out
}

// verifier carries the chain across files.
type verifier struct {
	rep *Report

	prevLine []byte // the last record line, nil before the first
	prevSeq  int64
	stream   string
	lastRot  int64 // last RotationSeq seen; -1 when unknown
	// expectStart is the RotationSeq the next file's first record should
	// open with; -1 when the previous file did not close with a rotation.
	expectStart int64

	// first is the first record checked when it opens a file after a
	// rotation: its predecessor must be in the set or expired.
	first *Problem
	// firstRot is first's RotationSeq.
	firstRot int64
	// expired are the RotationSeq that audit.expired records name.
	expired map[int64]bool
}

// Verify checks journal files: each record's PrevHash against the previous
// line, Seq continuity, RotationSeq continuity, and each rotation record's
// file hash and Seq range. The files may be given in any order; rotated
// files are checked by their number, then the active file. A rotated file
// that has since been compressed is read as <name>.gz. It reports every
// break it finds with its location, and the gaps the journal recorded
// itself as notices. The oldest file's predecessor must be named by an
// audit.expired record, so deleting the oldest files is a break too.
func Verify(paths ...string) *Report {
	v := &verifier{rep: &Report{}, lastRot: -1, expectStart: -1, expired: map[int64]bool{}}
	ordered := orderPaths(paths)
	for i, p := range ordered {
		v.file(p, i == len(ordered)-1)
	}
	if v.first != nil && !v.expired[v.firstRot] {
		p := *v.first
		p.Kind = BreakMissingFile
		p.Detail = fmt.Sprintf("the file before this one (rotation %d) is neither given nor named by an audit.expired record", v.firstRot)
		v.rep.Breaks = append(v.rep.Breaks, p)
	}
	return v.rep
}

func (v *verifier) brk(file string, line int, seq int64, kind, format string, args ...any) {
	v.rep.Breaks = append(v.rep.Breaks, Problem{File: file, Line: line, Seq: seq, Kind: kind, Detail: fmt.Sprintf(format, args...)})
}

func (v *verifier) notice(file string, line int, seq int64, kind, format string, args ...any) {
	v.rep.Notices = append(v.rep.Notices, Problem{File: file, Line: line, Seq: seq, Kind: kind, Detail: fmt.Sprintf(format, args...)})
}

func hashHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fileState is what the verifier tracks within one file.
type fileState struct {
	path     string
	hash     hash.Hash // SHA-256 of the bytes before the current line
	records  int
	firstSeq int64
	closed   bool // a closing rotation record has been seen
	// expectStart is the RotationSeq the file should open with; -1 when the
	// previous file did not close with a rotation record.
	expectStart int64
}

func (v *verifier) file(path string, last bool) {
	v.rep.Files++
	rc, err := openRead(path)
	if errors.Is(err, fs.ErrNotExist) && !strings.HasSuffix(path, ".gz") {
		// Compressed since it was listed.
		if gz, gerr := openRead(path + ".gz"); gerr == nil {
			rc, err, path = gz, nil, path+".gz"
		}
	}
	if err != nil {
		v.brk(path, 0, 0, BreakUnreadable, "%v", err)
		v.expectStart = -1
		return
	}
	defer func() { _ = rc.Close() }()

	f := &fileState{path: path, hash: sha256.New(), expectStart: v.expectStart}
	v.expectStart = -1
	lineNo := 0
	junk := int64(0)
	junkLine := 0

	err = forEachLine(rc, func(line []byte, complete bool) error {
		lineNo++
		defer f.hash.Write(line)
		if !complete {
			if last {
				v.notice(path, lineNo, 0, NoticePartialLine, "%d bytes not yet ended by a newline", len(line))
			} else {
				v.brk(path, lineNo, 0, BreakPartialLine, "%d bytes with no newline", len(line))
			}
			return nil
		}
		ad, ok := parseRecord(line)
		if !ok {
			if junk == 0 {
				junkLine = lineNo
			}
			junk += int64(len(line))
			return nil
		}
		v.rep.Records++
		f.records++
		seq, _ := adInt(ad, AttrSeq)
		typ := adString(ad, AttrType)
		if f.closed {
			v.brk(path, lineNo, seq, BreakRotationPosition, "record after the file's closing rotation record")
		}
		if junk > 0 {
			if typ == TypeDiscontinuity {
				v.notice(path, junkLine, 0, NoticeDiscontinuity, "%d bytes of non-records before the discontinuity", junk)
			} else {
				v.brk(path, junkLine, 0, BreakUnparseable, "%d bytes of lines that are not records", junk)
			}
			junk = 0
		}
		if f.records == 1 {
			f.firstSeq = seq
		}
		v.chain(f, lineNo, seq, ad)
		v.journalRecord(f, lineNo, seq, ad)
		v.prevLine = line
		v.prevSeq = seq
		v.stream = adString(ad, AttrStreamID)
		return nil
	})
	if err != nil {
		v.brk(path, lineNo, 0, BreakUnreadable, "%v", err)
	}
	if junk > 0 {
		v.brk(path, junkLine, 0, BreakUnparseable, "%d bytes of lines that are not records", junk)
	}
	if !last && !f.closed {
		v.brk(path, 0, 0, BreakMissingRotation, "%s ends without a rotation record", filepath.Base(path))
	}
}

// chain checks a record's StreamId, PrevHash and Seq against the previous
// record.
func (v *verifier) chain(f *fileState, lineNo int, seq int64, ad *classad.ClassAd) {
	sid := adString(ad, AttrStreamID)
	prevHash := adString(ad, AttrPrevHash)
	newStream := seq == 1 && prevHash == hashHex([]byte(sid))
	switch {
	case v.prevLine == nil:
		if r, ok := isRotation(ad, PositionStart); ok {
			v.first = &Problem{File: f.path, Line: lineNo, Seq: seq}
			v.firstRot = r
		}
		if !newStream {
			v.notice(f.path, lineNo, seq, NoticeMidStream, "the chain before this record is not checked")
		}
	case sid != v.stream:
		if newStream && adString(ad, AttrType) == TypeDiscontinuity {
			v.notice(f.path, lineNo, seq, NoticeNewStream, "stream %s replaces %s", sid, v.stream)
		} else {
			v.brk(f.path, lineNo, seq, BreakStream, "StreamId changes from %s to %s without a new stream", v.stream, sid)
		}
		v.lastRot = -1
	default:
		if want := hashHex(v.prevLine); prevHash != want {
			v.brk(f.path, lineNo, seq, BreakHash, "PrevHash %s does not match the previous line (%s)", prevHash, want)
		}
		if seq != v.prevSeq+1 {
			// A write error loses records the writer had numbered; the
			// discontinuity after it names them.
			lf, okf := adInt(ad, AttrLostFirstSeq)
			ll, okl := adInt(ad, AttrLostLastSeq)
			if adString(ad, AttrType) == TypeDiscontinuity && okf && okl && lf == v.prevSeq+1 && ll == seq-1 {
				v.notice(f.path, lineNo, seq, NoticeLost, "Seq %d-%d lost to a write error", lf, ll)
			} else {
				v.brk(f.path, lineNo, seq, BreakSeq, "Seq %d follows %d", seq, v.prevSeq)
			}
		}
	}
}

// journalRecord checks the journal's own records: rotations against the
// file and the RotationSeq before them; discontinuities and expiries are
// noted.
func (v *verifier) journalRecord(f *fileState, lineNo int, seq int64, ad *classad.ClassAd) {
	switch adString(ad, AttrType) {
	case TypeRotated:
		r, _ := adInt(ad, AttrRotationSeq)
		switch adString(ad, AttrPosition) {
		case PositionEnd:
			if v.lastRot >= 0 && r != v.lastRot+1 {
				v.brk(f.path, lineNo, seq, BreakRotationSeq, "RotationSeq %d follows %d", r, v.lastRot)
			}
			if got, want := adString(ad, AttrFileHash), hex.EncodeToString(f.hash.Sum(nil)); got != want {
				v.brk(f.path, lineNo, seq, BreakFileHash, "file hash %s does not match the rotation record's %s", want, got)
			}
			if first, _ := adInt(ad, AttrFirstSeq); first != f.firstSeq {
				v.brk(f.path, lineNo, seq, BreakFirstSeq, "FirstSeq %d, but the file's first record is %d", first, f.firstSeq)
			}
			if last, _ := adInt(ad, AttrLastSeq); last != seq {
				v.brk(f.path, lineNo, seq, BreakFirstSeq, "LastSeq %d on record %d", last, seq)
			}
			v.lastRot = r
			v.expectStart = r
			f.closed = true
		case PositionStart:
			if f.records != 1 {
				v.brk(f.path, lineNo, seq, BreakRotationPosition, "opening rotation record is not the file's first record")
			}
			switch {
			case f.expectStart >= 0 && r != f.expectStart:
				v.brk(f.path, lineNo, seq, BreakRotationSeq, "file opens rotation %d after a file closed by rotation %d", r, f.expectStart)
			case f.expectStart < 0 && v.lastRot >= 0 && r != v.lastRot:
				v.brk(f.path, lineNo, seq, BreakRotationSeq, "file opens rotation %d after rotation %d", r, v.lastRot)
			}
			v.lastRot = r
		}
	case TypeDiscontinuity:
		v.notice(f.path, lineNo, seq, NoticeDiscontinuity, "%s", adString(ad, AttrFound))
		if r, ok := adInt(ad, AttrRotationSeq); ok {
			v.lastRot = r
		}
	case TypeExpired:
		if r, ok := adInt(ad, AttrRotationSeq); ok {
			v.expired[r] = true
		}
		first, _ := adInt(ad, AttrFirstSeq)
		last, _ := adInt(ad, AttrLastSeq)
		v.notice(f.path, lineNo, seq, NoticeExpired, "%s (Seq %d-%d) deleted", adString(ad, AttrFile), first, last)
	}
}
