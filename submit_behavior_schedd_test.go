package htcondor

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/version"
)

// behaviorAnd is the field-wise AND of two behaviors.
func behaviorAnd(t *testing.T, a, b SubmitBehavior) SubmitBehavior {
	t.Helper()
	var out SubmitBehavior
	va, vb, vo := reflect.ValueOf(a), reflect.ValueOf(b), reflect.ValueOf(&out).Elem()
	for i := 0; i < va.NumField(); i++ {
		if va.Field(i).Kind() != reflect.Bool {
			t.Fatalf("SubmitBehavior.%s is not a bool", va.Type().Field(i).Name)
		}
		vo.Field(i).SetBool(va.Field(i).Bool() && vb.Field(i).Bool())
	}
	return out
}

// TestSubmitBehaviorForSchedd: Schedd.Submit builds an ad with the changes
// both the schedd's release and HTCondorCompat carry, so a newer schedd does
// not take this library past the release it implements, and an older one
// keeps the ad its own condor_submit would build.
func TestSubmitBehaviorForSchedd(t *testing.T) {
	ours := SubmitBehaviorFor(version.HTCondorCompat)
	for _, schedd := range []string{
		"25.0.16", "25.14.1", "25.15.16", "26.0.1", "26.0.2", "26.1.0", "26.2.0", "27.0.0",
		"$CondorVersion: 26.2.0 2026-10-29 BuildID: UW_development PRE-RELEASE-UWCS $",
		version.HTCondorCompat,
	} {
		want := behaviorAnd(t, SubmitBehaviorFor(schedd), ours)
		if got := submitBehaviorForSchedd(schedd); got != want {
			t.Errorf("submitBehaviorForSchedd(%q) =\n  %+v\nwant\n  %+v", schedd, got, want)
		}
	}
	if got := submitBehaviorForSchedd(version.HTCondorCompat); got != ours {
		t.Errorf("a schedd at HTCondorCompat: got %+v, want SubmitBehaviorFor(HTCondorCompat) %+v", got, ours)
	}
	if got := submitBehaviorForSchedd("99.0.0"); got != ours {
		t.Errorf("a newer schedd: got %+v, want the HTCondorCompat ceiling %+v", got, ours)
	}
	for _, unknown := range []string{"", "garbage"} {
		if got := submitBehaviorForSchedd(unknown); got != (SubmitBehavior{}) {
			t.Errorf("submitBehaviorForSchedd(%q) = %+v, want the zero value", unknown, got)
		}
	}
}

// adLines renders an ad as sorted "name = expr" lines.
func adLines(t *testing.T, ad interface {
	GetAttributes() []string
}, lookup func(string) string) string {
	t.Helper()
	names := ad.GetAttributes()
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s = %s\n", n, lookup(n))
	}
	return b.String()
}

// TestBehaviorSetAfterParse: Schedd.Submit parses before it connects and
// sets the behavior once it knows the schedd's version. That must build the
// same ads as passing the behavior to the parse.
func TestBehaviorSetAfterParse(t *testing.T) {
	files := []string{
		"executable = /bin/true\nrequest_disk = 1024\ntransfer_input_files = a.txt\nqueue\n",
		"universe = container\ncontainer_image = docker://alpine\nexecutable = /bin/true\nqueue\n",
		"universe = scheduler\nexecutable = /bin/true\nqueue\n",
		"universe = local\nexecutable = /bin/true\nqueue\n",
		"universe = vanilla\nexecutable = /bin/true\nbuffer_size = 4096\nleave_in_queue = false\nqueue\n",
	}
	behaviors := []SubmitBehavior{SubmitBehaviorFor("26.1.0"), SubmitBehaviorFor("26.2.0")}
	for _, b := range behaviors {
		changed := 0
		for _, text := range files {
			want := renderAds(t, text, b, false)
			got := renderAds(t, text, b, true)
			if got != want {
				t.Errorf("behavior %+v set after parse differs for\n%s\nset at parse:\n%s\nset after:\n%s", b, text, want, got)
			}
			if want != renderAds(t, text, SubmitBehavior{}, false) {
				changed++
			}
		}
		if changed < 2 {
			t.Errorf("behavior %+v changed the ads of only %d files; the comparison is not exercising it", b, changed)
		}
	}
}

func renderAds(t *testing.T, text string, b SubmitBehavior, afterParse bool) string {
	t.Helper()
	opts := SubmitParseOptions{SubmitUser: "alice"}
	if !afterParse {
		opts.Behavior = b
	}
	sf, err := ParseSubmitFileWithOptions(strings.NewReader(text), opts)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	if afterParse {
		sf.behavior = b
	}
	// The two parses being compared would otherwise read the clock for QDate
	// separately, and differ when a second boundary falls between them.
	sf.submitTime = 1700000000
	cluster, err := sf.MakeClusterAd(1)
	if err != nil {
		t.Fatalf("cluster ad for %q: %v", text, err)
	}
	proc, err := sf.MakeProcAd(1, 0, nil)
	if err != nil {
		t.Fatalf("proc ad for %q: %v", text, err)
	}
	render := func(name string, lookup func(string) string, ad interface{ GetAttributes() []string }) string {
		return name + ":\n" + adLines(t, ad, lookup)
	}
	cl := func(n string) string { e, _ := cluster.Lookup(n); return fmt.Sprint(e) }
	pl := func(n string) string { e, _ := proc.Lookup(n); return fmt.Sprint(e) }
	return render("cluster", cl, cluster) + render("proc", pl, proc)
}
