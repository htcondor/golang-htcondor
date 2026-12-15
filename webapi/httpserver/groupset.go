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
	"slices"
	"strings"
	"sync/atomic"

	"github.com/htcondor/golang-htcondor/webapi/siteapps"
)

// groupSet is an authorization group list that a reconfigure can replace
// while requests are reading it.
//
// Every one of these is consulted on a hot path -- each login, each admin
// page, each superuser action -- and SIGHUP rewrites them from another
// goroutine. The value is therefore swapped as a whole through an atomic
// pointer rather than mutated in place: a reader sees either the old list
// or the new one, never a half-updated one, and pays no lock on the read.
type groupSet struct {
	v atomic.Pointer[[]string]
}

// parseGroupList splits a configured group list.
//
// Commas separate, surrounding whitespace is trimmed, and a value
// beginning with "[" is a JSON array of strings -- the form that can
// spell a directory group name holding a comma. The rule itself lives
// in siteapps.ParseGroupList so that the gates in this package and the
// site-app policies cannot come to read a list differently.
func parseGroupList(raw string) []string {
	return siteapps.ParseGroupList(raw)
}

// newGroupSet builds a set from a configured list.
func newGroupSet(raw string) *groupSet {
	g := &groupSet{}
	g.set(raw)
	return g
}

// set replaces the list. Safe to call while requests are reading.
func (g *groupSet) set(raw string) {
	groups := parseGroupList(raw)
	g.v.Store(&groups)
}

// list returns the configured groups.
func (g *groupSet) list() []string {
	if g == nil {
		return nil
	}
	p := g.v.Load()
	if p == nil {
		return nil
	}
	return *p
}

// configured reports whether any group is required at all.
func (g *groupSet) configured() bool { return len(g.list()) > 0 }

// groupListMatches reports whether held names any group in required.
//
// Membership is compared case-insensitively, as it was when each of these
// settings was a single group -- Unix group names and directory-sourced
// ones do not reliably agree on case.
//
// A free function because principalSet asks the same question of a list it
// has already read, and two copies of this loop are two places for the
// case rule to drift apart.
//
// A required entry in the access: namespace never matches here: it names a
// database access group, which only principalSet.allowsWithAccess checks,
// against the database's own set (access_groups.go). So a site group named
// access:<x> matches no setting.
func groupListMatches(required, held []string) bool {
	for _, r := range required {
		if isAccessGroupName(r) {
			continue
		}
		for _, u := range held {
			if strings.EqualFold(u, r) {
				return true
			}
		}
	}
	return false
}

// everyoneOrMember is the gate a per-thing GROUPS setting draws -- an
// HTCondor-CE's, an interactive profile's: "*" lets every signed-in
// caller through, and otherwise only a caller whose groups could be
// read and hold one of required. A list naming nothing lets nobody
// through.
func everyoneOrMember(required, held []string, answered bool) bool {
	if slices.Contains(required, jobIDTokenEveryone) {
		return true
	}
	return answered && groupListMatches(required, held)
}

// allows reports whether the user holds ANY of the required groups.
//
// An unconfigured set allows everyone: these knobs are opt-in, and an
// empty one has always meant "no group requirement" rather than "nobody".
func (g *groupSet) allows(userGroups []string) bool {
	required := g.list()
	if len(required) == 0 {
		return true
	}
	return groupListMatches(required, userGroups)
}

// grants reports whether the user holds one of the configured groups, with
// an EMPTY list granting nothing -- the opposite of allows. For privileges
// where "unset" must mean "nobody". The list is read once, so a reconfigure
// in between cannot make the two halves of the decision disagree.
func (g *groupSet) grants(userGroups []string) bool {
	return groupListMatches(g.list(), userGroups)
}

// String renders the list for logs and operator-facing messages.
func (g *groupSet) String() string { return strings.Join(g.list(), ", ") }
