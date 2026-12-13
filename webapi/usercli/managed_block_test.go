package usercli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func TestManagedBlockInsertReplaceRemove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	writeFile(t, path, "Host mine\n\tUser me\n", 0o640)

	changed, err := setManagedBlock(path, "x", []string{"Include a"}, true, 0o600)
	if err != nil || !changed {
		t.Fatalf("insert: changed=%v err=%v", changed, err)
	}
	want := "# BEGIN htcondor-api x\nInclude a\n# END htcondor-api x\n\nHost mine\n\tUser me\n"
	if got := readFile(t, path); got != want {
		t.Fatalf("after insert:\n%s\nwant:\n%s", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want the file's own 0640 kept", info.Mode().Perm())
	}

	// Unchanged body: nothing written.
	changed, err = setManagedBlock(path, "x", []string{"Include a"}, true, 0o600)
	if err != nil || changed {
		t.Fatalf("repeat: changed=%v err=%v", changed, err)
	}

	// A block the person moved is replaced where it stands.
	moved := "Host mine\n\tUser me\n# BEGIN htcondor-api x\nInclude a\n# END htcondor-api x\n"
	writeFile(t, path, moved, 0o600)
	if _, err := setManagedBlock(path, "x", []string{"Include b"}, true, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := readFile(t, path), strings.Replace(moved, "Include a", "Include b", 1); got != want {
		t.Fatalf("after replace:\n%s\nwant:\n%s", got, want)
	}

	// Removing a block inserted at the top takes its blank line too.
	writeFile(t, path, "Host mine\n", 0o600)
	if _, err := setManagedBlock(path, "x", []string{"Include a"}, true, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := setManagedBlock(path, "x", nil, true, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "Host mine\n" {
		t.Fatalf("after remove: %q", got)
	}
}

func TestManagedBlockAppendsAndCreates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "user_config")
	if _, err := setManagedBlock(path, "y", []string{"A = 1"}, false, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "# BEGIN htcondor-api y\nA = 1\n# END htcondor-api y\n" {
		t.Fatalf("new file: %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("new file mode %v, want 0644", info.Mode().Perm())
	}

	writeFile(t, path, "B = 2\n", 0o644)
	if _, err := setManagedBlock(path, "y", []string{"A = 1"}, false, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "B = 2\n\n# BEGIN htcondor-api y\nA = 1\n# END htcondor-api y\n" {
		t.Fatalf("appended: %q", got)
	}
}

func TestManagedBlockFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "ssh_config")
	writeFile(t, target, "Host mine\n", 0o600)
	link := filepath.Join(dir, "config")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := setManagedBlock(link, "x", []string{"Include a"}, true, 0o600); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced by a file (err=%v)", err)
	}
	if !strings.Contains(readFile(t, target), "Include a") {
		t.Error("the link's target was not rewritten")
	}
}

func TestManagedBlockRefusesBrokenMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	writeFile(t, path, "# BEGIN htcondor-api x\nInclude a\n", 0o600)
	if _, err := setManagedBlock(path, "x", []string{"Include b"}, true, 0o600); err == nil {
		t.Fatal("a BEGIN with no END was accepted")
	}
	if got := readFile(t, path); got != "# BEGIN htcondor-api x\nInclude a\n" {
		t.Errorf("the file was changed: %q", got)
	}
}
