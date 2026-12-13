package scim

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

// conformanceResult is one check scim2-tester reported.
type conformanceResult struct {
	Status      string   `json:"status"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Reason      string   `json:"reason"`
	Tags        []string `json:"tags"`
}

// TestSCIM2TesterConformance runs scim2-tester (python-scim, Apache-2.0),
// which drives a server from its ServiceProviderConfig, ResourceTypes and
// Schemas, against this handler over fake sources. It runs when
// SCIM_CONFORMANCE_PYTHON names a Python 3.10+ with scim2-tester and httpx2
// installed (pip install scim2-tester httpx2); testdata/run_scim2_tester.py
// drives it. With SCIM_CONFORMANCE_STRICT set, any failed check fails the
// test; otherwise they are logged. See docs/operator/scim.md#conformance for
// the checks this server is known to fail and why.
func TestSCIM2TesterConformance(t *testing.T) {
	py := os.Getenv("SCIM_CONFORMANCE_PYTHON")
	if py == "" {
		t.Skip("set SCIM_CONFORMANCE_PYTHON to a Python with scim2-tester to run it")
	}
	runner, err := filepath.Abs("testdata/run_scim2_tester.py")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, envOpts{placement: true})
	e.schedd.addOwner(t, `[User = "seed@ap.example"]`)
	e.place.addAccount("seed@ap.example", htcondor.PlacementSourceInternal)
	mux := http.NewServeMux()
	mux.Handle("/scim/v2/", e.h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.h.baseURL = srv.URL + "/scim/v2"

	cmd := exec.CommandContext(t.Context(), py, "-I", runner, srv.URL+"/scim/v2/", "token") //nolint:gosec // G204: the operator's test runner
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("scim2-tester: %v\n%s", err, stderr)
	}
	var results []conformanceResult
	if err := json.Unmarshal(out, &results); err != nil {
		t.Fatalf("runner output: %v\n%s", err, out)
	}
	counts := map[string]int{}
	var failures []string
	for _, r := range results {
		counts[r.Status]++
		if r.Status == "ERROR" || r.Status == "CRITICAL" {
			failures = append(failures, r.Title+": "+r.Reason)
		}
	}
	sort.Strings(failures)
	t.Logf("scim2-tester: %d checks: %v", len(results), counts)
	for _, f := range failures {
		t.Logf("  %s", f)
	}
	if len(results) == 0 {
		t.Fatal("scim2-tester ran no checks")
	}
	if len(failures) > 0 && os.Getenv("SCIM_CONFORMANCE_STRICT") != "" {
		t.Errorf("%d checks failed:\n%s", len(failures), strings.Join(failures, "\n"))
	}
}
