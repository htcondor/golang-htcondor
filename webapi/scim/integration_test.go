package scim

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
)

// liveAP is a personal HTCondor with SCIM in front of its schedd.
type liveAP struct {
	t      *testing.T
	h      *htcondor.CondorTestHarness
	domain string
	e      *env
}

func startLiveAP(t *testing.T) *liveAP {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	h := htcondor.SetupCondorHarness(t)
	t.Cleanup(func() {
		if t.Failed() {
			h.PrintScheddLog()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	coll := htcondor.NewCollector(h.GetCollectorAddr())
	loc, err := coll.LocateDaemon(ctx, htcondor.DaemonSchedd, "")
	if err != nil {
		t.Fatalf("locating the schedd: %v", err)
	}
	cfg, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	ap := &liveAP{t: t, h: h}
	ap.domain = ap.qusersUIDDomain(cfg)
	schedd := htcondor.NewSchedd(loc.Name, loc.Address)
	dir := NewAPDirectory(APDirectoryConfig{Records: schedd, Domain: ap.domain})
	ap.e = &env{t: t, audit: &recordingAudit{}, dir: dir,
		caller: &Caller{Holder: "root", Credential: "test", Read: true, Write: true, Constraint: true}}
	ap.e.h = NewHandler(Config{Directory: dir, BasePath: "/scim/v2", Audit: ap.e.audit,
		Authorizer: authFunc(func(*http.Request) (*Caller, *Error) { c := *ap.e.caller; return &c, nil })})
	return ap
}

// qusersUIDDomain is the schedd's UID_DOMAIN, as condor_config_val sees it.
func (ap *liveAP) qusersUIDDomain(cfg interface{ Get(string) (string, bool) }) string {
	out, err := ap.tool("condor_config_val", "UID_DOMAIN")
	if err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	if v, ok := cfg.Get("UID_DOMAIN"); ok {
		return v
	}
	ap.t.Fatal("no UID_DOMAIN")
	return ""
}

func (ap *liveAP) tool(name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ap.t.Context(), name, args...) //nolint:gosec // G204: HTCondor tools with test arguments
	cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+ap.h.GetConfigFile())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (ap *liveAP) qusers(args ...string) string {
	ap.t.Helper()
	out, err := ap.tool("condor_qusers", args...)
	if err != nil {
		ap.t.Fatalf("condor_qusers %v: %v\n%s", args, err, out)
	}
	return out
}

// record reads one owner record with condor_qusers -long, as JSON.
func (ap *liveAP) record(user string) map[string]any { //nolint:unparam // reads any user; the tests ask about one
	ap.t.Helper()
	// =?= compares case-sensitively; condor_qusers' own name match is ==,
	// which would also return Alice for alice.
	out := ap.qusers("-long:json", "-constraint", `User =?= "`+user+"@"+ap.domain+`"`)
	var ads []map[string]any
	if err := json.Unmarshal([]byte(out), &ads); err != nil || len(ads) == 0 {
		return nil
	}
	return ads[0]
}

func (ap *liveAP) do(method, path, body string, hdr ...string) resp {
	return ap.e.do(method, path, body, hdr...)
}

// getUser reads a user from the schedd, skipping any mirror.
func (ap *liveAP) getUser(id string) map[string]any {
	ap.t.Helper()
	return ap.e.must(ap.do("GET", "/Users/"+id, "", "Cache-Control", "no-cache"), 200).body
}

// setActive patches a user's active flag, with reason as the
// disableReason when disabling, and returns the user as the write left it.
func (ap *liveAP) setActive(id string, active bool, reason string) map[string]any {
	ap.t.Helper()
	ops := []map[string]any{{"op": "replace", "path": "active", "value": active}}
	if !active && reason != "" {
		ops = append(ops, map[string]any{"op": "replace", "path": SchemaUserExtension + ":disableReason", "value": reason})
	}
	b, err := json.Marshal(map[string]any{"schemas": []string{SchemaPatchOp}, "Operations": ops})
	if err != nil {
		ap.t.Fatal(err)
	}
	return ap.e.must(ap.do("PATCH", "/Users/"+id, string(b)), 200).body
}

// SCIM and condor_qusers, interleaved: each sees the other's changes at once.
func TestIntegrationUsersAgainstSchedd(t *testing.T) {
	ap := startLiveAP(t)
	e := ap.e

	// POST, then condor_qusers lists the record with its externalId.
	created := e.must(ap.do("POST", "/Users", `{"userName":"alice","externalId":"comanage:1"}`), 201)
	rec := ap.record("alice")
	if rec == nil {
		t.Fatalf("condor_qusers does not list alice after POST")
	}
	if rec["_htc_ScimExternalId"] != "comanage:1" {
		t.Errorf("record = %v", rec)
	}
	if created.body["active"] != true {
		t.Errorf("created = %v", created.body)
	}
	e.must(ap.do("POST", "/Users", `{"userName":"alice"}`), 409)

	// The schedd keys owner records on the user part case-sensitively
	// (is_same_user without CASELESS_USER), so Alice is another account.
	e.must(ap.do("POST", "/Users", `{"userName":"Alice"}`), 201)
	if ap.record("Alice") == nil || ap.record("alice") == nil {
		t.Fatal("alice and Alice are not two records at the schedd")
	}
	if l := e.must(ap.do("GET", "/Users?filter=userName+eq+%22ALICE%22", ""), 200).body; l["totalResults"] != float64(2) {
		t.Errorf("userName eq ALICE (caseExact false) = %v", l["totalResults"])
	}
	e.must(ap.do("DELETE", "/Users/Alice", ""), 204)

	// condor_qusers -disable, seen by an authoritative GET at once.
	ap.qusers("-disable", "alice@"+ap.domain, "-reason", "Account review")
	if u := ap.getUser("alice"); u["active"] != false || ext(u)["disableReason"] != "Account review" {
		t.Fatalf("after condor_qusers -disable: %v", u)
	}
	ap.qusers("-enable", "alice@"+ap.domain)
	if u := ap.getUser("alice"); u["active"] != true || ext(u)["disableReason"] != nil {
		t.Errorf("after condor_qusers -enable: %v", u)
	}

	// SCIM deactivates; condor_qusers sees Enabled 0 and the reason.
	ap.setActive("alice", false, "Ticket 5678")
	rec = ap.record("alice")
	if fmt.Sprint(rec["Enabled"]) != "0" && rec["Enabled"] != false {
		t.Errorf("Enabled after SCIM deactivate = %v", rec["Enabled"])
	}
	if rec["DisableReason"] != "Ticket 5678" {
		t.Errorf("DisableReason = %v", rec["DisableReason"])
	}
	// Re-enabled via SCIM.
	if u := ap.setActive("alice", true, ""); u["active"] != true {
		t.Fatalf("PATCH active true: %v", u)
	}
	if rec = ap.record("alice"); fmt.Sprint(rec["Enabled"]) != "1" && rec["Enabled"] != true {
		t.Errorf("Enabled after SCIM activate = %v", rec["Enabled"])
	}

	// An ETag from the write matches the next authoritative GET; a
	// condor_qusers change makes it stale (412).
	g := e.must(ap.do("GET", "/Users/alice", "", "Cache-Control", "no-cache"), 200)
	etag := g.header.Get("ETag")
	ap.qusers("-edit", "alice@"+ap.domain, `_htc_ScimExternalId="changed-elsewhere"`)
	e.must(ap.do("PATCH", "/Users/alice", `{"Operations":[{"op":"replace","path":"externalId","value":"x"}]}`, "If-Match", etag), 412)

	// DELETE keeps the record, disabled and marked; then 404; POST takes
	// it back.
	e.must(ap.do("DELETE", "/Users/alice", ""), 204)
	rec = ap.record("alice")
	if rec == nil || rec["_htc_ScimDeleted"] != true || rec["DisableReason"] != reasonDeleted {
		t.Fatalf("record after DELETE = %v", rec)
	}
	e.must(ap.do("GET", "/Users/alice", ""), 404)
	back := e.must(ap.do("POST", "/Users", `{"userName":"alice","active":false}`), 201).body
	if back["active"] != false {
		t.Errorf("taken back = %v", back)
	}
	if rec = ap.record("alice"); rec["_htc_ScimDeleted"] != nil {
		t.Errorf("_htc_ScimDeleted survived the retake: %v", rec)
	}

	// condor_qusers -add creates a record SCIM serves.
	ap.qusers("-add", "bob@"+ap.domain)
	if u := ap.getUser("bob"); u["active"] != true {
		t.Errorf("bob added by condor_qusers: %v", u)
	}
}

// The filter translation, evaluated by libclassad in the schedd, selects
// the same records as the filter evaluated on the SCIM JSON.
func TestIntegrationFilterDifferentialLibclassad(t *testing.T) {
	ap := startLiveAP(t)
	externals := []string{"", "comanage:1", "COMANAGE:2", "x(y)", "a.b*c", "^start", "end$", `q"uote`, "élan", "ÉLAN", "[x]"}
	reasons := []string{"", "Account review", "account REVIEW", "dot.dot", "(paren)"}
	names := []string{"alice", "Alice2", "bob", "al.ice", "carol_x", "dave-1", "ALI"}
	for i, n := range names {
		body := map[string]any{"userName": n}
		if x := externals[i%len(externals)]; x != "" {
			body["externalId"] = x
		}
		if i%3 == 1 {
			body["active"] = false
			if r := reasons[i%len(reasons)]; r != "" {
				body[SchemaUserExtension] = map[string]any{"disableReason": r}
			}
		}
		b, _ := json.Marshal(body)
		ap.e.must(ap.do("POST", "/Users", string(b)), 201)
	}
	// One more record per extra externalId, to cover them all.
	for i, x := range externals[len(names)%len(externals):] {
		b, _ := json.Marshal(map[string]any{"userName": fmt.Sprintf("x%d", i), "externalId": x})
		ap.e.must(ap.do("POST", "/Users", string(b)), 201)
	}

	all := ap.e.must(ap.do("GET", "/Users", ""), 200).body["Resources"].([]any)
	if len(all) < len(names) {
		t.Fatalf("only %d users", len(all))
	}
	spec := userFilterSpec(ap.domain)
	r := rand.New(rand.NewPCG(7, 9)) //nolint:gosec // G404: a fixed seed, for a reproducible test
	filters, compared, selected := 0, 0, 0
	for range 150 {
		f := randomFilter(r, 2)
		n, perr := parseFilter(f, spec)
		if perr != nil {
			t.Fatalf("%q: %v", f, perr)
		}
		var want []string
		for _, res := range all {
			rep := res.(map[string]any)
			if matchJSON(n, rep, SchemaUserExtension) {
				want = append(want, rep["id"].(string))
			}
		}
		page := ap.e.must(ap.do("GET", "/Users?filter="+url.QueryEscape(f), ""), 200).body
		var got []string
		for _, res := range page["Resources"].([]any) {
			got = append(got, res.(map[string]any)["id"].(string))
		}
		slices.Sort(want)
		slices.Sort(got)
		filters++
		compared += len(all)
		selected += len(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q: the schedd selected %v, the SCIM JSON %v\ntranslation: %s", f, got, want, toClassAd(n))
		}
	}
	if selected == 0 || selected == compared {
		t.Fatalf("selected %d of %d: nothing was compared", selected, compared)
	}
	t.Logf("%d filters over %d users at the schedd: %d selected", filters, len(all), selected)
}

// PATCH active false stops new submissions (the schedd refuses NewCluster);
// active true lets them through again.
func TestIntegrationDeactivateRefusesSubmit(t *testing.T) {
	ap := startLiveAP(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sub := dir + "/job.sub"
	if err := os.WriteFile(sub, []byte("executable = /bin/sh\narguments = -c true\ntransfer_executable = false\nhold = true\nlog = "+dir+"/job.log\nqueue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	submit := func() (string, error) { return ap.tool("condor_submit", sub) }
	if out, err := submit(); err != nil {
		t.Fatalf("first submit: %v\n%s", err, out)
	}
	ap.setActive(me.Username, false, "scim test")
	if out, err := submit(); err == nil {
		t.Fatalf("a deactivated user submitted:\n%s", out)
	}
	ap.setActive(me.Username, true, "")
	if out, err := submit(); err != nil {
		t.Fatalf("submit after reactivation: %v\n%s", err, out)
	}
}

// locatorMirror opens sessions on the mirror a dbmirror.Locator finds.
type locatorMirror struct{ l *dbmirror.Locator }

func (m locatorMirror) Session(ctx context.Context) (MirrorSession, func(error), error) {
	cl, release, _, err := m.l.Client(ctx)
	if err != nil {
		return nil, nil, err
	}
	return cl, func(error) { release() }, nil
}

// eventually polls f until it returns true or the deadline passes.
func eventually(t *testing.T, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		select {
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

// The mirror path with a real htcondordb tailing the schedd's job queue:
// records written through SCIM and condor_qusers reach the users table, a
// fresh mirror serves reads with Age and the schedd's ETag, and a project
// record's row has MyType "Project".
func TestIntegrationMirrorWithHTCondorDB(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	bin := os.Getenv("SCIM_TEST_HTCONDORDB")
	if bin == "" {
		if p, err := exec.LookPath("htcondordb"); err == nil {
			bin = p
		}
	}
	if bin == "" {
		t.Skip("no htcondordb binary: set SCIM_TEST_HTCONDORDB")
	}
	h := htcondor.SetupCondorHarnessWithConfig(t, fmt.Sprintf(`
DAEMON_LIST = $(DAEMON_LIST), HTCONDORDB
DC_DAEMON_LIST = $(DC_DAEMON_LIST) +HTCONDORDB
HTCONDORDB = %s
HTCONDORDB_SYNC_SCHEDD = true
HTCONDORDB_SYNCSTATUS_INTERVAL = 1
`, bin))
	t.Cleanup(func() {
		if t.Failed() {
			h.PrintScheddLog()
			if b, err := os.ReadFile(filepath.Join(h.GetLogDir(), "HTCondorDBLog")); err == nil { //nolint:gosec // G703: the harness's own log directory
				t.Logf("HTCondorDBLog:\n%s", b)
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	coll := htcondor.NewCollector(h.GetCollectorAddr())
	loc, err := coll.LocateDaemon(ctx, htcondor.DaemonSchedd, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	ap := &liveAP{t: t, h: h}
	ap.domain = ap.qusersUIDDomain(cfg)
	schedd := htcondor.NewSchedd(loc.Name, loc.Address)
	mirror := locatorMirror{l: dbmirror.NewLocator(coll, cfg)}
	dir := NewAPDirectory(APDirectoryConfig{Records: schedd, Mirror: mirror, Domain: ap.domain})
	var reads []string
	dir.b.onRead = func(s string) { reads = append(reads, s) }
	ap.e = &env{t: t, audit: &recordingAudit{}, dir: dir,
		caller: &Caller{Holder: "root", Credential: "test", Read: true, Write: true, Constraint: true}}
	ap.e.h = NewHandler(Config{Directory: dir, BasePath: "/scim/v2",
		Authorizer: authFunc(func(*http.Request) (*Caller, *Error) { c := *ap.e.caller; return &c, nil })})
	e := ap.e

	e.must(ap.do("POST", "/Users", `{"userName":"alice","externalId":"x:1"}`), 201)
	var mirrored resp
	lastDiag := ""
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last mirror state: %s", lastDiag)
		}
	})
	eventually(t, 90*time.Second, "the mirror to serve alice", func() bool {
		if sess, release, err := mirror.Session(t.Context()); err != nil {
			lastDiag = "session: " + err.Error()
		} else {
			row, err := readSyncStatus(t.Context(), sess)
			if err != nil {
				raw, _ := sess.QueryTable(t.Context(), tableSyncStatus, "true", 1)
				lastDiag = "syncstatus: " + err.Error() + fmt.Sprintf(" raw=%q", raw)
			} else {
				lastDiag = fmt.Sprintf("%+v from %s", dir.b.fresh.judge(row, DefaultMaxStaleness), row)
			}
			release(nil)
		}
		reads = nil
		mirrored = ap.do("GET", "/Users/alice", "")
		return mirrored.code == 200 && mirrored.header.Get("Age") != "" && slices.Contains(reads, "mirror")
	})
	auth := e.must(ap.do("GET", "/Users/alice", "", "Cache-Control", "no-cache"), 200)
	if auth.header.Get("Age") != "" || auth.header.Get("ETag") != mirrored.header.Get("ETag") {
		t.Errorf("mirror ETag %s Age %s; schedd ETag %s Age %q",
			mirrored.header.Get("ETag"), mirrored.header.Get("Age"), auth.header.Get("ETag"), auth.header.Get("Age"))
	}
	t.Logf("mirror served alice with Age %s", mirrored.header.Get("Age"))

	// condor_qusers -disable reaches the mirror within the tolerance.
	ap.qusers("-disable", "alice@"+ap.domain, "-reason", "via qusers")
	start := time.Now()
	eventually(t, DefaultMaxStaleness, "the mirror to show alice disabled", func() bool {
		r := ap.do("GET", "/Users/alice", "")
		return r.code == 200 && r.body["active"] == false && r.header.Get("Age") != ""
	})
	t.Logf("condor_qusers -disable visible through the mirror after %s", time.Since(start).Round(time.Millisecond))

	// A constraint is answered by the mirror.
	r := e.must(ap.do("GET", "/Users?constraint="+url.QueryEscape(`DisableReason == "via qusers"`), ""), 200)
	if r.body["totalResults"] != float64(1) || r.header.Get("Age") == "" {
		t.Errorf("constraint read = %v, Age %q", r.body, r.header.Get("Age"))
	}

	// A project record's row is MyType "Project".
	if _, err := schedd.CreateProjectRecord(htcondor.WithDaemonCredential(ctx, "test"), "lab", true, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, "the project row", func() bool {
		sess, release, err := mirror.Session(t.Context())
		if err != nil {
			return false
		}
		defer release(nil)
		rows, err := sess.QueryTable(t.Context(), tableUsers, `Name == "lab"`, 0)
		if err != nil || len(rows) != 1 {
			return false
		}
		return strings.Contains(rows[0], `MyType = "Project"`)
	})
}
