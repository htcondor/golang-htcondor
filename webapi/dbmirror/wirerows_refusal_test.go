package dbmirror

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/db"
	"github.com/PelicanPlatform/classad/dbrpc"
)

// droppingConn is a client transport whose peer reads one request and drops
// the connection, as a mirror refusing the request or shutting down does.
// The write returns only once the drop has had time to reach the client's
// read loop, which is the ordering that read as an empty result.
type droppingConn struct {
	once   sync.Once
	closed chan struct{}
}

func newDroppingConn() *droppingConn { return &droppingConn{closed: make(chan struct{})} }

func (d *droppingConn) WriteMsg([]byte) error {
	select {
	case <-d.closed:
		return io.ErrClosedPipe
	default:
	}
	d.drop()
	time.Sleep(20 * time.Millisecond)
	return nil
}

func (d *droppingConn) ReadMsg() ([]byte, error) {
	<-d.closed
	return nil, io.EOF
}

func (d *droppingConn) Close() error { d.drop(); return nil }
func (d *droppingConn) drop()        { d.once.Do(func() { close(d.closed) }) }

// A mirror that drops the connection on a wire-row read must not produce an
// empty list: the caller has to see an error so it can report it or ask the
// schedd.
func TestStreamEvaluatedWireDroppedIsAnError(t *testing.T) {
	cl := dbrpc.NewClient(newDroppingConn(), clientOptions(dbrpc.ServerSessionAttrs())...)
	defer func() { _ = cl.Close() }()
	if !cl.SupportsNewer(dbrpc.FeatRawWireRefs) {
		t.Fatal("test client does not offer the wire-row read; the test would prove nothing")
	}
	rows := 0
	err := StreamEvaluatedWire(context.Background(), cl, "history", "true", []string{"Owner"}, 10, func([]byte) bool {
		rows++
		return true
	})
	if err == nil {
		t.Fatalf("dropped connection read as %d rows and no error", rows)
	}
	if !errors.Is(err, dbrpc.ErrConnClosed) {
		t.Fatalf("err = %v, want one wrapping dbrpc.ErrConnClosed", err)
	}
}

// An empty answer from a live mirror is still an empty answer.
func TestStreamEvaluatedWireEmptyIsNotAnError(t *testing.T) {
	cat, err := db.OpenCatalog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.CreateArchiveTable("history", db.ArchiveConfig{}); err != nil {
		t.Fatal(err)
	}
	srv := dbrpc.NewServerCatalog(cat)
	t.Cleanup(func() { srv.Close(); _ = cat.Close() })
	c, s := net.Pipe()
	go func() { _ = srv.ServeConnOpts(dbrpc.NewStreamConn(s), dbrpc.ServeOptions{}) }()
	cl := dbrpc.NewClient(dbrpc.NewStreamConn(c), clientOptions(dbrpc.ServerSessionAttrs())...)
	defer func() { _ = cl.Close() }()

	rows := 0
	err = StreamEvaluatedWire(context.Background(), cl, "history", "Owner == \"nobody\"", []string{"Owner"}, 10, func([]byte) bool {
		rows++
		return true
	})
	if err != nil || rows != 0 {
		t.Fatalf("empty history returned %d rows, err %v; want 0 and nil", rows, err)
	}
}

// ConfirmEmptyStream passes through errors and non-empty results untouched.
func TestConfirmEmptyStreamPassesThrough(t *testing.T) {
	cl := dbrpc.NewClient(newDroppingConn())
	defer func() { _ = cl.Close() }()
	want := errors.New("server said no")
	if got := ConfirmEmptyStream(context.Background(), cl, 0, want); !errors.Is(got, want) {
		t.Fatalf("an error became %v", got)
	}
	if got := ConfirmEmptyStream(context.Background(), cl, 3, nil); got != nil {
		t.Fatalf("a non-empty result became %v", got)
	}
}
