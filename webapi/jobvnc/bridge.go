package jobvnc

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// BridgeOptions tunes Bridge. Zero values take the defaults.
type BridgeOptions struct {
	// PingInterval is how often the browser is pinged. A desktop
	// nobody touches can be silent for a long time, so there is no
	// idle limit on data; the pings find a browser that has gone.
	PingInterval time.Duration
	// PongWait is how long the browser may go without answering
	// anything before the bridge is closed.
	PongWait time.Duration
	// MaxMessage caps one message from the browser.
	MaxMessage int64
}

const (
	// DefaultPingInterval keeps the WebSocket from looking idle to
	// anything in between.
	DefaultPingInterval = 30 * time.Second
	// DefaultPongWait allows two missed pings.
	DefaultPongWait = 75 * time.Second
	// DefaultMaxMessage is room for the largest thing a viewer sends,
	// a pasted clipboard; input events are a few bytes each.
	DefaultMaxMessage = 4 << 20
	// readChunk is the most read from the RFB side per message.
	readChunk = 64 << 10
	// writeWait bounds one write to the browser.
	writeWait = 30 * time.Second
)

func (o BridgeOptions) withDefaults() BridgeOptions {
	if o.PingInterval <= 0 {
		o.PingInterval = DefaultPingInterval
	}
	if o.PongWait <= 0 {
		o.PongWait = DefaultPongWait
	}
	if o.MaxMessage <= 0 {
		o.MaxMessage = DefaultMaxMessage
	}
	return o
}

// Bridge copies binary WebSocket messages from ws to raw and bytes from
// raw to ws as binary messages, as websockify does, until either side
// closes or fails. Both are closed when it returns.
//
// A text message from the browser ends the bridge: noVNC sends binary,
// and nothing else is RFB.
func Bridge(ws *websocket.Conn, raw net.Conn, o BridgeOptions) error {
	o = o.withDefaults()
	ws.SetReadLimit(o.MaxMessage)

	var (
		once     sync.Once
		firstErr error
		done     = make(chan struct{})
	)
	finish := func(err error, closeCode int, reason string) {
		once.Do(func() {
			firstErr = err
			close(done)
			_ = ws.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(closeCode, reason), time.Now().Add(time.Second))
			_ = raw.Close()
			_ = ws.Close()
		})
	}

	extend := func() { _ = ws.SetReadDeadline(time.Now().Add(o.PongWait)) }
	extend()
	ws.SetPongHandler(func(string) error { extend(); return nil })

	var wg sync.WaitGroup
	wg.Add(3)

	// Browser to server.
	go func() {
		defer wg.Done()
		for {
			typ, msg, err := ws.ReadMessage()
			if err != nil {
				finish(err, websocket.CloseNormalClosure, "")
				return
			}
			extend()
			if typ != websocket.BinaryMessage {
				finish(errors.New("text message on an RFB bridge"), websocket.CloseUnsupportedData, "binary only")
				return
			}
			if _, err := raw.Write(msg); err != nil {
				finish(err, websocket.CloseGoingAway, "the desktop closed the connection")
				return
			}
		}
	}()

	// Server to browser. Writes come only from here; pings go through
	// WriteControl, which may run alongside.
	go func() {
		defer wg.Done()
		buf := make([]byte, readChunk)
		for {
			n, err := raw.Read(buf)
			if n > 0 {
				_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
				if werr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					finish(werr, websocket.CloseNormalClosure, "")
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				finish(err, websocket.CloseNormalClosure, "the desktop closed the connection")
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		t := time.NewTicker(o.PingInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
					finish(err, websocket.CloseNormalClosure, "")
					return
				}
			}
		}
	}()

	// Done once either side has ended; then the goroutines get
	// closeGrace to notice the closed connections, and no more (see
	// closeGrace).
	<-done
	waitGrace(&wg, closeGrace)
	if errors.Is(firstErr, net.ErrClosed) || websocket.IsCloseError(firstErr,
		websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
		return nil
	}
	return firstErr
}

// waitGrace waits for wg, or for grace, whichever is first.
func waitGrace(wg *sync.WaitGroup, grace time.Duration) {
	all := make(chan struct{})
	go func() {
		wg.Wait()
		close(all)
	}()
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-all:
	case <-t.C:
	}
}
