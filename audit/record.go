package audit

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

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
	AttrOpening         = "Opening" // the peer's first bytes, lowercase hex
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
	AttrLostFirstSeq  = "LostFirstSeq"
	AttrLostLastSeq   = "LostLastSeq"
	AttrPrevStreamID  = "PrevStreamId"
	AttrDropped       = "Dropped"
	AttrDroppedTotal  = "DroppedTotal"
	AttrCount         = "Count"
	AttrPriority      = "Priority"
	AttrFirstDropTime = "FirstDropTime"
	// SampleWeight is how many low-priority events a record stands for
	// when the queue was sampling them; absent means 1.
	AttrSampleWeight = "SampleWeight"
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
	setString(ad, AttrError, errorText(e.Err))
	setString(ad, AttrDirection, string(e.Direction))
	setString(ad, AttrPeer, e.Peer)
	setString(ad, AttrStage, string(e.Stage))
	if len(e.Opening) > 0 {
		// Arbitrary bytes: hex keeps them exact, where a string would
		// replace invalid UTF-8.
		ad.InsertAttrString(AttrOpening, hex.EncodeToString(e.Opening))
	}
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
	// converted as classad.ClassAd.Set converts them. Journal.RecordApp
	// copies strings, string slices, []any and map[string]any values before
	// it returns; the caller must not change any other value it passes.
	Details map[string]any
}

// NewAppEvent returns an application event of type "app.<name>" (name may
// already carry the prefix), stamped with the current time.
func NewAppEvent(name, actor string) AppEvent {
	return AppEvent{Time: time.Now(), Type: appType(name), Actor: actor}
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
		details := sanitizeDetails(e.Details)
		keys := make([]string, 0, len(details))
		for k := range details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := classad.New()
		for _, k := range keys {
			if err := d.Set(k, details[k]); err != nil {
				d.InsertAttrString(k, sanitizeString(fmt.Sprint(details[k])))
			}
		}
		ad.InsertAttrClassAd(AttrDetails, d)
	}
	return ad
}

// appType returns typ as an application event type: it must start with
// "app.", so an application cannot write a record of another kind (such as
// the journal's own audit.*).
func appType(typ string) string {
	switch {
	case strings.HasPrefix(typ, "app.") && len(typ) > len("app."):
		return typ
	case typ == "" || typ == "app.":
		return "app.unnamed"
	}
	return "app." + typ
}

// errorText is err's text. An error whose Error method panics (a typed nil
// pointer, say) is reported as such rather than crashing the writer.
func errorText(err error) (s string) {
	if err == nil {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			s = fmt.Sprintf("(%T: Error panicked: %v)", err, r)
		}
	}()
	return err.Error()
}

// nulSymbol stands in for NUL, which a ClassAd string cannot carry.
const nulSymbol = "␀"

// sanitizeString makes s safe to write in a record: invalid UTF-8 becomes
// U+FFFD and NUL becomes U+2400 (SYMBOL FOR NULL). Every other character
// round-trips through the ClassAd writer's escapes.
func sanitizeString(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if strings.IndexByte(s, 0) >= 0 {
		s = strings.ReplaceAll(s, "\x00", nulSymbol)
	}
	return s
}

// sanitizeKey makes k a usable attribute name: sanitized, and "_" when
// empty.
func sanitizeKey(k string) string {
	k = sanitizeString(k)
	if k == "" {
		return "_"
	}
	return k
}

// sanitizeDetails returns a copy of d with keys and string values
// sanitized. Maps and slices of the kinds JSON decoding produces are copied
// too, so the result shares no container with d.
func sanitizeDetails(d map[string]any) map[string]any {
	out := make(map[string]any, len(d))
	for k, v := range d {
		k = sanitizeKey(k)
		for {
			if _, dup := out[k]; !dup {
				break
			}
			k += "_"
		}
		out[k] = sanitizeValue(v)
	}
	return out
}

func sanitizeValue(v any) any {
	switch x := v.(type) {
	case string:
		return sanitizeString(x)
	case []string:
		out := make([]string, len(x))
		for i, s := range x {
			out[i] = sanitizeString(s)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = sanitizeValue(e)
		}
		return out
	case map[string]any:
		return sanitizeDetails(x)
	}
	return v
}

// AttrUnencodable lists, in a fallback record, the attributes that could
// not be written as ClassAd text: each element is the hex of the
// attribute's text "Name = value".
const AttrUnencodable = "Unencodable"

// formatLine renders ad as one journal line: new-ClassAd text and a
// newline. The line always parses back. If ad's text would not, the line
// keeps every attribute whose own text parses and lists the others,
// hex-encoded, in Unencodable.
func formatLine(ad *classad.ClassAd) []byte {
	if line, ok := renderLine(ad); ok {
		return line
	}
	fb := classad.New()
	var bad []string
	for _, name := range ad.GetAttributes() {
		expr, ok := ad.Lookup(name)
		if !ok {
			continue
		}
		one := classad.New()
		one.InsertExpr(name, expr)
		if _, ok := renderLine(one); ok && name != "" {
			fb.InsertExpr(name, expr)
			continue
		}
		bad = append(bad, hex.EncodeToString([]byte(name+" = "+expr.String())))
	}
	if len(bad) > 0 {
		_ = fb.Set(AttrUnencodable, bad)
	}
	if line, ok := renderLine(fb); ok {
		return line
	}
	// Unreachable unless the writer itself is broken: keep the envelope.
	last := classad.New()
	for _, name := range []string{AttrStreamID, AttrSeq, AttrPrevHash, AttrTime, AttrType} {
		if expr, ok := ad.Lookup(name); ok {
			last.InsertExpr(name, expr)
		}
	}
	_ = last.Set(AttrUnencodable, []string{hex.EncodeToString([]byte(ad.String()))})
	line, _ := renderLine(last)
	return line
}

// renderLine renders ad and reports whether the text parses back.
func renderLine(ad *classad.ClassAd) ([]byte, bool) {
	s := ad.String()
	b := make([]byte, 0, len(s)+1)
	b = append(b, s...)
	if bytes.IndexByte(b, '\n') >= 0 {
		// The ClassAd writer escapes newlines in strings; this guard
		// keeps a line from ever splitting in two.
		b = bytes.ReplaceAll(b, []byte{'\n'}, []byte(`\n`))
	}
	if _, err := classad.Parse(string(b)); err != nil {
		return nil, false
	}
	return append(b, '\n'), true
}

// ParseLine parses one journal line (with or without its newline).
func ParseLine(line []byte) (*classad.ClassAd, error) {
	return classad.Parse(string(bytes.TrimRight(line, "\n")))
}

func setString(ad *classad.ClassAd, name, v string) {
	if v != "" {
		ad.InsertAttrString(name, sanitizeString(v))
	}
}

func setList(ad *classad.ClassAd, name string, v []string) {
	if len(v) > 0 {
		_ = ad.Set(name, sanitizeValue(v))
	}
}

func adString(ad *classad.ClassAd, name string) string {
	s, _ := ad.EvaluateAttrString(name)
	return s
}

func adInt(ad *classad.ClassAd, name string) (int64, bool) {
	return ad.EvaluateAttrInt(name)
}
