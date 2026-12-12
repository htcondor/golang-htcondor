package scim

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ClientsFile authorizes htcondor-scim's clients from HTCONDOR_SCIM_CLIENTS_FILE.
// Each line is
//
//	<name> <sha256 of the secret, hex> <read|write> [constraint]
//
// with # comments. A client presents its secret as a bearer token; read
// holds scim:read, write holds scim:write, and constraint lets it use the
// constraint extension. The file is reread when it changes, and refused
// when anyone but its owner can read or write it.
type ClientsFile struct {
	Path string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	clients []fileClient
	err     error
}

type fileClient struct {
	name       string
	hash       [32]byte
	write      bool
	constraint bool
}

var _ Authorizer = (*ClientsFile)(nil)

// load rereads the file when its size or modification time changed.
func (c *ClientsFile) load() ([]fileClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, err := os.Stat(c.Path)
	if err != nil {
		c.clients, c.err = nil, fmt.Errorf("clients file: %w", err)
		return nil, c.err
	}
	if st.ModTime().Equal(c.modTime) && st.Size() == c.size && (c.clients != nil || c.err != nil) {
		return c.clients, c.err
	}
	c.modTime, c.size = st.ModTime(), st.Size()
	c.clients, c.err = parseClientsFile(c.Path, st.Mode())
	return c.clients, c.err
}

func parseClientsFile(path string, mode os.FileMode) ([]fileClient, error) {
	if mode.Perm()&0o077 != 0 {
		return nil, fmt.Errorf("clients file %s is accessible to others (mode %o); it must be readable by its owner only", path, mode.Perm())
	}
	f, err := os.Open(path) //nolint:gosec // G304: the operator's configured clients file
	if err != nil {
		return nil, fmt.Errorf("clients file: %w", err)
	}
	defer func() { _ = f.Close() }()
	out := []fileClient{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || len(fields) > 4 {
			return nil, fmt.Errorf("clients file %s line %d: want <name> <sha256> <read|write> [constraint]", path, n)
		}
		raw, err := hex.DecodeString(fields[1])
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("clients file %s line %d: the secret hash is not 64 hex digits", path, n)
		}
		fc := fileClient{name: fields[0]}
		copy(fc.hash[:], raw)
		switch fields[2] {
		case "read":
		case "write":
			fc.write = true
		default:
			return nil, fmt.Errorf("clients file %s line %d: scope must be read or write", path, n)
		}
		if len(fields) == 4 {
			if fields[3] != "constraint" {
				return nil, fmt.Errorf("clients file %s line %d: unknown flag %q", path, n, fields[3])
			}
			fc.constraint = true
		}
		out = append(out, fc)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("clients file: %w", err)
	}
	return out, nil
}

// Authorize implements Authorizer.
func (c *ClientsFile) Authorize(r *http.Request) (*Caller, *Error) {
	auth := r.Header.Get("Authorization")
	secret, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || secret == "" {
		return nil, &Error{Status: http.StatusUnauthorized, Detail: "SCIM needs a bearer secret"}
	}
	clients, err := c.load()
	if err != nil {
		return nil, &Error{Status: http.StatusServiceUnavailable, Detail: "the clients file cannot be used; see the daemon's log"}
	}
	sum := sha256.Sum256([]byte(secret))
	var found *fileClient
	for i := range clients {
		// Compare every entry, so the time taken does not say which.
		if subtle.ConstantTimeCompare(sum[:], clients[i].hash[:]) == 1 {
			found = &clients[i]
		}
	}
	if found == nil {
		return nil, &Error{Status: http.StatusUnauthorized, Detail: "the bearer secret was not accepted"}
	}
	return &Caller{Holder: found.name, Credential: "client:" + found.name, Read: true, Write: found.write, Constraint: found.constraint}, nil
}

// LoadError reports why the clients file cannot be used, or nil.
func (c *ClientsFile) LoadError() error {
	_, err := c.load()
	return err
}
