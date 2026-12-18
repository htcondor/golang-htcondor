// Package recattrs names the attributes htcondor-api keeps on the schedd's
// owner and project records, and reads them back.
//
// Every one starts with _htc_: the prefix marks it as htcondor-api's, so
// other tools read it and leave it alone, and it keeps these names apart
// from HTCondor's own. The schedd merges any attribute into a record except
// the key, Enabled, the live counters, Requirements, TargetType and names
// starting with _userrec_opt_; it returns _htc_ attributes on
// QUERY_USERREC_ADS, writes them to the job queue log (so htcondordb
// mirrors them) and condor_qusers -long shows them.
package recattrs

import (
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

// Owner-record attributes.
const (
	// SignInIdentities lists the sign-in identities mapped to the account
	// (HTTP_API_IDENTITY_MAP = userrec). An identity names at most one
	// record.
	SignInIdentities = "_htc_SignInIdentities"
	// DefaultProject is the project offered first where one is chosen. It
	// is put in a token only when chosen, or when every token must name a
	// project and none was chosen.
	DefaultProject = "_htc_DefaultProject"
	// TokenLevels narrows the HTCondor authorization levels minted for
	// the account; absent means READ and WRITE.
	TokenLevels = "_htc_TokenLevels" //nolint:gosec // G101: an attribute name, not a credential
	// ProvisionalExpires is when provisional access ends, epoch seconds.
	// Informational: htcondor-api's database decides.
	ProvisionalExpires = "_htc_ProvisionalExpires"
	// ProvisionalDisabled is set when htcondor-api disabled the record
	// because provisional access expired, and only then.
	ProvisionalDisabled = "_htc_ProvisionalDisabled"
	// ScimExternalID and ScimDeleted are SCIM's externalId and deletion
	// marker.
	ScimExternalID = "_htc_ScimExternalId"
	ScimDeleted    = "_htc_ScimDeleted"
)

// Project-record attributes.
const (
	// Members lists the project's members as full User values.
	Members = "_htc_Members"
	// MembersVersion is bumped by every membership write, for
	// compare-and-set.
	MembersVersion = "_htc_MembersVersion"
	// Description is the project's description.
	Description = "_htc_Description"
)

// CreateNonce is on an owner or project record only while this server
// creates it: the record is created disabled with it, then enabled through
// it, so a create that found the record already there is told apart.
const CreateNonce = "_htc_CreateNonce"

// Creation metadata, on every owner and project record htcondor-api
// creates, written with the record and never changed after.
const (
	// CreateTime is when the record was created, in Unix seconds.
	CreateTime = "_htc_CreateTime"
	// CreatedBy is who created it, as the audit log names the actor, and
	// how: "admin:<account>", "lead:<project>:<account>",
	// "scim:<credential>", or "self".
	CreatedBy = "_htc_CreatedBy"
	// ApprovedBy and ApprovedTime are, on an owner record an access
	// approval created, the approver ("admin:<account>" or
	// "lead:<project>:<account>") and when, in Unix seconds;
	// AccessRequest is the request's id.
	ApprovedBy    = "_htc_ApprovedBy"
	ApprovedTime  = "_htc_ApprovedTime"
	AccessRequest = "_htc_AccessRequest"
)

// CreationAttrs are the creation metadata attributes: no edit writes them.
var CreationAttrs = []string{CreateTime, CreatedBy, ApprovedBy, ApprovedTime, AccessRequest}

// Created is a record's creation time and creator; zero and "" when it
// carries none.
func Created(ad *classad.ClassAd) (time.Time, string) {
	if ad == nil {
		return time.Time{}, ""
	}
	by, _ := ad.EvaluateAttrString(CreatedBy)
	if v, ok := ad.EvaluateAttrInt(CreateTime); ok && v > 0 {
		return time.Unix(v, 0).UTC(), by
	}
	return time.Time{}, by
}

// Approved is an owner record's approval time and approver; zero and ""
// when it carries none.
func Approved(ad *classad.ClassAd) (time.Time, string) {
	if ad == nil {
		return time.Time{}, ""
	}
	by, _ := ad.EvaluateAttrString(ApprovedBy)
	if v, ok := ad.EvaluateAttrInt(ApprovedTime); ok && v > 0 {
		return time.Unix(v, 0).UTC(), by
	}
	return time.Time{}, by
}

// The levels a record may hold, in the order they are minted.
var mintableLevels = []string{"READ", "WRITE"}

// Levels reads the HTCondor authorization levels an owner record allows:
// READ and WRITE when it carries no TokenLevels, else those of the two it
// lists (case-insensitive). The result is upper-case, in a fixed order.
func Levels(ad *classad.ClassAd) []string {
	listed, ok := htcondor.ClassAdStringList(ad, TokenLevels)
	if !ok {
		return append([]string(nil), mintableLevels...)
	}
	return NormalizeLevels(listed)
}

// NormalizeLevels is the mintable levels among levels, upper-case, in a
// fixed order, each once. Anything else is dropped.
func NormalizeLevels(levels []string) []string {
	out := []string{}
	for _, want := range mintableLevels {
		for _, l := range levels {
			if strings.EqualFold(strings.TrimSpace(l), want) {
				out = append(out, want)
				break
			}
		}
	}
	return out
}

// AllLevels reports whether levels is every mintable level, which is what a
// record without TokenLevels holds.
func AllLevels(levels []string) bool {
	return len(NormalizeLevels(levels)) == len(mintableLevels)
}

// IsMintableLevel reports whether level is READ or WRITE.
func IsMintableLevel(level string) bool {
	for _, l := range mintableLevels {
		if strings.EqualFold(l, level) {
			return true
		}
	}
	return false
}

// Identities reads an owner record's SignInIdentities.
func Identities(ad *classad.ClassAd) []string {
	ids, _ := htcondor.ClassAdStringList(ad, SignInIdentities)
	return ids
}

// NormalizeIdentity is the form a sign-in identity is stored and compared
// in. Identity providers treat the domain of a scoped identity
// (user@domain) and the scheme and host of a URL identity
// (https://host/...) without regard to case, so those parts are
// lower-cased; the rest -- the user part, the URL's path -- is kept as it
// is, since providers differ on it.
func NormalizeIdentity(identity string) string {
	identity = strings.TrimSpace(identity)
	if scheme, rest, ok := strings.Cut(identity, "://"); ok {
		host, path, _ := strings.Cut(rest, "/")
		out := strings.ToLower(scheme) + "://" + strings.ToLower(host)
		if strings.Contains(rest, "/") {
			out += "/" + path
		}
		return out
	}
	if at := strings.LastIndexByte(identity, '@'); at > 0 {
		return identity[:at+1] + strings.ToLower(identity[at+1:])
	}
	return identity
}

// HasIdentity reports whether the record lists identity, compared in
// NormalizeIdentity's form.
func HasIdentity(ad *classad.ClassAd, identity string) bool {
	identity = NormalizeIdentity(identity)
	for _, id := range Identities(ad) {
		id = NormalizeIdentity(id)
		if id == identity {
			return true
		}
	}
	return false
}

// MembersOf reads a project record's Members.
func MembersOf(ad *classad.ClassAd) []string {
	m, _ := htcondor.ClassAdStringList(ad, Members)
	return m
}

// ProvisionalExpiry reads ProvisionalExpires; zero when absent.
func ProvisionalExpiry(ad *classad.ClassAd) time.Time {
	if ad == nil {
		return time.Time{}
	}
	if v, ok := ad.EvaluateAttrInt(ProvisionalExpires); ok && v > 0 {
		return time.Unix(v, 0).UTC()
	}
	return time.Time{}
}

// Flag reads a boolean htcondor-api wrote, accepting 0 and 1.
func Flag(ad *classad.ClassAd, attr string) bool {
	if ad == nil {
		return false
	}
	if b, ok := ad.EvaluateAttrBool(attr); ok {
		return b
	}
	if i, ok := ad.EvaluateAttrInt(attr); ok {
		return i != 0
	}
	return false
}

// Deleted reports whether SCIM has marked the record deleted, reading the
// name the marker had before the _htc_ prefix where the record carries no
// other.
func Deleted(ad *classad.ClassAd) bool {
	if ad == nil {
		return false
	}
	if _, ok := ad.Lookup(ScimDeleted); ok {
		return Flag(ad, ScimDeleted)
	}
	return Flag(ad, "ScimDeleted")
}

// IdentityConstraint selects owner records that may list identity. member()
// compares strings without regard to case, so callers confirm each answer
// with HasIdentity.
func IdentityConstraint(identity string) string {
	return "member(" + htcondor.QuoteClassAdString(identity) + ", " + SignInIdentities + ")"
}

// MemberConstraint selects project records that may list user as a member;
// confirm with an exact comparison, as for IdentityConstraint.
func MemberConstraint(user string) string {
	return "member(" + htcondor.QuoteClassAdString(user) + ", " + Members + ")"
}
