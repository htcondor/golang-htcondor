// Package testnet gives tests network addresses that do not depend on
// fixed ports.
//
// A test that needs "an address nothing useful answers on" must not use
// a literal such as 127.0.0.1:9618 or 127.0.0.1:1: whatever happens to
// listen there on the machine running the tests decides the outcome,
// and a listener that accepts and never replies hangs the test. Nor may
// it bind port 0, note the port and release it: between the release and
// the dial, another test or process can take the port.
package testnet

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
)

// HangUp is a loopback listener that accepts each connection and closes
// it at once, so a client fails fast. It belongs to the test that made
// it: it stays open, and its port stays taken, until the test and its
// subtests have finished.
type HangUp struct {
	addr     string
	accepted atomic.Int64
}

// NewHangUp starts a HangUp listener for tb.
func NewHangUp(tb testing.TB) *HangUp {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("testnet: listen on loopback: %v", err)
	}
	h := &HangUp{addr: ln.Addr().String()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Counted before the close, so a client that has seen the
			// hang-up also sees the count.
			h.accepted.Add(1)
			_ = c.Close()
		}
	}()
	tb.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return h
}

// Addr is the listener's host:port.
func (h *HangUp) Addr() string { return h.addr }

// Sinful is Addr as an HTCondor sinful string, "<host:port>".
func (h *HangUp) Sinful() string { return "<" + h.addr + ">" }

// Accepted is how many connections the listener has taken so far.
func (h *HangUp) Accepted() int64 { return h.accepted.Load() }

// HangUpAddr is NewHangUp(tb).Addr(), for a test that only needs the
// address.
func HangUpAddr(tb testing.TB) string {
	tb.Helper()
	return NewHangUp(tb).Addr()
}

// HangUpSinful is NewHangUp(tb).Sinful().
func HangUpSinful(tb testing.TB) string {
	tb.Helper()
	return NewHangUp(tb).Sinful()
}

// HangUpURL is an http:// URL, with no path, at a new HangUp listener.
func HangUpURL(tb testing.TB) string {
	tb.Helper()
	return "http://" + NewHangUp(tb).Addr()
}
