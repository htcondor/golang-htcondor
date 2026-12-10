package httpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
)

// A public chooser: listed without a connector, browsing a data source.

// newPublicPickerFixture configures one public chooser, "osdf", over the
// data source "osdf" rooted at /pub/data in the test federation, beside
// the usual Drive connector.
func newPublicPickerFixture(t *testing.T, extra ...string) (*connectFixture, *testFederation) {
	t.Helper()
	f := newConnectFixtureOpts(t, "smith_lab", false)
	tf, lister := newTestFederation(t)
	f.h.data = f.h.newDataService()
	f.h.data.Lister = lister

	lines := append([]string{
		"HTTP_API_CONNECTORS = builtin:gdrive",
		"HTTP_API_CONNECTOR_BUILTIN_GDRIVE_GROUPS = smith_lab",
		"HTTP_API_DATA_SOURCES = osdf, home",
		"HTTP_API_DATA_SOURCE_OSDF_FEDERATION = " + tf.host,
		"HTTP_API_DATA_SOURCE_OSDF_ROOT = /pub/data",
		"HTTP_API_DATA_SOURCE_HOME_FEDERATION = " + tf.host,
		"HTTP_API_DATA_SOURCE_HOME_ROOT = /pub/home/{user}",
		"HTTP_API_PICKERS = osdf",
		"HTTP_API_PICKER_OSDF_PROVIDER = pelican",
	}, extra...)
	cfg, err := config.NewFromReader(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("parse the test configuration: %v", err)
	}
	f.h.SetConnectorConfig(cfg)

	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/pickers":
			f.h.handlePickers(w, r)
		case strings.HasPrefix(r.URL.Path, "/picker/"):
			f.h.handlePickerScript(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	return f, tf
}

func decodePickers(t *testing.T, f *connectFixture, c *http.Client) []Picker {
	t.Helper()
	resp := f.get(t, c, "/api/v1/pickers", "application/json")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, readBody(t, resp))
	}
	var got []Picker
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Listed for anybody signed in, connector or not: public data has no
// connector whose groups could gate it. It lists through the data API.
func TestAPublicChooserIsOfferedWithoutAConnector(t *testing.T) {
	f, tf := newPublicPickerFixture(t)
	c := f.login(t, "mallory", "other_lab")

	got := decodePickers(t, f, c)
	if len(got) != 1 {
		t.Fatalf("pickers = %+v, want the public chooser", got)
	}
	want := Picker{
		Name:            "osdf",
		Provider:        "pelican",
		Source:          "osdf",
		List:            "/api/v1/data/osdf/list",
		Root:            "/pub/data",
		ReferencePrefix: "pelican://" + tf.host,
	}
	if got[0] != want {
		t.Errorf("picker = %+v, want %+v", got[0], want)
	}
}

// A chooser over a per-user source opens at the caller's own area.
func TestAPublicChooserOpensAtTheCallersArea(t *testing.T) {
	f, _ := newPublicPickerFixture(t, "HTTP_API_PICKER_OSDF_SOURCE = home")
	got := decodePickers(t, f, f.login(t, "alice"))
	if len(got) != 1 || got[0].Source != "home" || got[0].Root != "/pub/home/alice" ||
		got[0].List != "/api/v1/data/home/list" {
		t.Errorf("pickers = %+v", got)
	}
}

// A chooser over a misconfigured or missing source is not offered.
func TestAMisconfiguredPublicChooserIsNotOffered(t *testing.T) {
	for _, extra := range []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT = ", "HTTP_API_PICKER_OSDF_SOURCE = nowhere"} {
		f, _ := newPublicPickerFixture(t, extra)
		if got := decodePickers(t, f, f.login(t, "alice")); len(got) != 0 {
			t.Errorf("%s: pickers = %+v, want none", extra, got)
		}
	}
}

// The page never talks to the federation, so a public chooser widens
// nothing in the page's policy, and there is no adapter to load.
func TestAPublicChooserNeedsNothingInThePolicyAndShipsNoAdapter(t *testing.T) {
	f, _ := newPublicPickerFixture(t)
	o := f.h.pickerOrigins()
	if len(o.Script)+len(o.Frame)+len(o.Connect)+len(o.Img) != 0 {
		t.Errorf("origins = %+v, want none", o)
	}

	resp := f.get(t, f.login(t, "alice"), "/picker/pelican.js", "")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/picker/pelican.js: status %d, want 404", resp.StatusCode)
	}
}

// A chooser over a source listed with a connector's token is offered
// only to the connector's groups, and names the connector so the page
// can offer to connect it.
func TestAChooserOverAConnectorsSourceFollowsItsGroups(t *testing.T) {
	f, _ := newPublicPickerFixture(t, "HTTP_API_DATA_SOURCE_OSDF_CONNECTOR = builtin:gdrive")

	got := decodePickers(t, f, f.login(t, "alice", "smith_lab"))
	if len(got) != 1 || got[0].Connector != "builtin:gdrive" || got[0].List != "/api/v1/data/osdf/list" {
		t.Errorf("in the connector's group: pickers = %+v, want the chooser naming builtin:gdrive", got)
	}
	if got := decodePickers(t, f, f.login(t, "mallory", "other_lab")); len(got) != 0 {
		t.Errorf("outside the connector's group: pickers = %+v, want none", got)
	}
}

// A chooser whose source names a connector this server does not
// configure is not offered.
func TestAChooserOverAnUnconfiguredConnectorIsNotOffered(t *testing.T) {
	f, _ := newPublicPickerFixture(t, "HTTP_API_DATA_SOURCE_OSDF_CONNECTOR = site:nowhere")
	if got := decodePickers(t, f, f.login(t, "alice", "smith_lab")); len(got) != 0 {
		t.Errorf("pickers = %+v, want none", got)
	}
}
