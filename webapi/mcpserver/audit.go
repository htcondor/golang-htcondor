package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/htcondor/golang-htcondor/audit"
)

// Application events for the daemon's audit journal. See the audit
// package for the types.

// SetAuditRecorder installs the recorder for this server's application
// events. nil records nothing.
func (s *Server) SetAuditRecorder(r audit.AppRecorder) {
	if r == nil {
		s.auditRec.Store(nil)
		return
	}
	s.auditRec.Store(&r)
}

// recordApp records an application event, when a recorder is installed.
func (s *Server) recordApp(ctx context.Context, e audit.AppEvent) {
	if s == nil {
		return
	}
	p := s.auditRec.Load()
	if p == nil {
		return
	}
	(*p).RecordApp(ctx, e)
}

// clientAddrKey carries the calling client's address for one request.
type clientAddrKey struct{}

// WithClientAddr records the calling client's address on the context, for
// audit events. Set by the HTTP transport, which resolves it.
func WithClientAddr(ctx context.Context, addr string) context.Context {
	if addr == "" {
		return ctx
	}
	return context.WithValue(ctx, clientAddrKey{}, addr)
}

// ClientAddrFromContext returns the calling client's address, or "".
func ClientAddrFromContext(ctx context.Context) string {
	addr, _ := ctx.Value(clientAddrKey{}).(string)
	return addr
}

// commandDigest is the hex SHA-256 of a command. An exec event carries
// the digest and the length, not the text, which may hold a secret.
func commandDigest(command string) string {
	sum := sha256.Sum256([]byte(command))
	return hex.EncodeToString(sum[:])
}
