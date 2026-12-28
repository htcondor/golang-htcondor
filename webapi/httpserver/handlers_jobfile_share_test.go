package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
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
	once    sync.Once
	done    chan struct{}
}

func (c *localJobConn) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not supported")
}

func (c *localJobConn) OpenSession(context.Context) (jobssh.JobSession, error) {
	return &localJobSession{scratch: c.scratch}, nil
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
	c.Args = []string{"/bin/sh", "-c", cmd}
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
	cache, err := jobssh.NewCache(jobssh.Options{Dial: func(_ context.Context, key jobssh.Key) (jobssh.Conn, error) {
		keys <- key
		return &localJobConn{scratch: scratch, done: make(chan struct{})}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	f.s.jobSSHCache = cache
	f.s.jobFileMaxBytes = 1024
	return &jobFileFixture{twoOwnerFixture: f, scratch: scratch, keys: keys}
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
	c := exec.CommandContext(context.Background(), "/bin/sh", "-c", //nolint:gosec // stands in for the job's sshd
		jobfile.StdoutCommand(`printf '<b>hi</b>'`, name, f.s.jobFileLimit()))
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
