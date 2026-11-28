package httpserver

import "testing"

// Administering the server and reading everybody's jobs are separate
// grants -- once the deployment says so.
//
// HTTP_API_WEBUI_ADMIN_GROUP used to carry both unconditionally, so an
// operator who added somebody to the admin group to let them reach the
// API-keys page also handed them every user's jobs, to read and to
// change. The setting's name says nothing about that, and the group is
// normally named for the first thing.
//
// The two halves are pinned together on purpose. The split is only
// correct if the compatibility path still works: a deployment that has
// never configured the anyuser settings must keep the behaviour it has
// today, or upgrading silently takes access away from its
// administrators.
func TestAdminGroupCarriesCrossUserOnlyUntilAnyUserIsNamed(t *testing.T) {
	const admin, other = "web-admins", "job-readers"

	for _, tc := range []struct {
		name                 string
		readGroups           string
		writeGroups          string
		groups               []string
		wantRead, wantMutate bool
	}{
		// The compatibility path: neither anyuser pair configured, so
		// the admin group carries both tiers exactly as before.
		{"legacy admin reads and writes", "", "", []string{admin}, true, true},
		{"legacy non-admin gets neither", "", "", []string{other}, false, false},

		// Naming either pair ends it. The admin group now gates the
		// admin pages and nothing here.
		// The admin group is NOT the read group here: being an admin
		// stops meaning anything about other people's jobs.
		{"split: admin alone sees nothing", other, "", []string{admin}, false, false},
		{"split: read group reads", other, "", []string{other}, true, false},
		{"split: write group writes", "", other, []string{other}, false, true},
		{"split: read does not imply write", other, "", []string{other}, true, false},
		{"split: write does not imply read", "", other, []string{other}, false, true},

		// Configuring only the write pair still ends the compatibility
		// path for BOTH tiers: one switch, not two.
		{"write-only config ends admin read too", "", other, []string{admin}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{
				webuiAdminGroups: newGroupSet(admin),
				anyUserRead:      newPrincipalSet(tc.readGroups, ""),
				anyUserWrite:     newPrincipalSet(tc.writeGroups, ""),
			}
			if got := h.allowsCrossUser("someone", tc.groups, jobScopeRead); got != tc.wantRead {
				t.Errorf("read = %v, want %v", got, tc.wantRead)
			}
			if got := h.allowsCrossUser("someone", tc.groups, jobScopeMutate); got != tc.wantMutate {
				t.Errorf("mutate = %v, want %v", got, tc.wantMutate)
			}
		})
	}
}

// A named USER passes without being in any group, which is the half of
// the anyuser settings the admin group could never express: there was
// no way to say "this one person" without inventing a group for them.
func TestCrossUserNamesAUserDirectly(t *testing.T) {
	h := &Handler{
		webuiAdminGroups: newGroupSet("web-admins"),
		anyUserRead:      newPrincipalSet("", "alice@example.org"),
		anyUserWrite:     newPrincipalSet("", ""),
	}
	if !h.allowsCrossUser("alice@example.org", nil, jobScopeRead) {
		t.Error("a named user was refused the read tier")
	}
	if h.allowsCrossUser("bob@example.org", nil, jobScopeRead) {
		t.Error("an unnamed user was allowed the read tier")
	}
	// The write pair is unconfigured, but the read pair being set has
	// already ended the compatibility path, so an admin gets nothing.
	if h.allowsCrossUser("someone", []string{"web-admins"}, jobScopeMutate) {
		t.Error("the admin group still carried the mutate tier")
	}
}
