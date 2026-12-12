package scim

import (
	"sort"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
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
// visible to condor_qusers and mirrored by htcondordb.
const (
	// AttrExternalID holds a User's externalId.
	AttrExternalID = "ScimExternalId"
	// AttrDeleted marks a user SCIM deleted. The record is disabled too;
	// the user answers 404 until a POST takes it back.
	AttrDeleted = "ScimDeleted"
)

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
	if len(ext) > 0 {
		m[SchemaUserExtension] = ext
	}
	return m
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
	if g.DisableReason != "" {
		ext["disableReason"] = g.DisableReason
	}
	if g.APs != nil {
		ext["aps"] = apsRepresentation(g.APs)
	}
	m[SchemaGroupExtension] = ext
	return m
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
func recordFlag(ad *classad.ClassAd, attr string) bool { //nolint:unparam // a reader for any flag, used for one so far
	if b, ok := ad.EvaluateAttrBool(attr); ok {
		return b
	}
	if i, ok := ad.EvaluateAttrInt(attr); ok {
		return i != 0
	}
	return false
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
	u.ExternalID, _ = ad.EvaluateAttrString(AttrExternalID)
	u.DisableReason, _ = ad.EvaluateAttrString("DisableReason")
	u.deleted = recordFlag(ad, AttrDeleted)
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
