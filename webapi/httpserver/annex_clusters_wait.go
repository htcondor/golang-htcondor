// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

// Waiting for the cluster list to change: GET /api/v1/annexes/clusters
// with ?wait= and ?after=.
//
// The list carries a version, a digest of the list itself. A request
// that names the version it has (after) and a wait is answered as soon
// as the list differs from it, or when the wait runs out, with the list
// as it is then. Without a wait, or with an after that is not the
// current version, it is answered at once, as without either.
//
// What changes a card happens here: an agent opens its session, or
// reports its probe; a cluster is enrolled or removed; a TACC account
// lookup is submitted, or its output has been read. Each wakes the
// owner's waiting requests (annexWake), which read the list again. Two
// changes happen with no request to carry them, and a waiting request
// reads the list again at their time instead: an agent's lease running
// out, and a TACC lookup job finishing in the schedd, looked at every
// annexClustersRecheck while one runs.
//
// The version is the list's digest, not a counter, so it needs no state
// and means the same after a restart or on another replica: a change no
// wake-up reported (one made through another process) is answered by
// the next request, which reads the list before it waits.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// annexClustersRecheck is how often a waiting request reads the list
// again while a TACC account lookup runs or its output is being read.
const annexClustersRecheck = 10 * time.Second

func (h *Handler) annexClustersRecheck() time.Duration {
	if h.annexRecheck > 0 {
		return h.annexRecheck
	}
	return annexClustersRecheck
}

// notifyAnnexClusters wakes owner's requests waiting on the cluster list.
func (h *Handler) notifyAnnexClusters(owner string) {
	h.annexWake.wake(owner)
}

// stopping is closed when the server shuts down; nil before Start.
func (h *Handler) stopping() <-chan struct{} {
	if h.ctx == nil {
		return nil
	}
	return h.ctx.Done()
}

// annexClusterVersion is the list's digest, its Version left out.
func annexClusterVersion(list AnnexClusterList) string {
	list.Version = ""
	raw, err := json.Marshal(list)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// readAnnexClusters is the caller's cluster list, with its version, and
// when it should next be read for a change no wake-up reports (zero for
// none).
func (h *Handler) readAnnexClusters(r *http.Request, c *annexCaller) (AnnexClusterList, time.Time, error) {
	targets, notes, err := h.annexTargets(c.ctx, c, r.URL.Query().Get("connector"), true)
	if err != nil {
		return AnnexClusterList{}, time.Time{}, err
	}
	h.attachAccountLookups(c, targets)
	out := AnnexClusterList{Clusters: make([]AnnexCluster, 0, len(targets)), Notes: notes, Limits: h.annexLimits()}
	now := time.Now()
	var recheck time.Time
	sooner := func(at time.Time) {
		if recheck.IsZero() || at.Before(recheck) {
			recheck = at
		}
	}
	for _, t := range targets {
		out.Clusters = append(out.Clusters, t.view)
		if t.row != nil && t.row.online(now) {
			sooner(*t.row.LeaseExpires)
		}
		if tp := t.view.Tapis; tp != nil && tp.AccountLookup != nil {
			l := tp.AccountLookup
			running := l.Running && (l.SubmittedAt == nil || now.Sub(*l.SubmittedAt) < annexAccountStale)
			if running || l.Pending {
				sooner(now.Add(h.annexClustersRecheck()))
			}
		}
	}
	out.Version = annexClusterVersion(out)
	return out, recheck, nil
}

// listAnnexClusters serves GET /api/v1/annexes/clusters, waiting for a
// change past after when asked to.
func (h *Handler) listAnnexClusters(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	wait, err := parseSiteWait(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	after := r.URL.Query().Get("after")
	fail := func(err error) {
		h.logger.Error(logging.DestinationHTTP, "Listing annex clusters failed", "owner", c.owner, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not list your clusters")
	}
	// Registered before the read, so a change between the read and the
	// wait still wakes this request.
	woken, stop := h.annexWake.wait(c.owner)
	defer func() { stop() }()
	list, recheck, err := h.readAnnexClusters(r, c)
	if err != nil {
		fail(err)
		return
	}
	if wait <= 0 || after == "" || after != list.Version {
		h.writeJSON(w, http.StatusOK, list)
		return
	}
	// Counted with the other long-lived requests, under the caller's
	// name.
	release, ok := h.admitStream(w, c.actor)
	if !ok {
		return
	}
	defer release()
	// The wait outlasts the server's write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 15*time.Second))
	deadline := time.Now().Add(wait)
	for {
		next := deadline
		if !recheck.IsZero() && recheck.Before(next) {
			next = recheck
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-woken:
		case <-timer.C:
			if !next.Before(deadline) {
				// Nothing new: the list as read. The next request reads
				// it again first, so a change no wake-up reported is
				// answered then.
				h.writeJSON(w, http.StatusOK, list)
				return
			}
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-h.stopping():
			// The server is going away: answer with what was read, and
			// the page asks again, of this server or another.
			timer.Stop()
			h.writeJSON(w, http.StatusOK, list)
			return
		}
		timer.Stop()
		stop()
		woken, stop = h.annexWake.wait(c.owner)
		list, recheck, err = h.readAnnexClusters(r, c)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			fail(err)
			return
		}
		if list.Version != after || !time.Now().Before(deadline) {
			h.writeJSON(w, http.StatusOK, list)
			return
		}
	}
}
