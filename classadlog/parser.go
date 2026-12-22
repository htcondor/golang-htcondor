package classadlog

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
)

// Parser reads and parses the job queue log file
type Parser struct {
	filename   string
	file       *os.File
	reader     *bufio.Reader
	nextOffset int64 // byte offset where the next unread line begins
	consumed   int64 // bytes of complete (newline-terminated) lines read since Open
	lastEntry  *LogEntry
}

// NewParser creates a new log parser
func NewParser(filename string) *Parser {
	return &Parser{
		filename: filename,
	}
}

// Open opens the log file
func (p *Parser) Open() error {
	if p.file != nil {
		return fmt.Errorf("file already open")
	}

	f, err := os.Open(p.filename)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}

	p.file = f

	// If we have a saved offset, seek to it
	if p.nextOffset > 0 {
		if _, err := f.Seek(p.nextOffset, io.SeekStart); err != nil {
			_ = p.file.Close()
			p.file = nil
			return fmt.Errorf("failed to seek to offset %d: %w", p.nextOffset, err)
		}
	}

	p.reader = bufio.NewReader(f)
	p.consumed = 0
	return nil
}

// Close closes the log file
func (p *Parser) Close() error {
	if p.file == nil {
		return nil
	}

	// Advance the resume offset by the bytes of the COMPLETE lines we consumed.
	// A partial (not-yet-newline-terminated) trailing line is deliberately not
	// counted, so the next Open re-reads it once the schedd finishes writing it --
	// rather than reading past it (skipping the op) or parsing it truncated.
	p.nextOffset += p.consumed

	err := p.file.Close()
	p.file = nil
	p.reader = nil
	p.consumed = 0
	return err
}

// StatOpen returns os.FileInfo for the currently-open file by fstat of the file descriptor being
// read -- so a caller can identify the exact file it read (device + inode) atomically with the
// resume offset, which is relative to that same descriptor. This differs from stat by path
// (GetFilename + os.Stat): a rotation that replaces the path between the read and a path stat would
// bind the read's offset to the new file's identity, which is exactly the compaction race a job
// queue tailer must avoid. Returns an error when no file is open (call it between Open and Close).
func (p *Parser) StatOpen() (os.FileInfo, error) {
	if p.file == nil {
		return nil, errors.New("classadlog: StatOpen called with no file open")
	}
	return p.file.Stat()
}

// ReadEntry reads the next log entry from the file
// Returns io.EOF when end of file is reached
func (p *Parser) ReadEntry() (*LogEntry, error) {
	if p.file == nil {
		return nil, fmt.Errorf("file not open")
	}

	for {
		raw, err := p.reader.ReadString('\n')
		if err != nil {
			// A trailing chunk without a newline is a partial write in progress (the
			// schedd appends a transaction incrementally). Do NOT consume or parse it:
			// return EOF and leave the bytes to be re-read, complete, on the next Open.
			// HTCondor's own reader likewise never takes a record from a line that lacks
			// its newline. Any other error is real.
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			return nil, err
		}
		// A complete, newline-terminated line: count its bytes toward the resume offset.
		p.consumed += int64(len(raw))

		// Strip only the newline. Any other white space, a carriage return included, is part
		// of the record exactly as HTCondor reads it (see parseLine).
		line := raw[:len(raw)-1]
		if isBlankOrComment(line) {
			continue
		}

		entry, perr := p.parseLine(line)
		if perr != nil {
			return nil, fmt.Errorf("failed to parse line %q: %w", line, perr)
		}
		p.lastEntry = entry
		return entry, nil
	}
}

// isBlankOrComment reports whether line is empty, all white space, or starts with '#' after
// any white space. HTCondor never writes such lines and its reader stops at or rejects them;
// this reader skips them.
func isBlankOrComment(line string) bool {
	for i := 0; i < len(line); i++ {
		if !cIsSpace(line[i]) {
			return line[i] == '#'
		}
	}
	return true
}

// cIsSpace reports whether c is white space to C's isspace() in the "C" locale, which is what
// HTCondor's log reader splits fields on. It works on bytes, so a multibyte UTF-8 character such
// as U+00A0 is never a separator.
func cIsSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// recordReader reads one log line the way HTCondor reads a record from the log file: word is
// LogRecord::readword, line is LogRecord::readline, and char is the single fread() that
// LogBeginTransaction::ReadBody and LogEndTransaction::ReadBody use (src/condor_utils/log.cpp,
// classad_log.cpp). buf is the line with its newline. A read that would need bytes past buf is
// one HTCondor would satisfy from the next line, so it fails here instead.
type recordReader struct {
	buf string
	pos int
}

// word mirrors LogRecord::readword: skip white space other than a newline, then read up to the
// next white space byte, which is consumed and dropped. A field therefore ends at a single
// space, tab or carriage return, or at the newline. It fails, having consumed the byte it
// stopped on, on a newline before any word, a NUL byte, or the end of buf.
func (r *recordReader) word() (string, bool) {
	for {
		if r.pos >= len(r.buf) {
			return "", false
		}
		c := r.buf[r.pos]
		r.pos++
		if c == 0 || c == '\n' {
			return "", false
		}
		if !cIsSpace(c) {
			break
		}
	}
	start := r.pos - 1
	for {
		if r.pos >= len(r.buf) {
			return "", false
		}
		c := r.buf[r.pos]
		r.pos++
		if c == 0 {
			return "", false
		}
		if cIsSpace(c) {
			return r.buf[start : r.pos-1], true
		}
	}
}

// line mirrors LogRecord::readline: everything up to the newline, which is consumed and dropped.
// Nothing else is skipped or trimmed, so leading and trailing white space and a carriage return
// before the newline are kept. An empty result, a NUL byte, or the end of buf is a failure.
func (r *recordReader) line() (string, bool) {
	start := r.pos
	for {
		if r.pos >= len(r.buf) {
			return "", false
		}
		c := r.buf[r.pos]
		r.pos++
		if c == 0 {
			return "", false
		}
		if c == '\n' {
			if r.pos-1 == start {
				return "", false
			}
			return r.buf[start : r.pos-1], true
		}
	}
}

// char reads one byte.
func (r *recordReader) char() (byte, bool) {
	if r.pos >= len(r.buf) {
		return 0, false
	}
	c := r.buf[r.pos]
	r.pos++
	return c, true
}

// words reads n words with word.
func (r *recordReader) words(n int) ([]string, bool) {
	w := make([]string, n)
	for i := range w {
		var ok bool
		if w[i], ok = r.word(); !ok {
			return nil, false
		}
	}
	return w, true
}

// transactionBody mirrors LogBeginTransaction::ReadBody and LogEndTransaction::ReadBody: one
// byte after the operation word's separator, which must be the newline, or for an
// EndTransaction '#' followed by a non-empty comment up to the newline.
func (r *recordReader) transactionBody(op OpType) error {
	if r.done() {
		return nil // a bare "105" or "106"
	}
	c, ok := r.char()
	switch {
	case ok && c == '\n':
		return nil
	case ok && c == '#' && op == OpEndTransaction:
		if _, ok := r.line(); !ok {
			return errors.New("EndTransaction has an empty comment")
		}
		return nil
	case op == OpEndTransaction:
		return errors.New("EndTransaction takes only a #comment")
	default:
		return errors.New("BeginTransaction takes no arguments")
	}
}

// done reports whether the whole line, newline included, has been read. HTCondor's next read
// starts where a record's body stopped, so a record that leaves anything behind (even white
// space before the newline) makes HTCondor stop reading the log or reject the next record.
func (r *recordReader) done() bool {
	return r.pos == len(r.buf)
}

// emptyClassAdTypeName is the placeholder HTCondor writes for an empty MyType
// (EMPTY_CLASSAD_TYPE_NAME); LogNewClassAd::ReadBody turns it back into "".
const emptyClassAdTypeName = "(empty)"

// parseOpCode reads the operation word the way ReadLogEntry does: a decimal integer prefix
// (strtoll, so "103abc" is 103) that must be one of the codes 101-107. The names and the
// single digits 1-7 are also accepted; HTCondor writes neither.
func parseOpCode(word string) (OpType, error) {
	switch word {
	case "1", "NewClassAd":
		return OpNewClassAd, nil
	case "2", "DestroyClassAd":
		return OpDestroyClassAd, nil
	case "3", "SetAttribute":
		return OpSetAttribute, nil
	case "4", "DeleteAttribute":
		return OpDeleteAttribute, nil
	case "5", "BeginTransaction":
		return OpBeginTransaction, nil
	case "6", "EndTransaction":
		return OpEndTransaction, nil
	case "7", "LogHistoricalSequenceNumber":
		return OpLogHistoricalSequenceNumber, nil
	}
	i := 0
	neg := false
	if i < len(word) && (word[i] == '+' || word[i] == '-') {
		neg = word[i] == '-'
		i++
	}
	n, digits := 0, 0
	for ; i < len(word) && word[i] >= '0' && word[i] <= '9'; i++ {
		if n < 1000 { // anything this large is invalid already; stop before overflow
			n = n*10 + int(word[i]-'0')
		}
		digits++
	}
	if digits == 0 || neg || n < 101 || n > 107 {
		return OpUnknown, fmt.Errorf("unknown operation %q", word)
	}
	return OpNewClassAd + OpType(n-101), nil // OpNewClassAd..OpLogHistoricalSequenceNumber are 101..107 in order
}

// parseLine parses one log line (without its newline) into a LogEntry, reading the fields as
// HTCondor's ClassAdLog reader does (ReadLogEntry and each record's ReadBody in
// src/condor_utils/classad_log.cpp). HTCondor writes, one record per line:
//
//	101 <key> <mytype> <targettype>   NewClassAd ("(empty)" for an empty type)
//	102 <key>                         DestroyClassAd
//	103 <key> <name> <value>          SetAttribute
//	104 <key> <name>                  DeleteAttribute
//	105                               BeginTransaction (written "105 ")
//	106 [#<comment>]                  EndTransaction   (written "106 " or "106 #comment")
//	107 <seq> CreationTimestamp <t>   LogHistoricalSequenceNumber
//
// Words are separated by any run of spaces, tabs and other C white space short of the newline.
// A SetAttribute value is different: it is everything after the one white space byte that ends
// the name, up to the newline, with no trimming. HTCondor writes old-syntax values, which may hold
// runs of white space inside string literals, so splitting the value into words and joining them
// again would change it.
//
// A line HTCondor would not read as a complete record is an error. Where its reader would go
// on into the next line this one does not, with two exceptions that HTCondor's own writer never
// produces: a bare "105" or "106" is accepted, and a NewClassAd without a targettype is accepted
// (HTCondor treats a missing targettype as no error when the file ends there).
func (p *Parser) parseLine(line string) (*LogEntry, error) {
	r := recordReader{buf: line + "\n"}
	opWord, ok := r.word()
	if !ok {
		return nil, errors.New("missing operation code")
	}
	op, err := parseOpCode(opWord)
	if err != nil {
		return nil, err
	}
	entry := &LogEntry{OpType: op}

	switch op {
	case OpNewClassAd:
		// LogNewClassAd::ReadBody
		w, ok := r.words(2)
		if !ok {
			return nil, errors.New("NewClassAd requires key and mytype")
		}
		entry.Key, entry.MyType = w[0], w[1]
		if entry.MyType == emptyClassAdTypeName {
			entry.MyType = ""
		}
		// The obsolete targettype; HTCondor ignores a failure to read it.
		if tt, ok := r.word(); ok {
			entry.TargetType = tt
		}

	case OpDestroyClassAd:
		// LogDestroyClassAd::ReadBody
		if entry.Key, ok = r.word(); !ok {
			return nil, errors.New("DestroyClassAd requires key")
		}

	case OpSetAttribute:
		// LogSetAttribute::ReadBody
		w, ok := r.words(2)
		if ok {
			entry.Key, entry.Name = w[0], w[1]
			entry.Value, ok = r.line()
		}
		if !ok {
			return nil, errors.New("SetAttribute requires key, name, and value")
		}

	case OpDeleteAttribute:
		// LogDeleteAttribute::ReadBody
		w, ok := r.words(2)
		if !ok {
			return nil, errors.New("DeleteAttribute requires key and name")
		}
		entry.Key, entry.Name = w[0], w[1]

	case OpBeginTransaction, OpEndTransaction:
		if err := r.transactionBody(op); err != nil {
			return nil, err
		}

	case OpLogHistoricalSequenceNumber:
		// LogHistoricalSequenceNumber::ReadBody: sequence number, label, timestamp.
		if _, ok := r.words(3); !ok {
			return nil, errors.New("LogHistoricalSequenceNumber requires sequence number, label, and timestamp")
		}
	}

	if !r.done() {
		return nil, fmt.Errorf("unexpected data after %v record", op)
	}
	return entry, nil
}

// SetNextOffset sets the file offset for the next read
func (p *Parser) SetNextOffset(offset int64) {
	p.nextOffset = offset
}

// CurrentOffset is the byte offset just past the last complete line read from the OPEN file: the
// resume offset plus the bytes consumed since Open.
//
// It differs from GetNextOffset, which only folds in the consumed bytes at Close and therefore
// reports the offset the pass STARTED at while a pass is in progress. A caller that needs to know
// where in the log a particular entry sat -- to record it, or to recognise an entry it has already
// processed after a rewind or a restart -- needs this one. The value is absolute within the file,
// so a given entry has the same CurrentOffset no matter which offset the pass began at, which is
// what makes it usable as a durable position.
//
// Valid between Open and Close; before the first Open it equals GetNextOffset.
func (p *Parser) CurrentOffset() int64 {
	return p.nextOffset + p.consumed
}

// GetNextOffset returns the current file offset
func (p *Parser) GetNextOffset() int64 {
	return p.nextOffset
}

// GetLastEntry returns the last entry read
func (p *Parser) GetLastEntry() *LogEntry {
	return p.lastEntry
}

// GetFilename returns the log filename
func (p *Parser) GetFilename() string {
	return p.filename
}
