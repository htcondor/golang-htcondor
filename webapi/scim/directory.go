package scim

import (
	"context"
	"time"
)

// Directory is the component's view of an access point's users and
// projects. It keeps no directory state: every read is a record query and
// every write a record command.
type Directory interface {
	// GroupsServed reports whether Groups are served: only with a
	// placementd at API version 2, which records membership.
	GroupsServed(ctx context.Context) bool
	// Domain is the UID domain a user's id is qualified with.
	Domain() string

	GetUser(ctx context.Context, id string, opt ReadOptions) (*User, ReadInfo, error)
	ListUsers(ctx context.Context, q Query, opt ReadOptions) ([]*User, ReadInfo, error)
	// CreateUser creates a user, or takes back one marked deleted.
	CreateUser(ctx context.Context, w UserWrite) (WriteResult, error)
	// UpdateUser moves cur (an authoritative read) to w.
	UpdateUser(ctx context.Context, cur *User, w UserWrite) (WriteResult, error)
	// DeleteUser disables cur and marks it deleted.
	DeleteUser(ctx context.Context, cur *User, reason string) (WriteResult, error)

	GetGroup(ctx context.Context, id string, opt ReadOptions) (*Group, ReadInfo, error)
	ListGroups(ctx context.Context, q Query, opt ReadOptions) ([]*Group, ReadInfo, error)
	CreateGroup(ctx context.Context, w GroupWrite) (WriteResult, error)
	// UpdateGroup moves cur (an authoritative read) to w. conditional is
	// set when the request carried If-Match: the placementd edit then
	// carries the versions cur was read at and a mismatch is a 412,
	// rather than a re-read and retry.
	UpdateGroup(ctx context.Context, cur *Group, w GroupWrite, conditional bool) (WriteResult, error)
	DeleteGroup(ctx context.Context, cur *Group, conditional bool) (WriteResult, error)
}

// Query is a list request's selection.
type Query struct {
	// filter is the parsed SCIM filter, nil for none.
	filter filterNode
	// Filter is its ClassAd translation, "" for none.
	Filter string
	// Constraint is an administrator's raw ClassAd constraint, "" for
	// none.
	Constraint string
}

// UserWrite is the state a write asks for.
type UserWrite struct {
	ID         string
	Active     bool
	ExternalID string
	// DisableReason applies when Active is false. Empty keeps a disabled
	// user's current reason, or gives a newly disabled one the default.
	DisableReason string
	// ClearReason removes a disabled user's reason (a PATCH remove).
	ClearReason bool

	// Identities, DefaultProject and Levels are the extension's
	// identities, defaultProject and levels; nil leaves the record's
	// value as it is, so a client that does not know the extension
	// changes none of them.
	Identities     *[]string
	DefaultProject *string
	Levels         *[]string
	// OsUser is the extension's osUser, taken on create only: an
	// account name, OsUserPool for one assigned from the pool, or "" for
	// the schedd's default. Later writes may only repeat the current one.
	OsUser string

	// Access is the extension's access: the database access groups the
	// user should hold, each with its expiry; nil leaves them as they
	// are. Groups held and not listed end.
	Access *[]AccessGrant

	// curIdentities are the user's identities when a PATCH began, for an
	// add to extend; curAccess likewise.
	curIdentities []string
	curAccess     []AccessGrant
}

// AccessGrant is one database access group membership.
type AccessGrant struct {
	Group   string
	Expires time.Time
}

// AccessGroups is htcondor-api's database access groups, as SCIM reads and
// writes them on a User.
type AccessGroups interface {
	// AccessOf is the memberships user (a full User value) holds now.
	AccessOf(ctx context.Context, user string) ([]AccessGrant, error)
	// SetAccess moves user's memberships to want: each listed group is
	// granted or has its expiry moved; each held group not listed ends.
	SetAccess(ctx context.Context, user string, want []AccessGrant) error
}

// GroupWrite is the state a group write asks for.
type GroupWrite struct {
	ID            string
	Members       []string
	Description   string
	Enabled       bool
	DisableReason string
}

// WriteResult reports what a write did, for the audit record.
type WriteResult struct {
	// Retaken is set when a POST took back a deleted user.
	Retaken bool
	// Members is each access point's outcome in multi-AP mode: "ok" or
	// the error.
	Members map[string]string
	// Added and Removed are the members a group write changed.
	Added, Removed []string
}

// writeCaller carries who a write is made for, for the placementd's history.
type writeCallerKey struct{}

// WriteCaller is the credential and holder a write is made for.
type WriteCaller struct {
	Credential string
	Holder     string
}

func withWriteCaller(ctx context.Context, c WriteCaller) context.Context {
	return context.WithValue(ctx, writeCallerKey{}, c)
}

// WriteCallerFrom is the credential and holder of the SCIM write ctx
// carries, for a Directory's own audit records.
func WriteCallerFrom(ctx context.Context) WriteCaller { return writeCallerFrom(ctx) }

func writeCallerFrom(ctx context.Context) WriteCaller {
	c, _ := ctx.Value(writeCallerKey{}).(WriteCaller)
	return c
}
