package scim

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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

	// Reread when its content changes, whatever its times say: iri loses
	// its line, and the modification time is set back to what it was.
	before, _ := os.Stat(path)
	write("comanage "+secretHash("s-co")+" write\n", 0o600)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := authAs(t, c, "s-iri"); err == nil {
		t.Error("a client removed from the file was still admitted")
	}
	if caller, err := authAs(t, c, "s-co"); err != nil || caller.Constraint {
		t.Errorf("comanage after the change = %+v, %v", caller, err)
	}

	// Readable by others: refused outright.
	write("comanage "+secretHash("s-co")+" write\n", 0o640)
	if _, err := authAs(t, c, "s-co"); err == nil || err.Status != http.StatusServiceUnavailable {
		t.Errorf("a group-readable clients file was used: %v", err)
	}
	if c.LoadError() == nil {
		t.Error("LoadError did not report the mode")
	}
	// A symbolic link is not followed.
	write("comanage "+secretHash("s-co")+" write\n", 0o600)
	link := filepath.Join(filepath.Dir(path), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if (&ClientsFile{Path: link}).LoadError() == nil {
		t.Error("a clients file reached through a symbolic link was used")
	}
	if (&ClientsFile{Path: filepath.Dir(path)}).LoadError() == nil {
		t.Error("a directory was used as the clients file")
	}

	for _, body := range []string{"x y read\n", "x " + secretHash("a") + " admin\n", "x " + secretHash("a") + " read sudo\n", "x\n"} {
		if _, err := parseClients(path, []byte(body)); err == nil {
			t.Errorf("%q parsed", body)
		}
	}
}
