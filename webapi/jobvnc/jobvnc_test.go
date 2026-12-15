package jobvnc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestValidateSocket(t *testing.T) {
	for _, ok := range []string{"vnc.sock", "desktop.sock", "a_b-c.1"} {
		if err := ValidateSocket(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "/tmp/vnc.sock", "..", "../vnc.sock", "a/../../b", "run/vnc.sock",
		"./vnc.sock", "vnc.sock/", ".", `a\b`, "a b", "vnc;rm", "a\x00b",
		strings.Repeat("x", 65),
	} {
		if err := ValidateSocket(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// shortTempDir is a directory whose socket paths fit in sun_path,
// which t.TempDir on macOS does not promise.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "vnc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func listenUnix(t *testing.T) (net.Listener, string) {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), "vnc.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Skipf("cannot bind a unix socket here: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln, sock
}

func unixDialer(sock string) Dialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}
}

// serveRaw accepts connections and hands each to fn.
func serveRaw(ln net.Listener, fn func(net.Conn)) {
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fn(c)
		}
	}()
}

var fastProbe = ProbeOptions{GreetingWait: 200 * time.Millisecond, HandshakeWait: time.Second}

func TestProbeRawRFB(t *testing.T) {
	ln, sock := listenUnix(t)
	serveRaw(ln, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "RFB 003.008\n")
		_, _ = io.Copy(io.Discard, c)
	})
	p, err := Probe(context.Background(), unixDialer(sock), fastProbe)
	if err != nil || p != RFB {
		t.Fatalf("Probe = %q, %v; want rfb", p, err)
	}
}

// A server that waits for a WebSocket handshake and greets in RFB
// without one, as TurboVNC does, is raw RFB as far as the bridge cares.
func TestProbeGreetingAfterAPause(t *testing.T) {
	ln, sock := listenUnix(t)
	serveRaw(ln, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(c, "RFB 003.008\n")
		_, _ = io.Copy(io.Discard, c)
	})
	p, err := Probe(context.Background(), unixDialer(sock), fastProbe)
	if err != nil || p != RFB {
		t.Fatalf("Probe = %q, %v; want rfb", p, err)
	}
}

func TestProbeWebSocketOnly(t *testing.T) {
	ln, sock := listenUnix(t)
	var mu sync.Mutex
	var origins []string
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			origins = append(origins, r.Header.Get("Origin"))
			mu.Unlock()
			// Like TurboVNC: no Origin, no WebSocket.
			if r.Header.Get("Origin") == "" {
				http.Error(w, "no origin", http.StatusForbidden)
				return
			}
			c, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			_ = c.Close()
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	o := fastProbe
	o.Host = "console.example"
	o.Origin = "https://console.example"
	p, err := Probe(context.Background(), unixDialer(sock), o)
	if err != nil || p != WebSocket {
		t.Fatalf("Probe = %q, %v; want websocket", p, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(origins) != 1 || origins[0] != "https://console.example" {
		t.Errorf("handshakes carried Origin %q, want one with https://console.example", origins)
	}
}

func TestProbeSilentSocket(t *testing.T) {
	ln, sock := listenUnix(t)
	serveRaw(ln, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(io.Discard, c)
	})
	start := time.Now()
	p, err := Probe(context.Background(), unixDialer(sock), fastProbe)
	var na *NotAnsweringError
	if !errors.As(err, &na) {
		t.Fatalf("Probe = %q, %v; want NotAnsweringError", p, err)
	}
	if !strings.Contains(na.Detail, "no VNC greeting") {
		t.Errorf("detail = %q", na.Detail)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("a silent socket took %s; the waits bound it", d)
	}
}

func TestProbeNoSocket(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "vnc.sock")
	_, err := Probe(context.Background(), unixDialer(sock), fastProbe)
	var na *NotAnsweringError
	if !errors.As(err, &na) || !strings.Contains(na.Detail, "nothing is listening") {
		t.Fatalf("Probe error = %v; want nothing listening", err)
	}
}

func TestProbeNotVNC(t *testing.T) {
	ln, sock := listenUnix(t)
	serveRaw(ln, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		_, _ = io.WriteString(c, "SSH-2.0-OpenSSH\r\n")
	})
	_, err := Probe(context.Background(), unixDialer(sock), fastProbe)
	var na *NotAnsweringError
	if !errors.As(err, &na) || !strings.Contains(na.Detail, "not with a VNC greeting") {
		t.Fatalf("Probe error = %v", err)
	}
}

// The probe never holds a connection open past its answer: the desktop
// app's idle watchdog counts connections on the socket.
func TestProbeClosesItsConnections(t *testing.T) {
	ln, sock := listenUnix(t)
	closed := make(chan time.Duration, 1)
	serveRaw(ln, func(c net.Conn) {
		start := time.Now()
		_, _ = io.WriteString(c, "RFB 003.008\n")
		_, _ = io.Copy(io.Discard, c)
		closed <- time.Since(start)
		_ = c.Close()
	})
	if _, err := Probe(context.Background(), unixDialer(sock), fastProbe); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-closed:
		if d > time.Second {
			t.Errorf("the probe held the connection %s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the probe left its connection open")
	}
}

// fakeRFB is a server on a Unix socket that greets, then echoes what
// it receives with a prefix, and reports when its client goes away.
type fakeRFB struct {
	sock   string
	conns  chan net.Conn
	gotEOF chan struct{}
}

func newFakeRFB(t *testing.T) *fakeRFB {
	ln, sock := listenUnix(t)
	f := &fakeRFB{sock: sock, conns: make(chan net.Conn, 1), gotEOF: make(chan struct{}, 1)}
	serveRaw(ln, func(c net.Conn) {
		f.conns <- c
		_, _ = io.WriteString(c, "RFB 003.008\n")
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				_, _ = c.Write(append([]byte("echo:"), buf[:n]...))
			}
			if err != nil {
				f.gotEOF <- struct{}{}
				return
			}
		}
	})
	return f
}

// bridgeServer serves a WebSocket that Bridge carries to sock.
func bridgeServer(t *testing.T, sock string, o BridgeOptions) (url string, done <-chan error) {
	t.Helper()
	errc := make(chan error, 1)
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d net.Dialer
		raw, err := d.DialContext(r.Context(), "unix", sock)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			_ = raw.Close()
			return
		}
		errc <- Bridge(ws, raw, o)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), errc
}

func dialWS(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{"binary"}}
	ws, resp, err := d.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = resp.Body.Close()
	if ws.Subprotocol() != "binary" {
		t.Errorf("subprotocol = %q, want binary", ws.Subprotocol())
	}
	return ws
}

func readBinary(t *testing.T, ws *websocket.Conn, want string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	var got []byte
	for len(got) < len(want) {
		typ, msg, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v (have %q, want %q)", err, got, want)
		}
		if typ != websocket.BinaryMessage {
			t.Fatalf("message type %d, want binary", typ)
		}
		got = append(got, msg...)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestBridgeCarriesBothWaysAndClosesWithTheServer(t *testing.T) {
	f := newFakeRFB(t)
	url, done := bridgeServer(t, f.sock, BridgeOptions{})
	ws := dialWS(t, url)
	defer func() { _ = ws.Close() }()

	readBinary(t, ws, "RFB 003.008\n")
	payload := bytes.Repeat([]byte{0, 1, 2, 0xff}, 1000)
	if err := ws.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		t.Fatal(err)
	}
	readBinary(t, ws, "echo:"+string(payload))

	// The server goes away: the browser is told.
	server := <-f.conns
	_ = server.Close()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := ws.ReadMessage()
		if err == nil {
			continue
		}
		if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			t.Fatalf("browser side ended with %v, want a normal close", err)
		}
		break
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Bridge = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Bridge did not return after the server closed")
	}
}

func TestBridgeClosesTheServerWithTheBrowser(t *testing.T) {
	f := newFakeRFB(t)
	url, done := bridgeServer(t, f.sock, BridgeOptions{})
	ws := dialWS(t, url)
	readBinary(t, ws, "RFB 003.008\n")

	_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"))
	_ = ws.Close()
	select {
	case <-f.gotEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never saw the browser leave")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Bridge did not return after the browser closed")
	}
}

func TestBridgeRefusesTextAndOversizedMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  int
		msg  []byte
	}{
		{"text", websocket.TextMessage, []byte("hello")},
		{"oversized", websocket.BinaryMessage, make([]byte, 2048)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRFB(t)
			url, done := bridgeServer(t, f.sock, BridgeOptions{MaxMessage: 1024})
			ws := dialWS(t, url)
			defer func() { _ = ws.Close() }()
			readBinary(t, ws, "RFB 003.008\n")
			_ = ws.WriteMessage(tc.typ, tc.msg)
			select {
			case <-f.gotEOF:
			case <-time.After(5 * time.Second):
				t.Fatal("the server connection stayed open")
			}
			select {
			case err := <-done:
				if err == nil {
					t.Error("Bridge reported a clean end")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Bridge did not return")
			}
		})
	}
}

// A browser that stops answering pings is let go.
func TestBridgeDropsABrowserThatStopsAnswering(t *testing.T) {
	f := newFakeRFB(t)
	url, done := bridgeServer(t, f.sock, BridgeOptions{PingInterval: 50 * time.Millisecond, PongWait: 300 * time.Millisecond})
	ws := dialWS(t, url)
	defer func() { _ = ws.Close() }()
	// Never reading means never answering a ping.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Bridge kept a silent browser")
	}
	select {
	case <-f.gotEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("the server connection stayed open")
	}
}

// The answer to the probe's WebSocket handshake comes from the job, and
// is read only up to a cap: a 101 followed by an endless header is not
// a VNC server, and is not buffered.
func TestProbeCapsTheHandshakeResponse(t *testing.T) {
	var sent atomic.Int64
	dials := 0
	dial := func(context.Context) (net.Conn, error) {
		dials++
		client, server := net.Pipe()
		if dials == 1 {
			// Silent, so the probe goes on to the handshake.
			go func() { _, _ = io.Copy(io.Discard, server) }()
			return client, nil
		}
		go func() {
			defer func() { _ = server.Close() }()
			_, _ = http.ReadRequest(bufio.NewReader(server))
			_, _ = io.WriteString(server, "HTTP/1.1 101 Switching Protocols\r\nX-Big: ")
			chunk := bytes.Repeat([]byte("a"), 64<<10)
			for {
				n, err := server.Write(chunk)
				sent.Add(int64(n))
				if err != nil {
					return
				}
			}
		}()
		return client, nil
	}
	p, err := Probe(context.Background(), dial, ProbeOptions{GreetingWait: 50 * time.Millisecond, HandshakeWait: 2 * time.Second})
	var na *NotAnsweringError
	if !errors.As(err, &na) {
		t.Fatalf("Probe = %q, %v; want NotAnsweringError", p, err)
	}
	// What the server managed to write before the probe stopped reading:
	// the cap plus what was in flight in the pipe.
	if n := sent.Load(); n > 256<<10 {
		t.Errorf("the probe read %d KiB of one handshake response; want it capped near %d KiB", n>>10, maxHandshakeResponse>>10)
	}
}

// stuckConn is a connection whose Close does not unblock a pending
// Read, as a forwarded ssh channel whose peer never acknowledges the
// close behaves.
type stuckConn struct {
	net.Conn // unused; satisfies the rest of the interface
	release  chan struct{}
	closes   atomic.Int32
}

func newStuckConn(t *testing.T) *stuckConn {
	c := &stuckConn{release: make(chan struct{})}
	t.Cleanup(func() { close(c.release) })
	return c
}

func (c *stuckConn) Read([]byte) (int, error)         { <-c.release; return 0, io.EOF }
func (c *stuckConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *stuckConn) Close() error                     { c.closes.Add(1); return nil }
func (c *stuckConn) SetDeadline(time.Time) error      { return errors.New("no deadlines") }
func (c *stuckConn) SetReadDeadline(time.Time) error  { return errors.New("no deadlines") }
func (c *stuckConn) SetWriteDeadline(time.Time) error { return errors.New("no deadlines") }

func shortCloseGrace(t *testing.T) {
	old := closeGrace
	closeGrace = 200 * time.Millisecond
	t.Cleanup(func() { closeGrace = old })
}

// A close that does not unblock the read costs the grace, not forever.
func TestProbeReturnsWhenCloseDoesNotUnblockARead(t *testing.T) {
	shortCloseGrace(t)
	var conns []*stuckConn
	var dial Dialer = func(context.Context) (net.Conn, error) {
		c := newStuckConn(t)
		conns = append(conns, c)
		return c, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := Probe(context.Background(), dial, ProbeOptions{GreetingWait: 50 * time.Millisecond, HandshakeWait: 100 * time.Millisecond})
		done <- err
	}()
	select {
	case err := <-done:
		var na *NotAnsweringError
		if !errors.As(err, &na) {
			t.Errorf("Probe error = %v; want NotAnsweringError", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Probe waited on a read its close did not end")
	}
	for i, c := range conns {
		if c.closes.Load() == 0 {
			t.Errorf("connection %d was not closed", i)
		}
	}
}

func TestBridgeReturnsWhenCloseDoesNotUnblockARead(t *testing.T) {
	shortCloseGrace(t)
	raw := newStuckConn(t)
	done := make(chan error, 1)
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		done <- Bridge(ws, raw, BridgeOptions{})
	}))
	t.Cleanup(srv.Close)
	ws := dialWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = ws.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Bridge waited on a read its close did not end")
	}
	if raw.closes.Load() == 0 {
		t.Error("the RFB side was not closed")
	}
}
