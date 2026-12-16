package audit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/tracehook"
)

// The AUDIT_READ protocol.
//
// The client sends one ClassAd, the request:
//
//	StreamId    string  the stream the client expects (optional)
//	FromSeq     int     the first Seq wanted
//	Follow      bool    keep sending new records once caught up
//	MaxRecords  int     records per batch (default 1000, at most 10000)
//	MaxBytes    int     bytes per batch (default 1 MiB, at most 8 MiB)
//
// The server answers with one ClassAd, the header:
//
//	StreamId       string  the journal's stream
//	OldestSeq      int     the first Seq still retained
//	HeadSeq        int     the last Seq written
//	RotationSeq    int     the current RotationSeq
//	StreamChanged  bool    the request named a different StreamId
//	Gap            bool    FromSeq precedes OldestSeq; GapFirstSeq and
//	GapFirstSeq    int     GapLastSeq name the Seq no longer retained, and
//	GapLastSeq     int     records start at OldestSeq
//	ErrorString    string  set, alone, when the server refuses the read
//
// then a series of batch messages, each an int N and N strings. N > 0: the
// strings are records, each the exact line from the journal file, newline
// included, so the client can check the hash chain; lines that are not
// records are not sent. N = 0: a keepalive, sent while a following read
// waits. N = -1: the end, once caught up (without Follow) or when the
// journal closes. N = -2: one string follows, the error that ended the
// read.
//
// A read is read-only: nothing in the request writes, rotates or deletes.

// Request and header attributes.
const (
	ReadStreamID      = "StreamId"
	ReadFromSeq       = "FromSeq"
	ReadFollow        = "Follow"
	ReadMaxRecords    = "MaxRecords"
	ReadMaxBytes      = "MaxBytes"
	ReadOldestSeq     = "OldestSeq"
	ReadHeadSeq       = "HeadSeq"
	ReadRotationSeq   = "RotationSeq"
	ReadStreamChanged = "StreamChanged"
	ReadGap           = "Gap"
	ReadGapFirstSeq   = "GapFirstSeq"
	ReadGapLastSeq    = "GapLastSeq"
	ReadErrorString   = "ErrorString"
)

// Batch counts with a meaning of their own.
const (
	batchKeepalive = 0
	batchEnd       = -1
	batchError     = -2
)

// Limits and defaults of a read.
const (
	DefaultReadMaxRecords = 1000
	MaxReadMaxRecords     = 10000
	// maxReadRequestSize bounds the request ad, in bytes.
	maxReadRequestSize = 4096

	DefaultReadMaxBytes  = 1 << 20
	MaxReadMaxBytes      = 8 << 20
	DefaultMaxReaders    = 8
	DefaultReadKeepalive = 30 * time.Second
)

// ReadRequest is what an AUDIT_READ client asks for. Zero limits mean the
// defaults.
type ReadRequest struct {
	StreamID   string
	FromSeq    int64
	Follow     bool
	MaxRecords int
	MaxBytes   int
}

// Header is the server's answer to a ReadRequest.
type Header struct {
	StreamID      string
	OldestSeq     int64
	HeadSeq       int64
	RotationSeq   int64
	StreamChanged bool
	Gap           bool
	GapFirstSeq   int64
	GapLastSeq    int64
	// Error is set when the server refused the read.
	Error string
}

func (r ReadRequest) ad() *classad.ClassAd {
	ad := classad.New()
	setString(ad, ReadStreamID, r.StreamID)
	ad.InsertAttr(ReadFromSeq, r.FromSeq)
	ad.InsertAttrBool(ReadFollow, r.Follow)
	if r.MaxRecords > 0 {
		ad.InsertAttr(ReadMaxRecords, int64(r.MaxRecords))
	}
	if r.MaxBytes > 0 {
		ad.InsertAttr(ReadMaxBytes, int64(r.MaxBytes))
	}
	return ad
}

// readRequest reads a request ad, applying the defaults and caps.
func readRequest(ad *classad.ClassAd) ReadRequest {
	r := ReadRequest{StreamID: adString(ad, ReadStreamID)}
	r.FromSeq, _ = adInt(ad, ReadFromSeq)
	r.Follow, _ = ad.EvaluateAttrBool(ReadFollow)
	limit := func(name string, def, most int) int {
		v, ok := adInt(ad, name)
		if !ok || v <= 0 {
			return def
		}
		return int(min(v, int64(most)))
	}
	r.MaxRecords = limit(ReadMaxRecords, DefaultReadMaxRecords, MaxReadMaxRecords)
	r.MaxBytes = limit(ReadMaxBytes, DefaultReadMaxBytes, MaxReadMaxBytes)
	return r
}

func (h Header) ad() *classad.ClassAd {
	ad := classad.New()
	if h.Error != "" {
		ad.InsertAttrString(ReadErrorString, sanitizeString(h.Error))
		return ad
	}
	ad.InsertAttrString(ReadStreamID, h.StreamID)
	ad.InsertAttr(ReadOldestSeq, h.OldestSeq)
	ad.InsertAttr(ReadHeadSeq, h.HeadSeq)
	ad.InsertAttr(ReadRotationSeq, h.RotationSeq)
	ad.InsertAttrBool(ReadStreamChanged, h.StreamChanged)
	if h.Gap {
		ad.InsertAttrBool(ReadGap, true)
		ad.InsertAttr(ReadGapFirstSeq, h.GapFirstSeq)
		ad.InsertAttr(ReadGapLastSeq, h.GapLastSeq)
	}
	return ad
}

func headerFromAd(ad *classad.ClassAd) Header {
	h := Header{StreamID: adString(ad, ReadStreamID), Error: adString(ad, ReadErrorString)}
	h.OldestSeq, _ = adInt(ad, ReadOldestSeq)
	h.HeadSeq, _ = adInt(ad, ReadHeadSeq)
	h.RotationSeq, _ = adInt(ad, ReadRotationSeq)
	h.StreamChanged, _ = ad.EvaluateAttrBool(ReadStreamChanged)
	h.Gap, _ = ad.EvaluateAttrBool(ReadGap)
	h.GapFirstSeq, _ = adInt(ad, ReadGapFirstSeq)
	h.GapLastSeq, _ = adInt(ad, ReadGapLastSeq)
	return h
}

// ReadServer serves a journal over AUDIT_READ (see the protocol above). It
// bounds how many reads run at once.
type ReadServer struct {
	j         *Journal
	slots     chan struct{}
	keepalive atomic.Int64 // time.Duration
}

// NewReadServer returns a server for j that runs at most maxReaders reads at
// once (DefaultMaxReaders when maxReaders <= 0).
func NewReadServer(j *Journal, maxReaders int) *ReadServer {
	if maxReaders <= 0 {
		maxReaders = DefaultMaxReaders
	}
	s := &ReadServer{j: j, slots: make(chan struct{}, maxReaders)}
	s.keepalive.Store(int64(DefaultReadKeepalive))
	return s
}

// SetKeepalive sets how often a following read that has nothing to send
// sends a keepalive.
func (s *ReadServer) SetKeepalive(d time.Duration) {
	s.keepalive.Store(int64(d))
}

// Handle serves one AUDIT_READ connection to whoever sent it; it is a cedar
// server handler. Register serves the command with the checks on who may read
// the journal; a caller that registers Handle itself must register it at
// DAEMON.
func (s *ReadServer) Handle(ctx context.Context, c *cedarserver.Conn) error {
	return s.handle(ctx, c, func() error { return nil })
}

// handle serves one AUDIT_READ connection if access returns nil, and
// otherwise answers with its error.
func (s *ReadServer) handle(ctx context.Context, c *cedarserver.Conn, access func() error) error {
	// The request is a handful of small attributes; bound it as cedar bounds
	// a client's security ad.
	reqAd, err := message.NewMessageFromStream(c.Stream).GetClassAdWithMaxSize(ctx, maxReadRequestSize)
	if err != nil {
		return fmt.Errorf("audit read: request: %w", err)
	}
	req := readRequest(reqAd)
	if err := access(); err != nil {
		return sendHeader(ctx, c, Header{Error: err.Error()})
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return sendHeader(ctx, c, Header{Error: fmt.Sprintf("too many audit readers (at most %d)", cap(s.slots))})
	}

	st := s.j.Stats()
	h := Header{
		StreamID:      st.StreamID,
		OldestSeq:     st.OldestSeq,
		HeadSeq:       st.Seq,
		RotationSeq:   st.RotationSeq,
		StreamChanged: req.StreamID != "" && req.StreamID != st.StreamID,
	}
	from := max(req.FromSeq, 1)
	if st.OldestSeq > 0 && from < st.OldestSeq {
		h.Gap, h.GapFirstSeq, h.GapLastSeq = true, from, st.OldestSeq-1
		from = st.OldestSeq
	}
	var r *Reader
	if req.Follow {
		r, err = s.j.Follow(from)
	} else {
		r, err = NewReader(s.j.Path(), from)
	}
	if err != nil {
		return sendHeader(ctx, c, Header{Error: err.Error()})
	}
	defer func() { _ = r.Close() }()
	if err := sendHeader(ctx, c, h); err != nil {
		return err
	}
	return s.stream(ctx, c, r, req)
}

// stream sends the reader's records in batches.
func (s *ReadServer) stream(ctx context.Context, c *cedarserver.Conn, r *Reader, req ReadRequest) error {
	var batch [][]byte
	size := 0
	flush := func() error {
		err := sendBatch(ctx, c, batch)
		batch, size = batch[:0], 0
		return err
	}
	for {
		l, ok, err := r.TryNext()
		if err != nil && !errors.Is(err, io.EOF) {
			if len(batch) > 0 {
				_ = flush()
			}
			_ = sendMarker(ctx, c, batchError, err.Error())
			return err
		}
		if ok {
			if l.Ad == nil {
				continue
			}
			if len(batch) > 0 && (len(batch) >= req.MaxRecords || size+len(l.Raw) > req.MaxBytes) {
				if err := flush(); err != nil {
					return err
				}
			}
			batch = append(batch, l.Raw)
			size += len(l.Raw)
			continue
		}
		// Caught up.
		if len(batch) > 0 {
			if err := flush(); err != nil {
				return err
			}
		}
		if !req.Follow {
			return sendMarker(ctx, c, batchEnd, "")
		}
		wctx, cancel := context.WithTimeout(ctx, time.Duration(s.keepalive.Load()))
		err = r.WaitMore(wctx)
		cancel()
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, context.DeadlineExceeded):
			if err := sendMarker(ctx, c, batchKeepalive, ""); err != nil {
				return nil // the client has gone
			}
		case errors.Is(err, ErrClosed):
			return sendMarker(ctx, c, batchEnd, "")
		default:
			return err
		}
	}
}

func sendHeader(ctx context.Context, c *cedarserver.Conn, h Header) error {
	m := message.NewMessageForStream(c.Stream)
	if err := m.PutClassAd(ctx, h.ad()); err != nil {
		return err
	}
	return m.FinishMessage(ctx)
}

func sendBatch(ctx context.Context, c *cedarserver.Conn, lines [][]byte) error {
	m := message.NewMessageForStream(c.Stream)
	if err := m.PutInt(ctx, len(lines)); err != nil {
		return err
	}
	for _, l := range lines {
		if err := m.PutStringBytes(ctx, l); err != nil {
			return err
		}
	}
	return m.FinishMessage(ctx)
}

func sendMarker(ctx context.Context, c *cedarserver.Conn, n int, text string) error {
	m := message.NewMessageForStream(c.Stream)
	if err := m.PutInt(ctx, n); err != nil {
		return err
	}
	if n == batchError {
		if err := m.PutString(ctx, text); err != nil {
			return err
		}
	}
	return m.FinishMessage(ctx)
}

// ReadCallbacks receive what ReadRemote reads. A callback that returns an
// error ends the read with it. Nil callbacks are skipped.
type ReadCallbacks struct {
	// Header receives the server's header, before any record.
	Header func(Header) error
	// Line receives each record: the exact line, newline included.
	Line func(raw []byte) error
	// Batch is called with the size of each batch, before its lines.
	Batch func(n int) error
	// Keepalive is called for each keepalive of a following read.
	Keepalive func() error
}

// ErrReadRefused wraps the reason a server gave for refusing a read.
var ErrReadRefused = errors.New("audit read refused")

// ReadRemote reads the audit journal of the daemon at addr over AUDIT_READ,
// authenticating with sec (its Command is set to AUDIT_READ). It returns nil
// once the server ends the read: at once when caught up, or, with
// req.Follow, when the journal closes. A following read otherwise lasts
// until ctx ends, when ReadRemote returns ctx's error.
func ReadRemote(ctx context.Context, addr string, sec *security.SecurityConfig, req ReadRequest, cb ReadCallbacks) error {
	if sec == nil {
		return errors.New("audit: ReadRemote needs a security configuration")
	}
	cs := *sec
	cs.Command = commands.AUDIT_READ
	cl, err := tracehook.ConnectAndAuthenticate(ctx, addr, &cs)
	if err != nil {
		return fmt.Errorf("audit: connect to %s: %w", addr, err)
	}
	defer func() { _ = cl.Close() }()
	// Reads block; closing the connection ends them when ctx does.
	stop := context.AfterFunc(ctx, func() { _ = cl.Close() })
	defer stop()
	wrap := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	st := cl.GetStream()
	out := message.NewMessageForStream(st)
	if err := out.PutClassAd(ctx, req.ad()); err != nil {
		return wrap(fmt.Errorf("audit: send request: %w", err))
	}
	if err := out.FinishMessage(ctx); err != nil {
		return wrap(fmt.Errorf("audit: send request: %w", err))
	}
	hdrAd, err := message.NewMessageFromStream(st).GetClassAd(ctx)
	if err != nil {
		return wrap(fmt.Errorf("audit: read header: %w", err))
	}
	h := headerFromAd(hdrAd)
	if cb.Header != nil {
		if err := cb.Header(h); err != nil {
			return err
		}
	}
	if h.Error != "" {
		return fmt.Errorf("%w: %s", ErrReadRefused, h.Error)
	}
	for {
		m := message.NewMessageFromStream(st)
		n, err := m.GetInt(ctx)
		if err != nil {
			return wrap(fmt.Errorf("audit: read batch: %w", err))
		}
		switch {
		case n == batchEnd:
			return nil
		case n == batchError:
			text, _ := m.GetString(ctx)
			return fmt.Errorf("audit: the server ended the read: %s", text)
		case n == batchKeepalive:
			if cb.Keepalive != nil {
				if err := cb.Keepalive(); err != nil {
					return err
				}
			}
			continue
		case n < 0:
			return fmt.Errorf("audit: bad batch count %d", n)
		}
		if cb.Batch != nil {
			if err := cb.Batch(n); err != nil {
				return err
			}
		}
		for i := 0; i < n; i++ {
			s, err := m.GetString(ctx)
			if err != nil {
				return wrap(fmt.Errorf("audit: read record: %w", err))
			}
			if cb.Line != nil {
				if err := cb.Line([]byte(s)); err != nil {
					return err
				}
			}
		}
	}
}
