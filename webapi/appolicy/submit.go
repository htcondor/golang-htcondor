package appolicy

import (
	"context"
	"slices"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// SubmitLookupWait bounds how long a submission waits for the access
// point's request defaults when nothing usable is cached. A submission
// is never refused for want of them: past this it goes ahead with the
// fallbacks.
const SubmitLookupWait = 10 * time.Second

// submitParams answers the submit engine's JOB_DEFAULT_REQUEST* questions:
// with the access point's own value wherever its schedd answered, so that
// a job submitted here gets what condor_submit on the access point would
// give it -- and what get_access_point_policy reports -- and otherwise
// with this server's configuration, then HTCondor's built-in default.
//
// An unset knob the schedd reported is an answer: it is not overridden by
// a local value, which would describe some other machine.
//
// Only RequestDefaultKnobs are answered from the reading. Those are the
// knobs a submission reads from the access point, whether the reading
// it got is complete or only its first part; anything else the engine
// asks is answered the same way either way.
type submitParams struct {
	snap  *Snapshot
	local *config.Config
}

func (p submitParams) Get(name string) (string, bool) {
	if isRequestDefault(name) {
		if v := p.snap.Get(name); v.Asked && v.Err == nil {
			return v.Raw, true
		}
	}
	if p.local != nil {
		return p.local.Get(name)
	}
	return "", false
}

// isRequestDefault reports whether name is one of RequestDefaultKnobs.
func isRequestDefault(name string) bool {
	return slices.ContainsFunc(RequestDefaultKnobs, func(k string) bool { return strings.EqualFold(k, name) })
}

// SubmitParams returns the submit engine's request defaults from a
// reading of the access point (which may be nil) over local.
func SubmitParams(snap *Snapshot, local *config.Config) htcondor.SubmitParams {
	return submitParams{snap: snap, local: local}
}

// SubmitContext returns ctx carrying the request defaults for a job
// submitted to the access point ap through src.
//
// It asks the schedd only for RequestDefaultKnobs, and only when the
// cache holds no reading inside its max-stale bound: a cached reading,
// fresh or not, is used at once (a stale one is refreshed in the
// background), and the rest of the policy is never waited for.
//
// It never fails the submission. When the access point cannot be asked
// in time, the context carries local's values and the error says why, for
// the caller to log.
func (c *Cache) SubmitContext(ctx context.Context, ap string, src ConfigSource, local *config.Config) (context.Context, error) {
	var snap *Snapshot
	var err error
	if c != nil && src != nil {
		lctx, cancel := context.WithTimeout(ctx, SubmitLookupWait)
		snap, err = c.requestDefaults(lctx, ap, src)
		cancel()
	}
	return htcondor.WithSubmitParams(ctx, SubmitParams(snap, local)), err
}
