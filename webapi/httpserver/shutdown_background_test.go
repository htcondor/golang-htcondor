package httpserver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/webhooks"
)

// Stop must not return while a background sweep is still writing to the
// application database.
//
// Stop closes that database, and whoever called Shutdown usually goes on
// to drop the directory it lives in -- a test's t.TempDir(), a replaced
// deployment's state directory. The token-retention sweep issues its
// first round of DELETEs the moment Start launches it, so a sweep that
// nothing waits for can still be writing at that point: CI saw a file
// reappear in the directory holding the SQLite database between
// RemoveAll emptying it and the rmdir, so a test that had already
// passed failed its own teardown with "directory not empty".
//
// The sweep is held inside the database driver rather than timed out of
// the way, so what this asserts is that Stop waits -- not that the
// scheduler happened to run the goroutine first.
func TestStopWaitsForTheTokenRetentionSweep(t *testing.T) {
	blocked := newBlockingDB()
	defer blocked.unblock()

	h := &Handler{
		logger: testLogger(t),
		// The only part of the sweep this handler can reach: enough to
		// put a statement in flight against the application database,
		// which is all the race needs.
		webhooks: webhooks.NewStore(blocked.db, nil),
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancelFunc = cancel
	h.startTokenRetention(ctx)

	select {
	case <-blocked.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the retention sweep never reached the database")
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		// No deadline: Stop bounds its own wait by this context, and a
		// deadline here would let the test pass by timing out.
		_ = h.Stop(context.Background())
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned while the retention sweep was still writing to the application database; " +
			"Shutdown closes that database and its caller removes the directory it lives in")
	case <-time.After(250 * time.Millisecond):
	}

	blocked.unblock()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop never returned once the sweep had finished")
	}
}

// blockingDB is a *sql.DB whose statements block until released, so a
// background goroutine can be held in the middle of a write. One value
// plays every part the pool needs: connector, driver and connection.
type blockingDB struct {
	db      *sql.DB
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	enter   sync.Once
}

func newBlockingDB() *blockingDB {
	b := &blockingDB{entered: make(chan struct{}), release: make(chan struct{})}
	b.db = sql.OpenDB(b)
	return b
}

// unblock releases every statement waiting in the driver. Safe to call
// more than once.
func (b *blockingDB) unblock() { b.once.Do(func() { close(b.release) }) }

func (b *blockingDB) Connect(context.Context) (driver.Conn, error) { return b, nil }

func (b *blockingDB) Driver() driver.Driver { return b }

func (b *blockingDB) Open(string) (driver.Conn, error) { return b, nil }

// ExecContext deliberately ignores ctx: cancelling the handler's context
// is what Stop does, and a driver that gave up on it would close the
// window this test is about -- a statement already in flight when the
// shutdown began.
func (b *blockingDB) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	b.enter.Do(func() { close(b.entered) })
	<-b.release
	return driver.RowsAffected(0), nil
}

func (b *blockingDB) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("blockingDB: Prepare is not used by this test")
}

func (b *blockingDB) Close() error { return nil }

func (b *blockingDB) Begin() (driver.Tx, error) {
	return nil, errors.New("blockingDB: Begin is not used by this test")
}
