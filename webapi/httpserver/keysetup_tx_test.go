package httpserver

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb/seal"
)

// twoProcessDB opens one fresh, migrated database file through two
// independent pools, the way two server processes would see it.
func twoProcessDB(t *testing.T) (a, b *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.db")
	a = newTestDB(t, path)
	b, err := appdb.Open(path)
	if err != nil {
		t.Fatalf("second appdb.Open: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

// holdAfterRead installs keySetupReadHook as a rendezvous: each setup
// that has read the stored rows waits until the other has read them too,
// or until patience runs out.
//
// Without a transaction both setups read an empty table, meet here, and
// then both generate -- every time, not just when the scheduler happens
// to interleave them. With the transaction the second setup is still
// waiting on BEGIN while the first sits here, so the first gives up
// waiting, commits, and the second reads its rows.
func holdAfterRead(t *testing.T, patience time.Duration) {
	t.Helper()
	var arrived atomic.Int32
	both := make(chan struct{})
	keySetupReadHook = func(string) {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(patience):
		}
	}
	t.Cleanup(func() { keySetupReadHook = nil })
}

// together runs a and b at the same moment and waits for both.
func together(a, b func()) {
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	for _, f := range []func(){a, b} {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			f()
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
}

const concurrentStartRounds = 3

// Two servers starting together on a fresh database end up with one DB
// KEK between them, wrapped once per signing key.
func TestSetupSealerConcurrentFirstStart(t *testing.T) {
	for round := range concurrentStartRounds {
		dbA, dbB := twoProcessDB(t)
		holdAfterRead(t, 300*time.Millisecond)
		keys := []crypt.KEK{testSigningKey(t, "POOL")}

		var sA, sB *seal.Sealer
		var errA, errB error
		together(
			func() { sA, _, errA = setupSealer(context.Background(), dbA, "", keys, nil) },
			func() { sB, _, errB = setupSealer(context.Background(), dbB, "", keys, nil) },
		)
		if errA != nil || errB != nil {
			t.Fatalf("round %d: setupSealer errors: %v / %v", round, errA, errB)
		}
		if sA == nil || sB == nil {
			t.Fatalf("round %d: a start produced no sealer", round)
		}
		if n := countWraps(t, dbA); n != len(keys) {
			t.Errorf("round %d: db_kek_wraps has %d rows, want %d (one per key)", round, n, len(keys))
		}
		for _, pair := range [][2]*seal.Sealer{{sA, sB}, {sB, sA}} {
			data, dek, err := pair[0].Seal([]byte("cross-check"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pair[1].Open(data, dek); err != nil {
				t.Fatalf("round %d: the two starts hold different KEKs: %v", round, err)
			}
		}
		keySetupReadHook = nil
	}
}

// The same for the application master key.
func TestOpenOrCreateMasterConcurrentFirstStart(t *testing.T) {
	for round := range concurrentStartRounds {
		dbA, dbB := twoProcessDB(t)
		holdAfterRead(t, 300*time.Millisecond)
		keks := []crypt.KEK{testSigningKey(t, "POOL")}

		var mA, mB []byte
		var errA, errB error
		together(
			func() { mA, errA = openOrCreateMaster(context.Background(), dbA, keks) },
			func() { mB, errB = openOrCreateMaster(context.Background(), dbB, keks) },
		)
		if errA != nil || errB != nil {
			t.Fatalf("round %d: openOrCreateMaster errors: %v / %v", round, errA, errB)
		}
		if len(mA) == 0 || !bytes.Equal(mA, mB) {
			t.Fatalf("round %d: the two starts hold different masters", round)
		}
		var n int
		if err := dbA.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM master_keys`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != len(keks) {
			t.Errorf("round %d: master_keys has %d rows, want %d", round, n, len(keks))
		}
		// And what is stored is what both are using.
		rows, err := loadMasterKeyRows(context.Background(), dbB)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := crypt.OpenMaster(rows, keks)
		if err != nil || !bytes.Equal(stored, mA) {
			t.Fatalf("round %d: the stored master is not the one in use (err=%v)", round, err)
		}
		keySetupReadHook = nil
	}
}
