package httpserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runJupyterLaunchScript runs the generated launch script under bash with
// stub helper and jupyter binaries. The stub jupyter prints its working
// directory and then one argument per line, so the test sees where
// JupyterLab would have started and what it was told.
//
// jobAd is written to a file named by _CONDOR_JOB_AD; nil leaves
// _CONDOR_JOB_AD unset. home is the value of HOME.
func runJupyterLaunchScript(t *testing.T, jobAd *string, home string) (scratch, cwd string, args []string, stderr string, err error) {
	t.Helper()
	bash, lookErr := exec.LookPath("bash")
	if lookErr != nil {
		t.Fatalf("bash is required to run the generated launch script: %v", lookErr)
	}

	scratch = t.TempDir()
	bin := t.TempDir()

	script := buildJupyterLaunchScript(jupyterLaunchScriptArgs{
		Universe:    "docker",
		UpstreamURL: "ws://api.example.com/api/v1/jupyter/instances/x/tunnel",
		BaseURL:     "/api/v1/jupyter/instances/x/proxy/",
		AllowOrigin: "http://api.example.com",
	})
	writeExec(t, filepath.Join(scratch, "jupyter-launch.sh"), script)
	writeExec(t, filepath.Join(scratch, "htcondor-jupyter-helper"), "#!/bin/sh\nexit 0\n")
	// The script's trap does not survive its exec, so the stub removes
	// the socket directory the script made under /tmp.
	writeExec(t, filepath.Join(bin, "jupyter"), `#!/bin/sh
pwd -P
for a in "$@"; do
    printf '%s\n' "$a"
    case "$a" in --ServerApp.sock=*) rm -rf "$(dirname "${a#--ServerApp.sock=}")" ;; esac
done
`)

	env := []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + home}
	if jobAd != nil {
		adPath := filepath.Join(scratch, ".job.ad")
		if werr := os.WriteFile(adPath, []byte(*jobAd), 0o600); werr != nil {
			t.Fatal(werr)
		}
		env = append(env, "_CONDOR_JOB_AD="+adPath)
	}

	cmd := exec.CommandContext(t.Context(), bash, "./jupyter-launch.sh") //nolint:gosec // G204: bash from LookPath, script generated above
	cmd.Dir = scratch
	cmd.Env = env
	var errBuf strings.Builder
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	if err != nil {
		return scratch, "", nil, errBuf.String(), err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	return scratch, lines[0], lines[1:], errBuf.String(), nil
}

func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // G306: test stubs must be executable
		t.Fatal(err)
	}
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func hasArgPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

// Without JupyterStartDir, or with "scratch", the session starts in the
// scratch directory and JupyterLab gets no root or preferred directory:
// the behavior every deployment had before the attribute existed.
func TestJupyterLaunchStartsInScratchByDefault(t *testing.T) {
	scratchAd := "JobUniverse = 5\nJupyterStartDir = \"scratch\"\n"
	noAttrAd := "JobUniverse = 5\nOwner = \"alice\"\n"
	for _, tc := range []struct {
		name  string
		jobAd *string
	}{
		{"no job ad", nil},
		{"attribute absent", &noAttrAd},
		{"scratch", &scratchAd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			scratch, cwd, args, stderr, err := runJupyterLaunchScript(t, tc.jobAd, home)
			if err != nil {
				t.Fatalf("launch script failed: %v\n%s", err, stderr)
			}
			if want := realPath(t, scratch); cwd != want {
				t.Errorf("cwd = %q, want scratch %q", cwd, want)
			}
			for _, flag := range []string{"--ServerApp.root_dir", "--ServerApp.preferred_dir"} {
				if hasArgPrefix(args, flag) {
					t.Errorf("%s passed in scratch mode: %q", flag, args)
				}
			}
		})
	}
}

// "home" starts JupyterLab in $HOME with the file browser rooted at /.
// The attribute name and value match case-insensitively, as ClassAd
// names and string comparison do.
func TestJupyterLaunchStartsInHome(t *testing.T) {
	for _, ad := range []string{
		"JobUniverse = 5\nJupyterStartDir = \"home\"\n",
		"jupyterstartdir = \"Home\"",
	} {
		t.Run(ad, func(t *testing.T) {
			home := t.TempDir()
			_, cwd, args, stderr, err := runJupyterLaunchScript(t, &ad, home)
			if err != nil {
				t.Fatalf("launch script failed: %v\n%s", err, stderr)
			}
			if want := realPath(t, home); cwd != want {
				t.Errorf("cwd = %q, want HOME %q", cwd, want)
			}
			wantArgs := []string{"--ServerApp.root_dir=/", "--ServerApp.preferred_dir=" + home}
			for _, w := range wantArgs {
				found := false
				for _, a := range args {
					if a == w {
						found = true
					}
				}
				if !found {
					t.Errorf("missing %q in %q", w, args)
				}
			}
		})
	}
}

// "home" never falls back to scratch, and a value other than "home" or
// "scratch" is refused. Both fail before JupyterLab starts.
func TestJupyterLaunchStartDirFailures(t *testing.T) {
	homeAd := "JupyterStartDir = \"home\"\n"
	badAd := "JupyterStartDir = \"/home/alice\"\n"
	for _, tc := range []struct {
		name, home, wantErr string
		jobAd               *string
	}{
		{"home missing", "/nonexistent/htcondor-jupyter-test", "HOME (/nonexistent/htcondor-jupyter-test) is not a directory", &homeAd},
		{"unknown value", "", `JupyterStartDir = "/home/alice" in the job ad`, &badAd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := tc.home
			if home == "" {
				home = t.TempDir()
			}
			_, _, _, stderr, err := runJupyterLaunchScript(t, tc.jobAd, home)
			if err == nil {
				t.Fatal("launch script succeeded; want it to fail")
			}
			if !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr does not explain the failure; want %q in:\n%s", tc.wantErr, stderr)
			}
		})
	}
}
