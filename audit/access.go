package audit

import (
	"context"
	"fmt"
	"strings"

	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/authz"
)

// The levels Register works with.
const (
	levelRead   = string(authz.PermRead)
	levelDaemon = string(authz.PermDaemon)
)

// AccessError is why a peer may not read the journal.
type AccessError struct {
	// AllowKnob and DenyKnob are the settings that refused the peer, ""
	// when ALLOW_AUDIT and DENY_AUDIT did not.
	AllowKnob, DenyKnob string

	reason cedaraudit.Reason
	level  string // the level the peer lacked
	msg    string
}

func (e *AccessError) Error() string { return e.msg }

// Register serves s's journal over AUDIT_READ on srv. The command is
// registered at READ, and a peer that holds READ may read the journal if
//
//   - its session is encrypted and authenticated, by a method that proves who
//     the peer is (not ANONYMOUS or CLAIMTOBE), whatever srv's security
//     policy for the command says;
//   - with ALLOW_AUDIT set, ALLOW_AUDIT admits its identity, DENY_AUDIT
//     does not refuse it, and its credential, if it has authorization limits,
//     lists READ, DAEMON or ADMINISTRATOR among them. A level that only
//     implies READ, such as ADVERTISE_STARTD or WRITE, is not enough.
//     DENY_AUDIT falls back to DENY_DAEMON, then DENY_DEFAULT;
//   - with ALLOW_AUDIT unset, srv.Authorizer grants its identity DAEMON, its
//     credential is not limited to lower levels, and DENY_AUDIT does not
//     refuse it.
//
// ALLOW_AUDIT_<SUBSYS> and DENY_AUDIT_<SUBSYS> take precedence, as they do for
// the settings of a level. policy returns the daemon's current policy; it is
// called for each read.
//
// A peer refused after READ is told why in the header's ErrorString, and the
// refusal is reported to srv's audit hook as authz.denied.
//
// Call it after setting srv.SecurityConfigForCommand, which it wraps, and
// before srv serves.
func (s *ReadServer) Register(srv *cedarserver.Server, policy func() *authz.Policy) {
	next := srv.SecurityConfigForCommand
	srv.SecurityConfigForCommand = func(command int) *security.SecurityConfig {
		var sc *security.SecurityConfig
		if next != nil {
			sc = next(command)
		}
		if command != commands.AUDIT_READ {
			return sc
		}
		if sc == nil {
			sc = srv.SecurityConfig
		}
		if sc == nil {
			return nil
		}
		return readSecurity(sc)
	}
	srv.Handle(commands.AUDIT_READ, func(ctx context.Context, c *cedarserver.Conn) error {
		return s.handle(ctx, c, func() error {
			if ae := readAccess(srv, policy(), c); ae != nil {
				reportRefused(ctx, srv, c, ae)
				return ae
			}
			return nil
		})
	}, levelRead)
}

// readSecurity is sc with what AUDIT_READ requires of a session.
func readSecurity(sc *security.SecurityConfig) *security.SecurityConfig {
	c := *sc
	c.Authentication = security.SecurityRequired
	c.Encryption = security.SecurityRequired
	c.Integrity = security.SecurityRequired
	c.AuthMethods = nil
	for _, m := range sc.AuthMethods {
		if provesIdentity(m) {
			c.AuthMethods = append(c.AuthMethods, m)
		}
	}
	return &c
}

// provesIdentity reports whether a peer authenticated by m proved who it is.
func provesIdentity(m security.AuthMethod) bool {
	switch strings.ToUpper(strings.TrimSpace(string(m))) {
	case string(security.AuthNone), "ANONYMOUS", string(security.AuthClaimToBe):
		return false
	}
	return true
}

// readAccess returns why c's peer, which holds READ, may not read the
// journal, or nil if it may.
func readAccess(srv *cedarserver.Server, p *authz.Policy, c *cedarserver.Conn) *AccessError {
	// A resumed session was negotiated for some other command, so its
	// properties are checked here as well as when one is negotiated.
	if n := c.Negotiation; n == nil || !n.Authentication || !n.Encryption || !provesIdentity(n.NegotiatedAuth) {
		return &AccessError{
			reason: cedaraudit.ReasonSecurityLevel,
			level:  levelRead,
			msg:    "reading the audit journal requires an encrypted session whose authentication method proves the peer's identity",
		}
	}
	user := c.AuthorizationUser()
	access := authz.AuditByDaemon
	if p != nil {
		access = p.AuditAccess(c.RemoteAddr, user)
	}
	switch access {
	case authz.AuditAllowed:
		if limits := c.AuthorizationLimits(); limits != nil && !limitsNameReader(limits) {
			return &AccessError{
				reason: cedaraudit.ReasonOutsideLimits,
				level:  levelRead,
				msg: fmt.Sprintf("%s may not read the audit journal: its credential is limited to %s, without READ",
					user, strings.Join(limits, ", ")),
			}
		}
		return nil
	case authz.AuditByDaemon:
		if srv.Authorizer == nil || !srv.Authorizer(levelDaemon, c.RemoteAddr, user) {
			return &AccessError{
				reason: cedaraudit.ReasonLevelNotGranted,
				level:  levelDaemon,
				msg:    fmt.Sprintf("%s may not read the audit journal: ALLOW_AUDIT is not set, and it does not hold DAEMON", user),
			}
		}
		if !c.InAuthorizationBoundingSet(levelDaemon) {
			return &AccessError{
				reason: cedaraudit.ReasonOutsideLimits,
				level:  levelDaemon,
				msg: fmt.Sprintf("%s may not read the audit journal: ALLOW_AUDIT is not set, and its credential is limited to %s, without DAEMON",
					user, strings.Join(c.AuthorizationLimits(), ", ")),
			}
		}
		return nil
	default:
		allow, deny := p.AuditKnobs()
		if allow == "" {
			allow = "ALLOW_AUDIT (unset)"
		}
		return &AccessError{
			AllowKnob: allow,
			DenyKnob:  deny,
			reason:    cedaraudit.ReasonLevelNotGranted,
			level:     levelRead,
			msg:       fmt.Sprintf("%s may not read the audit journal: ALLOW_AUDIT and DENY_AUDIT do not admit it", user),
		}
	}
}

// readerLevels are the levels an ALLOW_AUDIT reader's authorization limits
// must name, rather than merely imply, for it to read the journal: READ, what
// htcondor-auditd's token is limited to; DAEMON, which admits a reader while
// ALLOW_AUDIT is unset; and ADMINISTRATOR. Other levels imply READ for the
// commands they serve (ADVERTISE_STARTD, NEGOTIATOR, WRITE, ...), not for
// reading the journal.
var readerLevels = []string{levelRead, levelDaemon, string(authz.PermAdministrator)}

// limitsNameReader reports whether the authorization limits list one of
// readerLevels. Levels match without regard to case, as cedar matches them.
func limitsNameReader(limits []string) bool {
	for _, l := range limits {
		for _, r := range readerLevels {
			if strings.EqualFold(strings.TrimSpace(l), r) {
				return true
			}
		}
	}
	return false
}

// reportRefused reports a read refused after cedar dispatched it, as cedar
// reports the commands it refuses itself.
func reportRefused(ctx context.Context, srv *cedarserver.Server, c *cedarserver.Conn, ae *AccessError) {
	hook := srv.Audit
	if hook == nil && srv.SecurityConfig != nil {
		hook = srv.SecurityConfig.Audit
	}
	if hook == nil {
		return
	}
	e := cedaraudit.Event{
		Type:      cedaraudit.AuthzDenied,
		Outcome:   cedaraudit.Denied,
		Reason:    ae.reason,
		Direction: cedaraudit.Inbound,
		Err:       ae,
		Peer:      c.RemoteAddr,
		Command:   c.Command,
		Levels:    []string{ae.level},
		User:      c.AuthorizationUser(),
	}
	if n := c.Negotiation; n != nil {
		e.SessionID = n.SessionId
		e.AuthMethod = string(n.NegotiatedAuth)
		e.CryptoMethod = string(n.NegotiatedCrypto)
		e.Authenticated = n.Authentication
		e.Encrypted = n.Encryption
		e.AuthenticatedAs = n.AuthenticatedUser
		e.Limits = n.AuthorizationLimits
		e.Credential = n.Credential
	}
	cedaraudit.Emit(ctx, hook, e)
}
