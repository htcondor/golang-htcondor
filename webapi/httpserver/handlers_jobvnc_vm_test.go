package httpserver

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
)

const vmTestScratch = "/var/lib/condor/execute/slot2/dir_3786348/scratch"

// vmTestQueue holds VM-universe jobs: one declaring the socket as a
// Desktop app's job does, one declaring nothing but vm_vnc, one with
// neither, and a container job for contrast.
var vmTestQueue = []string{
	`[ ClusterId = 20; ProcId = 0; Owner = "alice"; User = "alice@test.htcondor.org"; JobStatus = 2; JobUniverse = 13; JobVMVNCConsole = true; VNCSocket = "vnc.sock" ]`,
	`[ ClusterId = 21; ProcId = 0; Owner = "alice"; User = "alice@test.htcondor.org"; JobStatus = 2; JobUniverse = 13; JobVMVNCConsole = true ]`,
	`[ ClusterId = 22; ProcId = 0; Owner = "alice"; User = "alice@test.htcondor.org"; JobStatus = 2; JobUniverse = 13; JobVMVNCConsole = false ]`,
	`[ ClusterId = 23; ProcId = 0; Owner = "alice"; User = "alice@test.htcondor.org"; JobStatus = 2; JobUniverse = 5; VNCSocket = "vnc.sock" ]`,
}

// vmJobConn is a job transport whose sandbox is a local directory, and
// whose sessions answer the display lookup with whatever discovery
// holds.
type vmJobConn struct {
	dir string

	mu        sync.Mutex
	discovery []byte
	cmds      []string
	scripts   []string
	dials     []string

	sessions atomic.Int32
	done     chan struct{}
	once     sync.Once
}

func (c *vmJobConn) setDiscovery(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.discovery = b
}

func (c *vmJobConn) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c.mu.Lock()
	c.dials = append(c.dials, network+":"+addr)
	c.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func (c *vmJobConn) Run(_ context.Context, cmd string) (string, error) {
	if strings.HasPrefix(cmd, "cat ") {
		return "", nil
	}
	return c.dir + "\n", nil
}

func (c *vmJobConn) OpenSession(context.Context) (jobssh.JobSession, error) {
	c.sessions.Add(1)
	c.mu.Lock()
	out := append([]byte(nil), c.discovery...)
	c.mu.Unlock()
	return &scriptSession{conn: c, out: out}, nil
}

func (c *vmJobConn) Wait() error  { <-c.done; return nil }
func (c *vmJobConn) Close() error { c.once.Do(func() { close(c.done) }); return nil }

func (c *vmJobConn) lastDial() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.dials) == 0 {
		return ""
	}
	return c.dials[len(c.dials)-1]
}

// scriptSession records the command and script a session is given and
// answers with out.
type scriptSession struct {
	conn *vmJobConn
	out  []byte
}

// scriptStdin collects what is written to a session's stdin and
// records it when closed.
type scriptStdin struct {
	conn *vmJobConn
	buf  bytes.Buffer
}

func (w *scriptStdin) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *scriptStdin) Close() error {
	w.conn.mu.Lock()
	defer w.conn.mu.Unlock()
	w.conn.scripts = append(w.conn.scripts, w.buf.String())
	return nil
}

func (s *scriptSession) RequestPty(string, int, int, ssh.TerminalModes) error { return nil }
func (s *scriptSession) WindowChange(int, int) error                          { return nil }
func (s *scriptSession) Shell() error                                         { return errors.New("no shell") }
func (s *scriptSession) RequestSubsystem(string) error                        { return errors.New("no subsystem") }
func (s *scriptSession) Signal(ssh.Signal) error                              { return nil }
func (s *scriptSession) StdinPipe() (io.WriteCloser, error)                   { return &scriptStdin{conn: s.conn}, nil }
func (s *scriptSession) StdoutPipe() (io.Reader, error)                       { return bytes.NewReader(s.out), nil }
func (s *scriptSession) StderrPipe() (io.Reader, error)                       { return strings.NewReader(""), nil }
func (s *scriptSession) Start(cmd string) error {
	s.conn.mu.Lock()
	s.conn.cmds = append(s.conn.cmds, cmd)
	s.conn.mu.Unlock()
	return nil
}
func (s *scriptSession) Wait() error  { return nil }
func (s *scriptSession) Close() error { return nil }

// vmDiscovery renders a display lookup's answer: the sandbox, and a
// QEMU process for each argv.
func vmDiscovery(published bool, procs ...[]string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "scratch %s\nuid 20001\ntrusted 107\n", vmTestScratch)
	if published {
		b.WriteString("published\n")
	}
	for i, argv := range procs {
		fmt.Fprintf(&b, "proc %d 107 %s\n", 4000+i, hex.EncodeToString([]byte(strings.Join(argv, "\x00")+"\x00")))
	}
	return []byte(b.String())
}

// vmQEMU is the job's QEMU as libvirt starts it, with its display on vnc.
func vmQEMU(name, vnc string) []string {
	return []string{
		"/usr/libexec/qemu-kvm",
		"-name", "guest=" + name + ",debug-threads=on",
		"-blockdev", `{"driver":"file","filename":"` + vmTestScratch + `/fleet-vm.qcow2","node-name":"libvirt-1-storage"}`,
		"-vnc", vnc,
	}
}

type vmTestEnv struct {
	h    *Handler
	conn *vmJobConn
	dir  string
}

func newVMTestHandler(t *testing.T) *vmTestEnv {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "vncvm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatal(err)
	}
	ads := make([]*classad.ClassAd, 0, len(vmTestQueue))
	for _, src := range vmTestQueue {
		ad, err := classad.Parse(src)
		if err != nil {
			t.Fatalf("Parse(%q): %v", src, err)
		}
		ads = append(ads, ad)
	}
	env := &vmTestEnv{dir: dir, conn: &vmJobConn{dir: dir, done: make(chan struct{})}}
	env.h = &Handler{
		logger:                   logger,
		tokenCache:               NewTokenCache(),
		userHeader:               "X-Test-User",
		userHeaderUnsafeAllowAll: true,
		signingKeyPath:           writeSigningKey(t),
		trustDomain:              "test.htcondor.org",
		uidDomain:                "test.htcondor.org",
		jobQueryOverride: func(_ context.Context, constraint string, _ *htcondor.QueryOptions) ([]*classad.ClassAd, error) {
			var out []*classad.ClassAd
			for _, ad := range ads {
				if evalConstraint(t, constraint, ad) {
					out = append(out, ad)
				}
			}
			return out, nil
		},
	}
	cache, err := jobssh.NewCache(jobssh.Options{
		Dial: func(context.Context, jobssh.Key) (jobssh.Conn, error) { return env.conn, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	env.h.jobSSHCache = cache
	t.Cleanup(env.h.closeJobSSHCache)
	return env
}

func (e *vmTestEnv) get(t *testing.T, job string) jobVNCResponse {
	t.Helper()
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/jobs/"+job+"/vnc", nil)
	r.Header.Set("X-Test-User", "alice")
	w := httptest.NewRecorder()
	e.h.handleJobByID(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", job, w.Code, w.Body.String())
	}
	var resp jobVNCResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// serveTCPRFB runs an RFB server on a loopback port that is a VNC
// display's (5900 or above), returning the display number.
func serveTCPRFB(t *testing.T) (display int, accepted *atomic.Int32) {
	t.Helper()
	var ln net.Listener
	for range 20 {
		var lc net.ListenConfig
		l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("cannot listen on loopback: %v", err)
		}
		if l.Addr().(*net.TCPAddr).Port >= 5900 {
			ln = l
			break
		}
		_ = l.Close()
	}
	if ln == nil {
		t.Skip("no loopback port at or above 5900")
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted = &atomic.Int32{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.WriteString(c, "RFB 003.008\n")
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port - 5900, accepted
}

// With no socket published, a VM job's desktop is its VM's display,
// found from the VM's command line and reached on loopback; and the
// bridge looks it up again for each connection.
func TestJobVNCVMDisplay(t *testing.T) {
	e := newVMTestHandler(t)
	display, accepted := serveTCPRFB(t)
	name := "alice_test.htcondor.org_20.0"

	// Nothing running yet.
	e.conn.setDiscovery(vmDiscovery(false))
	resp := e.get(t, "20.0")
	if resp.State != jobVNCWaiting || resp.Detail != "the virtual machine has not started yet" {
		t.Fatalf("no VM: %+v, want waiting for the VM", resp)
	}

	// Another job's VM does not count.
	e.conn.setDiscovery(vmDiscovery(false, vmQEMU("bob_test.htcondor.org_9.0", fmt.Sprintf("127.0.0.1:%d", display))))
	if resp := e.get(t, "20.0"); resp.State != jobVNCWaiting {
		t.Fatalf("another job's VM: %+v, want waiting", resp)
	}
	if accepted.Load() != 0 {
		t.Fatal("another job's VM display was dialled")
	}

	e.conn.setDiscovery(vmDiscovery(false, vmQEMU(name, fmt.Sprintf("127.0.0.1:%d,audiodev=audio1", display))))
	resp = e.get(t, "20.0")
	if resp.State != jobVNCReady || resp.Protocol != "rfb" {
		t.Fatalf("VM running: %+v, want ready rfb", resp)
	}
	if want := "/api/v1/jobs/20.0/proxy/rfb/vnc.sock"; resp.URL != want {
		t.Errorf("url = %q, want %q", resp.URL, want)
	}
	if want := fmt.Sprintf("tcp:127.0.0.1:%d", 5900+display); e.conn.lastDial() != want {
		t.Errorf("dialled %q, want %q", e.conn.lastDial(), want)
	}
	e.conn.mu.Lock()
	for _, cmd := range e.conn.cmds {
		if cmd != "sh -s" {
			t.Errorf("session command %q, want sh -s", cmd)
		}
	}
	if len(e.conn.scripts) == 0 || !strings.Contains(e.conn.scripts[0], "/cmdline") {
		t.Errorf("the lookup script was not sent on stdin: %q", e.conn.scripts)
	}
	e.conn.mu.Unlock()

	// The bridge: looked up again, then bytes both ways.
	before := e.conn.sessions.Load()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Test-User", "alice")
		e.h.handleJobByID(w, r)
	}))
	defer front.Close()
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: []string{"binary"}}
	hdr := http.Header{}
	hdr.Set("Origin", front.URL)
	ws, hresp, err := d.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/api/v1/jobs/20.0/proxy/rfb/vnc.sock", hdr)
	if err != nil {
		code := 0
		if hresp != nil {
			code = hresp.StatusCode
		}
		t.Fatalf("bridge: %v (%d)", err, code)
	}
	_ = hresp.Body.Close()
	defer func() { _ = ws.Close() }()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got := readAtLeast(t, ws, 12); got != "RFB 003.008\n" {
		t.Fatalf("greeting %q", got)
	}
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte("\x01hi")); err != nil {
		t.Fatal(err)
	}
	if got := readAtLeast(t, ws, 3); got != "\x01hi" {
		t.Fatalf("echo %q", got)
	}
	if e.conn.sessions.Load() == before {
		t.Error("the bridge reused an earlier lookup rather than looking the display up again")
	}

	// Once the VM is gone, its port is not dialled from memory.
	_ = ws.Close()
	e.conn.setDiscovery(vmDiscovery(false))
	n := accepted.Load()
	if resp := e.get(t, "20.0"); resp.State != jobVNCWaiting {
		t.Fatalf("VM gone: %+v, want waiting", resp)
	}
	if accepted.Load() != n {
		t.Error("a port was dialled after the VM that owned it was gone")
	}
}

// A published socket wins over the VM's display, so a VM job runs
// unchanged on an execute point that publishes one.
func TestJobVNCVMPublishedSocketWins(t *testing.T) {
	e := newVMTestHandler(t)
	display, accepted := serveTCPRFB(t)
	serveRFB(t, e.dir)
	e.conn.setDiscovery(vmDiscovery(true, vmQEMU("alice_test.htcondor.org_20.0", fmt.Sprintf("127.0.0.1:%d", display))))
	resp := e.get(t, "20.0")
	if resp.State != jobVNCReady || resp.URL != "/api/v1/jobs/20.0/proxy/rfb/vnc.sock" {
		t.Fatalf("%+v, want ready on the socket", resp)
	}
	if !strings.HasPrefix(e.conn.lastDial(), "unix:") {
		t.Errorf("dialled %q, want the socket", e.conn.lastDial())
	}
	if accepted.Load() != 0 {
		t.Error("the VM's display was dialled though a socket is published")
	}
}

// vm_vnc alone declares the desktop; without it, a VM job has none.
// A job that is not a VM is never looked up.
func TestJobVNCVMDeclarations(t *testing.T) {
	e := newVMTestHandler(t)
	display, _ := serveTCPRFB(t)
	e.conn.setDiscovery(vmDiscovery(false, vmQEMU("alice_test.htcondor.org_21.0", fmt.Sprintf("127.0.0.1:%d", display))))
	resp := e.get(t, "21.0")
	if !resp.Declared || resp.Socket != "vnc.sock" || resp.State != jobVNCReady {
		t.Fatalf("vm_vnc only: %+v, want ready on vnc.sock", resp)
	}

	if resp := e.get(t, "22.0"); resp.Declared {
		t.Fatalf("no vm_vnc: %+v, want undeclared", resp)
	}

	before := e.conn.sessions.Load()
	if resp := e.get(t, "23.0"); resp.State != jobVNCWaiting {
		t.Fatalf("container job with nothing listening: %+v, want waiting", resp)
	}
	if e.conn.sessions.Load() != before {
		t.Error("a job that is not a VM was looked up as one")
	}
}

// A VM desktop app reads as running once its VM's display answers.
func TestDesktopVMAppProbe(t *testing.T) {
	e := newVMTestHandler(t)
	display, _ := serveTCPRFB(t)
	ad, err := classad.Parse(`[ ClusterId = 20; ProcId = 0; JobStatus = 2; JobUniverse = 13; User = "alice@test.htcondor.org"; JobVMVNCConsole = true; VNCSocket = "vnc.sock"; HTCondorAPIApp = "desktop"; JobBatchName = "htcondor-api-desktop-d2" ]`)
	if err != nil {
		t.Fatal(err)
	}
	sum, ok := appSummaryFromAd(ad, "alice")
	if !ok {
		t.Fatal("not an app")
	}
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/apps/d2", nil)
	r.Header.Set("X-Test-User", "alice")
	ctx, _, err := e.h.requireAuthentication(r)
	if err != nil {
		t.Fatal(err)
	}

	e.conn.setDiscovery(vmDiscovery(false))
	if state, detail := e.h.probeApp(ctx, r, sum); state != appStateStarting || !strings.Contains(detail, "not started") {
		t.Errorf("no VM: %s %q, want starting", state, detail)
	}
	e.conn.setDiscovery(vmDiscovery(false, vmQEMU("alice_test.htcondor.org_20.0", fmt.Sprintf("127.0.0.1:%d", display))))
	if state, detail := e.h.probeApp(ctx, r, sum); state != appStateRunning {
		t.Errorf("VM running: %s %q, want running", state, detail)
	}
}
