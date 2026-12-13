package scim

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Multi-AP: one htcondor-api fronting a set of access points. A user is a
// record on each member's schedd; one push reaches every member.
//
//   - Reads ask every member, each mirror-first. active is true when the
//     user is enabled on any member that answered; the extension's aps lists
//     each member's state.
//   - Writes go to every member in parallel. A write succeeds when every
//     member applied it; otherwise the answer is 503 naming the members
//     that failed, and those that applied it keep it. Every write sets a
//     state, so a retry converges. A member without the record gets it
//     created by a PUT or PATCH.
//   - A list's filter is evaluated on the merged representation, since a
//     user's active is the members' combined answer; a constraint selects
//     the users it matches on any member.
//
// Groups are not served in multi-AP mode yet.

// maxMembers bounds how many members one request consults, and
// memberConcurrency how many at once, as the revocation oracle does.
const (
	maxMembers        = 64
	memberConcurrency = 8
)

// Member is one access point of the set.
type Member struct {
	// Name is the schedd's Name.
	Name    string
	Records Records
	// Mirror is the member's htcondordb mirror, or nil. htcondor-api gives
	// members none: multi-AP reads go to each schedd, and constraint=
	// answers 503.
	Mirror Mirror
	// Unavailable, when set, says why the member cannot be reached now
	// (absent from the collector, untrusted, no address). Reads leave it
	// out; a write is not reported as a success while one is.
	Unavailable string
}

// MultiAPConfig configures a MultiAPDirectory.
type MultiAPConfig struct {
	// Members returns the current set, every member, with Unavailable set
	// on those that cannot be reached.
	Members func() []Member
	Domain  string
	// MaxStaleness and Now are as for APDirectoryConfig.
	MaxStaleness time.Duration
	Now          func() time.Time
	// Placement, the placementd this server is configured with, supplies
	// a user's groups and gets the account a POST creates.
	Placement    Placement
	GroupsServed func(ctx context.Context) bool
	AsDaemon     func(ctx context.Context, purpose string) context.Context
}

// MultiAPDirectory is the directory of an AP set.
type MultiAPDirectory struct {
	cfg MultiAPConfig
	// placement answers for users' groups and accounts, over no records.
	placement *APDirectory

	mu      sync.Mutex
	members map[string]*APDirectory
}

var _ Directory = (*MultiAPDirectory)(nil)

// NewMultiAPDirectory returns the directory of an AP set.
func NewMultiAPDirectory(cfg MultiAPConfig) *MultiAPDirectory {
	return &MultiAPDirectory{
		cfg: cfg,
		placement: NewAPDirectory(APDirectoryConfig{
			Domain: cfg.Domain, Placement: cfg.Placement, GroupsServed: cfg.GroupsServed, AsDaemon: cfg.AsDaemon,
		}),
		members: map[string]*APDirectory{},
	}
}

// memberDirs returns a directory per reachable member, kept between
// requests so each member's mirror heartbeat is judged over time, and the
// members that cannot be reached with why. More members than maxMembers is
// an error rather than a silent cut.
func (d *MultiAPDirectory) memberDirs() ([]namedDir, map[string]string, error) {
	ms := d.cfg.Members()
	if len(ms) > maxMembers {
		return nil, nil, errorf(http.StatusInternalServerError, "",
			"the AP set has %d members, more than the %d SCIM addresses", len(ms), maxMembers)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]namedDir, 0, len(ms))
	missing := map[string]string{}
	seen := map[string]bool{}
	for _, m := range ms {
		if m.Unavailable != "" || m.Records == nil {
			why := m.Unavailable
			if why == "" {
				why = "no schedd"
			}
			missing[m.Name] = why
			continue
		}
		seen[m.Name] = true
		dir := d.members[m.Name]
		if dir == nil || dir.b.records != m.Records || dir.b.mirror != m.Mirror {
			dir = NewAPDirectory(APDirectoryConfig{
				Records: m.Records, Mirror: m.Mirror, Domain: d.cfg.Domain,
				MaxStaleness: d.cfg.MaxStaleness, Now: d.cfg.Now, AsDaemon: d.cfg.AsDaemon,
			})
			d.members[m.Name] = dir
		}
		out = append(out, namedDir{name: m.Name, dir: dir})
	}
	for name := range d.members {
		if !seen[name] {
			delete(d.members, name)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, missing, nil
}

type namedDir struct {
	name string
	dir  *APDirectory
}

// fanOut runs f on every member, at most memberConcurrency at once, and
// returns each member's error (nil for success) by name.
func fanOut(dirs []namedDir, f func(namedDir) error) map[string]error {
	var mu sync.Mutex
	out := make(map[string]error, len(dirs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, memberConcurrency)
	for _, nd := range dirs {
		wg.Add(1)
		go func(nd namedDir) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			err := f(nd)
			mu.Lock()
			out[nd.name] = err
			mu.Unlock()
		}(nd)
	}
	wg.Wait()
	return out
}

func isNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// GroupsServed implements Directory: not in multi-AP mode yet.
func (d *MultiAPDirectory) GroupsServed(context.Context) bool { return false }

// Domain implements Directory.
func (d *MultiAPDirectory) Domain() string { return d.cfg.Domain }

// mergeUsers combines each member's record of one user.
func mergeUsers(id string, per map[string]*User) *User {
	names := make([]string, 0, len(per))
	for n := range per {
		names = append(names, n)
	}
	sort.Strings(names)
	u := &User{ID: id, APs: []APState{}}
	for _, n := range names {
		m := per[n]
		u.APs = append(u.APs, APState{Name: n, Active: m.Active, DisableReason: m.DisableReason})
		if m.Active {
			u.Active = true
		}
		if u.ExternalID == "" {
			u.ExternalID = m.ExternalID
		}
	}
	if !u.Active {
		for _, n := range names {
			if r := per[n].DisableReason; r != "" {
				u.DisableReason = r
				break
			}
		}
	}
	return u
}

func (d *MultiAPDirectory) withGroups(ctx context.Context, users []*User, ids []string) error {
	if !d.placement.GroupsServed(ctx) || len(users) == 0 {
		return nil
	}
	groups, err := d.placement.accountProjects(ctx, ids)
	if err != nil {
		return err
	}
	for _, u := range users {
		u.GroupsServed = true
		u.Groups = groups[u.ID]
	}
	return nil
}

// GetUser implements Directory.
func (d *MultiAPDirectory) GetUser(ctx context.Context, id string, opt ReadOptions) (*User, ReadInfo, error) {
	dirs, _, err := d.memberDirs()
	if err != nil {
		return nil, ReadInfo{}, err
	}
	var mu sync.Mutex
	per := map[string]*User{}
	var info ReadInfo
	errs := fanOut(dirs, func(nd namedDir) error {
		u, i, err := nd.dir.GetUser(ctx, id, opt)
		if err != nil {
			return err
		}
		mu.Lock()
		per[nd.name] = u
		mergeInfo(&info, i)
		mu.Unlock()
		return nil
	})
	answered := 0
	for _, err := range errs {
		if err == nil || isNotFound(err) {
			answered++
		}
	}
	if answered == 0 && len(dirs) > 0 {
		return nil, info, errUnavailable("no access point answered: %s", failedMembers(errs))
	}
	if len(per) == 0 {
		return nil, info, errNotFound("User", id)
	}
	u := mergeUsers(id, per)
	if err := d.withGroups(ctx, []*User{u}, []string{id}); err != nil {
		return nil, info, err
	}
	return u, info, nil
}

func mergeInfo(r *ReadInfo, o ReadInfo) {
	if o.FromMirror {
		r.FromMirror = true
		if o.Age > r.Age {
			r.Age = o.Age
		}
	}
	r.Stale = r.Stale || o.Stale
}

func failedMembers(errs map[string]error) string {
	var parts []string
	for name, err := range errs {
		if err != nil && !isNotFound(err) {
			parts = append(parts, name+": "+err.Error())
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// ListUsers implements Directory.
func (d *MultiAPDirectory) ListUsers(ctx context.Context, q Query, opt ReadOptions) ([]*User, ReadInfo, error) {
	dirs, _, err := d.memberDirs()
	if err != nil {
		return nil, ReadInfo{}, err
	}
	var mu sync.Mutex
	per := map[string]map[string]*User{}
	var info ReadInfo
	errs := fanOut(dirs, func(nd namedDir) error {
		us, i, err := nd.dir.ListUsers(ctx, Query{}, opt)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		mergeInfo(&info, i)
		for _, u := range us {
			if per[u.ID] == nil {
				per[u.ID] = map[string]*User{}
			}
			per[u.ID][nd.name] = u
		}
		return nil
	})
	if len(dirs) > 0 && countFailed(errs) == len(errs) {
		return nil, info, errUnavailable("no access point answered: %s", failedMembers(errs))
	}
	var allow map[string]bool
	if q.Constraint != "" {
		allow = map[string]bool{}
		cerrs := fanOut(dirs, func(nd namedDir) error {
			us, i, err := nd.dir.ListUsers(ctx, Query{Constraint: q.Constraint}, opt)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			mergeInfo(&info, i)
			for _, u := range us {
				allow[u.ID] = true
			}
			return nil
		})
		if countFailed(cerrs) == len(cerrs) && len(cerrs) > 0 {
			return nil, info, errUnavailable("no access point's mirror answered the constraint: %s", failedMembers(cerrs))
		}
	}
	var out []*User
	for id, m := range per {
		if allow != nil && !allow[id] {
			continue
		}
		out = append(out, mergeUsers(id, m))
	}
	if err := d.withGroups(ctx, out, nil); err != nil {
		return nil, info, err
	}
	if q.filter != nil {
		kept := out[:0]
		for _, u := range out {
			if matchJSON(q.filter, userRepresentation(u), SchemaUserExtension) {
				kept = append(kept, u)
			}
		}
		out = kept
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, info, nil
}

func countFailed(errs map[string]error) int {
	n := 0
	for _, err := range errs {
		if err != nil && !isNotFound(err) {
			n++
		}
	}
	return n
}

// writeAll runs a write on every reachable member and folds the outcome:
// success only when every member of the set applied it. Members that failed
// or could not be reached are named in a 503; the others keep the write, and
// since every write sets a state, repeating it once they are back converges.
func (d *MultiAPDirectory) writeAll(f func(namedDir) error) (WriteResult, error) {
	dirs, missing, err := d.memberDirs()
	if err != nil {
		return WriteResult{}, err
	}
	if len(dirs) == 0 && len(missing) == 0 {
		return WriteResult{}, errUnavailable("no access point is configured")
	}
	errs := fanOut(dirs, f)
	res := WriteResult{Members: map[string]string{}}
	var failed []string
	for name, err := range errs {
		if err != nil {
			res.Members[name] = err.Error()
			failed = append(failed, name+" ("+err.Error()+")")
		} else {
			res.Members[name] = "ok"
		}
	}
	for name, why := range missing {
		res.Members[name] = "not reached: " + why
		failed = append(failed, name+" (not reached: "+why+")")
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		return res, errUnavailable("the write did not reach every access point: %s; the others applied it, and repeating the request once they are back converges",
			strings.Join(failed, "; "))
	}
	return res, nil
}

// CreateUser implements Directory.
func (d *MultiAPDirectory) CreateUser(ctx context.Context, w UserWrite) (WriteResult, error) {
	if _, _, err := d.GetUser(ctx, w.ID, ReadOptions{Authoritative: true}); err == nil {
		return WriteResult{}, errorf(http.StatusConflict, ScimTypeUniqueness, "user %q already exists", w.ID)
	} else if !isNotFound(err) {
		return WriteResult{}, err
	}
	var mu sync.Mutex
	retaken := false
	res, err := d.writeAll(func(nd namedDir) error {
		r, err := nd.dir.CreateUser(ctx, w)
		var se *Error
		if errors.As(err, &se) && se.ScimType == ScimTypeUniqueness {
			// Created there since the check: set its state instead.
			cur, _, gerr := nd.dir.GetUser(ctx, w.ID, ReadOptions{Authoritative: true})
			if gerr != nil {
				return gerr
			}
			_, err = nd.dir.UpdateUser(ctx, cur, w)
		}
		if r.Retaken {
			mu.Lock()
			retaken = true
			mu.Unlock()
		}
		return err
	})
	res.Retaken = retaken
	if err != nil {
		return res, err
	}
	if d.placement.GroupsServed(ctx) {
		if err := d.placement.ensureAccount(ctx, w.ID); err != nil {
			return res, err
		}
	}
	return res, nil
}

// UpdateUser implements Directory: each member is moved from its own state,
// and a member without the record gets one.
func (d *MultiAPDirectory) UpdateUser(ctx context.Context, _ *User, w UserWrite) (WriteResult, error) {
	return d.writeAll(func(nd namedDir) error {
		cur, _, err := nd.dir.GetUser(ctx, w.ID, ReadOptions{Authoritative: true})
		if isNotFound(err) {
			_, err = nd.dir.CreateUser(ctx, w)
			return err
		}
		if err != nil {
			return err
		}
		_, err = nd.dir.UpdateUser(ctx, cur, w)
		return err
	})
}

// DeleteUser implements Directory.
func (d *MultiAPDirectory) DeleteUser(ctx context.Context, cur *User, reason string) (WriteResult, error) {
	return d.writeAll(func(nd namedDir) error {
		mc, _, err := nd.dir.GetUser(ctx, cur.ID, ReadOptions{Authoritative: true})
		if isNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = nd.dir.DeleteUser(ctx, mc, reason)
		return err
	})
}

var errNoGroupsMultiAP = errorf(http.StatusNotFound, "", "Groups are not served in multi-AP mode")

// GetGroup implements Directory.
func (d *MultiAPDirectory) GetGroup(context.Context, string, ReadOptions) (*Group, ReadInfo, error) {
	return nil, ReadInfo{}, errNoGroupsMultiAP
}

// ListGroups implements Directory.
func (d *MultiAPDirectory) ListGroups(context.Context, Query, ReadOptions) ([]*Group, ReadInfo, error) {
	return nil, ReadInfo{}, errNoGroupsMultiAP
}

// CreateGroup implements Directory.
func (d *MultiAPDirectory) CreateGroup(context.Context, GroupWrite) (WriteResult, error) {
	return WriteResult{}, errNoGroupsMultiAP
}

// UpdateGroup implements Directory.
func (d *MultiAPDirectory) UpdateGroup(context.Context, *Group, GroupWrite, bool) (WriteResult, error) {
	return WriteResult{}, errNoGroupsMultiAP
}

// DeleteGroup implements Directory.
func (d *MultiAPDirectory) DeleteGroup(context.Context, *Group, bool) (WriteResult, error) {
	return WriteResult{}, errNoGroupsMultiAP
}
