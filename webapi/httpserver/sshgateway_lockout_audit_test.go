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

package httpserver

import (
	"net"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"
)

func TestSSHGatewayLockoutsAreJournaled(t *testing.T) {
	h := &Handler{}
	rec := &fakeAuditRecorder{}
	h.SetAuditRecorder(rec)
	bans, err := h.sshGatewayBanlist()
	if err != nil {
		t.Fatal(err)
	}
	a := &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 4000}

	bans.Ban(a, "attempted password authentication")
	if ok, _ := bans.Allow(a); ok {
		t.Fatal("the source was not locked out")
	}
	bans.Succeed(a)

	start := rec.one(t, audit.AppSSHGatewayLockoutStart)
	end := rec.one(t, audit.AppSSHGatewayLockoutEnd)
	for _, e := range []audit.AppEvent{start, end} {
		checkEvent(t, e, "enforced", "", "", "192.0.2.7/32")
		if e.Peer != "192.0.2.7" || e.Reason != "host" {
			t.Errorf("%s: Peer %q, Reason %q; want 192.0.2.7, host", e.Type, e.Peer, e.Reason)
		}
		if e.Details["Failure"] != "attempted password authentication" || e.Details["Strike"] != 1 {
			t.Errorf("%s: Details = %v", e.Type, e.Details)
		}
	}
	if _, ok := start.Details["Cause"]; ok {
		t.Errorf("start carries a Cause: %v", start.Details)
	}
	if end.Details["Cause"] != "login_succeeded" || end.Details["Refused"] != uint64(1) {
		t.Errorf("end Details = %v, want Cause login_succeeded, Refused 1", end.Details)
	}
	// The journal writes Details as ClassAd values; a Go type it cannot
	// convert would be dropped from the record.
	line := audit.AppEventAd(end).String()
	for _, want := range []string{"Refused = 1", "Strike = 1", "Duration = 0", "Until = "} {
		if !strings.Contains(line, want) {
			t.Errorf("journal line lacks %q: %s", want, line)
		}
	}
	if end.Time.Before(start.Time) {
		t.Errorf("end at %s precedes start at %s", end.Time, start.Time)
	}
}
