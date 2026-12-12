package scim

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func secretHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func authAs(t *testing.T, c *ClientsFile, secret string) (*Caller, *Error) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/scim/v2/Users", nil)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return c.Authorize(req)
}

func TestClientsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clients")
	write := func(body string, mode os.FileMode) {
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("# provisioning\niri "+secretHash("s-iri")+" read\ncomanage "+secretHash("s-co")+" write constraint\n", 0o600)
	c := &ClientsFile{Path: path}

	caller, err := authAs(t, c, "s-iri")
	if err != nil || caller.Holder != "iri" || caller.Credential != "client:iri" || !caller.Read || caller.Write || caller.Constraint {
		t.Errorf("iri = %+v, %v", caller, err)
	}
	caller, err = authAs(t, c, "s-co")
	if err != nil || !caller.Write || !caller.Constraint {
		t.Errorf("comanage = %+v, %v", caller, err)
	}
	for _, bad := range []string{"", "s-other", "S-IRI"} {
		if _, err := authAs(t, c, bad); err == nil || err.Status != http.StatusUnauthorized {
			t.Errorf("secret %q: %v", bad, err)
		}
	}

	// Reread when it changes: iri loses its line.
	write("comanage "+secretHash("s-co")+" write\n", 0o600)
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := authAs(t, c, "s-iri"); err == nil {
		t.Error("a client removed from the file was still admitted")
	}
	if caller, err := authAs(t, c, "s-co"); err != nil || caller.Constraint {
		t.Errorf("comanage after the change = %+v, %v", caller, err)
	}

	// Readable by others: refused outright.
	write("comanage "+secretHash("s-co")+" write\n", 0o644)
	if err := os.Chtimes(path, future.Add(time.Hour), future.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := authAs(t, c, "s-co"); err == nil || err.Status != http.StatusServiceUnavailable {
		t.Errorf("a world-readable clients file was used: %v", err)
	}
	if c.LoadError() == nil {
		t.Error("LoadError did not report the mode")
	}

	for _, body := range []string{"x y read\n", "x " + secretHash("a") + " admin\n", "x " + secretHash("a") + " read sudo\n", "x\n"} {
		write(body, 0o600)
		if _, err := parseClientsFile(path, 0o600); err == nil {
			t.Errorf("%q parsed", body)
		}
	}
}
