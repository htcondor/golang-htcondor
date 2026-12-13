package httpserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// runInstall runs an install script under sh with a fresh home and
// returns how the installed "build" was run.
func runInstall(t *testing.T, script []byte, home string, args ...string) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.CommandContext(t.Context(), sh, append([]string{"-s", "--"}, args...)...) //nolint:gosec // G204: the system's sh, found on PATH
	cmd.Stdin = bytes.NewReader(script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	ran, err := os.ReadFile(filepath.Join(home, "ran-with")) //nolint:gosec // G304: a file in this test's own directory
	if err != nil {
		t.Fatalf("the build was not run: %v", err)
	}
	return string(ran)
}

// The client's install scripts, run: they install the build as
// htcondor-api and run it to sign in, or to set up the SSH gateway --
// with site agents off, which the client does not need.
func TestClientInstallScripts(t *testing.T) {
	for _, tool := range []string{"curl", "awk", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	builds := t.TempDir()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/ran-with\"\n"
	//nolint:gosec // G306: the build has to be executable
	if err := os.WriteFile(filepath.Join(builds, "htcondor-api-client-"+platform), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newSiteAgentFixtureWith(t,
		func(c *SiteAgentConfig) { c.Enabled = false },
		func(c *Config) { c.Client = ClientDistConfig{Dir: builds} },
		nil)
	f.server.oauth2Provider.UpdateIssuer(f.ts.URL)

	get := func(path string) (int, []byte) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+path, nil)
		return f.do(t, req)
	}

	status, body := get(PathClientManifest + "?format=text")
	// Built with embed_client, the manifest also lists the embedded
	// builds; the one in the directory is the one for this platform.
	var line string
	for _, l := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(l, platform+" ") {
			line = l
		}
	}
	if status != http.StatusOK || !strings.HasSuffix(line, " htcondor-api") {
		t.Fatalf("manifest: %d %q", status, body)
	}

	status, script := get(PathClientInstall)
	if status != http.StatusOK {
		t.Fatalf("install.sh: %d %s", status, script)
	}
	if !strings.HasSuffix(string(script), "\nmain \"$@\"\n") {
		t.Error("install.sh does not end by calling main, so a truncated download could run part of it")
	}
	shellcheck(t, script)
	home := t.TempDir()
	// The fixture mints IDTOKENs, so install.sh asks for one: the token
	// it saves then serves the HTCondor tools as well as the API.
	if ran := runInstall(t, script, home); ran != "token\nfetch\n"+f.ts.URL+"\n--idtoken\n" {
		t.Errorf("install.sh ran the client with %q", ran)
	}
	if info, err := os.Stat(filepath.Join(home, ".local", "bin", "htcondor-api")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed client: %v %v", info, err)
	}
	// Words after `sh -s --` are not passed on: the script's name is
	// all there is to what it does.
	if ran := runInstall(t, script, home, "--scopes", "READ"); ran != "token\nfetch\n"+f.ts.URL+"\n--idtoken\n" {
		t.Errorf("install.sh with arguments ran %q", ran)
	}
	if left, _ := filepath.Glob(filepath.Join(home, ".local", "bin", ".htcondor-install.*")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	// No SSH certificates here yet: install-ssh.sh says so rather than
	// installing something that will fail.
	if status, body := get(PathClientInstallSSH); status != http.StatusServiceUnavailable {
		t.Errorf("install-ssh.sh without a CA: %d %s", status, body)
	}
	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	f.server.sshCASigner = signer
	status, script = get(PathClientInstallSSH)
	if status != http.StatusOK {
		t.Fatalf("install-ssh.sh: %d %s", status, script)
	}
	shellcheck(t, script)
	if ran := runInstall(t, script, t.TempDir(), "--name", "ap"); ran != "ssh\nadd\n"+f.ts.URL+"\n" {
		t.Errorf("install-ssh.sh ran the client with %q", ran)
	}

	// Where this server cannot mint IDTOKENs, install.sh does not ask
	// for one, which would fail the sign-in.
	f.server.signingKeyPath = ""
	status, script = get(PathClientInstall)
	if status != http.StatusOK {
		t.Fatalf("install.sh: %d %s", status, script)
	}
	shellcheck(t, script)
	if ran := runInstall(t, script, t.TempDir()); ran != "token\nfetch\n"+f.ts.URL+"\n" {
		t.Errorf("install.sh without IDTOKENs ran %q", ran)
	}
}

// The session gives the Connectors page each install line this server
// serves, and no other.
func TestClientInstallSessionAdvertisement(t *testing.T) {
	f := newSiteAgentFixtureWith(t, func(c *SiteAgentConfig) { c.Enabled = false }, nil, nil)
	me := func() AuthMeResponse {
		t.Helper()
		status, body := f.asUser(t, "alice", http.MethodGet, "/api/v1/auth/me", nil)
		if status != http.StatusOK {
			t.Fatalf("auth/me: %d %s", status, body)
		}
		var resp AuthMeResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("auth/me: %v", err)
		}
		return resp
	}
	resp := me()
	if resp.ClientInstallURL != "http://localhost:8080"+PathClientInstall {
		t.Errorf("install URL: %q", resp.ClientInstallURL)
	}
	if resp.ClientInstallSSHURL != "" {
		t.Errorf("SSH install URL with no certificate authority: %q", resp.ClientInstallSSHURL)
	}
	if !resp.ClientIDToken {
		t.Error("client_idtoken not set where IDTOKENs are minted")
	}

	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	f.server.sshCASigner = signer
	if got := me().ClientInstallSSHURL; got != "http://localhost:8080"+PathClientInstallSSH {
		t.Errorf("SSH install URL: %q", got)
	}
	f.server.sshToJobOff.Store(true)
	if got := me().ClientInstallSSHURL; got != "" {
		t.Errorf("SSH install URL with SSH to jobs off: %q", got)
	}
}

// An htcondor-api already installed that runs the site agent is kept,
// not replaced by the client: the agent may be running from it.
func TestClientInstallKeepsTheAgentsBinary(t *testing.T) {
	for _, tool := range []string{"curl", "awk", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s", tool)
		}
	}
	builds := t.TempDir()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	//nolint:gosec // G306: the build has to be executable
	if err := os.WriteFile(filepath.Join(builds, "htcondor-api-client-"+platform),
		[]byte("#!/bin/sh\necho client > \"$HOME/ran-with\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newSiteAgentFixtureWith(t, nil, func(c *Config) { c.Client = ClientDistConfig{Dir: builds} }, nil)
	f.server.oauth2Provider.UpdateIssuer(f.ts.URL)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+PathClientInstall, nil)
	status, script := f.do(t, req)
	if status != http.StatusOK {
		t.Fatalf("install.sh: %d", status)
	}

	home := t.TempDir()
	full := "#!/bin/sh\ncase \"$1\" in site-agent|ssh) exit 0 ;; esac\nprintf 'full %s\\n' \"$*\" > \"$HOME/ran-with\"\n"
	writeExecutable(t, filepath.Join(home, ".local", "bin", "htcondor-api"), full)
	if ran := runInstall(t, script, home); ran != "full token fetch "+f.ts.URL+" --idtoken\n" {
		t.Errorf("ran %q; want the agent's htcondor-api kept and run", ran)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".local", "bin", "htcondor-api")); string(data) != full { //nolint:gosec // G304: this test's file
		t.Error("the agent's htcondor-api was replaced")
	}
}

func writeExecutable(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // G306: has to be executable
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

func shellcheck(t *testing.T, script []byte) {
	t.Helper()
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		return
	}
	path := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(path, script, 0o600); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // G204: shellcheck, found on PATH, on a file this test wrote
	if out, err := exec.CommandContext(t.Context(), sc, "-s", "sh", path).CombinedOutput(); err != nil {
		t.Errorf("shellcheck: %v\n%s", err, out)
	}
}

// Without OAuth2 there is no signing in, so nothing to install.
func TestClientDistNeedsOAuth2(t *testing.T) {
	h := &Handler{}
	for _, handle := range []http.HandlerFunc{h.handleClientInstall, h.handleClientManifest, h.handleClientDownload} {
		w := httptest.NewRecorder()
		handle(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("status %d, want 503", w.Code)
		}
	}
}
