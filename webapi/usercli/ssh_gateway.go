package usercli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// The SSH gateways "ssh add" sets up live one to a directory:
//
//	~/.ssh/config                    Include htcondor/*/config, at the top
//	~/.ssh/htcondor/<name>/
//	    config                       Host <name> ... and the renewal hook
//	    gateway.json                 the access point, the gateway, the program
//	    id_ed25519, id_ed25519.pub   a key for this gateway alone
//	    id_ed25519-cert.pub          its certificate
//	    known_hosts                  the gateway's CA, for this host alone
//
// so adding one is making a directory, removing one is deleting it, and
// nothing is shared between them but the one Include line. The access
// point's published address and CA are re-read at every renewal, so a
// gateway that moves or a CA that is replaced is followed without anyone
// editing anything.

const (
	sshGatewayFile  = "gateway.json"
	sshKeyFile      = "id_ed25519"
	sshCertFile     = sshKeyFile + "-cert.pub"
	sshKnownHosts   = "known_hosts"
	sshConfigFile   = "config"
	sshLockFile     = ".lock"
	sshFailureFile  = ".renewal-failure.json"
	sshIncludeBlock = "ssh gateways"
	// sshIncludeLine is relative: in a user's ssh_config, ssh takes a
	// relative Include from ~/.ssh, wherever the file itself really is.
	sshIncludeLine = "Include htcondor/*/" + sshConfigFile

	defaultSSHCertLifetime = 7 * 24 * time.Hour
	// sshRenewFloor is the least time left at which a certificate is
	// renewed; a quarter of its lifetime, when that is more.
	sshRenewFloor = time.Hour
)

var (
	sshNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	sshHostPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
)

// sshGateway is gateway.json: one SSH gateway "ssh add" set up.
type sshGateway struct {
	// Name is the ssh host alias, and the directory's name.
	Name string `json:"name"`
	// AccessPoint is the access point's URL, which issues the
	// certificates; TrustDomain names its token, as in "token fetch".
	AccessPoint string `json:"access_point"`
	TrustDomain string `json:"trust_domain"`
	// Host and Port are where to ssh: what the access point publishes,
	// unless HostFromFlag says they were given by hand.
	Host         string `json:"gateway_host"`
	Port         int    `json:"gateway_port"`
	HostFromFlag bool   `json:"gateway_from_flag,omitempty"`
	// LifetimeSeconds is the certificate lifetime asked for. The access
	// point may give less.
	LifetimeSeconds int64 `json:"lifetime_seconds"`
	// Program is the htcondor-api the renewal hook runs.
	Program string `json:"program"`

	dir string
}

// sshRoot is ~/.ssh/htcondor, under the home directory ssh itself uses.
func sshRoot() (string, error) {
	home, err := passwdHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "htcondor"), nil
}

func validSSHName(name string) error {
	if !sshNamePattern.MatchString(name) {
		return fmt.Errorf("%q cannot be a gateway name: use letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return nil
}

// defaultSSHName is the first label of the access point's host name.
func defaultSSHName(accessPoint string) string {
	u, err := url.Parse(accessPoint)
	if err != nil {
		return "htcondor"
	}
	label := strings.ToLower(strings.SplitN(u.Hostname(), ".", 2)[0])
	if validSSHName(label) != nil {
		return "htcondor"
	}
	if _, err := strconv.Atoi(label); err == nil {
		// An IP address.
		return "htcondor"
	}
	return label
}

func (g *sshGateway) path(file string) string { return filepath.Join(g.dir, file) }

// loadGateway reads the gateway called name. A directory without
// gateway.json is not one, and is reported as os.ErrNotExist.
func loadGateway(root, name string) (*sshGateway, error) {
	if err := validSSHName(name); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, name)
	data, err := os.ReadFile(filepath.Join(dir, sshGatewayFile)) //nolint:gosec // G304: the user's own ssh directory
	if err != nil {
		return nil, err
	}
	var g sshGateway
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, sshGatewayFile), err)
	}
	if g.Name != name {
		return nil, fmt.Errorf("%s names gateway %q, not %q", filepath.Join(dir, sshGatewayFile), g.Name, name)
	}
	g.dir = dir
	return &g, nil
}

// listGateways reads every gateway under root, by name.
func listGateways(root string) ([]*sshGateway, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*sshGateway
	for _, e := range entries {
		if !e.IsDir() || validSSHName(e.Name()) != nil {
			continue
		}
		g, err := loadGateway(root, e.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

func (g *sshGateway) save() error {
	data, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicMode(g.path(sshGatewayFile), append(data, '\n'), 0o600)
}

// sshConfigPath quotes a path for ssh_config, where % starts a token.
func sshConfigPath(p string) (string, error) {
	if strings.ContainsAny(p, "\"\\\n\r") {
		return "", fmt.Errorf("cannot put %q in an ssh configuration file", p)
	}
	return `"` + strings.ReplaceAll(p, "%", "%%") + `"`, nil
}

// renderConfig is the gateway's ssh_config.
func (g *sshGateway) renderConfig() (string, error) {
	if !sshHostPattern.MatchString(g.Host) {
		return "", fmt.Errorf("gateway host %q is not a host name", g.Host)
	}
	if g.Port < 1 || g.Port > 65535 {
		return "", fmt.Errorf("gateway port %d is out of range", g.Port)
	}
	var paths [3]string
	for i, f := range []string{sshKeyFile, sshCertFile, sshKnownHosts} {
		q, err := sshConfigPath(g.path(f))
		if err != nil {
			return "", err
		}
		paths[i] = q
	}
	if err := checkHookProgram(g.Program); err != nil {
		return "", err
	}
	program := "'" + strings.ReplaceAll(g.Program, "%", "%%") + "'"

	var b bytes.Buffer
	fmt.Fprintf(&b, "# Written by htcondor-api for %s, which rewrites it.\n", g.AccessPoint)
	fmt.Fprintf(&b, "# Remove with: htcondor-api ssh remove %s\n", g.Name)
	fmt.Fprintf(&b, "Host %s\n", g.Name)
	fmt.Fprintf(&b, "\tHostName %s\n", g.Host)
	fmt.Fprintf(&b, "\tPort %d\n", g.Port)
	fmt.Fprintf(&b, "\tIdentityFile %s\n", paths[0])
	fmt.Fprintf(&b, "\tCertificateFile %s\n", paths[1])
	fmt.Fprintf(&b, "\tIdentitiesOnly yes\n")
	fmt.Fprintf(&b, "\tUserKnownHostsFile %s\n", paths[2])
	b.WriteString("\n")
	b.WriteString("# Renews the certificate before ssh reads it. Sets nothing, so its exit\n")
	b.WriteString("# status does not matter.\n")
	fmt.Fprintf(&b, "Match originalhost %s exec \"%s ssh refresh --quiet %s\"\n", g.Name, program, g.Name)
	return b.String(), nil
}

// checkHookProgram refuses a program path the renewal hook cannot run.
// The command runs in the user's shell with the program in single quotes,
// which no escape can open, inside an ssh_config double-quoted argument.
func checkHookProgram(program string) error {
	if !filepath.IsAbs(program) || strings.ContainsAny(program, "'\"\\\n\r") {
		return fmt.Errorf("cannot run %q from an ssh configuration file", program)
	}
	return nil
}

// writeIfChanged writes data to the gateway's file, unless it holds it.
func (g *sshGateway) writeIfChanged(file string, data []byte, mode os.FileMode) error {
	if old, err := os.ReadFile(g.path(file)); err == nil && bytes.Equal(old, data) { //nolint:gosec // G304: the gateway's own file
		return nil
	}
	return writeFileAtomicMode(g.path(file), data, mode)
}

// knownHostsLine trusts ca for this gateway's host and nothing else. The
// file is consulted for this Host block alone, and the pattern narrows it
// further, whatever the access point's own known_hosts_line says.
func (g *sshGateway) knownHostsLine(ca ssh.PublicKey) string {
	return fmt.Sprintf("@cert-authority %s,[%s]:* %s\n", g.Host, g.Host,
		strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ca))))
}

// publicKey reads the gateway's public key.
func (g *sshGateway) publicKey() (ssh.PublicKey, error) {
	data, err := os.ReadFile(g.path(sshKeyFile + ".pub")) //nolint:gosec // G304: the gateway's own file
	if err != nil {
		return nil, err
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(data)
	return pub, err
}

// ensureKey returns the gateway's public key, generating the pair when
// there is none.
func (g *sshGateway) ensureKey() (ssh.PublicKey, error) {
	if pub, err := g.publicKey(); err == nil {
		if _, err := os.Stat(g.path(sshKeyFile)); err == nil {
			return pub, nil
		}
	}
	pubRaw, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	comment := fmt.Sprintf("htcondor-api %s on %s", g.Name, host)
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, err
	}
	pub, err := ssh.NewPublicKey(pubRaw)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomicMode(g.path(sshKeyFile), pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " " + comment + "\n"
	if err := writeFileAtomicMode(g.path(sshKeyFile+".pub"), []byte(line), 0o644); err != nil {
		return nil, err
	}
	// A certificate for the old key, if any, is no use now.
	_ = os.Remove(g.path(sshCertFile))
	return pub, nil
}

// certificate reads the saved certificate, or nil when there is none or
// it is not for pub.
func (g *sshGateway) certificate(pub ssh.PublicKey) *ssh.Certificate {
	data, err := os.ReadFile(g.path(sshCertFile)) //nolint:gosec // G304: the gateway's own file
	if err != nil {
		return nil
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(data)
	if err != nil {
		return nil
	}
	cert, ok := key.(*ssh.Certificate)
	if !ok || pub == nil || !bytes.Equal(cert.Key.Marshal(), pub.Marshal()) {
		return nil
	}
	return cert
}

// certTimes are a certificate's validity window.
func certTimes(cert *ssh.Certificate) (after, before time.Time, forever bool) {
	if cert.ValidBefore == ssh.CertTimeInfinity {
		return time.Unix(int64(cert.ValidAfter), 0), time.Time{}, true //nolint:gosec // a unix time
	}
	return time.Unix(int64(cert.ValidAfter), 0), time.Unix(int64(cert.ValidBefore), 0), false //nolint:gosec // unix times
}

// needsRenewal reports whether cert is missing or close enough to expiry
// at now to be replaced.
func needsRenewal(cert *ssh.Certificate, now time.Time) bool {
	if cert == nil {
		return true
	}
	after, before, forever := certTimes(cert)
	if forever {
		return false
	}
	threshold := max(before.Sub(after)/4, sshRenewFloor)
	return before.Sub(now) < threshold
}

// usable reports whether cert can log in at now.
func usable(cert *ssh.Certificate, now time.Time) bool {
	if cert == nil {
		return false
	}
	_, before, forever := certTimes(cert)
	return forever || now.Before(before)
}

// describeCert is a certificate's state, for "ssh list" and messages.
func describeCert(cert *ssh.Certificate, now time.Time) string {
	if cert == nil {
		return "none"
	}
	_, before, forever := certTimes(cert)
	switch {
	case forever:
		return "never expires"
	case !now.Before(before):
		return "expired " + before.Local().Format("2006-01-02 15:04")
	}
	return "valid until " + before.Local().Format("2006-01-02 15:04")
}

// parseGatewayFlag splits --gateway host[:port].
func parseGatewayFlag(s string) (string, int, error) {
	host, port := s, 22
	if h, p, err := net.SplitHostPort(s); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("--gateway %q: the port is not a number from 1 to 65535", s)
		}
		host, port = h, n
	}
	if !sshHostPattern.MatchString(host) {
		return "", 0, fmt.Errorf("--gateway %q is not host or host:port", s)
	}
	return host, port, nil
}
