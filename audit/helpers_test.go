package audit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
)

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Unix(1_800_000_000, 0)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// scriptRand returns its scripted values in turn (mod n), then 0.
type scriptRand struct {
	mu   sync.Mutex
	vals []int
}

func (r *scriptRand) IntN(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.vals) == 0 {
		return 0
	}
	v := r.vals[0]
	r.vals = r.vals[1:]
	return v % n
}

// gate blocks the writer before each batch until released.
type gate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (g *gate) hook() {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.release
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		Path:          filepath.Join(t.TempDir(), "TestAuditLog"),
		Compression:   CompressNone, // tests that compress say so
		FlushInterval: time.Hour,    // tests write with Flush
		SessionKey:    []byte("test-session-key"),
		Host:          "host.example.org",
		Subsys:        "TEST",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Rand:          &scriptRand{},
		Now:           newClock().Now,
	}
}

func mustOpen(t *testing.T, opts Options) *Journal {
	t.Helper()
	j, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return j
}

func flush(t *testing.T, j *Journal) {
	t.Helper()
	if err := j.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func mustClose(t *testing.T, j *Journal) {
	t.Helper()
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// readLines returns every line of the journal at path, in order.
func readLines(t *testing.T, path string, from int64) []Line {
	t.Helper()
	r, err := NewReader(path, from)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	defer func() { _ = r.Close() }()
	var out []Line
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, l)
	}
}

func ofType(lines []Line, typ string) []*classad.ClassAd {
	var out []*classad.ClassAd
	for _, l := range lines {
		if l.Ad != nil && adString(l.Ad, AttrType) == typ {
			out = append(out, l.Ad)
		}
	}
	return out
}

// journalFiles returns the journal's files: rotated ones and the active one.
func journalFiles(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(matches)
	return matches
}

func highEvent(i int) cedaraudit.Event {
	return cedaraudit.Event{
		Type:          cedaraudit.SessionCreated,
		Outcome:       cedaraudit.Success,
		Direction:     cedaraudit.Inbound,
		Peer:          fmt.Sprintf("10.0.0.%d:9618", i),
		Authenticated: true,
		AuthMethod:    "IDTOKENS",
		User:          "alice@example.org",
	}
}

func lowEvent(i int) cedaraudit.Event {
	return cedaraudit.Event{
		Type:          cedaraudit.AuthzAllowed,
		Outcome:       cedaraudit.Success,
		Direction:     cedaraudit.Inbound,
		Peer:          fmt.Sprintf("10.0.1.%d:9618", i),
		Command:       1112,
		Levels:        []string{"WRITE"},
		Authenticated: true,
	}
}

func peers(ads []*classad.ClassAd) []string {
	var out []string
	for _, ad := range ads {
		out = append(out, adString(ad, AttrPeer))
	}
	return out
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	return b
}
