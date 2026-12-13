//go:build darwin

package usercli

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// The Keychain is reached through /usr/bin/security rather than
// Security.framework, which would need cgo.
const securityBinary = "/usr/bin/security"

const (
	keychainService = "htcondor-api"
	keychainLabel   = "htcondor-api-token-store"
	// security(1) exits 44 when no item matches.
	securityItemNotFound = 44
)

// security -i splits its input on whitespace; every argument it is handed
// must be a single plain word.
var securityWord = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)

// securityTimeout bounds one security(1) run. A locked keychain makes it
// raise an unlock dialog, which is given time for a person to answer but
// does not hang a session with nobody at the screen.
const securityTimeout = 2 * time.Minute

func securityCommand(args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), securityTimeout)
	//nolint:gosec // G204: fixed binary; arguments are fixed words and a validated account name
	return exec.CommandContext(ctx, securityBinary, args...), cancel
}

// securityCLI is a keychain backed by security(1). keychainPath names a
// specific keychain file; empty means the user's default keychain.
type securityCLI struct {
	keychainPath string
}

func platformKeychain() keychain { return securityCLI{} }

func (s securityCLI) args(args ...string) []string {
	if s.keychainPath != "" {
		args = append(args, s.keychainPath)
	}
	return args
}

func (s securityCLI) get(account string) (string, error) {
	cmd, cancel := securityCommand(s.args("find-generic-password", "-s", keychainService, "-a", account, "-w")...)
	defer cancel()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == securityItemNotFound {
			return "", errKeychainItemNotFound
		}
		return "", fmt.Errorf("security find-generic-password: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// set writes the secret through security's interactive mode, on standard
// input, so it never appears in a process listing. The secret goes as hex
// (-X) so it needs no quoting.
func (s securityCLI) set(account, secret string) error {
	words := s.args("add-generic-password", "-U", "-s", keychainService, "-a", account, "-l", keychainLabel,
		"-X", hex.EncodeToString([]byte(secret)))
	for _, w := range words {
		if !securityWord.MatchString(w) {
			return fmt.Errorf("cannot pass %q to security -i", w)
		}
	}
	cmd, cancel := securityCommand("-i")
	defer cancel()
	cmd.Stdin = strings.NewReader(strings.Join(words, " ") + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("security add-generic-password: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s securityCLI) remove(account string) error {
	cmd, cancel := securityCommand(s.args("delete-generic-password", "-s", keychainService, "-a", account)...)
	defer cancel()
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == securityItemNotFound {
			return nil
		}
		return fmt.Errorf("security delete-generic-password: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
