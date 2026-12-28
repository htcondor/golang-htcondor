//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	htcondor "github.com/htcondor/golang-htcondor"
)

// TestSubmitFromInsideASession starts a web terminal, opens a shell in it
// through the SSH gateway, and there runs the condor_submit and condor_q
// that HTCondor ships: no option names the access point, and nobody logs
// in. The job they submit runs, as the same user, and its output comes
// back. Then the credential is replaced and the replacement, delivered by
// the starter, is used.
//
//nolint:gocyclo // Integration test with several discrete verification stages.
func TestSubmitFromInsideASession(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	for _, bin := range []string{"condor_master", "condor_credd", "condor_submit", "ssh"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not in PATH; skipping", bin)
		}
	}
	extraConfig, ok := htcondor.SSHToJobHarnessConfig()
	if !ok {
		t.Skip("ssh-to-job prerequisites (sshd, sshd config template) not found; skipping")
	}
	credDir := filepath.Join(t.TempDir(), "oauth")
	if err := os.Mkdir(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	creddAddressFile := filepath.Join(t.TempDir(), "credd_address")
	harness := htcondor.SetupCondorHarnessWithConfig(t, extraConfig+fmt.Sprintf(`
NUM_CPUS = 4
MEMORY = 8192
UID_DOMAIN = %s
DAEMON_LIST = $(DAEMON_LIST), CREDD
CREDD_ADDRESS_FILE = %s
SEC_CREDENTIAL_DIRECTORY_OAUTH = %s
TRUST_CREDENTIAL_DIRECTORY = True
SEC_CREDD_ENCRYPTION = REQUIRED
# How often the starter asks for the credential again.
SEC_CREDENTIAL_REFRESH = 5
`, htcondor.HarnessTrustDomain, creddAddressFile, credDir))
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons: %v", err)
	}
	if err := harness.WaitForStartd(45 * time.Second); err != nil {
		t.Fatalf("startd never reported in: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	collector := htcondor.NewCollector(harness.GetCollectorAddr())
	pinCollectorHost(ctx, t, harness, collector)
	location, err := collector.LocateDaemon(ctx, "Schedd", "")
	if err != nil {
		t.Fatalf("locate schedd: %v", err)
	}
	schedd := htcondor.NewSchedd(location.Name, location.Address)

	var creddAddr string
	waitForAPSession(ctx, t, time.Minute, "the credd's address", func() bool {
		raw, err := os.ReadFile(creddAddressFile) //nolint:gosec // a path this test chose
		creddAddr, _, _ = strings.Cut(string(raw), "\n")
		return err == nil && strings.HasPrefix(creddAddr, "<")
	})

	ln, listenAddr, issuerURL := listenLoopback(t)
	server, err := NewServer(Config{
		ListenAddr:               listenAddr,
		OAuth2Issuer:             issuerURL,
		ScheddName:               location.Name,
		ScheddAddr:               location.Address,
		Collector:                collector,
		Credd:                    htcondor.NewCedarCredd(creddAddr),
		UserHeader:               "X-Test-User",
		UserHeaderTrustAnyUnsafe: true,
		SigningKeyPath:           harness.GetSigningKeyPath(),
		TrustDomain:              harness.GetTrustDomain(),
		UIDDomain:                harness.GetTrustDomain(),
		OAuth2DBPath:             filepath.Join(harness.GetSpoolDir(), "oauth2-apsession.db"),
		KEKFilePath:              writeKEK(t, t.TempDir()),
		EnableMCP:                true,
		SSHGatewayAddress:        "127.0.0.1:0",
		SSHGatewayPublicHost:     "127.0.0.1",
		JobAPToken:               true,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	startErr := make(chan error, 1)
	go func() { startErr <- server.ServeListener(ln, "http") }()
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(c)
	}()
	gwPort, err := portOf(waitForGateway(t, server, startErr))
	if err != nil {
		t.Fatal(err)
	}
	approveCtx, stopApproving := context.WithCancel(ctx)
	defer stopApproving()
	go approvePendingDeviceCodes(approveCtx, t, server.Handler, testUser, nil)
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if sctx, err := contextAsUser(c, harness, testUser); err == nil {
			_, _ = schedd.RemoveJobs(sctx, "True", "test cleanup")
		}
		if t.Failed() {
			harness.PrintScheddLog()
			harness.PrintStarterLogs()
		}
	}()

	// The web terminal, as the page starts it.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+server.GetAddr()+"/api/v1/interactive/terminal",
		bytes.NewReader([]byte(`{"cpus": 1, "memory_mb": 256, "disk_mb": 256}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-User", testUser)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var created map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("creating the terminal: %s %v", resp.Status, created)
	}
	ads, _, err := schedd.QueryWithOptions(ctx, "HTCondorAPIAccessPointShell =?= true",
		&htcondor.QueryOptions{Projection: []string{"ClusterId"}})
	if err != nil || len(ads) != 1 {
		t.Fatalf("looking for the terminal's job: %d found, %v", len(ads), err)
	}
	cluster, _ := ads[0].EvaluateAttrInt("ClusterId")
	// jobReaches waits for a job's status; a hold is a failure, except the
	// one a spooled job starts in.
	jobReaches := func(cluster string, status int64) {
		t.Helper()
		waitForAPSession(ctx, t, 2*time.Minute, fmt.Sprintf("job %s to reach status %d", cluster, status), func() bool {
			ads, _, err := schedd.QueryWithOptions(ctx, "ClusterId == "+cluster,
				&htcondor.QueryOptions{Projection: []string{"JobStatus", "HoldReason"}})
			if err != nil || len(ads) != 1 {
				return false
			}
			st, _ := ads[0].EvaluateAttrInt("JobStatus")
			if why, _ := ads[0].EvaluateAttrString("HoldReason"); st == 5 && !strings.Contains(why, "Spooling") {
				t.Fatalf("job %s was held: %s", cluster, why)
			}
			return st == status
		})
	}
	jobReaches(fmt.Sprint(cluster), 2)

	target := fmt.Sprintf("%d.0@127.0.0.1", cluster)
	sshArgs := func(tty string, command ...string) []string {
		return append([]string{
			"-F", "/dev/null", "-p", gwPort,
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
			"-o", "PubkeyAuthentication=no", "-o", "PreferredAuthentications=keyboard-interactive",
			"-o", "IdentitiesOnly=yes", "-o", "LogLevel=ERROR", tty, target,
		}, command...)
	}
	gateway := func(stdin string, command ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "ssh", sshArgs("-T", command...)...) //nolint:gosec // fixed argv
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// On a terminal, as a person has. The shell has one too, and finds the
	// session's condor_submit, the access point's schedd and its queue.
	// What is typed before the shell greets us is not for it.
	out := typeAtShell(ctx, t, sshArgs("-tt"), "Welcome to", `tty && echo "terminal $((40+2))"
command -v condor_submit
condor_q -af ClusterId && echo "q $((40+2))"
exit
`)
	t.Logf("terminal:\n%s", out)
	for _, want := range []string{"terminal 42", "/.htcondor-ap/bin/condor_submit", "q 42"} {
		if !strings.Contains(out, want) {
			t.Errorf("the terminal did not print %q", want)
		}
	}

	// A login shell with commands piped to it.
	out, err = gateway(`mkdir work && cd work
echo hello from the input file > in.txt
cat > job.sub <<EOF
executable = /bin/cat
transfer_executable = false
arguments = in.txt
transfer_input_files = in.txt
output = out.txt
request_cpus = 1
request_memory = 64
request_disk = 64
queue
EOF
condor_submit job.sub
echo "submit exit $?"
condor_q -af:j Owner JobStatus
echo "q exit $?"
exit
`)
	t.Logf("login shell: err=%v\n%s", err, out)
	if err != nil || !strings.Contains(out, "submit exit 0") || !strings.Contains(out, "q exit 0") {
		t.Fatal("condor_submit or condor_q failed in the session's shell")
	}
	m := regexp.MustCompile(`submitted to cluster (\d+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatal("condor_submit named no cluster")
	}
	if !strings.Contains(out, m[1]+".0 "+testUser+" ") {
		t.Errorf("condor_q does not show the new job as %s's", testUser)
	}

	jobReaches(m[1], 4)
	// One command, not a shell: the other way through the gateway.
	out, err = gateway("", "cd work && condor_transfer_data "+m[1]+" && cat out.txt")
	if err != nil || !strings.Contains(out, "hello from the input file") {
		t.Fatalf("fetching the output: %v\n%s", err, out)
	}

	// Replace the credential. Only its checksum leaves the job.
	checksum := func() string {
		out, err := gateway("", `cksum < "$_CONDOR_SEC_TOKEN_DIRECTORY/htcondor_ap.use"`)
		sum := regexp.MustCompile(`(?m)^\d+ \d+\s*$`).FindString(out)
		if err != nil || sum == "" {
			t.Fatalf("reading the credential's checksum: %v\n%s", err, out)
		}
		return strings.TrimSpace(sum)
	}
	before := checksum()
	account := testUser + "@" + harness.GetTrustDomain()
	server.jobAPTokens.put(account, jobAPTokenStored{at: time.Now().Add(-2 * time.Hour), expires: time.Now()})
	if err := server.refreshJobAPTokens(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	waitForAPSession(ctx, t, time.Minute, "the new credential to reach the job", func() bool {
		return checksum() != before
	})
	if out, err := gateway("", "condor_q -af Owner"); err != nil || !strings.Contains(out, testUser) {
		t.Errorf("condor_q with the new credential: %v\n%s", err, out)
	}

	// The browser's terminal. Last, because leaving it ends the session.
	out = typeInBrowser(ctx, t, fmt.Sprintf("ws://%s/api/v1/jobs/%d.0/ssh", server.GetAddr(), cluster), "q 42",
		`tty && echo "terminal $((40+2))" && command -v condor_submit && condor_q -af ClusterId && echo "q $((40+2))"`+"\n")
	t.Logf("browser terminal:\n%s", out)
	for _, want := range []string{"terminal 42", "/.htcondor-ap/bin/condor_submit", "q 42"} {
		if !strings.Contains(out, want) {
			t.Errorf("the browser's terminal did not print %q", want)
		}
	}
}

func waitForAPSession(ctx context.Context, t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !done() {
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("gave up waiting for %s after %s", what, limit)
		}
		time.Sleep(time.Second)
	}
}

// typeAtShell runs ssh, types input once it has printed greeting, and
// returns all it printed.
func typeAtShell(ctx context.Context, t *testing.T, args []string, greeting, input string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", args...) //nolint:gosec // fixed argv
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	typed := false
	buf := make([]byte, 4096)
	for {
		n, err := stdout.Read(buf)
		out.Write(buf[:n])
		if !typed && strings.Contains(out.String(), greeting) {
			typed = true
			if _, err := io.WriteString(stdin, input); err != nil {
				t.Error(err)
			}
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("ssh: %v", err)
	}
	return out.String()
}

// typeInBrowser opens the web console's terminal, types input, and returns
// what it printed, up to and including until.
func typeInBrowser(ctx context.Context, t *testing.T, url, until, input string) string {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, url, http.Header{"X-Test-User": {testUser}})
	if err != nil {
		t.Fatalf("opening the browser's terminal: %v", err)
	}
	defer func() { _ = resp.Body.Close(); _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte(input)); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for !strings.Contains(out.String(), until) {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("the browser's terminal: %v", err)
			break
		}
		if kind == websocket.BinaryMessage {
			out.Write(data)
		} else {
			t.Logf("control frame: %s", data)
		}
	}
	return out.String()
}

// pinCollectorHost names the collector's own address as COLLECTOR_HOST.
//
// The harness's collector binds port 0 and writes the port it got to its
// address file, so the schedd would advertise CollectorHost as
// 127.0.0.1:0, which a session cannot use. Once the collector is up, its
// address is written into the configuration and the pool reconfigured,
// so the schedd advertises the address the collector is really on.
func pinCollectorHost(ctx context.Context, t *testing.T, h *htcondor.CondorTestHarness, collector *htcondor.Collector) {
	t.Helper()
	addr := strings.TrimPrefix(h.GetCollectorAddr(), "<")
	if i := strings.IndexAny(addr, "?>"); i >= 0 {
		addr = addr[:i]
	}
	f, err := os.OpenFile(h.GetConfigFile(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open the harness configuration: %v", err)
	}
	_, werr := fmt.Fprintf(f, "\nCOLLECTOR_HOST = %s\n", addr)
	if cerr := f.Close(); werr != nil || cerr != nil {
		t.Fatalf("write COLLECTOR_HOST: %v %v", werr, cerr)
	}
	cmd := exec.CommandContext(ctx, "condor_reconfig") //nolint:gosec // G204: a fixed condor admin tool
	cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+h.GetConfigFile())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("condor_reconfig: %v\n%s", err, out)
	}
	waitForAPSession(ctx, t, time.Minute, "the schedd to advertise CollectorHost "+addr, func() bool {
		ads, err := collector.QueryAdsWithProjection(ctx, "ScheddAd", "true", []string{"CollectorHost"})
		if err != nil || len(ads) == 0 {
			return false
		}
		got, _ := ads[0].EvaluateAttrString("CollectorHost")
		return got == addr
	})
}
