package scim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
)

// fakeSchedd keeps owner and project records in memory and applies the
// record commands the way the schedd's command_act_on_user_ads does.
type fakeSchedd struct {
	mu       sync.Mutex
	owners   map[string]*classad.ClassAd // by User
	projects map[string]*classad.ClassAd // by Name
	// queries are the constraints the schedd was asked, in order.
	queries []string
	// commands counts the write commands.
	commands int
	// down makes every call fail as an unreachable schedd would.
	down bool
}

func newFakeSchedd() *fakeSchedd {
	return &fakeSchedd{owners: map[string]*classad.ClassAd{}, projects: map[string]*classad.ClassAd{}}
}

var errScheddDown = errors.New("connection refused")

func (f *fakeSchedd) addOwner(t *testing.T, text string) {
	t.Helper()
	ad, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	u, _ := ad.EvaluateAttrString("User")
	if _, ok := ad.Lookup("Owner"); !ok {
		ad.InsertAttrString("Owner", strings.SplitN(u, "@", 2)[0])
	}
	f.mu.Lock()
	f.owners[u] = ad
	f.mu.Unlock()
}

func (f *fakeSchedd) addProject(t *testing.T, text string) {
	t.Helper()
	ad, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	n, _ := ad.EvaluateAttrString("Name")
	ad.InsertAttrString("MyType", "Project")
	f.mu.Lock()
	f.projects[n] = ad
	f.mu.Unlock()
}

func (f *fakeSchedd) query(m map[string]*classad.ClassAd, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errScheddDown
	}
	f.queries = append(f.queries, opts.Constraint)
	expr, err := classad.ParseExpr(opts.Constraint)
	if err != nil {
		return nil, fmt.Errorf("bad constraint: %w", err)
	}
	var out []htcondor.UserRecord
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ad := m[k]
		if b, err := expr.Eval(ad).BoolValue(); err == nil && b {
			cp, _ := classad.Parse(ad.String())
			// The live counters the schedd adds at query time.
			cp.InsertAttr("NumRunning", 0)
			out = append(out, htcondor.UserRecord{Ad: cp})
		}
	}
	return out, nil
}

func (f *fakeSchedd) QueryUserRecords(_ context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return f.query(f.owners, opts)
}

func (f *fakeSchedd) QueryProjectRecords(_ context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	return f.query(f.projects, opts)
}

func applyAttrs(ad *classad.ClassAd, attrs htcondor.UserRecordAttrs, enabled bool) {
	for k, v := range attrs {
		if strings.EqualFold(k, "DisableReason") && enabled {
			continue
		}
		switch val := v.(type) {
		case nil:
			ad.Delete(k)
		case string:
			ad.InsertAttrString(k, val)
		case bool:
			ad.InsertAttrBool(k, val)
		case int:
			ad.InsertAttr(k, int64(val))
		case int64:
			ad.InsertAttr(k, val)
		case []string:
			quoted := make([]string, len(val))
			for i, s := range val {
				quoted[i] = htcondor.QuoteClassAdString(s)
			}
			list, err := classad.ParseExpr("{" + strings.Join(quoted, ", ") + "}")
			if err != nil {
				panic(err)
			}
			ad.InsertExpr(k, list)
		}
	}
}

func (f *fakeSchedd) create(m map[string]*classad.ClassAd, key, keyAttr string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errScheddDown
	}
	f.commands++
	ad, ok := m[key]
	if ok {
		// The schedd's create is an enable when the record exists,
		// unless it asks to leave it disabled; no attribute applies.
		if enabled && !recordEnabled(ad) {
			ad.InsertAttr("Enabled", 1)
			ad.Delete("DisableReason")
		}
		return &htcondor.UserRecordActionResult{NumAds: 1}, nil
	}
	ad = classad.New()
	ad.InsertAttrString(keyAttr, key)
	if keyAttr == "User" {
		ad.InsertAttrString("Owner", strings.SplitN(key, "@", 2)[0])
	} else {
		ad.InsertAttrString("MyType", "Project")
	}
	e := int64(0)
	if enabled {
		e = 1
	}
	ad.InsertAttr("Enabled", e)
	applyAttrs(ad, attrs, enabled)
	m[key] = ad
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (f *fakeSchedd) CreateUserRecord(_ context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	return f.create(f.owners, user, "User", enabled, attrs)
}

func (f *fakeSchedd) CreateProjectRecord(_ context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	name = f.projectKey(name)
	f.mu.Unlock()
	return f.create(f.projects, name, "Name", enabled, attrs)
}

// projectKey is the key a project named name is kept under: an existing
// one's, whatever its case, as the schedd keeps project names.
func (f *fakeSchedd) projectKey(name string) string {
	for k := range f.projects {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return name
}

func (f *fakeSchedd) UpdateUserRecord(_ context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errScheddDown
	}
	f.commands++
	m := f.owners
	if kind == htcondor.UserRecordProject {
		m, name = f.projects, f.projectKey(name)
	}
	ad, ok := m[name]
	if !ok {
		return nil, &htcondor.UserRecordError{Code: htcondor.UserRecordErrNotFound}
	}
	en := recordEnabled(ad)
	if enabled != nil {
		en = *enabled
	}
	applyAttrs(ad, attrs, en)
	if enabled != nil && !*enabled {
		ad.InsertAttr("Enabled", 0)
		if _, ok := attrs["DisableReason"]; !ok {
			ad.InsertAttrString("DisableReason", "by update command")
		}
	}
	if en && !recordEnabled(ad) {
		ad.InsertAttr("Enabled", 1)
		ad.Delete("DisableReason")
	}
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

// EditUserRecordIf applies attrs only while requirements (TARGET. read as
// the record) holds, as the schedd's Requirements selection does.
func (f *fakeSchedd) EditUserRecordIf(_ context.Context, kind htcondor.UserRecordKind, name, requirements string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errScheddDown
	}
	f.commands++
	m := f.owners
	if kind == htcondor.UserRecordProject {
		m, name = f.projects, f.projectKey(name)
	}
	ad, ok := m[name]
	if !ok {
		return &htcondor.UserRecordActionResult{}, nil
	}
	if requirements != "" {
		e, err := classad.ParseExpr(strings.ReplaceAll(requirements, "TARGET.", ""))
		if err != nil {
			return nil, err
		}
		if b, err := e.Eval(ad).BoolValue(); err != nil || !b {
			return &htcondor.UserRecordActionResult{}, nil
		}
	}
	applyAttrs(ad, attrs, recordEnabled(ad))
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (f *fakeSchedd) DeleteUserRecord(_ context.Context, kind htcondor.UserRecordKind, name, _ string) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.owners
	if kind == htcondor.UserRecordProject {
		m, name = f.projects, f.projectKey(name)
	}
	delete(m, name)
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (f *fakeSchedd) DisableUserRecord(_ context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errScheddDown
	}
	f.commands++
	m := f.owners
	if kind == htcondor.UserRecordProject {
		m, name = f.projects, f.projectKey(name)
	}
	ad, ok := m[name]
	if !ok {
		return nil, &htcondor.UserRecordError{Code: htcondor.UserRecordErrNotFound}
	}
	ad.InsertAttr("Enabled", 0)
	if reason != "" {
		ad.InsertAttrString("DisableReason", reason)
	}
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

// enable is condor_qusers -enable.
func (f *fakeSchedd) enable(user string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad := f.owners[user]
	ad.InsertAttr("Enabled", 1)
	ad.Delete("DisableReason")
}

// disable is condor_qusers -disable -reason.
func (f *fakeSchedd) disable(user, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ad := f.owners[user]
	ad.InsertAttr("Enabled", 0)
	ad.InsertAttrString("DisableReason", reason)
}

func (f *fakeSchedd) owner(user string) *classad.ClassAd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ad, ok := f.owners[user]; ok {
		cp, _ := classad.Parse(ad.String())
		return cp
	}
	return nil
}

// fakeMirror serves a snapshot of a fakeSchedd's records as htcondordb's
// users table, with a heartbeat row the test controls.
type fakeMirror struct {
	mu        sync.Mutex
	schedd    *fakeSchedd
	heartbeat string // old-ClassAd text of the syncstatus row; "" for none
	down      bool
	// rows is the snapshot; nil means "the schedd's records now".
	rows      []*classad.ClassAd
	queries   []string
	snapshots int
	seq, lag  int64
}

func (m *fakeMirror) setHeartbeat(seq, lag int64, caughtUp bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq, m.lag = seq, lag
	m.heartbeat = fmt.Sprintf("HeartbeatSeq = %d\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = %v\nJobQueueLagSeconds = %d\nHeartbeatTime = 1\n",
		seq, caughtUp, lag)
}

// sync copies the schedd's records into the mirror, as the tailer would.
func (m *fakeMirror) sync() {
	m.schedd.mu.Lock()
	var rows []*classad.ClassAd
	for _, ad := range m.schedd.owners {
		cp, _ := classad.Parse(ad.String())
		cp.InsertAttrString("MyType", "Owner")
		rows = append(rows, cp)
	}
	for _, ad := range m.schedd.projects {
		cp, _ := classad.Parse(ad.String())
		cp.InsertAttrString("MyType", "Project")
		rows = append(rows, cp)
	}
	m.schedd.mu.Unlock()
	m.mu.Lock()
	m.rows = rows
	m.snapshots++
	m.mu.Unlock()
}

func (m *fakeMirror) Session(context.Context) (MirrorSession, func(error), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down {
		return nil, nil, errors.New("no mirror")
	}
	return m, func(error) {}, nil
}

func (m *fakeMirror) QueryTable(_ context.Context, table, constraint string, _ int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch table {
	case tableSyncStatus:
		if m.heartbeat == "" {
			return nil, nil
		}
		return []string{m.heartbeat}, nil
	case tableUsers:
		m.queries = append(m.queries, constraint)
		expr, err := classad.ParseExpr(constraint)
		if err != nil {
			return nil, fmt.Errorf("bad constraint: %w", err)
		}
		var out []string
		for _, ad := range m.rows {
			if b, err := expr.Eval(ad).BoolValue(); err == nil && b {
				// htcondordb's form; the old form is parsed too.
				if len(out)%2 == 0 {
					out = append(out, ad.String())
				} else {
					out = append(out, ad.MarshalOld())
				}
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("no table %s", table)
}

// fakeClock is a clock a test moves.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakePlacement is a placementd directory of accounts and projects with
// versions, applying edit batches atomically.
type fakePlacement struct {
	mu       sync.Mutex
	accounts map[string]*htcondor.PlacementAccount
	projects map[string]*htcondor.PlacementProject
	seq      int
	edits    [][]htcondor.PlacementOp
	comments []string
	// bumpBefore, when > 0, changes an account's version just before that
	// many edits run, to simulate a concurrent writer.
	bumpBefore int
}

func newFakePlacement() *fakePlacement {
	return &fakePlacement{accounts: map[string]*htcondor.PlacementAccount{}, projects: map[string]*htcondor.PlacementProject{}}
}

func (p *fakePlacement) nextID() string { p.seq++; return fmt.Sprintf("u%d", p.seq) }

func (p *fakePlacement) addAccount(name, source string, projects ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := &htcondor.PlacementAccount{Name: name, Projects: projects}
	a.ID, a.Version, a.Source = p.nextID(), 1, source
	p.accounts[name] = a
	p.refreshProjects()
}

func (p *fakePlacement) addProject(name, desc string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pr := &htcondor.PlacementProject{Name: name, Description: desc}
	pr.ID, pr.Version, pr.Source = p.nextID(), 1, htcondor.PlacementSourceInternal
	p.projects[name] = pr
	p.refreshProjects()
}

// refreshProjects recomputes each project's Accounts from the accounts.
func (p *fakePlacement) refreshProjects() {
	for _, pr := range p.projects {
		pr.Accounts = nil
		for _, a := range p.accounts {
			if slices.Contains(a.Projects, pr.Name) {
				pr.Accounts = append(pr.Accounts, a.Name)
			}
		}
		sort.Strings(pr.Accounts)
	}
}

func (p *fakePlacement) Query(_ context.Context, q htcondor.PlacementQuery) ([]htcondor.PlacementObject, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []htcondor.PlacementObject
	switch q.TargetType {
	case htcondor.PlacementTargetAccount:
		for name, a := range p.accounts {
			if q.Key == "" || q.Key == name {
				cp := *a
				cp.Projects = slices.Clone(a.Projects)
				out = append(out, htcondor.PlacementObject{Type: q.TargetType, Account: &cp})
			}
		}
	case htcondor.PlacementTargetProject:
		for name, pr := range p.projects {
			if q.Key == "" || q.Key == name {
				cp := *pr
				cp.Accounts = slices.Clone(pr.Accounts)
				out = append(out, htcondor.PlacementObject{Type: q.TargetType, Project: &cp})
			}
		}
	}
	return out, nil
}

func (p *fakePlacement) byID(id string) (*htcondor.PlacementAccount, *htcondor.PlacementProject) {
	for _, a := range p.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	for _, pr := range p.projects {
		if pr.ID == id {
			return nil, pr
		}
	}
	return nil, nil
}

func (p *fakePlacement) Edit(_ context.Context, ops []htcondor.PlacementOp, opts htcondor.PlacementEditOptions) ([]htcondor.PlacementEditResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.edits = append(p.edits, ops)
	p.comments = append(p.comments, opts.Comment)
	if p.bumpBefore > 0 {
		p.bumpBefore--
		for _, a := range p.accounts {
			a.Version++
		}
	}
	// Validate first, so the batch is atomic.
	for _, op := range ops {
		switch op.Operation {
		case htcondor.PlacementOpCreate:
			name, _ := op.Fields["Name"].(string)
			if op.TargetType == htcondor.PlacementTargetAccount && p.accounts[name] != nil ||
				op.TargetType == htcondor.PlacementTargetProject && p.projects[name] != nil {
				return nil, &htcondor.PlacementError{Code: htcondor.PlacementErrDuplicate, Message: name}
			}
		case htcondor.PlacementOpUpdate, htcondor.PlacementOpDelete:
			a, pr := p.byID(op.ID)
			if a == nil && pr == nil {
				return nil, &htcondor.PlacementError{Code: htcondor.PlacementErrNotFound, Message: op.ID}
			}
			var ver int64
			var src string
			if a != nil {
				ver, src = a.Version, a.Source
			} else {
				ver, src = pr.Version, pr.Source
			}
			if src == htcondor.PlacementSourceMapfile {
				return nil, &htcondor.PlacementError{Code: htcondor.PlacementErrOwnedBySource}
			}
			if op.ExpectedVersion != 0 && op.ExpectedVersion != ver {
				return nil, &htcondor.PlacementError{Code: htcondor.PlacementErrVersionMismatch}
			}
		}
	}
	for _, op := range ops {
		switch op.Operation {
		case htcondor.PlacementOpCreate:
			name, _ := op.Fields["Name"].(string)
			if op.TargetType == htcondor.PlacementTargetAccount {
				a := &htcondor.PlacementAccount{Name: name}
				if ps, ok := op.Fields["Projects"].([]string); ok {
					a.Projects = ps
				}
				a.ID, a.Version, a.Source = p.nextID(), 1, htcondor.PlacementSourceInternal
				p.accounts[name] = a
			} else {
				pr := &htcondor.PlacementProject{Name: name}
				pr.Description, _ = op.Fields["Description"].(string)
				pr.ID, pr.Version, pr.Source = p.nextID(), 1, htcondor.PlacementSourceInternal
				p.projects[name] = pr
			}
		case htcondor.PlacementOpUpdate:
			a, pr := p.byID(op.ID)
			if a != nil {
				if ps, ok := op.Fields["Projects"].([]string); ok {
					a.Projects = ps
				}
				if v, ok := op.Fields["DefaultProject"]; ok {
					a.DefaultProject, _ = v.(string)
				}
				a.Version++
			} else {
				if v, ok := op.Fields["Description"]; ok {
					pr.Description, _ = v.(string)
				}
				pr.Version++
			}
		case htcondor.PlacementOpDelete:
			_, pr := p.byID(op.ID)
			if pr != nil {
				delete(p.projects, pr.Name)
				for _, a := range p.accounts {
					if slices.Contains(a.Projects, pr.Name) {
						a.Projects = slices.DeleteFunc(a.Projects, func(s string) bool { return s == pr.Name })
						a.Version++
					}
				}
			}
		}
	}
	p.refreshProjects()
	return nil, nil
}

// recordingAudit keeps the events it is given.
type recordingAudit struct {
	mu     sync.Mutex
	events []audit.AppEvent
}

func (a *recordingAudit) RecordApp(_ context.Context, e audit.AppEvent) {
	a.mu.Lock()
	a.events = append(a.events, e)
	a.mu.Unlock()
}

func (a *recordingAudit) last() audit.AppEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.events) == 0 {
		return audit.AppEvent{}
	}
	return a.events[len(a.events)-1]
}
