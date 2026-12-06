package audit

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// drain reads what a following reader has without waiting.
func drain(t *testing.T, r *Reader) []Line {
	t.Helper()
	var out []Line
	for {
		l, ok, err := r.TryNext()
		if err != nil {
			t.Fatalf("TryNext: %v", err)
		}
		if !ok {
			return out
		}
		out = append(out, l)
	}
}

// checkChain checks that lines are consecutive records whose PrevHash
// links each to the one before.
func checkChain(t *testing.T, lines []Line) {
	t.Helper()
	for i, l := range lines {
		if l.Ad == nil {
			t.Fatalf("line %d is not a record: %q", i, l.Raw)
		}
		if i == 0 {
			continue
		}
		if l.Seq != lines[i-1].Seq+1 {
			t.Fatalf("Seq %d follows %d", l.Seq, lines[i-1].Seq)
		}
		if got, want := adString(l.Ad, AttrPrevHash), hashHex(lines[i-1].Raw); got != want {
			t.Fatalf("Seq %d: PrevHash does not match the line before", l.Seq)
		}
	}
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A following reader waits at the end and receives what is written next.
func TestFollowReceivesNewRecords(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	j.Record(context.Background(), highEvent(0))
	flush(t, j)
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got := drain(t, r)
	if len(got) != 2 {
		t.Fatalf("read %d records before following, want 2", len(got))
	}
	next := make(chan Line, 1)
	errc := make(chan error, 1)
	go func() {
		l, err := r.NextContext(testCtx(t))
		if err != nil {
			errc <- err
			return
		}
		next <- l
	}()
	j.Record(context.Background(), highEvent(1))
	flush(t, j)
	select {
	case l := <-next:
		checkChain(t, append(got, l))
		if adString(l.Ad, AttrPeer) != highEvent(1).Peer {
			t.Errorf("followed record %s", l.Ad)
		}
	case err := <-errc:
		t.Fatal(err)
	}
}

// Following across many rotations, with zstd compression, while the writer
// runs concurrently, yields every record once, in order.
func TestFollowAcrossRotations(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	opts.Compression = CompressZstd
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	const n = 80
	go func() {
		for i := 0; i < n; i++ {
			j.Record(context.Background(), highEvent(i))
			if i%3 == 2 {
				_ = j.Flush(context.Background())
			}
		}
		_ = j.Flush(context.Background())
	}()
	ctx := testCtx(t)
	var lines []Line
	events := 0
	for events < n {
		l, err := r.NextContext(ctx)
		if err != nil {
			t.Fatalf("after %d events: %v", events, err)
		}
		if l.Ad == nil {
			t.Fatalf("%s:%d is not a record: %q", l.File, l.LineNo, l.Raw)
		}
		if want := int64(len(lines)) + 1; l.Seq != want {
			t.Fatalf("read Seq %d from %s:%d, want %d: the reader skipped or repeated a record", l.Seq, l.File, l.LineNo, want)
		}
		lines = append(lines, l)
		if adString(l.Ad, AttrType) == "session.created" {
			events++
		}
	}
	checkChain(t, lines)
	if rot := j.Stats().RotationSeq; rot < 5 {
		t.Fatalf("only %d rotations", rot)
	}
}

// The reader at the end of the active file while the writer is between
// renaming it and starting the next: it finishes the renamed file, finds no
// active file, and picks up the new one once written.
func TestFollowDuringRename(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	renamed := make(chan struct{})
	release := make(chan struct{})
	first := true
	opts.rename = func(oldpath, newpath string) error {
		err := os.Rename(oldpath, newpath)
		if first {
			first = false
			close(renamed)
			<-release
		}
		return err
	}
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	// Runs before Close, which would wait on a held rename.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got := drain(t, r)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; j.Stats().RotationSeq == 0; i++ {
			j.Record(context.Background(), highEvent(i))
			_ = j.Flush(context.Background())
		}
	}()
	<-renamed
	got = append(got, drain(t, r)...)
	last := got[len(got)-1]
	if _, ok := isRotation(last.Ad, PositionEnd); !ok {
		t.Fatalf("reader stopped at %s, want the closing rotation record", last.Ad)
	}
	if _, err := os.Stat(opts.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("active file present mid-rename: %v", err)
	}
	unblock()
	<-done
	l, err := r.NextContext(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := isRotation(l.Ad, PositionStart); !ok {
		t.Fatalf("after the rename read %s, want the opening rotation record", l.Ad)
	}
	checkChain(t, append(got, l))
}

// A file truncated from outside is started over; records already read are
// not returned again.
func TestFollowTruncatedActive(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	j.Record(context.Background(), highEvent(0))
	flush(t, j)
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got := drain(t, r)
	if err := os.Truncate(opts.Path, 0); err != nil {
		t.Fatal(err)
	}
	j.Record(context.Background(), highEvent(1))
	flush(t, j)
	ctx := testCtx(t)
	for got[len(got)-1].Ad == nil || adString(got[len(got)-1].Ad, AttrPeer) != highEvent(1).Peer {
		l, err := r.NextContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if l.Ad == nil {
			t.Fatalf("returned a fragment of the truncated file: %q", l.Raw)
		}
		got = append(got, l)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq != got[i-1].Seq+1 {
			t.Fatalf("Seq %d follows %d", got[i].Seq, got[i-1].Seq)
		}
	}
}

func TestWaitEndsOnClose(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	head := j.Stats().Seq
	errc := make(chan error, 1)
	go func() { errc <- j.Wait(context.Background(), head) }()
	mustClose(t, j)
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Errorf("Wait after Close: %v", err)
	}
}

// OldestSeq is the first record still retained.
func TestOldestSeq(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 2
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	if got := j.Stats().OldestSeq; got != 1 {
		t.Errorf("new journal OldestSeq %d, want 1", got)
	}
	for i := 0; j.Stats().RotationSeq < 5; i++ {
		j.Record(context.Background(), highEvent(i))
		flush(t, j)
	}
	all := readLines(t, opts.Path, 0)
	if got, want := j.Stats().OldestSeq, all[0].Seq; got != want || want <= 1 {
		t.Errorf("OldestSeq %d, first retained record %d", got, want)
	}
}

// Bytes appended from outside make the reader start the file over; the
// records it has read are not returned again.
func TestFollowAppendedActive(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	defer mustClose(t, j)
	j.Record(context.Background(), highEvent(0))
	flush(t, j)
	r, err := j.Follow(1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got := drain(t, r)
	f, err := os.OpenFile(opts.Path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // G304: test file
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("intruder"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	j.Record(context.Background(), highEvent(1))
	flush(t, j)
	ctx := testCtx(t)
	for got[len(got)-1].Ad == nil || adString(got[len(got)-1].Ad, AttrPeer) != highEvent(1).Peer {
		l, err := r.NextContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, l)
	}
	var records []Line
	for _, l := range got {
		if l.Ad != nil {
			records = append(records, l)
		}
	}
	for i := 1; i < len(records); i++ {
		if records[i].Seq != records[i-1].Seq+1 {
			t.Fatalf("Seq %d follows %d", records[i].Seq, records[i-1].Seq)
		}
	}
}

// rotateTwice records events until the journal has rotated twice more.
func rotateTwice(t *testing.T, j *Journal) {
	t.Helper()
	target := j.Stats().RotationSeq + 2
	for i := 0; j.Stats().RotationSeq < target; i++ {
		j.Record(context.Background(), highEvent(i))
		flush(t, j)
	}
}

// readAllFollowing reads until the reader has the journal's head, checking
// that records come once each, in order, from Seq first.
func readAllFollowing(t *testing.T, r *Reader, j *Journal, first int64) {
	t.Helper()
	head := j.Stats().Seq
	ctx := testCtx(t)
	want := first
	for want <= head {
		l, err := r.NextContext(ctx)
		if err != nil {
			t.Fatalf("waiting for Seq %d: %v", want, err)
		}
		if l.Ad == nil {
			continue
		}
		if l.Seq != want {
			t.Fatalf("read Seq %d from %s, want %d", l.Seq, l.File, want)
		}
		want++
	}
}

// The writer rotates between the reader deciding to open the active file
// and opening it, so the reader opens a newer file than the one it meant
// to. It goes back for the files it missed.
func TestFollowOpensActiveAfterRotation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rotated bool // the reader has read a rotated file first
	}{{"first file", false}, {"after a rotated file", true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			opts.MaxSize = 800
			opts.MaxNum = 100
			opts.Compression = CompressZstd
			j := mustOpen(t, opts)
			defer mustClose(t, j)
			if tc.rotated {
				rotateTwice(t, j)
			}
			r, err := j.Follow(1)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			raced := false
			r.beforeOpen = func(path string) {
				if path == opts.Path && !raced {
					raced = true
					rotateTwice(t, j)
				}
			}
			readAllFollowing(t, r, j, 1)
			if !raced {
				t.Fatal("the reader never opened the active file")
			}
		})
	}
}

// A listing taken while a file was being compressed can miss it; the
// reader finds and reads it.
func TestReaderRecoversMissedListing(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	rotatingJournal(t, opts, 30)
	r, err := NewReader(opts.Path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	missing := opts.Path + ".2"
	kept := r.files[:0]
	for _, f := range r.files {
		if f != missing {
			kept = append(kept, f)
		}
	}
	if len(kept) == len(r.files) {
		t.Fatalf("%s not in %v", missing, r.files)
	}
	r.files = kept
	var want int64 = 1
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if l.Seq != want {
			t.Fatalf("read Seq %d from %s, want %d", l.Seq, l.File, want)
		}
		want++
	}
	if last := readLines(t, opts.Path, 0); want != last[len(last)-1].Seq+1 {
		t.Errorf("read through Seq %d of %d", want-1, last[len(last)-1].Seq)
	}
}
