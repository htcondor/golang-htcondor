package config

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ReadSource reads text as a file at that point in the chain would be
// read: later wins, $(X) sees what came before, and metaknobs apply.
func TestReadSourceIsReadLikeAFile(t *testing.T) {
	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, TimeConstants: true})
	if err := c.ReadSource("defaults.conf", strings.NewReader(
		"A = 1\nB = $(A) two\nIDLE = 8 * $(HOUR)\nuse ROLE : Personal\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadSource("site.conf", strings.NewReader("A = 3\nB = $(B) three\n")); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"A":           "3",
		"B":           "3 two three",
		"IDLE":        "8 * 3600",
		"DAEMON_LIST": "MASTER COLLECTOR NEGOTIATOR STARTD SCHEDD",
	} {
		if got, _ := c.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if n := DefineInt("IDLE", 0, Startup, "").Get(c); n != 8*3600 {
		t.Errorf("IDLE as an integer = %d, want %d", n, 8*3600)
	}
}

// A Config made with NoLocalAccess refuses everything that touches the
// host in text given to ReadSource, and the error names the source.
func TestReadSourceHonoursNoLocalAccess(t *testing.T) {
	dir := t.TempDir()
	included := filepath.Join(dir, "included.conf")
	writeFile(t, included, "FROM_INCLUDE = yes\n")
	marker := filepath.Join(dir, "ran")
	t.Setenv("READ_SOURCE_SECRET", "s3cret")

	for name, text := range map[string]string{
		"include":         "include : " + included + "\n",
		"include ifexist": "include ifexist : " + included + "\n",
		"include command": "include command : touch " + marker + "\n",
	} {
		c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, TimeConstants: true, NoLocalAccess: true})
		err := c.ReadSource("profiles/demo.conf", strings.NewReader("X = 1\n"+text))
		if err == nil {
			t.Errorf("%s: ReadSource accepted it", name)
			continue
		}
		if !strings.Contains(err.Error(), "profiles/demo.conf") || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: error %q does not name the source and the refusal", name, err)
		}
		if _, ok := c.Get("FROM_INCLUDE"); ok {
			t.Errorf("%s: the included file was read", name)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("include command ran under NoLocalAccess")
	}

	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, NoLocalAccess: true})
	if err := c.ReadSource("profiles/demo.conf", strings.NewReader("X = $ENV(READ_SOURCE_SECRET)\n")); err != nil {
		t.Fatal(err)
	}
	if v, _, err := c.GetChecked("X"); err == nil || strings.Contains(v, "s3cret") {
		t.Errorf("$ENV under NoLocalAccess: value %q, error %v; want a refusal", v, err)
	}

	// Without NoLocalAccess the same include is read.
	open := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true})
	if err := open.ReadSource("trusted", strings.NewReader("include : "+included+"\n")); err != nil {
		t.Fatal(err)
	}
	if v, _ := open.Get("FROM_INCLUDE"); v != "yes" {
		t.Errorf("FROM_INCLUDE = %q without NoLocalAccess, want yes", v)
	}
}

// The htc-zygote pattern: embedded defaults first, then the admin's
// chain, which wins and can build on the defaults.
func TestReadSourceBeforeTheChain(t *testing.T) {
	dir := t.TempDir()
	confd := filepath.Join(dir, "config.d")
	mkdirs(t, confd)
	root := filepath.Join(dir, "htc-zygote.conf")
	writeFile(t, root, "ZYGOTE_ALLOWED_IMAGES = $(ZYGOTE_ALLOWED_IMAGES) ghcr.io/example/\n")
	writeFile(t, filepath.Join(confd, "00-install.conf"), "ZYGOTE_ALLOW_GPUS = true\n")

	c := NewEmptyWithOptions(ConfigOptions{ConfigFile: root, NoEnvOverrides: true})
	defaults := "LOCAL_CONFIG_DIR = " + confd + "\nZYGOTE_ALLOWED_IMAGES = hub.opensciencegrid.org/\nZYGOTE_ALLOW_GPUS = false\n"
	if err := c.ReadSource("defaults.conf", strings.NewReader(defaults)); err != nil {
		t.Fatal(err)
	}
	if err := c.LoadFromEnvironment(); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Get("ZYGOTE_ALLOWED_IMAGES"); got != "hub.opensciencegrid.org/ ghcr.io/example/" {
		t.Errorf("ZYGOTE_ALLOWED_IMAGES = %q", got)
	}
	if got := DefineBool("ZYGOTE_ALLOW_GPUS", false, Startup, "").Get(c); !got {
		t.Error("ZYGOTE_ALLOW_GPUS: config.d did not win over the defaults")
	}
	want := []string{root, filepath.Join(confd, "00-install.conf")}
	if got := c.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}
	o, _ := c.Origin("ZYGOTE_ALLOWED_IMAGES")
	if o.Kind != OriginFile || o.Name != root || o.Line != 1 {
		t.Errorf("Origin(ZYGOTE_ALLOWED_IMAGES) = %+v", o)
	}
	o, _ = c.Origin("LOCAL_CONFIG_DIR")
	if o.String() != "defaults.conf, line 1" {
		t.Errorf("Origin(LOCAL_CONFIG_DIR) = %q", o)
	}
}

// SkipDefaults with TimeConstants defines the time constants and
// nothing else, and treats them as built-ins.
func TestTimeConstantsWithSkipDefaults(t *testing.T) {
	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, TimeConstants: true})
	if err := c.ReadSource("p.conf", strings.NewReader("StartIdleTime = 30 * $(MINUTE)\n")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"SECOND": "1", "MINUTE": "60", "HOUR": "3600", "DAY": "86400", "WEEK": "604800"} {
		if got, ok := c.Get(name); !ok || got != want {
			t.Errorf("%s = %q (defined %v), want %q", name, got, ok, want)
		}
		if !c.IsDefault(name) {
			t.Errorf("IsDefault(%s) = false", name)
		}
		if o, _ := c.Origin(name); o.Kind != OriginDefault {
			t.Errorf("Origin(%s) = %v, want <Default>", name, o)
		}
	}
	if got := DefineSeconds("StartIdleTime", 0, Startup, "").Get(c); got != 30*time.Minute {
		t.Errorf("StartIdleTime = %v, want 30m", got)
	}
	if got := c.AssignedNames(); !reflect.DeepEqual(got, map[string]string{"STARTIDLETIME": "StartIdleTime"}) {
		t.Errorf("AssignedNames() = %v, want only StartIdleTime", got)
	}
	keys := c.Keys()
	if len(keys) != 6 {
		t.Errorf("Keys() = %q, want the five time constants and StartIdleTime", keys)
	}
	for _, name := range []string{"LOG", "FULL_HOSTNAME", "DETECTED_CPUS"} {
		if _, ok := c.Get(name); ok {
			t.Errorf("%s is defined; SkipDefaults should leave it out", name)
		}
	}

	bare := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true})
	if _, ok := bare.Get("MINUTE"); ok {
		t.Error("MINUTE defined without TimeConstants")
	}
	if _, ok := NewSubmitMacroSet(ConfigOptions{TimeConstants: true}).Get("MINUTE"); ok {
		t.Error("the submit macro set defined MINUTE; condor_submit does not")
	}
	full := NewEmpty()
	if o, _ := full.Origin("HOUR"); o.Kind != OriginDefault {
		t.Errorf("Origin(HOUR) with the param table = %v", o)
	}
	if _, ok := full.AssignedNames()["HOUR"]; ok {
		t.Error("HOUR is listed as assigned")
	}
}

func TestFilesListsTheChainInOrder(t *testing.T) {
	dir := t.TempDir()
	confd := filepath.Join(dir, "config.d")
	extra := filepath.Join(dir, "extra.d")
	incd := filepath.Join(dir, "inc")
	mkdirs(t, confd, extra, incd)
	root := filepath.Join(dir, "condor_config")
	local := filepath.Join(dir, "condor_config.local")
	script := filepath.Join(dir, "lcf.sh")
	writeFile(t, root, strings.Join([]string{
		"LOCAL_CONFIG_DIR = " + confd,
		"LOCAL_CONFIG_FILE = " + local + ", " + script + "|",
		"include : " + filepath.Join(incd, "a.conf"),
		"include ifexist : " + filepath.Join(incd, "missing.conf"),
		"include : " + filepath.Join(incd, "g*.conf"),
		"include command : echo FROM_CMD = 1",
		"",
	}, "\n"))
	writeFile(t, filepath.Join(incd, "a.conf"), "A = 1\n")
	writeFile(t, filepath.Join(incd, "g1.conf"), "G1 = 1\n")
	writeFile(t, filepath.Join(incd, "g2.conf"), "G2 = 1\n")
	writeFile(t, filepath.Join(confd, "10-b.conf"), "B = 1\n")
	writeFile(t, filepath.Join(confd, "00-a.conf"), "LOCAL_CONFIG_DIR = $(LOCAL_CONFIG_DIR) "+extra+"\n")
	writeFile(t, filepath.Join(confd, "skip.rpmnew"), "SKIPPED = 1\n")
	writeFile(t, filepath.Join(extra, "x.conf"), "X = 1\n")
	writeFile(t, local, "L = 1\n")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho FROM_LCF_CMD = 1\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}

	c, err := NewWithOptions(ConfigOptions{ConfigFile: root, NoEnvOverrides: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		root,
		filepath.Join(incd, "a.conf"),
		filepath.Join(incd, "g1.conf"),
		filepath.Join(incd, "g2.conf"),
		filepath.Join(confd, "00-a.conf"),
		filepath.Join(confd, "10-b.conf"),
		filepath.Join(extra, "x.conf"),
		local,
	}
	if got := c.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("Files() =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if got, want := c.Commands(), []string{"echo FROM_CMD = 1", script}; !reflect.DeepEqual(got, want) {
		t.Errorf("Commands() = %q, want %q", got, want)
	}
	// The result is a copy.
	c.Files()[0] = "changed"
	if c.Files()[0] != root {
		t.Error("Files() returned the Config's own slice")
	}
}

// Files lists the files as absolute paths even when the chain names
// them relative to the working directory.
func TestFilesAreAbsolute(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "root.conf"), "include : sub.conf\n")
	writeFile(t, filepath.Join(dir, "sub.conf"), "S = 1\n")
	t.Chdir(dir)
	c, err := NewWithOptions(ConfigOptions{ConfigFile: "root.conf", NoEnvOverrides: true})
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	want := []string{filepath.Join(wd, "root.conf"), filepath.Join(wd, "sub.conf")}
	if got := c.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}
	if o, _ := c.Origin("S"); o.Name != want[1] {
		t.Errorf("Origin(S).Name = %q, want %q", o.Name, want[1])
	}
}

func TestOriginOfEachKindOfSource(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "condor_config")
	inc := filepath.Join(dir, "inc.conf")
	writeFile(t, root, strings.Join([]string{
		"A = 1", //  1
		"",      //  2
		"# c",   //  3
		`B = x \`,
		`  y \`,
		"  z", //  6
		"C @=end",
		"l1",
		"l2",
		"@end",                // 10
		"D = 8 * $(HOUR)",     // 11
		"use ROLE : Personal", // 12
		"include : " + inc,    // 13
		`include command : printf 'CMD = 1\nCMD2 = 2\n'`, // 14
		"ZYGOTE.SCOPED = z", // 15
		"SCOPED = plain",    // 16
		"",
	}, "\n"))
	writeFile(t, inc, "E = 2\nA = 3\n")
	t.Setenv("_CONDOR_ORIGIN_TEST_ENV", "1")

	c, err := NewWithOptions(ConfigOptions{ConfigFile: root, Subsystem: "ZYGOTE"})
	if err != nil {
		t.Fatal(err)
	}
	c.Set("BY_SET", "1")
	if err := c.ReadSource("embedded", strings.NewReader("\nR = 1\n")); err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{
		"A":                               inc + ", line 2",
		"B":                               root + ", line 6",
		"C":                               root + ", line 10",
		"D":                               root + ", line 11",
		"DAEMON_LIST":                     root + ", line 12, use ROLE:Personal+2",
		"E":                               inc + ", line 1",
		"CMD2":                            `printf 'CMD = 1\nCMD2 = 2\n' |, line 2`,
		"SCOPED":                          root + ", line 15",
		"ORIGIN_TEST_ENV":                 "<Environment>",
		"BY_SET":                          "<Over>",
		"R":                               "embedded, line 2",
		"MINUTE":                          "<Default>",
		"NEGOTIATOR_INTERVAL":             "<Default>",
		"HOSTNAME":                        "<Detected>",
		"DETECTED_CPUS":                   "<Detected>",
		"LOCAL_CONFIG_DIR_EXCLUDE_REGEXP": "<Default>",
	} {
		o, ok := c.Origin(key)
		if !ok {
			t.Errorf("Origin(%s): not defined", key)
			continue
		}
		if got := o.String(); got != want {
			t.Errorf("Origin(%s) = %q, want %q", key, got, want)
		}
	}
	if o, _ := c.Origin("SCOPED"); o.Param != "ZYGOTE.SCOPED" {
		t.Errorf("Origin(SCOPED).Param = %q, want ZYGOTE.SCOPED", o.Param)
	}
	if o, _ := c.Origin("ORIGIN_TEST_ENV"); o.Name != "_CONDOR_ORIGIN_TEST_ENV" {
		t.Errorf("Origin(ORIGIN_TEST_ENV).Name = %q", o.Name)
	}
	if _, ok := c.Origin("NOT_DEFINED_ANYWHERE"); ok {
		t.Error("Origin of an undefined name reported ok")
	}
	// Case does not matter, as for Get.
	if o, _ := c.Origin("daemon_list"); o.Use != "ROLE:Personal" {
		t.Errorf("Origin(daemon_list).Use = %q", o.Use)
	}
}

// NewFromReader text is OriginText with no name.
func TestOriginOfNewFromReader(t *testing.T) {
	c, err := NewFromReaderWithOptions(strings.NewReader("X = 1\n"), ConfigOptions{SkipDefaults: true})
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := c.Origin("X"); o.Kind != OriginText || o.Line != 1 || o.String() != "<Text>, line 1" {
		t.Errorf("Origin(X) = %+v (%s)", o, o)
	}
}

// condorConfigValOracle runs condor_config_val against a root file with
// a clean environment: no user_config, and no _CONDOR_ variable but
// those in extraEnv. It skips when the tool is not installed, unless
// HTCONDOR_REQUIRE_CONFIG_ORACLE says it must be, and fails the test
// when the tool does.
func condorConfigValOracle(t *testing.T, root string, extraEnv []string, args ...string) string {
	t.Helper()
	out, err := runCondorConfigVal(t, root, extraEnv, args...)
	if err != nil {
		t.Fatalf("condor_config_val %q: %v\n%s", args, err, out)
	}
	return out
}

// runCondorConfigVal is condorConfigValOracle for a caller that expects
// the tool may fail, as it does for a name it cannot expand.
func runCondorConfigVal(t *testing.T, root string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	ccv, err := exec.LookPath("condor_config_val")
	if err != nil {
		if os.Getenv("HTCONDOR_REQUIRE_CONFIG_ORACLE") != "" {
			t.Fatal("condor_config_val is not on PATH, but HTCONDOR_REQUIRE_CONFIG_ORACLE says it should be")
		}
		t.Skip("condor_config_val not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ccv, args...) //nolint:gosec // test-controlled arguments
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CONDOR_CONFIG=" + root,
	}, extraEnv...)
	out, err := cmd.Output()
	return string(out), err
}

// Origin agrees with what condor_config_val -v prints after "# at:", and
// Files and Commands with what condor_config_val -config lists.
func TestOriginAndFilesMatchCondorConfigVal(t *testing.T) {
	dir := t.TempDir()
	confd := filepath.Join(dir, "config.d")
	mkdirs(t, confd)
	root := filepath.Join(dir, "condor_config")
	inc := filepath.Join(dir, "inc.conf")
	local := filepath.Join(dir, "local.conf")
	writeFile(t, root, strings.Join([]string{
		// HTCondor reads ~/.condor/user_config, found through the
		// password file rather than HOME; this package does not.
		"USER_CONFIG_FILE =",
		"LOCAL_CONFIG_DIR = " + confd,
		"LOCAL_CONFIG_FILE = " + local,
		"A = 1",
		"",
		"# comment",
		`B = x \`,
		`  y \`,
		"  z",
		"C @=end",
		"l1",
		"@end",
		"use ROLE : Personal",
		"use SECURITY : Strong",
		"include : " + inc,
		"include command : echo CMD = 1",
		"if defined A",
		"  IN_IF = 1",
		"endif",
		"",
	}, "\n"))
	writeFile(t, inc, "E = 2\nA = 3\n")
	writeFile(t, filepath.Join(confd, "50-d.conf"), "\n\nDIRVAL = 1\nB = $(B) more\n")
	writeFile(t, local, "LOC = 1\n")
	env := []string{"_CONDOR_ORIGIN_ORACLE_ENV=1"}

	names := []string{"A", "B", "C", "E", "CMD", "IN_IF", "DIRVAL", "LOC", "DAEMON_LIST",
		"SEC_DEFAULT_ENCRYPTION", "ORIGIN_ORACLE_ENV", "MINUTE", "HOUR", "HOSTNAME", "LOCAL_CONFIG_DIR"}
	out := condorConfigValOracle(t, root, env, append([]string{"-v"}, names...)...)
	want := map[string]string{}
	var current string
	for _, line := range strings.Split(out, "\n") {
		if name, _, ok := strings.Cut(line, " = "); ok && !strings.HasPrefix(line, " ") {
			current = strings.ToUpper(strings.TrimSpace(name))
		}
		if strings.HasPrefix(line, "C @=") {
			current = "C"
		}
		if at, ok := strings.CutPrefix(line, " # at: "); ok && current != "" {
			want[current] = at
		}
	}

	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		t.Setenv(k, v)
	}
	c, err := NewWithOptions(ConfigOptions{ConfigFile: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		w, ok := want[name]
		if !ok {
			t.Errorf("condor_config_val printed no location for %s:\n%s", name, out)
			continue
		}
		o, _ := c.Origin(name)
		if got := o.String(); got != w {
			t.Errorf("Origin(%s) = %q, condor_config_val says %q", name, got, w)
		}
	}

	// condor_config_val -config: the root file, then the local sources
	// in the order read, a command spelled with its '|'.
	cfgOut := condorConfigValOracle(t, root, nil, "-config")
	var sources []string
	for _, line := range strings.Split(cfgOut, "\n") {
		if s, ok := strings.CutPrefix(line, "\t"); ok {
			sources = append(sources, strings.TrimSpace(s))
		}
	}
	var wantFiles, wantCommands []string
	for _, s := range sources {
		if cmd, ok := strings.CutSuffix(s, " |"); ok {
			wantCommands = append(wantCommands, cmd)
		} else {
			wantFiles = append(wantFiles, s)
		}
	}
	if got := c.Files(); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("Files() = %q, condor_config_val -config lists %q", got, wantFiles)
	}
	if got := c.Commands(); !reflect.DeepEqual(got, wantCommands) {
		t.Errorf("Commands() = %q, condor_config_val -config lists %q", got, wantCommands)
	}
}
