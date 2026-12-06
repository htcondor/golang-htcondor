package audit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
)

// newestRotated returns the highest rotated file number.
func newestRotated(t *testing.T, path string) int64 {
	t.Helper()
	rotated, err := listRotated(path)
	if err != nil || len(rotated) == 0 {
		t.Fatalf("no rotated files: %v", err)
	}
	return rotated[len(rotated)-1].n
}

// endRotations returns the RotationSeq of every closing rotation record.
func endRotations(lines []Line) []int64 {
	var out []int64
	for _, ad := range ofType(lines, TypeRotated) {
		if adString(ad, AttrPosition) == PositionEnd {
			r, _ := adInt(ad, AttrRotationSeq)
			out = append(out, r)
		}
	}
	return out
}

func requireUnique(t *testing.T, rs []int64) {
	t.Helper()
	seen := map[int64]bool{}
	for _, r := range rs {
		if seen[r] {
			t.Fatalf("RotationSeq %d used twice: %v", r, rs)
		}
		seen[r] = true
	}
}

// A crash after the closing rotation record is synced but before the rename
// leaves the closed file active. Opening completes the rotation.
func TestRecoverCompletesRotation(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	rotatingJournal(t, opts, 30)
	n := newestRotated(t, opts.Path)
	// The state just before the rename of rotation n.
	if err := os.Rename(fmt.Sprintf("%s.%d", opts.Path, n), opts.Path); err != nil {
		t.Fatal(err)
	}
	rotatingJournal(t, opts, 30)

	if _, err := os.Stat(fmt.Sprintf("%s.%d", opts.Path, n)); err != nil {
		t.Errorf("rotation %d not completed: %v", n, err)
	}
	requireOK(t, Verify(journalFiles(t, opts.Path)...))
	requireUnique(t, endRotations(readLines(t, opts.Path, 0)))
}

// A crash after the rename but before the new file's first record: opening
// starts the new file as the rotation would have.
func TestRecoverStartsRenamedFile(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	rotatingJournal(t, opts, 30)
	n := newestRotated(t, opts.Path)
	if err := os.Remove(opts.Path); err != nil {
		t.Fatal(err)
	}
	j := mustOpen(t, opts)
	mustClose(t, j)
	lines := readLines(t, opts.Path, 0)
	first := lines[len(lines)-1].Ad
	if r, ok := isRotation(first, PositionStart); !ok || r != n {
		t.Fatalf("active file starts with %s, want the opening record of rotation %d", first, n)
	}
	requireOK(t, Verify(journalFiles(t, opts.Path)...))
}

// A failed rename leaves the file active but uses up its RotationSeq.
func TestRenameFailureDoesNotReuseRotationSeq(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	var once sync.Once
	opts.rename = func(oldpath, newpath string) error {
		var err error
		once.Do(func() { err = errors.New("injected rename failure") })
		if err != nil {
			return err
		}
		return os.Rename(oldpath, newpath)
	}
	j := mustOpen(t, opts)
	failures := 0
	for i := 0; i < 40; i++ {
		j.Record(context.Background(), highEvent(i))
		if err := j.Flush(context.Background()); err != nil {
			failures++
		}
	}
	mustClose(t, j)
	if failures != 1 {
		t.Errorf("%d flushes failed, want the one with the failed rename", failures)
	}
	ends := endRotations(readLines(t, opts.Path, 0))
	if len(ends) < 3 {
		t.Fatalf("%d rotations", len(ends))
	}
	requireUnique(t, ends)
}

func TestStaleCompressionTempRemoved(t *testing.T) {
	opts := testOptions(t)
	tmp := opts.Path + ".3.gz.tmp"
	writeFile(t, tmp, []byte("partial"))
	j := mustOpen(t, opts)
	mustClose(t, j)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("%s survived Open: %v", tmp, err)
	}
}

// failWrite makes the first write whose buffer contains marker write only
// keep bytes past the marker's line start, then fail with ENOSPC.
func failWrite(marker string, keep func(b []byte, at int) int) func(*os.File, []byte) (int, error) {
	var mu sync.Mutex
	done := false
	return func(f *os.File, b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		at := bytes.Index(b, []byte(marker))
		if done || at < 0 {
			return f.Write(b)
		}
		done = true
		lineStart := bytes.LastIndexByte(b[:at], '\n') + 1
		n, err := f.Write(b[:keep(b, lineStart)])
		if err != nil {
			return n, err
		}
		return n, syscall.ENOSPC
	}
}

func lostCounts(t *testing.T, lines []Line) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, ad := range droppedRecords(lines, "write_error") {
		for k, v := range droppedCounts(t, ad, AttrPriority) {
			out[k] += v
		}
	}
	return out
}

// A write that fails part way loses the records it did not complete. The
// chain continues from the last record in the file, the discontinuity names
// the lost Seq range, the lost events are counted, and the drop counts the
// lost records carried are written later.
func TestWriteErrorLosesOnlyUnwritten(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keep      func(b []byte, at int) int
		dropsLost bool
	}{
		// The drop record and part of the first event's line are written.
		{"mid-line", func(_ []byte, at int) int { return at + 10 }, false},
		// Nothing of the batch is written, the drop record included.
		{"nothing", func([]byte, int) int { return 0 }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			opts.QueueSize = 4
			opts.writeFile = failWrite(highEvent(0).Peer, tc.keep)
			j, g := blockedJournal(t, opts)
			ctx := context.Background()
			for i := 0; i < 6; i++ {
				j.Record(ctx, highEvent(i)) // 2 dropped: queue_full
			}
			g.open()
			if err := j.Flush(ctx); err == nil {
				t.Error("Flush reported no error")
			}
			flush(t, j)
			stats := j.Stats()
			mustClose(t, j)

			lines := readLines(t, opts.Path, 0)
			rep := Verify(opts.Path)
			requireOK(t, rep)
			discs := ofType(lines, TypeDiscontinuity)
			d := discs[len(discs)-1]
			if adString(d, AttrFound) != FoundWriteError {
				t.Fatalf("last discontinuity %s", d)
			}
			lf, _ := adInt(d, AttrLostFirstSeq)
			ll, _ := adInt(d, AttrLostLastSeq)
			if lf == 0 || ll < lf {
				t.Errorf("discontinuity names lost Seq %d-%d", lf, ll)
			}
			for _, l := range lines {
				if l.Seq >= lf && l.Seq <= ll {
					t.Errorf("Seq %d is both lost and written", l.Seq)
				}
			}
			written := len(ofType(lines, "session.created")) - 1 // less the primer
			lost := lostCounts(t, lines)["session.created/high"]
			if written+int(lost) != 4 || lost != 4 || stats.Lost["session.created/high"] != 4 {
				t.Errorf("%d events written and %d counted lost (stats %v), want 0 and 4", written, lost, stats.Lost)
			}
			queueFull := droppedRecords(lines, "queue_full")
			if len(queueFull) != 1 {
				t.Fatalf("%d queue_full records, want 1", len(queueFull))
			}
			if c := droppedCounts(t, queueFull[0], AttrPriority); c["session.created/high"] != 2 {
				t.Errorf("queue_full counts %v", c)
			}
			qfSeq, _ := adInt(queueFull[0], AttrSeq)
			if rewritten := qfSeq > ll; rewritten != tc.dropsLost {
				t.Errorf("queue_full record at Seq %d, lost range %d-%d: rewritten %v, want %v", qfSeq, lf, ll, rewritten, tc.dropsLost)
			}
		})
	}
}

// A failed rotation does not discard the rest of the batch.
func TestRotationErrorContinuesBatch(t *testing.T) {
	opts := testOptions(t)
	opts.MaxSize = 800
	opts.MaxNum = 100
	opts.writeFile = failWrite(`Position = "end"`, func([]byte, int) int { return 0 })
	j := mustOpen(t, opts)
	const n = 30
	for i := 0; i < n; i++ {
		j.Record(context.Background(), highEvent(i))
	}
	_ = j.Flush(context.Background())
	flush(t, j)
	stats := j.Stats()
	mustClose(t, j)

	lines := readLines(t, opts.Path, 0)
	requireOK(t, Verify(journalFiles(t, opts.Path)...))
	written := len(ofType(lines, "session.created"))
	lost := lostCounts(t, lines)["session.created/high"]
	if written+int(lost) != n || lost == 0 || clampInt64(stats.Lost["session.created/high"]) != lost {
		t.Errorf("%d written, %d counted lost (stats %v), want %d in all", written, lost, stats.Lost, n)
	}
	// Events after the failed rotation are in the file.
	got := peers(ofType(lines, "session.created"))
	if got[len(got)-1] != highEvent(n-1).Peer {
		t.Errorf("last event written is from %s", got[len(got)-1])
	}
	requireUnique(t, endRotations(lines))
}
