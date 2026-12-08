package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/golang-htcondor/audit"
)

const auditReader = "reader@pool"

// startAuditReadServer serves a daemon with a journal; auditReader holds
// DAEMON, everyone READ.
func startAuditReadServer(t *testing.T, knobs map[string]string) *authzServer {
	t.Helper()
	all := map[string]string{
		"LOG":          t.TempDir(),
		"ALLOW_READ":   "*",
		"ALLOW_DAEMON": auditReader,
	}
	for k, v := range knobs {
		all[k] = v
	}
	as := startAuthzServer(t, all, nil)
	if as.d.Audit() == nil || as.az.auditRead == nil {
		t.Fatal("daemon has no audit journal or no AUDIT_READ server")
	}
	return as
}

// record writes n events to the daemon's journal and syncs them.
func (as *authzServer) record(n int) {
	as.t.Helper()
	j := as.d.Audit()
	for i := 0; i < n; i++ {
		j.Record(context.Background(), cedaraudit.Event{
			Type:    cedaraudit.SessionCreated,
			Outcome: cedaraudit.Success,
			Peer:    fmt.Sprintf("192.0.2.%d:9618", i%250),
			User:    "padding-padding-padding-padding@pool",
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := j.Flush(ctx); err != nil {
		as.t.Fatal(err)
	}
}

// rotateTo records events until the journal has rotated at least rot times.
func (as *authzServer) rotateTo(rot int64) {
	as.t.Helper()
	for as.d.Audit().Stats().RotationSeq < rot {
		as.record(5)
	}
}

type readResult struct {
	header  audit.Header
	lines   [][]byte
	batches []int
	bytes   []int
}

func (as *authzServer) read(identity string, req audit.ReadRequest) (readResult, error) {
	as.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var res readResult
	err := audit.ReadRemote(ctx, as.addr, as.as(identity), req, audit.ReadCallbacks{
		Header: func(h audit.Header) error { res.header = h; return nil },
		Batch: func(n int) error {
			res.batches = append(res.batches, n)
			res.bytes = append(res.bytes, 0)
			return nil
		},
		Line: func(raw []byte) error {
			res.lines = append(res.lines, raw)
			res.bytes[len(res.bytes)-1] += len(raw)
			return nil
		},
	})
	return res, err
}

// checkLines parses lines and checks they are consecutive records whose
// hash chain holds; it returns their Seq.
func checkLines(t *testing.T, lines [][]byte) []int64 {
	t.Helper()
	var seqs []int64
	for i, raw := range lines {
		if len(raw) == 0 || raw[len(raw)-1] != '\n' {
			t.Fatalf("line %d is not a whole line: %q", i, raw)
		}
		ad, err := audit.ParseLine(raw)
		if err != nil {
			t.Fatalf("line %d does not parse: %v", i, err)
		}
		seq, _ := ad.EvaluateAttrInt("Seq")
		if i > 0 {
			if seq != seqs[i-1]+1 {
				t.Fatalf("Seq %d follows %d", seq, seqs[i-1])
			}
			sum := sha256.Sum256(lines[i-1])
			if prev, _ := ad.EvaluateAttrString("PrevHash"); prev != hex.EncodeToString(sum[:]) {
				t.Fatalf("Seq %d: PrevHash does not match the line before", seq)
			}
		}
		seqs = append(seqs, seq)
	}
	return seqs
}

// A DAEMON identity reads the whole journal, and the bytes chain.
func TestAuditReadAll(t *testing.T) {
	as := startAuditReadServer(t, nil)
	as.record(20)
	res, err := as.read(auditReader, audit.ReadRequest{FromSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	h := res.header
	st := as.d.Audit().Stats()
	if h.StreamID != st.StreamID || h.OldestSeq != 1 || h.HeadSeq < 21 || h.StreamChanged || h.Gap {
		t.Errorf("header %+v, journal %+v", h, st)
	}
	seqs := checkLines(t, res.lines)
	if seqs[0] != 1 || seqs[len(seqs)-1] < h.HeadSeq {
		t.Errorf("read Seq %d-%d, head %d", seqs[0], seqs[len(seqs)-1], h.HeadSeq)
	}
}

// The daemon reads a journal whose rotated files are gzip, from before a
// change of AUDIT_LOG_COMPRESS, and zstd, its default, in one stream.
func TestAuditReadMixedCompression(t *testing.T) {
	logDir := t.TempDir()
	j, err := audit.Open(audit.Options{
		Path: filepath.Join(logDir, "TestdAuditLog"), MaxSize: 2000, MaxNum: 100,
		Compression: audit.CompressGzip, SessionKey: []byte("k"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; j.Stats().RotationSeq < 3; i++ {
		j.Record(context.Background(), cedaraudit.Event{Type: cedaraudit.SessionCreated, Outcome: cedaraudit.Success, Peer: fmt.Sprintf("192.0.2.%d:9618", i%250)})
		if err := j.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	as := startAuditReadServer(t, map[string]string{"LOG": logDir, "MAX_TESTD_AUDIT_LOG": "2000", "MAX_NUM_TESTD_AUDIT_LOG": "100"})
	as.rotateTo(as.d.Audit().Stats().RotationSeq + 3)
	res, err := as.read(auditReader, audit.ReadRequest{FromSeq: 1, MaxRecords: audit.MaxReadMaxRecords})
	if err != nil {
		t.Fatal(err)
	}
	seqs := checkLines(t, res.lines)
	if seqs[0] != 1 || seqs[len(seqs)-1] < res.header.HeadSeq {
		t.Errorf("read Seq %d-%d, head %d", seqs[0], seqs[len(seqs)-1], res.header.HeadSeq)
	}
	gz, _ := filepath.Glob(filepath.Join(logDir, "TestdAuditLog.*.gz"))
	if len(gz) < 3 {
		t.Errorf("gzip files %v", gz)
	}
}

// A READ identity cannot read the journal.
func TestAuditReadRefusesRead(t *testing.T) {
	as := startAuditReadServer(t, nil)
	res, err := as.read("alice@pool", audit.ReadRequest{FromSeq: 1})
	if err == nil || len(res.lines) > 0 || res.header.StreamID != "" {
		t.Errorf("READ identity read %d lines, header %+v, error %v", len(res.lines), res.header, err)
	}
	as.expectRecord("PERMISSION DENIED", map[string]string{"command": "AUDIT_READ"})
}

// A FromSeq the journal no longer holds is reported as a gap, and the read
// starts at the oldest record; the daemon ad names the oldest.
func TestAuditReadGap(t *testing.T) {
	as := startAuditReadServer(t, map[string]string{"MAX_TESTD_AUDIT_LOG": "2000", "MAX_NUM_TESTD_AUDIT_LOG": "1"})
	as.rotateTo(3)
	oldest := as.d.Audit().Stats().OldestSeq
	if oldest <= 1 {
		t.Fatalf("OldestSeq %d after 3 rotations", oldest)
	}
	res, err := as.read(auditReader, audit.ReadRequest{FromSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if h := res.header; !h.Gap || h.GapFirstSeq != 1 || h.GapLastSeq != oldest-1 || h.OldestSeq != oldest {
		t.Errorf("header %+v, oldest %d", h, oldest)
	}
	if seqs := checkLines(t, res.lines); seqs[0] != oldest {
		t.Errorf("read starts at %d, want %d", seqs[0], oldest)
	}
	ad := classad.New()
	as.d.PublishAd(ad)
	if got, _ := ad.EvaluateAttrInt("AuditSeqOldest"); got != oldest {
		t.Errorf("AuditSeqOldest %d, want %d", got, oldest)
	}
}

// A StreamId the journal does not have is reported.
func TestAuditReadStreamChanged(t *testing.T) {
	as := startAuditReadServer(t, nil)
	res, err := as.read(auditReader, audit.ReadRequest{StreamID: "some-other-stream", FromSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !res.header.StreamChanged {
		t.Errorf("header %+v", res.header)
	}
	res, err = as.read(auditReader, audit.ReadRequest{StreamID: as.d.Audit().Stats().StreamID, FromSeq: 1})
	if err != nil || res.header.StreamChanged {
		t.Errorf("the journal's own StreamId: %+v, %v", res.header, err)
	}
}

// Batches respect MaxRecords and MaxBytes.
func TestAuditReadBatchLimits(t *testing.T) {
	as := startAuditReadServer(t, nil)
	as.record(30)
	res, err := as.read(auditReader, audit.ReadRequest{FromSeq: 1, MaxRecords: 4})
	if err != nil {
		t.Fatal(err)
	}
	full := 0
	for _, n := range res.batches {
		if n > 4 {
			t.Errorf("batch of %d records, limit 4", n)
		}
		if n == 4 {
			full++
		}
	}
	if full < 5 {
		t.Errorf("batches %v", res.batches)
	}
	checkLines(t, res.lines)

	res, err = as.read(auditReader, audit.ReadRequest{FromSeq: 1, MaxBytes: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range res.bytes {
		if b > 1000 && res.batches[i] > 1 {
			t.Errorf("batch %d: %d records in %d bytes, limit 1000", i, res.batches[i], b)
		}
	}
	if len(res.batches) < 5 {
		t.Errorf("batches %v for %d lines", res.batches, len(res.lines))
	}
	checkLines(t, res.lines)
}

// follower runs a following read in the background.
type follower struct {
	lines      chan []byte
	keepalives chan struct{}
	header     chan audit.Header
	done       chan error
	cancel     context.CancelFunc
}

func (as *authzServer) follow(req audit.ReadRequest) *follower {
	as.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f := &follower{
		lines:      make(chan []byte, 10000),
		keepalives: make(chan struct{}, 1000),
		header:     make(chan audit.Header, 1),
		done:       make(chan error, 1),
		cancel:     cancel,
	}
	req.Follow = true
	sec := as.as(auditReader)
	go func() {
		f.done <- audit.ReadRemote(ctx, as.addr, sec, req, audit.ReadCallbacks{
			Header:    func(h audit.Header) error { f.header <- h; return nil },
			Line:      func(raw []byte) error { f.lines <- raw; return nil },
			Keepalive: func() error { f.keepalives <- struct{}{}; return nil },
		})
	}()
	as.t.Cleanup(cancel)
	return f
}

// next returns the next line the follower read.
func (f *follower) next(t *testing.T) []byte {
	t.Helper()
	select {
	case l := <-f.lines:
		return l
	case err := <-f.done:
		t.Fatalf("follow ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("no record followed")
	}
	return nil
}

// A following read gets records written after it caught up, across a
// rotation, and keepalives while there are none.
func TestAuditReadFollow(t *testing.T) {
	as := startAuditReadServer(t, map[string]string{"MAX_TESTD_AUDIT_LOG": "3000", "MAX_NUM_TESTD_AUDIT_LOG": "5"})
	as.az.auditRead.SetKeepalive(20 * time.Millisecond)
	as.record(3)
	f := as.follow(audit.ReadRequest{FromSeq: 1})
	head := as.d.Audit().Stats().Seq
	var lines [][]byte
	for {
		lines = append(lines, f.next(t))
		if ad, _ := audit.ParseLine(lines[len(lines)-1]); ad != nil {
			if s, _ := ad.EvaluateAttrInt("Seq"); s >= head {
				break
			}
		}
	}
	select {
	case <-f.keepalives:
	case <-time.After(20 * time.Second):
		t.Fatal("no keepalive while caught up")
	}

	rot := as.d.Audit().Stats().RotationSeq
	as.rotateTo(rot + 2)
	as.record(1)
	head = as.d.Audit().Stats().Seq
	for {
		lines = append(lines, f.next(t))
		ad, _ := audit.ParseLine(lines[len(lines)-1])
		if s, _ := ad.EvaluateAttrInt("Seq"); s >= head {
			break
		}
	}
	checkLines(t, lines)
	rotated := 0
	for _, l := range lines {
		if strings.Contains(string(l), `Position = "start"`) {
			rotated++
		}
	}
	if rotated < 2 {
		t.Errorf("followed %d rotations, want 2", rotated)
	}
	f.cancel()
	if err := <-f.done; !errors.Is(err, context.Canceled) {
		t.Errorf("follow ended with %v", err)
	}
}

// Readers beyond the limit are refused while the others read.
func TestAuditReadConcurrencyCap(t *testing.T) {
	as := startAuditReadServer(t, nil)
	var fs []*follower
	for i := 0; i < audit.DefaultMaxReaders; i++ {
		f := as.follow(audit.ReadRequest{FromSeq: 1})
		select {
		case h := <-f.header:
			if h.Error != "" {
				t.Fatalf("reader %d refused: %s", i, h.Error)
			}
		case err := <-f.done:
			t.Fatalf("reader %d ended: %v", i, err)
		case <-time.After(20 * time.Second):
			t.Fatalf("reader %d got no header", i)
		}
		fs = append(fs, f)
	}
	_, err := as.read(auditReader, audit.ReadRequest{FromSeq: 1})
	if !errors.Is(err, audit.ErrReadRefused) {
		t.Errorf("reader beyond the limit: %v", err)
	}
	var wg sync.WaitGroup
	for _, f := range fs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.cancel()
			<-f.done
		}()
	}
	wg.Wait()
}
