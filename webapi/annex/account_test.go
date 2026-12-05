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

package annex

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func accountLookup() AccountLookup {
	return AccountLookup{ //nolint:gosec // G101: a credd service name, not a credential
		ClusterID: ClusterID(KindTapis, "stampede3"), Title: "Stampede3", TapisTenant: "https://tacc.tapis.io",
		CreddService: "webapi-site-tacc", TapisFrom: "stampede3-tapis",
	}
}

// The lookup job is a Tapis FORK job with the glidein's Tapis
// attributes, the marker and its cluster, kept in the queue once it
// finishes and only then.
func TestAccountLookupJobAd(t *testing.T) {
	a := accountLookup()
	a.TapisSetupRoot = "/scratch/01234/alice"
	submit, err := a.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ads := procAds(t, submit)
	if len(ads) != 1 {
		t.Fatalf("%d procs, want 1", len(ads))
	}
	ad := ads[0]
	for name, want := range map[string]string{ //nolint:gosec // G101: names of attributes, not credentials
		"GridResource": "batch tapis", "remote_TapisJobType": "FORK", "remote_TapisBaseUrl": "https://tacc.tapis.io",
		"remote_TapisCreddService": "webapi-site-tacc", "remote_TapisSetupFrom": "stampede3-tapis",
		"remote_TapisSetupRoot": "/scratch/01234/alice", "SiteAnnexCluster": "tapis:stampede3",
		"Out": AccountOutputFile,
	} {
		if got := str(t, ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if mine, _ := ad.EvaluateAttrBool(AccountMarker); !mine {
		t.Errorf("no %s", AccountMarker)
	}
	if _, ok := ad.Lookup("LeaveJobInQueue"); !ok {
		t.Fatal("no LeaveJobInQueue")
	}
	for status, want := range map[int64]bool{4: true, 3: false, 5: false} {
		ad.InsertAttr("JobStatus", status)
		if got, _ := ad.EvaluateAttrBool("LeaveJobInQueue"); got != want {
			t.Errorf("LeaveJobInQueue with JobStatus %d = %v, want %v", status, got, want)
		}
	}

	a.TapisSetupRoot = ""
	submit, _ = a.SubmitFile()
	if _, ok := procAds(t, submit)[0].Lookup("remote_TapisSetupRoot"); ok {
		t.Error("a lookup without a $SCRATCH names one")
	}
}

func TestAccountLookupRefusesBadValues(t *testing.T) {
	for name, mutate := range map[string]func(*AccountLookup){
		"agent cluster":      func(a *AccountLookup) { a.ClusterID = "agent:anvil" },
		"quote in scratch":   func(a *AccountLookup) { a.TapisSetupRoot = `/scratch/"x` },
		"relative scratch":   func(a *AccountLookup) { a.TapisSetupRoot = "scratch/alice" },
		"newline in scratch": func(a *AccountLookup) { a.TapisSetupRoot = "/scratch\nqueue 9" },
		"bad system":         func(a *AccountLookup) { a.TapisFrom = "stampede3 tapis" },
		"bad tenant":         func(a *AccountLookup) { a.TapisTenant = "http://tacc.tapis.io" },
	} {
		a := accountLookup()
		mutate(&a)
		if s, err := a.SubmitFile(); err == nil {
			t.Errorf("%s: accepted:\n%s", name, s)
		}
	}
}

// A glidein's $SCRATCH goes into its Tapis attributes, and only a TACC
// glidein may have one.
func TestGlideinSetupRoot(t *testing.T) {
	l := tapisLaunch()
	l.TapisSetupRoot = "/scratch/09876/alice"
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	if got := str(t, procAds(t, submit)[0], "remote_TapisSetupRoot"); got != l.TapisSetupRoot {
		t.Errorf("remote_TapisSetupRoot = %q", got)
	}
	for name, mutate := range map[string]func(*Launch){
		"agent with scratch": func(l *Launch) { *l = agentLaunch(); l.TapisSetupRoot = "/scratch/alice" },
		"macro in scratch":   func(l *Launch) { l.TapisSetupRoot = "/scratch/$(Owner)" },
	} {
		l := tapisLaunch()
		mutate(&l)
		if s, err := l.SubmitFile(); err == nil {
			t.Errorf("%s: accepted:\n%s", name, s)
		}
	}
}

func TestParseAccount(t *testing.T) {
	for _, c := range []struct {
		name string
		text string
		want Account
	}{
		{
			name: "taccinfo",
			text: "scratch=/scratch/01234/alice/\r\nallocation=TG-ABC123456|1234.5|2027-06-30\n" +
				"allocation=CDA24001|0|2026-12-31\nallocation=TG-ABC123456|1|2027-01-01\nnoise\n",
			want: Account{Scratch: "/scratch/01234/alice", Allocations: []Allocation{
				{Name: "TG-ABC123456", SUs: "1234.5", Expires: "2027-06-30"},
				{Name: "CDA24001", SUs: "0", Expires: "2026-12-31"},
			}},
		},
		{
			name: "slurm only",
			text: "scratch=\nallocation=tg-abc123456||\nallocation=cda24001||\n",
			want: Account{SlurmAccounts: []string{"tg-abc123456", "cda24001"}},
		},
		{
			name: "bad shapes",
			text: "scratch=/scratch/$(x)\nallocation=a b|1|2\nallocation=ok|<script>|2027-01-01\nallocation=short|1\n",
			want: Account{Allocations: []Allocation{{Name: "ok", Expires: "2027-01-01"}}},
		},
	} {
		if got := ParseAccount(c.text); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Output written to fill the listing keeps at most AccountMax of each,
// and nothing it keeps holds on to the text it came from.
func TestParseAccountIsBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(strings.Repeat("x", 64<<10) + "\nscratch=/scratch/1/alice\n")
	for i := 0; i < 2*AccountMax; i++ {
		fmt.Fprintf(&b, "allocation=A%d|1|2027-01-01\nallocation=s%d||\n", i, i)
	}
	text := b.String()
	got := ParseAccount(text)
	if len(got.Allocations) != AccountMax || got.SlurmAccounts != nil {
		t.Errorf("%d allocations and %d Slurm accounts kept", len(got.Allocations), len(got.SlurmAccounts))
	}
	slurm := ParseAccount(strings.ReplaceAll(text, "|1|2027-01-01", "||"))
	if len(slurm.SlurmAccounts) != AccountMax {
		t.Errorf("%d Slurm accounts kept, want %d", len(slurm.SlurmAccounts), AccountMax)
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(text))) //nolint:gosec // checks the kept strings do not alias text
	inText := func(s string) bool {
		p := uintptr(unsafe.Pointer(unsafe.StringData(s))) //nolint:gosec // as above
		return p >= start && p < start+uintptr(len(text))
	}
	a := got.Allocations[0]
	for _, s := range []string{got.Scratch, a.Name, a.SUs, a.Expires, slurm.SlurmAccounts[0]} {
		if inText(s) {
			t.Errorf("%q points into the lookup's output", s)
		}
	}
}

func TestValidScratch(t *testing.T) {
	for p, want := range map[string]bool{
		"": true, "/scratch/01234/alice": true, "/a": true,
		"/": false, "//": false, "/scratch//alice": false, "/scratch/../etc": false, "/..": false, "/./x": false,
		"scratch/alice": false, "/scratch/$(Owner)": false,
	} {
		if got := ValidScratch(p); got != want {
			t.Errorf("ValidScratch(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestAccountScriptIsTheSiteAppsProbe(t *testing.T) {
	for _, want := range []string{"scratch=${SCRATCH:-}", "allocation=", "taccinfo", "sacctmgr", "exit 0"} {
		if !bytes.Contains(AccountScript, []byte(want)) {
			t.Errorf("the account script has no %q", want)
		}
	}
	if !strings.HasPrefix(string(AccountScript), "#!/bin/sh\n") {
		t.Error("the account script is not a shell script")
	}
}
