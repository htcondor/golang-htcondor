package htcondor

import (
	"context"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// UserRecord is one of the schedd's per-user records, as returned by
// QUERY_USERREC_ADS. condor_qusers reads and writes the same records.
//
// The schedd creates a record the first time a user submits, so the set of
// records is "users this schedd has seen", not "users who exist". A user with
// no record has simply never submitted here; that is not a statement about
// their standing. See Enabled.
type UserRecord struct {
	// User is the fully-qualified user name, e.g. "alice@example.org".
	User string
	// Enabled reports whether the schedd will accept work from this user.
	//
	// It is a pointer because "the record does not say" is a distinct and
	// common answer from "false": the attribute is written when an admin
	// acts on the record (condor_qusers -enable/-disable), so an
	// auto-created record that nobody has touched may not carry it at all.
	// The schedd's own default for an unset value is enabled — its
	// JobQueueUserRec initializes `enabled=true`, and placementd reads the
	// attribute into a variable pre-set to 1 — so nil must be read as
	// "not disabled", never as a denial.
	Enabled *bool
	// DisableReason is the note an admin attached with
	// `condor_qusers -disable <user> -reason "..."`, when there is one.
	DisableReason string
	// Ad is the full record, for callers that want attributes beyond the
	// few lifted out above.
	Ad *classad.ClassAd
}

// IsDisabled reports whether the record affirmatively says this user is
// disabled. A record that does not mention Enabled returns false: absence of
// a statement is not a denial.
func (u *UserRecord) IsDisabled() bool {
	return u != nil && u.Enabled != nil && !*u.Enabled
}

// UserRecordQueryOptions narrows a user-record query.
type UserRecordQueryOptions struct {
	// Constraint is a ClassAd expression evaluated against each record,
	// e.g. `User == "alice@example.org"`.
	Constraint string
	// Projection limits the attributes returned. Empty returns everything.
	// Note that a projection which omits Enabled makes every record look
	// un-disabled, so include it whenever the answer matters.
	Projection []string
	// Limit caps the number of records returned. Zero or negative means
	// no limit.
	Limit int
}

// QueryUserRecords returns the schedd's user records matching opts.
//
// The command is registered at READ authorization on the schedd side, so this
// needs no special privilege beyond what any query requires — in contrast to
// ENABLE_USERREC / DISABLE_USERREC, which are ADMINISTRATOR. That split is
// what makes these records usable as a revocation signal by an unprivileged
// service: an admin disables a user, and everything else can only observe it.
func (s *Schedd) QueryUserRecords(ctx context.Context, opts *UserRecordQueryOptions) (records []UserRecord, err error) {
	return s.queryUserRecords(ctx, UserRecordOwner, opts)
}

// QueryProjectRecords returns the schedd's project records matching opts.
// The schedd keeps one per project a job has been submitted under (or that
// an admin created with condor_qusers -add -project); each carries the same
// Enabled flag and job counters an owner record does. UserRecord.User holds
// the project's Name.
func (s *Schedd) QueryProjectRecords(ctx context.Context, opts *UserRecordQueryOptions) ([]UserRecord, error) {
	return s.queryUserRecords(ctx, UserRecordProject, opts)
}

func (s *Schedd) queryUserRecords(ctx context.Context, kind UserRecordKind, opts *UserRecordQueryOptions) (records []UserRecord, err error) {
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, commands.QUERY_USERREC_ADS, "CLIENT", s.address)
	if err != nil {
		return nil, fmt.Errorf("failed to create security config: %w", err)
	}

	htcondorClient, err := tracehook.ConnectAndAuthenticate(ctx, s.address, secConfig)
	if err != nil {
		return nil, wrapScheddConnectError(s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	cedarStream := htcondorClient.GetStream()

	queryMsg := message.NewMessageForStream(cedarStream)
	if err := queryMsg.PutClassAd(ctx, createUserRecordQueryAdOfKind(kind, opts)); err != nil {
		return nil, fmt.Errorf("failed to serialize user record query: %w", err)
	}
	if err := queryMsg.FinishMessage(ctx); err != nil {
		return nil, fmt.Errorf("failed to send user record query: %w", err)
	}

	// The schedd streams matching ads and then a single ad with
	// MyType == "Summary" to mark the end. Unlike QUERY_JOB_ADS there is no
	// per-ad "more" flag; the summary ad is the only terminator. All of them
	// are one CEDAR message (command_query_user_ads ends the message only
	// after the summary), so they are read from one message reader.
	responseMsg := message.NewMessageFromStream(cedarStream)
	for {
		select {
		case <-ctx.Done():
			return records, ctx.Err()
		default:
		}

		ad, err := responseMsg.GetClassAd(ctx)
		if err != nil {
			return records, fmt.Errorf("failed to read user record ad: %w", err)
		}

		if myType, ok := ad.EvaluateAttrString("MyType"); ok && strings.EqualFold(myType, "Summary") {
			return records, nil
		}

		records = append(records, userRecordFromAd(ad))
	}
}

// GetUserRecord returns the record for one fully-qualified user, or nil when
// the schedd has no record of them.
//
// A nil record is NOT a denial. The schedd creates records lazily on first
// submit, so a user who has only ever queried — or who is new — has no record
// at all. Callers gating access must treat nil as "no information".
func (s *Schedd) GetUserRecord(ctx context.Context, user string) (*UserRecord, error) {
	if user == "" {
		return nil, fmt.Errorf("user is required")
	}
	records, err := s.QueryUserRecords(ctx, &UserRecordQueryOptions{
		Constraint: fmt.Sprintf("User == %s", classadQuoteString(user)),
		Projection: []string{"MyType", "User", "Name", "Enabled", "DisableReason"},
		Limit:      1,
	})
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	return &records[0], nil
}

// createUserRecordQueryAd builds the request ad for QUERY_USERREC_ADS. The
// shape mirrors DCSchedd::makeUsersQueryAd on the C++ side.
func createUserRecordQueryAd(opts *UserRecordQueryOptions) *classad.ClassAd {
	return createUserRecordQueryAdOfKind(UserRecordOwner, opts)
}

func createUserRecordQueryAdOfKind(kind UserRecordKind, opts *UserRecordQueryOptions) *classad.ClassAd {
	ad := classad.New()
	// Ask for one kind only. The schedd defaults to Owner when TargetType
	// is absent, but being explicit keeps the reply set stable if that
	// default changes.
	_ = ad.Set("TargetType", string(kind))

	if opts == nil {
		return ad
	}
	if opts.Constraint != "" {
		expr, err := classad.ParseExpr(opts.Constraint)
		if err != nil {
			// Fail closed. A dropped constraint would silently widen the
			// query from one user to every user, and callers use this to
			// make access decisions.
			expr, _ = classad.ParseExpr("false")
		}
		ad.InsertExpr("Requirements", expr)
	}
	if len(opts.Projection) > 0 {
		_ = ad.Set("Projection", strings.Join(opts.Projection, ","))
	}
	if opts.Limit > 0 {
		_ = ad.Set("LimitResults", opts.Limit)
	}
	return ad
}

// userRecordFromAd lifts the attributes callers usually want out of a record.
func userRecordFromAd(ad *classad.ClassAd) UserRecord {
	rec := UserRecord{Ad: ad}
	if user, ok := ad.EvaluateAttrString("User"); ok {
		rec.User = user
	} else if name, ok := ad.EvaluateAttrString("Name"); ok {
		// Older records key on Name; qusers falls back the same way.
		rec.User = name
	}
	if enabled, ok := ad.EvaluateAttrBool("Enabled"); ok {
		rec.Enabled = &enabled
	} else if enabledInt, ok := ad.EvaluateAttrInt("Enabled"); ok {
		// The schedd writes Enabled with SetSecureAttributeInt, so it
		// arrives as 0/1 rather than a ClassAd boolean.
		b := enabledInt != 0
		rec.Enabled = &b
	}
	if reason, ok := ad.EvaluateAttrString("DisableReason"); ok {
		rec.DisableReason = reason
	}
	return rec
}

// QuoteClassAdString renders s as a ClassAd string literal for use inside a
// constraint expression.
//
// Exported because callers outside this package build constraints too, and the
// alternative they reach for is fmt.Sprintf("%q"), which emits a GO string
// literal: %q escapes a non-ASCII rune as \u00e9 and a control byte as \x01,
// neither of which ClassAd's old-format parser reads back as the original
// character. A constraint built that way silently matches nothing.
func QuoteClassAdString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// classadQuoteString is QuoteClassAdString under the name this package's own
// callers already use.
func classadQuoteString(s string) string { return QuoteClassAdString(s) }

// UserRecordKind selects which of the schedd's two record types a command
// acts on.
type UserRecordKind string

const (
	// UserRecordOwner is a per-user record, keyed on User ("alice@domain").
	UserRecordOwner UserRecordKind = "Owner"
	// UserRecordProject is a per-project record, keyed on Name.
	UserRecordProject UserRecordKind = "Project"
)

// UserRecordActionResult is the schedd's reply to ENABLE_USERREC or
// DISABLE_USERREC.
type UserRecordActionResult struct {
	// NumAds is how many records the command changed. Zero for a project
	// with no record: the schedd treats "no such project" as a no-op
	// rather than an error.
	NumAds int
	// Warning is the schedd's note about updates it ignored, if any.
	Warning string
}

// UserRecordError is a failure the schedd reported for a user-record
// command, rather than a transport failure.
type UserRecordError struct {
	// Code is the schedd's Result; SC_ERR_NOT_FOUND (2) for an owner with
	// no record.
	Code    int
	Message string
}

// UserRecordErrNotFound is the schedd's SC_ERR_NOT_FOUND: the owner has no
// record.
const UserRecordErrNotFound = 2

func (e *UserRecordError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("schedd refused the user record command (result %d)", e.Code)
	}
	return fmt.Sprintf("schedd refused the user record command (result %d): %s", e.Code, e.Message)
}

// EnableUserRecord sets Enabled on one owner or project record
// (`condor_qusers -enable`). It never creates a record. ENABLE_USERREC is an
// ADMINISTRATOR command on the schedd.
func (s *Schedd) EnableUserRecord(ctx context.Context, kind UserRecordKind, name string) (*UserRecordActionResult, error) {
	return s.actOnUserRecord(ctx, commands.ENABLE_USERREC, kind, name, "")
}

// DisableUserRecord clears Enabled on one owner or project record and
// records reason as its DisableReason (`condor_qusers -disable -reason`). A
// disabled owner cannot submit; a disabled project refuses jobs that name it.
// DISABLE_USERREC is an ADMINISTRATOR command on the schedd.
func (s *Schedd) DisableUserRecord(ctx context.Context, kind UserRecordKind, name, reason string) (*UserRecordActionResult, error) {
	return s.actOnUserRecord(ctx, commands.DISABLE_USERREC, kind, name, reason)
}

// actOnUserRecord sends one ENABLE/DISABLE_USERREC request. The wire format
// is DCSchedd::actOnUsers: an int count, that many command ads, end of
// message; the reply is one ad carrying Result, NumAds and, on failure,
// ErrorString.
func (s *Schedd) actOnUserRecord(ctx context.Context, cmd int, kind UserRecordKind, name, reason string) (result *UserRecordActionResult, err error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("a record name is required")
	}
	return s.sendUserRecordCommand(ctx, cmd, userRecordActionAd(cmd, kind, name, reason))
}

// sendUserRecordCommand sends one command ad for ENABLE_USERREC,
// DISABLE_USERREC, EDIT_USERREC or DELETE_USERREC and reads the reply.
func (s *Schedd) sendUserRecordCommand(ctx context.Context, cmd int, ad *classad.ClassAd) (result *UserRecordActionResult, err error) {
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, cmd, "CLIENT", s.address)
	if err != nil {
		return nil, fmt.Errorf("failed to create security config: %w", err)
	}
	htcondorClient, err := tracehook.ConnectAndAuthenticate(ctx, s.address, secConfig)
	if err != nil {
		return nil, wrapScheddConnectError(s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	stream := htcondorClient.GetStream()
	req := message.NewMessageForStream(stream)
	if err := req.PutInt(ctx, 1); err != nil {
		return nil, fmt.Errorf("failed to send record count: %w", err)
	}
	if err := req.PutClassAd(ctx, ad); err != nil {
		return nil, fmt.Errorf("failed to send record command: %w", err)
	}
	if err := req.FinishMessage(ctx); err != nil {
		return nil, fmt.Errorf("failed to send record command: %w", err)
	}

	reply, err := message.NewMessageFromStream(stream).GetClassAd(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read schedd reply: %w", err)
	}
	return userRecordActionResultFromAd(reply)
}

// userRecordActionAd builds one command ad the way DCSchedd::actOnUsers does
// for a name: User for an owner, TargetType="Project" plus Name for a
// project, and DisableReason on a disable.
func userRecordActionAd(cmd int, kind UserRecordKind, name, reason string) *classad.ClassAd {
	ad := classad.New()
	if kind == UserRecordProject {
		_ = ad.Set("TargetType", string(UserRecordProject))
		_ = ad.Set("Name", name)
	} else {
		_ = ad.Set("User", name)
	}
	if cmd == commands.DISABLE_USERREC && reason != "" {
		_ = ad.Set("DisableReason", reason)
	}
	return ad
}

func userRecordActionResultFromAd(ad *classad.ClassAd) (*UserRecordActionResult, error) {
	code := 0
	if v, ok := ad.EvaluateAttrInt("Result"); ok {
		code = int(v)
	}
	msg, _ := ad.EvaluateAttrString("ErrorString")
	if code != 0 {
		return nil, &UserRecordError{Code: code, Message: msg}
	}
	out := &UserRecordActionResult{}
	if v, ok := ad.EvaluateAttrInt("NumAds"); ok {
		out.NumAds = int(v)
	}
	out.Warning, _ = ad.EvaluateAttrString("Warning")
	return out, nil
}

// The command-ad options the schedd reads on ENABLE_USERREC (see
// condor_attributes.h, ATTR_USERREC_OPT_*). The schedd never merges an
// attribute with this prefix into a record.
const (
	userRecOptCreate        = "_userrec_opt_create"
	userRecOptCreateProject = "_userrec_opt_create_project"
	userRecOptUpdate        = "_userrec_opt_update"
)

// UserRecordAttrs are attributes to merge into a user or project record.
// A value may be a string, a bool, any integer type, a []string (sent as a
// ClassAd list of strings), or nil. Nil deletes the attribute: it is sent
// as the bare reference `delete`, which UpdateUserRecAttributes reads as a
// request to remove it.
//
// The schedd ignores the record's key (User, Owner, Name, NTDomain),
// Enabled, the live counters, and anything starting with _userrec_opt_.
// DisableReason is merged only into a record that is (or is being made)
// disabled.
type UserRecordAttrs map[string]any

// CreateUserRecord creates the owner record for user, a fully-qualified
// name ("alice@example.org"), the way `condor_qusers -add` does:
// ENABLE_USERREC with _userrec_opt_create. enabled is the new record's
// Enabled; attrs are merged into it.
//
// The schedd has no "create only": when a record for user already exists,
// the command acts on it as an enable (and sets Enabled from enabled)
// instead of failing. Callers that must not touch an existing record look
// it up first.
func (s *Schedd) CreateUserRecord(ctx context.Context, user string, enabled bool, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	ad, err := userRecordCommandAd(UserRecordOwner, user, attrs)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrBool(userRecOptCreate, true)
	ad.InsertAttrBool("Enabled", enabled)
	return s.sendUserRecordCommand(ctx, commands.ENABLE_USERREC, ad)
}

// CreateProjectRecord creates the project record name
// (`condor_qusers -add -project`): ENABLE_USERREC with
// _userrec_opt_create_project. As with CreateUserRecord, an existing
// record is enabled rather than refused.
func (s *Schedd) CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	ad, err := userRecordCommandAd(UserRecordProject, name, attrs)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrBool(userRecOptCreateProject, true)
	ad.InsertAttrBool("Enabled", enabled)
	return s.sendUserRecordCommand(ctx, commands.ENABLE_USERREC, ad)
}

// UpdateUserRecord changes an existing record in one schedd transaction:
// ENABLE_USERREC with _userrec_opt_update. attrs are merged; enabled, when
// non-nil, enables or disables the record. Enabling clears DisableReason.
//
// Disabling through this command always leaves a DisableReason: the one in
// attrs, or the schedd's "by update command" when attrs has none. A caller
// that wants to keep a disabled record's current reason sends it again.
func (s *Schedd) UpdateUserRecord(ctx context.Context, kind UserRecordKind, name string, enabled *bool, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	ad, err := userRecordCommandAd(kind, name, attrs)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrBool(userRecOptUpdate, true)
	if enabled != nil {
		ad.InsertAttrBool("Enabled", *enabled)
	}
	return s.sendUserRecordCommand(ctx, commands.ENABLE_USERREC, ad)
}

// EditUserRecord merges attrs into an existing record
// (`condor_qusers -edit`): EDIT_USERREC. It never changes Enabled.
func (s *Schedd) EditUserRecord(ctx context.Context, kind UserRecordKind, name string, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	if len(attrs) == 0 {
		return nil, fmt.Errorf("no attributes to edit")
	}
	ad, err := userRecordCommandAd(kind, name, attrs)
	if err != nil {
		return nil, err
	}
	return s.sendUserRecordCommand(ctx, commands.EDIT_USERREC, ad)
}

// DeleteUserRecord removes a record (`condor_qusers -delete`):
// DELETE_USERREC. An owner record that jobs still refer to is disabled
// instead; a project record in use is left alone (the schedd reports
// NumAds 0 for it rather than an error).
func (s *Schedd) DeleteUserRecord(ctx context.Context, kind UserRecordKind, name, reason string) (*UserRecordActionResult, error) {
	ad, err := userRecordCommandAd(kind, name, nil)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		ad.InsertAttrString("DisableReason", reason)
	}
	return s.sendUserRecordCommand(ctx, commands.DELETE_USERREC, ad)
}

// userRecordCommandAd builds the command ad for one record: User for an
// owner, TargetType="Project" plus Name for a project, then attrs.
func userRecordCommandAd(kind UserRecordKind, name string, attrs UserRecordAttrs) (*classad.ClassAd, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("a record name is required")
	}
	ad := classad.New()
	if kind == UserRecordProject {
		ad.InsertAttrString("TargetType", string(UserRecordProject))
		ad.InsertAttrString("Name", name)
	} else {
		ad.InsertAttrString("User", name)
	}
	for attr, v := range attrs {
		if err := checkUserRecordAttrName(attr); err != nil {
			return nil, err
		}
		switch val := v.(type) {
		case nil:
			del, err := classad.ParseExpr("delete")
			if err != nil {
				return nil, fmt.Errorf("building delete for %s: %w", attr, err)
			}
			ad.InsertExpr(attr, del)
		case string:
			ad.InsertAttrString(attr, val)
		case bool:
			ad.InsertAttrBool(attr, val)
		case int:
			ad.InsertAttr(attr, int64(val))
		case int64:
			ad.InsertAttr(attr, val)
		case []string:
			list, err := classad.ParseExpr(stringListLiteral(val))
			if err != nil {
				return nil, fmt.Errorf("attribute %s: %w", attr, err)
			}
			ad.InsertExpr(attr, list)
		default:
			return nil, fmt.Errorf("attribute %s: unsupported value type %T", attr, v)
		}
	}
	return ad, nil
}

// stringListLiteral renders values as a ClassAd list of string literals.
func stringListLiteral(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = QuoteClassAdString(v)
	}
	return "{" + strings.Join(quoted, ", ") + "}"
}

// EditUserRecordIf is EditUserRecord applied only when the record named
// name also satisfies requirements, a ClassAd expression over the record
// with every record attribute written TARGET.<attr>. The schedd selects
// records by the command's Requirements (IsAConstraintMatch) instead of by
// name when one is present, and a Requirements that matches nothing is not
// an error: NumAds is then 0. That makes this a compare-and-set:
//
//	EditUserRecordIf(ctx, UserRecordProject, "physics",
//		"TARGET._htc_MembersVersion =?= 7",
//		UserRecordAttrs{"_htc_Members": members, "_htc_MembersVersion": 8})
//
// applies only while the record is still at version 7. TARGET. is required:
// an unscoped name resolves in the command ad first, and the command ad
// carries the new values.
func (s *Schedd) EditUserRecordIf(ctx context.Context, kind UserRecordKind, name, requirements string, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	if len(attrs) == 0 {
		return nil, fmt.Errorf("no attributes to edit")
	}
	ad, err := conditionalUserRecordAd(kind, name, requirements, attrs)
	if err != nil {
		return nil, err
	}
	return s.sendUserRecordCommand(ctx, commands.EDIT_USERREC, ad)
}

// UpdateUserRecordIf is UpdateUserRecord applied only when the record named
// name also satisfies requirements; see EditUserRecordIf. NumAds is 0 when
// it does not.
func (s *Schedd) UpdateUserRecordIf(ctx context.Context, kind UserRecordKind, name, requirements string, enabled *bool, attrs UserRecordAttrs) (*UserRecordActionResult, error) {
	ad, err := conditionalUserRecordAd(kind, name, requirements, attrs)
	if err != nil {
		return nil, err
	}
	ad.InsertAttrBool(userRecOptUpdate, true)
	if enabled != nil {
		ad.InsertAttrBool("Enabled", *enabled)
	}
	return s.sendUserRecordCommand(ctx, commands.ENABLE_USERREC, ad)
}

// conditionalUserRecordAd is userRecordCommandAd with a Requirements that
// selects the record named name, and only when requirements holds for it.
func conditionalUserRecordAd(kind UserRecordKind, name, requirements string, attrs UserRecordAttrs) (*classad.ClassAd, error) {
	ad, err := userRecordCommandAd(kind, name, attrs)
	if err != nil {
		return nil, err
	}
	key := "TARGET.User"
	if kind == UserRecordProject {
		key = "TARGET.Name"
	}
	expr := key + " == " + QuoteClassAdString(name)
	if strings.TrimSpace(requirements) != "" {
		expr += " && (" + requirements + ")"
	}
	req, err := classad.ParseExpr(expr)
	if err != nil {
		return nil, fmt.Errorf("requirements do not parse: %w", err)
	}
	ad.InsertExpr("Requirements", req)
	return ad, nil
}

// StringList reads attr from the record as a list of strings: a ClassAd
// list (its string members, in order) or a comma- or space-separated
// string. ok is false when the record does not carry the attribute.
func (u *UserRecord) StringList(attr string) (values []string, ok bool) {
	if u == nil || u.Ad == nil {
		return nil, false
	}
	return ClassAdStringList(u.Ad, attr)
}

// ClassAdStringList reads attr from ad as a list of strings; see
// UserRecord.StringList.
func ClassAdStringList(ad *classad.ClassAd, attr string) ([]string, bool) {
	if ad == nil {
		return nil, false
	}
	if _, present := ad.Lookup(attr); !present {
		return nil, false
	}
	if s, isString := ad.EvaluateAttrString(attr); isString {
		return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }), true
	}
	v := ad.EvaluateAttr(attr)
	if !v.IsList() {
		return nil, true
	}
	items, err := v.ListValue()
	if err != nil {
		return nil, true
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, err := item.StringValue(); err == nil {
			out = append(out, s)
		}
	}
	return out, true
}

// checkUserRecordAttrName refuses an attribute name that would change what
// the command does rather than what the record holds.
func checkUserRecordAttrName(attr string) error {
	switch strings.ToLower(attr) {
	case "user", "name", "targettype", "requirements", "enabled", "owner", "ntdomain":
		return fmt.Errorf("attribute %s cannot be set through the record attributes", attr)
	}
	if strings.HasPrefix(strings.ToLower(attr), "_userrec_opt_") {
		return fmt.Errorf("attribute %s is a command option, not a record attribute", attr)
	}
	return nil
}
