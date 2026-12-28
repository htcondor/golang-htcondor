package sandbox

import (
	"bytes"
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/droppriv"
)

// As root with account switching on, output is read as the job's owner:
// the owner's private files are readable, and a file only root can read
// is not, even though the job ad names it.
func TestOutputSandboxReadsAsTheOwnerPrivileged(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Test requires root privileges")
	}
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no nobody account: %v", err)
	}
	uid, _ := strconv.Atoi(nobody.Uid)
	gid, _ := strconv.Atoi(nobody.Gid)

	t.Setenv("CONDOR_CONFIG", "/dev/null")
	t.Setenv("_CONDOR_DROP_PRIVILEGES", "true")
	droppriv.ReloadDefaultManager()
	t.Cleanup(droppriv.ReloadDefaultManager)
	if !droppriv.DefaultManager().Enabled() {
		t.Skip("account switching is unavailable here")
	}

	// Not t.TempDir: its parent is private to root, so the owner could
	// not reach Iwd at all.
	iwd, err := os.MkdirTemp("", "outsandbox_priv_*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(iwd) })
	if err := os.Chown(iwd, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(iwd, 0o700); err != nil { //nolint:gosec // test directory
		t.Fatal(err)
	}
	private := filepath.Join(iwd, "out.txt")
	createTestFile(t, private, "owner only", 0o600)
	if err := os.Chown(private, uid, gid); err != nil {
		t.Fatal(err)
	}

	ad := classad.New()
	_ = ad.Set("Iwd", iwd)
	_ = ad.Set("Owner", "nobody")
	_ = ad.Set("TransferOutput", "out.txt")

	var buf bytes.Buffer
	if err := CreateOutputSandboxTar(context.Background(), ad, &buf); err != nil {
		t.Fatalf("reading the owner's own file: %v", err)
	}
	wantEntries(t, readTarContents(t, &buf), map[string]string{"out.txt": "owner only"})

	rootOnly := filepath.Join(t.TempDir(), "root.txt")
	createTestFile(t, rootOnly, "root only", 0o600)
	_ = ad.Set("TransferOutput", "out.txt,r.txt")
	_ = ad.Set("TransferOutputRemaps", "r.txt="+rootOnly)
	buf.Reset()
	if err := CreateOutputSandboxTar(context.Background(), ad, &buf); err == nil {
		t.Fatal("a file only root can read was read for the job's owner")
	}
}
