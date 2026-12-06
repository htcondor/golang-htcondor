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

// The login node's HTCondor, through the golang-htcondor library: the
// agent runs no HTCondor tool. It reads the HTCondor configuration
// itself, finds the login node's schedd as condor_q does, and talks to
// it and to the pool's collector over CEDAR as the agent's own user.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// condorClient is what the agent asks of the login node's HTCondor.
// Tests replace it.
type condorClient interface {
	// params answers the configuration knobs submit reads
	// (JOB_DEFAULT_REQUEST*, FILESYSTEM_DOMAIN), from the login node's
	// configuration; nil when it cannot be read.
	params() htcondor.SubmitParams
	// submit submits a submit description of one job, the files in its
	// initialdir read where they are (no spooling), and returns the
	// job's cluster id.
	submit(ctx context.Context, description string) (int, error)
	// jobs returns the user's jobs in the queue that match constraint,
	// with the projection's attributes.
	jobs(ctx context.Context, constraint string, projection []string) ([]*classad.ClassAd, error)
	// history returns the user's ended jobs that match constraint: at
	// most limit, the schedd scanning at most scanLimit records.
	history(ctx context.Context, constraint string, projection []string, limit, scanLimit int) ([]*classad.ClassAd, error)
	// act does action to the jobs of ids and returns each one's result.
	act(ctx context.Context, action htcondor.JobAction, ids []string, reason string) (map[string]htcondor.ActionResult, error)
	// slots calls each with every slot ad of the pool that constraint
	// matches (up to maxSlotAds), with the projection's attributes.
	slots(ctx context.Context, constraint string, projection []string, each func(*classad.ClassAd)) error
	// ping authenticates to the schedd and asks whether it would let
	// the agent's user submit and control jobs.
	ping(ctx context.Context) (scheddCheck, error)
}

// scheddCheck is what the readiness check found.
type scheddCheck struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
	User    string `json:"user,omitempty"`
	Method  string `json:"auth_method,omitempty"`
}

// condorReason is the agent's own reason for job removes, holds and
// releases, as the schedd records them.
const condorReason = "by the HTCondor site agent, for its server"

// libCondor is condorClient over the golang-htcondor library.
type libCondor struct {
	// load reads the configuration, once.
	load func() (*config.Config, error)
	once sync.Once
	cfg  *config.Config
	err  error
}

// defaultCondor is the login node's HTCondor, shared by the probes and
// every server's job manager.
var defaultCondor = sync.OnceValue(func() *libCondor { return newLibCondor(nil) })

// newLibCondor reads cfg, or when it is nil the login node's
// configuration from its files ($CONDOR_CONFIG or the default places)
// without the _CONDOR_* environment overrides: an agent started from a
// shell that sets _CONDOR_SCHEDD_NAME and one keepalive restarts from
// cron must find the same schedd. CONDOR_CONFIG, which says where the
// files are, is honored.
func newLibCondor(cfg *config.Config) *libCondor {
	load := func() (*config.Config, error) {
		if cfg != nil {
			return cfg, nil
		}
		return config.NewWithOptions(config.ConfigOptions{NoEnvOverrides: true})
	}
	return &libCondor{load: load}
}

func (l *libCondor) config() (*config.Config, error) {
	l.once.Do(func() {
		l.cfg, l.err = l.load()
		if l.err != nil {
			l.err = fmt.Errorf("reading the HTCondor configuration: %w", l.err)
		}
	})
	return l.cfg, l.err
}

func (l *libCondor) params() htcondor.SubmitParams {
	cfg, err := l.config()
	if err != nil {
		return nil
	}
	return cfg
}

// collector is the pool's collector, from COLLECTOR_HOST.
func (l *libCondor) collector() (*htcondor.Collector, error) {
	cfg, err := l.config()
	if err != nil {
		return nil, err
	}
	host, _ := cfg.Get("COLLECTOR_HOST")
	if strings.TrimSpace(host) == "" {
		return nil, errors.New("the HTCondor configuration sets no COLLECTOR_HOST")
	}
	return htcondor.NewCollector(strings.TrimSpace(host)).WithConfig(cfg), nil
}

// schedd finds the login node's schedd as condor_q does: the schedd
// SCHEDD_HOST names, else the one whose address file is on this host
// (it follows a schedd that restarted), else the collector's ad of the
// local schedd's name. It is found again for each operation; reading the
// address file costs little.
func (l *libCondor) schedd(ctx context.Context) (*htcondor.Schedd, error) {
	cfg, err := l.config()
	if err != nil {
		return nil, err
	}
	get := func(k string) string { v, _ := cfg.Get(k); return strings.TrimSpace(v) }
	if target := htcondor.ParseScheddHost(get("SCHEDD_HOST")); target.IsSet() {
		if addr := target.Address(); addr != "" {
			return htcondor.NewSchedd(target.Name, addr).WithConfig(cfg), nil
		}
		return l.scheddFromCollector(ctx, target.CollectorConstraint(), "the schedd SCHEDD_HOST names")
	}
	name := get("SCHEDD_NAME")
	if name == "" {
		name = get("FULL_HOSTNAME")
	} else if !strings.Contains(name, "@") && get("FULL_HOSTNAME") != "" {
		name += "@" + get("FULL_HOSTNAME")
	}
	if path := htcondor.AddressFilePath(cfg, "SCHEDD"); path != "" {
		if addr, err := htcondor.ReadAddressFile(path); err == nil && addr != "" {
			return htcondor.NewSchedd(name, addr).WithConfig(cfg), nil
		}
	}
	if name == "" {
		return nil, errors.New("cannot find this host's schedd: no address file, and no name to look for")
	}
	return l.scheddFromCollector(ctx, fmt.Sprintf("Name == %q", name), "schedd "+name)
}

func (l *libCondor) scheddFromCollector(ctx context.Context, constraint, what string) (*htcondor.Schedd, error) {
	coll, err := l.collector()
	if err != nil {
		return nil, fmt.Errorf("cannot find %s: %w", what, err)
	}
	ads, _, err := coll.QueryAdsWithOptions(ctx, "ScheddAd", constraint,
		&htcondor.QueryOptions{Limit: 1, Projection: []string{"Name", "MyAddress"}})
	if err != nil {
		return nil, fmt.Errorf("cannot find %s in the collector: %w", what, err)
	}
	if len(ads) == 0 {
		return nil, fmt.Errorf("cannot find %s: the collector has no ad of it", what)
	}
	name, _ := ads[0].EvaluateAttrString("Name")
	addr, _ := ads[0].EvaluateAttrString("MyAddress")
	if addr == "" {
		return nil, fmt.Errorf("cannot find %s: its ad has no address", what)
	}
	cfg, _ := l.config()
	return htcondor.NewSchedd(name, addr).WithConfig(cfg), nil
}

func (l *libCondor) submit(ctx context.Context, description string) (int, error) {
	s, err := l.schedd(ctx)
	if err != nil {
		return 0, err
	}
	ctx = htcondor.WithSubmitParams(ctx, l.params())
	id, err := s.Submit(ctx, description)
	if err != nil {
		return 0, err
	}
	var cluster int
	if _, err := fmt.Sscanf(id, "%d", &cluster); err != nil || cluster <= 0 {
		return 0, fmt.Errorf("the schedd gave the job no cluster id (%q)", id)
	}
	return cluster, nil
}

func (l *libCondor) jobs(ctx context.Context, constraint string, projection []string) ([]*classad.ClassAd, error) {
	s, err := l.schedd(ctx)
	if err != nil {
		return nil, err
	}
	ads, _, err := s.QueryWithOptions(ctx, constraint, &htcondor.QueryOptions{
		Limit: -1, Projection: projection, FetchOpts: htcondor.FetchMyJobs})
	return ads, err
}

func (l *libCondor) history(ctx context.Context, constraint string, projection []string, limit, scanLimit int) ([]*classad.ClassAd, error) {
	s, err := l.schedd(ctx)
	if err != nil {
		return nil, err
	}
	return s.QueryHistoryWithOptions(ctx, constraint, &htcondor.HistoryQueryOptions{
		Source: htcondor.HistorySourceJobHistory, Limit: limit, ScanLimit: scanLimit,
		Projection: projection, Backwards: true, StreamResults: true})
}

func (l *libCondor) act(ctx context.Context, action htcondor.JobAction, ids []string, reason string) (map[string]htcondor.ActionResult, error) {
	s, err := l.schedd(ctx)
	if err != nil {
		return nil, err
	}
	res, err := s.ActOnJobsByID(ctx, action, ids, reason)
	var refused *htcondor.JobActionRefusedError
	if errors.As(err, &refused) && refused.Results != nil {
		return refused.Results.Jobs, nil
	}
	if err != nil {
		return nil, err
	}
	return res.Jobs, nil
}

// maxSlotAds bounds the slot ads one probe reads: well past any pool's.
const maxSlotAds = 200000

func (l *libCondor) slots(ctx context.Context, constraint string, projection []string, each func(*classad.ClassAd)) error {
	coll, err := l.collector()
	if err != nil {
		return err
	}
	ads, _, err := coll.QueryAdsWithOptions(ctx, "StartdAd", constraint,
		&htcondor.QueryOptions{Limit: maxSlotAds, Projection: projection})
	if err != nil {
		return err
	}
	for _, ad := range ads {
		each(ad)
	}
	return nil
}

func (l *libCondor) ping(ctx context.Context) (scheddCheck, error) {
	s, err := l.schedd(ctx)
	if err != nil {
		return scheddCheck{}, err
	}
	c := scheddCheck{Name: s.Name(), Address: s.Address()}
	res, err := s.PingWithOptions(ctx, &htcondor.PingOptions{CheckPermission: htcondor.DCNopWrite})
	if err != nil {
		return c, fmt.Errorf("cannot authenticate to the schedd at %s: %w", s.Address(), err)
	}
	c.User, c.Method = res.User, res.AuthMethod
	if !res.Authorized {
		reason := res.Reason
		if reason == "" {
			reason = "it does not authorize " + res.User + " to submit jobs"
		}
		return c, fmt.Errorf("the schedd at %s will not take jobs from the agent: %s", s.Address(), reason)
	}
	return c, nil
}
