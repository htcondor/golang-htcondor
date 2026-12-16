package sqlite

import (
	"context"
	"testing"
	"time"
)

// TestSealWhileSaveWaits: a user of the shared database seals records inside
// its own transaction. A Save waiting for that transaction's connection must
// not stop it, or each would wait for the other.
func TestSealWhileSaveWaits(t *testing.T) {
	st := openShared(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := st.SharedDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	waiting := st.SharedDB().Stats().WaitCount
	saved := make(chan error, 1)
	go func() { saved <- st.Save(ctx, numbered(1)) }()
	for st.SharedDB().Stats().WaitCount == waiting {
		if ctx.Err() != nil {
			t.Fatal("Save never asked for the connection")
		}
		time.Sleep(time.Millisecond)
	}

	sealed := make(chan error, 1)
	go func() {
		_, err := st.Seal([]byte("record"))
		sealed <- err
	}()
	select {
	case err := <-sealed:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Seal waits for a Save that waits for the caller's transaction")
	}
	if err := tx.Commit(); err != nil {
		t.Error(err)
	}
	if err := <-saved; err != nil {
		t.Errorf("Save: %v", err)
	}
}

// TestSaveKeepsFinishedBatches: a Save that fails part way keeps what it had
// committed, and the next one writes only the rest.
func TestSaveKeepsFinishedBatches(t *testing.T) {
	st := openShared(t)
	ctx := context.Background()
	const n = 2*saveBatch + 500
	recs := numbered(n)
	exec := func(q string) {
		t.Helper()
		if _, err := st.SharedDB().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER refuse BEFORE INSERT ON session WHEN NEW.id = '` + recs[saveBatch+10].ID + `' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	if err := st.Save(ctx, recs); err == nil {
		t.Fatal("Save reported success")
	}
	if got := rows(t, st); got != saveBatch {
		t.Errorf("%d sessions stored by the Save that failed, want %d", got, saveBatch)
	}

	exec(`DROP TRIGGER refuse`)
	before := st.(*store).totalChanges(t)
	if err := st.Save(ctx, recs); err != nil {
		t.Fatal(err)
	}
	if wrote := st.(*store).totalChanges(t) - before; wrote != n-saveBatch {
		t.Errorf("the next Save wrote %d rows, want %d", wrote, n-saveBatch)
	}
	if got := rows(t, st); got != n {
		t.Errorf("%d sessions stored, want %d", got, n)
	}

	// Deletions are batched with the rest.
	if err := st.Save(ctx, recs[:1]); err != nil {
		t.Fatal(err)
	}
	if got := rows(t, st); got != 1 {
		t.Errorf("%d sessions stored after all but one went, want 1", got)
	}
}

// TestSaveSharesTheConnection: whoever is waiting for the connection gets it
// before a large Save is finished.
func TestSaveSharesTheConnection(t *testing.T) {
	const n = 3 * saveBatch
	// Which of two waiters goes first is up to database/sql, so a Save that
	// did not share would pass a round half of the time.
	for range 6 {
		st := openShared(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		conn, err := st.SharedDB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		waitFor := func(waiters int64) {
			t.Helper()
			for st.SharedDB().Stats().WaitCount < waiters {
				if ctx.Err() != nil {
					t.Fatal("no one is waiting for the connection")
				}
				time.Sleep(time.Millisecond)
			}
		}
		base := st.SharedDB().Stats().WaitCount
		saved := make(chan error, 1)
		go func() { saved <- st.Save(ctx, numbered(n)) }()
		waitFor(base + 1)
		seen := make(chan int, 1)
		go func() { seen <- rows(t, st) }()
		waitFor(base + 2)
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-seen; got > saveBatch {
			t.Errorf("another user waited for %d sessions to be saved, want at most %d", got, saveBatch)
		}
		if err := <-saved; err != nil {
			t.Fatal(err)
		}
		cancel()
	}
}
