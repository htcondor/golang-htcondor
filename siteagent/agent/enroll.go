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

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// EnrollResult is what an enrollment ended with.
type EnrollResult struct {
	Cluster string
	Owner   string
	// SessionID is the session enrollment opened; the agent started
	// next continues it. Empty when an agent running on this host was
	// left to open it.
	SessionID string
	// Saved is when the credentials were saved.
	Saved time.Time
	// BatchSystem is the batch system the person chose when none was
	// found, to be kept; "" when they chose none, or were not asked.
	BatchSystem string
}

// Enroll signs the agent in: it runs the probes, starts the server's
// device grant with what it found, shows the person the code to
// approve, waits, keeps the refresh token, opens a session and sends
// the probe report.
func Enroll(ctx context.Context, cfg Config) (*EnrollResult, error) {
	cfg.defaults()
	log := cfg.Logger
	cl := cfg.client()

	_, _ = fmt.Fprintln(cfg.Out, "Looking at this host (batch system, partitions, accounts, filesystems)...")
	cfg.Limiter.Record(OpProbe, time.Now())
	report := cfg.Prober.Run(ctx, nil)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The one time the person is sure to be here: before the code, and
	// before the agent goes into the background.
	chosen := ""
	if report.Platform.BatchSystem == "" && cfg.Prober.BatchSystem == "" {
		if cfg.Ask == nil {
			_, _ = fmt.Fprint(cfg.Out, noBatchSystemNote)
		} else {
			_, _ = fmt.Fprint(cfg.Out, noBatchSystemText)
			yes, err := cfg.Ask("Run jobs directly on this host? [y/N] ")
			if err != nil {
				return nil, fmt.Errorf("reading the answer: %w", err)
			}
			if yes {
				chosen = siteagent.BatchSystemLocal
				cfg.Prober.BatchSystem = chosen
				report = cfg.Prober.Run(ctx, nil)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				_, _ = fmt.Fprintln(cfg.Out, "\nJobs will run on this host directly.")
			} else {
				_, _ = fmt.Fprintln(cfg.Out, "\nEnrolling without a batch system; the agent cannot run jobs here until it has one.")
			}
		}
	}
	er := siteagent.EnrollmentReport{
		Platform:         report.Platform,
		SuggestedCluster: SuggestClusterName(report.Platform.Host),
	}

	md, err := cl.Discover(ctx)
	if err != nil {
		return nil, err
	}
	da, err := cl.StartDeviceAuthorization(ctx, md, er)
	if err != nil {
		return nil, err
	}
	printCode(cfg, da, er)

	tok, err := cl.PollDeviceToken(ctx, md, da, cfg.pollInterval)
	switch {
	case errors.Is(err, siteagent.ErrAccessDenied):
		return nil, errors.New("the sign-in was denied, so the agent is not enrolled")
	case errors.Is(err, siteagent.ErrCodeExpired):
		return nil, errors.New("the code expired before it was approved; run enroll again for a new one")
	case err != nil:
		return nil, err
	}
	if tok.RefreshToken == "" {
		return nil, errors.New("the server signed the agent in but gave it no refresh token, so it could not stay signed in; ask the server's administrator")
	}
	res := &EnrollResult{SessionID: NewSessionID(), BatchSystem: chosen}
	if err := cfg.Store.Save(cfg.Server, CredEntry{RefreshToken: tok.RefreshToken}); err != nil {
		return nil, fmt.Errorf("the sign-in was approved, but saving it failed: %w", err)
	}
	res.Saved = time.Now()
	log.Info("enrolled; credentials saved", "server", cfg.Server, "file", cfg.Store.Path)
	if cfg.noSession || (cfg.agentRunning != nil && cfg.agentRunning()) {
		res.SessionID = ""
		return res, nil
	}

	cl.Tokens = cfg.tokenSource(cl, md, *tok)
	sr, err := cl.Session(ctx, siteagent.SessionRequest{SessionID: res.SessionID, Platform: report.Platform})
	if err != nil {
		return nil, classify(err)
	}
	res.Cluster, res.Owner = sr.Cluster, sr.Owner
	if err := cfg.Store.SetIdentity(cfg.Server, sr.Cluster, sr.Owner); err != nil {
		log.Warn("could not record the cluster name with the credentials", "error", err)
	}
	if err := cl.PostProbe(ctx, report); err != nil {
		// The agent sends a report again whenever the server asks.
		log.Warn("could not send the probe report", "error", err)
	} else {
		cfg.saveProbeReport(report)
	}
	_, _ = fmt.Fprintf(cfg.Out, "\nEnrolled: this agent serves cluster %q for %s.\n", sr.Cluster, sr.Owner)
	return res, nil
}

func printCode(cfg Config, da *siteagent.DeviceAuthorization, er siteagent.EnrollmentReport) {
	link := da.VerificationURI
	if da.VerificationURIComplete != "" {
		link = da.VerificationURIComplete
	}
	_, _ = fmt.Fprintf(cfg.Out, "\nTo approve this agent, open this page in a browser where you are signed in to %s:\n\n", cfg.Server)
	_, _ = fmt.Fprintf(cfg.Out, "    %s\n\n", link)
	_, _ = fmt.Fprintf(cfg.Out, "and check that it shows the code\n\n    %s\n\n", da.UserCode)
	_, _ = fmt.Fprintf(cfg.Out, "The page will show this agent as %s on %s", er.Platform.User, er.Platform.Host)
	if er.SuggestedCluster != "" {
		_, _ = fmt.Fprintf(cfg.Out, ", suggesting the cluster name %q", er.SuggestedCluster)
	}
	_, _ = fmt.Fprintln(cfg.Out, ".")
	if da.ExpiresIn > 0 {
		_, _ = fmt.Fprintf(cfg.Out, "The code expires in %s. ", (time.Duration(da.ExpiresIn) * time.Second).Round(time.Second))
	}
	_, _ = fmt.Fprintln(cfg.Out, "Waiting for approval...")
}

// ConflictError means another agent holds the cluster's lease.
type ConflictError struct {
	Conflict *siteagent.SessionConflict
	Err      error
}

func (e *ConflictError) Error() string {
	c := e.Conflict
	msg := "another agent is serving this cluster"
	if c.Host != "" {
		msg += ", on " + c.Host
	}
	if !c.Since.IsZero() {
		msg += ", since " + c.Since.Local().Format(time.RFC1123)
	}
	if !c.Expires.IsZero() {
		msg += "; its lease runs until " + c.Expires.Local().Format(time.RFC1123)
	}
	return msg + ". Stop that agent (" + commandName + " stop, on that host), or wait for its lease to run out, and start this one again."
}

func (e *ConflictError) Unwrap() error { return e.Err }

// classify turns the answers that end the agent into their errors; any
// other error is returned as is, to be retried. Only a session answer
// says who holds the cluster: any other 409 (a claim after this
// session's lease lapsed, a result for a task no longer this session's)
// ends at most the connection, and the reconnect either reopens the
// session or meets the other agent's lease here.
func classify(err error) error {
	var ae *siteagent.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Conflict != nil {
		return &ConflictError{Conflict: ae.Conflict, Err: err}
	}
	return err
}

// fatal reports whether err ends the agent rather than its connection.
func fatal(err error) bool {
	var ce *ConflictError
	return errors.As(err, &ce) ||
		errors.Is(err, siteagent.ErrReauthRequired) ||
		errors.Is(err, ErrCredentialsReplaced) ||
		errors.Is(err, ErrNotEnrolled)
}
