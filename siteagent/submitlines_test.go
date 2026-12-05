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

package siteagent

import (
	"slices"
	"strings"
	"testing"
)

func TestParseSubmitLine(t *testing.T) {
	for _, c := range []struct{ line, name, value string }{
		{`+ProjectName = "chtc"`, "+ProjectName", `"chtc"`},
		{`MY.Foo=1`, "MY.Foo", "1"},
		{"accounting_group = group_physics", "accounting_group", "group_physics"},
		{"requirements = HasSingularity && Memory > 1024", "requirements", "HasSingularity && Memory > 1024"},
		{"request_disk = 10GB", "request_disk", "10GB"},
		{`+Note = "a = b"`, "+Note", `"a = b"`},
	} {
		name, value, err := ParseSubmitLine(c.line)
		if err != nil || name != c.name || value != c.value {
			t.Errorf("%q: %q %q %v", c.line, name, value, err)
		}
	}
	for line, want := range map[string]string{
		"executable = /bin/sh":                 "the agent sets it",
		"Initial_Dir = /tmp":                   "the agent sets it",
		"+Cmd = \"/bin/sh\"":                   "the agent sets it",
		"MY.Iwd = \"/tmp\"":                    "the agent sets it",
		"should_transfer_files = NO":           "files move",
		"transfer_input_files = /etc/hosts":    "files move",
		"log = /tmp/x":                         "could no longer follow",
		"queue = 5":                            "could no longer follow",
		"hold = true":                          "could no longer follow",
		"+SiteAgentKey = \"x\"":                "marks its jobs",
		"+Requirements = true":                 "requirements = ...",
		"include : /etc/hosts":                 "not name = value",
		"include = /etc/hosts":                 "name = value lines",
		"+Foo = $ENV(HOME)":                    "macro",
		"+Foo = $(Cluster)":                    "macro",
		"+Foo = 1 \\":                          "backslash",
		"queue":                                "not name = value",
		"+Foo =":                               "no value",
		"a == b":                               "not name = value",
		"name @=end":                           "not name = value",
		"+Foo = \"x\"\n+Bar = 1":               "line break",
		"foo bar = 1":                          "not name = value",
		strings.Repeat("+A = 1", 200):          "longer than",
		"allowed_execute_duration = 999999999": "the agent sets it",
		// Attribute names condor_submit takes bare.
		"TransferOut = false":    "files move",
		"TransferErr = false":    "files move",
		"LeaveJobInQueue = true": "could no longer follow",
		"UserLog = /tmp/l":       "could no longer follow",
		"RequestCpus = 64":       "the agent sets it",
		"arguments2 = \"a b\"":   "the agent sets it",
		"stdin = /dev/zero":      "the agent sets it",
		"stdout = x":             "the agent sets it",
		"stderr = x":             "the agent sets it",
		"job_iwd = /tmp":         "the agent sets it",
		"output_destination = x": "files move",
		"output_directory = x":   "files move",
		"cron_minute = 5":        "could no longer follow",
		"cron_prep_time = 5":     "could no longer follow",
		"deferral_time = 1":      "could no longer follow",
		"deferral_window = 1":    "could no longer follow",
		"deferral_prep_time = 1": "could no longer follow",
		"+DeferralTime = 1":      "could no longer follow",
	} {
		if _, _, err := ParseSubmitLine(line); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", line, err, want)
		}
	}
}

func TestSplitAndCheckSubmitLines(t *testing.T) {
	got := SplitSubmitLines(`+ProjectName = "chtc"\naccounting_group = g` + "\n\n  request_disk = 1GB  \r\n")
	if !slices.Equal(got, []string{`+ProjectName = "chtc"`, "accounting_group = g", "request_disk = 1GB"}) {
		t.Fatalf("%q", got)
	}
	if err := CheckSubmitLines(got); err != nil {
		t.Fatal(err)
	}
	for _, twice := range [][]string{{"+A = 1", "+a = 2"}, {"+ProjectName = 1", "MY.projectname = 2"},
		{"+ProjectName = 1", "ProjectName = 2"}} {
		if err := CheckSubmitLines(twice); err == nil || !strings.Contains(err.Error(), "twice") {
			t.Errorf("%q: %v", twice, err)
		}
	}
	// requirements stays allowed bare: the agent adds it to its own.
	if _, _, err := ParseSubmitLine("Requirements = HasSingularity"); err != nil {
		t.Errorf("requirements: %v", err)
	}
	many := make([]string, MaxExtraArgs+1)
	for i := range many {
		many[i] = "+A" + strings.Repeat("x", i) + " = 1"
	}
	if err := CheckSubmitLines(many); err == nil {
		t.Fatal("too many lines accepted")
	}
}

func TestBatchDirectivesSubmitLines(t *testing.T) {
	b := BatchDirectives{SubmitLines: []string{`+ProjectName = "chtc"`}}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckFor(BatchSystemHTCondor); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckFor(""); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckFor(BatchSystemSlurm); err == nil || !strings.Contains(err.Error(), "runs slurm") {
		t.Fatalf("slurm: %v", err)
	}
	b.ExtraArgs = []string{"--qos=low"}
	if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("both: %v", err)
	}
	b.SubmitLines = nil
	if err := b.CheckFor(BatchSystemHTCondor); err == nil || !strings.Contains(err.Error(), "runs HTCondor") {
		t.Fatalf("htcondor: %v", err)
	}
	if err := b.CheckFor(BatchSystemSlurm); err != nil {
		t.Fatal(err)
	}
	bad := BatchDirectives{SubmitLines: []string{"executable = /bin/sh"}}
	if err := bad.Validate(); err == nil {
		t.Fatal("a refused submit line passed Validate")
	}
}
