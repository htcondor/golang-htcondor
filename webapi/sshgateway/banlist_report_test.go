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

package sshgateway

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// lockoutLog collects what a Banlist reports.
type lockoutLog struct {
	mu  sync.Mutex
	got []Lockout
}

func (l *lockoutLog) add(r Lockout) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.got = append(l.got, r)
}

func (l *lockoutLog) all() []Lockout {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Lockout(nil), l.got...)
}

// reportingBanlist is testBanlist with its reports going to the
// returned log. The hook calls Stats, which takes the Banlist's lock,
// so a report delivered with the lock held deadlocks the test.
func reportingBanlist(clock *fakeClock, opts ...func(*BanlistOptions)) (*Banlist, *lockoutLog) {
	log := &lockoutLog{}
	o := BanlistOptions{
		HostThreshold: 4,
		NetThreshold:  10,
		Window:        10 * time.Minute,
		BanTime:       15 * time.Minute,
		MaxBanTime:    2 * time.Hour,
		MaxTracked:    64,
		Now:           clock.Now,
	}
	for _, f := range opts {
		f(&o)
	}
	var b *Banlist
	o.OnLockout = func(r Lockout) {
		_ = b.Stats()
		log.add(r)
	}
	b = NewBanlist(o)
	return b, log
}

func TestALockoutIsReportedWhenItStartsAndWhenItExpires(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock)
	a := addr(t, "192.0.2.7:4000")
	start := clock.Now()

	for range 4 {
		b.Fail(a, 1, "login was not completed")
	}
	got := log.all()
	if len(got) != 1 {
		t.Fatalf("%d reports after the lockout started, want 1: %+v", len(got), got)
	}
	want := Lockout{
		Source: netip.MustParsePrefix("192.0.2.7/32"),
		Addr:   netip.MustParseAddr("192.0.2.7"),
		Start:  start,
		Until:  start.Add(15 * time.Minute),
		Strike: 1,
		Reason: "login was not completed",
	}
	if got[0] != want {
		t.Errorf("start report = %+v, want %+v", got[0], want)
	}

	mustRefuse(t, b, a)
	mustRefuse(t, b, a)
	clock.advance(10 * time.Minute)
	b.sweep()
	if n := len(log.all()); n != 1 {
		t.Fatalf("%d reports before the lockout expired, want 1", n)
	}

	clock.advance(6 * time.Minute)
	b.sweep()
	b.sweep()
	got = log.all()
	if len(got) != 2 {
		t.Fatalf("%d reports after the lockout expired, want 2: %+v", len(got), got)
	}
	end := want
	end.Ended = true
	end.End = want.Until
	end.Cause = LockoutExpired
	end.Refused = 2
	if got[1] != end {
		t.Errorf("end report = %+v, want %+v", got[1], end)
	}
}

func TestANetworkLockoutNamesTheAddressThatTrippedIt(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock)

	// Three failures from each of three hosts stay under the host
	// threshold; the tenth, from the fourth host, trips the network.
	for i := 1; i <= 3; i++ {
		for range 3 {
			b.Fail(addr(t, netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}).String()+":22"), 1, "x")
		}
	}
	b.Fail(addr(t, "198.51.100.9:22"), 1, "x")

	got := log.all()
	if len(got) != 1 {
		t.Fatalf("%d reports, want 1: %+v", len(got), got)
	}
	if !got[0].Network || got[0].Source != netip.MustParsePrefix("198.51.100.0/24") ||
		got[0].Addr != netip.MustParseAddr("198.51.100.9") {
		t.Errorf("report = %+v, want the /24, tripped by .9", got[0])
	}
}

func TestASuccessfulLoginEndsAHostLockoutEarly(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock)
	a := addr(t, "192.0.2.7:4000")

	b.Ban(a, "attempted password authentication")
	clock.advance(time.Minute)
	b.Succeed(a)

	got := log.all()
	if len(got) != 2 {
		t.Fatalf("%d reports, want 2: %+v", len(got), got)
	}
	if !got[1].Ended || got[1].Cause != LockoutLoginSucceeded || !got[1].End.Equal(clock.Now()) {
		t.Errorf("end report = %+v, want login_succeeded now", got[1])
	}
	b.sweep()
	if n := len(log.all()); n != 2 {
		t.Errorf("%d reports after a sweep, want 2: the end was reported twice", n)
	}
}

func TestAnUnsweptLockoutEndsBeforeTheNextStarts(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock)
	a := addr(t, "192.0.2.7:4000")

	b.Ban(a, "first")
	first := log.all()[0]
	clock.advance(20 * time.Minute)
	b.Ban(a, "second")

	got := log.all()
	if len(got) != 3 {
		t.Fatalf("%d reports, want start, end, start: %+v", len(got), got)
	}
	if !got[1].Ended || got[1].Reason != "first" || !got[1].End.Equal(first.Until) {
		t.Errorf("second report = %+v, want the first lockout's expiry", got[1])
	}
	if got[2].Ended || got[2].Reason != "second" || got[2].Strike != 2 {
		t.Errorf("third report = %+v, want the second lockout's start", got[2])
	}
}

func TestEvictingAnExpiredLockoutReportsItsEnd(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock, func(o *BanlistOptions) { o.MaxTracked = 1 })

	b.Ban(addr(t, "192.0.2.7:4000"), "x")
	clock.advance(time.Hour)
	b.Fail(addr(t, "203.0.113.5:4000"), 1, "y")

	got := log.all()
	if len(got) != 2 || !got[1].Ended || got[1].Cause != LockoutExpired ||
		got[1].Source != netip.MustParsePrefix("192.0.2.7/32") {
		t.Fatalf("reports = %+v, want the evicted lockout's end", got)
	}
}

func TestStoppingEndsEveryOpenLockout(t *testing.T) {
	clock := newClock()
	b, log := reportingBanlist(clock)

	b.Ban(addr(t, "192.0.2.7:4000"), "expires")
	clock.advance(20 * time.Minute)
	b.Ban(addr(t, "203.0.113.5:4000"), "in force")
	clock.advance(time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.Run(ctx)

	ends := map[string]Lockout{}
	for _, r := range log.all() {
		if r.Ended {
			ends[r.Reason] = r
		}
	}
	if len(ends) != 2 {
		t.Fatalf("ends = %+v, want one for each lockout", ends)
	}
	if r := ends["expires"]; r.Cause != LockoutExpired || !r.End.Equal(r.Until) {
		t.Errorf("expired lockout's end = %+v, want expired at Until", r)
	}
	if r := ends["in force"]; r.Cause != LockoutStopped || !r.End.Equal(clock.Now()) {
		t.Errorf("live lockout's end = %+v, want stopped now", r)
	}
}
