package classadlog

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// readLog writes content to a fresh log file and reads it with a Parser until EOF or the first
// error, returning the entries read before that point and the error (nil at a clean EOF).
func readLog(t *testing.T, content string) ([]LogEntry, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "job_queue.log")
	err := os.WriteFile(path, []byte(content), 0o600) //nolint:gosec // G703: test temp path
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser(path)
	err = p.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	var out []LogEntry
	for {
		var e *LogEntry
		e, err = p.ReadEntry()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, *e)
	}
}

// TestParseLineMatchesHTCondor checks that each line is split into fields the way HTCondor's
// ClassAdLog reader splits it (src/condor_utils/log.cpp and classad_log.cpp), and that lines
// HTCondor would not read as a complete record are rejected. The C++ function each case comes
// from is named in its comment.
func TestParseLineMatchesHTCondor(t *testing.T) {
	set := func(key, name, value string) LogEntry {
		return LogEntry{OpType: OpSetAttribute, Key: key, Name: name, Value: value}
	}
	tests := []struct {
		name    string
		line    string // one line, newline included
		want    LogEntry
		wantErr bool
	}{
		// LogSetAttribute::ReadBody reads the value with LogRecord::readline: everything after
		// the name's separator up to the newline, untouched.
		{name: "value keeps runs of spaces in a string", line: "103 1.0 Args \"x  y\"\n",
			want: set("1.0", "Args", `"x  y"`)},
		{name: "value keeps a tab in a string", line: "103 1.0 Cmd \"a\tb\"\n",
			want: set("1.0", "Cmd", "\"a\tb\"")},
		{name: "value keeps leading and trailing spaces", line: "103 1.0 Spaced   5  \n",
			want: set("1.0", "Spaced", "  5  ")},
		// LogRecord::readword ends the name at one white space byte, a tab as well as a space.
		{name: "tab separates name from value", line: "103 1.0 Cmd\t\"a  b\"\n",
			want: set("1.0", "Cmd", `"a  b"`)},
		// LogRecord::readword skips any run of white space before a word; readline does not, so
		// only the first byte after the name is a separator.
		{name: "runs of spaces and tabs between fields", line: "103  \t1.0 \t Args  \"x  y\"\n",
			want: set("1.0", "Args", ` "x  y"`)},
		// LogRecord::readword uses C isspace(), byte by byte: U+00A0 is not white space.
		{name: "no-break space is not a separator", line: "103 1.0 Args \"a\u00a0\u00a0b\"\n",
			want: set("1.0", "Args", "\"a\u00a0\u00a0b\"")},
		// LogRecord::readline stops only at the newline, so a CR before it stays in the value.
		{name: "CRLF leaves CR in the value", line: "103 1.0 Args \"x  y\"\r\n",
			want: set("1.0", "Args", "\"x  y\"\r")},
		// LogRecord::readline fails on an empty value.
		{name: "empty value", line: "103 1.0 A \n", wantErr: true},
		// LogRecord::readword for the name would consume the newline and readline would read
		// the next line as the value.
		{name: "no value", line: "103 1.0 A\n", wantErr: true},
		// LogRecord::readword and readline fail on a NUL byte.
		{name: "NUL in value", line: "103 1.0 A \"x\x00y\"\n", wantErr: true},

		// ReadLogEntry converts the operation word with strtoll: a numeric prefix is enough.
		{name: "operation code with trailing letters", line: "103abc 1.0 A 5\n",
			want: set("1.0", "A", "5")},
		// valid_record_optype accepts only 101-107; any other code is a corrupt record.
		{name: "unknown operation code", line: "108 1.0 A 5\n", wantErr: true},

		// LogNewClassAd::ReadBody turns EMPTY_CLASSAD_TYPE_NAME back into an empty MyType.
		{name: "NewClassAd empty type", line: "101 1.1 (empty) (empty)\n",
			want: LogEntry{OpType: OpNewClassAd, Key: "1.1", MyType: "", TargetType: "(empty)"}},
		{name: "NewClassAd runs of separators", line: "101  1.0\tJob  Machine\n",
			want: LogEntry{OpType: OpNewClassAd, Key: "1.0", MyType: "Job", TargetType: "Machine"}},
		// LogNewClassAd::ReadBody ignores a failure to read the targettype; readword fails on
		// the newline after the separator and consumes it.
		{name: "NewClassAd separator then no targettype", line: "101 1.0 Job \n",
			want: LogEntry{OpType: OpNewClassAd, Key: "1.0", MyType: "Job"}},
		// LogNewClassAd::ReadBody would read the mytype from the next line.
		{name: "NewClassAd key only", line: "101 1.0\n", wantErr: true},
		// After LogNewClassAd::ReadBody, ReadLogEntry reads the rest of the line as the next
		// record: white space before the newline stops the log, anything else is corrupt.
		{name: "NewClassAd trailing space", line: "101 1.0 Job Machine \n", wantErr: true},
		{name: "NewClassAd extra field", line: "101 1.0 Job Machine x\n", wantErr: true},
		{name: "NewClassAd CRLF", line: "101 1.0 Job Machine\r\n", wantErr: true},

		// LogDestroyClassAd::ReadBody reads one word; the same leftover rule applies.
		{name: "DestroyClassAd runs of separators", line: "102 \t 1.0\n",
			want: LogEntry{OpType: OpDestroyClassAd, Key: "1.0"}},
		{name: "DestroyClassAd trailing space", line: "102 1.0 \n", wantErr: true},
		{name: "DestroyClassAd extra field", line: "102 1.0 x\n", wantErr: true},
		{name: "DestroyClassAd CRLF", line: "102 1.0\r\n", wantErr: true},

		// LogDeleteAttribute::ReadBody reads two words.
		{name: "DeleteAttribute runs of separators", line: "104 1.0  \tA\n",
			want: LogEntry{OpType: OpDeleteAttribute, Key: "1.0", Name: "A"}},
		{name: "DeleteAttribute trailing space", line: "104 1.0 A \n", wantErr: true},

		// LogBeginTransaction::ReadBody reads one byte after the operation word's separator and
		// requires the newline.
		{name: "BeginTransaction as written", line: "105 \n",
			want: LogEntry{OpType: OpBeginTransaction}},
		{name: "BeginTransaction CR as the separator", line: "105\r\n",
			want: LogEntry{OpType: OpBeginTransaction}},
		{name: "BeginTransaction two spaces", line: "105  \n", wantErr: true},
		{name: "BeginTransaction CRLF after space", line: "105 \r\n", wantErr: true},
		{name: "BeginTransaction argument", line: "105 x\n", wantErr: true},

		// LogEndTransaction::ReadBody: the newline, or '#' and a non-empty readline comment.
		{name: "EndTransaction with comment", line: "106 #note  two\n",
			want: LogEntry{OpType: OpEndTransaction}},
		{name: "EndTransaction empty comment", line: "106 #\n", wantErr: true},
		{name: "EndTransaction argument", line: "106 x\n", wantErr: true},

		// LogHistoricalSequenceNumber::ReadBody reads three words.
		{name: "HistoricalSequenceNumber runs of separators", line: "107  1 \t CreationTimestamp   1000\n",
			want: LogEntry{OpType: OpLogHistoricalSequenceNumber}},
		{name: "HistoricalSequenceNumber trailing space", line: "107 1 CreationTimestamp 1000 \n", wantErr: true},
		{name: "HistoricalSequenceNumber missing timestamp", line: "107 1 CreationTimestamp\n", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readLog(t, tc.line)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %+v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.want) {
				t.Fatalf("got %+v, want [%+v]", got, tc.want)
			}
		})
	}
}

// TestParseCxxWrittenLog reads a log written by HTCondor's own LogRecord::Write and checks that
// every record comes back as HTCondor's ReadLogEntry read it back from the same file.
func TestParseCxxWrittenLog(t *testing.T) {
	content, err := os.ReadFile("testdata/cxx_writer.log")
	if err != nil {
		t.Fatal(err)
	}
	got, err := readLog(t, string(content))
	if err != nil {
		t.Fatal(err)
	}
	want := []LogEntry{
		{OpType: OpLogHistoricalSequenceNumber},
		{OpType: OpBeginTransaction},
		{OpType: OpNewClassAd, Key: "1.0", MyType: "Job", TargetType: "Machine"},
		{OpType: OpNewClassAd, Key: "1.1", MyType: "", TargetType: "(empty)"},
		{OpType: OpSetAttribute, Key: "1.0", Name: "Args", Value: `"x  y"`},
		{OpType: OpSetAttribute, Key: "1.0", Name: "Arguments", Value: `"  lead  and  trail  "`},
		{OpType: OpSetAttribute, Key: "1.0", Name: "Environment", Value: `"A=1   B=2"`},
		{OpType: OpSetAttribute, Key: "1.0", Name: "Cmd", Value: "\"a\tb\""},
		{OpType: OpSetAttribute, Key: "1.0", Name: "Spaced", Value: "  5  "},
		{OpType: OpDeleteAttribute, Key: "1.0", Name: "Spaced"},
		{OpType: OpDestroyClassAd, Key: "1.1"},
		{OpType: OpEndTransaction},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries differ\n got: %+v\nwant: %+v", got, want)
	}
}

// TestTruncatedLineCompletedKeepsSpaces covers a final line without its newline. HTCondor's
// readline fails at end of file, so the line is not a record; the parser withholds it and reads
// it whole, runs of spaces intact, once the newline arrives.
func TestTruncatedLineCompletedKeepsSpaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_queue.log")
	err := os.WriteFile(path, []byte("103 1.0 Args \"x  "), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser(path)
	if got := drainOpen(t, p); len(got) != 0 {
		t.Fatalf("truncated line read as %+v, want nothing", got)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: test temp path
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("y  z\"\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	got := drainOpen(t, p)
	if len(got) != 1 || got[0].Value != `"x  y  z"` {
		t.Fatalf("got %+v, want one SetAttribute with value %q", got, `"x  y  z"`)
	}
}

// TestLongValueKeepsSpaces covers a line far longer than the read buffer. LogRecord::readline
// grows its buffer without limit, so the value must come back whole.
func TestLongValueKeepsSpaces(t *testing.T) {
	value := `"` + strings.Repeat("a  b\t", 40000) + `"`
	got, err := readLog(t, "103 1.0 Environment "+value+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
	if got[0].Value != value {
		t.Fatalf("long value changed: length %d, want %d", len(got[0].Value), len(value))
	}
}
