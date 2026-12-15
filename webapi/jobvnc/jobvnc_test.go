package jobvnc

import (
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
