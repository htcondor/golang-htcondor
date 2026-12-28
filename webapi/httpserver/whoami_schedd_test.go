package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// thisAPSchedd is the address of thisAPHost's schedd in sharedCollector.
const thisAPSchedd = "<128.105.68.20:9618?sock=schedd_1_1>"

// countingQuery wraps a collector, counting the queries it answers.
type countingQuery struct {
	coll  *fakeCollector
	err   error
	calls int
}

func (c *countingQuery) query(ctx context.Context, adType, constraint string, projection []string) ([]*classad.ClassAd, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	return c.coll.query(ctx, adType, constraint, projection)
}

// whoamiServer is a single-AP server for the schedd at addr, configured
// with name, reading schedd ads through q (nil: no collector).
func whoamiServer(t *testing.T, name, addr string, q *countingQuery) *Server {
	t.Helper()
	cfg := newTestConfig(t)
	cfg.ScheddName = name
	cfg.ScheddAddr = addr
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.scheddNameQuery = nil
	if q != nil {
		s.scheddNameQuery = q.query
	}
	return s
}

// whoami calls the handler, with a bearer naming alice when authed, and
// returns the decoded body.
func whoami(t *testing.T, s *Server, authed bool) map[string]any {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/whoami", nil)
	if authed {
		req.Header.Set("Authorization", "Bearer "+identifiedBearer(t, s.Handler))
	}
	rec := httptest.NewRecorder()
	s.handleWhoAmI(rec, req)
	var body map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body.String())
	}
	return body
}

func TestWhoAmIReportsTheSchedd(t *testing.T) {
	t.Run("configured name without a collector", func(t *testing.T) {
		s := whoamiServer(t, thisAPHost, testnet.HangUpAddr(t), nil)
		if got := whoami(t, s, true)["schedd"]; got != thisAPHost {
			t.Errorf("schedd = %v, want %s", got, thisAPHost)
		}
	})

	// The schedd was found by address or host: the name comes from its
	// ad, read once.
	t.Run("no configured name: resolved from the ad by address", func(t *testing.T) {
		q := &countingQuery{coll: sharedCollector(t)}
		s := whoamiServer(t, "", thisAPSchedd, q)
		for range 3 {
			if got := whoami(t, s, true)["schedd"]; got != thisAPHost {
				t.Errorf("schedd = %v, want %s", got, thisAPHost)
			}
		}
		// Found is kept past the retry interval.
		s.scheddNames.mu.Lock()
		s.scheddNames.retryAt = time.Time{}
		s.scheddNames.mu.Unlock()
		if got := whoami(t, s, true)["schedd"]; got != thisAPHost {
			t.Errorf("schedd = %v, want %s", got, thisAPHost)
		}
		if q.calls != 1 {
			t.Errorf("collector queried %d times, want once", q.calls)
		}
	})

	// The daemon names a schedd found by its address file FULL_HOSTNAME,
	// which is not the Name of a schedd run by an ordinary user.
	t.Run("the ad's Name outranks the configured one", func(t *testing.T) {
		q := &countingQuery{coll: &fakeCollector{t: t, ads: map[string][]map[string]any{
			"ScheddAd": {{"Name": "alice@" + thisAPHost, "MyAddress": thisAPSchedd}},
		}}}
		s := whoamiServer(t, thisAPHost, thisAPSchedd, q)
		if got := whoami(t, s, true)["schedd"]; got != "alice@"+thisAPHost {
			t.Errorf("schedd = %v, want alice@%s", got, thisAPHost)
		}
	})

	// A pinned host:port is not the ad's MyAddress; the name finds it,
	// and the ad's spelling is reported.
	t.Run("matched by name when the address is not the ad's", func(t *testing.T) {
		q := &countingQuery{coll: sharedCollector(t)}
		s := whoamiServer(t, "AP2001.chtc.wisc.edu", "128.105.68.20:9618", q)
		if got := whoami(t, s, true)["schedd"]; got != thisAPHost {
			t.Errorf("schedd = %v, want %s", got, thisAPHost)
		}
	})

	// A configured name the collector does not advertise is not one the
	// caller can match against the collector's schedd list.
	t.Run("no ad matches: absent, and not asked again at once", func(t *testing.T) {
		q := &countingQuery{coll: sharedCollector(t)}
		s := whoamiServer(t, "test-schedd", "<10.0.0.1:9618>", q)
		for range 2 {
			if got, ok := whoami(t, s, true)["schedd"]; ok {
				t.Errorf("schedd = %v, want it absent", got)
			}
		}
		if q.calls != 1 {
			t.Errorf("collector queried %d times, want once", q.calls)
		}
	})

	t.Run("collector unreachable: the configured name, then the ad's once it answers", func(t *testing.T) {
		q := &countingQuery{coll: &fakeCollector{t: t, ads: map[string][]map[string]any{
			"ScheddAd": {{"Name": "alice@" + thisAPHost, "MyAddress": thisAPSchedd}},
		}}, err: errors.New("connection refused")}
		s := whoamiServer(t, thisAPHost, thisAPSchedd, q)
		if got := whoami(t, s, true)["schedd"]; got != thisAPHost {
			t.Errorf("schedd = %v, want the configured %s", got, thisAPHost)
		}
		q.err = nil
		s.scheddNames.mu.Lock()
		s.scheddNames.retryAt = time.Time{}
		s.scheddNames.mu.Unlock()
		if got := whoami(t, s, true)["schedd"]; got != "alice@"+thisAPHost {
			t.Errorf("schedd = %v, want alice@%s", got, thisAPHost)
		}
	})

	t.Run("unauthenticated: absent", func(t *testing.T) {
		s := whoamiServer(t, thisAPHost, testnet.HangUpAddr(t), nil)
		body := whoami(t, s, false)
		if got, ok := body["schedd"]; ok {
			t.Errorf("schedd = %v, want it absent", got)
		}
		if len(body) != 1 || body["authenticated"] != false {
			t.Errorf("body = %v, want only authenticated:false", body)
		}
	})
}
