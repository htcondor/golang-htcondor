package testnet

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// The address answers and hangs up: a client gets EOF, not a hang.
func TestHangUpAddrHangsUp(t *testing.T) {
	addr := HangUpAddr(t)
	if !strings.HasPrefix(addr, "127.0.0.1:") || strings.HasSuffix(addr, ":0") {
		t.Fatalf("HangUpAddr = %q, want 127.0.0.1 with a real port", addr)
	}
	c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Read(make([]byte, 1))
	if err == nil {
		t.Fatal("read succeeded; want the connection closed")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("read timed out; want EOF or a reset at once")
	}
}

// The port is held for the whole test, not released after the call.
func TestHangUpAddrHoldsThePort(t *testing.T) {
	addr := HangUpAddr(t)
	if ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr); err == nil {
		_ = ln.Close()
		t.Fatalf("%s could be bound again while the test holds it", addr)
	}
}

func TestHangUpSinfulAndURL(t *testing.T) {
	if s := HangUpSinful(t); !strings.HasPrefix(s, "<127.0.0.1:") || !strings.HasSuffix(s, ">") {
		t.Errorf("HangUpSinful = %q", s)
	}
	if u := HangUpURL(t); !strings.HasPrefix(u, "http://127.0.0.1:") {
		t.Errorf("HangUpURL = %q", u)
	}
}

// Each connection is counted by the time the client sees it close.
func TestHangUpCountsConnections(t *testing.T) {
	h := NewHangUp(t)
	for want := int64(1); want <= 3; want++ {
		c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(t.Context(), "tcp", h.Addr())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = c.Read(make([]byte, 1))
		_ = c.Close()
		if got := h.Accepted(); got != want {
			t.Fatalf("Accepted = %d after %d connections", got, want)
		}
	}
}
