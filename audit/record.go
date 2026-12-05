package audit

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/cedar/commands"
)

// Record attribute names. Each journal line is a ClassAd with these
// attributes; an attribute whose value would be zero or empty is left out.
const (
	AttrStreamID        = "StreamId"
	AttrSeq             = "Seq"
	AttrPrevHash        = "PrevHash"
	AttrTime            = "Time"
	AttrHost            = "Host"
	AttrSubsys          = "Subsys"
	AttrDaemonName      = "DaemonName"
	AttrType            = "Type"
	AttrOutcome         = "Outcome"
	AttrReason          = "Reason"
	AttrError           = "Error"
	AttrDirection       = "Direction"
	AttrPeer            = "Peer"
	AttrStage           = "Stage"
	AttrSessionRef      = "SessionRef"
	AttrSessionPeer     = "SessionPeer"
	AttrCommand         = "Command"
	AttrCommandName     = "CommandName"
	AttrLevels          = "Levels"
	AttrLimits          = "Limits"
	AttrAuthMethod      = "AuthMethod"
	AttrCryptoMethod    = "CryptoMethod"
	AttrAuthenticated   = "Authenticated"
	AttrEncrypted       = "Encrypted"
	AttrAuthenticatedAs = "AuthenticatedAs"
	AttrUser            = "User"
	AttrCredential      = "Credential"
	AttrExpires         = "Expires"
	AttrLease           = "Lease"
	AttrValidCommands   = "ValidCommands"

	AttrActor      = "Actor"
	AttrOnBehalfOf = "OnBehalfOf"
	AttrTarget     = "Target"
	AttrSubject    = "Subject"
	AttrDetails    = "Details"

	// Journal records (audit.*).
	AttrRotationSeq   = "RotationSeq"
	AttrPosition      = "Position" // "end" closes a file, "start" opens the next
	AttrFirstSeq      = "FirstSeq"
	AttrLastSeq       = "LastSeq"
	AttrFileHash      = "FileHash"
	AttrPredecessor   = "Predecessor"
	AttrFile          = "File"
	AttrFound         = "Found"
	AttrExpectedSize  = "ExpectedSize"
	AttrFoundSize     = "FoundSize"
	AttrSkippedBytes  = "SkippedBytes"
	AttrPrevStreamID  = "PrevStreamId"
	AttrDropped       = "Dropped"
	AttrDroppedTotal  = "DroppedTotal"
	AttrCount         = "Count"
	AttrPriority      = "Priority"
	AttrFirstDropTime = "FirstDropTime"
)

// Credential attribute names, inside the nested Credential ad.
const (
	CredIssuer      = "Issuer"
	CredSubject     = "Subject"
	CredKeyID       = "KeyId"
	CredJti         = "Jti"
	CredScopes      = "Scopes"
	CredExpires     = "Expires"
	CredCertSubject = "CertSubject"
	CredCertIssuer  = "CertIssuer"
	CredCertSerial  = "CertSerial"
	CredCertSHA256  = "CertSHA256"
)

// Types the journal writes about itself. They are never dropped.
const (
	TypeDropped       = "audit.dropped"
	TypeRotated       = "audit.rotated"
	TypeExpired       = "audit.expired"
	TypeDiscontinuity = "audit.discontinuity"
)

// Values of AttrPosition on an audit.rotated record.
const (
	PositionEnd   = "end"
	PositionStart = "start"
)

// Priority decides what a full queue drops first.
type Priority int

// Priorities. A full queue evicts Low events to make room for High ones, and
// never drops Reserved ones (the journal's own records).
const (
	PriorityHigh Priority = iota
	PriorityLow
	PriorityReserved
)

func (p Priority) String() string {
	switch p {
	case PriorityHigh:
		return "high"
	case PriorityLow:
		return "low"
	case PriorityReserved:
		return "reserved"
	}
	return fmt.Sprintf("Priority(%d)", int(p))
}

// PriorityOf returns the priority of an event type: Reserved for the
// journal's own audit.* records, Low for authz.allowed and session.summary,
// and High for everything else.
func PriorityOf(typ string) Priority {
	switch {
	case strings.HasPrefix(typ, "audit."):
		return PriorityReserved
	case typ == string(cedaraudit.AuthzAllowed), typ == "session.summary":
		return PriorityLow
	}
	return PriorityHigh
}

// EventAd converts a cedar event to a record ad, without the envelope the
// journal stamps (StreamId, Seq, PrevHash, Host, Subsys, DaemonName). The
// session id is never written: SessionRef is the keyed hash of it under
// sessionKey.
func EventAd(e cedaraudit.Event, sessionKey []byte) *classad.ClassAd {
	return eventAd(e, cedaraudit.SessionRef(sessionKey, e.SessionID))
}

func eventAd(e cedaraudit.Event, sessionRef string) *classad.ClassAd {
	ad := classad.New()
	if !e.Time.IsZero() {
		ad.InsertAttr(AttrTime, e.Time.UnixNano())
	}
	setString(ad, AttrType, string(e.Type))
	setString(ad, AttrOutcome, string(e.Outcome))
	setString(ad, AttrReason, string(e.Reason))
	if e.Err != nil {
		setString(ad, AttrError, e.Err.Error())
	}
	setString(ad, AttrDirection, string(e.Direction))
	setString(ad, AttrPeer, e.Peer)
	setString(ad, AttrStage, string(e.Stage))
	setString(ad, AttrSessionRef, sessionRef)
	setString(ad, AttrSessionPeer, e.SessionPeer)
	if e.Command != 0 {
		ad.InsertAttr(AttrCommand, int64(e.Command))
		setString(ad, AttrCommandName, commands.GetCommandName(e.Command))
	}
	setList(ad, AttrLevels, e.Levels)
	setList(ad, AttrLimits, e.Limits)
	setString(ad, AttrAuthMethod, e.AuthMethod)
	setString(ad, AttrCryptoMethod, e.CryptoMethod)
	if e.Authenticated {
		ad.InsertAttrBool(AttrAuthenticated, true)
	}
	if e.Encrypted {
		ad.InsertAttrBool(AttrEncrypted, true)
	}
	setString(ad, AttrAuthenticatedAs, e.AuthenticatedAs)
	setString(ad, AttrUser, e.User)
	if c := credentialAd(e.Credential); c != nil {
		ad.InsertAttrClassAd(AttrCredential, c)
	}
	if !e.Expires.IsZero() {
		ad.InsertAttr(AttrExpires, e.Expires.Unix())
	}
	if e.Lease > 0 {
		ad.InsertAttr(AttrLease, int64(e.Lease/time.Second))
	}
	if e.ValidCommands != 0 {
		ad.InsertAttr(AttrValidCommands, int64(e.ValidCommands))
	}
	return ad
}

func credentialAd(c *cedaraudit.Credential) *classad.ClassAd {
	if c == nil {
		return nil
	}
	ad := classad.New()
	setString(ad, CredIssuer, c.Issuer)
	setString(ad, CredSubject, c.Subject)
	setString(ad, CredKeyID, c.KeyID)
	setString(ad, CredJti, c.ID)
	setList(ad, CredScopes, c.Scopes)
	if !c.Expires.IsZero() {
		ad.InsertAttr(CredExpires, c.Expires.Unix())
	}
	setString(ad, CredCertSubject, c.CertSubject)
	setString(ad, CredCertIssuer, c.CertIssuer)
	setString(ad, CredCertSerial, c.CertSerial)
	setString(ad, CredCertSHA256, c.CertSHA256)
	if len(ad.GetAttributes()) == 0 {
		return nil
	}
	return ad
}

// AppEvent is an application event: an action taken through a program built
// on this module (a web API, say) rather than a security decision cedar
// made. Type should start with "app."; NewAppEvent ensures it does.
type AppEvent struct {
	Time    time.Time
	Type    string
	Outcome string
	Reason  string
	Error   string
	Peer    string

	// Actor is who acted, OnBehalfOf who they claimed to act for, Target
	// whose resource it was, and Subject what was touched (a job id, an
	// entity id).
	Actor      string
	OnBehalfOf string
	Target     string
	Subject    string

	// Details are type-specific fields, written as a nested ad. Values are
	// converted as classad.ClassAd.Set converts them.
	Details map[string]any
}

// NewAppEvent returns an application event of type "app.<name>" (name may
// already carry the prefix), stamped with the current time.
func NewAppEvent(name, actor string) AppEvent {
	if !strings.HasPrefix(name, "app.") {
		name = "app." + name
	}
	return AppEvent{Time: time.Now(), Type: name, Actor: actor}
}

// AppEventAd converts an application event to a record ad, without the
// envelope the journal stamps.
func AppEventAd(e AppEvent) *classad.ClassAd {
	ad := classad.New()
	if !e.Time.IsZero() {
		ad.InsertAttr(AttrTime, e.Time.UnixNano())
	}
	setString(ad, AttrType, e.Type)
	setString(ad, AttrOutcome, e.Outcome)
	setString(ad, AttrReason, e.Reason)
	setString(ad, AttrError, e.Error)
	setString(ad, AttrPeer, e.Peer)
	setString(ad, AttrActor, e.Actor)
	setString(ad, AttrOnBehalfOf, e.OnBehalfOf)
	setString(ad, AttrTarget, e.Target)
	setString(ad, AttrSubject, e.Subject)
	if len(e.Details) > 0 {
		keys := make([]string, 0, len(e.Details))
		for k := range e.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := classad.New()
		for _, k := range keys {
			if err := d.Set(k, e.Details[k]); err != nil {
				d.InsertAttrString(k, fmt.Sprint(e.Details[k]))
			}
		}
		ad.InsertAttrClassAd(AttrDetails, d)
	}
	return ad
}

// formatLine renders ad as one journal line: new-ClassAd text and a newline.
// The ClassAd writer escapes control characters inside strings; the check
// for a raw newline is a guard so a line can never split in two.
func formatLine(ad *classad.ClassAd) []byte {
	s := ad.String()
	b := make([]byte, 0, len(s)+1)
	b = append(b, s...)
	if bytes.IndexByte(b, '\n') >= 0 {
		b = bytes.ReplaceAll(b, []byte{'\n'}, []byte(`\n`))
	}
	return append(b, '\n')
}

// ParseLine parses one journal line (with or without its newline).
func ParseLine(line []byte) (*classad.ClassAd, error) {
	return classad.Parse(string(bytes.TrimRight(line, "\n")))
}

func setString(ad *classad.ClassAd, name, v string) {
	if v != "" {
		ad.InsertAttrString(name, v)
	}
}

func setList(ad *classad.ClassAd, name string, v []string) {
	if len(v) > 0 {
		_ = ad.Set(name, v)
	}
}

func adString(ad *classad.ClassAd, name string) string {
	s, _ := ad.EvaluateAttrString(name)
	return s
}

func adInt(ad *classad.ClassAd, name string) (int64, bool) {
	return ad.EvaluateAttrInt(name)
}
