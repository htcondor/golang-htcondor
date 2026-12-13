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

package agent

// A job's credential. A job whose description asks for one gets an
// IDTOKEN for the access point in its directory before it is submitted,
// and a new one each time half the last one's life is gone, for as long
// as it is queued or running. Each comes by token exchange; the server
// decides whether the job still gets one, and the agent only asks in
// time. The file goes when the job ends, and never comes back as an
// output.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

const (
	// credentialCheck is how often the agent looks at its jobs'
	// credentials.
	credentialCheck = 5 * time.Minute
	// credentialRetry is how long after a refusal it asks again for
	// that job: the access point's GAHP may be back by then.
	credentialRetry = 15 * time.Minute
	// credentialAhead renews a credential with this little left,
	// whatever its life, so a short one is not left to the last check.
	credentialAhead = 3 * credentialCheck
	// credentialExchangeTimeout bounds one exchange.
	credentialExchangeTimeout = time.Minute
)

// tokenTimes reads a JWT's iat and exp, without checking its signature:
// the agent only decides when to ask for a new one.
func tokenTimes(raw []byte) (issued, expires time.Time, ok bool) {
	parts := strings.Split(strings.TrimSpace(string(raw)), ".")
	if len(parts) != 3 {
		return time.Time{}, time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	var claims struct {
		IAT int64 `json:"iat"`
		EXP int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.EXP == 0 {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(claims.IAT, 0), time.Unix(claims.EXP, 0), true
}

// credentialDue reports whether a credential issued and expiring then
// wants replacing now: half its life gone, or less than credentialAhead
// left.
func credentialDue(issued, expires, now time.Time) bool {
	left := expires.Sub(now)
	if left <= credentialAhead {
		return true
	}
	if issued.IsZero() || !issued.Before(expires) {
		return false
	}
	return left <= expires.Sub(issued)/2
}

// credentialLoop keeps the credentials of the jobs that have one until
// ctx is done.
func (m *jobManager) credentialLoop(ctx context.Context) {
	for {
		m.renewCredentials(ctx, time.Now())
		m.renewTransferTokens(ctx, time.Now())
		if siteagent.Sleep(ctx, credentialCheck) != nil {
			return
		}
	}
}

// renewCredentials replaces each due credential once.
func (m *jobManager) renewCredentials(ctx context.Context, now time.Time) {
	type due struct {
		key, file  string
		generation int
	}
	var want []due
	m.mu.Lock()
	for _, t := range m.jobs {
		if t.credential == "" || t.final != nil || now.Before(t.credentialAfter) {
			continue
		}
		want = append(want, due{t.key, t.credential, t.generation})
	}
	m.mu.Unlock()
	for _, d := range want {
		if ctx.Err() != nil {
			return
		}
		err := m.renewCredential(ctx, d.key, d.file, d.generation, now)
		if err == nil {
			continue
		}
		if credentialRefused(err) {
			m.mu.Lock()
			if t := m.jobs[d.key]; t != nil {
				t.credentialAfter = now.Add(credentialRetry)
			}
			m.mu.Unlock()
			m.log.Warn("the server refused a job's credential; the job keeps the one it has", "job", d.key,
				"file", d.file, "error", err)
			continue
		}
		m.log.Warn("renewing a job's credential failed; trying again at the next check", "job", d.key, "file", d.file, "error", err)
	}
}

// credentialRefused reports whether err is the server's refusal, which
// stands a while; anything else (the session not open yet, the server
// away) is tried at the next check.
func credentialRefused(err error) bool {
	var ae *siteagent.APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusBadRequest || ae.Status == http.StatusForbidden)
}

// renewCredential replaces one job's credential when it is due.
func (m *jobManager) renewCredential(ctx context.Context, key, file string, generation int, now time.Time) error {
	if pb := m.pods(); pb != nil {
		return m.renewPodCredential(ctx, pb, key, generation, now)
	}
	_, unlock := m.lockKey(key, true)
	defer unlock()
	root, err := m.dirs.open(key, false)
	if errors.Is(err, errNoJobDir) {
		return nil // no directory: nothing queued or running to keep one for
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if raw, err := root.ReadFile(file); err == nil {
		if issued, expires, ok := tokenTimes(raw); ok && !credentialDue(issued, expires, now) {
			return nil
		}
	}
	m.mu.Lock()
	t := m.jobs[key]
	ended := t == nil || t.final != nil || t.credentialGone || t.generation != generation
	m.mu.Unlock()
	if ended {
		return nil
	}
	return m.fetchCredential(ctx, root, key, file, generation)
}

// fetchCredential exchanges for a job's credential and writes it. The
// exchange is bounded: the job's lock is held through it, and the job's
// end waits on that lock.
func (m *jobManager) fetchCredential(ctx context.Context, root *os.Root, key, file string, generation int) error {
	ectx, cancel := context.WithTimeout(ctx, credentialExchangeTimeout)
	defer cancel()
	cred, err := m.cl.ExchangeJobCredential(ectx, m.sessionID, key, generation)
	if err != nil {
		return err
	}
	if err := writeRootFile(root, file, []byte(cred.Token+"\n"), 0o600); err != nil {
		return err
	}
	m.log.Info("wrote a job's credential", "job", key, "file", file, "expires", cred.Expiry.UTC().Format(time.RFC3339))
	return nil
}
