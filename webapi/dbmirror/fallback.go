package dbmirror

import (
	"context"
	"sync"
	"sync/atomic"
)

// A read the mirror declines usually goes to the schedd next. Which mirror
// read a schedd read stands in for -- and why -- is recorded on the
// context of the code that does both: it opens a fallback scope
// (WithFallbackScope) before trying the mirror, makes its schedd read
// under that context, and a decline noted in the scope (NoteOutcome) is
// what that schedd read is attributed to (FallbackFrom).
//
// A scope belongs to one read site. Two reads running at once -- a batch
// page's live read beside its job lookup -- each open their own, so
// neither is attributed to the other's decline; and a scope ends with the
// function that opened it, so a later, unrelated schedd read in the same
// request inherits nothing.

// Fallback is the mirror read a schedd read stands in for.
type Fallback struct {
	// Read is the declined read's name.
	Read string
	// Reason is why: a Reason, or MissReason.
	Reason string
}

// MissReason is the reason recorded when the mirror answered a lookup
// without the record asked for -- a job submitted since its last sync --
// and the schedd is asked next. Not a Reason: the mirror served that read.
const MissReason = "mirror_miss"

type fallbackScope struct {
	mu   sync.Mutex
	last *Fallback
}

type fallbackScopeKey struct{}

// WithFallbackScope opens a fallback scope on ctx; see the package note.
func WithFallbackScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, fallbackScopeKey{}, &fallbackScope{})
}

func scopeOf(ctx context.Context) *fallbackScope {
	s, _ := ctx.Value(fallbackScopeKey{}).(*fallbackScope)
	return s
}

// requireScopes makes a fallback noted outside any scope panic; see
// RequireFallbackScopes.
var requireScopes atomic.Bool

// RequireFallbackScopes makes NoteOutcome panic when a read that falls
// back to the schedd is made outside a fallback scope, which would leave
// the schedd read unattributed. For tests: a package's test binary turns
// it on so a read site that forgot its scope fails every test that
// reaches it.
func RequireFallbackScopes(on bool) { requireScopes.Store(on) }

// NoteOutcome records the outcome d of the read named read, in the scope
// ctx carries, when the read falls back to the schedd (fallback). A
// decline is what the scope's next schedd read is attributed to; a served
// read clears the scope, since nothing falls back for it.
func NoteOutcome(ctx context.Context, read string, d Decision, fallback bool) {
	if !fallback {
		return
	}
	if d.Use {
		clearFallback(ctx)
		return
	}
	NoteFallback(ctx, read, string(d.Reason))
}

// NoteFallback records that read is going to the schedd, for reason.
func NoteFallback(ctx context.Context, read, reason string) {
	s := scopeOf(ctx)
	if s == nil {
		if requireScopes.Load() {
			panic("dbmirror: the mirror read " + read + " falls back to the schedd outside a fallback scope")
		}
		return
	}
	s.mu.Lock()
	s.last = &Fallback{Read: read, Reason: reason}
	s.mu.Unlock()
}

func clearFallback(ctx context.Context) {
	if s := scopeOf(ctx); s != nil {
		s.mu.Lock()
		s.last = nil
		s.mu.Unlock()
	}
}

// FallbackFrom is the mirror read a schedd read made under ctx stands in
// for, if any.
func FallbackFrom(ctx context.Context) (Fallback, bool) {
	s := scopeOf(ctx)
	if s == nil {
		return Fallback{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return Fallback{}, false
	}
	return *s.last, true
}
