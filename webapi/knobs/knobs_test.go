package knobs_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sort"

	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// knobs_gen.go is generated. Regenerate it with `make knobs`.
func TestGeneratedFileIsCurrent(t *testing.T) {
	out := filepath.Join(t.TempDir(), "knobs_gen.go")
	// G204: a fixed command; out is this test's own temp path.
	//nolint:gosec
	cmd := exec.CommandContext(t.Context(), "go", "run", "./generate.go", "-out", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("running the generator: %v\n%s", err, b)
	}
	want, err := os.ReadFile(out) //nolint:gosec // G304: out is this test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("knobs_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Error("knobs_gen.go is out of date; run `make knobs`")
	}
}

// The type only constrains anything while the Define* constructors stay
// confined to generated code. They are exported because the generated
// table lives in a different module from config, so nothing but this
// check keeps a hand-written call from declaring a knob that the YAML,
// and therefore the reference, never hears about.
func TestDefineIsConfinedToGeneratedCode(t *testing.T) {
	root := ".."
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "node_modules", "testdata", ".worktrees":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_gen.go") {
			return nil
		}
		// The generator names the constructors in string literals, and
		// a test may declare a throwaway knob to exercise a type. What
		// matters is that nothing the server actually reads is declared
		// outside the table.
		if strings.HasSuffix(path, "generate.go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: path comes from walking the module
		if err != nil {
			return err
		}
		for _, ctor := range []string{"config.DefineString(", "config.DefineBool(",
			"config.DefineDuration(", "config.DefineBytes(", "config.DefineList(",
			"config.DefineInt(", "config.DefineWords("} {
			if strings.Contains(string(b), ctor) {
				t.Errorf("%s calls %s; declare the knob in knobs.yaml instead", path, ctor)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Every declared knob must carry what the reference prints.
func TestEveryKnobIsDocumented(t *testing.T) {
	if len(knobs.All) == 0 {
		t.Fatal("no knobs declared")
	}
	for _, k := range knobs.All {
		if !strings.HasPrefix(k.Name(), "HTTP_API_") {
			t.Errorf("%s: not an HTTP_API_ setting", k.Name())
		}
		if strings.TrimSpace(k.Doc()) == "" {
			t.Errorf("%s: no documentation", k.Name())
		}
	}
}

// A flag in the table that nothing consumes is a declaration with no
// effect, which is the defect this table exists to prevent. secret:
// true must reach what an operator reads.
func TestSecretSettingsSaySo(t *testing.T) {
	const marker = "Holds or names a credential"
	spec, err := os.ReadFile("knobs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wantSecret := strings.Count(string(spec), "secret: true")
	if wantSecret == 0 {
		t.Skip("no setting is marked secret")
	}

	var got int
	for _, k := range knobs.All {
		if strings.Contains(k.Doc(), marker) {
			got++
		}
	}
	// Family settings are not in All, so count only the plain ones and
	// require at least one to carry the sentence; the generated file is
	// what proves the rest.
	if got == 0 {
		t.Errorf("%d settings are marked secret: true and none of knobs.All says so", wantSecret)
	}
	gen, err := os.ReadFile("knobs_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	// Twice per setting: once in the doc comment, once in the string
	// handed to Define. The comment is wrapped, so a sentence can be
	// split across lines and a plain Count would miss it; unwrap the
	// continuations first.
	unwrapped := regexp.MustCompile(`\n//\s*`).ReplaceAllString(string(gen), " ")
	if n := strings.Count(unwrapped, marker); n != wantSecret*2 {
		t.Errorf("the marker appears %d times for %d secret settings; want %d",
			n, wantSecret, wantSecret*2)
	}
}

// referencePath is the page whose generated region the knob table
// prints into.
const referencePath = "../../docs/operator/config.md"

// The reference is generated. Regenerate it with `make knobs`.
//
// Run against a copy rather than comparing a rendered region, so the
// marker handling is exercised too: a page whose markers were lost in
// an edit has to fail here rather than silently stop being updated.
func TestReferenceIsCurrent(t *testing.T) {
	want, err := os.ReadFile(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	copyTo := filepath.Join(dir, "config.md")
	// G703: copyTo is a fixed basename under this test's own t.TempDir().
	//nolint:gosec
	if err := os.WriteFile(copyTo, want, 0o600); err != nil {
		t.Fatal(err)
	}
	// G204: a fixed command; the paths are this test's own temp files.
	//nolint:gosec
	cmd := exec.CommandContext(t.Context(), "go", "run", "./generate.go",
		"-out", filepath.Join(dir, "knobs_gen.go"), "-docs", copyTo)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("running the generator: %v\n%s", err, b)
	}
	got, err := os.ReadFile(copyTo) //nolint:gosec // G304: this test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("%s is out of date; run `make knobs`", referencePath)
	}
}

// Every declared setting has to reach the page, as its own entry. The
// generator writes them all, so this fails only if the generated
// region stopped being where the reference is -- which is the whole
// point of generating it.
func TestEveryKnobIsInTheReference(t *testing.T) {
	page, err := os.ReadFile(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	body := string(page)
	for _, k := range knobs.All {
		if _, gone := knobs.Obsolete[k.Name()]; gone {
			continue
		}
		if !strings.Contains(body, "### `"+k.Name()+"`\n") {
			t.Errorf("%s is declared but has no entry in %s", k.Name(), referencePath)
		}
	}
}

// The other direction, which is the one that matters for an obsolete
// setting: documenting it anywhere is how somebody finds it and decides
// to use it. The whole docs tree is checked, not just the reference,
// because a cross-reference from another page would be just as
// findable.
func TestObsoleteKnobsAreNotDocumented(t *testing.T) {
	if len(knobs.Obsolete) == 0 {
		t.Skip("nothing is marked obsolete")
	}
	named, err := namesInDocs()
	if err != nil {
		t.Fatal(err)
	}
	for name := range knobs.Obsolete {
		for _, path := range named[name] {
			t.Errorf("%s names %s, which is marked obsolete: an obsolete setting is "+
				"left out of the documentation on purpose. Remove the mention, or "+
				"drop the obsolete marker in knobs.yaml.", path, name)
		}
	}
}

// A replacement nobody can look up is worse than no replacement at all,
// so superseded_by has to name a setting the documentation covers
// somewhere. The whole tree counts, not just the reference: a pointer
// is read by whoever is told their configuration is out of date, and
// HTTP_API_SUPERUSER_GROUP is explained at length in auth.md rather
// than in a reference row. This is the mirror of
// TestObsoleteKnobsAreNotDocumented -- the obsolete name appears
// nowhere, the name it points at appears somewhere.
func TestObsoleteReplacementsAreDocumented(t *testing.T) {
	documented, err := namesInDocs()
	if err != nil {
		t.Fatal(err)
	}
	for name, replacement := range knobs.Obsolete {
		if replacement == "" {
			continue
		}
		if _, alsoGone := knobs.Obsolete[replacement]; alsoGone {
			t.Errorf("%s is superseded by %s, which is itself obsolete", name, replacement)
			continue
		}
		if len(documented[replacement]) == 0 {
			t.Errorf("%s is superseded by %s, which no page under docs/ mentions: an "+
				"operator sent there finds nothing", name, replacement)
		}
	}
}

// namesInDocs maps each HTTP_API_ setting named in the documentation
// tree to the pages that name it.
//
// Whole names, not substrings: HTTP_API_LISTEN is a prefix of
// HTTP_API_LISTEN_ADDR, so a page documenting the current setting would
// otherwise read as a page documenting the obsolete one.
func namesInDocs() (map[string][]string, error) {
	out := map[string][]string{}
	name := regexp.MustCompile(`HTTP_API_[A-Z0-9_]+`)
	err := filepath.Walk("../../docs", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".md") {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: path comes from walking docs/
		if err != nil {
			return err
		}
		for _, n := range name.FindAllString(string(b), -1) {
			if !slices.Contains(out[n], path) {
				out[n] = append(out[n], path)
			}
		}
		return nil
	})
	return out, err
}

// A setting documented in both halves of the page is two descriptions
// of one thing, which is what generating the reference is meant to
// end. A hand-written row for a declared setting is therefore an
// error: fold its prose into knobs.yaml and delete the row.
func TestNoKnobIsDocumentedTwice(t *testing.T) {
	page, err := os.ReadFile(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, k := range knobs.All {
		declared[k.Name()] = true
	}

	hand, err := handWrittenPart(string(page))
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`HTTP_API_[A-Z0-9_]+`)
	for _, line := range strings.Split(hand, "\n") {
		if !strings.HasPrefix(line, "| ") {
			continue
		}
		// The first cell is what the row documents; a name in the
		// prose of some other row is a cross-reference, not a second
		// description.
		cell, _, _ := strings.Cut(strings.TrimPrefix(line, "| "), "|")
		for _, n := range name.FindAllString(cell, -1) {
			if declared[n] {
				t.Errorf("%s is declared in knobs.yaml and also has a hand-written row: "+
					"fold the row's prose into the table and delete the row", n)
			}
		}
	}
}

// handWrittenPart is the page with the generated region removed.
func handWrittenPart(body string) (string, error) {
	const begin = "<!-- BEGIN GENERATED SETTINGS"
	const end = "<!-- END GENERATED SETTINGS -->"
	i := strings.Index(body, begin)
	j := strings.Index(body, end)
	if i < 0 || j < i {
		return "", fmt.Errorf("%s has no generated region", referencePath)
	}
	return body[:i] + body[j+len(end):], nil
}

// settingLiterals is every HTTP_API_ name spelled as a string literal
// in a file that is neither generated nor a test, with the files that
// spell it.
func settingLiterals(t *testing.T) map[string][]string {
	t.Helper()
	name := regexp.MustCompile(`"(HTTP_API_[A-Z0-9_]*)"`)
	out := map[string][]string{}
	err := filepath.Walk("..", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "node_modules", "testdata", ".worktrees":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case !strings.HasSuffix(path, ".go"),
			strings.HasSuffix(path, "_test.go"),
			strings.HasSuffix(path, "_gen.go"),
			// The generator spells names in the strings it emits.
			strings.HasSuffix(path, "generate.go"):
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: path comes from walking the module
		if err != nil {
			return err
		}
		for _, m := range name.FindAllStringSubmatch(string(b), -1) {
			// A trailing underscore means a family PREFIX, not a
			// setting: connectors build their names from
			// "HTTP_API_CONNECTOR_"+id+"_KIND", and pickers and site
			// apps do the same, so the constant holding the prefix is
			// spelled in Go and no setting by that name exists. Counting one as an
			// undeclared setting puts a line in the inventory that can
			// never be struck, because there is nothing to declare.
			if strings.HasSuffix(m[1], "_") {
				continue
			}
			if !slices.Contains(out[m[1]], path) {
				out[m[1]] = append(out[m[1]], path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A setting that is in the table has an accessor, and the accessor
// carries its name. Spelling the name by hand as well puts the same
// string in two places, which is the drift this table exists to end --
// and it is not caught by anything else, because both spellings are
// correct today.
//
// Where the value cannot go through the typed accessor -- a strictness
// the type does not implement, a log message, a provenance label --
// the name still comes from the knob, as k.Name().
func TestNoDeclaredSettingIsAlsoSpelledByHand(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range knobs.All {
		declared[k.Name()] = true
	}
	for name, files := range settingLiterals(t) {
		if declared[name] {
			t.Errorf("%s is declared in knobs.yaml and also written as a string literal in "+
				"%s. Use the generated accessor, or its .Name() where the read cannot go "+
				"through one.", name, strings.Join(files, ", "))
		}
	}
}

// undeclaredInventory is the recorded list of names still spelled by
// hand, read from testdata so the Go file stays readable and declaring
// a setting shows up as one line leaving a list.
func undeclaredInventory(t *testing.T) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "undeclared-settings.txt"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out[line] = true
		}
	}
	return out
}

// The migration's remaining surface, frozen so it can only shrink.
//
// Checked in both directions. A name spelled by hand and absent from
// the inventory is new stringly configuration, which is what this
// stops: without it, the settings that no page documents would start
// accumulating again the moment attention moved elsewhere. A name in
// the inventory that is no longer spelled by hand is a line somebody
// forgot to delete, and leaving it would let the list stop meaning
// anything.
func TestUndeclaredSettingsOnlyShrink(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range knobs.All {
		declared[k.Name()] = true
	}
	spelled := settingLiterals(t)
	inventory := undeclaredInventory(t)

	for name, files := range spelled {
		if declared[name] || inventory[name] {
			continue
		}
		t.Errorf("%s is read as a string literal in %s and is in neither knobs.yaml nor "+
			"testdata/undeclared-settings.txt. Declare it in the table -- which is what "+
			"puts it in the configuration reference -- rather than adding it to the "+
			"inventory, which exists to be emptied.", name, strings.Join(files, ", "))
	}
	for name := range inventory {
		if _, still := spelled[name]; !still {
			t.Errorf("%s is in testdata/undeclared-settings.txt but nothing spells it by "+
				"hand any more; remove the line.", name)
		}
		if declared[name] {
			t.Errorf("%s is in testdata/undeclared-settings.txt and is now declared in "+
				"knobs.yaml; remove the line.", name)
		}
	}
}

// initialisms is edited by almost every batch of knob declarations --
// a new subsystem brings a new acronym -- so its layout decides how
// often those batches conflict with each other.
//
// One entry per line, sorted. When several shared a line, every batch
// that added one collided with every other batch in the same place,
// and the merge had to be resolved by hand each time even though the
// changes never disagreed. On their own lines git merges them without
// help, because they are different lines.
//
// This is a formatting rule, which is usually not worth a test. It is
// worth one here because the cost of it rotting is paid by whoever is
// merging two unrelated PRs, not by whoever collapsed the lines.
func TestInitialismsAreSortedOnePerLine(t *testing.T) {
	b, err := os.ReadFile("generate.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	const marker = "var initialisms = map[string]string{"
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatal("generate.go no longer declares initialisms")
	}
	body := src[i+len(marker):]
	j := strings.Index(body, "\n}")
	if j < 0 {
		t.Fatal("the initialisms map is not closed")
	}

	entry := regexp.MustCompile(`^\s*"([A-Z0-9]+)":\s*"[^"]*",`)
	var keys []string
	for _, line := range strings.Split(body[:j], "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		m := entry.FindStringSubmatch(line)
		if m == nil {
			t.Errorf("not one entry on its own line: %q", strings.TrimSpace(line))
			continue
		}
		// A second entry on the same line is the thing this forbids.
		if strings.Count(line, `":`) > 1 {
			t.Errorf("more than one entry on a line: %q", strings.TrimSpace(line))
		}
		keys = append(keys, m[1])
	}
	if len(keys) < 10 {
		t.Fatalf("found %d entries; this check would be near-vacuous", len(keys))
	}
	if !sort.StringsAreSorted(keys) {
		t.Errorf("initialisms are not sorted; first out of order near %v",
			firstUnsorted(keys))
	}
}

// firstUnsorted names the pair that breaks the ordering, so the failure
// says where to look rather than printing the whole map.
func firstUnsorted(keys []string) []string {
	for i := 1; i < len(keys); i++ {
		if keys[i-1] > keys[i] {
			return []string{keys[i-1], keys[i]}
		}
	}
	return nil
}

// Every HTTP_API_* name written inside a message is a setting that
// exists.
//
// TestNoDeclaredSettingIsAlsoSpelledByHand matches a name only when the
// closing quote follows it immediately, so it sees cfg.Get("HTTP_API_X")
// and not
//
//	fmt.Errorf("HTTP_API_X must be a positive duration, not %q", v)
//
// A sentence is where a setting's name most often appears, because that
// is what an operator is told when they get one wrong -- and it is the
// string they then grep for. 77 of the declared settings are named this
// way somewhere.
//
// Rewriting all 77 to build the name from the knob was the obvious
// reading of that number and the wrong one. It would trade readable
// prose for concatenation at every site, and it would not be checking
// anything: what can actually go wrong is a message naming a setting
// that does not exist -- a typo, or a rename that updated the reads and
// left the sentences behind. So this verifies the mention resolves
// rather than forbidding the mention, which is what the documentation
// tree's link checker does with a link.
//
// A name in a comment is not checked. A comment is read beside the code
// that explains it; a message is read by somebody who has only the
// message.
func TestEverySettingNamedInAMessageExists(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range knobs.All {
		declared[k.Name()] = true
	}
	prefixes := familyPrefixesFromYAML(t)

	name := regexp.MustCompile(`HTTP_API_[A-Z0-9_]+`)
	lit := regexp.MustCompile(`"([^"\\]*(?:\\.[^"\\]*)*)"`)
	err := filepath.Walk("..", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "node_modules", "testdata", ".worktrees":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case !strings.HasSuffix(path, ".go"),
			strings.HasSuffix(path, "_test.go"),
			strings.HasSuffix(path, "_gen.go"),
			strings.HasSuffix(path, "generate.go"):
			return nil
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: path comes from walking the module
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			for _, m := range lit.FindAllStringSubmatch(line, -1) {
				for _, n := range name.FindAllString(m[1], -1) {
					if declared[n] || strings.HasSuffix(n, "_") {
						continue
					}
					if slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(n, p) }) {
						continue
					}
					t.Errorf("%s:%d names %s, which no declaration carries. "+
						"An operator who reads this message will grep for a setting that does not exist: "+
						"correct the name, or declare the setting.", path, i+1, n)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// familyPrefixesFromYAML reads the family stems, which are not settings
// themselves: a connector's parameters are built as
// "HTTP_API_CONNECTOR_" + id + "_KIND", so a message naming one names
// something no declaration can carry on its own.
func familyPrefixesFromYAML(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("knobs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^\s*prefix:\s*(HTTP_API_[A-Z0-9_]*)`).FindAllStringSubmatch(string(b), -1) {
		out = append(out, m[1])
	}
	if len(out) == 0 {
		t.Fatal("no family prefixes found in knobs.yaml; this helper is no longer reading it")
	}
	return out
}
