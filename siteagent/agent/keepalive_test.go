// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build unix

package agent

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTable is a crontab or scrontab that keeps its table in
// $FAKE_CRON/<name>.tab and logs its arguments. FAKE_CRON_DISABLED
// names a tool that refuses, as scrontab does where Slurm turns it off.
const fakeTable = `#!/bin/sh
name=$(basename "$0")
echo "$name $*" >> "$FAKE_CRON/calls"
if [ "$FAKE_CRON_DISABLED" = "$name" ]; then
    echo "$name: fatal: $name is disabled on this cluster" >&2
    exit 1
fi
case "$1" in
-l)
    if [ -f "$FAKE_CRON/$name.tab" ]; then cat "$FAKE_CRON/$name.tab"; exit 0; fi
    echo "no crontab for tester" >&2
    exit 1 ;;
-)
    cat > "$FAKE_CRON/$name.tab" ;;
*)
    echo "unexpected arguments: $*" >&2
    exit 2 ;;
esac
`

// cronFixture makes PATH a directory of fake tools, with links to the
// few real commands they use, and nothing else: the real crontab must
// never be found. It returns where the fakes keep their tables.
func cronFixture(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil { //nolint:gosec // fake tools must be executable
		t.Fatal(err)
	}
	for _, tool := range tools {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(fakeTable), 0o755); err != nil { //nolint:gosec // fake tools must be executable
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"cat", "basename", "date", "printf"} {
		path, err := exec.LookPath(cmd)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if err := os.Symlink(path, filepath.Join(bin, cmd)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("FAKE_CRON", dir)
	t.Setenv("FAKE_CRON_DISABLED", "")
	return dir
}

func table(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name+".tab")) //nolint:gosec // the test's own file
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testKeepalive(t *testing.T, out *bytes.Buffer) *Keepalive {
	t.Helper()
	k := NewKeepalive(filepath.Join(t.TempDir(), "state"),
		[]string{"/home/u/.local/bin/htcondor-api", "site-agent", "start", "--if-not-running", "--server", "https://ap.example.edu"}, out)
	return k
}

// The user's own entries, as a person writes them: variables, comments,
// blank lines, and a last line with no newline.
const userTable = "MAILTO=me@example.edu\n# nightly backup\n0 3 * * * rsync -a ~/data /backup  # keep\n\n*/5 * * * * echo hi"

// keepaliveBlocks counts the agent's markers in a table.
func keepaliveBlocks(tab string) int { return strings.Count(tab, keepaliveMarker) }

// With scrontab offered, the entry goes there, once however often
// keepalive runs, after the user's entries, which stay as they were.
//
// scrontab is the fallback, for a login node with no crontab: here there
// is none.
func TestKeepaliveScrontab(t *testing.T) {
	dir := cronFixture(t, "scrontab")
	if err := os.WriteFile(filepath.Join(dir, "scrontab.tab"), []byte(userTable), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	k := testKeepalive(t, &out)
	for range 3 {
		if err := k.Add(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	tab := table(t, dir, "scrontab")
	if keepaliveBlocks(tab) != 1 || !strings.HasPrefix(tab, userTable+"\n"+keepaliveMarker) {
		t.Fatalf("scrontab:\n%s", tab)
	}
	if !strings.Contains(tab, "#SCRON --job-name=htcondor-site-agent-keepalive") ||
		!strings.Contains(tab, "*/10 * * * * /bin/sh "+k.ScriptPath()) {
		t.Fatalf("entry:\n%s", tab)
	}
	if !strings.Contains(out.String(), "Updated the scrontab entry") {
		t.Fatalf("output: %s", out.String())
	}

	if err := k.Remove(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := table(t, dir, "scrontab"); got != userTable+"\n" {
		t.Fatalf("after remove:\n%q\nwant\n%q", got, userTable+"\n")
	}
	if _, err := os.Stat(k.ScriptPath()); !os.IsNotExist(err) {
		t.Fatal("the script is still there")
	}
}

// Where scrontab is turned off, or missing, crontab; --use crontab picks
// it whatever scrontab says.
func TestKeepaliveCrontab(t *testing.T) {
	for _, c := range []struct {
		name     string
		tools    []string
		disabled string
		use      string
	}{
		{"scrontab disabled", []string{"scrontab", "crontab"}, "scrontab", ""},
		{"no scrontab", []string{"crontab"}, "", ""},
		{"forced", []string{"scrontab", "crontab"}, "", tableCrontab},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := cronFixture(t, c.tools...)
			t.Setenv("FAKE_CRON_DISABLED", c.disabled)
			if err := os.WriteFile(filepath.Join(dir, "crontab.tab"), []byte(userTable+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			k := testKeepalive(t, &out)
			k.Use = c.use
			if err := k.Add(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := k.Add(t.Context()); err != nil {
				t.Fatal(err)
			}
			tab := table(t, dir, "crontab")
			if keepaliveBlocks(tab) != 1 || !strings.HasPrefix(tab, userTable+"\n"+keepaliveMarker) ||
				strings.Contains(tab, "#SCRON") {
				t.Fatalf("crontab:\n%s", tab)
			}
			if table(t, dir, "scrontab") != "" {
				t.Fatal("scrontab was written")
			}
			if err := k.Remove(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := table(t, dir, "crontab"); got != userTable+"\n" {
				t.Fatalf("after remove: %q", got)
			}
		})
	}
}

// Neither tool: the line to add by hand.
func TestKeepaliveNoTable(t *testing.T) {
	cronFixture(t)
	var out bytes.Buffer
	k := testKeepalive(t, &out)
	if err := k.Add(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "*/10 * * * * /bin/sh "+k.ScriptPath()) ||
		!strings.Contains(out.String(), "scrontab is not on PATH") {
		t.Fatalf("output: %s", out.String())
	}
	if err := k.Remove(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// The script carries the environment cron lacks, the user's SBATCH_*
// defaults among it, and runs the start command with its arguments as
// given; a failure is logged.
func TestKeepaliveScript(t *testing.T) {
	cronFixture(t, "crontab")
	scratch := filepath.Join(t.TempDir(), "scratch dir")
	t.Setenv("SCRATCH", scratch)
	t.Setenv("SBATCH_ACCOUNT", "abc 123")
	t.Setenv("SBATCH_QOS", "it's")
	bin := t.TempDir()
	record := filepath.Join(bin, "record")
	agentPath := filepath.Join(bin, "the agent")
	if err := os.WriteFile(agentPath, []byte("#!/bin/sh\nprintf '%s|' \"$@\" > \""+record+"\"\necho \"$SCRATCH\" >> \""+record+"\"\necho \"$SBATCH_ACCOUNT|$SBATCH_QOS\" >> \""+record+"\"\n[ \"${FAIL:-0}\" = 0 ] || echo 'the agent cannot start' >&2\nexit ${FAIL:-0}\n"), 0o755); err != nil { //nolint:gosec // a fake agent, executable
		t.Fatal(err)
	}
	var out bytes.Buffer
	k := testKeepalive(t, &out)
	k.Command = []string{agentPath, "site-agent", "start", "--if-not-running", "--server", "https://ap.example.edu/a b"}
	if err := k.Add(t.Context()); err != nil {
		t.Fatal(err)
	}
	run := func(fail string) {
		cmd := exec.Command("/bin/sh", k.ScriptPath()) //nolint:gosec,noctx // the test's own script
		cmd.Env = []string{"PATH=/usr/bin:/bin", "FAIL=" + fail}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script: %v %s", err, b)
		}
	}
	run("0")
	got, _ := os.ReadFile(record) //nolint:gosec // the test's own file
	if string(got) != "site-agent|start|--if-not-running|--server|https://ap.example.edu/a b|"+scratch+"\nabc 123|it's\n" {
		t.Fatalf("the agent ran with %q", got)
	}
	if _, err := os.Stat(filepath.Join(k.Dir, "keepalive.log")); err == nil {
		t.Fatal("a success was logged")
	}
	run("3")
	if b, _ := os.ReadFile(filepath.Join(k.Dir, "keepalive.log")); !strings.Contains(string(b), "the agent cannot start") {
		t.Fatalf("the failure was not logged: %q", b)
	}
}

// Removing touches only the agent's block, even one with a stray
// #SCRON line before an entry of the user's below it.
func TestWithoutEntry(t *testing.T) {
	in := "a\n" + keepaliveMarker + ": x\n#SCRON --time=5\n*/10 * * * * /bin/sh /s/keepalive.sh\n#SCRON -p debug\n0 * * * * mine\n"
	got, found := withoutEntry([]byte(in))
	if !found || string(got) != "a\n#SCRON -p debug\n0 * * * * mine\n" {
		t.Fatalf("%v %q", found, got)
	}
	// A marker whose entry was deleted by hand takes only itself.
	in = "a\n" + keepaliveMarker + ": x\n0 * * * * mine\n"
	if got, _ := withoutEntry([]byte(in)); string(got) != "a\n0 * * * * mine\n" {
		t.Fatalf("%q", got)
	}
}

// With both tables working, crontab: an scrontab entry is a batch job,
// and the agent it starts would end with it.
func TestKeepalivePrefersCrontab(t *testing.T) {
	dir := cronFixture(t, "scrontab", "crontab")
	var out bytes.Buffer
	k := testKeepalive(t, &out)
	if err := k.Add(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(table(t, dir, "crontab"), keepaliveMarker) || table(t, dir, "scrontab") != "" {
		t.Fatalf("crontab:\n%s\nscrontab:\n%s", table(t, dir, "crontab"), table(t, dir, "scrontab"))
	}
}

// With --slurm-bin-dir, scrontab comes from the directory, not PATH;
// missing there, the reason names the directory.
func TestKeepaliveScrontabFromBinDir(t *testing.T) {
	cronDir := cronFixture(t) // no crontab or scrontab on PATH
	slurmBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(slurmBin, "scrontab"), []byte(fakeTable), 0o755); err != nil { //nolint:gosec // a fake tool, executable
		t.Fatal(err)
	}
	var out bytes.Buffer
	k := testKeepalive(t, &out)
	k.SlurmBinDir = slurmBin
	if err := k.Add(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tab := table(t, cronDir, "scrontab"); keepaliveBlocks(tab) != 1 {
		t.Fatalf("scrontab:\n%s\noutput: %s", tab, out.String())
	}
	out.Reset()
	k.SlurmBinDir = t.TempDir()
	if err := k.Add(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "scrontab is not an executable in "+k.SlurmBinDir) {
		t.Fatalf("output: %s", out.String())
	}
}
