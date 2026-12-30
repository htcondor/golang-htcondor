package htcondor

import (
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// clusterAds parses text and builds every proc's ad, as a submission does.
func clusterAds(t *testing.T, text string, opts SubmitParseOptions) ([]*classad.ClassAd, error) {
	t.Helper()
	sf, err := ParseSubmitFileWithOptions(strings.NewReader(text), opts)
	if err != nil {
		return nil, err
	}
	res, err := sf.Submit(1)
	if err != nil {
		return nil, err
	}
	return res.ProcAds, nil
}

func attrText(ad *classad.ClassAd, name string) string {
	expr, ok := ad.Lookup(name)
	if !ok {
		return ""
	}
	return expr.String()
}

// TestUniverseFromQueueRow covers a universe that has no value until the queue
// statement binds its variable. condor_submit takes it from the first row and
// keeps it for the whole cluster.
func TestUniverseFromQueueRow(t *testing.T) {
	const exe = "executable = /bin/true\n"
	cases := []struct {
		name, text string
		want       []string // JobUniverse of each proc
	}{
		{"a named variable", exe + "universe = $(u)\nqueue u in (local)\n", []string{"12"}},
		{"the default variable", exe + "universe = $(Item)\nqueue in (scheduler)\n", []string{"7"}},
		{"part of the name", exe + "universe = $(u)cal\nqueue u in (lo)\n", []string{"12"}},
		{"through another macro", exe + "v = $(u)\nuniverse = $(v)\nqueue u in (local)\n", []string{"12"}},
		{"the variable is the command", exe + "queue universe in (local)\n", []string{"12"}},
		{"the row overrides the command", exe + "universe = vanilla\nqueue universe in (local)\n", []string{"12"}},
		{"the first row decides", exe + "universe = $(u)\nqueue u in (local, vanilla)\n", []string{"12", "12"}},
		{"a later row is never read", exe + "universe = $(u)\nqueue u in (vanilla, bogus)\n", []string{"5", "5"}},
		{"the attribute's own name", exe + "JobUniverse = 7\nqueue\n", []string{"7"}},
		{"a default covers the parse", exe + "universe = $(u:vanilla)\nqueue u in (local)\n", []string{"12"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ads, err := clusterAds(t, tc.text, SubmitParseOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(ads) != len(tc.want) {
				t.Fatalf("got %d procs, want %d", len(ads), len(tc.want))
			}
			for i, want := range tc.want {
				if got := attrText(ads[i], "JobUniverse"); got != want {
					t.Errorf("proc %d: JobUniverse = %q, want %q", i, got, want)
				}
			}
		})
	}
}

func TestUniverseFromQueueRowRefused(t *testing.T) {
	const exe = "executable = /bin/true\n"
	for name, text := range map[string]string{
		"bogus in the row":      exe + "universe = $(u)\nqueue u in (bogus)\n",
		"bogus in the variable": exe + "queue universe in (bogus)\n",
		"no longer supported":   exe + "universe = $(u)\nqueue u in (standard)\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := clusterAds(t, text, SubmitParseOptions{}); err == nil {
				t.Error("submission accepted")
			}
		})
	}
	// One no row can change is still refused by the parse itself.
	if _, err := ParseSubmitFile(strings.NewReader(exe + "universe = bogus\nqueue u in (local)\n")); err == nil {
		t.Error("the parse accepted a universe that names nothing")
	}
}

// TestNodeMacroFollowsTheRowsUniverse: $(Node) has a value only under the
// parallel universe, so it has to wait for the row that selects it.
func TestNodeMacroFollowsTheRowsUniverse(t *testing.T) {
	ads, err := clusterAds(t, "executable = /bin/true\nmachine_count = 1\nuniverse = $(u)\n"+
		"output = out.$(Node)\nqueue u in (parallel)\n", SubmitParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := attrText(ads[0], "Out"), `"out.#pArAlLeLnOdE#"`; got != want {
		t.Errorf("Out = %s, want %s", got, want)
	}
}

func TestBatchRuntimeIsAnExpression(t *testing.T) {
	const pre = "universe = grid\ngrid_resource = batch slurm\nexecutable = /bin/true\nbatch_runtime = "
	for value, want := range map[string]string{
		"3600":          "3600",
		"60 * 60":       "60 * 60",
		"JobPrio * 60":  "JobPrio * 60",
		"$(hours)*3600": "2 * 3600",
	} {
		ads, err := clusterAds(t, "hours = 2\n"+pre+value+"\nqueue\n", SubmitParseOptions{})
		if err != nil {
			t.Errorf("batch_runtime = %s: %v", value, err)
			continue
		}
		if got := strings.Trim(attrText(ads[0], "BatchRuntime"), "()"); got != want {
			t.Errorf("batch_runtime = %s: BatchRuntime = %s, want %s", value, got, want)
		}
	}
	if _, err := clusterAds(t, pre+"3600 seconds\nqueue\n", SubmitParseOptions{}); err == nil {
		t.Error("batch_runtime = 3600 seconds was accepted")
	}
}

// TestCommonContainerPath covers both spellings of a common image's path; see
// SubmitBehavior.CommonContainerPathIsCatalogRef.
func TestCommonContainerPath(t *testing.T) {
	const text = "executable = /bin/true\ncontainer_image = /x/foo.sif\ncontainer_is_common = true\nqueue\n"
	for _, ref := range []bool{false, true} {
		ads, err := clusterAds(t, text, SubmitParseOptions{Behavior: SubmitBehavior{CommonContainerPathIsCatalogRef: ref}})
		if err != nil {
			t.Fatal(err)
		}
		got := attrText(ads[0], "ContainerImageFullPath")
		if isRef := strings.HasPrefix(got, "_x_catalog_container_"); isRef != ref {
			t.Errorf("CommonContainerPathIsCatalogRef=%v: ContainerImageFullPath = %s", ref, got)
		}
		if path, _ := ads[0].EvaluateAttrString("ContainerImageFullPath"); path != "/x/foo.sif" {
			t.Errorf("CommonContainerPathIsCatalogRef=%v: evaluates to %q", ref, path)
		}
	}
}

// TestContainerImageInPlace: a job that transfers nothing keeps the image's
// path, where a transferred one is renamed to its basename.
func TestContainerImageInPlace(t *testing.T) {
	ads, err := clusterAds(t, "executable = /bin/true\ncontainer_image = ./img.sif\nshould_transfer_files = NO\nqueue\n",
		SubmitParseOptions{Behavior: SubmitBehavior{ContainerImageInPlace: true}})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"ContainerImage":         `"./img.sif"`,
		"ContainerImageSource":   `"local"`,
		"ContainerImageFullPath": "",
		"TransferInput":          "",
	} {
		if got := attrText(ads[0], name); got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
}

func TestInlineFromRowLeadingWhitespace(t *testing.T) {
	for _, row := range []string{"$()\r0", "\v0", "$()\f0"} {
		ads, err := clusterAds(t, "executable = /bin/true\n+X = \"[$(B)]\"\nqueue B from("+row+")\n", SubmitParseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := attrText(ads[0], "X"); got != `"[0]"` {
			t.Errorf("row %q: X = %s", row, got)
		}
	}
}

// TestQueueLineExpandedBeforeItsList: condor_submit expands the queue line and
// only then looks at the list on it, so a list continued onto more lines has
// its first line expanded and the others not.
func TestQueueLineExpandedBeforeItsList(t *testing.T) {
	for _, tc := range []struct {
		name, queue string
		want        []string
	}{
		{"in, continued", "queue B in ($(two) c\n$(two)\n)", []string{"a", "b", "c", "$(two)"}},
		{"in, the line ends in a reference", "queue B in ($(two)\nc\n)", []string{"a", "b", "c"}},
		{"in, a reference inside a one-line list", "queue B in (c $(two))", []string{"c", "a", "b"}},
		{"in, parentheses that are not a reference", "queue B in ($( ))", []string{"$(", ")"}},
		{"from, continued", "queue B from ($(two) c\n$(two)\n)", []string{"a b c", "$(two)"}},
		{"from, nothing left on the queue line", "queue B from ( $()\nc\n)", []string{"c"}},
		{"a variable called in", "queue in, B in (a b)", []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sf, err := ParseSubmitFile(strings.NewReader("executable = /bin/true\ntwo = a b\n" + tc.queue + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for sf.queueIterator.Next() {
				got = append(got, sf.queueIterator.Values()["B"])
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("rows = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTextAfterEndifIsIgnored(t *testing.T) {
	ads, err := clusterAds(t, "executable = /bin/true\nif 0\nendif queue in 0 00\nqueue 3\n", SubmitParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ads) != 3 {
		t.Errorf("got %d jobs, want 3", len(ads))
	}
}
