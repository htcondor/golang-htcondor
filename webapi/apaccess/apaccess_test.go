package apaccess

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

var testSettings = Settings{
	Schedd:    "o'brien@ap.example.edu",
	Collector: "cm1.example.edu, cm2.example.edu:9618?sock=collector",
	UIDDomain: "example.edu",
}

func TestAddToSubmit(t *testing.T) {
	for name, tt := range map[string]struct{ in, want string }{
		"none":              {"executable = x\nqueue\n", "htcondor_ap"},
		"keeps the others":  {"use_oauth_services = box, gdrive\nqueue 1\n", "box,gdrive,htcondor_ap"},
		"other spelling":    {"UseOAuthServices = box\nqueue\n", "box,htcondor_ap"},
		"last one wins":     {"use_oauth_services = other\nuse_oauth_services = box\nqueue\n", "box,htcondor_ap"},
		"continued line":    {"use_oauth_services = box, \\\n  gdrive\nqueue\n", "box,gdrive,htcondor_ap"},
		"a macro":           {"mine = box\nuse_oauth_services = $(mine)\nqueue\n", "box,htcondor_ap"},
		"a branch not used": {"use_oauth_services = box\nif false\nuse_oauth_services = no\nendif\nqueue\n", "box,htcondor_ap"},
		"no queue":          {"executable = x", "htcondor_ap"},
	} {
		t.Run(name, func(t *testing.T) {
			got := AddToSubmit(tt.in)
			if !Requested(got) {
				t.Errorf("the result does not ask for the credential:\n%s", got)
			}
			if !strings.Contains(got, "queue") {
				got += "\nqueue\n"
			}
			sf, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\n" + got))
			if err != nil {
				t.Fatal(err)
			}
			ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if services, _ := ad.EvaluateAttrString("OAuthServicesNeeded"); services != tt.want {
				t.Errorf("the job asks for %q, want %q", services, tt.want)
			}
			if marked, _ := ad.EvaluateAttrBool(SessionAttr); !marked {
				t.Error("the job is not marked")
			}
		})
	}
}

func TestRequested(t *testing.T) {
	for in, want := range map[string]bool{
		"use_oauth_services = htcondor_ap":                           true,
		"  Use_OAuth_Services=box,HTCondor_AP\r":                     true,
		"use_oauth_services = box, \\\n  htcondor_ap":                true,
		"svc = htcondor_ap\nuse_oauth_services = $(svc)":             true,
		`+OAuthServicesNeeded = "box htcondor_ap"`:                   true,
		`MY.OAuthServicesNeeded = "htcondor_ap"`:                     true,
		"use_oauth_services = htcondor_ap2":                          false,
		"use_oauth_services = htcondor_ap\nuse_oauth_services = box": false,
		"if false\nuse_oauth_services = htcondor_ap\nendif":          false,
		"# use_oauth_services = htcondor_ap":                         false,
		"arguments = use_oauth_services = htcondor_ap":               false,
		"": false,
	} {
		if got := Requested("executable = /bin/true\n" + in + "\nqueue\n"); got != want {
			t.Errorf("Requested(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSettingsValid(t *testing.T) {
	if !testSettings.Valid() {
		t.Error("good settings are not valid")
	}
	for _, s := range []Settings{
		{Collector: "c"}, {Schedd: "s"}, {Schedd: "s", Collector: " "},
		{Schedd: "s\nrm -rf /", Collector: "c"}, {Schedd: "s", Collector: "c\r"},
	} {
		if s.Valid() {
			t.Errorf("%+v is valid", s)
		}
	}
}

// sandbox is a job's scratch directory, with the starter's credential
// directory and a stand-in for HTCondor's tools on PATH.
type sandbox struct {
	t       *testing.T
	dir     string
	env     []string
	scratch string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	root := t.TempDir()
	// A space, because an execute directory's path is the site's choice.
	s := &sandbox{t: t, dir: root, scratch: filepath.Join(root, "dir 1")}
	for _, d := range []string{"tools", "dir 1/.condor_creds"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"condor_submit", "condor_submit_dag"} {
		s.write("tools/"+tool, "#!/bin/sh\nprintf 'real %s' \"${0##*/}\"\nfor a in \"$@\"; do printf ' <%s>' \"$a\"; done\necho\nexit ${FAKE_STATUS:-0}\n", 0o755)
	}
	s.write("dir 1/.condor_creds/"+CredentialFile, "a token\n", 0o600)
	s.env = []string{
		"HOME=" + root,
		"PATH=" + filepath.Join(root, "tools") + ":/usr/bin:/bin",
		"_CONDOR_SCRATCH_DIR=" + s.scratch,
		"_CONDOR_CREDS=" + filepath.Join(s.scratch, ".condor_creds"),
	}
	return s
}

func (s *sandbox) write(name, content string, mode os.FileMode) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), mode); err != nil {
		s.t.Fatal(err)
	}
}

// utilities makes a directory holding only the named system commands: the
// host running the test may have HTCondor's own tools in /usr/bin.
func (s *sandbox) utilities(names ...string) string {
	s.t.Helper()
	dir := s.t.TempDir()
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			s.t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			s.t.Fatal(err)
		}
	}
	return dir
}

// run runs a script and returns its output and whether it succeeded.
func (s *sandbox) run(shell, script string, extraEnv ...string) (string, bool) {
	s.t.Helper()
	cmd := exec.CommandContext(s.t.Context(), shell, "-c", script) //nolint:gosec // a shell and script this test chose
	cmd.Dir = s.scratch
	cmd.Env = append(append([]string{}, s.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func (s *sandbox) mustRun(shell, script string, extraEnv ...string) string {
	s.t.Helper()
	out, ok := s.run(shell, script, extraEnv...)
	if !ok {
		s.t.Fatalf("%s failed:\n%s", shell, out)
	}
	return out
}

func (s *sandbox) setup() {
	s.t.Helper()
	if out := s.mustRun("/bin/sh", "set -eu\n"+SetupScript(testSettings)+"echo done"); out != "done\n" {
		s.t.Fatalf("setup printed %q", out)
	}
}

// overSSH runs cmd as condor_ssh_to_job_shell_setup does.
func (s *sandbox) overSSH(cmd string, extraEnv ...string) (string, bool) {
	s.t.Helper()
	return s.run("/bin/bash", "eval ${SSH_ORIGINAL_COMMAND}", append(extraEnv, "SSH_ORIGINAL_COMMAND="+cmd)...)
}

func TestEnvironment(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	out, ok := s.overSSH(Command(`echo "$CONDOR_CONFIG|$_CONDOR_SCHEDD_HOST|$_CONDOR_COLLECTOR_HOST|$_CONDOR_UID_DOMAIN|$_CONDOR_FILESYSTEM_DOMAIN|$_CONDOR_SEC_CLIENT_AUTHENTICATION_METHODS"; echo "$_CONDOR_SEC_TOKEN_DIRECTORY"`))
	want := "ONLY_ENV|o'brien@ap.example.edu|cm1.example.edu, cm2.example.edu:9618?sock=collector|example.edu|spooled.o'brien@ap.example.edu|IDTOKENS\n" +
		filepath.Join(s.scratch, ".condor_creds") + "\n"
	if !ok || out != want {
		t.Errorf("environment is\n%swant\n%s", out, want)
	}
}

// Sourcing twice, as a terminal inside an already set up server does,
// must not grow PATH, and must survive the options launch scripts set.
func TestEnvironmentIsIdempotentUnderStrictOptions(t *testing.T) {
	for _, shell := range []string{"/bin/sh", "/bin/bash"} {
		s := newSandbox(t)
		out := s.mustRun(shell, "set -eu\n"+strings.TrimPrefix(AddToScript("#!/bin/sh\necho first", testSettings, true), "#!/bin/sh\n")+
			"\n"+sourceEnv+"\necho \"$PATH\"")
		if n := strings.Count(out, Dir+"/bin:"); n != 1 {
			t.Errorf("%s: the directory is on PATH %d times:\n%s", shell, n, out)
		}
	}
}

// Where the job has no credential, or never ran the setup, nothing may
// point the tools at an access point they cannot authenticate to.
func TestNoCredentialChangesNothing(t *testing.T) {
	for _, setup := range []bool{false, true} {
		s := newSandbox(t)
		if setup {
			s.setup()
			if err := os.Remove(filepath.Join(s.scratch, ".condor_creds", CredentialFile)); err != nil {
				t.Fatal(err)
			}
		}
		out, ok := s.overSSH(Command(`echo "[${CONDOR_CONFIG:-}]"; condor_submit a.sub`))
		if !ok || out != "[]\nreal condor_submit <a.sub>\n" {
			t.Errorf("setup=%v: got %q", setup, out)
		}
	}
}

func TestCondorSubmit(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	for cmd, want := range map[string]string{
		`condor_submit "my job.sub" -batch-name "a b"`: "real condor_submit <-spool> <my job.sub> <-batch-name> <a b>\n",
		`condor_submit -remote other a.sub`:            "real condor_submit <-remote> <other> <a.sub>\n",
		`condor_submit -spool a.sub`:                   "real condor_submit <-spool> <a.sub>\n",
		`condor_submit -name other a.sub`:              "real condor_submit <-name> <other> <a.sub>\n",
	} {
		if out, ok := s.overSSH(Command(cmd)); !ok || out != want {
			t.Errorf("%s ran %q, want %q", cmd, out, want)
		}
	}
	if out, ok := s.overSSH(Command("condor_submit a.sub"), "FAKE_STATUS=3"); ok {
		t.Errorf("a failed condor_submit reported success: %q", out)
	}
}

// Over SSH a job's PATH need not include HTCondor's tools; the starter
// says where its own are.
func TestToolsFromTheStarter(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	tools := filepath.Join(s.dir, "tools")
	path := "PATH=" + s.utilities("dirname")
	out, ok := s.overSSH(Command("condor_submit a.sub; condor_submit_dag -help"), path, "_CONDOR_BIN="+tools)
	if !ok || out != "real condor_submit <-spool> <a.sub>\nreal condor_submit_dag <-help>\n" {
		t.Errorf("got ok=%v %q", ok, out)
	}
	out, _ = s.overSSH(Command(`echo "$PATH"`), path, "_CONDOR_BIN="+tools)
	if !strings.HasSuffix(out, ":"+tools+"\n") {
		t.Errorf("PATH does not end in the starter's tools: %q", out)
	}
}

func TestCondorSubmitDag(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	if out, ok := s.overSSH(Command("condor_submit_dag a.dag")); ok || !strings.Contains(out, "cannot be submitted from inside a job") {
		t.Errorf("a DAG was not refused (ok=%v): %q", ok, out)
	}
	if out, ok := s.overSSH(Command("condor_submit_dag -no_submit a.dag")); !ok || out != "real condor_submit_dag <-no_submit> <a.dag>\n" {
		t.Errorf("-no_submit gave ok=%v %q", ok, out)
	}
}

func TestToolsMissing(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	for _, tool := range []string{"condor_submit", "condor_submit_dag"} {
		if err := os.Remove(filepath.Join(s.dir, "tools", tool)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat("/usr/bin/condor_submit"); err == nil {
		t.Skip("HTCondor's tools are installed in /usr/bin")
	}
	out, ok := s.overSSH(Command("condor_submit a.sub"))
	if ok || !strings.Contains(out, "not installed in this job's environment") {
		t.Errorf("ok=%v, output %q", ok, out)
	}
}

// A login shell reads /etc/profile and the user's own start-up, either of
// which may set PATH afresh. The session's condor_submit still comes first.
func TestLoginShell(t *testing.T) {
	for name, path := range map[string]string{"replaces PATH": ":/usr/bin:/bin", "adds to PATH": ":$PATH"} {
		t.Run(name, func(t *testing.T) { testLoginShell(t, path) })
	}
}

func testLoginShell(t *testing.T, path string) {
	s := newSandbox(t)
	s.setup()
	s.write(".bash_profile", "PATH=\""+filepath.Join(s.dir, "tools")+path+"\"\nexport PATH MINE=yes\n", 0o600)
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", "eval ${SSH_ORIGINAL_COMMAND}")
	cmd.Dir = s.scratch
	cmd.Env = append(append([]string{}, s.env...), "SHELL=/bin/bash", "SSH_ORIGINAL_COMMAND="+LoginCommand)
	cmd.Stdin = strings.NewReader("echo mine=$MINE\ncondor_submit a.sub\nexit\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("login shell: %v\n%s", err, out)
	}
	// Exactly the commands' output: no prompts, as for any shell whose
	// commands are piped to it.
	if want := "mine=yes\nreal condor_submit <-spool> <a.sub>\n"; string(out) != want {
		t.Errorf("printed\n%swant\n%s", out, want)
	}
}

// A shell that arrives before the job's script has run waits for it.
func TestLoginWaitsForSetup(t *testing.T) {
	s := newSandbox(t)
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", "echo waiting; eval ${SSH_ORIGINAL_COMMAND}")
	cmd.Dir = s.scratch
	cmd.Env = append(append([]string{}, s.env...), "SHELL=/bin/bash", "SSH_ORIGINAL_COMMAND="+LoginCommand)
	cmd.Stdin = strings.NewReader("condor_submit a.sub\nexit\n")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.setup()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("login shell: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "real condor_submit <-spool> <a.sub>") {
		t.Errorf("the shell was not set up:\n%s", out.String())
	}
}

// A job whose script never ran the setup still gives a shell.
func TestLoginWithoutSetup(t *testing.T) {
	s := newSandbox(t)
	// Stand in for sleep, so the wait costs nothing.
	s.write("tools/sleep", "#!/bin/sh\n", 0o755)
	start := time.Now()
	out, ok := s.overSSH(LoginCommand, "SHELL=/bin/echo")
	if !ok || out != "\n" {
		t.Errorf("got ok=%v %q after %s, want the plain shell", ok, out, time.Since(start))
	}
}
