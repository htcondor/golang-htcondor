package config

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
)

// fleetTree is a repository laid out the way htc-fleetd composes one: a
// root file that includes a profile, the profile's drop-in directory and
// the machine's own file.
func fleetTree() fstest.MapFS {
	return fstest.MapFS{
		"fleet.conf": {Data: []byte(strings.Join([]string{
			"include : profiles/$(FLEET_PROFILE).conf",
			"include ifexist : profiles/$(FLEET_PROFILE)/*.conf",
			"include ifexist : machines/$(FLEET_MACHINE).conf",
			"",
		}, "\n"))},
		"profiles/gpu.conf": {Data: []byte("PROFILE = gpu\nSTART = true\nGPUS = 1\n")},
		// Out of name order on purpose: the glob must read 10 before 20.
		"profiles/gpu/20-more.conf":   {Data: []byte("GPUS = $(GPUS) + 1\nDROPIN = 20\n")},
		"profiles/gpu/10-base.conf":   {Data: []byte("GPUS = 4\nDROPIN = 10\n")},
		"profiles/gpu/README.md":      {Data: []byte("not configuration\n")},
		"profiles/cpu.conf":           {Data: []byte("PROFILE = cpu\n")},
		"machines/gpu-01.conf":        {Data: []byte("MACHINE = gpu-01\nSTART = false\n")},
		"machines/unrelated-host.cfg": {Data: []byte("MACHINE = wrong\n")},
	}
}

// newFSConfig makes a Config that reads root from fsys and has only what
// the files and set say, set before the chain is read.
func newFSConfig(t *testing.T, fsys fs.FS, root string, set map[string]string) (*Config, error) {
	t.Helper()
	cfg := NewEmptyWithOptions(ConfigOptions{FS: fsys, ConfigFile: root, SkipDefaults: true, NoEnvOverrides: true})
	for k, v := range set {
		cfg.Set(k, v)
	}
	return cfg, cfg.LoadFromEnvironment()
}

func wantFSValues(t *testing.T, cfg *Config, want map[string]string) {
	t.Helper()
	for k, v := range want {
		got, ok := cfg.Get(k)
		if !ok || got != v {
			t.Errorf("%s = %q (defined %v), want %q", k, got, ok, v)
		}
	}
}

func TestFSComposesProfileAndMachine(t *testing.T) {
	cfg, err := newFSConfig(t, fleetTree(), "fleet.conf", map[string]string{"FLEET_PROFILE": "gpu", "FLEET_MACHINE": "gpu-01"})
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{
		"PROFILE": "gpu",
		"MACHINE": "gpu-01",
		"START":   "false", // the machine file is read last and wins
		"GPUS":    "4 + 1",
		"DROPIN":  "20",
	})
	wantFiles := []string{
		"fleet.conf",
		"profiles/gpu.conf",
		"profiles/gpu/10-base.conf",
		"profiles/gpu/20-more.conf",
		"machines/gpu-01.conf",
	}
	if got := cfg.Files(); !reflect.DeepEqual(got, wantFiles) {
		t.Errorf("Files() = %q, want %q", got, wantFiles)
	}

	// A profile with no drop-in directory and a machine with no file of
	// its own are both optional.
	cfg, err = newFSConfig(t, fleetTree(), "fleet.conf", map[string]string{"FLEET_PROFILE": "cpu", "FLEET_MACHINE": "cpu-07"})
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"PROFILE": "cpu"})
	if _, ok := cfg.Get("MACHINE"); ok {
		t.Error("MACHINE is defined, but cpu-07 has no file")
	}
	if got, want := cfg.Files(), []string{"fleet.conf", "profiles/cpu.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	// The profile itself is not optional.
	if _, err := newFSConfig(t, fleetTree(), "fleet.conf", map[string]string{"FLEET_PROFILE": "tpu", "FLEET_MACHINE": "x"}); err == nil ||
		!strings.Contains(err.Error(), "profiles/tpu.conf") {
		t.Errorf("missing profile: err = %v, want one naming profiles/tpu.conf", err)
	}
}

// TestFSReadSourceThenChain is the other way to set the variables first:
// as text, before the chain.
func TestFSReadSourceThenChain(t *testing.T) {
	cfg := NewEmptyWithOptions(ConfigOptions{FS: fleetTree(), ConfigFile: "fleet.conf", SkipDefaults: true, NoEnvOverrides: true})
	if err := cfg.ReadSource("fleetd", strings.NewReader("FLEET_PROFILE = gpu\nFLEET_MACHINE = gpu-01\n")); err != nil {
		t.Fatal(err)
	}
	if err := cfg.LoadFromEnvironment(); err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"PROFILE": "gpu", "MACHINE": "gpu-01"})

	// An include in ReadSource text reads from the FS too.
	cfg = NewEmptyWithOptions(ConfigOptions{FS: fleetTree(), SkipDefaults: true})
	if err := cfg.ReadSource("text", strings.NewReader("include : ./profiles/cpu.conf\n")); err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"PROFILE": "cpu"})
	if got, want := cfg.Files(), []string{"profiles/cpu.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}
}

func TestFSGlobInclude(t *testing.T) {
	fsys := fstest.MapFS{
		"root.conf":     {Data: []byte("include : conf.d/*.conf\n")},
		"conf.d/c.conf": {Data: []byte("ORDER = $(ORDER) c\n")},
		"conf.d/a.conf": {Data: []byte("ORDER = a\n")},
		"conf.d/b.conf": {Data: []byte("ORDER = $(ORDER) b\n")},
		"conf.d/d.txt":  {Data: []byte("ORDER = wrong\n")},
		"empty/.keep":   {Data: nil},
	}
	cfg, err := newFSConfig(t, fsys, "root.conf", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"ORDER": "a b c"})
	if got, want := cfg.Files(), []string{"root.conf", "conf.d/a.conf", "conf.d/b.conf", "conf.d/c.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	// A plain include of a pattern nothing matches is an error, as on
	// disk; include ifexist is not.
	fsys["root.conf"] = &fstest.MapFile{Data: []byte("include : empty/*.conf\n")}
	if _, err := newFSConfig(t, fsys, "root.conf", nil); err == nil || !strings.Contains(err.Error(), "no files match") {
		t.Errorf("unmatched glob: err = %v", err)
	}
	fsys["root.conf"] = &fstest.MapFile{Data: []byte("include ifexist : empty/*.conf\ninclude ifexist : nowhere/*.conf\nX = 1\n")}
	cfg, err = newFSConfig(t, fsys, "root.conf", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"X": "1"})
}

func TestFSLocalConfigDirAndFile(t *testing.T) {
	fsys := fstest.MapFS{
		"condor_config": {Data: []byte(strings.Join([]string{
			"LOCAL_CONFIG_DIR = config.d, more.d",
			`LOCAL_CONFIG_DIR_EXCLUDE_REGEXP = ^((\..*)|(.*~)|(.*\.rpmnew))$`,
			"LOCAL_CONFIG_FILE = local.conf, missing.conf",
			"REQUIRE_LOCAL_CONFIG_FILE = false",
			"",
		}, "\n"))},
		"config.d/20-b":        {Data: []byte("ORDER = $(ORDER) 20\n")},
		"config.d/10-a":        {Data: []byte("ORDER = 10\n")},
		"config.d/10-a~":       {Data: []byte("ORDER = backup\n")},
		"config.d/.hidden":     {Data: []byte("ORDER = hidden\n")},
		"config.d/30.rpmnew":   {Data: []byte("ORDER = rpmnew\n")},
		"config.d/sub/x.conf":  {Data: []byte("ORDER = subdir\n")},
		"more.d/00-more":       {Data: []byte("ORDER = $(ORDER) more\n")},
		"local.conf":           {Data: []byte("ORDER = $(ORDER) local\nLOCAL_CONFIG_DIR = $(LOCAL_CONFIG_DIR), late.d\n")},
		"late.d/only-on-recan": {Data: []byte("ORDER = $(ORDER) late\n")},
	}
	cfg, err := newFSConfig(t, fsys, "condor_config", nil)
	if err != nil {
		t.Fatal(err)
	}
	// local.conf adds a directory, so the whole LOCAL_CONFIG_DIR list is
	// read again, as real_config does: config.d starts ORDER over.
	wantFSValues(t, cfg, map[string]string{"ORDER": "10 20 more late"})
	want := []string{"condor_config", "config.d/10-a", "config.d/20-b", "more.d/00-more", "local.conf", "late.d/only-on-recan"}
	if got := cfg.Files(); !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	// REQUIRE_LOCAL_CONFIG_FILE makes the missing file an error.
	fsys["condor_config"] = &fstest.MapFile{Data: []byte("LOCAL_CONFIG_FILE = missing.conf\nREQUIRE_LOCAL_CONFIG_FILE = true\n")}
	if _, err := newFSConfig(t, fsys, "condor_config", nil); err == nil || !strings.Contains(err.Error(), "missing.conf") {
		t.Errorf("required missing LOCAL_CONFIG_FILE: err = %v", err)
	}
}

func TestFSIncludeIfExistMissing(t *testing.T) {
	fsys := fstest.MapFS{"root.conf": {Data: []byte("include ifexist : not/here.conf\nX = 1\n")}}
	cfg, err := newFSConfig(t, fsys, "root.conf", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"X": "1"})
	if got, want := cfg.Files(), []string{"root.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	fsys["root.conf"] = &fstest.MapFile{Data: []byte("include : not/here.conf\n")}
	if _, err := newFSConfig(t, fsys, "root.conf", nil); err == nil || !strings.Contains(err.Error(), "not/here.conf") {
		t.Errorf("plain include of a missing file: err = %v", err)
	}
}

// TestFSRefusals checks each construct an FS refuses, and that the
// refusal is not swallowed by ifexist.
func TestFSRefusals(t *testing.T) {
	t.Setenv("FS_REFUSAL_PROBE", "host-secret")
	for _, tc := range []struct {
		name, text, want string
	}{
		{"absolute include", "include : /etc/passwd\n", `"/etc/passwd" is an absolute path`},
		{"absolute include ifexist", "include ifexist : /etc/passwd\n", `"/etc/passwd" is an absolute path`},
		{"absolute glob", "include ifexist : /etc/*.conf\n", `"/etc/*.conf" is an absolute path`},
		{"dotdot", "include : ../outside.conf\n", `"../outside.conf" has a ".." element`},
		{"dotdot inside", "include : sub/../../outside.conf\n", `has a ".." element`},
		{"dotdot that stays inside", "include : sub/../ok.conf\n", `has a ".." element`},
		{"dotdot ifexist glob", "include ifexist : ../*.conf\n", `has a ".." element`},
		{"empty include", "include ifexist : $(NOTHING)\n", "empty configuration file path"},
		{"include command", "include command : echo X = 1\n", "cannot run"},
		{"include ifexist command", "include ifexist command : echo X = 1\n", "cannot run"},
		{"include output", "include output : echo X = 1\n", "cannot run"},
		{"include trailing pipe", "include : echo X = 1 |\n", "cannot run"},
		{"ENV in include path", "include : $ENV(FS_REFUSAL_PROBE).conf\n", "$ENV() is not allowed"},
		{"LOCAL_CONFIG_FILE command", "LOCAL_CONFIG_FILE = make-config|\n", `cannot run "make-config"`},
		{"LOCAL_CONFIG_FILE absolute", "LOCAL_CONFIG_FILE = /etc/condor/condor_config.local\n", "is an absolute path"},
		{"LOCAL_CONFIG_DIR absolute", "LOCAL_CONFIG_DIR = /etc/condor/config.d\n", "is an absolute path"},
		{"LOCAL_CONFIG_DIR dotdot", "LOCAL_CONFIG_DIR = ../config.d\n", `has a ".." element`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"root.conf": {Data: []byte(tc.text)},
				"ok.conf":   {Data: []byte("X = 1\n")},
			}
			_, err := newFSConfig(t, fsys, "root.conf", nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "host-secret") {
				t.Errorf("the error leaks the environment: %v", err)
			}
		})
	}

	// The root file follows the same rules.
	for _, root := range []string{"/etc/condor/condor_config", "../condor_config", ""} {
		cfg := NewEmptyWithOptions(ConfigOptions{FS: fstest.MapFS{}, SkipDefaults: true})
		cfg.options.ConfigFile = root
		err := cfg.LoadFromEnvironment()
		if root == "" {
			// No ConfigFile: nothing is read, and $CONDOR_CONFIG is not
			// consulted.
			if err != nil {
				t.Errorf("no ConfigFile: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("ConfigFile %q: expected a refusal", root)
		}
	}

	// $ENV() in a value is refused when the value is expanded.
	cfg, err := newFSConfig(t, fstest.MapFS{"root.conf": {Data: []byte("V = $ENV(FS_REFUSAL_PROBE)\n")}}, "root.conf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := cfg.GetChecked("V"); err == nil || strings.Contains(got, "host-secret") {
		t.Errorf("$ENV() in a value: got %q, err %v", got, err)
	}
}

// TestFSCommandNeverRuns makes sure the refusal comes before the command
// runs, for every spelling.
func TestFSCommandNeverRuns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	// LOCAL_CONFIG_FILE is a list split on spaces, so its command is one
	// word.
	script := filepath.Join(dir, "touch-marker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	for _, text := range []string{
		"include command : touch " + marker + "\n",
		"include ifexist command : touch " + marker + "\n",
		"include : touch " + marker + " |\n",
		"LOCAL_CONFIG_FILE = " + script + "|\n",
	} {
		if _, err := newFSConfig(t, fstest.MapFS{"root.conf": {Data: []byte(text)}}, "root.conf", nil); err == nil || !strings.Contains(err.Error(), "cannot run") {
			t.Errorf("%q: err = %v, want a refusal", text, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%q ran its command", text)
		}
	}

	// The statement executor, which submit files go through, has its own
	// spellings: a trailing '|' makes a command, ifexist or not.
	for _, text := range []string{
		"include command : touch " + marker + "\n",
		"include : touch " + marker + " |\n",
		"include ifexist : touch " + marker + " |\n",
	} {
		stmts, err := Parse(NewLexer(strings.NewReader(text)))
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		cfg := NewEmptyWithOptions(ConfigOptions{FS: fstest.MapFS{}, SkipDefaults: true})
		if err := cfg.ExecuteStatements(stmts); err == nil || !strings.Contains(err.Error(), "cannot run") {
			t.Errorf("ExecuteStatements(%q): err = %v, want a refusal", text, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("ExecuteStatements(%q) ran its command", text)
		}
	}
}

func TestFSCircularInclude(t *testing.T) {
	fsys := fstest.MapFS{
		"root.conf": {Data: []byte("include : a.conf\n")},
		"a.conf":    {Data: []byte("include : sub/b.conf\n")},
		// Spelled differently, still the same FS path.
		"sub/b.conf": {Data: []byte("include : ./a.conf\n")},
	}
	if _, err := newFSConfig(t, fsys, "root.conf", nil); err == nil || !strings.Contains(err.Error(), "circular include") {
		t.Errorf("err = %v, want a circular include", err)
	}

	self := fstest.MapFS{"root.conf": {Data: []byte("include : .//root.conf\n")}}
	if _, err := newFSConfig(t, self, "root.conf", nil); err == nil || !strings.Contains(err.Error(), "circular include") {
		t.Errorf("self include: err = %v, want a circular include", err)
	}

	// Reading the same file twice in sequence is not a cycle.
	twice := fstest.MapFS{
		"root.conf": {Data: []byte("include : x.conf\ninclude : ./x.conf\n")},
		"x.conf":    {Data: []byte("N = $(N:0) + 1\n")},
	}
	cfg, err := newFSConfig(t, twice, "root.conf", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"N": "0 + 1 + 1"})
	if got, want := cfg.Files(), []string{"root.conf", "x.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}
}

func TestFSOrigin(t *testing.T) {
	cfg, err := newFSConfig(t, fleetTree(), "fleet.conf", map[string]string{"FLEET_PROFILE": "gpu", "FLEET_MACHINE": "gpu-01"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key  string
		want Origin
	}{
		{"PROFILE", Origin{Kind: OriginFile, Name: "profiles/gpu.conf", Line: 1, Param: "PROFILE"}},
		{"GPUS", Origin{Kind: OriginFile, Name: "profiles/gpu/20-more.conf", Line: 1, Param: "GPUS"}},
		{"START", Origin{Kind: OriginFile, Name: "machines/gpu-01.conf", Line: 2, Param: "START"}},
		{"FLEET_PROFILE", Origin{Kind: OriginSet, Param: "FLEET_PROFILE"}},
	} {
		got, ok := cfg.Origin(tc.key)
		if !ok || got != tc.want {
			t.Errorf("Origin(%s) = %+v, %v; want %+v", tc.key, got, ok, tc.want)
		}
	}
	if got, _ := cfg.Origin("START"); got.String() != "machines/gpu-01.conf, line 2" {
		t.Errorf("Origin(START).String() = %q", got.String())
	}
}

// TestFSNoIncludeAndNoLocalAccess checks how the older options combine
// with an FS: either refuses every include, and the chain is still read
// from the FS.
func TestFSNoIncludeAndNoLocalAccess(t *testing.T) {
	fsys := fstest.MapFS{
		"root.conf":      {Data: []byte("ROOT = 1\nLOCAL_CONFIG_DIR = config.d\nLOCAL_CONFIG_FILE = local.conf\n")},
		"config.d/a":     {Data: []byte("DIR = 1\n")},
		"local.conf":     {Data: []byte("LOCAL = 1\n")},
		"included.conf":  {Data: []byte("INCLUDED = 1\n")},
		"with-inc.conf":  {Data: []byte("include : included.conf\n")},
		"with-env.conf":  {Data: []byte("include : $ENV(HOME)\n")},
		"with-cmd.conf":  {Data: []byte("include command : echo X = 1\n")},
		"ifexist-x.conf": {Data: []byte("include ifexist : included.conf\n")},
	}
	for _, opts := range []ConfigOptions{
		{FS: fsys, NoInclude: true},
		{FS: fsys, NoLocalAccess: true},
	} {
		opts.SkipDefaults, opts.NoEnvOverrides = true, true
		opts.ConfigFile = "root.conf"
		cfg := NewEmptyWithOptions(opts)
		if err := cfg.LoadFromEnvironment(); err != nil {
			t.Fatalf("%+v: %v", opts, err)
		}
		wantFSValues(t, cfg, map[string]string{"ROOT": "1", "DIR": "1", "LOCAL": "1"})
		for _, root := range []string{"with-inc.conf", "ifexist-x.conf", "with-env.conf", "with-cmd.conf"} {
			opts.ConfigFile = root
			cfg := NewEmptyWithOptions(opts)
			if err := cfg.LoadFromEnvironment(); err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Errorf("NoInclude=%v NoLocalAccess=%v, %s: err = %v, want an include refusal", opts.NoInclude, opts.NoLocalAccess, root, err)
			}
			if _, ok := cfg.Get("INCLUDED"); ok {
				t.Errorf("%s: the include was read", root)
			}
		}
	}
}

// TestFSConfigRoot checks CONFIG_ROOT is the root file's directory in
// the FS, and that the detected values are still there without
// SkipDefaults.
func TestFSConfigRoot(t *testing.T) {
	fsys := fstest.MapFS{
		"pool/condor_config": {Data: []byte("include : $(CONFIG_ROOT)/extra.conf\n")},
		"pool/extra.conf":    {Data: []byte("EXTRA = yes\n")},
	}
	cfg, err := NewWithOptions(ConfigOptions{FS: fsys, ConfigFile: "pool/condor_config", NoEnvOverrides: true})
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"CONFIG_ROOT": "pool", "EXTRA": "yes"})
	if _, ok := cfg.Get("FULL_HOSTNAME"); !ok {
		t.Error("FULL_HOSTNAME is not detected")
	}
	if got, want := cfg.Files(), []string{"pool/condor_config", "pool/extra.conf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	cfg, err = NewWithOptions(ConfigOptions{FS: fsys, NoEnvOverrides: true})
	if err != nil {
		t.Fatal(err)
	}
	wantFSValues(t, cfg, map[string]string{"CONFIG_ROOT": "."})
	if got := cfg.Files(); len(got) != 0 {
		t.Errorf("no ConfigFile read %q", got)
	}
}

// writeTree writes an fstest.MapFS to dir on disk.
func writeTree(t *testing.T, dir string, tree fstest.MapFS) {
	t.Helper()
	for name, f := range tree {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFSMatchesDisk reads one tree from disk the usual way, with the
// working directory at its top so relative paths resolve as HTCondor
// resolves them, and through os.DirFS. The values and origins must be
// the same; the paths differ only in being absolute on disk.
func TestFSMatchesDisk(t *testing.T) {
	tree := fleetTree()
	tree["fleet.conf"] = &fstest.MapFile{Data: append(append([]byte(nil), tree["fleet.conf"].Data...),
		[]byte("LOCAL_CONFIG_DIR = config.d\nLOCAL_CONFIG_DIR_EXCLUDE_REGEXP = .*~$\nLOCAL_CONFIG_FILE = local.conf, ./absent.conf\nREQUIRE_LOCAL_CONFIG_FILE = false\n")...)}
	tree["config.d/a"] = &fstest.MapFile{Data: []byte("D = a\n")}
	tree["config.d/b"] = &fstest.MapFile{Data: []byte("D = $(D) b\nHEREDOC @=end\n  x\n  y\n@end\n")}
	tree["config.d/b~"] = &fstest.MapFile{Data: []byte("D = backup\n")}
	tree["local.conf"] = &fstest.MapFile{Data: []byte("if defined MACHINE\n  L = $(MACHINE)\nelse\n  L = none\nendif\nuse ROLE : Execute\n")}

	dir := t.TempDir()
	writeTree(t, dir, tree)
	t.Chdir(dir)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	for _, skip := range []bool{true, false} {
		set := map[string]string{"FLEET_PROFILE": "gpu", "FLEET_MACHINE": "gpu-01"}
		load := func(fsys fs.FS) *Config {
			t.Helper()
			cfg := NewEmptyWithOptions(ConfigOptions{FS: fsys, ConfigFile: "fleet.conf", SkipDefaults: skip, NoEnvOverrides: true})
			for k, v := range set {
				cfg.Set(k, v)
			}
			if err := cfg.LoadFromEnvironment(); err != nil {
				t.Fatalf("SkipDefaults=%v, FS=%v: %v", skip, fsys != nil, err)
			}
			return cfg
		}
		disk, viaFS := load(nil), load(os.DirFS(dir))

		toDisk := func(p string) string { return filepath.Join(wd, filepath.FromSlash(p)) }
		var wantFiles []string
		for _, f := range viaFS.Files() {
			wantFiles = append(wantFiles, toDisk(f))
		}
		if got := disk.Files(); !reflect.DeepEqual(got, wantFiles) {
			t.Errorf("SkipDefaults=%v: Files() on disk %q, through the FS %q", skip, got, viaFS.Files())
		}
		if len(wantFiles) != 8 {
			t.Errorf("SkipDefaults=%v: read %d files, want 8: %q", skip, len(wantFiles), viaFS.Files())
		}

		keys := disk.Keys()
		if len(keys) != len(viaFS.Keys()) {
			t.Errorf("SkipDefaults=%v: %d keys on disk, %d through the FS", skip, len(keys), len(viaFS.Keys()))
		}
		for _, k := range keys {
			draw, _ := disk.RawValue(k)
			fraw, _ := viaFS.RawValue(k)
			if draw != fraw {
				t.Errorf("SkipDefaults=%v: %s is %q on disk, %q through the FS", skip, k, draw, fraw)
			}
			// A $RANDOM_ macro, in some of HTCondor's defaults, expands
			// differently each time.
			if !strings.Contains(draw, "$RANDOM") && !strings.Contains(draw, "$(RANDOM") {
				dv, _, derr := disk.GetChecked(k)
				fv, _, ferr := viaFS.GetChecked(k)
				if dv != fv || (derr == nil) != (ferr == nil) {
					t.Errorf("SkipDefaults=%v: %s = %q (%v) on disk, %q (%v) through the FS", skip, k, dv, derr, fv, ferr)
				}
			}
			do, _ := disk.Origin(k)
			fo, _ := viaFS.Origin(k)
			if fo.Kind == OriginFile {
				if path.IsAbs(fo.Name) {
					t.Errorf("SkipDefaults=%v: Origin(%s) through the FS is absolute: %q", skip, k, fo.Name)
				}
				fo.Name = toDisk(fo.Name)
			}
			if do != fo {
				t.Errorf("SkipDefaults=%v: Origin(%s) = %+v on disk, %+v through the FS", skip, k, do, fo)
			}
		}
		wantFSValues(t, viaFS, map[string]string{"D": "a b", "L": "gpu-01", "GPUS": "4 + 1"})
	}
}

// TestFSSymlinks shows the difference the FS comment describes: os.DirFS
// follows a symlink out of its directory, an os.Root's FS does not.
func TestFSSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	base := t.TempDir()
	outside := filepath.Join(base, "outside.conf")
	if err := os.WriteFile(outside, []byte("OUTSIDE = read\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	writeTree(t, repo, fstest.MapFS{"root.conf": {Data: []byte("include : escape.conf\n")}})
	if err := os.Symlink(outside, filepath.Join(repo, "escape.conf")); err != nil {
		t.Fatal(err)
	}

	cfg, err := newFSConfig(t, os.DirFS(repo), "root.conf", nil)
	if err != nil {
		t.Fatalf("os.DirFS: %v", err)
	}
	wantFSValues(t, cfg, map[string]string{"OUTSIDE": "read"})

	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	cfg, err = newFSConfig(t, root.FS(), "root.conf", nil)
	if err == nil {
		t.Fatal("os.Root FS: the include followed a symlink out of the root")
	}
	if _, ok := cfg.Get("OUTSIDE"); ok {
		t.Error("os.Root FS: OUTSIDE was read")
	}
}
