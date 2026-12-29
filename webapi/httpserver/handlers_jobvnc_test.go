package httpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/gorilla/websocket"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
)

// vncTestQueue is the queue the /vnc tests read, as ads the
// constraint is evaluated against the way the schedd would.
var vncTestQueue = []string{
	`[ ClusterId = 12; ProcId = 0; Owner = "alice"; JobStatus = 2; JobUniverse = 5; VNCSocket = "vnc.sock" ]`,
	`[ ClusterId = 13; ProcId = 0; Owner = "alice"; JobStatus = 2; JobUniverse = 5 ]`,
	`[ ClusterId = 14; ProcId = 0; Owner = "bob";   JobStatus = 2; JobUniverse = 5; VNCSocket = "vnc.sock" ]`,
	`[ ClusterId = 15; ProcId = 0; Owner = "alice"; JobStatus = 1; JobUniverse = 5; VNCSocket = "vnc.sock" ]`,
	`[ ClusterId = 16; ProcId = 0; Owner = "alice"; JobStatus = 2; JobUniverse = 5; VNCSocket = "../vnc.sock" ]`,
	`[ ClusterId = 17; ProcId = 0; Owner = "alice"; JobStatus = 2; JobUniverse = 7; VNCSocket = "vnc.sock" ]`,
	`[ ClusterId = 18; ProcId = 0; Owner = "alice"; JobStatus = 2; JobUniverse = 5; VNCSocket = 5 ]`,
}

type vncTestEnv struct {
	h          *Handler
	dir        string
	transports atomic.Int32

	mu sync.Mutex
	// opened is every transport the cache opened, in order.
	opened []*unixJobConn
}

// firstTransport returns the first transport the cache opened.
func (e *vncTestEnv) firstTransport(t *testing.T) *unixJobConn {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.opened) == 0 {
		t.Fatal("no transport was opened")
	}
	return e.opened[0]
}

// newVNCTestHandler serves vncTestQueue, and reaches a job's sandbox
// as a real local directory whose Unix sockets stand in for the job's.
func newVNCTestHandler(t *testing.T) *vncTestEnv {
	t.Helper()
	// Short: a socket path must fit in sun_path, which t.TempDir on
	// macOS does not promise.
	dir, err := os.MkdirTemp("/tmp", "vnc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatalf("logging.New: %v", err)
	}
	env := &vncTestEnv{dir: dir}
	ads := make([]*classad.ClassAd, 0, len(vncTestQueue))
	for _, src := range vncTestQueue {
		ad, err := classad.Parse(src)
		if err != nil {
			t.Fatalf("Parse(%q): %v", src, err)
		}
		ads = append(ads, ad)
	}
	env.h = &Handler{
		logger:                   logger,
		tokenCache:               NewTokenCache(),
		userHeader:               "X-Test-User",
		userHeaderUnsafeAllowAll: true,
		signingKeyPath:           writeSigningKey(t),
		trustDomain:              "test.htcondor.org",
		uidDomain:                "test.htcondor.org",
		jobQueryOverride: func(_ context.Context, constraint string, _ *htcondor.QueryOptions) ([]*classad.ClassAd, error) {
			var out []*classad.ClassAd
			for _, ad := range ads {
				if evalConstraint(t, constraint, ad) {
					out = append(out, ad)
				}
			}
			return out, nil
		},
	}
	cache, err := jobssh.NewCache(jobssh.Options{
		Dial: func(context.Context, jobssh.Key) (jobssh.Conn, error) {
			env.transports.Add(1)
			conn := &unixJobConn{dir: dir, done: make(chan struct{})}
			env.mu.Lock()
			env.opened = append(env.opened, conn)
			env.mu.Unlock()
			return conn, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	env.h.jobSSHCache = cache
	t.Cleanup(env.h.closeJobSSHCache)
	return env
}

// serveRFB runs a raw RFB server on dir/vnc.sock that greets and then
// echoes what it is sent.
func serveRFB(t *testing.T, dir string) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", dir+"/vnc.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.WriteString(c, "RFB 003.008\n")
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

func (e *vncTestEnv) get(t *testing.T, user, job string) (int, jobVNCResponse, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs/"+job+"/vnc", nil)
	r.Header.Set("X-Test-User", user)
	w := httptest.NewRecorder()
	e.h.handleJobByID(w, r)
	var resp jobVNCResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("body %q: %v", w.Body.String(), err)
		}
	}
	return w.Code, resp, w.Body.String()
}

func TestJobVNCStates(t *testing.T) {
	e := newVNCTestHandler(t)

	// Nothing declared: answered from the ad, with no transport opened.
	code, resp, body := e.get(t, "alice", "13.0")
	if code != http.StatusOK || resp.Declared || resp.State != "" {
		t.Fatalf("undeclared: %d %s", code, body)
	}
	if !strings.Contains(body, `"declared":false`) {
		t.Errorf("undeclared body %s does not say declared false", body)
	}

	for _, job := range []string{"15.0", "17.0"} {
		code, resp, body = e.get(t, "alice", job)
		if code != http.StatusOK || !resp.Declared || resp.State != jobVNCNotRunning {
			t.Errorf("%s: %d %s, want not_running", job, code, body)
		}
	}
	for _, job := range []string{"16.0", "18.0"} {
		code, resp, body = e.get(t, "alice", job)
		if code != http.StatusOK || resp.State != jobVNCInvalid || resp.Detail == "" {
			t.Errorf("%s: %d %s, want invalid with a reason", job, code, body)
		}
	}
	if n := e.transports.Load(); n != 0 {
		t.Fatalf("%d transports opened for jobs with nothing to reach", n)
	}

	// Declared and running, nothing listening yet.
	code, resp, body = e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCWaiting || resp.Detail == "" {
		t.Fatalf("no socket: %d %s, want waiting", code, body)
	}

	serveRFB(t, e.dir)
	code, resp, body = e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCReady || resp.Protocol != "rfb" {
		t.Fatalf("raw RFB: %d %s, want ready rfb", code, body)
	}
	if want := "/api/v1/jobs/12.0/proxy/rfb/vnc.sock"; resp.URL != want {
		t.Errorf("url = %q, want %q", resp.URL, want)
	}
}

func TestJobVNCWebSocketServer(t *testing.T) {
	e := newVNCTestHandler(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", e.dir+"/vnc.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Origin") == "" {
				http.Error(w, "no origin", http.StatusForbidden)
				return
			}
			if c, err := up.Upgrade(w, r, nil); err == nil {
				_ = c.Close()
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	code, resp, body := e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCReady || resp.Protocol != "websocket" {
		t.Fatalf("%d %s, want ready websocket", code, body)
	}
	if want := "/api/v1/jobs/12.0/proxy/unix/vnc.sock/websockify"; resp.URL != want {
		t.Errorf("url = %q, want %q", resp.URL, want)
	}
}

// Another user's job is not found, whatever it declares, and nothing
// is dialled for it.
func TestJobVNCIsOwnerScoped(t *testing.T) {
	e := newVNCTestHandler(t)
	serveRFB(t, e.dir)
	code, _, body := e.get(t, "alice", "14.0")
	if code != http.StatusNotFound {
		t.Errorf("alice reading bob's job: %d %s, want 404", code, body)
	}
	if n := e.transports.Load(); n != 0 {
		t.Errorf("%d transports opened for somebody else's job", n)
	}
	code, resp, body := e.get(t, "bob", "14.0")
	if code != http.StatusOK || resp.State != jobVNCReady {
		t.Errorf("bob reading his own job: %d %s, want ready", code, body)
	}
}

func TestJobVNCMethodNotAllowed(t *testing.T) {
	e := newVNCTestHandler(t)
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/jobs/12.0/vnc", nil)
	r.Header.Set("X-Test-User", "alice")
	w := httptest.NewRecorder()
	e.h.handleJobByID(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", w.Code)
	}
}

// The bridge route: the proxy's Origin rule, then bytes both ways
// between the browser's WebSocket and the raw socket.
func TestRFBBridgeRoute(t *testing.T) {
	e := newVNCTestHandler(t)
	serveRFB(t, e.dir)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	defer front.Close()
	url := "ws" + strings.TrimPrefix(front.URL, "http") + "/api/v1/jobs/12.0/proxy/rfb/vnc.sock"

	dial := func(origin string) (*websocket.Conn, int) {
		hdr := http.Header{}
		if origin != "" {
			hdr.Set("Origin", origin)
		}
		d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: []string{"binary"}}
		ws, resp, err := d.Dial(url, hdr)
		if resp == nil {
			t.Fatalf("no response: %v", err)
		}
		_ = resp.Body.Close()
		return ws, resp.StatusCode
	}

	if ws, code := dial("https://evil.example"); code != http.StatusForbidden {
		if ws != nil {
			_ = ws.Close()
		}
		t.Fatalf("cross-site: %d, want 403", code)
	}

	ws, code := dial(front.URL)
	if code != http.StatusSwitchingProtocols {
		t.Fatalf("same-site: %d, want 101", code)
	}
	defer func() { _ = ws.Close() }()
	if ws.Subprotocol() != "binary" {
		t.Errorf("subprotocol %q, want binary", ws.Subprotocol())
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := readAtLeast(t, ws, len("RFB 003.008\n"))
	if got != "RFB 003.008\n" {
		t.Fatalf("greeting %q", got)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("\x01hello")); err != nil {
		t.Fatal(err)
	}
	if got := readAtLeast(t, ws, 6); got != "\x01hello" {
		t.Fatalf("echo %q", got)
	}
}

func readAtLeast(t *testing.T, ws *websocket.Conn, n int) string {
	t.Helper()
	var b []byte
	for len(b) < n {
		_, msg, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		b = append(b, msg...)
	}
	return string(b)
}

func TestRFBBridgeRefusals(t *testing.T) {
	e := newVNCTestHandler(t)
	for _, tc := range []struct {
		path string
		ws   bool
		want int
	}{
		{"/api/v1/jobs/12.0/proxy/rfb/vnc.sock", false, http.StatusBadRequest},  // not an upgrade
		{"/api/v1/jobs/12.0/proxy/rfb/..", true, http.StatusBadRequest},         // not a bare name
		{"/api/v1/jobs/12.0/proxy/rfb/", true, http.StatusBadRequest},           // no name
		{"/api/v1/jobs/12.0/proxy/rfb/vnc.sock/x", true, http.StatusBadRequest}, // trailing path
		{"/api/v1/jobs/12.0/proxy/rfb/vnc.sock", true, http.StatusBadGateway},   // nothing listening
	} {
		t.Run(fmt.Sprintf("%s ws=%v", tc.path, tc.ws), func(t *testing.T) {
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, tc.path, nil)
			r.Header.Set("X-Test-User", "alice")
			if tc.ws {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
				r.Header.Set("Sec-WebSocket-Version", "13")
				r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			}
			w := httptest.NewRecorder()
			e.h.handleJobByID(w, r)
			if w.Code != tc.want {
				t.Errorf("%d %s, want %d", w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

// wsUpgradeRequest is a WebSocket handshake for path as alice, for
// routes answered before the upgrade.
func wsUpgradeRequest(user, path string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	r.Header.Set("X-Test-User", user)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return r
}

// The bridge reaches only the socket the job declares, on the caller's
// own job; the job proxy is how anything else in the sandbox is reached.
func TestRFBBridgeOnlyReachesTheDeclaredSocket(t *testing.T) {
	e := newVNCTestHandler(t)
	rec := &fakeAuditRecorder{}
	e.h.auditRec.set(rec)
	serveRFB(t, e.dir)
	// Something else listening in the sandbox, which the bridge must not
	// carry to even though it is there.
	var lc net.ListenConfig
	other, err := lc.Listen(context.Background(), "unix", e.dir+"/other.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })

	for _, tc := range []struct {
		name, user, path string
		want             int
	}{
		{"another socket in the job", "alice", "/api/v1/jobs/12.0/proxy/rfb/other.sock", http.StatusForbidden},
		{"a job that declares none", "alice", "/api/v1/jobs/13.0/proxy/rfb/vnc.sock", http.StatusForbidden},
		{"a job whose declaration is invalid", "alice", "/api/v1/jobs/16.0/proxy/rfb/vnc.sock", http.StatusForbidden},
		{"somebody else's job", "alice", "/api/v1/jobs/14.0/proxy/rfb/vnc.sock", http.StatusNotFound},
		{"scheduler universe", "alice", "/api/v1/jobs/17.0/proxy/rfb/vnc.sock", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			e.h.handleJobByID(w, wsUpgradeRequest(tc.user, tc.path))
			if w.Code != tc.want {
				t.Errorf("%d %s, want %d", w.Code, w.Body.String(), tc.want)
			}
		})
	}
	if n := e.transports.Load(); n != 0 {
		t.Errorf("%d transports opened for refused requests", n)
	}
	denied := rec.ofType(audit.AppJobDesktop)
	if len(denied) != 3 {
		t.Fatalf("%d %s events for the three undeclared sockets, want 3: %+v", len(denied), audit.AppJobDesktop, rec.all())
	}
	for _, ev := range denied {
		if ev.Outcome != audit.OutcomeDenied || ev.Actor != "alice" {
			t.Errorf("refusal recorded as %+v", ev)
		}
	}
}

// An opened bridge is recorded.
func TestRFBBridgeIsAudited(t *testing.T) {
	e := newVNCTestHandler(t)
	rec := &fakeAuditRecorder{}
	e.h.auditRec.set(rec)
	serveRFB(t, e.dir)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	defer front.Close()
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, resp, err := d.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/api/v1/jobs/12.0/proxy/rfb/vnc.sock", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = resp.Body.Close()
	defer func() { _ = ws.Close() }()
	// The event is recorded after the upgrade and before any bytes are
	// carried, so the greeting arriving means it is there.
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err := ws.ReadMessage(); err != nil {
		t.Fatalf("read the RFB greeting: %v", err)
	}
	ev := rec.one(t, audit.AppJobDesktop)
	checkEvent(t, ev, audit.OutcomeSuccess, "alice", "alice", "12.0")
	if ev.Details["Socket"] != "vnc.sock" {
		t.Errorf("Details = %v, want Socket vnc.sock", ev.Details)
	}
}

// The bridge applies the job proxy's Origin rule: no Origin, or this
// server's host (any scheme), is accepted; anything else is refused.
func TestRFBBridgeOriginMatrix(t *testing.T) {
	e := newVNCTestHandler(t)
	serveRFB(t, e.dir)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	defer front.Close()
	host := strings.TrimPrefix(front.URL, "http://")
	hostOnly := host[:strings.LastIndex(host, ":")]
	url := "ws://" + host + "/api/v1/jobs/12.0/proxy/rfb/vnc.sock"
	for _, tc := range []struct {
		origin, fwdHost string
		want            int
	}{
		{"", "", http.StatusSwitchingProtocols},
		{"null", "", http.StatusForbidden},
		{"http://" + host, "", http.StatusSwitchingProtocols},
		{"https://" + host, "", http.StatusSwitchingProtocols}, // scheme-agnostic, behind a TLS proxy
		{"http://" + hostOnly + ":1", "", http.StatusForbidden},
		{"http://" + hostOnly, "", http.StatusForbidden},
		{"http://evil.example", "evil.example", http.StatusForbidden},
		{"http://" + host + ".evil.example", "", http.StatusForbidden},
	} {
		hdr := http.Header{}
		if tc.origin != "" {
			hdr.Set("Origin", tc.origin)
		}
		if tc.fwdHost != "" {
			hdr.Set("X-Forwarded-Host", tc.fwdHost)
		}
		d := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
		ws, resp, _ := d.Dial(url, hdr)
		code := 0
		if resp != nil {
			code = resp.StatusCode
			_ = resp.Body.Close()
		}
		if ws != nil {
			_ = ws.Close()
		}
		if code != tc.want {
			t.Errorf("Origin=%q X-Forwarded-Host=%q: %d, want %d", tc.origin, tc.fwdHost, code, tc.want)
		}
	}
}

// Through GET /vnc with the handler's own settings: a job that answers
// the probe's handshake with an endless header is waiting, and only a
// capped amount of it is read.
func TestJobVNCProbeCapsAnEndlessHeader(t *testing.T) {
	e := newVNCTestHandler(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", e.dir+"/vnc.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var sent atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return // the silent first connection
				}
				_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nX-Big: ")
				chunk := bytes.Repeat([]byte("a"), 64<<10)
				for {
					n, err := c.Write(chunk)
					sent.Add(int64(n))
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	code, resp, body := e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCWaiting {
		t.Errorf("%d %s, want waiting", code, body)
	}
	// The cap, plus what the socket buffers held when reading stopped.
	if n := sent.Load(); n > 4<<20 {
		t.Errorf("the job pushed %d MiB of one header into the server; want it capped", n>>20)
	}
}

// The tests below pin how long a desktop's ssh-to-job transport lives.
// An open transport is an sshd in the job's sandbox, and the starter
// neither finishes the job nor transfers its output while one runs: a
// VM that shut down with its viewer open sat with its output unsent
// until the transport was killed by hand.

// waitTransportClosed fails unless tr is closed within a few seconds.
func waitTransportClosed(t *testing.T, tr *unixJobConn, what string) {
	t.Helper()
	select {
	case <-tr.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the job transport is still open", what)
	}
}

// openDesktop probes job 12.0 until it is ready, then opens the RFB
// bridge to it and reads the greeting.
func (e *vncTestEnv) openDesktop(t *testing.T) *websocket.Conn {
	t.Helper()
	code, resp, body := e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCReady {
		t.Fatalf("probe: %d %s, want ready", code, body)
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	t.Cleanup(front.Close)
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: []string{"binary"}}
	hdr := http.Header{"Origin": []string{front.URL}}
	ws, hresp, err := d.Dial("ws"+strings.TrimPrefix(front.URL, "http")+resp.URL, hdr)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	_ = hresp.Body.Close()
	t.Cleanup(func() { _ = ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got := readAtLeast(t, ws, len("RFB 003.008\n")); got != "RFB 003.008\n" {
		t.Fatalf("greeting %q", got)
	}
	// The bridge reuses the transport the probe opened.
	if n := e.transports.Load(); n != 1 {
		t.Fatalf("%d transports opened for a probe and its bridge, want 1", n)
	}
	return ws
}

// TestRFBBridgeClosesTheTransportWithTheBrowser: "Hide desktop",
// leaving the page and closing the tab all close the WebSocket, and
// that must end the transport, not leave it for the idle timer.
func TestRFBBridgeClosesTheTransportWithTheBrowser(t *testing.T) {
	e := newVNCTestHandler(t)
	serveRFB(t, e.dir)
	ws := e.openDesktop(t)

	_ = ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = ws.Close()
	waitTransportClosed(t, e.firstTransport(t), "after the browser closed the desktop")
}

// TestRFBBridgeClosesTheTransportWhenTheDesktopEnds: a VNC server that
// goes away, as QEMU's does when the VM stops, must end the bridge and
// the transport with it, even though the viewer is still open.
func TestRFBBridgeClosesTheTransportWhenTheDesktopEnds(t *testing.T) {
	e := newVNCTestHandler(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", e.dir+"/vnc.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	stop := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.WriteString(c, "RFB 003.008\n")
				go func() { _, _ = io.Copy(io.Discard, c) }()
				<-stop
			}()
		}
	}()

	ws := e.openDesktop(t)
	close(stop)
	_ = ln.Close()

	// The viewer is told.
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				t.Errorf("viewer saw %v, want a normal close", err)
			}
			break
		}
	}
	waitTransportClosed(t, e.firstTransport(t), "after the desktop went away under an open viewer")
}

// TestJobVNCProbeClosesTheTransportWhenNothingAnswers: the page asks
// again after a desktop goes away, and a probe that finds nothing has
// nothing to keep the transport for. Holding it between polls would
// keep a job whose VM has stopped from finishing for as long as the
// page kept asking.
func TestJobVNCProbeClosesTheTransportWhenNothingAnswers(t *testing.T) {
	e := newVNCTestHandler(t)
	code, resp, body := e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCWaiting {
		t.Fatalf("no socket: %d %s, want waiting", code, body)
	}
	waitTransportClosed(t, e.firstTransport(t), "after a probe that found no desktop")
}

// serveWebSocketDesktop runs a VNC server that speaks WebSocket itself,
// as websockify and TurboVNC do, on dir/vnc.sock. It greets and stays
// open until end is closed.
func serveWebSocketDesktop(t *testing.T, dir string) (end chan struct{}) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", dir+"/vnc.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	end = make(chan struct{})
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			_ = c.WriteMessage(websocket.BinaryMessage, []byte("RFB 003.008\n"))
			go func() {
				for {
					if _, _, err := c.ReadMessage(); err != nil {
						return
					}
				}
			}()
			<-end
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return end
}

// openWebSocketDesktop probes job 12.0, which must answer as a
// WebSocket desktop, and opens the URL the probe gives, through the
// job proxy, reading the greeting.
func (e *vncTestEnv) openWebSocketDesktop(t *testing.T) *websocket.Conn {
	t.Helper()
	code, resp, body := e.get(t, "alice", "12.0")
	if code != http.StatusOK || resp.State != jobVNCReady || resp.Protocol != "websocket" {
		t.Fatalf("probe: %d %s, want ready websocket", code, body)
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	t.Cleanup(front.Close)
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: []string{"binary"}}
	ws, hresp, err := d.Dial("ws"+strings.TrimPrefix(front.URL, "http")+resp.URL, http.Header{"Origin": []string{front.URL}})
	if err != nil {
		t.Fatalf("desktop over the job proxy: %v", err)
	}
	_ = hresp.Body.Close()
	t.Cleanup(func() { _ = ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got := readAtLeast(t, ws, len("RFB 003.008\n")); got != "RFB 003.008\n" {
		t.Fatalf("greeting %q", got)
	}
	if n := e.transports.Load(); n != 1 {
		t.Fatalf("%d transports opened for a probe and its desktop, want 1", n)
	}
	return ws
}

// TestWebSocketDesktopClosesTheTransportWithTheBrowser: a desktop that
// speaks WebSocket is reached through the job proxy, not the RFB
// bridge, and closing its viewer must end the transport just the same.
func TestWebSocketDesktopClosesTheTransportWithTheBrowser(t *testing.T) {
	e := newVNCTestHandler(t)
	serveWebSocketDesktop(t, e.dir)
	ws := e.openWebSocketDesktop(t)

	_ = ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = ws.Close()
	waitTransportClosed(t, e.firstTransport(t), "after the browser closed a WebSocket desktop")
}

// TestWebSocketDesktopClosesTheTransportWhenTheDesktopEnds: the same,
// when the server in the job goes away under an open viewer.
func TestWebSocketDesktopClosesTheTransportWhenTheDesktopEnds(t *testing.T) {
	e := newVNCTestHandler(t)
	end := serveWebSocketDesktop(t, e.dir)
	ws := e.openWebSocketDesktop(t)

	close(end)
	// The proxy passes the server's end on as a half-close and waits
	// for the browser's side, which a browser closes on seeing it: the
	// WebSocket spec has the user agent drop a connection that ended
	// without a close handshake. Do as a browser does.
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break
		}
	}
	_ = ws.Close()
	waitTransportClosed(t, e.firstTransport(t), "after a WebSocket desktop went away under an open viewer")
}

// TestJobProxyKeepsTheTransportOfAnUndeclaredSocket: only the declared
// desktop's transport is closed when its WebSocket ends. Anything else
// a job serves over WebSocket, an editor say, keeps its transport for
// the idle timeout, so a reload does not pay a handshake.
func TestJobProxyKeepsTheTransportOfAnUndeclaredSocket(t *testing.T) {
	e := newVNCTestHandler(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", e.dir+"/editor.sock")
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c, err := up.Upgrade(w, r, nil); err == nil {
				_ = c.WriteMessage(websocket.BinaryMessage, []byte("hi"))
				for {
					if _, _, err := c.ReadMessage(); err != nil {
						_ = c.Close()
						return
					}
				}
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	t.Cleanup(front.Close)
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, hresp, err := d.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/api/v1/jobs/12.0/proxy/unix/editor.sock/ws",
		http.Header{"Origin": []string{front.URL}})
	if err != nil {
		t.Fatalf("editor over the job proxy: %v", err)
	}
	_ = hresp.Body.Close()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got := readAtLeast(t, ws, 2); got != "hi" {
		t.Fatalf("greeting %q", got)
	}
	_ = ws.Close()

	// Long enough for the proxy to have finished with it.
	select {
	case <-e.firstTransport(t).done:
		t.Fatal("the transport of an editor's WebSocket was closed when it ended")
	case <-time.After(2 * time.Second):
	}
}
