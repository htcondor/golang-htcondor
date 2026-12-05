package httpserver

import (
	"os"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// TestMain runs the unit suite with unclassified contexts refused at the
// daemon fallback, as a deployment that has finished classifying them
// would. A code path that reaches CEDAR on a context nobody marked --
// neither a caller's request nor this daemon's own work -- then fails here
// instead of quietly authenticating as the daemon. See testOriginPolicy for
// the integration build.
//
// It also swaps the costliest per-server startup steps for equivalents
// that a suite building a server per test can afford; see
// setup_seams_test.go.
func TestMain(m *testing.M) {
	// The install script's test runs this binary as the site agent.
	if os.Getenv(siteAgentMainEnv) == "1" && len(os.Args) > 1 && os.Args[1] == "site-agent" {
		os.Exit(agent.Main(os.Args[2:]))
	}
	htcondor.SetUnmarkedOriginPolicy(testOriginPolicy)
	installTestSetupSeams()
	// A mirror read that falls back to the schedd outside a fallback
	// scope fails the test that reaches it (dbmirror.WithFallbackScope).
	dbmirror.RequireFallbackScopes(true)
	os.Exit(m.Run())
}
