package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// dataURLServer is dataServer able to mint share URLs.
func dataURLServer(t *testing.T) *Server {
	t.Helper()
	s := dataServer(t)
	s.shareSigner = uploadURLServer(t).shareSigner
	s.httpBaseURL = "https://ap.example.org/"
	return s
}

// callDataURL calls create_data_download_url as alice and returns the
// payload of the token it minted, with the result's text.
func callDataURL(t *testing.T, s *Server, args map[string]interface{}) (*shareurl.Payload, string) {
	t.Helper()
	res, err := s.toolCreateDataDownloadURL(asAlice(), args)
	if err != nil {
		t.Fatalf("create_data_download_url %v: %v", args, err)
	}
	m, _ := res.(map[string]interface{})
	validateStructured(t, "create_data_download_url", m["structuredContent"])
	structured, _ := m["structuredContent"].(map[string]interface{})
	u, _ := structured["url"].(string)
	const prefix = "https://ap.example.org/api/v1/share/data?t="
	if !strings.HasPrefix(u, prefix) {
		t.Fatalf("URL = %q, want the share/data endpoint", u)
	}
	tok := strings.TrimPrefix(u, prefix)
	p, err := s.shareSigner.Verify(tok, shareurl.KindData)
	if err != nil {
		t.Fatalf("the minted token does not verify as a data token: %v", err)
	}
	// Nor as anything else: a data URL that also redeemed as a sandbox
	// download or a spool upload would grant what nobody asked for.
	for _, k := range []shareurl.Kind{shareurl.KindOutput, shareurl.KindInput, shareurl.KindWatch} {
		if _, err := s.shareSigner.Verify(tok, k); err == nil {
			t.Errorf("the data token also verified as kind %q", k)
		}
	}
	content, _ := m["content"].([]map[string]interface{})
	text, _ := content[0]["text"].(string)
	return p, text
}

func TestCreateDataDownloadURLMintsAnObjectURL(t *testing.T) {
	s := dataURLServer(t)
	// A relative path is resolved under the root and signed resolved.
	p, text := callDataURL(t, s, map[string]interface{}{"source": "osdf", "path": "a.txt"})
	if p.Source != "osdf" || p.Path != "/pub/data/a.txt" || p.Archive != "" {
		t.Errorf("payload = %+v, want osdf /pub/data/a.txt as one object", p)
	}
	if p.Owner != "alice@test.domain" {
		t.Errorf("owner = %q, want the caller as the data API names them", p.Owner)
	}
	if len(p.Authz) != 0 {
		t.Errorf("authz = %v; a data URL reaches no daemon", p.Authz)
	}
	if !strings.Contains(text, "-o 'a.txt'") {
		t.Errorf("the answer does not show how to fetch the object:\n%s", text)
	}
}

func TestCreateDataDownloadURLMintsAnArchiveURL(t *testing.T) {
	s := dataURLServer(t)
	url := "pelican://" + s.data.Usable()[0].Federation + "/pub/data/runs"
	p, text := callDataURL(t, s, map[string]interface{}{"source": "osdf", "path": url, "archive": true})
	if p.Path != "/pub/data/runs" || p.Archive != "tar.gz" {
		t.Errorf("payload = %+v, want /pub/data/runs as a tar.gz", p)
	}
	if !strings.Contains(text, "| tar xz") {
		t.Errorf("the answer does not show how to unpack the archive:\n%s", text)
	}
}

// A path the caller could not list is refused when the URL is asked
// for, with the reason list_data would give.
func TestCreateDataDownloadURLRefuses(t *testing.T) {
	s := dataURLServer(t)
	for _, tc := range []struct {
		name string
		args map[string]interface{}
		want string
	}{
		{"above the root", map[string]interface{}{"source": "osdf", "path": "/pub"}, "under /pub/data"},
		{"a dot segment", map[string]interface{}{"source": "osdf", "path": "/pub/data/runs/../a.txt"}, "under /pub/data"},
		{"an encoded dot segment", map[string]interface{}{"source": "osdf", "path": "/pub/data/runs/%2e%2e/a.txt"}, "under /pub/data"},
		{"someone else's area", map[string]interface{}{"source": "home", "path": "/pub/home/bob/x"}, "under /pub/home/alice"},
		{"no such source", map[string]interface{}{"source": "nope", "path": "x"}, `no data source named "nope"`},
		{"no source", map[string]interface{}{"path": "x"}, "source is required"},
		{"no path", map[string]interface{}{"source": "osdf"}, "path is required"},
		{"not there", map[string]interface{}{"source": "osdf", "path": "gone.txt"}, "does not exist"},
		{"a collection as an object", map[string]interface{}{"source": "osdf", "path": "runs"}, "is a collection"},
		{"an object as an archive", map[string]interface{}{"source": "osdf", "path": "a.txt", "archive": true}, "not a collection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.toolCreateDataDownloadURL(asAlice(), tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
	if _, err := s.toolCreateDataDownloadURL(context.Background(),
		map[string]interface{}{"source": "osdf", "path": "a.txt"}); err == nil {
		t.Error("a URL was minted for an unidentified caller")
	}
}

// A caller who has not connected a source's account is told where to,
// when the URL is asked for.
func TestCreateDataDownloadURLSaysWhereToConnect(t *testing.T) {
	s := dataURLServer(t)
	sources := s.data.Sources
	s.data.Sources = func() []connectors.DataSource {
		out := sources()
		out[0].Connector = "site:ospool"
		return out
	}
	s.data.Grants = fakeGrants{actor: "bob@test.domain", token: "tok-bob"}
	_, err := s.toolCreateDataDownloadURL(asAlice(), map[string]interface{}{"source": "osdf", "path": "a.txt"})
	if err == nil || !strings.Contains(err.Error(), "connect it at") {
		t.Errorf("minting without a grant: %v", err)
	}
}

// Offered only where it can work: a data source, a signing key, and the
// REST API's address for the URL to point at.
func TestCreateDataDownloadURLIsOfferedOnlyWhenItCanWork(t *testing.T) {
	if !toolNames(dataURLServer(t))["create_data_download_url"] {
		t.Fatal("not offered with a source, a key and a base URL")
	}
	noSource := dataURLServer(t)
	noSource.data = nil
	noUsable := dataURLServer(t)
	noUsable.data = &dataapi.Service{Sources: func() []connectors.DataSource {
		return []connectors.DataSource{{Name: "broken", Root: "/pub/data"}}
	}}
	noKey := dataURLServer(t)
	noKey.shareSigner = nil
	noBase := dataURLServer(t)
	noBase.httpBaseURL = "  "
	for name, s := range map[string]*Server{
		"no data source": noSource, "no usable source": noUsable, "no signing key": noKey, "no base URL": noBase,
	} {
		if toolNames(s)["create_data_download_url"] {
			t.Errorf("offered with %s", name)
		}
	}
	if !toolNames(noKey)["list_data"] {
		t.Error("list_data went with the URL tool; it needs no key")
	}
}

// Minting a capability is not a read-only act.
func TestCreateDataDownloadURLIsNotReadOnly(t *testing.T) {
	if IsReadOnlyTool("create_data_download_url") {
		t.Fatal("create_data_download_url is classified read-only; it mints a bearer capability")
	}
	ann, ok := toolAnnotations["create_data_download_url"]
	if !ok || ann.ReadOnlyHint {
		t.Fatalf("annotation = %+v, %v; want one that is not read-only", ann, ok)
	}
}

func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{
		"a.txt":       "'a.txt'",
		"it's $x.txt": `'it'\''s $x.txt'`,
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %s, want %s", in, got, want)
		}
	}
}
