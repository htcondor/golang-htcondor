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

package annex

// The account lookup on TACC's clusters: a Tapis FORK job on a login
// node that prints the user's $SCRATCH and allocations, as the TACC
// Annex site app's probe.sh did. Submitting it also makes the user's
// Tapis system on that cluster, as a glidein would.

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
)

// AccountScript is the lookup job's executable.
//
//go:embed account.sh
var AccountScript []byte

// Names in the lookup job's sandbox.
const (
	AccountExecutableName = "annex-account.sh"
	AccountOutputFile     = "annex-account.out"
)

// AccountMarker is set on a lookup job; MarkerCluster names its cluster.
const AccountMarker = "SiteAnnexAccountLookup"

// AccountConstraint matches lookup jobs.
var AccountConstraint = AccountMarker + " =?= true"

var (
	scratchPattern    = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,255}$`)
	allocationPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// What taccinfo prints for SUs left and an expiry date.
	allocationFactPattern = regexp.MustCompile(`^[A-Za-z0-9.,:/+-]{1,32}$`)
)

// ValidScratch reports whether p can be given as the $SCRATCH directory
// (empty is none): an absolute path with no empty, "." or ".." part.
func ValidScratch(p string) bool {
	if p == "" {
		return true
	}
	if !scratchPattern.MatchString(p) {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// AccountMax is the most allocations, and the most Slurm accounts, a
// lookup's output may list; the rest are ignored.
const AccountMax = 32

// ValidTapisSystem reports whether s can name the Tapis system to copy
// (empty is the cluster's own).
func ValidTapisSystem(s string) bool { return s == "" || systemPattern.MatchString(s) }

// AccountLookup is everything a lookup job's submit file says.
type AccountLookup struct {
	// ClusterID is the cluster's ID; Title its name for people.
	ClusterID string
	Title     string
	// TapisTenant, CreddService and TapisFrom are a glidein's.
	TapisTenant  string
	CreddService string
	TapisFrom    string
	// TapisSetupRoot is the $SCRATCH to make the user's Tapis system
	// with; empty lets Tapis find it.
	TapisSetupRoot string
}

// SubmitFile is the lookup job's submit file. A finished lookup stays
// in the queue: it is the record of what it found.
func (a *AccountLookup) SubmitFile() (string, error) {
	kind, name := ParseClusterID(a.ClusterID)
	switch {
	case kind != KindTapis || !clusterPattern.MatchString(name):
		return "", fmt.Errorf("the cluster %q is not one of TACC's", a.ClusterID)
	case !tenantPattern.MatchString(a.TapisTenant):
		return "", fmt.Errorf("the Tapis tenant %q cannot be passed to a job", a.TapisTenant)
	case !servicePattern.MatchString(a.CreddService):
		return "", fmt.Errorf("the credd service %q cannot be passed to a job", a.CreddService)
	case !systemPattern.MatchString(a.TapisFrom):
		return "", fmt.Errorf("the Tapis system %q is not valid", a.TapisFrom)
	case !ValidScratch(a.TapisSetupRoot):
		return "", fmt.Errorf("the $SCRATCH directory %q is not valid", a.TapisSetupRoot)
	}
	lines := []string{
		"# Looks up your " + a.Title + " $SCRATCH and allocations, from the HTCondor API server.",
		"# A Tapis FORK job: it runs on a login node and charges no allocation.",
		"universe = grid",
		"grid_resource = batch tapis",
		"executable = " + AccountExecutableName,
		"output = " + AccountOutputFile,
		"error = annex-account.err",
		"log = annex-account.log",
		"batch_name = tacc-account",
		"batch_runtime = 300",
		"leave_in_queue = JobStatus == 4",
		`+remote_TapisJobType = "FORK"`,
		"+remote_TapisBaseUrl = " + adString(a.TapisTenant),
		"+remote_TapisCreddService = " + adString(a.CreddService),
		"+remote_TapisSetupFrom = " + adString(a.TapisFrom),
	}
	if a.TapisSetupRoot != "" {
		lines = append(lines, "+remote_TapisSetupRoot = "+adString(a.TapisSetupRoot))
	}
	lines = append(lines,
		"+"+AccountMarker+" = true",
		"+"+MarkerCluster+" = "+adString(a.ClusterID),
		"+"+MarkerKind+" = "+adString(KindTapis),
		"queue",
		"",
	)
	return strings.Join(lines, "\n"), nil
}

// Allocation is one allocation a lookup found. SUs and Expires are as
// taccinfo prints them; both are empty for a name only Slurm listed.
type Allocation struct {
	Name    string `json:"name"`
	SUs     string `json:"sus,omitempty"`
	Expires string `json:"expires,omitempty"`
}

// Account is what a lookup job printed.
type Account struct {
	Scratch string
	// Allocations are those taccinfo listed, spelled as TACC's sbatch
	// wants them.
	Allocations []Allocation
	// SlurmAccounts are the names Slurm lists, when taccinfo could not be
	// read. Slurm spells them in lowercase, which TACC's sbatch refuses.
	SlurmAccounts []string
}

// ParseAccount reads a lookup job's output: scratch=<path> and
// allocation=<name>|<SUs>|<expires>. Anything else, a value of the wrong
// shape, and anything past AccountMax are ignored. What it keeps is
// copied out of text.
func ParseAccount(text string) Account {
	var out Account
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if v, ok := strings.CutPrefix(line, "scratch="); ok {
			s := strings.TrimRight(strings.TrimSpace(v), "/")
			if s != "" && ValidScratch(s) {
				out.Scratch = strings.Clone(s)
			}
			continue
		}
		v, ok := strings.CutPrefix(line, "allocation=")
		if !ok {
			continue
		}
		parts := strings.SplitN(v, "|", 3)
		if len(parts) != 3 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		if !allocationPattern.MatchString(name) || seen[name] {
			continue
		}
		seen[name] = true
		fact := func(s string) string {
			s = strings.TrimSpace(s)
			if !allocationFactPattern.MatchString(s) {
				return ""
			}
			return strings.Clone(s)
		}
		a := Allocation{Name: strings.Clone(name), SUs: fact(parts[1]), Expires: fact(parts[2])}
		switch {
		case a.SUs == "" && a.Expires == "":
			if len(out.SlurmAccounts) < AccountMax {
				out.SlurmAccounts = append(out.SlurmAccounts, a.Name)
			}
		case len(out.Allocations) < AccountMax:
			out.Allocations = append(out.Allocations, a)
		}
	}
	if len(out.Allocations) > 0 {
		out.SlurmAccounts = nil
	}
	return out
}

// AccountHoldMessage is a held lookup's state in words.
func AccountHoldMessage(title, reason string) string {
	if reason == "" {
		reason = "no reason given"
	}
	switch {
	case strings.Contains(reason, "log in once over SSH"):
		return "Log in to " + title + " over SSH once, then look up your account again. (" + reason + ")"
	case strings.Contains(reason, "asking Tapis for your $SCRATCH"):
		return "TACC could not find your $SCRATCH on " + title + ". Run echo $SCRATCH on a login node and give it " +
			"as your $SCRATCH directory when you launch. (" + reason + ")"
	}
	return "The lookup was stopped: " + reason
}
