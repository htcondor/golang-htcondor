package usercli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/crypto/ssh"
)

func printSSHHelp() {
	fmt.Print(`USAGE:
    htcondor-api ssh <command> [OPTIONS]

COMMANDS:
    add <access-point-url>   Set up the access point's SSH gateway: sign in,
                             get a certificate, and write the ssh configuration
    list                     List the gateways set up, and their certificates
    remove <name>...         Remove gateways
    refresh <name>|--all     Renew certificates close to expiry. ssh runs this
                             itself before connecting to a gateway

Run 'htcondor-api ssh <command> --help' for a command's options.
`)
}

// runSSHCommand runs "htcondor-api ssh ...".
func runSSHCommand(args []string) error {
	if len(args) == 0 {
		printSSHHelp()
		return errors.New("no ssh command given")
	}
	switch args[0] {
	case "add":
		return runSSHAdd(args[1:])
	case "list":
		return runSSHList(args[1:])
	case "remove":
		return runSSHRemove(args[1:])
	case "refresh":
		return runSSHRefresh(args[1:])
	case "help", "-h", "--help":
		printSSHHelp()
		return nil
	}
	return fmt.Errorf("unknown ssh command %q (want add, list, remove or refresh)", args[0])
}

func printSSHAddHelp() {
	fmt.Print(`USAGE:
    htcondor-api ssh add <access-point-url> [OPTIONS]

DESCRIPTION:
    Set up an access point's SSH gateway so that

        ssh <name>                 reaches your default interactive session
        ssh +work@<name>           your session called "work"
        ssh 12345.0@<name>         job 12345.0

    It signs you in (as 'htcondor-api token fetch' does), makes a key for this
    gateway alone, gets a certificate for it, and writes ~/.ssh/htcondor/<name>/.
    ~/.ssh/config gets one line at the top, the first time:

        Include htcondor/*/config

    ssh then renews the certificate by itself, through 'htcondor-api ssh
    refresh', when it is close to expiry; when it cannot (you have not signed in
    for too long), the gateway asks you to sign in through a browser instead.

    Running it again for the same access point renews the certificate and
    rewrites the configuration.

OPTIONS:
    --name NAME         The ssh host name to use. Default: the first part of
                        the access point's host name.
    --gateway HOST[:PORT]
                        Where the gateway is, when the access point does not
                        publish it. Default port 22.
    --lifetime DURATION How long certificates last, e.g. 24h. Default 168h, the
                        most an access point issues.
    --no-edit-config    Do not edit ~/.ssh/config; print the line to add.
    --help, -h          Show this help message
`)
}

func runSSHAdd(args []string) error {
	fs := flag.NewFlagSet("ssh add", flag.ContinueOnError)
	name := fs.String("name", "", "")
	gateway := fs.String("gateway", "", "")
	lifetime := fs.Duration("lifetime", defaultSSHCertLifetime, "")
	noEdit := fs.Bool("no-edit-config", false, "")
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	positional, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		printSSHAddHelp()
		return nil
	}
	if len(positional) != 1 {
		return errors.New("usage: htcondor-api ssh add <access-point-url> [--name NAME] [--gateway HOST[:PORT]] [--lifetime DURATION] [--no-edit-config]")
	}
	accessPoint := strings.TrimSuffix(positional[0], "/")
	u, err := url.Parse(accessPoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%q is not an access point URL, such as https://ap.example.edu", positional[0])
	}
	if *lifetime < time.Minute {
		return errors.New("--lifetime must be at least a minute")
	}
	switch {
	case *name == "":
		*name = defaultSSHName(accessPoint)
		if shadowsHost(*name) {
			*name += "-gw"
		}
	case shadowsHost(*name):
		fmt.Printf("Warning: %q is also the name of a host; once set up, 'ssh %s' reaches the gateway instead.\n", *name, *name)
	}
	if err := validSSHName(*name); err != nil {
		return err
	}
	program, err := thisProgram()
	if err != nil {
		return err
	}
	root, err := sshRoot()
	if err != nil {
		return err
	}

	g, err := loadGateway(root, *name)
	switch {
	case err == nil:
		if g.AccessPoint != accessPoint {
			return fmt.Errorf("%q is already the gateway of %s; choose another with --name, or remove it first", *name, g.AccessPoint)
		}
	case errors.Is(err, os.ErrNotExist):
		if where, err := sshConfigMentions(*name); err != nil {
			return err
		} else if where != "" {
			return fmt.Errorf("your ssh configuration already says something about %q (%s); choose another name with --name", *name, where)
		}
		g = &sshGateway{Name: *name, AccessPoint: accessPoint, dir: filepath.Join(root, *name)}
	default:
		return err
	}
	g.TrustDomain = u.Host
	g.Program = program
	g.LifetimeSeconds = int64(lifetime.Seconds())
	if *gateway != "" {
		g.Host, g.Port, err = parseGatewayFlag(*gateway)
		if err != nil {
			return err
		}
		g.HostFromFlag = true
	}
	if err := checkHookProgram(g.Program); err != nil {
		return err
	}

	// Sign in first: nothing is written until there is a token to use.
	if err := runTokenFetch([]string{accessPoint, "--trust-domain", g.TrustDomain}); err != nil {
		return err
	}
	token, err := accessTokenFor(g.TrustDomain, false, time.Now())
	if err != nil {
		return err
	}

	if err := os.MkdirAll(g.dir, 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(g.path(sshLockFile), refreshLockWait)
	if err != nil {
		return err
	}
	err = g.renew(token)
	unlock()
	if err != nil {
		return err
	}
	_ = os.Remove(g.path(sshFailureFile))
	pub, _ := g.publicKey()
	fmt.Printf("\nCertificate for %s: %s\n", g.Name, describeCert(g.certificate(pub), time.Now()))

	if *noEdit {
		fmt.Printf("\nAdd this line to the TOP of ~/.ssh/config, before any Host or Match line:\n\n    %s\n", sshIncludeLine)
	} else if err := ensureSSHInclude(os.Stdout); err != nil {
		return err
	}

	fmt.Printf(`
Connect with:
    ssh %[1]s              your default interactive session
    ssh +work@%[1]s        your session called "work", started if you have none
    ssh 12345.0@%[1]s      job 12345.0
`, g.Name)
	return nil
}

// shadowsHost reports whether name already reaches a host, which a Host
// block for a gateway of the same name would take over: ssh reads the
// gateways' configuration before anything else in ~/.ssh/config.
func shadowsHost(name string) bool {
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, name)
	return err == nil && len(addrs) > 0
}

// renew gets a new certificate for the gateway's key, and follows the
// access point's published address and CA as it goes.
func (g *sshGateway) renew(token string) error {
	client := apiClient{base: g.AccessPoint, token: token}
	ca, err := client.sshCA()
	if err != nil {
		return err
	}
	caKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(ca.PublicKey))
	if err != nil {
		return fmt.Errorf("the access point's SSH CA is not a public key: %w", err)
	}
	if !g.HostFromFlag && ca.GatewayHost != "" {
		g.Host, g.Port = ca.GatewayHost, ca.GatewayPort
		if g.Port == 0 {
			g.Port = 22
		}
	}
	if g.Host == "" {
		return errors.New("the access point does not publish its SSH gateway's address; ask your site for it, and give it with --gateway HOST[:PORT]")
	}
	config, err := g.renderConfig()
	if err != nil {
		return err
	}

	pub, err := g.ensureKey()
	if err != nil {
		return err
	}
	issued, err := client.sshCertificate(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), g.LifetimeSeconds)
	if err != nil {
		return err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(issued.Certificate))
	if err != nil {
		return fmt.Errorf("the access point's certificate is unreadable: %w", err)
	}
	if cert, ok := key.(*ssh.Certificate); !ok || string(cert.Key.Marshal()) != string(pub.Marshal()) {
		return errors.New("the access point returned a certificate for some other key")
	}

	// The certificate and the CA first; the configuration that points at
	// them last, so ssh never reads a configuration naming files that are
	// not there yet.
	if err := g.writeIfChanged(sshCertFile, []byte(strings.TrimSpace(issued.Certificate)+"\n"), 0o644); err != nil {
		return err
	}
	if err := g.writeIfChanged(sshKnownHosts, []byte(g.knownHostsLine(caKey)), 0o644); err != nil {
		return err
	}
	if err := g.save(); err != nil {
		return err
	}
	return g.writeIfChanged(sshConfigFile, []byte(config), 0o644)
}

// ensureSSHInclude puts the Include line at the top of ~/.ssh/config,
// unless it, or a line of the person's own to the same effect, is there.
func ensureSSHInclude(out io.Writer) error {
	home, err := passwdHome()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lines, _, err := readLines(path)
	if err != nil {
		return err
	}
	if i := ownSSHInclude(lines); i >= 0 {
		warnIncludeScope(out, path, lines, i)
		return nil
	}
	changed, err := setManagedBlock(path, sshIncludeBlock, []string{sshIncludeLine}, true, 0o600)
	if err != nil {
		return err
	}
	if changed {
		_, _ = fmt.Fprintf(out, "Added %q to the top of %s.\n", sshIncludeLine, path)
		return nil
	}
	if begin, _, err := findManagedBlock(lines, sshIncludeBlock); err == nil && begin >= 0 {
		warnIncludeScope(out, path, lines, begin)
	}
	return nil
}

// ownSSHInclude is the index of an Include of the gateways' configuration
// that is not in the managed block, or -1.
func ownSSHInclude(lines []string) int {
	begin, end, err := findManagedBlock(lines, sshIncludeBlock)
	if err != nil {
		begin, end = -1, -1
	}
	for i, l := range lines {
		if i >= begin && i <= end {
			continue
		}
		fields := sshConfigFields(l)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "include") {
			continue
		}
		for _, f := range fields[1:] {
			if f == "htcondor/*/config" || f == "~/.ssh/htcondor/*/config" || strings.HasSuffix(f, "/.ssh/htcondor/*/config") {
				return i
			}
		}
	}
	return -1
}

// warnIncludeScope warns when the Include at line i comes after a Host or
// Match line, where ssh reads it only for the hosts that line matches.
func warnIncludeScope(out io.Writer, path string, lines []string, i int) {
	for _, l := range lines[:i] {
		fields := sshConfigFields(l)
		if len(fields) > 0 && (strings.EqualFold(fields[0], "host") || strings.EqualFold(fields[0], "match")) {
			_, _ = fmt.Fprintf(out, "Warning: in %s, %q comes after a %s line, so ssh reads it only for the hosts that line matches. Move it to the top.\n",
				path, sshIncludeLine, fields[0])
			return
		}
	}
}

// sshConfigFields splits an ssh_config line into its keyword and
// arguments, as ssh does for the purposes here: "Keyword=value" is
// "Keyword value", and a comment is nothing.
func sshConfigFields(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}
	if i := strings.IndexAny(line, " \t="); i > 0 && line[i] == '=' {
		line = line[:i] + " " + line[i+1:]
	}
	return strings.Fields(line)
}

// sshConfigMentions reports where ~/.ssh/config names host in a Host or
// Match line, or "" when it does not. Patterns are not expanded and
// Include is not followed: this is a guard against reusing a name the
// person already uses, not ssh's own matching.
func sshConfigMentions(host string) (string, error) {
	home, err := passwdHome()
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, ".ssh", "config")
	lines, _, err := readLines(path)
	if err != nil {
		return "", err
	}
	for n, l := range lines {
		fields := sshConfigFields(l)
		if len(fields) < 2 {
			continue
		}
		var names []string
		switch strings.ToLower(fields[0]) {
		case "host":
			names = fields[1:]
		case "match":
			for i := 1; i+1 < len(fields); i++ {
				switch strings.ToLower(fields[i]) {
				case "host", "originalhost":
					names = append(names, strings.Split(fields[i+1], ",")...)
				}
			}
		}
		for _, name := range names {
			if strings.EqualFold(strings.TrimPrefix(name, "!"), host) {
				return fmt.Sprintf("%s line %d", path, n+1), nil
			}
		}
	}
	return "", nil
}

func runSSHList(args []string) error {
	fs := flag.NewFlagSet("ssh list", flag.ContinueOnError)
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	positional, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		fmt.Print("USAGE:\n    htcondor-api ssh list\n\nList the SSH gateways 'ssh add' set up, and their certificates.\n")
		return nil
	}
	if len(positional) > 0 {
		return fmt.Errorf("ssh list takes no arguments, got %q", positional[0])
	}
	root, err := sshRoot()
	if err != nil {
		return err
	}
	gateways, err := listGateways(root)
	if err != nil {
		return err
	}
	return writeSSHList(os.Stdout, root, gateways, time.Now())
}

func writeSSHList(out io.Writer, root string, gateways []*sshGateway, now time.Time) error {
	if len(gateways) == 0 {
		_, err := fmt.Fprintf(out, "No SSH gateways set up (%s).\n", root)
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	w := &errWriter{w: tw}
	w.printf("NAME\tACCESS POINT\tGATEWAY\tCERTIFICATE\n")
	for _, g := range gateways {
		pub, _ := g.publicKey()
		w.printf("%s\t%s\t%s:%d\t%s\n", g.Name, g.AccessPoint, g.Host, g.Port, describeCert(g.certificate(pub), now))
	}
	if err := tw.Flush(); w.err == nil {
		w.err = err
	}
	return w.err
}

func runSSHRemove(args []string) error {
	fs := flag.NewFlagSet("ssh remove", flag.ContinueOnError)
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	names, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		fmt.Print(`USAGE:
    htcondor-api ssh remove <name>...

DESCRIPTION:
    Remove SSH gateways 'ssh add' set up: their directories under
    ~/.ssh/htcondor, key and certificate included. The Include line in
    ~/.ssh/config stays; with no gateways left it includes nothing.

    The access point is not told. A removed gateway's last certificate keeps
    working until it expires, unless you revoke it on the access point's
    Connectors page.
`)
		return nil
	}
	if len(names) == 0 {
		return errors.New("ssh remove needs the name of a gateway")
	}
	root, err := sshRoot()
	if err != nil {
		return err
	}
	gateways := make([]*sshGateway, 0, len(names))
	for _, n := range names {
		g, err := loadGateway(root, n)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no gateway called %q; 'htcondor-api ssh list' shows them", n)
		}
		if err != nil {
			return err
		}
		gateways = append(gateways, g)
	}
	now := time.Now()
	for _, g := range gateways {
		pub, _ := g.publicKey()
		cert := g.certificate(pub)
		if err := os.RemoveAll(g.dir); err != nil {
			return err
		}
		fmt.Printf("Removed %s.\n", g.Name)
		if usable(cert, now) {
			fmt.Printf("  Its certificate (%s) works until then; revoke it sooner at %s/connectors\n",
				describeCert(cert, now), g.AccessPoint)
		}
	}
	return nil
}

func runSSHRefresh(args []string) error {
	fs := flag.NewFlagSet("ssh refresh", flag.ContinueOnError)
	quiet := fs.Bool("quiet", false, "")
	force := fs.Bool("force", false, "")
	all := fs.Bool("all", false, "")
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	names, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		fmt.Print(`USAGE:
    htcondor-api ssh refresh [--quiet] [--force] <name>...|--all

DESCRIPTION:
    Renew the certificates of SSH gateways that are within a quarter of their
    lifetime (and at least an hour) of expiring. It never opens a browser or
    asks for a passphrase: the token it uses is renewed through a stored
    refresh token, or not at all.

    ssh runs 'htcondor-api ssh refresh --quiet <name>' itself before it
    connects to a gateway, from the Match line in the gateway's configuration.

OPTIONS:
    --quiet     Exit 0 whatever happens, and say something (on stderr) only
                when the certificate cannot be used: ssh then falls back to
                signing in through a browser. After a failure, do not try
                again for five minutes.
    --force     Renew even a certificate with plenty of time left.
    --all       Every gateway.
    --help, -h  Show this help message
`)
		return nil
	}
	if *all == (len(names) > 0) {
		return errors.New("usage: htcondor-api ssh refresh [--quiet] [--force] <name>...|--all")
	}
	if *quiet {
		httpTimeout = unattendedHTTPTimeout
	}
	root, err := sshRoot()
	if err != nil {
		return err
	}
	var gateways []*sshGateway
	if *all {
		if gateways, err = listGateways(root); err != nil {
			return err
		}
	} else {
		for _, n := range names {
			g, err := loadGateway(root, n)
			if err != nil {
				if *quiet {
					continue
				}
				return err
			}
			gateways = append(gateways, g)
		}
	}

	var failed []string
	for _, g := range gateways {
		msg, err := g.refresh(*force, *quiet, time.Now())
		switch {
		case err != nil && *quiet:
			// Silent while the certificate in hand still works: the
			// next connection tries again.
			pub, _ := g.publicKey()
			if !usable(g.certificate(pub), time.Now()) {
				fmt.Fprintf(os.Stderr, "htcondor-api: no usable certificate for %s (%v); the gateway will ask you to sign in. "+
					"'htcondor-api ssh add %s' renews it.\n", g.Name, err, g.AccessPoint)
			}
		case err != nil:
			failed = append(failed, g.Name)
			fmt.Printf("%s: %v\n", g.Name, err)
		case !*quiet:
			fmt.Printf("%s: %s\n", g.Name, msg)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not renew %s", strings.Join(failed, ", "))
	}
	return nil
}

// refresh renews the gateway's certificate if it needs it. Unattended, a
// renewal that failed recently is not tried again yet, and a renewal
// already under way elsewhere is left to finish while the certificate in
// hand still works.
func (g *sshGateway) refresh(force, unattended bool, now time.Time) (string, error) {
	pub, _ := g.publicKey()
	if !force && !needsRenewal(g.certificate(pub), now) {
		return describeCert(g.certificate(pub), now), nil
	}
	wait := refreshLockWait
	if usable(g.certificate(pub), now) {
		wait = 0
	}
	unlock, err := lockFile(g.path(sshLockFile), wait)
	if errors.Is(err, errLocked) && wait == 0 {
		return describeCert(g.certificate(pub), now), nil
	}
	if err != nil {
		return "", err
	}
	defer unlock()
	// Read again under the lock: the holder may have just renewed it.
	if !force && !needsRenewal(g.certificate(pub), time.Now()) {
		return describeCert(g.certificate(pub), now), nil
	}
	if unattended {
		if f, ok := g.lastFailure(); ok && time.Since(f.At) < unattendedBackoff {
			return "", fmt.Errorf("renewal failed at %s (%s); next try after %s",
				f.At.Local().Format(time.TimeOnly), f.Error, f.At.Add(unattendedBackoff).Local().Format(time.TimeOnly))
		}
	}

	err = g.renewWithStoredToken(unattended)
	if err != nil {
		g.recordFailure(err)
		return "", err
	}
	_ = os.Remove(g.path(sshFailureFile))
	pub, _ = g.publicKey()
	return "renewed, " + describeCert(g.certificate(pub), time.Now()), nil
}

func (g *sshGateway) renewWithStoredToken(unattended bool) error {
	token, err := accessTokenFor(g.TrustDomain, unattended, time.Now())
	if err != nil {
		return err
	}
	return g.renew(token)
}

func (g *sshGateway) lastFailure() (refreshFailure, bool) {
	var f refreshFailure
	data, err := os.ReadFile(g.path(sshFailureFile)) //nolint:gosec // G304: the gateway's own file
	if err != nil || json.Unmarshal(data, &f) != nil {
		return f, false
	}
	return f, true
}

func (g *sshGateway) recordFailure(err error) {
	if data, mErr := json.Marshal(refreshFailure{At: time.Now(), Error: err.Error()}); mErr == nil {
		_ = writeFileAtomicMode(g.path(sshFailureFile), data, 0o600)
	}
}
