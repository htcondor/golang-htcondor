package dbmirror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/cedar/stream"
)

// rejectedConn is a connection on which the mirror rejected the resumed
// CEDAR session, as cedar reports it: the first read after a write fails
// with stream.ErrResumedSessionRejected. With onWrite the write itself
// fails that way instead, as it does when the mirror has already closed.
type rejectedConn struct {
	onWrite bool
	cause   error // what the failure wraps; io.EOF when nil

	once    sync.Once
	written chan struct{}
	closed  chan struct{}
	writes  atomic.Int32
}

func newRejectedConn() *rejectedConn {
	return &rejectedConn{written: make(chan struct{}), closed: make(chan struct{})}
}

func (c *rejectedConn) err() error {
	cause := c.cause
	if cause == nil {
		cause = io.EOF
	}
	return fmt.Errorf("%w: %w", stream.ErrResumedSessionRejected, cause)
}

func (c *rejectedConn) WriteMsg([]byte) error {
	c.writes.Add(1)
	if c.onWrite {
		return c.err()
	}
	c.once.Do(func() { close(c.written) })
	return nil
}

func (c *rejectedConn) ReadMsg() ([]byte, error) {
	select {
	case <-c.written:
		return nil, c.err()
	case <-c.closed:
		return nil, io.ErrClosedPipe
	}
}

func (c *rejectedConn) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}

// plainFailure fails its first read after a write with an ordinary
// transport error, wrapping nothing cedar would retry.
type plainFailure struct{ *rejectedConn }

func (c plainFailure) ReadMsg() ([]byte, error) {
	select {
	case <-c.written:
		return nil, io.EOF
	case <-c.closed:
		return nil, io.ErrClosedPipe
	}
}

// firstDials makes l's first dials return conns, in order, and every later
// dial reach m.
func firstDials(l *Locator, m *fakeMirror, conns ...dbrpc.MsgConn) {
	var n atomic.Int32
	l.dialHook = func(ctx, connCtx context.Context, address, token string) (dbrpc.MsgConn, map[string]string, error) {
		if i := int(n.Add(1)) - 1; i < len(conns) {
			return conns[i], dbrpc.ServerSessionAttrs(), nil
		}
		return m.dial(ctx, connCtx, address, token)
	}
}

func TestRejectedSessionIsRedialledAndTheRequestSentAgain(t *testing.T) {
	for _, onWrite := range []bool{false, true} {
		name := "rejected on read"
		if onWrite {
			name = "rejected on write"
		}
		t.Run(name, func(t *testing.T) {
			m := newFakeMirror(t)
			l := pooledLocator(t, m)
			bad := newRejectedConn()
			bad.onWrite = onWrite
			firstDials(l, m, bad)
			ctx := testDeadline(t)

			first := read(ctx, t, l)
			m.servedNth(t, 1)
			if n := m.dials.Load(); n != 1 {
				t.Errorf("the mirror was dialled %d times, want 1 (the redial)", n)
			}
			select {
			case <-bad.closed:
			default:
				t.Error("the rejected connection was not closed")
			}
			s := l.ConnStats()
			if s.Dialed != 2 || s.Redialed != 1 {
				t.Errorf("stats = %+v, want 2 dials, 1 of them a redial", s)
			}

			// The replacement is an ordinary pooled connection.
			if c := read(ctx, t, l); c != first {
				t.Error("the redialled connection was not reused")
			}
			if s := l.ConnStats(); s.Dialed != 2 || s.Reused != 1 || s.Discarded[DiscardBroken] != 0 {
				t.Errorf("stats = %+v, want 2 dials, 1 reuse, nothing broken", s)
			}
		})
	}
}

// A stream that has not answered yet is sent again whole: every frame
// written before the rejection is replayed, in order.
func TestRejectedSessionReplaysAStream(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	firstDials(l, m, newRejectedConn())
	ctx := testDeadline(t)

	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer closer()
	var rows int
	if err := c.QueryTableStream(ctx, "jobs", "true", 10, func(string) bool { rows++; return true }); err != nil {
		t.Fatalf("stream after a rejected session: %v", err)
	}
	if s := l.ConnStats(); s.Redialed != 1 {
		t.Errorf("redials = %d, want 1", s.Redialed)
	}
}

func TestOnlyARejectedSessionIsRedialled(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	firstDials(l, m, plainFailure{newRejectedConn()})
	ctx := testDeadline(t)

	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.QueryTable(ctx, "jobs", "true", 10)
	closer()
	if err == nil {
		t.Fatal("a query on a broken connection succeeded")
	}
	if s := l.ConnStats(); s.Dialed != 1 || s.Redialed != 0 || s.Discarded[DiscardBroken] != 1 {
		t.Errorf("stats = %+v, want 1 dial, no redial, 1 broken", s)
	}
}

func TestRejectedSessionIsRedialledOnce(t *testing.T) {
	m := newFakeMirror(t)
	l := pooledLocator(t, m)
	second := newRejectedConn()
	firstDials(l, m, newRejectedConn(), second)
	ctx := testDeadline(t)

	c, closer, _, err := l.Client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.QueryTable(ctx, "jobs", "true", 10)
	closer()
	if err == nil {
		t.Fatal("a query on a second rejected session succeeded")
	}
	if n := second.writes.Load(); n != 1 {
		t.Errorf("the redialled connection got %d writes, want 1 (the replay)", n)
	}
	if s := l.ConnStats(); s.Dialed != 2 || s.Redialed != 1 || s.Discarded[DiscardBroken] != 1 {
		t.Errorf("stats = %+v, want 2 dials, 1 redial, 1 broken", s)
	}
	if n := m.dials.Load(); n != 0 {
		t.Errorf("the mirror was dialled %d times, want 0", n)
	}
	// The next request dials afresh.
	read(ctx, t, l)
}

// Closing a connection whose redial is still dialling ends the redial
// instead of waiting for it.
func TestCloseCancelsARedial(t *testing.T) {
	redialing := make(chan struct{})
	rc := newRedialConn(context.Background(), newRejectedConn(), func(ctx context.Context) (dbrpc.MsgConn, error) {
		close(redialing)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	readErr := make(chan error, 1)
	go func() {
		_, err := rc.ReadMsg()
		readErr <- err
	}()
	if err := rc.WriteMsg([]byte("request")); err != nil {
		t.Fatal(err)
	}
	<-redialing

	closed := make(chan struct{})
	go func() { _ = rc.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the redial")
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, stream.ErrResumedSessionRejected) || !errors.Is(err, context.Canceled) {
			t.Errorf("read err = %v, want the rejection and the cancelled redial", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read never returned")
	}
}

// testDeadline is a context that ends well within the test timeout, so a
// request the redial loses fails instead of hanging.
func testDeadline(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}
