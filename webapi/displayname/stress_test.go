package displayname

import (
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
)

func adAttrNames(ad *classad.ClassAd) []string {
	var names []string
	for _, n := range ad.GetAttributes() {
		names = append(names, strings.ToLower(n))
	}
	sort.Strings(names)
	return names
}

// TestRandomNamesRoundTrip builds names from the pieces the submit
// language, the ClassAd literal and the connector rewrite give meaning
// to. Every name Check accepts must reach the job ad as written, as a
// string, adding no other attribute, with no "$$" in the text the schedd
// is sent, and pass through the connector rewrite untouched.
func TestRandomNamesRoundTrip(t *testing.T) {
	iterations := 10000
	if testing.Short() {
		iterations = 1000
	}
	const base = "executable = /bin/true\n"
	sf0, err := htcondor.ParseSubmitFile(strings.NewReader(base + "queue\n"))
	if err != nil {
		t.Fatal(err)
	}
	ad0, err := sf0.MakeJobAd(htcondor.JobID{Cluster: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(append(adAttrNames(ad0), strings.ToLower(Attr)), ",")
	{
		w := strings.Split(want, ",")
		sort.Strings(w)
		want = strings.Join(w, ",")
	}

	alphabet := []string{"$", "$", "(", ")", "[", "]", "{", "}", `\`, `"`, "'", "#", " ", ":", ",", ";", "=", "+",
		"/", ".", "DOLLAR", "dollar", "ENV", "RANDOM_CHOICE", "RANDOM_INTEGER", "CHOICE", "F", "INT", "Cluster",
		"x", "5", "_", "é", "\u200b", "\u202e", "\ufeff", "\u200d", "queue", `\n`, "MY.", "1",
		"gdrive", "gdrive2", "google", "://", "?",
		"$(", "$INT(", "$x(", "$ENV(", "$_(",
	}
	rng := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic test input
	accepted, failures := 0, 0
	for i := 0; i < iterations && failures < 20; i++ {
		var sb strings.Builder
		for n := 1 + rng.Intn(10); n > 0; n-- {
			sb.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		name, err := Check(sb.String())
		if err != nil || name == "" {
			continue
		}
		accepted++
		line := SubmitLine(name)
		submit := base + line + "queue\n"
		if rewritten, refs, err := connectors.SplitSpoolInputs(submit); err != nil || len(refs) > 0 || rewritten != submit {
			t.Errorf("the connector rewrite changes %q: %d refs, err %v", name, len(refs), err)
			failures++
			continue
		}
		sf, err := htcondor.ParseSubmitFile(strings.NewReader(submit))
		if err != nil {
			t.Errorf("parse %q: %v\n%s", name, err, line)
			failures++
			continue
		}
		ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1}, nil)
		if err != nil {
			t.Errorf("job ad for %q: %v\n%s", name, err, line)
			failures++
			continue
		}
		if got := strings.Join(adAttrNames(ad), ","); got != want {
			t.Errorf("attributes for %q: %s", name, got)
			failures++
		}
		expr, ok := ad.Lookup(Attr)
		if !ok {
			t.Errorf("no %s for %q", Attr, name)
			failures++
			continue
		}
		text := expr.UnparseOld()
		if strings.Contains(text, "$$") {
			t.Errorf("$$ reaches the schedd for %q: %s", name, text)
			failures++
		}
		back, err := classad.ParseOld(Attr + " = " + text)
		if err != nil {
			t.Errorf("reparse %q: %v", name, err)
			failures++
			continue
		}
		if got := FromAd(back); got != name {
			t.Errorf("round trip %q -> %q (line %s)", name, got, line)
			failures++
		}
	}
	if accepted < iterations/20 {
		t.Fatalf("only %d of %d names were accepted; the test checks too little", accepted, iterations)
	}
	t.Logf("checked %d accepted names", accepted)
}
