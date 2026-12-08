package dbmirror

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/dbrpc"
	"github.com/htcondor/cedar/stream"
)

// RedialTimeout bounds the one redial a connection makes when the mirror
// rejects its resumed CEDAR session.
const RedialTimeout = 30 * time.Second

// redialConn is the transport under a freshly dialled connection. It makes
// the connection survive one specific failure: the mirror refusing the
// CEDAR session the dial resumed.
//
// A resumed session is accepted in cleartext; the keys are only proven when
// the first encrypted request is read. If the mirror cannot decrypt it --
// the cached session is not the one it holds -- it closes the connection
// without answering, and cedar reports stream.ErrResumedSessionRejected
// and forgets the session. The mirror processed nothing, so the request
// is safe to send again, on a connection dialled with a full handshake.
//
// Until the first answer arrives, redialConn keeps a copy of every frame
// written. On that error it dials once more, writes the copies to the new
// connection, and carries on as if nothing happened: the dbrpc.Client
// above it, and every request waiting on it, never see the failure. After
// the first answer, or after the one redial, it only passes frames through.
type redialConn struct {
	redial func(ctx context.Context) (dbrpc.MsgConn, error)
	ctx    context.Context    // bounds the redial; ended by Close
	stop   context.CancelFunc // ends ctx

	mu      sync.Mutex
	conn    dbrpc.MsgConn
	sent    [][]byte // frames written before the first answer
	settled bool     // an answer arrived, or the redial was spent
	closed  bool
}

// newRedialConn wraps conn, which was dialled under connCtx. redial dials
// again; the context it is given ends after RedialTimeout, when connCtx
// does, or when the redialConn is closed.
func newRedialConn(connCtx context.Context, conn dbrpc.MsgConn, redial func(ctx context.Context) (dbrpc.MsgConn, error)) *redialConn {
	ctx, stop := context.WithCancel(connCtx)
	return &redialConn{conn: conn, redial: redial, ctx: ctx, stop: stop}
}

func (r *redialConn) WriteMsg(b []byte) error {
	r.mu.Lock()
	if r.settled {
		c := r.conn
		r.mu.Unlock()
		return c.WriteMsg(b)
	}
	defer r.mu.Unlock()
	// Held across the write so the frame's copy and its write are one step
	// for a concurrent redial: it either replays the frame, or happens
	// after the frame was written to the connection it replaces.
	r.sent = append(r.sent, bytes.Clone(b))
	err := r.conn.WriteMsg(b)
	if err != nil && errors.Is(err, stream.ErrResumedSessionRejected) {
		// The copies include this frame, so a redial sends it.
		return r.redialLocked(err)
	}
	return err
}

func (r *redialConn) ReadMsg() ([]byte, error) {
	for {
		r.mu.Lock()
		c, settled := r.conn, r.settled
		r.mu.Unlock()
		b, err := c.ReadMsg()
		if settled {
			return b, err
		}

		r.mu.Lock()
		if r.conn != c {
			// A writer redialled while this read waited on the old
			// connection.
			r.mu.Unlock()
			continue
		}
		if err == nil || !errors.Is(err, stream.ErrResumedSessionRejected) {
			r.settled, r.sent = true, nil
			r.mu.Unlock()
			return b, err
		}
		err = r.redialLocked(err)
		r.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
}

// redialLocked replaces the rejected connection and replays what was
// written to it. cause is the rejection, returned if the redial fails.
// r.mu must be held; it is held throughout, so no frame is written to
// either connection meanwhile.
func (r *redialConn) redialLocked(cause error) error {
	r.settled = true
	sent := r.sent
	r.sent = nil
	if r.closed {
		return cause
	}
	ctx, cancel := context.WithTimeout(r.ctx, RedialTimeout)
	defer cancel()
	nc, err := r.redial(ctx)
	if err != nil {
		return errors.Join(cause, err)
	}
	_ = r.conn.Close()
	r.conn = nc
	for _, f := range sent {
		if err := nc.WriteMsg(f); err != nil {
			return err
		}
	}
	return nil
}

func (r *redialConn) Close() error {
	// Before the lock, which a redial holds: closing must not wait for one.
	r.stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.conn.Close()
}
