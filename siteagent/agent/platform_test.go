// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func TestSuggestClusterName(t *testing.T) {
	for host, want := range map[string]string{
		"login03.anvil.rcac.purdue.edu":   "anvil",
		"login1.frontera.tacc.utexas.edu": "frontera",
		"LOGIN2.Delta.ncsa.illinois.edu.": "delta",
		"login.example.org":               "example",
		"login.example":                   "",
		"login03":                         "",
		"10.0.0.5":                        "",
		"a.under_score.example.org":       "",
		"a.-dash.example.org":             "",
		"":                                "",
	} {
		if got := SuggestClusterName(host); got != want {
			t.Errorf("SuggestClusterName(%q) = %q, want %q", host, got, want)
		}
	}
}

// TestPlatformValidates: what the agent reports from a realistic host
// passes the server's checks, and an enrollment report built from it
// does too.
func TestPlatformValidates(t *testing.T) {
	r := slurmHost()
	pl := testProber(r, nil).Platform(context.Background())
	if err := pl.Validate(); err != nil {
		t.Fatalf("%+v: %v", pl, err)
	}
	want := siteagent.Platform{Host: "login03.anvil.rcac.purdue.edu", User: "x-alice", Distro: "rocky 9.4",
		Kernel: "5.14.0-427.13.1.el9_4.x86_64", BatchSystem: "slurm", AgentVersion: "1.2.3", OS: pl.OS, Arch: pl.Arch}
	if pl != want {
		t.Fatalf("platform = %+v, want %+v", pl, want)
	}
	er := siteagent.EnrollmentReport{Platform: pl, SuggestedCluster: SuggestClusterName(pl.Host)}
	if err := er.Validate(); err != nil {
		t.Fatal(err)
	}

	// A bare host name, an odd user and a Go dev version still pass.
	r = newFakeRunner("hostname")
	r.set("hostname -f", "login03\n")
	p := testProber(r, nil)
	p.UserName = func() string { return "alice@AD.EXAMPLE.EDU" }
	p.Version = "(devel)"
	pl = p.Platform(context.Background())
	if err := pl.Validate(); err != nil {
		t.Fatalf("%+v: %v", pl, err)
	}
	if pl.Host != "login03" || pl.AgentVersion != "devel" {
		t.Fatalf("platform = %+v", pl)
	}
}

func TestSanitizeVersion(t *testing.T) {
	for in, want := range map[string]string{"": "dev", "v1.2.3-4-gabc": "v1.2.3-4-gabc", "(devel)": "devel", "1.0 beta": "1.0-beta"} {
		if got := sanitizeVersion(in); got != want {
			t.Errorf("sanitizeVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLimiter(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	l := NewLimiter()
	l.now = func() time.Time { return now }
	if ok, _ := l.Allow(OpProbe); !ok {
		t.Fatal("first probe refused")
	}
	now = now.Add(9 * time.Minute)
	if ok, wait := l.Allow(OpProbe); ok || wait != time.Minute {
		t.Fatalf("probe 9 minutes later: ok=%v wait=%v", ok, wait)
	}
	if w := l.Wait(OpProbe); w != time.Minute {
		t.Fatalf("Wait = %v", w)
	}
	now = now.Add(time.Minute)
	if ok, _ := l.Allow(OpProbe); !ok {
		t.Fatal("probe 10 minutes later refused")
	}
	// A report stamped in the future (a clock that was ahead) blocks
	// for no longer than the interval from now.
	l.Record(OpProbe, now.Add(24*time.Hour))
	if w := l.Wait(OpProbe); w != ProbeInterval {
		t.Fatalf("after a future record, Wait = %v", w)
	}
}

func TestBackoffFullJitter(t *testing.T) {
	b := backoff{}
	for i := range 20 {
		ceil := min(backoffBase<<i, backoffMax)
		d := b.next()
		if d <= 0 || d > ceil {
			t.Fatalf("attempt %d waited %v, want in (0, %v]", i, d, ceil)
		}
	}
	// After many attempts the ceiling stays at 5 minutes; with full
	// jitter the waits spread below it.
	var lo, hi time.Duration = math.MaxInt64, 0
	for range 200 {
		d := b.next()
		lo, hi = min(lo, d), max(hi, d)
	}
	if hi > backoffMax || lo > backoffMax/2 {
		t.Fatalf("waits ranged %v..%v", lo, hi)
	}
}

func TestNormalizeServer(t *testing.T) {
	ok := map[string]string{
		"https://AP.example.edu/":       "https://ap.example.edu",
		"ap.example.edu":                "https://ap.example.edu",
		"https://ap.example.edu/api/":   "https://ap.example.edu/api",
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080",
		"http://localhost:1/":           "http://localhost:1",
		"https://ap.example.edu:8443/x": "https://ap.example.edu:8443/x",
	}
	for in, want := range ok {
		if got, err := NormalizeServer(in); err != nil || got != want {
			t.Errorf("NormalizeServer(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "http://ap.example.edu", "https://user@ap.example.edu", "https://ap.example.edu/?x=1", "ftp://ap.example.edu"} {
		if got, err := NormalizeServer(in); err == nil {
			t.Errorf("NormalizeServer(%q) = %q, want an error", in, got)
		}
	}
}
