package htcondor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoopVariableNamedAfterACommand pins that a queue loop variable whose
// name is a submit command sets that command for each job, as condor_submit
// does: it binds loop variables into the macro set the commands are read
// from. The library used to read commands only from what the file assigned,
// so `queue arguments in (1 2 3)` built jobs with no arguments at all.
//
// Every expected value is condor_submit 26.2.0's -dry-run output for the same
// file. `queue <var> matching` is not here because this parser does not
// accept a variable list on the matching form at all. A proc's attribute missing from the want map is not checked.
func TestLoopVariableNamedAfterACommand(t *testing.T) {
	dir := t.TempDir()
	items := filepath.Join(dir, "items.txt")
	if err := os.WriteFile(items, []byte("in1.txt, 5\nin2.txt, 7 8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const head = "executable = /bin/sleep\ntransfer_executable = false\n"

	cases := []struct {
		name string
		src  string
		want []map[string]string
	}{{
		name: "queue arguments in",
		src:  head + "queue arguments in (1 2 3)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}, {"Args": `"3"`}},
	}, {
		name: "queue input,arguments from an inline list",
		src:  head + "queue input,arguments from (\n  in1.txt, 5\n  in2.txt, 7 8\n)\n",
		want: []map[string]string{
			{"In": `"in1.txt"`, "Args": `"5"`},
			{"In": `"in2.txt"`, "Args": `"7 8"`},
		},
	}, {
		name: "queue input,arguments from a file",
		src:  head + "queue input,arguments from " + items + "\n",
		want: []map[string]string{
			{"In": `"in1.txt"`, "Args": `"5"`},
			{"In": `"in2.txt"`, "Args": `"7 8"`},
		},
	}, {
		name: "queue executable in",
		src:  "transfer_executable = false\nqueue executable in (/bin/sleep /bin/echo)\n",
		want: []map[string]string{{"Cmd": `"/bin/sleep"`}, {"Cmd": `"/bin/echo"`}},
	}, {
		name: "command name in another case",
		src:  head + "queue Arguments in (1, 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}, {
		name: "command name upper-cased",
		src:  head + "queue ARGUMENTS in (1 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}, {
		// The loop variable replaces the file's own assignment.
		name: "loop variable outranks an explicit assignment",
		src:  head + "arguments = x\nqueue arguments in (1 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}, {
		name: "loop variable outranks the alternate spelling",
		src:  head + "args = old\nqueue arguments in (1 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}, {
		// The primary name wins by being present, so a loop variable named
		// for the alternate spelling loses to an assigned primary.
		name: "assigned primary outranks a loop variable named for the alternate",
		src:  head + "arguments = keep\nqueue args in (1 2)\n",
		want: []map[string]string{{"Args": `"keep"`}, {"Args": `"keep"`}},
	}, {
		name: "loop variable outranks an assignment in an untaken branch",
		src:  head + "if false\narguments = never\nendif\nqueue arguments in (1 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}, {
		// An `in` item fills only the first variable, so arguments is bound
		// to empty and empties the explicit value rather than deferring to it.
		name: "an empty loop value outranks an explicit assignment",
		src:  head + "arguments = [$(n)]\nqueue n,ARGUMENTS in (1 2)\n",
		want: []map[string]string{{"Arguments": `""`}, {"Arguments": `""`}},
	}, {
		// The command's value is macro-expanded, custom loop variable and all.
		name: "mixed custom and command variables",
		src:  head + "queue n,arguments from (\n a, x$(n)y\n b, z\n)\n",
		want: []map[string]string{{"Args": `"xay"`}, {"Args": `"z"`}},
	}, {
		name: "custom variable alone still works",
		src:  head + "arguments = $(n)\nqueue n in (1 2)\n",
		want: []map[string]string{{"Args": `"1"`}, {"Args": `"2"`}},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sf, err := ParseSubmitFileWithOptions(strings.NewReader(tc.src),
				SubmitParseOptions{AllowLocalAccess: true})
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			res, err := sf.Submit(1)
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if len(res.ProcAds) != len(tc.want) {
				t.Fatalf("got %d procs, want %d", len(res.ProcAds), len(tc.want))
			}
			for i, want := range tc.want {
				for attr, wantVal := range want {
					got := "<absent>"
					if expr, ok := res.ProcAds[i].Lookup(attr); ok {
						got = expr.String()
					}
					if got != wantVal {
						t.Errorf("proc %d %s = %s, want %s", i, attr, got, wantVal)
					}
				}
			}
		})
	}
}

// TestUniverseLoopVariableDoesNotChangeTheUniverse pins the other side:
// condor_submit reads the universe once for the cluster, so `queue universe
// in (...)` leaves every job in the vanilla universe.
func TestUniverseLoopVariableDoesNotChangeTheUniverse(t *testing.T) {
	sf := parseSubmit(t, "executable = /bin/sleep\ntransfer_executable = false\nqueue universe in (vanilla local)\n", nil)
	res, err := sf.Submit(1)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	for i, ad := range res.ProcAds {
		if got, _ := ad.EvaluateAttrInt("JobUniverse"); got != UniverseVanilla {
			t.Errorf("proc %d JobUniverse = %d, want %d", i, got, UniverseVanilla)
		}
	}
}
