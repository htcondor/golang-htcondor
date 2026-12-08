package openapispec

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
)

func parse(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("not valid JSON: %v", err)
	}
	return doc
}

func documentPaths(t *testing.T) []string {
	t.Helper()
	paths, ok := parse(t, Document())["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatal("the document has no paths")
	}
	out := make([]string, 0, len(paths))
	for p := range paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Every path lands in exactly one group, and the groups together are the
// document: a path left out would be invisible to an agent reading by
// group.
func TestGroupsPartitionThePaths(t *testing.T) {
	want := documentPaths(t)
	seen := map[string]string{}
	for _, g := range Groups() {
		ps := GroupPaths(g)
		if len(ps) == 0 {
			t.Errorf("group %q is empty", g)
		}
		for _, p := range ps {
			if prev, dup := seen[p]; dup {
				t.Errorf("%s is in both %q and %q", p, prev, g)
			}
			seen[p] = g
			if GroupOf(p) != g {
				t.Errorf("%s is listed under %q but GroupOf says %q", p, g, GroupOf(p))
			}
		}
	}
	got := make([]string, 0, len(seen))
	for p := range seen {
		got = append(got, p)
	}
	sort.Strings(got)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the groups' paths are not the document's paths:\ngroups: %d paths\ndocument: %d paths", len(got), len(want))
	}
}

// A group named for a path parameter would be a URI like
// openapi://group/{jobId}, which reads as a template rather than a group.
func TestNoGroupIsAPathParameter(t *testing.T) {
	for _, g := range Groups() {
		if g == "" || strings.ContainsAny(g, "{}/") {
			t.Errorf("group %q is not a plain path segment", g)
		}
	}
}

// Each slice stands alone: valid JSON, OpenAPI-shaped, and every
// reference in it resolves inside it.
func TestGroupSlicesAreSelfContained(t *testing.T) {
	full := parse(t, Document())
	for _, g := range Groups() {
		b, err := Group(g)
		if err != nil {
			t.Fatalf("Group(%q): %v", g, err)
		}
		doc := parse(t, b)

		if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.") {
			t.Errorf("%s: openapi = %q", g, v)
		}
		for _, k := range []string{"info", "servers", "paths", "components"} {
			if _, ok := doc[k]; !ok {
				t.Errorf("%s: no %s", g, k)
			}
		}
		comps, _ := doc["components"].(map[string]any)
		if _, ok := comps["securitySchemes"].(map[string]any); !ok {
			t.Errorf("%s: no securitySchemes", g)
		}
		paths, _ := doc["paths"].(map[string]any)
		if len(paths) != len(GroupPaths(g)) {
			t.Errorf("%s: %d paths, want %d", g, len(paths), len(GroupPaths(g)))
		}

		var refs []string
		collectRefs(doc, func(r string) { refs = append(refs, r) })
		for _, ref := range refs {
			if !resolves(doc, ref) {
				t.Errorf("%s: $ref %s does not resolve in the slice", g, ref)
			}
		}

		// A slice carrying the whole schema set would be valid and
		// defeat the point.
		if schemas, ok := comps["schemas"].(map[string]any); ok {
			fullSchemas := full["components"].(map[string]any)["schemas"].(map[string]any)
			if len(schemas) == len(fullSchemas) && len(fullSchemas) > 20 {
				t.Errorf("%s: carries every schema", g)
			}
		}
	}
}

func resolves(doc map[string]any, ref string) bool {
	rest, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return false
	}
	cur := any(doc)
	for _, part := range strings.Split(rest, "/") {
		m, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		if cur, ok = m[unescapePointer(part)]; !ok {
			return false
		}
	}
	return true
}

func TestJobsGroupHasSubmit(t *testing.T) {
	b, err := Group("jobs")
	if err != nil {
		t.Fatal(err)
	}
	paths, _ := parse(t, b)["paths"].(map[string]any)
	item, _ := paths["/jobs"].(map[string]any)
	if _, ok := item["post"]; !ok {
		t.Error("the jobs group has no POST /jobs")
	}
}

func TestUnknownGroupNamesTheValidOnes(t *testing.T) {
	_, err := Group("nosuchgroup")
	var unknown *UnknownGroupError
	if !errors.As(err, &unknown) {
		t.Fatalf("err = %v, want *UnknownGroupError", err)
	}
	for _, g := range []string{"jobs", "batches"} {
		if !strings.Contains(err.Error(), g) {
			t.Errorf("error does not name %q: %v", g, err)
		}
	}
	if _, err := GroupWith("nosuchgroup", OAuth2URLs{}); !errors.As(err, &unknown) {
		t.Errorf("GroupWith: err = %v, want *UnknownGroupError", err)
	}
}

// indexSizeCap bounds the index. Measured at about 10.5 KB for 165
// operations; the cap leaves room to grow without letting it turn into
// a second copy of the document.
const indexSizeCap = 16 * 1024

func TestIndexListsEveryGroupAndOperation(t *testing.T) {
	idx, err := Index()
	if err != nil {
		t.Fatal(err)
	}
	if len(idx) > indexSizeCap {
		t.Errorf("index is %d bytes, over the %d cap", len(idx), indexSizeCap)
	}
	for _, g := range Groups() {
		if !strings.Contains(idx, "\n## "+g+"\n") {
			t.Errorf("index has no section for %q", g)
		}
	}
	for _, p := range documentPaths(t) {
		if !strings.Contains(idx, " "+p+" ") && !strings.Contains(idx, " "+p+"\n") {
			t.Errorf("index does not list %s", p)
		}
	}
	for _, want := range []string{"openapi://group/{group}", "/openapi.json", "POST /jobs -- "} {
		if !strings.Contains(idx, want) {
			t.Errorf("index does not mention %q", want)
		}
	}
	t.Logf("index: %d bytes", len(idx))
	largest, largestName := 0, ""
	for _, g := range Groups() {
		b, _ := Group(g)
		if len(b) > largest {
			largest, largestName = len(b), g
		}
	}
	jobs, _ := Group("jobs")
	t.Logf("largest group: %s, %d bytes; jobs: %d bytes; document: %d bytes",
		largestName, largest, len(jobs), len(Document()))
}

func TestGroupWithRewritesOnlyItsCopy(t *testing.T) {
	u := OAuth2URLs{Authorize: "/oauth2/authorize", Token: "/oauth2/token"} //nolint:gosec // G101: endpoint paths, not credentials
	b, err := GroupWith("jobs", u)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"authorizationUrl":"/oauth2/authorize"`) {
		t.Error("GroupWith did not rewrite the authorization URL")
	}
	plain, err := Group("jobs")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"/oauth2/authorize"`) {
		t.Error("GroupWith changed the shared slice")
	}
	if again, _ := GroupWith("jobs", OAuth2URLs{Authorize: "/a", Token: "/t"}); strings.Contains(string(again), "/oauth2/authorize") {
		t.Error("a second GroupWith saw the first one's URLs")
	}
}
