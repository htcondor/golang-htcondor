package authz

import "testing"

func TestAuditAccess(t *testing.T) {
	const peer = "10.0.0.1:4000"
	for _, tc := range []struct {
		name string
		cfg  mapConfig
		user string
		want AuditAccess
	}{
		{"nothing set", mapConfig{}, "auditd@pool", AuditByDaemon},
		{"empty ALLOW_AUDIT is unset", mapConfig{"ALLOW_AUDIT": ""}, "auditd@pool", AuditByDaemon},
		{"ALLOW_DAEMON is not read", mapConfig{"ALLOW_DAEMON": "condor@pool"}, "auditd@pool", AuditByDaemon},
		{"unset with DENY_AUDIT", mapConfig{"DENY_AUDIT": "auditd@pool"}, "auditd@pool", AuditRefused},
		{"unset with DENY_AUDIT of another", mapConfig{"DENY_AUDIT": "other@pool"}, "auditd@pool", AuditByDaemon},
		{"unset with DENY_AUDIT = *", mapConfig{"DENY_AUDIT": "*"}, "auditd@pool", AuditRefused},

		{"admitted", mapConfig{"ALLOW_AUDIT": "auditd@pool"}, "auditd@pool", AuditAllowed},
		{"not listed", mapConfig{"ALLOW_AUDIT": "auditd@pool"}, "other@pool", AuditRefused},
		{"holding DAEMON or ADMINISTRATOR is not enough", mapConfig{"ALLOW_AUDIT": "auditd@pool", "ALLOW_DAEMON": "condor@pool", "ALLOW_ADMINISTRATOR": "condor@pool"}, "condor@pool", AuditRefused},
		{"host matches", mapConfig{"ALLOW_AUDIT": "auditd@pool/10.0.0.0/8"}, "auditd@pool", AuditAllowed},
		{"host does not match", mapConfig{"ALLOW_AUDIT": "auditd@pool/192.168.0.0/16"}, "auditd@pool", AuditRefused},
		{"DENY_AUDIT wins", mapConfig{"ALLOW_AUDIT": "*", "DENY_AUDIT": "auditd@pool"}, "auditd@pool", AuditRefused},
		{"DENY_DAEMON applies", mapConfig{"ALLOW_AUDIT": "*", "DENY_DAEMON": "auditd@pool"}, "auditd@pool", AuditRefused},
		{"DENY_DEFAULT applies", mapConfig{"ALLOW_AUDIT": "auditd@pool", "DENY_DEFAULT": "*/10.0.0.1"}, "auditd@pool", AuditRefused},
		{"DENY_AUDIT replaces DENY_DAEMON", mapConfig{"ALLOW_AUDIT": "*", "DENY_AUDIT": "other@pool", "DENY_DAEMON": "auditd@pool"}, "auditd@pool", AuditAllowed},

		{"subsystem setting wins", mapConfig{"ALLOW_AUDIT": "other@pool", "ALLOW_AUDIT_CCB": "auditd@pool"}, "auditd@pool", AuditAllowed},
		{"subsystem setting replaces", mapConfig{"ALLOW_AUDIT": "auditd@pool", "ALLOW_AUDIT_CCB": "other@pool"}, "auditd@pool", AuditRefused},
		{"another subsystem's setting", mapConfig{"ALLOW_AUDIT_SCHEDD": "auditd@pool"}, "auditd@pool", AuditByDaemon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPolicy(t, tc.cfg, nil, nil)
			if got := p.AuditAccess(peer, tc.user); got != tc.want {
				t.Errorf("AuditAccess = %d, want %d", got, tc.want)
			}
			// ALLOW_AUDIT grants no level, and there is no AUDIT level.
			if p.Authorize("AUDIT", peer, tc.user) {
				t.Error("Authorize accepted AUDIT as a level")
			}
			if tc.cfg["ALLOW_DAEMON"] == "" && p.Authorize("DAEMON", peer, tc.user) {
				t.Error("ALLOW_AUDIT granted DAEMON")
			}
		})
	}
}

func TestAuditKnobs(t *testing.T) {
	p := newTestPolicy(t, mapConfig{"ALLOW_AUDIT_CCB": "a@pool", "DENY_DAEMON": "b@pool"}, nil, nil)
	if allow, deny := p.AuditKnobs(); allow != "ALLOW_AUDIT_CCB" || deny != "DENY_DAEMON" {
		t.Errorf("AuditKnobs = %q, %q", allow, deny)
	}
	p = newTestPolicy(t, mapConfig{"DENY_DAEMON": "b@pool"}, nil, nil)
	if allow, deny := p.AuditKnobs(); allow != "" || deny != "" {
		t.Errorf("AuditKnobs = %q, %q with neither set", allow, deny)
	}
}
