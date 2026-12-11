package httpserver

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
)

// A data source with a connector is listed with the caller's own token.

var ospoolConnector, _ = connectors.ParseID("site:ospool")

// newPrivateDataServer adds "private", rooted at /pub/private/{user}
// and listed with site:ospool, an oauth2 connector whose token endpoint
// is the test federation's.
func newPrivateDataServer(t *testing.T, connector string, extra ...string) (*Server, *testFederation) {
	t.Helper()
	secret := filepath.Join(t.TempDir(), "ospool.secret")
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, tf := newDataServerWith(t, func(host string) []string {
		return append([]string{
			"HTTP_API_DATA_SOURCES = osdf, home, broken, private",
			"HTTP_API_DATA_SOURCE_PRIVATE_FEDERATION = " + host,
			"HTTP_API_DATA_SOURCE_PRIVATE_ROOT = /pub/private/{user}",
			"HTTP_API_DATA_SOURCE_PRIVATE_CONNECTOR = " + connector,
			"HTTP_API_CONNECTORS = site:ospool",
			"HTTP_API_CONNECTOR_SITE_OSPOOL_KIND = oauth2",
			"HTTP_API_CONNECTOR_SITE_OSPOOL_CLIENT_ID = test-client",
			"HTTP_API_CONNECTOR_SITE_OSPOOL_CLIENT_SECRET_FILE = " + secret,
			"HTTP_API_CONNECTOR_SITE_OSPOOL_AUTHORIZATION_URL = https://" + host + "/authorize",
			"HTTP_API_CONNECTOR_SITE_OSPOOL_TOKEN_URL = https://" + host + "/token",
			"HTTP_API_CONNECTOR_SITE_OSPOOL_GROUPS = *",
		}, extra...)
	})
	server.connectorFlows.Client = tf.client
	return server, tf
}

// grantOSPool stores subject's grant of site:ospool, as connecting it
// in a browser would.
func grantOSPool(t *testing.T, server *Server, subject string) {
	t.Helper()
	err := server.connectorStore().PutCredential(t.Context(),
		connectors.Credential{Subject: subject, Connector: ospoolConnector, ObtainedAt: time.Now()},
		[]byte("refresh-"+subject))
	if err != nil {
		t.Fatalf("store the grant: %v", err)
	}
}

func originAuth(tf *testFederation) string {
	s, _ := tf.originAuth.Load().(string)
	return s
}

// The grant is stored under the session's name, alice@test.domain; a
// caller named alice by header, and one by a bearer for
// alice@test.domain, are both that account.
func TestAConnectedCallerListsWithTheirOwnToken(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")

	for _, auth := range []struct {
		name   string
		user   string
		header []string
	}{
		{"by header", "alice", nil},
		{"by bearer", "", []string{"Authorization", "Bearer " + identifiedBearer(t, server.Handler)}},
	} {
		t.Run(auth.name, func(t *testing.T) {
			tf.originAuth.Store("")
			status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", auth.user, auth.header...)
			if status != http.StatusOK {
				t.Fatalf("status %d: %s", status, body)
			}
			got := decodeListing(t, body)
			if got.Path != "/pub/private/alice" || len(got.Entries) != 1 || got.Entries[0].Name != "secret.csv" {
				t.Errorf("listing = %+v", got)
			}
			if a := originAuth(tf); a != "Bearer tok-alice" {
				t.Errorf("the origin saw Authorization %q", a)
			}
		})
	}
	if n := tf.tokenRequests.Load(); n == 0 {
		t.Error("the grant was never refreshed")
	}
}

func TestAnUnconnectedCallerIsToldWhereToConnect(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", "alice")
	if status != http.StatusForbidden || !strings.Contains(body, "/api/v1/connect/site:ospool") {
		t.Fatalf("status %d: %s", status, body)
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times for a caller with no token", n)
	}
}

// A grant the provider will no longer renew is answered as one to
// connect again, with where to do it, and not as a failure upstream.
func TestADeadGrantIsToldToReconnect(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")
	tf.token = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": "invalid_grant", "error_description": "invalid refresh token"}`))
	}
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", "alice")
	if status != http.StatusForbidden {
		t.Fatalf("status %d: %s", status, body)
	}
	var got struct {
		Message      string `json:"message"`
		Connector    string `json:"connector"`
		ConnectURL   string `json:"connect_url"`
		NeedsConsent bool   `json:"needs_consent"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if !got.NeedsConsent || got.Connector != "site:ospool" || got.ConnectURL != "/api/v1/connect/site:ospool" ||
		!strings.Contains(got.Message, "connected again") {
		t.Errorf("answer = %+v", got)
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times without a token", n)
	}
}

// Somebody else's grant, or one that only shares the local part across
// a domain other than UID_DOMAIN, is not the caller's.
func TestAGrantServesOnlyItsOwnAccount(t *testing.T) {
	for _, tc := range []struct{ subject, caller string }{
		{"bob@test.domain", "alice"},
		{"alice@elsewhere.edu", "alice"},
		{"alice", "alice@elsewhere.edu"},
	} {
		server, tf := newPrivateDataServer(t, "site:ospool")
		grantOSPool(t, server, tc.subject)
		status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", tc.caller)
		if status != http.StatusForbidden {
			t.Errorf("grant for %s: %s got status %d: %s", tc.subject, tc.caller, status, body)
		}
		if n := tf.tokenRequests.Load(); n != 0 {
			t.Errorf("grant for %s was refreshed for %s", tc.subject, tc.caller)
		}
	}
}

// And a grant stored under the bare name serves the same account
// arriving qualified by UID_DOMAIN.
func TestABareGrantServesItsQualifiedAccount(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice")
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", "",
		"Authorization", "Bearer "+identifiedBearer(t, server.Handler))
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if a := originAuth(tf); a != "Bearer tok-alice" {
		t.Errorf("the origin saw Authorization %q", a)
	}
}

func TestAPublicSourceSendsNoToken(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:ospool")
	grantOSPool(t, server, "alice@test.domain")
	if status, body := serveData(t, server, http.MethodGet, "/api/v1/data/osdf/list", "alice"); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if a := originAuth(tf); a != "" {
		t.Errorf("a public source sent Authorization %q", a)
	}
	if n := tf.tokenRequests.Load(); n != 0 {
		t.Errorf("a public listing refreshed a grant %d times", n)
	}
}

func TestTheSourcesSayWhetherTheirAccountIsConnected(t *testing.T) {
	server, _ := newPrivateDataServer(t, "site:ospool")
	private := func() dataapi.Source {
		t.Helper()
		status, body := serveData(t, server, http.MethodGet, "/api/v1/data", "alice")
		if status != http.StatusOK {
			t.Fatalf("status %d: %s", status, body)
		}
		var got []dataapi.Source
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		for _, s := range got {
			if s.Name == "private" {
				return s
			}
		}
		t.Fatalf("no private source in %s", body)
		return dataapi.Source{}
	}

	before := private()
	if before.Connector != "site:ospool" || before.Connected || !strings.HasSuffix(before.Connect, "/api/v1/connect/site:ospool") {
		t.Errorf("before connecting: %+v", before)
	}
	grantOSPool(t, server, "alice@test.domain")
	if after := private(); !after.Connected || after.Connect != "" {
		t.Errorf("after connecting: %+v", after)
	}
}

func TestASourceWhoseConnectorIsMissingIsUnavailable(t *testing.T) {
	server, tf := newPrivateDataServer(t, "site:nothere")
	status, body := serveData(t, server, http.MethodGet, "/api/v1/data/private/list", "alice")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "site:nothere") {
		t.Fatalf("status %d: %s", status, body)
	}
	if n := tf.requests.Load(); n != 0 {
		t.Errorf("the federation was asked %d times", n)
	}
}
