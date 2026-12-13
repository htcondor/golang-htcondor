package usercli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestRenderSSHConfig(t *testing.T) {
	g := &sshGateway{
		Name: "ap1", AccessPoint: "https://ap1.example.edu", Host: "gw.example.edu", Port: 2222,
		Program: "/opt/100%/htcondor-api", dir: "/home/u/.ssh/htcondor/ap1",
	}
	got, err := g.renderConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Host ap1\n",
		"\tHostName gw.example.edu\n",
		"\tPort 2222\n",
		"\tIdentityFile \"/home/u/.ssh/htcondor/ap1/id_ed25519\"\n",
		"\tCertificateFile \"/home/u/.ssh/htcondor/ap1/id_ed25519-cert.pub\"\n",
		"\tIdentitiesOnly yes\n",
		"\tUserKnownHostsFile \"/home/u/.ssh/htcondor/ap1/known_hosts\"\n",
		// % is an ssh token character, doubled to stand for itself.
		"Match originalhost ap1 exec \"'/opt/100%%/htcondor-api' ssh refresh --quiet ap1\"\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config lacks %q:\n%s", want, got)
		}
	}

	for _, bad := range []string{"/opt/it's/htcondor-api", `/opt/"q"/htcondor-api`, "relative/htcondor-api"} {
		g.Program = bad
		if _, err := g.renderConfig(); err == nil {
			t.Errorf("program %q was accepted", bad)
		}
	}
	g.Program = "/usr/bin/htcondor-api"
	g.Host = "gw.example.edu\n\tProxyCommand evil"
	if _, err := g.renderConfig(); err == nil {
		t.Error("a host name carrying another directive was accepted")
	}
}

func TestDefaultSSHName(t *testing.T) {
	for in, want := range map[string]string{
		"https://ap2001.chtc.wisc.edu":      "ap2001",
		"https://AP40.uw.osg-htc.org:8443/": "ap40",
		"https://192.168.1.10":              "htcondor",
		"https://localhost:8080":            "localhost",
	} {
		if got := defaultSSHName(in); got != want {
			t.Errorf("defaultSSHName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGatewayFlag(t *testing.T) {
	for in, want := range map[string]struct {
		host string
		port int
	}{
		"gw.example.edu":      {"gw.example.edu", 22},
		"gw.example.edu:2222": {"gw.example.edu", 2222},
		"[2001:db8::1]:2222":  {"2001:db8::1", 2222},
	} {
		host, port, err := parseGatewayFlag(in)
		if err != nil || host != want.host || port != want.port {
			t.Errorf("parseGatewayFlag(%q) = %q, %d, %v", in, host, port, err)
		}
	}
	for _, bad := range []string{"gw:0", "gw:x", "gw example"} {
		if _, _, err := parseGatewayFlag(bad); err == nil {
			t.Errorf("parseGatewayFlag(%q) accepted", bad)
		}
	}
}

func testCert(t *testing.T, after, before time.Time) *ssh.Certificate {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return &ssh.Certificate{Key: key, ValidAfter: uint64(after.Unix()), ValidBefore: uint64(before.Unix())} //nolint:gosec // test times
}

func TestNeedsRenewal(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	cases := []struct {
		name   string
		cert   *ssh.Certificate
		renew  bool
		usable bool
	}{
		{"none", nil, true, false},
		{"fresh week", testCert(t, now.Add(-time.Hour), now.Add(week-time.Hour)), false, true},
		{"last quarter of a week", testCert(t, now.Add(-6*24*time.Hour), now.Add(24*time.Hour)), true, true},
		{"short, past the floor", testCert(t, now.Add(-90*time.Minute), now.Add(30*time.Minute)), true, true},
		{"short, before the floor", testCert(t, now.Add(-time.Minute), now.Add(2*time.Hour)), false, true},
		{"expired", testCert(t, now.Add(-week), now.Add(-time.Minute)), true, false},
	}
	for _, c := range cases {
		if got := needsRenewal(c.cert, now); got != c.renew {
			t.Errorf("%s: needsRenewal = %v, want %v", c.name, got, c.renew)
		}
		if got := usable(c.cert, now); got != c.usable {
			t.Errorf("%s: usable = %v, want %v", c.name, got, c.usable)
		}
	}
}

func useSSHHome(t *testing.T, sshConfig string) string {
	t.Helper()
	home := t.TempDir()
	saved := passwdHome
	passwdHome = func() (string, error) { return home, nil }
	t.Cleanup(func() { passwdHome = saved })
	if sshConfig != "" {
		writeFile(t, filepath.Join(home, ".ssh", "config"), sshConfig, 0o600)
	}
	return home
}

func TestSSHConfigMentions(t *testing.T) {
	useSSHHome(t, `# Host ap1 in a comment
Host *.example.edu bastion
	User me
Host=jump
Match originalhost login,AP2 exec "true"
`)
	for host, mentioned := range map[string]bool{
		"ap1": false, "bastion": true, "jump": true, "ap2": true, "login": true, "other": false,
	} {
		where, err := sshConfigMentions(host)
		if err != nil {
			t.Fatal(err)
		}
		if (where != "") != mentioned {
			t.Errorf("sshConfigMentions(%q) = %q, want mentioned=%v", host, where, mentioned)
		}
	}
}

func TestEnsureSSHInclude(t *testing.T) {
	home := useSSHHome(t, "Host mine\n\tUser me\n")
	var out bytes.Buffer
	if err := ensureSSHInclude(&out); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, filepath.Join(home, ".ssh", "config"))
	if !strings.HasPrefix(got, "# BEGIN htcondor-api ssh gateways\nInclude htcondor/*/config\n") {
		t.Fatalf("Include not at the top:\n%s", got)
	}
	out.Reset()
	if err := ensureSSHInclude(&out); err != nil {
		t.Fatal(err)
	}
	if again := readFile(t, filepath.Join(home, ".ssh", "config")); again != got {
		t.Errorf("a second run changed the file:\n%s", again)
	}
	if out.Len() != 0 {
		t.Errorf("a second run said %q", out.String())
	}

	// A line of the person's own is left alone, with a warning when it
	// sits where ssh reads it only for one host.
	home = useSSHHome(t, "Host mine\n\tUser me\nInclude ~/.ssh/htcondor/*/config\n")
	out.Reset()
	if err := ensureSSHInclude(&out); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(home, ".ssh", "config")); strings.Contains(got, "BEGIN") {
		t.Errorf("added a second Include:\n%s", got)
	}
	if !strings.Contains(out.String(), "comes after a Host line") {
		t.Errorf("no warning about the Include's scope: %q", out.String())
	}
}

func TestAutorefreshLine(t *testing.T) {
	for program, want := range map[string]string{
		"/usr/bin/htcondor-api":          "include command : /usr/bin/htcondor-api token refresh --quiet",
		"/Users/a b/bin/htcondor-api":    `include command : "'/Users/a b/bin/htcondor-api' token refresh --quiet"`,
		"/Users/o'neil/bin/htcondor-api": `include command : "'/Users/o''neil/bin/htcondor-api' token refresh --quiet"`,
	} {
		got, err := autorefreshLine(program)
		if err != nil || got != want {
			t.Errorf("autorefreshLine(%q) = %q, %v; want %q", program, got, err, want)
		}
	}
	for _, bad := range []string{"/opt/$(X)/htcondor-api", `/opt/"q"/htcondor-api`} {
		if _, err := autorefreshLine(bad); err == nil {
			t.Errorf("autorefreshLine(%q) accepted", bad)
		}
	}
}
