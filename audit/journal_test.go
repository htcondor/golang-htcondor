package audit

import (
	"bytes"
	"context"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"

	"github.com/htcondor/golang-htcondor/config"
)

// rotatingJournal writes n high-priority events to a journal that rotates
// every few records, and closes it.
func rotatingJournal(t *testing.T, opts Options, n int) {
	t.Helper()
	j := mustOpen(t, opts)
	for i := 0; i < n; i++ {
		j.Record(context.Background(), highEvent(i))
		if i%5 == 4 {
			flush(t, j)
		}
	}
	mustClose(t, j)
}

func checkContiguous(t *testing.T, lines []Line) {
	t.Helper()
	var prev int64
	stream := ""
	for _, l := range lines {
		if l.Ad == nil {
			t.Fatalf("%s:%d is not a record: %q", l.File, l.LineNo, l.Raw)
		}
		if prev != 0 && l.Seq != prev+1 {
			t.Fatalf("%s:%d: Seq %d follows %d", l.File, l.LineNo, l.Seq, prev)
		}
		if s := adString(l.Ad, AttrStreamID); stream != "" && s != stream {
			t.Fatalf("%s:%d: StreamId changes", l.File, l.LineNo)
		} else {
			stream = s
		}
		prev = l.Seq
	}
}

func requireOK(t *testing.T, rep *Report) {
	t.Helper()
	if !rep.OK() {
		for _, b := range rep.Breaks {
			t.Errorf("break: %s", b)
		}
		t.FailNow()
	}
}

func breakKinds(rep *Report) map[string]int {
	m := map[string]int{}
	for _, b := range rep.Breaks {
		m[b.Kind]++
	}
	return m
}

// The chain runs across several rotations and compressed files, and the
// reader returns every record in order, with each compression.
func TestChainAcrossRotationsCompressed(t *testing.T) {
	for _, c := range []Compression{CompressZstd, CompressGzip} {
		t.Run(c.String(), func(t *testing.T) { testChainAcrossRotations(t, c) })
	}
}

func testChainAcrossRotations(t *testing.T, c Compression) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	opts.Compression = c
	rotatingJournal(t, opts, 40)

	files := journalFiles(t, opts.Path)
	var gz, plain int
	for _, f := range files {
		switch {
		case strings.HasSuffix(f, c.suffix()):
			gz++
		case f != opts.Path:
			plain++
		}
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", f, fi.Mode().Perm())
		}
	}
	if gz < 3 || plain != 0 {
		t.Fatalf("got %d %s and %d other rotated files, want >= 3 and 0: %v", gz, c.suffix(), plain, files)
	}

	lines := readLines(t, opts.Path, 0)
	checkContiguous(t, lines)
	if lines[0].Seq != 1 {
		t.Fatalf("first Seq %d", lines[0].Seq)
	}
	got := peers(ofType(lines, "session.created"))
	if len(got) != 40 {
		t.Fatalf("read %d events, want 40", len(got))
	}
	for i, p := range got {
		if want := highEvent(i).Peer; p != want {
			t.Fatalf("event %d is from %s, want %s", i, p, want)
		}
	}
	ends, starts := 0, 0
	for _, ad := range ofType(lines, TypeRotated) {
		if adString(ad, AttrPosition) == PositionEnd {
			ends++
		} else {
			starts++
		}
	}
	if ends != gz || starts != gz {
		t.Errorf("%d closing and %d opening rotation records for %d rotations", ends, starts, gz)
	}

	// Reading from a later Seq starts there.
	from := lines[len(lines)/2].Seq
	tail := readLines(t, opts.Path, from)
	if tail[0].Seq != from || len(tail) != len(lines)-len(lines)/2 {
		t.Errorf("reading from %d: first %d, %d lines", from, tail[0].Seq, len(tail))
	}

	rep := Verify(files...)
	requireOK(t, rep)
	if rep.Records != len(lines) {
		t.Errorf("Verify checked %d records, the reader returned %d", rep.Records, len(lines))
	}
}

// tamperFixture writes an uncompressed journal with a few rotated files and
// returns its active path.
func tamperFixture(t *testing.T) string {
	t.Helper()
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	rotatingJournal(t, opts, 30)
	requireOK(t, Verify(journalFiles(t, opts.Path)...))
	if _, err := os.Stat(opts.Path + ".3"); err != nil {
		t.Fatalf("fixture has fewer than 3 rotated files: %v", err)
	}
	return opts.Path
}

func splitLines(b []byte) [][]byte {
	parts := bytes.SplitAfter(b, []byte{'\n'})
	if len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func TestVerifyDetectsTampering(t *testing.T) {
	t.Run("edited line", func(t *testing.T) {
		path := tamperFixture(t)
		f := path + ".2"
		b := readFile(t, f)
		edited := bytes.Replace(b, []byte("10.0.0."), []byte("10.9.0."), 1)
		if bytes.Equal(b, edited) {
			t.Fatal("nothing to edit")
		}
		writeFile(t, f, edited)
		kinds := breakKinds(Verify(journalFiles(t, path)...))
		if kinds[BreakHash] == 0 || kinds[BreakFileHash] == 0 {
			t.Errorf("edit found as %v, want hash and file_hash breaks", kinds)
		}
	})
	t.Run("deleted line", func(t *testing.T) {
		path := tamperFixture(t)
		lines := splitLines(readFile(t, path+".2"))
		var out []byte
		for i, l := range lines {
			if i != 2 {
				out = append(out, l...)
			}
		}
		writeFile(t, path+".2", out)
		kinds := breakKinds(Verify(journalFiles(t, path)...))
		if kinds[BreakHash] == 0 || kinds[BreakSeq] == 0 {
			t.Errorf("deletion found as %v, want hash and seq breaks", kinds)
		}
	})
	t.Run("deleted rotated file", func(t *testing.T) {
		path := tamperFixture(t)
		if err := os.Remove(path + ".2"); err != nil {
			t.Fatal(err)
		}
		rep := Verify(journalFiles(t, path)...)
		kinds := breakKinds(rep)
		if kinds[BreakRotationSeq] == 0 || kinds[BreakHash] == 0 {
			t.Errorf("missing file found as %v, want rotation_seq and hash breaks", kinds)
		}
		for _, b := range rep.Breaks {
			if b.Kind == BreakRotationSeq && filepath.Base(b.File) != filepath.Base(path)+".3" {
				t.Errorf("rotation break located in %s, want the file after the gap", b.File)
			}
		}
	})
	t.Run("reordered lines", func(t *testing.T) {
		path := tamperFixture(t)
		lines := splitLines(readFile(t, path+".2"))
		lines[1], lines[2] = lines[2], lines[1]
		writeFile(t, path+".2", bytes.Join(lines, nil))
		kinds := breakKinds(Verify(journalFiles(t, path)...))
		if kinds[BreakHash] == 0 || kinds[BreakSeq] == 0 {
			t.Errorf("reorder found as %v, want hash and seq breaks", kinds)
		}
	})
}

// blockedJournal opens a journal whose writer is stuck in its first batch,
// holding one event, so the queue starts empty and nothing drains it.
func blockedJournal(t *testing.T, opts Options) (*Journal, *gate) {
	t.Helper()
	g := newGate()
	opts.beforeBatch = g.hook
	opts.FlushInterval = 0
	j := mustOpen(t, opts)
	t.Cleanup(g.open)
	j.Record(context.Background(), highEvent(99))
	<-g.entered
	return j, g
}

func droppedRecords(lines []Line, reason string) []*classad.ClassAd {
	var out []*classad.ClassAd
	for _, ad := range ofType(lines, TypeDropped) {
		if adString(ad, AttrReason) == reason {
			out = append(out, ad)
		}
	}
	return out
}

// droppedCounts reads an audit.dropped record's Dropped list as
// "type/priority-or-reason" -> count.
func droppedCounts(t *testing.T, ad *classad.ClassAd, by string) map[string]int64 {
	t.Helper()
	list, ok := classad.GetAs[[]*classad.ClassAd](ad, AttrDropped)
	if !ok {
		t.Fatalf("no Dropped list in %s", ad)
	}
	m := map[string]int64{}
	for _, e := range list {
		n, _ := adInt(e, AttrCount)
		m[adString(e, AttrType)+"/"+adString(e, by)] = n
	}
	return m
}

func TestOverflowHighEvictsLow(t *testing.T) {
	opts := testOptions(t)
	opts.QueueSize = 4
	// The first high event halves the low sample: coins evict lows 0 and 3.
	opts.Rand = &scriptRand{vals: []int{1, 0, 0, 1}}
	j, g := blockedJournal(t, opts)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		j.Record(ctx, lowEvent(i))
	}
	j.Record(ctx, highEvent(0))
	j.Record(ctx, highEvent(1))
	if got := j.Stats().Dropped["authz.allowed/low"]; got != 2 {
		t.Errorf("dropped %d low events, want 2", got)
	}
	g.open()
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	// Lows 1 and 2 survive, each standing for 2.
	if got := peers(ofType(lines, "authz.allowed")); fmt.Sprint(got) != "[10.0.1.1:9618 10.0.1.2:9618]" {
		t.Errorf("surviving low events %v", got)
	}
	if got := peers(ofType(lines, "session.created")); len(got) != 3 {
		t.Errorf("high events %v, want the primer and both new ones", got)
	}
	drops := droppedRecords(lines, "queue_full")
	if len(drops) != 1 {
		t.Fatalf("%d queue_full records, want 1", len(drops))
	}
	if c := droppedCounts(t, drops[0], AttrPriority); c["authz.allowed/low"] != 2 || len(c) != 1 {
		t.Errorf("Dropped = %v", c)
	}
	if n, _ := adInt(drops[0], AttrDroppedTotal); n != 2 {
		t.Errorf("DroppedTotal = %d", n)
	}
	// The notification is written ahead of the events queued with it.
	dropSeq, _ := adInt(drops[0], AttrSeq)
	for _, ad := range ofType(lines, "authz.allowed") {
		if s, _ := adInt(ad, AttrSeq); s < dropSeq {
			t.Errorf("queued event Seq %d precedes the drop notification %d", s, dropSeq)
		}
	}
}

func TestOverflowAllHighDropsIncoming(t *testing.T) {
	opts := testOptions(t)
	opts.QueueSize = 4
	j, g := blockedJournal(t, opts)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		j.Record(ctx, highEvent(i))
	}
	j.Record(ctx, highEvent(10))
	j.Record(ctx, lowEvent(10))
	g.open()
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	got := peers(ofType(lines, "session.created"))
	if fmt.Sprint(got) != "[10.0.0.99:9618 10.0.0.0:9618 10.0.0.1:9618 10.0.0.2:9618 10.0.0.3:9618]" {
		t.Errorf("high events %v", got)
	}
	if n := len(ofType(lines, "authz.allowed")); n != 0 {
		t.Errorf("%d low events written", n)
	}
	drops := droppedRecords(lines, "queue_full")
	if len(drops) != 1 {
		t.Fatalf("%d queue_full records", len(drops))
	}
	c := droppedCounts(t, drops[0], AttrPriority)
	if c["session.created/high"] != 1 || c["authz.allowed/low"] != 1 || len(c) != 2 {
		t.Errorf("Dropped = %v", c)
	}
}

// A low event arriving at a full queue replaces a queued low event with
// probability (queued low)/(low arrivals), and is dropped otherwise.
func TestOverflowLowSampling(t *testing.T) {
	opts := testOptions(t)
	opts.QueueSize = 4
	// 5th low: the queue is full, so the sample halves: coins keep lows 0,
	// 1 and 3, evict 2, and drop the 5th itself.
	// 6th: kept by its coin (probability 1/2), and there is room.
	opts.Rand = &scriptRand{vals: []int{0, 0, 1, 0, 1, 0}}
	j, g := blockedJournal(t, opts)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		j.Record(ctx, lowEvent(i))
	}
	g.open()
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	if got := peers(ofType(lines, "authz.allowed")); fmt.Sprint(got) != "[10.0.1.0:9618 10.0.1.1:9618 10.0.1.3:9618 10.0.1.5:9618]" {
		t.Errorf("surviving low events %v", got)
	}
	drops := droppedRecords(lines, "queue_full")
	if len(drops) != 1 {
		t.Fatalf("%d queue_full records", len(drops))
	}
	for _, ad := range ofType(lines, "authz.allowed") {
		if w, _ := adInt(ad, AttrSampleWeight); w != 2 {
			t.Errorf("SampleWeight %d, want 2", w)
		}
	}
	if c := droppedCounts(t, drops[0], AttrPriority); c["authz.allowed/low"] != 2 {
		t.Errorf("Dropped = %v", c)
	}
}

// Record returns while the writer is stalled, however many events arrive.
func TestRecordNeverBlocks(t *testing.T) {
	opts := testOptions(t)
	opts.QueueSize = 8
	opts.Rand = mrand.New(mrand.NewPCG(3, 4)) //nolint:gosec // G404: a fixed seed, for a reproducible test
	j, g := blockedJournal(t, opts)
	const n = 20000
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx := context.Background()
		for i := 0; i < n; i++ {
			if i%2 == 0 {
				j.Record(ctx, highEvent(i%250))
			} else {
				j.Record(ctx, lowEvent(i%250))
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Record blocked behind a stalled writer")
	}
	stats := j.Stats()
	var dropped int64
	for _, v := range stats.Dropped {
		dropped += clampInt64(v)
	}
	if dropped+int64(stats.Queued) != n || stats.Queued > opts.QueueSize {
		t.Errorf("dropped %d and queued %d of %d with a queue of %d", dropped, stats.Queued, n, opts.QueueSize)
	}
	g.open()
	mustClose(t, j)
	drops := droppedRecords(readLines(t, opts.Path, 0), "queue_full")
	if len(drops) != 1 {
		t.Fatalf("%d queue_full records", len(drops))
	}
	if total, _ := adInt(drops[0], AttrDroppedTotal); total != dropped {
		t.Errorf("DroppedTotal %d, counted %d", total, dropped)
	}
}

func TestRateLimitUnauthenticatedFailures(t *testing.T) {
	opts := testOptions(t)
	clk := newClock()
	opts.Now = clk.Now
	opts.RateLimit = 1
	opts.RateBurst = 3
	j := mustOpen(t, opts)
	ctx := context.Background()
	fail := func(peer string, authenticated bool, reason cedaraudit.Reason) cedaraudit.Event {
		return cedaraudit.Event{
			Type: cedaraudit.HandshakeFailed, Outcome: cedaraudit.Failure, Reason: reason,
			Peer: peer, Authenticated: authenticated,
		}
	}
	for i := 0; i < 10; i++ {
		j.Record(ctx, fail(fmt.Sprintf("192.0.2.1:%d", 40000+i), false, cedaraudit.ReasonAuthFailed))
	}
	for i := 0; i < 10; i++ {
		j.Record(ctx, fail("192.0.2.1:50000", true, cedaraudit.ReasonAuthFailed))
	}
	for i := 0; i < 5; i++ {
		j.Record(ctx, fail("192.0.2.1:40000", false, cedaraudit.ReasonNoCommonAuthMethod))
	}
	clk.Advance(time.Second)
	j.Record(ctx, fail("192.0.2.1:40000", false, cedaraudit.ReasonAuthFailed))
	if got := j.Stats().RateLimited; got != 9 {
		t.Errorf("RateLimited = %d, want 9", got)
	}
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	var unauth, auth int
	for _, ad := range ofType(lines, "handshake.failed") {
		if b, _ := ad.EvaluateAttrBool(AttrAuthenticated); b {
			auth++
		} else {
			unauth++
		}
	}
	// 3 + 3 from the bursts, 1 after the refill.
	if unauth != 7 || auth != 10 {
		t.Errorf("recorded %d unauthenticated and %d authenticated failures, want 7 and 10", unauth, auth)
	}
	drops := droppedRecords(lines, "rate_limited")
	if len(drops) != 1 {
		t.Fatalf("%d rate_limited records, want 1", len(drops))
	}
	if p := adString(drops[0], AttrPeer); p != "192.0.2.1" {
		t.Errorf("Peer = %q", p)
	}
	c := droppedCounts(t, drops[0], AttrReason)
	if c["handshake.failed/auth_failed"] != 7 || c["handshake.failed/no_common_auth_method"] != 2 {
		t.Errorf("Dropped = %v", c)
	}
}

func TestRestartContinuesStream(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	for i := 0; i < 3; i++ {
		j.Record(context.Background(), highEvent(i))
	}
	mustClose(t, j)
	j = mustOpen(t, opts)
	j.Record(context.Background(), highEvent(3))
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	checkContiguous(t, lines)
	if n := len(ofType(lines, TypeDiscontinuity)); n != 1 {
		t.Errorf("%d discontinuity records, want only the new stream's first", n)
	}
	requireOK(t, Verify(opts.Path))
}

func TestRestartSkipsPartialLine(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	j.Record(context.Background(), highEvent(0))
	mustClose(t, j)
	before := readLines(t, opts.Path, 0)
	stream := adString(before[0].Ad, AttrStreamID)

	partial := []byte(`[ Seq = 3; Type = "session.cre`)
	f, err := os.OpenFile(opts.Path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // G304: test file
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(partial); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	j = mustOpen(t, opts)
	j.Record(context.Background(), highEvent(1))
	mustClose(t, j)

	all := readLines(t, opts.Path, 0)
	var records []Line
	for _, l := range all {
		if l.Ad != nil {
			records = append(records, l)
		}
	}
	checkContiguous(t, records)
	discs := ofType(all, TypeDiscontinuity)
	if len(discs) != 2 {
		t.Fatalf("%d discontinuity records, want 2", len(discs))
	}
	d := discs[1]
	if adString(d, AttrFound) != FoundPartialLine || adString(d, AttrStreamID) != stream {
		t.Errorf("discontinuity %s", d)
	}
	if n, _ := adInt(d, AttrSkippedBytes); n != int64(len(partial))+1 {
		t.Errorf("SkippedBytes = %d, want %d", n, len(partial)+1)
	}
	rep := Verify(opts.Path)
	requireOK(t, rep)
}

func TestRestartNewStreamNamesOld(t *testing.T) {
	opts := testOptions(t)
	writeFile(t, opts.Path, []byte("[ StreamId = \"old-stream\" ]\nnot a record\n"))
	j := mustOpen(t, opts)
	mustClose(t, j)
	discs := ofType(readLines(t, opts.Path, 0), TypeDiscontinuity)
	if len(discs) != 1 {
		t.Fatalf("%d discontinuity records", len(discs))
	}
	d := discs[0]
	if got := adString(d, AttrPrevStreamID); got != "old-stream" {
		t.Errorf("PrevStreamId = %q", got)
	}
	if adString(d, AttrStreamID) == "old-stream" || adString(d, AttrFound) != FoundNoRecords {
		t.Errorf("discontinuity %s", d)
	}
	if s, _ := adInt(d, AttrSeq); s != 1 || adString(d, AttrPrevHash) != hashHex([]byte(adString(d, AttrStreamID))) {
		t.Errorf("new stream's first record %s", d)
	}
}

func TestOutsideChanges(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, path string)
		found  string
	}{
		{"truncate", func(t *testing.T, path string) {
			if err := os.Truncate(path, 0); err != nil {
				t.Fatal(err)
			}
		}, FoundTruncated},
		{"rename", func(t *testing.T, path string) {
			if err := os.Rename(path, path+"-moved"); err != nil {
				t.Fatal(err)
			}
		}, FoundMissing},
		{"replace", func(t *testing.T, path string) {
			if err := os.Rename(path, path+"-moved"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, nil)
		}, FoundReplaced},
		{"append", func(t *testing.T, path string) {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // G304: test file
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("intruder"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}, FoundGrown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			j := mustOpen(t, opts)
			j.Record(context.Background(), highEvent(0))
			flush(t, j)
			size := int64(len(readFile(t, opts.Path)))
			tc.change(t, opts.Path)
			j.Record(context.Background(), highEvent(1))
			mustClose(t, j)

			lines := readLines(t, opts.Path, 0)
			discs := ofType(lines, TypeDiscontinuity)
			d := discs[len(discs)-1]
			if got := adString(d, AttrFound); got != tc.found {
				t.Fatalf("Found = %q, want %q", got, tc.found)
			}
			if n, _ := adInt(d, AttrExpectedSize); n != size {
				t.Errorf("ExpectedSize = %d, want %d", n, size)
			}
			last := lines[len(lines)-1]
			if adString(last.Ad, AttrPeer) != highEvent(1).Peer {
				t.Errorf("event after the change missing; last record %s", last.Ad)
			}
			if !bytes.HasPrefix(last.Raw, []byte("[")) {
				t.Errorf("record does not start a line: %q", last.Raw)
			}
		})
	}
}

func TestExpiry(t *testing.T) {
	for _, c := range []Compression{CompressNone, CompressZstd, CompressGzip} {
		t.Run(c.String(), func(t *testing.T) { testExpiry(t, c) })
	}
}

func testExpiry(t *testing.T, c Compression) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 2
	opts.Compression = c
	rotatingJournal(t, opts, 30)

	rotated, err := listRotated(opts.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rotated) != 2 {
		t.Fatalf("%d rotated files kept, want 2: %v", len(rotated), journalFiles(t, opts.Path))
	}
	for _, rf := range rotated {
		if !strings.HasSuffix(rf.path(), fmt.Sprintf(".%d%s", rf.n, c.suffix())) {
			t.Errorf("rotated file %s, want it written with %v", rf.path(), c)
		}
	}
	newest := rotated[1].n
	if rotated[0].n != newest-1 || newest < 4 {
		t.Fatalf("kept rotations %d and %d", rotated[0].n, newest)
	}

	// Every expired file is named once, with the Seq range of its records.
	var expired []*classad.ClassAd
	for _, f := range append([]string{rotated[0].path(), rotated[1].path()}, opts.Path) {
		r, err := openRead(f)
		if err != nil {
			t.Fatal(err)
		}
		_ = forEachLine(r, func(line []byte, _ bool) error {
			if ad, ok := parseRecord(line); ok && adString(ad, AttrType) == TypeExpired {
				expired = append(expired, ad)
			}
			return nil
		})
		_ = r.Close()
	}
	// Rotation r opens the file later named r+1 and expires file r-2 there,
	// so the kept files (newest-1, newest and the active one) hold the
	// expiry records of files newest-4 to newest-2.
	if want := min(3, int(newest)-2); len(expired) != want {
		t.Fatalf("%d expiry records in the kept files, want %d", len(expired), want)
	}
	for i, ad := range expired {
		n := newest - 2 - int64(len(expired)-1-i)
		if got, _ := adInt(ad, AttrRotationSeq); got != n {
			t.Errorf("expiry record %d is for rotation %d, want %d", i, got, n)
		}
		if want := fmt.Sprintf("%s.%d%s", filepath.Base(opts.Path), n, c.suffix()); adString(ad, AttrFile) != want {
			t.Errorf("File = %q, want %q", adString(ad, AttrFile), want)
		}
		fs, _ := adInt(ad, AttrFirstSeq)
		ls, _ := adInt(ad, AttrLastSeq)
		if fs <= 0 || ls <= fs {
			t.Errorf("expired Seq range %d-%d", fs, ls)
		}
	}
	rep := Verify(journalFiles(t, opts.Path)...)
	requireOK(t, rep)
}

// The first rotation and expiry are themselves recorded, and an expired
// file's range is the range it held.
func TestExpiryRecordsRange(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 1
	j := mustOpen(t, opts)
	for i := 0; ; i++ {
		j.Record(context.Background(), highEvent(i))
		flush(t, j)
		if j.Stats().RotationSeq == 1 {
			break
		}
	}
	first, last, err := seqRange(opts.Path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		j.Record(context.Background(), highEvent(i))
		flush(t, j)
		if j.Stats().RotationSeq == 2 {
			break
		}
	}
	mustClose(t, j)
	exp := ofType(readLines(t, opts.Path, 0), TypeExpired)
	if len(exp) != 1 {
		t.Fatalf("%d expiry records", len(exp))
	}
	fs, _ := adInt(exp[0], AttrFirstSeq)
	ls, _ := adInt(exp[0], AttrLastSeq)
	if fs != first || ls != last || adString(exp[0], AttrFile) != filepath.Base(opts.Path)+".1" {
		t.Errorf("expired %s, want Seq %d-%d", exp[0], first, last)
	}
	if _, err := os.Stat(opts.Path + ".1"); !os.IsNotExist(err) {
		t.Errorf("expired file still present: %v", err)
	}
}

// Deleting the oldest rotated files leaves a set whose first file names a
// predecessor nothing expired.
func TestVerifyDetectsDeletedOldest(t *testing.T) {
	path := tamperFixture(t)
	for _, n := range []int{1, 2} {
		if err := os.Remove(fmt.Sprintf("%s.%d", path, n)); err != nil {
			t.Fatal(err)
		}
	}
	rep := Verify(journalFiles(t, path)...)
	if kinds := breakKinds(rep); kinds[BreakMissingFile] != 1 {
		t.Errorf("deleting the oldest files found as %v, want one missing_file break", kinds)
	}
}

// Files are classified by name relative to the active file, even when the
// active file's own name ends in a number.
func TestVerifyActiveNamedLikeRotated(t *testing.T) {
	opts := testOptions(t)
	opts.Path += ".1"
	opts.MaxSize = 800
	opts.MaxNum = 100
	rotatingJournal(t, opts, 30)
	files := journalFiles(t, opts.Path)
	if len(files) < 3 {
		t.Fatalf("files %v", files)
	}
	requireOK(t, Verify(files...))
}

// A rotated file listed before it was compressed is read from its .zst or
// .gz.
func TestVerifyReadsCompressedSinceListed(t *testing.T) {
	for _, c := range []Compression{CompressZstd, CompressGzip} {
		t.Run(c.String(), func(t *testing.T) {
			opts := testOptions(t)
			opts.MaxSize = 800
			opts.MaxNum = 100
			opts.Compression = c
			rotatingJournal(t, opts, 30)
			var listed []string
			for _, f := range journalFiles(t, opts.Path) {
				listed = append(listed, strings.TrimSuffix(f, c.suffix()))
			}
			if len(listed) < 3 {
				t.Fatalf("files %v", listed)
			}
			requireOK(t, Verify(listed...))
		})
	}
}

// rateOptions returns test options with the rate settings cfg text gives.
func rateOptions(t *testing.T, settings string) (Options, *clock) {
	t.Helper()
	cfg, err := config.NewFromReader(strings.NewReader("LOG = " + t.TempDir() + "\n" + settings))
	if err != nil {
		t.Fatal(err)
	}
	fromCfg, err := OptionsFromConfig(cfg, "TEST")
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t)
	opts.RateLimit, opts.RateBurst = fromCfg.RateLimit, fromCfg.RateBurst
	clk := newClock()
	opts.Now = clk.Now
	return opts, clk
}

// unauthFailures records n unauthenticated failures from one host for one
// reason and returns how many the journal wrote.
func unauthFailures(t *testing.T, j *Journal, n int) int64 {
	t.Helper()
	before := j.Stats().RateLimited
	for i := 0; i < n; i++ {
		j.Record(context.Background(), cedaraudit.Event{
			Type: cedaraudit.HandshakeFailed, Outcome: cedaraudit.Failure,
			Reason: cedaraudit.ReasonNoData, Stage: cedaraudit.StageCommand,
			Peer: fmt.Sprintf("198.51.100.4:%d", 30000+i),
		})
	}
	return int64(n) - clampInt64(j.Stats().RateLimited-before)
}

// AUDIT_RATE_LIMIT and AUDIT_RATE_BURST set the bucket.
func TestRateLimitFromConfig(t *testing.T) {
	opts, clk := rateOptions(t, "AUDIT_RATE_LIMIT = 2\nAUDIT_RATE_BURST = 4\n")
	j := mustOpen(t, opts)
	if got := unauthFailures(t, j, 10); got != 4 {
		t.Errorf("burst: %d recorded, want 4", got)
	}
	clk.Advance(time.Second)
	if got := unauthFailures(t, j, 10); got != 2 {
		t.Errorf("after 1s at 2/s: %d recorded, want 2", got)
	}
	mustClose(t, j)
	if n := len(ofType(readLines(t, opts.Path, 0), string(cedaraudit.HandshakeFailed))); n != 6 {
		t.Errorf("%d handshake.failed records, want 6", n)
	}
}

// AUDIT_RATE_LIMIT = 0 records every failure.
func TestRateLimitOff(t *testing.T) {
	opts, _ := rateOptions(t, "AUDIT_RATE_LIMIT = 0\nAUDIT_RATE_BURST = 1\n")
	j := mustOpen(t, opts)
	if got := unauthFailures(t, j, 500); got != 500 {
		t.Errorf("%d of 500 recorded with the limit off", got)
	}
	mustClose(t, j)
	lines := readLines(t, opts.Path, 0)
	if n := len(ofType(lines, string(cedaraudit.HandshakeFailed))); n != 500 {
		t.Errorf("%d handshake.failed records, want 500", n)
	}
	if drops := droppedRecords(lines, "rate_limited"); len(drops) != 0 {
		t.Errorf("%d rate_limited records with the limit off", len(drops))
	}
}

// The zero Options still limit, at the defaults.
func TestRateLimitZeroOptionsIsDefault(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	if got := unauthFailures(t, j, DefaultRateBurst+5); got != DefaultRateBurst {
		t.Errorf("%d recorded, want the default burst %d", got, DefaultRateBurst)
	}
	mustClose(t, j)
}
