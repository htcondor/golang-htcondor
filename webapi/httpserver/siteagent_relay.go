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

// The transfer relay: remote jobs' files go from the GAHP through this
// server to the agent and back, and the server stores none of them.
//
// The receiver asks first: the agent for an input, the GAHP for an
// output. Its request registers a transfer and waits; the side holding
// the file learns of it (the GAHP through its wanted long-poll, the
// agent through a job.send_output task) and sends it with a PUT naming
// the transfer. The server copies the PUT's body into the waiting
// response through one fixed buffer. Waits are bounded: a peer that
// does not come is a 504, a stream that stalls is cut, and either side
// starts the file over.
//
// The server checks the file's SHA-256 against the manifest before the
// last block goes out, so a receiver that reads the whole body got the
// file the manifest names; on a mismatch the response stops short.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Relay bounds.
const (
	siteRelayPeerWait = 120 * time.Second
	siteRelayIdle     = 60 * time.Second
	siteRelayBuffer   = 64 << 10
	// siteRelayReoffer is how long a wanted input waits for its sender
	// before it is offered again to the owner's long-polls.
	siteRelayReoffer = 30 * time.Second
	// siteWantedPolls is how many wanted long-polls a user may hold.
	siteWantedPolls = 2
)

var (
	errRelayBusy       = errors.New("too many transfers are under way")
	errRelayNoTransfer = errors.New("no one is waiting for this file: the transfer ended, or was never asked for")
	errRelayTaken      = errors.New("another request is already sending this file")
)

// siteTransfer is one file a receiver is waiting for.
type siteTransfer struct {
	id        string
	owner     string
	clusterID int64
	cluster   string
	jobID     int64
	key       string
	n         int
	input     bool
	// pod is an output the job's pod sends (its stage-out container,
	// through its wanted long-poll) rather than the agent.
	pod       bool
	name      string
	size      int64
	sha256    string
	expires   time.Time
	offeredAt time.Time

	// taken is set, under the relay's lock, when a sender attaches;
	// attach then carries it to the receiver.
	taken  bool
	closed bool
	attach chan *siteSender
}

// siteSender is the sending request, handed to the receiver.
type siteSender struct {
	body io.Reader
	// deadline extends the sender's read deadline before each read.
	deadline func(time.Time)
	done     chan error
}

// siteRelay holds the transfers under way. The server is one process,
// so this lives in memory; a transfer lost in a restart is asked for
// again by its receiver.
type siteRelay struct {
	mu        sync.Mutex
	transfers map[string]*siteTransfer
	perOwner  map[string]int
	total     int
	// wanted wakes an owner's wanted long-polls; polls counts them.
	wanted map[string][]chan struct{}
	polls  map[string]int
	// podWanted wakes a job's pod's output long-polls; podPolls counts
	// them.
	podWanted map[int64][]chan struct{}
	podPolls  map[int64]int
}

func newTransferID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// open registers a transfer for its receiver, within the per-owner and
// total limits.
func (r *siteRelay) open(t *siteTransfer, perOwner, total int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.transfers == nil {
		r.transfers = map[string]*siteTransfer{}
		r.perOwner = map[string]int{}
	}
	if r.perOwner[t.owner] >= perOwner || r.total >= total {
		return errRelayBusy
	}
	t.id = newTransferID()
	t.attach = make(chan *siteSender, 1)
	r.transfers[t.id] = t
	r.perOwner[t.owner]++
	r.total++
	if t.input {
		for _, ch := range r.wanted[t.owner] {
			close(ch)
		}
		delete(r.wanted, t.owner)
	}
	if t.pod {
		for _, ch := range r.podWanted[t.jobID] {
			close(ch)
		}
		delete(r.podWanted, t.jobID)
	}
	return nil
}

func (r *siteRelay) close(t *siteTransfer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t.closed = true
	// A sender that attached as the receiver gave up is told so.
	select {
	case s := <-t.attach:
		s.done <- errRelayNoTransfer
	default:
	}
	if r.transfers[t.id] != t {
		return
	}
	delete(r.transfers, t.id)
	r.perOwner[t.owner]--
	if r.perOwner[t.owner] <= 0 {
		delete(r.perOwner, t.owner)
	}
	r.total--
}

// find returns the transfer id when check accepts it for the request
// at hand (owner, job, file).
func (r *siteRelay) find(id string, check func(*siteTransfer) bool) (*siteTransfer, error) {
	r.mu.Lock()
	t := r.transfers[id]
	r.mu.Unlock()
	if t == nil || !check(t) {
		return nil, errRelayNoTransfer
	}
	return t, nil
}

// wantedFor returns the owner's inputs waiting for a sender that have
// not been offered in the last siteRelayReoffer, and marks them offered.
func (r *siteRelay) wantedFor(owner string, now time.Time) []siteagent.WantedInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []siteagent.WantedInput
	for _, t := range r.transfers {
		if t.owner != owner || !t.input || t.taken || now.Sub(t.offeredAt) < siteRelayReoffer {
			continue
		}
		t.offeredAt = now
		out = append(out, siteagent.WantedInput{
			Transfer: t.id, Cluster: t.cluster, Key: t.key, N: t.n, Name: t.name,
			Size: t.size, SHA256: t.sha256, Expires: t.expires,
		})
	}
	return out
}

// waitWanted registers a wanted long-poll for owner, within the limit,
// and returns a channel closed when an input is wanted.
func (r *siteRelay) waitWanted(owner string) (<-chan struct{}, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.polls == nil {
		r.polls = map[string]int{}
		r.wanted = map[string][]chan struct{}{}
	}
	if r.polls[owner] >= siteWantedPolls {
		return nil, nil, errRelayBusy
	}
	r.polls[owner]++
	ch := make(chan struct{})
	r.wanted[owner] = append(r.wanted[owner], ch)
	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.polls[owner]--
		if r.polls[owner] <= 0 {
			delete(r.polls, owner)
		}
		list := r.wanted[owner]
		for i, c := range list {
			if c == ch {
				r.wanted[owner] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(r.wanted[owner]) == 0 {
			delete(r.wanted, owner)
		}
	}, nil
}

// wantedOutputsFor returns job jobID's outputs waiting for its pod to
// send them that have not been offered in the last siteRelayReoffer,
// and marks them offered.
func (r *siteRelay) wantedOutputsFor(jobID int64, now time.Time) []siteagent.WantedOutput {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []siteagent.WantedOutput
	for _, t := range r.transfers {
		if !t.pod || t.jobID != jobID || t.taken || now.Sub(t.offeredAt) < siteRelayReoffer {
			continue
		}
		t.offeredAt = now
		out = append(out, siteagent.WantedOutput{Transfer: t.id, N: t.n, Name: t.name, Size: t.size,
			SHA256: t.sha256, Expires: t.expires})
	}
	return out
}

// waitPodWanted registers a pod's output long-poll for job jobID,
// within siteWantedPolls, and returns a channel closed when an output
// is wanted.
func (r *siteRelay) waitPodWanted(jobID int64) (<-chan struct{}, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.podPolls == nil {
		r.podPolls = map[int64]int{}
		r.podWanted = map[int64][]chan struct{}{}
	}
	if r.podPolls[jobID] >= siteWantedPolls {
		return nil, nil, errRelayBusy
	}
	r.podPolls[jobID]++
	ch := make(chan struct{})
	r.podWanted[jobID] = append(r.podWanted[jobID], ch)
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.podPolls[jobID]--
			if r.podPolls[jobID] <= 0 {
				delete(r.podPolls, jobID)
			}
			list := r.podWanted[jobID]
			for i, c := range list {
				if c == ch {
					r.podWanted[jobID] = append(list[:i], list[i+1:]...)
					break
				}
			}
			if len(r.podWanted[jobID]) == 0 {
				delete(r.podWanted, jobID)
			}
		})
	}, nil
}

// errRelayDigest is a file whose bytes do not match the manifest.
var errRelayDigest = errors.New("the file sent does not match its listed SHA-256")

// receive waits for the transfer's sender and copies its body into w.
// It returns the outcome it also reports to the sender; nil means the
// receiver has every byte. When it returns errRelayPeerTimeout or an
// error before the first byte, nothing has been written to w.
func (r *siteRelay) receive(ctx context.Context, w http.ResponseWriter, t *siteTransfer) (wrote bool, err error) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(siteRelayPeerWait + siteRelayIdle))
	timer := time.NewTimer(time.Until(t.expires))
	defer timer.Stop()
	var s *siteSender
	select {
	case s = <-t.attach:
	case <-timer.C:
		return false, errRelayPeerTimeout
	case <-ctx.Done():
		return false, ctx.Err()
	}
	wrote, err = pipe(w, rc, s, t.size, t.sha256)
	// A transfer is used once: gone before the sender hears, so a
	// second send finds no transfer rather than this one still taken.
	r.close(t)
	s.done <- err
	return wrote, err
}

var errRelayPeerTimeout = errors.New("the other side did not start sending in time")

// pipe copies size bytes from the sender to w, holding back the last
// block until the whole file's digest is checked.
func pipe(w http.ResponseWriter, rc *http.ResponseController, s *siteSender, size int64, sum string) (wrote bool, err error) {
	h := sha256.New()
	buf := make([]byte, siteRelayBuffer)
	var held []byte // read, hashed, not yet written
	var got int64
	writeHeader := func() {
		if wrote {
			return
		}
		wrote = true
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set(siteagent.HeaderContentSHA256, sum)
		w.WriteHeader(http.StatusOK)
	}
	flush := func(p []byte) error {
		writeHeader()
		_ = rc.SetWriteDeadline(time.Now().Add(siteRelayIdle))
		if _, err := w.Write(p); err != nil {
			return fmt.Errorf("the receiver stopped reading: %w", err)
		}
		return nil
	}
	for {
		if s.deadline != nil {
			s.deadline(time.Now().Add(siteRelayIdle))
		}
		n, rerr := s.body.Read(buf)
		if n > 0 {
			got += int64(n)
			if got > size {
				return wrote, fmt.Errorf("the sender sent more than the %d bytes listed", size)
			}
			h.Write(buf[:n])
			if len(held) > 0 {
				if err := flush(held); err != nil {
					return wrote, err
				}
			}
			held = append(held[:0], buf[:n]...)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return wrote, fmt.Errorf("the sender stopped sending after %d of %d bytes: %w", got, size, rerr)
		}
	}
	if got != size {
		return wrote, fmt.Errorf("the sender sent %d of the %d bytes listed", got, size)
	}
	if hex.EncodeToString(h.Sum(nil)) != sum {
		return wrote, errRelayDigest
	}
	if err := flush(held); err != nil {
		return wrote, err
	}
	_ = rc.Flush()
	return true, nil
}

// send hands the request's body to transfer t and waits for the
// receiver to finish with it. The caller has set the body's limit.
func (r *siteRelay) send(w http.ResponseWriter, req *http.Request, t *siteTransfer) error {
	rc := http.NewResponseController(w)
	s := &siteSender{
		body: req.Body,
		deadline: func(d time.Time) {
			_ = rc.SetReadDeadline(d)
		},
		done: make(chan error, 1),
	}
	r.mu.Lock()
	if t.closed {
		r.mu.Unlock()
		return errRelayNoTransfer
	}
	if t.taken {
		r.mu.Unlock()
		return errRelayTaken
	}
	t.taken = true
	t.attach <- s
	r.mu.Unlock()
	// The receiver reads this body; the answer to the sender waits for
	// it, however long the file takes.
	_ = rc.SetWriteDeadline(time.Time{})
	select {
	case err := <-s.done:
		_ = rc.SetWriteDeadline(time.Now().Add(siteRelayIdle))
		_ = rc.SetReadDeadline(time.Time{})
		return err
	case <-req.Context().Done():
		return req.Context().Err()
	}
}
