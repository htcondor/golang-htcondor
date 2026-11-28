package httpserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// gatedProxy forwards TCP connections to upstream (a sinful string). Each
// connection waits for gate to close before it is forwarded, and is
// dropped if that takes longer than wait; a nil gate forwards at once.
// onAccept, when set, runs for every connection accepted.
func gatedProxy(t *testing.T, upstream string, gate <-chan struct{}, wait time.Duration, onAccept func()) string {
	t.Helper()
	up := strings.Trim(upstream, "<>")
	if i := strings.IndexByte(up, '?'); i >= 0 {
		up = up[:i]
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if onAccept != nil {
				onAccept()
			}
			go func() {
				defer func() { _ = c.Close() }()
				if gate != nil {
					select {
					case <-gate:
					case <-time.After(wait):
						return
					}
				}
				u, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", up)
				if err != nil {
					return
				}
				defer func() { _ = u.Close() }()
				go func() { _, _ = io.Copy(u, c) }()
				_, _ = io.Copy(c, u)
			}()
		}
	}()
	return "<" + ln.Addr().String() + ">"
}

// The pool's machines are read alongside the history, not after it. Here
// the schedd answers the history read only once the collector has been
// asked for the machines; a serial read would leave the history waiting
// until the schedd gives up, and the analysis would fail.
func TestUtilizationReadsMachinesAlongsideHistory(t *testing.T) {
	f := throughputFixture(t)
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/utilization", nil)
	f.bearer(t, "carol")(r)
	uq, err := f.s.parseUtilizationQuery(r)
	if err != nil {
		t.Fatal(err)
	}
	// Authentication talks to the schedd itself, so the gate goes in after it.
	c, ok := f.s.utilizationCall(httptest.NewRecorder(), r, uq)
	if !ok {
		t.Fatal("authentication failed")
	}
	asked := make(chan struct{})
	var once sync.Once
	f.s.collector = htcondor.NewCollector(gatedProxy(t, f.schedd.Addr(), nil, 0, func() { once.Do(func() { close(asked) }) }))
	f.s.scheddMu.Lock()
	f.s.schedd = htcondor.NewSchedd("test-schedd", gatedProxy(t, f.schedd.Addr(), asked, 3*time.Second, nil))
	f.s.scheddMu.Unlock()

	resp, timing, err := f.s.computeUtilization(c.ctx, c, uq)
	if err != nil {
		t.Fatalf("analysis failed: %v (a machines read after the history leaves the history read waiting)", err)
	}
	if resp.Overall.ThroughputGain == nil {
		t.Error("no throughput estimate: the machines were not read")
	}
	if timing.rows == 0 {
		t.Error("no history records were read")
	}
}
