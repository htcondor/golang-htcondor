package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// localShell stands in for the ssh connection into a job: it runs each
// command under the local /bin/sh with _CONDOR_SCRATCH_DIR set, as the
// job's sshd would. The transport is mocked; the command is the real one.
type localShell struct {
	scratch string
	mu      sync.Mutex
	ran     []string
}

func (l *localShell) Run(ctx context.Context, cmd string, stdout, stderr io.Writer) (int, error) {
	l.mu.Lock()
	l.ran = append(l.ran, cmd)
	l.mu.Unlock()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd) //nolint:gosec // stands in for the job's sshd
	// The job's sshd starts in the scratch directory.
	c.Dir = l.scratch
	c.Env = []string{"_CONDOR_SCRATCH_DIR=" + l.scratch, "PATH=" + os.Getenv("PATH")}
	c.Stdout, c.Stderr = stdout, stderr
	// A killed command's children may hold its output open.
	c.WaitDelay = 200 * time.Millisecond
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			// As the ssh shell reports a command killed at its deadline.
			return -1, ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return -1, err
	}
	return 0, nil
}

func (l *localShell) Close() error { return nil }

// jobFileFixture is the action-scope fixture (alice's 1.0 and bob's 2.0,
// both running) with share signing and a local scratch directory.
func jobFileFixture(t *testing.T) (*actionScopeFixture, *localShell) {
	t.Helper()
	f := newActionScopeFixture(t)
	key, err := shareurl.KeyFromSigningKeyFile(f.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := shareurl.NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	f.server.shareSigner = signer
	f.server.httpBaseURL = "https://ap.example.org/"
	f.server.jobFileMaxBytes = 100

	scratch := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scratch, "out"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"out/shot.png": "\x89PNG pixels",
		"big.bin":      strings.Repeat("x", 500),
	} {
		if err := os.WriteFile(filepath.Join(scratch, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shell := &localShell{scratch: scratch}
	mgr, err := interactive.NewManager(interactive.Options{
		Schedd: func() interactive.ScheddClient { return f.server.schedd },
		Logger: f.server.logger,
		Dial: func(context.Context, int, int) (interactive.Shell, error) {
			return shell, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	f.server.interactive = mgr
	return f, shell
}

func TestCreateJobFileDownloadURLMintsAfterChecking(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")

	res, err := f.server.toolCreateJobFileDownloadURL(alice, map[string]interface{}{
		"job_id": "1.0", "path": "./out/shot.png", "ttl_seconds": float64(120),
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var parsed struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured map[string]interface{} `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	st := parsed.Structured
	validateStructured(t, "create_job_file_download_url", st)
	if st["path"] != "out/shot.png" || st["size_bytes"] != float64(11) || st["content_type"] != "image/png" ||
		st["owner"] != "alice" || st["ttl_seconds"] != float64(120) {
		t.Errorf("structured %v", st)
	}
	u, err := url.Parse(st["url"].(string))
	if err != nil || u.Host != "ap.example.org" || u.Path != "/api/v1/share/jobfile" {
		t.Fatalf("url %v", st["url"])
	}
	p, err := f.server.shareSigner.Verify(u.Query().Get("t"), shareurl.KindJobFile)
	if err != nil {
		t.Fatalf("the minted token does not verify as a job-file token: %v", err)
	}
	if p.File != "out/shot.png" || p.Cluster != 1 || p.Owner != "alice" ||
		strings.Join(p.Authz, ",") != "READ,WRITE" {
		t.Errorf("payload %+v", p)
	}
	text := parsed.Content[0].Text
	if !strings.Contains(text, "curl -fsSL -o 'shot.png'") || !strings.Contains(text, "browser") {
		t.Errorf("text does not say how to fetch it: %s", text)
	}
	// The check ran in check mode: nothing was streamed into the call.
	if len(shell.ran) != 1 || !strings.HasSuffix(shell.ran[0], " xcheck") {
		t.Errorf("commands run in the job: %q", shell.ran)
	}
}

func TestCreateJobFileDownloadURLRefusals(t *testing.T) {
	f, shell := jobFileFixture(t)
	alice := f.as(t, "alice", "mcp:read", "mcp:write")
	cases := []struct {
		name    string
		args    map[string]interface{}
		mention string
	}{
		{"absolute", map[string]interface{}{"job_id": "1.0", "path": "/etc/passwd"}, "absolute"},
		{"dot-dot", map[string]interface{}{"job_id": "1.0", "path": "../x"}, "'..'"},
		{"no path", map[string]interface{}{"job_id": "1.0"}, "path is required"},
		{"no job", map[string]interface{}{"path": "x"}, "job_id is required"},
		{"bob's job", map[string]interface{}{"job_id": "2.0", "path": "out/shot.png"}, "not found"},
		{"missing file", map[string]interface{}{"job_id": "1.0", "path": "nope"}, "does not exist"},
		{"directory", map[string]interface{}{"job_id": "1.0", "path": "out"}, "not a regular file"},
		{"too large", map[string]interface{}{"job_id": "1.0", "path": "big.bin"}, "100-byte limit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := f.server.toolCreateJobFileDownloadURL(alice, c.args)
			if err == nil || !strings.Contains(err.Error(), c.mention) {
				t.Fatalf("error %v, want one mentioning %q", err, c.mention)
			}
		})
	}
	// Nothing reached into bob's job, nor into any job for a bad path.
	for _, cmd := range shell.ran {
		if strings.Contains(cmd, "/etc/passwd") || strings.Contains(cmd, "'../x'") {
			t.Errorf("a refused path reached the job: %s", cmd)
		}
	}
}

func TestCreateJobFileDownloadURLNamesWhatIsMissing(t *testing.T) {
	s := uploadURLServer(t)
	args := map[string]interface{}{"job_id": "1.0", "path": "x"}
	_, err := s.toolCreateJobFileDownloadURL(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "interactive sessions are not available") {
		t.Errorf("no manager: %v", err)
	}
	s.shareSigner = nil
	if _, err := s.toolCreateJobFileDownloadURL(context.Background(), args); err == nil ||
		!strings.Contains(err.Error(), "signing key") {
		t.Errorf("no signer: %v", err)
	}
}

// The tool reaches into the job twice -- to check the file, and when the
// URL is fetched -- so it goes wherever ssh-to-job goes.
func TestCreateJobFileDownloadURLIsWithheldWithSSHToJob(t *testing.T) {
	s := newExecTestServer(t)
	if !toolNames(s)["create_job_file_download_url"] {
		t.Fatal("not listed")
	}
	s.SetSSHToJobOffered(false)
	if toolNames(s)["create_job_file_download_url"] {
		t.Fatal("still listed where ssh-to-job is off")
	}
	if IsReadOnlyTool("create_job_file_download_url") {
		t.Error("classified read-only; it mints a capability and runs a command in the job")
	}
}

func TestMintJobFileURLTargetsTheJobFileRoute(t *testing.T) {
	s := uploadURLServer(t)
	exp := time.Now().Add(time.Minute)
	u, err := mintJobFileURL(s.shareSigner, "https://h", "ap1", 3, 4, "alice", "a b.txt", exp, []string{"READ", "WRITE"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(u)
	if parsed.Path != "/api/v1/share/jobfile" {
		t.Fatalf("route %q", parsed.Path)
	}
	p, err := s.shareSigner.Verify(parsed.Query().Get("t"), shareurl.KindJobFile)
	if err != nil || p.Schedd != "ap1" || p.Cluster != 3 || p.Proc != 4 || p.File != "a b.txt" {
		t.Fatalf("%+v %v", p, err)
	}
}
