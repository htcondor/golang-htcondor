package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// dataFederation serves discovery, director and origin for the listings
// given, keyed by collection path, and returns its host and a lister
// that trusts it.
func dataFederation(t *testing.T, listings map[string][]string) (string, *pelican.Lister) {
	t.Helper()
	var self string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/.well-known/pelican-configuration":
			_, _ = fmt.Fprintf(w, `{"director_endpoint": %q}`, self)
		case strings.HasPrefix(r.URL.Path, "/origin/"):
			collection := strings.TrimPrefix(r.URL.Path, "/origin")
			children, ok := listings[collection]
			var hrefs []string
			switch {
			case ok:
				hrefs = append([]string{collection + "/"}, children...)
			case isObjectIn(listings, collection):
				// An object is described on its own, as a PROPFIND of it is.
				hrefs = []string{collection}
			default:
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var b strings.Builder
			b.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
			for _, href := range hrefs {
				rt := "<D:resourcetype/>"
				if strings.HasSuffix(href, "/") {
					rt = "<D:resourcetype><D:collection/></D:resourcetype>"
				}
				fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop>`+
					`<D:getcontentlength>7</D:getcontentlength>`+
					`<D:getlastmodified>Tue, 01 Dec 2026 10:00:00 GMT</D:getlastmodified>%s</D:prop>`+
					`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, href, rt)
			}
			b.WriteString(`</D:multistatus>`)
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(b.String()))
		default:
			w.Header().Set("Location", self+"/origin"+r.URL.EscapedPath())
			w.WriteHeader(http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(srv.Close)
	self = srv.URL
	u, _ := url.Parse(srv.URL)
	return u.Host, pelican.NewWithClient(srv.Client())
}

// isObjectIn reports whether objectPath is an object some listing holds.
func isObjectIn(listings map[string][]string, objectPath string) bool {
	for _, children := range listings {
		for _, c := range children {
			if c == objectPath {
				return true
			}
		}
	}
	return false
}

// dataServer is a server with two sources over a loopback federation:
// osdf at /pub/data and home at /pub/home/{user}.
func dataServer(t *testing.T) *Server {
	t.Helper()
	host, lister := dataFederation(t, map[string][]string{
		"/pub/data":       {"/pub/data/a.txt", "/pub/data/runs/"},
		"/pub/data/runs":  {},
		"/pub/home/alice": {"/pub/home/alice/mine.csv"},
	})
	s := disabledToolsServer(t, "")
	s.data = &dataapi.Service{
		Sources: func() []connectors.DataSource {
			return []connectors.DataSource{
				{Name: "osdf", Federation: host, Root: "/pub/data"},
				{Name: "home", Federation: host, Root: "/pub/home/{user}"},
			}
		},
		Lister: lister,
	}
	return s
}

func asAlice() context.Context {
	return htcondor.WithAuthenticatedUser(context.Background(), "alice@test.domain")
}

// callListData calls list_data and returns its text and structured
// content, checked against the published schema.
func callListData(t *testing.T, s *Server, args map[string]interface{}) (string, interface{}) {
	t.Helper()
	res, err := s.toolListData(asAlice(), args)
	if err != nil {
		t.Fatalf("list_data %v: %v", args, err)
	}
	m, _ := res.(map[string]interface{})
	content, _ := m["content"].([]map[string]interface{})
	if len(content) == 0 {
		t.Fatal("list_data returned no content")
	}
	text, _ := content[0]["text"].(string)
	validateStructured(t, "list_data", m["structuredContent"])
	return text, m["structuredContent"]
}

func TestListDataIsOfferedOnlyWithASource(t *testing.T) {
	if toolNames(disabledToolsServer(t, ""))["list_data"] {
		t.Error("list_data is offered with no data service")
	}
	s := disabledToolsServer(t, "")
	s.data = &dataapi.Service{Sources: func() []connectors.DataSource {
		return []connectors.DataSource{{Name: "broken", Root: "/pub/data"}}
	}}
	if toolNames(s)["list_data"] {
		t.Error("list_data is offered when no source would work")
	}
	if !toolNames(dataServer(t))["list_data"] {
		t.Error("list_data is not offered with a working source")
	}
}

// Without a source: the sources, each with the caller's own root.
func TestListDataNamesTheSources(t *testing.T) {
	text, structured := callListData(t, dataServer(t), nil)
	report, _ := structured.(dataSourcesReport)
	if len(report.Sources) != 2 {
		t.Fatalf("sources = %+v", report.Sources)
	}
	for _, want := range []string{"osdf: /pub/data", "home: /pub/home/alice"} {
		if !strings.Contains(text, want) {
			t.Errorf("the answer does not say %q:\n%s", want, text)
		}
	}
}

// With a source: the root's entries, each with its URL, which is what
// the agent puts in a submit file.
func TestListDataListsACollection(t *testing.T) {
	s := dataServer(t)
	text, structured := callListData(t, s, map[string]interface{}{"source": "osdf"})
	listing, _ := structured.(dataapi.Listing)
	if listing.Path != "/pub/data" || len(listing.Entries) != 2 {
		t.Fatalf("listing = %+v", listing)
	}
	url := pelican.URL(s.data.Usable()[0].Federation, "/pub/data/a.txt")
	for _, want := range []string{url, "runs/ (collection; list it with path /pub/data/runs)", "7 bytes", "2026-12-01"} {
		if !strings.Contains(text, want) {
			t.Errorf("the answer does not say %q:\n%s", want, text)
		}
	}

	text, _ = callListData(t, s, map[string]interface{}{"source": "home"})
	if !strings.Contains(text, "/pub/home/alice/mine.csv") {
		t.Errorf("home did not list alice's own area:\n%s", text)
	}

	text, _ = callListData(t, s, map[string]interface{}{"source": "osdf", "path": "/pub/data/runs"})
	if !strings.Contains(text, "is empty") {
		t.Errorf("an empty collection:\n%s", text)
	}
}

func TestListDataRefuses(t *testing.T) {
	s := dataServer(t)
	for _, tc := range []struct {
		name string
		args map[string]interface{}
		want string
	}{
		{"above the root", map[string]interface{}{"source": "osdf", "path": "/pub"}, "under /pub/data"},
		{"someone else's area", map[string]interface{}{"source": "home", "path": "/pub/home/bob"}, "under /pub/home/alice"},
		{"no such source", map[string]interface{}{"source": "nope"}, `no data source named "nope"`},
		{"a path with no source", map[string]interface{}{"path": "/pub/data"}, "needs a source"},
		{"no such collection", map[string]interface{}{"source": "osdf", "path": "/pub/data/gone"}, "does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.toolListData(asAlice(), tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
	if _, err := s.toolListData(context.Background(), nil); err == nil {
		t.Error("an unidentified caller was answered")
	}
}

// A read-only token can list: list_data changes nothing.
func TestListDataIsAllowedOnAReadOnlyToken(t *testing.T) {
	s := dataServer(t)
	ctx := WithGrantedScopes(asAlice(), []string{"mcp:read"})
	params, _ := json.Marshal(map[string]interface{}{"name": "list_data", "arguments": map[string]interface{}{"source": "osdf"}})
	resp := s.HandleMessage(ctx, &MCPMessage{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: params})
	raw, _ := json.Marshal(resp)
	if resp.Error != nil || strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "a.txt") {
		t.Fatalf("list_data on a read-only token:\n%s", raw)
	}
}

// fakeGrants holds one user's token for one connector.
type fakeGrants struct {
	actor, token string
}

func (g fakeGrants) Token(_ context.Context, actor string, id connectors.ID) (string, error) {
	if actor != g.actor {
		return "", dataapi.Refuse(dataapi.ErrNotConnected, "you have not connected your "+id.String()+
			" account; connect it at https://ap.example/api/v1/connect/"+id.String())
	}
	return g.token, nil
}

func (g fakeGrants) Connected(_ context.Context, actor string, _ connectors.ID) bool {
	return actor == g.actor
}

func (g fakeGrants) ConnectURL(id connectors.ID) string {
	return "https://ap.example/api/v1/connect/" + id.String()
}

// A source tied to an account says so, and tells a caller who has not
// connected it where to.
func TestListDataSaysWhereToConnect(t *testing.T) {
	s := dataServer(t)
	sources := s.data.Sources
	s.data.Sources = func() []connectors.DataSource {
		out := sources()
		out[0].Connector = "site:ospool"
		return out
	}
	s.data.Grants = fakeGrants{actor: "bob@test.domain", token: "tok-bob"}

	text, structured := callListData(t, s, nil)
	if !strings.Contains(text, "connect it at https://ap.example/api/v1/connect/site:ospool") {
		t.Errorf("the sources do not say where to connect:\n%s", text)
	}
	report, _ := structured.(dataSourcesReport)
	if report.Sources[0].Connector != "site:ospool" || report.Sources[0].Connected {
		t.Errorf("sources = %+v", report.Sources)
	}

	_, err := s.toolListData(asAlice(), map[string]interface{}{"source": "osdf"})
	if err == nil || !strings.Contains(err.Error(), "connect it at") {
		t.Errorf("listing without a grant: %v", err)
	}
}
