package scim

import (
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Schema and message URNs.
const (
	SchemaUser                  = "urn:ietf:params:scim:schemas:core:2.0:User"
	SchemaGroup                 = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SchemaUserExtension         = "urn:htcondor:params:scim:schemas:extension:access-point:2.0:User"
	SchemaGroupExtension        = "urn:htcondor:params:scim:schemas:extension:access-point:2.0:Group"
	SchemaListResponse          = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SchemaError                 = "urn:ietf:params:scim:api:messages:2.0:Error"
	SchemaPatchOp               = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	SchemaServiceProviderConfig = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	SchemaResourceType          = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	SchemaSchema                = "urn:ietf:params:scim:schemas:core:2.0:Schema"
)

// Record attributes the component writes. Both are ordinary owner-record
// attributes, set with EDIT_USERREC or ENABLE_USERREC's update, and so are
// visible to condor_qusers and mirrored by htcondordb. Like every
// attribute htcondor-api keeps on a schedd record they start with _htc_.
const (
	// AttrExternalID holds a User's externalId.
	AttrExternalID = recattrs.ScimExternalID
	// AttrDeleted marks a user SCIM deleted. The record is disabled too;
	// the user answers 404 until a POST takes it back.
	AttrDeleted = recattrs.ScimDeleted
)

// OsUserPool is the osUser value that asks, for a new User, for a generic OS account from
// the pool htcondor-api assigns from (HTTP_API_GENERIC_OS_USERS).
const OsUserPool = "pool"

// The names AttrExternalID and AttrDeleted had before the _htc_ prefix.
// They are read, where the prefixed name is absent, until the next
// release; every write that sets the prefixed name removes the old one.
const (
	legacyAttrExternalID = "ScimExternalId"
	legacyAttrDeleted    = "ScimDeleted"
)

// deletedClause is true for a record SCIM has marked deleted, under either
// name: the prefixed one when the record carries it, else the old one.
const deletedClause = "(" + AttrDeleted + " =?= true || " + AttrDeleted + " =?= 1 || (" +
	AttrDeleted + " =?= undefined && (" + legacyAttrDeleted + " =?= true || " + legacyAttrDeleted + " =?= 1)))"

// withExternalID sets (or, for "", removes) a User's externalId in attrs,
// removing the old attribute name in the same write.
func withExternalID(attrs map[string]any, externalID string) {
	if externalID == "" {
		attrs[AttrExternalID] = nil
	} else {
		attrs[AttrExternalID] = externalID
	}
	attrs[legacyAttrExternalID] = nil
}

// Reasons the component writes when a request gives none.
const (
	reasonDeleted  = "Deleted by SCIM provisioning"
	reasonDisabled = "Disabled by SCIM provisioning"
)

// APState is one access point's view of a user or project, for the
// extension's aps attribute in multi-AP mode.
type APState struct {
	Name          string
	Active        bool
	DisableReason string
}

// User is a SCIM User: an owner record, and with a placementd the account of
// the same name.
type User struct {
	// ID is the account name: the record's User without @domain.
	ID            string
	Active        bool
	ExternalID    string
	DisableReason string
	// Groups are the placementd projects the account holds, sorted.
	Groups []string
	// GroupsServed is set where a placementd is, so groups is part of
	// the representation.
	GroupsServed bool
	// APs is set in multi-AP mode, one entry per member that answered,
	// sorted by name.
	APs []APState

	// Identities are the sign-in identities mapped to the account
	// (_htc_SignInIdentities), in the record's order.
	Identities []string
	// DefaultProject is _htc_DefaultProject.
	DefaultProject string
	// Levels are the HTCondor authorization levels minted for the
	// account when the record narrows them (_htc_TokenLevels); nil when
	// it does not, which is READ and WRITE.
	Levels []string
	// OsUser is the record's OsUser: the Unix account jobs run as.
	OsUser string
	// ProvisionalExpires is _htc_ProvisionalExpires; zero when the
	// account is not provisional.
	ProvisionalExpires time.Time
	// Access are the database access groups the user holds; nil when the
	// directory serves none.
	Access []AccessGrant
	// Created and CreatedBy are the record's creation metadata, Approved
	// and ApprovedBy its approval's; zero when it carries none.
	Created    time.Time
	CreatedBy  string
	Approved   time.Time
	ApprovedBy string

	// deleted marks a record carrying ScimDeleted.
	deleted bool
}

// Group is a SCIM Group: a placementd project and the schedd project record
// of the same name.
type Group struct {
	ID            string
	Members       []string
	Description   string
	Enabled       bool
	DisableReason string
	APs           []APState
	// Type is "project" or "access" where the records serve Groups; ""
	// for the placementd's.
	Type string
	// MemberDetails are each member's role and expiry, where known.
	MemberDetails []MemberDetail
	// membersVersion is the project record's _htc_MembersVersion when the
	// group was read; hasVersion says it carried one.
	membersVersion int64
	hasVersion     bool

	// projectID and projectVersion are the placementd project's uuid and
	// Version when the group was read.
	projectID      string
	projectVersion int64
	projectSource  string
	// accounts are the member accounts' placementd state when the group
	// was read authoritatively, keyed by account name; nil otherwise.
	accounts map[string]placementAccount
	// recordExists is whether the schedd has a project record.
	recordExists bool
	// Created and CreatedBy are the project record's creation metadata;
	// zero when it carries none.
	Created   time.Time
	CreatedBy string
}

// placementAccount is the part of a placementd account membership edits use.
type placementAccount struct {
	id             string
	name           string
	version        int64
	source         string
	projects       []string
	defaultProject string
}

// userRepresentation is u's SCIM JSON, without meta.
func userRepresentation(u *User) map[string]any {
	m := map[string]any{
		"schemas":  []any{SchemaUser, SchemaUserExtension},
		"id":       u.ID,
		"userName": u.ID,
		"active":   u.Active,
	}
	if u.ExternalID != "" {
		m["externalId"] = u.ExternalID
	}
	if u.GroupsServed && len(u.Groups) > 0 {
		gs := make([]any, 0, len(u.Groups))
		for _, g := range u.Groups {
			gs = append(gs, map[string]any{"value": g, "display": g})
		}
		m["groups"] = gs
	}
	ext := map[string]any{}
	if u.DisableReason != "" {
		ext["disableReason"] = u.DisableReason
	}
	if u.APs != nil {
		ext["aps"] = apsRepresentation(u.APs)
	}
	if len(u.Identities) > 0 {
		ext["identities"] = stringsToAny(u.Identities)
	}
	if u.DefaultProject != "" {
		ext["defaultProject"] = u.DefaultProject
	}
	if u.Levels != nil {
		ext["levels"] = stringsToAny(u.Levels)
	}
	if u.OsUser != "" {
		ext["osUser"] = u.OsUser
	}
	if u.Access != nil {
		list := make([]any, 0, len(u.Access))
		for _, a := range u.Access {
			e := map[string]any{"group": a.Group}
			if !a.Expires.IsZero() {
				e["expires"] = a.Expires.UTC().Format(time.RFC3339)
			}
			list = append(list, e)
		}
		ext["access"] = list
	}
	if !u.ProvisionalExpires.IsZero() {
		ext["provisional"] = true
		ext["provisionalExpires"] = u.ProvisionalExpires.UTC().Format(time.RFC3339)
	}
	if !u.Created.IsZero() {
		ext["created"] = u.Created.UTC().Format(time.RFC3339)
	}
	if u.CreatedBy != "" {
		ext["createdBy"] = u.CreatedBy
	}
	if !u.Approved.IsZero() {
		ext["approved"] = u.Approved.UTC().Format(time.RFC3339)
	}
	if u.ApprovedBy != "" {
		ext["approvedBy"] = u.ApprovedBy
	}
	if len(ext) > 0 {
		m[SchemaUserExtension] = ext
	}
	return m
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// groupRepresentation is g's SCIM JSON, without meta.
func groupRepresentation(g *Group) map[string]any {
	m := map[string]any{
		"schemas":     []any{SchemaGroup, SchemaGroupExtension},
		"id":          g.ID,
		"displayName": g.ID,
	}
	if len(g.Members) > 0 {
		ms := make([]any, 0, len(g.Members))
		for _, id := range g.Members {
			ms = append(ms, map[string]any{"value": id, "display": id, "type": "User"})
		}
		m["members"] = ms
	}
	ext := map[string]any{"enabled": g.Enabled}
	if g.Description != "" {
		ext["description"] = g.Description
	}
	if !g.Created.IsZero() {
		ext["created"] = g.Created.UTC().Format(time.RFC3339)
	}
	if g.CreatedBy != "" {
		ext["createdBy"] = g.CreatedBy
	}
	if g.DisableReason != "" {
		ext["disableReason"] = g.DisableReason
	}
	if g.APs != nil {
		ext["aps"] = apsRepresentation(g.APs)
	}
	if g.Type != "" {
		ext["type"] = g.Type
	}
	if len(g.MemberDetails) > 0 {
		list := make([]any, 0, len(g.MemberDetails))
		for _, d := range g.MemberDetails {
			e := map[string]any{"value": d.Value}
			if d.Role != "" {
				e["role"] = d.Role
			}
			if !d.Expires.IsZero() {
				e["expires"] = d.Expires.UTC().Format(time.RFC3339)
			}
			list = append(list, e)
		}
		ext["memberDetails"] = list
	}
	m[SchemaGroupExtension] = ext
	return m
}

// MemberDetail is a group member's role and expiry.
type MemberDetail struct {
	// Value is the member's id.
	Value   string
	Role    string
	Expires time.Time
}

func apsRepresentation(aps []APState) []any {
	out := make([]any, 0, len(aps))
	for _, a := range aps {
		e := map[string]any{"name": a.Name, "active": a.Active}
		if a.DisableReason != "" {
			e["disableReason"] = a.DisableReason
		}
		out = append(out, e)
	}
	return out
}

// recordEnabled reads a record's Enabled, which the schedd writes as an
// integer; absent means enabled.
func recordEnabled(ad *classad.ClassAd) bool {
	if b, ok := ad.EvaluateAttrBool("Enabled"); ok {
		return b
	}
	if i, ok := ad.EvaluateAttrInt("Enabled"); ok {
		return i != 0
	}
	return true
}

// recordFlag reads a boolean the component wrote, accepting 0 and 1 too.
func recordFlag(ad *classad.ClassAd, attr string) bool {
	if b, ok := ad.EvaluateAttrBool(attr); ok {
		return b
	}
	if i, ok := ad.EvaluateAttrInt(attr); ok {
		return i != 0
	}
	return false
}

// currentName is the name to read an attribute under: name when ad carries
// it, else the name it had before, legacy.
func currentName(ad *classad.ClassAd, name, legacy string) string {
	if _, ok := ad.Lookup(name); ok {
		return name
	}
	return legacy
}

// localName returns the account part of user when it is in domain.
func localName(user, domain string) (string, bool) {
	at := strings.LastIndexByte(user, '@')
	if at <= 0 || !strings.EqualFold(user[at+1:], domain) {
		return "", false
	}
	return user[:at], true
}

// userFromRecord maps an owner record to a User. ok is false for a record
// that is not one of this domain's owners.
func userFromRecord(ad *classad.ClassAd, domain string) (*User, bool) {
	user, ok := ad.EvaluateAttrString("User")
	if !ok {
		return nil, false
	}
	id, ok := localName(user, domain)
	if !ok {
		return nil, false
	}
	u := &User{ID: id, Active: recordEnabled(ad)}
	u.ExternalID, _ = ad.EvaluateAttrString(currentName(ad, AttrExternalID, legacyAttrExternalID))
	u.DisableReason, _ = ad.EvaluateAttrString("DisableReason")
	u.deleted = recordFlag(ad, currentName(ad, AttrDeleted, legacyAttrDeleted))
	u.Identities = recattrs.Identities(ad)
	u.DefaultProject, _ = ad.EvaluateAttrString(recattrs.DefaultProject)
	if _, narrowed := ad.Lookup(recattrs.TokenLevels); narrowed {
		u.Levels = recattrs.Levels(ad)
	}
	u.OsUser, _ = ad.EvaluateAttrString("OsUser")
	u.ProvisionalExpires = recattrs.ProvisionalExpiry(ad)
	u.Created, u.CreatedBy = recattrs.Created(ad)
	u.Approved, u.ApprovedBy = recattrs.Approved(ad)
	return u, true
}

// applyProjectRecord fills a Group's schedd half from a project record; a
// nil record leaves the defaults of a project the schedd has not seen.
func applyProjectRecord(g *Group, ad *classad.ClassAd) {
	g.Enabled = true
	g.DisableReason = ""
	g.recordExists = ad != nil
	if ad == nil {
		return
	}
	g.Enabled = recordEnabled(ad)
	g.DisableReason, _ = ad.EvaluateAttrString("DisableReason")
	g.Created, g.CreatedBy = recattrs.Created(ad)
}

func sortedUnique(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
