package authz

import "net"

// AuditAccess is what ALLOW_AUDIT and DENY_AUDIT say about an identity that
// wants to read a daemon's audit journal. See Policy.AuditAccess.
type AuditAccess int

const (
	// AuditRefused means the settings refuse the identity.
	AuditRefused AuditAccess = iota
	// AuditAllowed means ALLOW_AUDIT is set and admits the identity.
	AuditAllowed
	// AuditByDaemon means ALLOW_AUDIT is not set, and DENY_AUDIT does not
	// refuse the identity. Holding DAEMON decides.
	AuditByDaemon
)

// auditSetting names the ALLOW_AUDIT and DENY_AUDIT settings. It is not an
// authorization level: no command is registered at it, no credential is
// limited to it, and Verify refuses it.
const auditSetting Perm = "AUDIT"

// auditPolicy is the resolved ALLOW_AUDIT and DENY_AUDIT.
type auditPolicy struct {
	// allowSet is whether ALLOW_AUDIT (or ALLOW_AUDIT_<SUBSYS>) is set.
	allowSet bool
	entry    *permEntry
}

// buildAudit resolves ALLOW_AUDIT and DENY_AUDIT, with their _<SUBSYS>
// variants. With ALLOW_AUDIT set, an unset DENY_AUDIT falls back to
// DENY_DAEMON and then DENY_DEFAULT. With it unset, only DENY_AUDIT is read
// here: the DAEMON level applies its own settings.
func (p *Policy) buildAudit(cfg ConfigGetter) auditPolicy {
	own := []Perm{auditSetting}
	pAllow, allowKnob, allowSet := p.settingAlong(cfg, "ALLOW_%s", own)
	denyChain := own
	if allowSet {
		denyChain = append(denyChain, FallbackChain(PermDaemon)...)
	}
	pDeny, denyKnob, hasDeny := p.settingAlong(cfg, "DENY_%s", denyChain)
	if !allowSet {
		// Everyone DENY_AUDIT does not name is left to the DAEMON level.
		pAllow = "*"
	}
	e := p.newEntry(pAllow, true, pDeny, hasDeny, false)
	e.allowKnob, e.denyKnob = allowKnob, denyKnob
	return auditPolicy{allowSet: allowSet, entry: e}
}

// AuditAccess reports whether user, connecting from peerAddr ("host:port"),
// may read the daemon's audit journal, by ALLOW_AUDIT and DENY_AUDIT. Entries
// match as those of ALLOW_<level> do. AuditByDaemon leaves it to whether the
// peer holds DAEMON. The caller checks that the peer authenticated: an entry
// such as "*" matches any user.
func (p *Policy) AuditAccess(peerAddr, user string) AuditAccess {
	host, _, err := net.SplitHostPort(peerAddr)
	if err != nil {
		host = peerAddr
	}
	addr := net.ParseIP(host)
	if user == "" {
		user = "*"
	}
	names := &peerNames{
		resolve: func() []string { return p.dns.lookup(addr, p.reverseResolve) },
	}
	switch {
	case p.audit.entry.match(addr, user, names) != matchAllowed:
		return AuditRefused
	case p.audit.allowSet:
		return AuditAllowed
	default:
		return AuditByDaemon
	}
}

// AuditKnobs returns the settings AuditAccess reads, "" for one that is not
// set.
func (p *Policy) AuditKnobs() (allow, deny string) {
	return p.audit.entry.allowKnob, p.audit.entry.denyKnob
}
