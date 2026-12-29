// Package jobvnc finds and carries a VNC server a job runs on a Unix
// socket in its sandbox.
//
// A job declares the socket with the job attribute VNCSocket, a bare
// file name relative to its scratch directory. Only a job that declares
// one is ever probed: a probe costs an ssh-to-job transport, and
// opening one per job to look for a desktop nobody asked about would
// cost one per job in the queue.
//
// Two kinds of server answer on such a socket. A plain RFB server
// (TigerVNC's Xvnc, x11vnc, wayvnc, QEMU) greets every connection with
// its protocol version; the browser's noVNC speaks only WebSocket, so
// those are reached through Bridge. A server that speaks WebSocket
// itself is reached through the job proxy unchanged. TurboVNC's Xvnc
// does both: it waits briefly for a WebSocket handshake and greets in
// RFB when none comes, so it probes as RFB.
package jobvnc

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 fixes SHA-1 for Sec-WebSocket-Accept
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/jobssh"
)

// Attr is the job attribute naming the socket.
const Attr = "VNCSocket"

// ValidateSocket checks a VNCSocket value. It must be a bare file name
// in the scratch directory: the name goes into the proxy URL and into
// the dial, and both take one path component.
func ValidateSocket(name string) error {
	if name == "" {
		return errors.New("VNCSocket is empty")
	}
	if strings.HasPrefix(name, "/") {
		return fmt.Errorf("VNCSocket %q is an absolute path; name a file in the job's scratch directory", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("VNCSocket %q leaves the scratch directory", name)
		}
	}
	if strings.ContainsAny(name, "/\\") || path.Clean(name) != name {
		return fmt.Errorf("VNCSocket %q must be a bare file name, without a directory", name)
	}
	if err := jobssh.ValidateSocketName(name); err != nil {
		return fmt.Errorf("VNCSocket: %w", err)
	}
	return nil
}

// Protocol is what the server on the socket speaks.
type Protocol string

const (
	// RFB is a raw VNC server; the browser reaches it through Bridge.
	RFB Protocol = "rfb"
	// WebSocket is a server that accepts noVNC's WebSocket itself.
	WebSocket Protocol = "websocket"
)

// Dialer opens a connection to the socket.
type Dialer func(ctx context.Context) (net.Conn, error)

// ProbeOptions tunes Probe. Zero values take the defaults.
type ProbeOptions struct {
	// GreetingWait is how long to wait for an RFB greeting before
	// trying a WebSocket handshake instead.
	GreetingWait time.Duration
	// HandshakeWait bounds the WebSocket handshake.
	HandshakeWait time.Duration
	// Host and Origin are sent with the WebSocket handshake. TurboVNC
	// refuses a handshake with no Origin.
	Host   string
	Origin string
	// Path is the request path of the WebSocket handshake.
	Path string
}

// DefaultGreetingWait is long enough for TurboVNC, which waits 100 ms
// for a WebSocket handshake before greeting, and short enough that a
// silent socket costs little.
const DefaultGreetingWait = 1500 * time.Millisecond

// DefaultHandshakeWait bounds the WebSocket handshake.
const DefaultHandshakeWait = 3 * time.Second

func (o ProbeOptions) withDefaults() ProbeOptions {
	if o.GreetingWait <= 0 {
		o.GreetingWait = DefaultGreetingWait
	}
	if o.HandshakeWait <= 0 {
		o.HandshakeWait = DefaultHandshakeWait
	}
	if o.Host == "" {
		o.Host = "localhost"
	}
	if o.Origin == "" {
		o.Origin = "http://" + o.Host
	}
	if o.Path == "" {
		o.Path = "/websockify"
	}
	return o
}

// NotAnsweringError is a probe that reached the socket, or tried to,
// and got no VNC server. The message is meant for the user.
type NotAnsweringError struct {
	Detail string
	Err    error
}

func (e *NotAnsweringError) Error() string { return e.Detail }
func (e *NotAnsweringError) Unwrap() error { return e.Err }

// errTimedOut marks an exchange cut off by its wait.
var errTimedOut = errors.New("timed out")

// rfbGreetingLen is the length of "RFB 003.008\n".
const rfbGreetingLen = 12

// Probe reports what the server on the socket speaks, or a
// *NotAnsweringError when nothing usable answers.
//
// It reads first: an RFB server greets as soon as it accepts. Silence
// for GreetingWait means either a WebSocket-only server or nothing
// serving, and a second connection with a WebSocket handshake tells
// them apart. Every connection is closed before Probe returns.
//
// Deadlines are not used. A connection forwarded over ssh-to-job does
// not support them, so each exchange is bounded by closing the
// connection when its wait runs out.
func Probe(ctx context.Context, dial Dialer, o ProbeOptions) (Protocol, error) {
	o = o.withDefaults()

	// Each connection has its own variable: a read left behind by
	// bounded may still hold the first when the second is dialled.
	first, err := dial(ctx)
	if err != nil {
		return "", &NotAnsweringError{Detail: "nothing is listening on the socket yet", Err: err}
	}
	greeting := make([]byte, rfbGreetingLen)
	err = bounded(ctx, first, o.GreetingWait, func() error {
		_, rerr := io.ReadFull(first, greeting)
		return rerr
	})
	_ = first.Close()
	switch {
	case err == nil:
		if isRFBGreeting(greeting) {
			return RFB, nil
		}
		return "", &NotAnsweringError{Detail: "the socket answered, but not with a VNC greeting"}
	case errors.Is(err, errTimedOut):
		// Silent: a WebSocket-only server, or one still starting.
	case ctx.Err() != nil:
		return "", ctx.Err()
	default:
		return "", &NotAnsweringError{Detail: "the socket closed the connection without a VNC greeting", Err: err}
	}

	second, err := dial(ctx)
	if err != nil {
		return "", &NotAnsweringError{Detail: "nothing is listening on the socket yet", Err: err}
	}
	defer func() { _ = second.Close() }()
	err = bounded(ctx, second, o.HandshakeWait, func() error { return webSocketHandshake(second, o) })
	if err == nil {
		return WebSocket, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", &NotAnsweringError{
		Detail: "the socket accepted a connection but sent no VNC greeting and refused a WebSocket handshake",
		Err:    err,
	}
}

// closeGrace is how long bounded and Bridge wait, after closing a
// connection, for a read pending on it to return.
//
// Closing a connection forwarded over ssh-to-job sends a channel close
// and does not wait for the peer; a read pending on it returns once
// the peer acknowledges or the transport goes away. A peer that never
// acknowledges would hold the read, so after the grace the caller
// returns without it. The goroutine left behind ends when the
// transport is torn down. The server asks for a desktop's transport to
// be closed once nothing is using it: after a probe that found no
// desktop, and when a desktop's WebSocket ends. Until then, or when
// something else holds the transport, it lasts until the cache's idle
// reaper or the job's end.
var closeGrace = 2 * time.Second

// bounded runs fn, closing conn if it has not finished within wait or
// when ctx ends. It returns errTimedOut for a timeout. After closing
// conn it waits up to closeGrace for fn to return, and no longer.
func bounded(ctx context.Context, conn net.Conn, wait time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var err error
	select {
	case err := <-done:
		return err
	case <-timer.C:
		err = errTimedOut
	case <-ctx.Done():
		err = ctx.Err()
	}
	_ = conn.Close()
	grace := time.NewTimer(closeGrace)
	defer grace.Stop()
	select {
	case <-done:
	case <-grace.C:
	}
	return err
}

// isRFBGreeting reports whether b is "RFB xxx.yyy\n".
func isRFBGreeting(b []byte) bool {
	if len(b) != rfbGreetingLen || string(b[:4]) != "RFB " || b[7] != '.' || b[11] != '\n' {
		return false
	}
	for _, i := range []int{4, 5, 6, 8, 9, 10} {
		if b[i] < '0' || b[i] > '9' {
			return false
		}
	}
	return true
}

// maxHandshakeResponse caps what the probe reads of a WebSocket
// handshake's answer. A 101 with its few headers is a few hundred bytes.
const maxHandshakeResponse = 16 << 10

// webSocketGUID is RFC 6455's key suffix.
const webSocketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// webSocketHandshake sends an upgrade request on conn and checks for
// a 101 with the right accept key.
func webSocketHandshake(conn net.Conn, o ProbeOptions) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := "GET " + o.Path + " HTTP/1.1\r\n" +
		"Host: " + o.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: binary\r\n" +
		"Origin: " + o.Origin + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return err
	}
	// Capped: the answer comes from the job, and ReadResponse puts no
	// limit on a header. A response that does not fit is not a VNC
	// server's.
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, maxHandshakeResponse)), nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("handshake answered %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + webSocketGUID)) //nolint:gosec // RFC 6455
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		return errors.New("handshake answered with the wrong Sec-WebSocket-Accept")
	}
	return nil
}
