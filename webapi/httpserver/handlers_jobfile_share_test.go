package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/jobfile"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// localJobConn stands in for the condor_ssh_to_job transport: a session
// runs its command under the local /bin/sh with _CONDOR_SCRATCH_DIR set,
// which is what the job's sshd does. Everything about the transport is
// mocked; the command that reads the file is the real one.
type localJobConn struct {
	scratch string
	hooks   *jobHooks
	once    sync.Once
	done    chan struct{}
}

// jobHooks lets a test change what the job does with each command.
type jobHooks struct {
	mu   sync.Mutex
	wrap func(cmd string) string
}

func (h *jobHooks) set(wrap func(string) string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wrap = wrap
}

func (h *jobHooks) apply(cmd string) string {
	if h == nil {
		return cmd
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.wrap == nil {
		return cmd
	}
	return h.wrap(cmd)
}

func (c *localJobConn) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not supported")
}

func (c *localJobConn) OpenSession(context.Context) (jobssh.JobSession, error) {
	return &localJobSession{scratch: c.scratch, hooks: c.hooks}, nil
}

func (c *localJobConn) Run(context.Context, string) (string, error) {
	return "", errors.New("not supported")
}

func (c *localJobConn) Wait() error { <-c.done; return nil }

func (c *localJobConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

type localJobSession struct {
	scratch string
	hooks   *jobHooks
	cmd     *exec.Cmd
	stdout  io.Reader
}

func (s *localJobSession) ensure() *exec.Cmd {
	if s.cmd == nil {
		s.cmd = exec.CommandContext(context.Background(), "/bin/sh")
		s.cmd.Env = []string{"_CONDOR_SCRATCH_DIR=" + s.scratch, "PATH=" + os.Getenv("PATH")}
	}
	return s.cmd
}

func (s *localJobSession) StdoutPipe() (io.Reader, error) {
	r, err := s.ensure().StdoutPipe()
	s.stdout = r
	return r, err
}

func (s *localJobSession) Start(cmd string) error {
	c := s.ensure()
	c.Args = []string{"/bin/sh", "-c", s.hooks.apply(cmd)}
	return c.Start()
}

func (s *localJobSession) Close() error {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
	return nil
}

func (s *localJobSession) RequestPty(string, int, int, ssh.TerminalModes) error {
	return errors.ErrUnsupported
}
func (s *localJobSession) WindowChange(int, int) error        { return errors.ErrUnsupported }
func (s *localJobSession) Shell() error                       { return errors.ErrUnsupported }
func (s *localJobSession) RequestSubsystem(string) error      { return errors.ErrUnsupported }
func (s *localJobSession) Signal(ssh.Signal) error            { return errors.ErrUnsupported }
func (s *localJobSession) Wait() error                        { return s.cmd.Wait() }
func (s *localJobSession) StdinPipe() (io.WriteCloser, error) { return nil, errors.ErrUnsupported }
func (s *localJobSession) StderrPipe() (io.Reader, error)     { return nil, errors.ErrUnsupported }

type jobFileFixture struct {
	*twoOwnerFixture
	scratch string
	keys    chan jobssh.Key
	hooks   *jobHooks
}

// jobFileServer is the two-owner REST server with alice's job 5.0
// running, bob's 6.0 running, and a local directory standing in for the
// jobs' scratch directory.
func jobFileServer(t *testing.T) *jobFileFixture {
	t.Helper()
	f := twoOwnerScheddServer(t)
	f.schedd.AddJobs(fakeschedd.JobAd(5, 0, "alice", 2), fakeschedd.JobAd(6, 0, "bob", 2))

	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o750); err != nil {
		t.Fatal(err)
	}
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("pixels")...)
	for name, data := range map[string][]byte{
		"shot.png":     png,
		"page.html":    []byte("<script>alert(1)</script>"),
		"big.log":      []byte(strings.Repeat("x", 4096)),
		"../outside":   []byte("not served"),
		"run/out.json": []byte(`{"ok":true}`),
	} {
		p := filepath.Join(scratch, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(scratch, "escape")); err != nil {
		t.Fatal(err)
	}

	keys := make(chan jobssh.Key, 16)
	hooks := &jobHooks{}
	cache, err := jobssh.NewCache(jobssh.Options{Dial: func(_ context.Context, key jobssh.Key) (jobssh.Conn, error) {
		select {
		case keys <- key:
		default:
		}
		return &localJobConn{scratch: scratch, hooks: hooks, done: make(chan struct{})}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	f.s.jobSSHCache = cache
	f.s.jobFileMaxBytes = 1024
	return &jobFileFixture{twoOwnerFixture: f, scratch: scratch, keys: keys, hooks: hooks}
}

func (f *jobFileFixture) token(t *testing.T, cluster int, file string, authz []string) string {
	t.Helper()
	tok, err := f.s.signShareToken(shareurl.Payload{
		Cluster: cluster, Owner: "alice", Exp: time.Now().Add(time.Hour).Unix(),
		Kind: shareurl.KindJobFile, File: file, Authz: authz,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func noAuth(*http.Request) {}

var readWrite = []string{"READ", "WRITE"}

func TestSharedJobFileStreamsTheFile(t *testing.T) {
	f := jobFileServer(t)
	w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+f.token(t, 5, "shot.png", readWrite), "", noAuth)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	want, _ := os.ReadFile(filepath.Join(f.scratch, "shot.png"))
	if w.Body.String() != string(want) {
		t.Fatalf("body %q, want %q", w.Body.String(), want)
	}
	h := w.Header()
	for k, v := range map[string]string{
		"Content-Type":           "image/png",
		"Content-Disposition":    "inline; filename=shot.png",
		"Content-Length":         "14",
		"X-Content-Type-Options": "nosniff",
		"Cache-Control":          "no-store",
	} {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	if !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("no sandbox CSP: %q", h.Get("Content-Security-Policy"))
	}

	// The transport is opened as the URL's owner, with a credential this
	// server minted for them.
	select {
	case key := <-f.keys:
		if key.Owner != "alice@test.domain" || key.Cluster != 5 || key.Credential != jobTransportMintedWrite {
			t.Errorf("transport opened as %+v", key)
		}
	default:
		t.Error("no transport was opened")
	}
}

func TestSharedJobFileHeadDoesNotStream(t *testing.T) {
	f := jobFileServer(t)
	w := f.do(t, http.MethodHead, "/api/v1/share/jobfile?t="+f.token(t, 5, "run/out.json", readWrite), "", noAuth)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 || w.Header().Get("Content-Length") != "11" ||
		w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("HEAD answered %q with %v", w.Body.String(), w.Header())
	}
}

// Content the job wrote must never be rendered as a page on this origin.
func TestSharedJobFileServesActiveContentAsADownload(t *testing.T) {
	f := jobFileServer(t)
	w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+f.token(t, 5, "page.html", readWrite), "", noAuth)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if d := w.Header().Get("Content-Disposition"); !strings.HasPrefix(d, "attachment") {
		t.Errorf("Content-Disposition = %q", d)
	}
}

func TestSharedJobFileRefusals(t *testing.T) {
	f := jobFileServer(t)
	cases := []struct {
		name    string
		tok     string
		status  int
		mention string
	}{
		{"missing file", f.token(t, 5, "nope.png", readWrite), http.StatusNotFound, "does not exist"},
		{"symlink out", f.token(t, 5, "escape", readWrite), http.StatusForbidden, "outside"},
		{"directory", f.token(t, 5, "run", readWrite), http.StatusForbidden, "not a regular file"},
		{"too large", f.token(t, 5, "big.log", readWrite), http.StatusRequestEntityTooLarge, "1024-byte limit"},
		{"dot-dot in token", f.token(t, 5, "../outside", readWrite), http.StatusForbidden, "'..'"},
		{"idle job", f.token(t, 1, "shot.png", readWrite), http.StatusConflict, "not running"},
		{"not the owner's job", f.token(t, 6, "shot.png", readWrite), http.StatusNotFound, "not found"},
		{"no WRITE", f.token(t, 5, "shot.png", []string{"READ"}), http.StatusForbidden, "does not authorize"},
		{"output token", mintToken(t, f.s.Handler, shareurl.KindOutput, time.Now().Add(time.Hour)), http.StatusUnauthorized, "Invalid or expired"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+c.tok, "", noAuth)
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.mention) {
				t.Fatalf("status %d (want %d), body %s (want it to mention %q)", w.Code, c.status, w.Body.String(), c.mention)
			}
		})
	}
}

func TestSharedJobFileRefusedWhereSSHToJobIsOff(t *testing.T) {
	f := jobFileServer(t)
	f.s.sshToJobOff.Store(true)
	w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+f.token(t, 5, "shot.png", readWrite), "", noAuth)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "HTTP_API_SSH_TO_JOB") {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestJobFileShareMintsARedeemableURL(t *testing.T) {
	f := jobFileServer(t)
	alice := f.bearer(t, "alice")

	w := f.do(t, http.MethodPost, "/api/v1/jobs/5.0/jobfile/share", `{"path":"./shot.png","ttl_seconds":60}`, alice)
	if w.Code != http.StatusOK {
		t.Fatalf("mint: status %d: %s", w.Code, w.Body.String())
	}
	var resp ShareJobFileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Path != "shot.png" || resp.ContentType != "image/png" || resp.TTLSeconds != 60 || resp.Owner != "alice" {
		t.Errorf("response %+v", resp)
	}
	u, err := url.Parse(resp.URL)
	if err != nil || u.Path != "/api/v1/share/jobfile" {
		t.Fatalf("URL %q", resp.URL)
	}
	p, err := f.s.verifyShareToken(u.Query().Get("t"), shareurl.KindJobFile)
	if err != nil || p.File != "shot.png" || p.Cluster != 5 || p.Owner != "alice" {
		t.Fatalf("token %+v, %v", p, err)
	}

	got := f.do(t, http.MethodGet, u.RequestURI(), "", noAuth)
	if got.Code != http.StatusOK || got.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("redeem: status %d: %s", got.Code, got.Body.String())
	}
}

func TestJobFileShareMintRefusals(t *testing.T) {
	f := jobFileServer(t)
	alice := f.bearer(t, "alice")
	cases := []struct {
		name, path, body string
		status           int
		mention          string
	}{
		{"absolute path", "/api/v1/jobs/5.0/jobfile/share", `{"path":"/etc/passwd"}`, http.StatusBadRequest, "absolute"},
		{"dot-dot", "/api/v1/jobs/5.0/jobfile/share", `{"path":"a/../../x"}`, http.StatusBadRequest, "'..'"},
		{"no path", "/api/v1/jobs/5.0/jobfile/share", `{}`, http.StatusBadRequest, "required"},
		{"somebody else's job", "/api/v1/jobs/6.0/jobfile/share", `{"path":"x"}`, http.StatusNotFound, "not found"},
		{"idle job", "/api/v1/jobs/1.0/jobfile/share", `{"path":"x"}`, http.StatusConflict, "not running"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := f.do(t, http.MethodPost, c.path, c.body, alice)
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.mention) {
				t.Fatalf("status %d (want %d), body %s (want it to mention %q)", w.Code, c.status, w.Body.String(), c.mention)
			}
		})
	}
}

// A capture made by an exec call with stdout='url' is redeemed under the
// type signed into its URL, as stdout.<ext>, and a type outside the
// served set is refused even though it verifies.
func TestSharedJobFileServesACapturedStdout(t *testing.T) {
	f := jobFileServer(t)
	name, err := jobfile.NewStdoutName(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := jobfile.StdoutCommand(`printf '<b>hi</b>'`, name, f.s.jobFileLimit())
	if err != nil {
		t.Fatal(err)
	}
	c := exec.CommandContext(context.Background(), "/bin/sh", "-c", wrapped) //nolint:gosec // stands in for the job's sshd
	c.Dir = f.scratch
	c.Env = []string{"_CONDOR_SCRATCH_DIR=" + f.scratch, "PATH=" + os.Getenv("PATH")}
	if out, err := c.Output(); err != nil {
		t.Fatalf("capture: %v (%s)", err, out)
	}
	typed := func(ct string) string {
		tok, err := f.s.signShareToken(shareurl.Payload{
			Cluster: 5, Owner: "alice", Exp: time.Now().Add(time.Hour).Unix(),
			Kind: shareurl.KindJobFile, File: jobfile.StdoutPath(name), Type: ct, Authz: readWrite,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	for ct, want := range map[string][2]string{
		"text/plain; charset=utf-8": {"text/plain; charset=utf-8", "inline; filename=stdout.txt"},
		"application/octet-stream":  {"application/octet-stream", "attachment; filename=stdout.bin"},
	} {
		w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+typed(ct), "", noAuth)
		if w.Code != http.StatusOK || w.Body.String() != "<b>hi</b>" {
			t.Fatalf("%s: status %d, body %q", ct, w.Code, w.Body.String())
		}
		h := w.Header()
		if h.Get("Content-Type") != want[0] || h.Get("Content-Disposition") != want[1] ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Errorf("%s: headers %v", ct, h)
		}
	}
	for _, ct := range []string{"text/html", "image/svg+xml"} {
		if w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+typed(ct), "", noAuth); w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", ct, w.Code)
		}
	}
}

// stall has the job send the header and then nothing for a while.
func stall(cmd string) string {
	return "(" + cmd + `) | { IFS= read -r l; printf "%s\n" "$l"; exec sleep 3; }`
}

// dribble has the job send the header and then a byte every 100ms.
func dribble(cmd string) string {
	return "(" + cmd + `) | { IFS= read -r l; printf "%s\n" "$l"; i=0; while [ $i -lt 40 ]; do printf x; sleep 0.1; i=$((i+1)); done; }`
}

// heldFiles writes n small files for downloads to hold open, and
// returns a token for each.
func (f *jobFileFixture) heldFiles(t *testing.T, n int) []string {
	t.Helper()
	var toks []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("held%d.txt", i)
		if err := os.WriteFile(filepath.Join(f.scratch, name), []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		toks = append(toks, f.token(t, 5, name, readWrite))
	}
	return toks
}

// waitInFlight waits for the gate to count url and job downloads.
func (f *jobFileFixture) waitInFlight(t *testing.T, tok string, url, job int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		u, j := f.s.jobFileGate.inFlight(tok, "/5.0")
		if u == url && j == job {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in flight: %d for the URL, %d for the job; want %d and %d", u, j, url, job)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Downloads at once are limited per URL and per job, below what one
// connection into the job carries, and a refused one is told to retry.
func TestSharedJobFileLimitsDownloadsAtOnce(t *testing.T) {
	f := jobFileServer(t)
	f.hooks.set(stall)
	f.s.jobFileTiming = jobFileTiming{idle: 2 * time.Second}
	toks := f.heldFiles(t, jobFileMaxPerJob+1)
	get := func(tok string) *httptest.ResponseRecorder {
		return f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+tok, "", noAuth)
	}
	var wg sync.WaitGroup
	hold := func(tok string) {
		wg.Add(1)
		go func() { defer wg.Done(); get(tok) }()
	}

	for i := 0; i < jobFileMaxPerURL; i++ {
		hold(toks[0])
	}
	f.waitInFlight(t, toks[0], jobFileMaxPerURL, jobFileMaxPerURL)
	if w := get(toks[0]); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), "This URL") {
		t.Errorf("one more of the same URL: %d %s", w.Code, w.Body.String())
	}
	for i := 1; i <= jobFileMaxPerJob-jobFileMaxPerURL; i++ {
		hold(toks[i])
	}
	f.waitInFlight(t, toks[0], jobFileMaxPerURL, jobFileMaxPerJob)
	if w := get(toks[jobFileMaxPerJob]); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "This job") {
		t.Errorf("one more from the same job: %d %s", w.Code, w.Body.String())
	}
	wg.Wait()
	f.waitInFlight(t, toks[0], 0, 0)
	f.hooks.set(nil)
	if w := get(toks[jobFileMaxPerJob]); w.Code != http.StatusOK || w.Body.String() != "0123456789" {
		t.Errorf("after the others finished: %d %q", w.Code, w.Body.String())
	}
}

// A download whose job stops sending is ended after the idle limit, not
// when the job ends.
func TestSharedJobFileGivesUpOnAnIdleJob(t *testing.T) {
	f := jobFileServer(t)
	f.hooks.set(stall)
	f.s.jobFileTiming = jobFileTiming{idle: 300 * time.Millisecond}
	tok := f.heldFiles(t, 1)[0]
	start := time.Now()
	w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+tok, "", noAuth)
	if took := time.Since(start); took > 2500*time.Millisecond || w.Body.Len() != 0 {
		t.Errorf("took %s and sent %q; want it cut off at the idle limit", took, w.Body.String())
	}
	f.waitInFlight(t, tok, 0, 0)
}

// A download has an overall time limit, even while bytes keep coming.
func TestSharedJobFileTimeLimit(t *testing.T) {
	f := jobFileServer(t)
	if err := os.WriteFile(filepath.Join(f.scratch, "slow.txt"), make([]byte, 40), 0o600); err != nil {
		t.Fatal(err)
	}
	f.hooks.set(dribble)
	f.s.jobFileTiming = jobFileTiming{base: 500 * time.Millisecond, idle: 2 * time.Second}
	tok := f.token(t, 5, "slow.txt", readWrite)
	start := time.Now()
	w := f.do(t, http.MethodGet, "/api/v1/share/jobfile?t="+tok, "", noAuth)
	if took := time.Since(start); took > 3*time.Second || w.Body.Len() == 0 || w.Body.Len() >= 40 {
		t.Errorf("took %s and sent %d bytes; want a few bytes and a cut at the limit", took, w.Body.Len())
	}
	f.waitInFlight(t, tok, 0, 0)
}

func TestJobFileStreamLimitGrowsWithSize(t *testing.T) {
	var d jobFileTiming
	if got := d.streamLimit(0); got != jobFileStreamBase {
		t.Errorf("empty file: %s", got)
	}
	if got := d.streamLimit(256 << 20); got != jobFileStreamBase+1024*time.Second {
		t.Errorf("256 MiB: %s", got)
	}
}
