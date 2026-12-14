package scim

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

// Records is one access point's schedd, as far as the component uses it.
// *htcondor.Schedd is one.
type Records interface {
	QueryUserRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error)
	QueryProjectRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error)
	CreateUserRecord(ctx context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error)
	CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error)
	UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error)
	DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error)
	DeleteUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error)
	EditUserRecordIf(ctx context.Context, kind htcondor.UserRecordKind, name, requirements string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error)
}

// ReadOptions say where a read may be served from.
type ReadOptions struct {
	// Authoritative skips the mirror: Cache-Control: no-cache, the
	// re-read before a conditional write, and the read after any write.
	Authoritative bool
}

// ReadInfo says where a read was served from.
type ReadInfo struct {
	// FromMirror is set when any part of the answer came from the mirror.
	FromMirror bool
	// Age is the mirror's staleness in seconds, for the Age header.
	Age int64
	// Stale is set when a constraint read was served by a mirror past the
	// tolerance, or one that does not know its lag.
	Stale bool
}

// apBackend reads and writes one access point's records: the schedd, and
// that schedd's htcondordb mirror for reads.
type apBackend struct {
	records  Records
	mirror   Mirror
	fresh    *freshness
	domain   string
	maxStale time.Duration
	// asDaemon marks a context as acting with the component's own
	// credential toward the schedd.
	asDaemon func(ctx context.Context, purpose string) context.Context
	// onRead, when set, is told where each read went; tests use it.
	onRead func(source string)
}

// recordQuery is one read of records of one kind.
type recordQuery struct {
	kind htcondor.UserRecordKind
	// filter is the translated SCIM filter, or "" for none.
	filter string
	// constraint is an administrator's raw constraint, or "". A read
	// with one is served by the mirror only.
	constraint string
	// includeDeleted keeps owner records marked ScimDeleted.
	includeDeleted bool
	opt            ReadOptions
}

// scope is the component's own part of every query: the record kind, and for
// owners this domain and (unless asked) not deleted. atMirror adds MyType,
// which the mirror's one users table needs and the schedd's typed query
// does not.
func (b *apBackend) scope(q recordQuery, atMirror bool) string {
	var parts []string
	if q.kind == htcondor.UserRecordProject {
		if atMirror {
			parts = append(parts, `MyType == "Project"`)
		}
	} else {
		if atMirror {
			parts = append(parts, `MyType == "Owner"`)
		}
		parts = append(parts, "(isString(User) && regexp("+
			ast.QuoteString("@"+regexp.QuoteMeta(b.domain)+"$")+`, User, "i"))`)
		if !q.includeDeleted {
			parts = append(parts, "!"+deletedClause)
		}
	}
	if q.filter != "" {
		parts = append(parts, "("+q.filter+")")
	}
	if q.constraint != "" {
		parts = append(parts, "("+q.constraint+")")
	}
	if len(parts) == 0 {
		return "true"
	}
	out := parts[0]
	for _, p := range parts[1:] {
		out += " && " + p
	}
	return out
}

// query reads records, mirror first by the freshness rule.
func (b *apBackend) query(ctx context.Context, q recordQuery) ([]*classad.ClassAd, ReadInfo, error) {
	if q.constraint != "" {
		return b.queryMirror(ctx, q, true)
	}
	if b.mirror != nil && !q.opt.Authoritative {
		ads, info, err := b.queryMirror(ctx, q, false)
		if err == nil {
			return ads, info, nil
		}
	}
	ads, err := b.queryRecords(ctx, q)
	return ads, ReadInfo{}, err
}

func (b *apBackend) queryMirror(ctx context.Context, q recordQuery, required bool) (ads []*classad.ClassAd, info ReadInfo, err error) {
	if b.mirror == nil {
		return nil, ReadInfo{}, errUnavailable("constraint is served from the htcondordb mirror only, and none is configured")
	}
	sess, release, err := b.mirror.Session(ctx)
	if err != nil {
		if required {
			return nil, ReadInfo{}, errUnavailable("constraint is served from the htcondordb mirror only, and it did not answer: %v", err)
		}
		return nil, ReadInfo{}, err
	}
	defer func() { release(err) }()
	row, err := readSyncStatus(ctx, sess)
	var st mirrorState
	if err != nil {
		if !required {
			return nil, ReadInfo{}, err
		}
		st = mirrorState{reason: "the heartbeat row could not be read"}
	} else {
		st = b.fresh.judge(row, b.maxStale)
	}
	if !st.fresh && !required {
		return nil, ReadInfo{}, fmt.Errorf("%w: %s", ErrMirrorStale, st.reason)
	}
	rows, err := sess.QueryTable(ctx, tableUsers, b.scope(q, true), 0)
	if err != nil {
		if required {
			return nil, ReadInfo{}, errUnavailable("the htcondordb mirror refused the read: %v", err)
		}
		return nil, ReadInfo{}, err
	}
	ads, err = parseRows(rows)
	if err != nil {
		return nil, ReadInfo{}, errUnavailable("the htcondordb mirror returned a row that does not parse: %v", err)
	}
	if b.onRead != nil {
		b.onRead("mirror")
	}
	return ads, ReadInfo{FromMirror: true, Age: st.age, Stale: !st.fresh}, nil
}

func (b *apBackend) queryRecords(ctx context.Context, q recordQuery) ([]*classad.ClassAd, error) {
	ctx = b.asDaemon(ctx, "scim: read records")
	opts := &htcondor.UserRecordQueryOptions{Constraint: b.scope(q, false)}
	var recs []htcondor.UserRecord
	var err error
	if q.kind == htcondor.UserRecordProject {
		recs, err = b.records.QueryProjectRecords(ctx, opts)
	} else {
		recs, err = b.records.QueryUserRecords(ctx, opts)
	}
	if err != nil {
		return nil, err
	}
	if b.onRead != nil {
		b.onRead("schedd")
	}
	ads := make([]*classad.ClassAd, 0, len(recs))
	for _, r := range recs {
		if r.Ad != nil {
			ads = append(ads, r.Ad)
		}
	}
	return ads, nil
}

// fullUser is the record name for an account.
func (b *apBackend) fullUser(id string) string { return id + "@" + b.domain }

// userByID is the filter selecting one user.
func (b *apBackend) userByID(id string) string {
	return "User == " + ast.QuoteString(b.fullUser(id))
}

// projectByName is the filter selecting one project record.
func projectByName(name string) string {
	return "Name == " + ast.QuoteString(name)
}
