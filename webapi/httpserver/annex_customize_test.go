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

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

func customizePath(cluster, annexName string) string {
	q := url.Values{"cluster": {cluster}}
	if annexName != "" {
		q.Set("annex", annexName)
	}
	return annexCustomizePath + "?" + q.Encode()
}

// launch launches an annex and returns the response.
func (f *annexFixture) launch(t *testing.T, auth func(*http.Request), req AnnexLaunchRequest) AnnexLaunchResponse {
	t.Helper()
	status, raw := f.do(t, auth, http.MethodPost, annexPath, req)
	if status != http.StatusCreated {
		t.Fatalf("launch: %d %s", status, raw)
	}
	return decodeAs[AnnexLaunchResponse](t, raw)
}

// spoolOf is the spool of job id.
func (f *annexFixture) spoolOf(t *testing.T, id string) fakeschedd.Spool {
	t.Helper()
	for _, sp := range f.schedd.Spools() {
		if slices.Contains(sp.IDs, id) {
			return sp
		}
	}
	t.Fatalf("no spool of %s", id)
	return fakeschedd.Spool{}
}

// A launch that brings a customization uses it and saves it for the
// annex; the next launch of that annex, bringing none, uses the saved
// one; one that brings an empty one clears it.
func TestAnnexLaunchCustomizeSavesAndUsesIt(t *testing.T) { //nolint:gocyclo // one annex, launched three ways
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	custom := &annex.Customization{
		JobAttributes: map[string]string{"ProjectName": `"PATh-Thing"`},
		BatchArgs:     "--qos=high",
		ExecuteConfig: "STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\nProjectName = \"PATh-Thing\"",
	}
	resp := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil", Customize: custom})
	if resp.Customize == nil || resp.Customize.BatchArgs != "--qos=high" || len(resp.Warnings) != 0 {
		t.Errorf("response: customize %+v, warnings %v", resp.Customize, resp.Warnings)
	}
	ads := submittedAds(t, f.schedd.SubmittedJobs())
	ad := ads[resp.JobIDs[0]]
	for name, want := range map[string]string{
		"ProjectName": "PATh-Thing", "BatchExtraSubmitArgs": "--qos=high", "TransferInput": "idtoken,annex-config",
	} {
		if got := annexAdStr(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if args := glideinArgs(t, ad); args["--config"] != annex.ConfigFile {
		t.Errorf("--config = %q", args["--config"])
	}
	sp := f.spoolOf(t, resp.JobIDs[0])
	i := slices.Index(sp.Names, annex.ConfigFile)
	if i < 0 || string(sp.Contents[i]) != custom.ExecuteConfig+"\n" || sp.Modes[i]&0o077 != 0 {
		t.Errorf("spool of %v: the configuration is missing, altered or readable by others (%v)", sp.IDs, sp.Names)
	}

	status, raw := f.do(t, alice, http.MethodGet, customizePath("agent:anvil", ""), nil)
	got := decodeAs[AnnexCustomization](t, raw)
	if status != http.StatusOK || got.AnnexName != "anvil-alice" || got.JobAttributes["ProjectName"] != `"PATh-Thing"` ||
		got.BatchArgs != "--qos=high" || got.ExecuteConfig != custom.ExecuteConfig+"\n" || got.UpdatedAt == nil {
		t.Errorf("GET after the launch: %d %s", status, raw)
	}

	// No customization in the request: the saved one.
	again := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil"})
	ad = submittedAds(t, f.schedd.SubmittedJobs())[again.JobIDs[0]]
	if annexAdStr(ad, "ProjectName") != "PATh-Thing" || annexAdStr(ad, "BatchExtraSubmitArgs") != "--qos=high" ||
		again.Customize == nil {
		t.Errorf("the saved customization was not used: %v %+v", ad, again.Customize)
	}
	if sp := f.spoolOf(t, again.JobIDs[0]); !slices.Contains(sp.Names, annex.ConfigFile) {
		t.Errorf("no configuration spooled from the saved customization: %v", sp.Names)
	}
	// Another annex name on the same cluster has none.
	other := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil", AnnexName: "other"})
	if ad := submittedAds(t, f.schedd.SubmittedJobs())[other.JobIDs[0]]; annexAdStr(ad, "ProjectName") != "" || other.Customize != nil {
		t.Errorf("annex other got anvil-alice's customization")
	}

	// An empty one replaces it.
	cleared := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil", Customize: &annex.Customization{}})
	ad = submittedAds(t, f.schedd.SubmittedJobs())[cleared.JobIDs[0]]
	if annexAdStr(ad, "ProjectName") != "" || annexAdStr(ad, "TransferInput") != "idtoken" || cleared.Customize != nil {
		t.Errorf("the cleared customization was used: %v", ad)
	}
	_, raw = f.do(t, alice, http.MethodGet, customizePath("agent:anvil", "anvil-alice"), nil)
	if got := decodeAs[AnnexCustomization](t, raw); len(got.JobAttributes) != 0 || got.BatchArgs != "" || got.UpdatedAt == nil {
		t.Errorf("GET after clearing: %s", raw)
	}
}

// A refused customization refuses the launch, naming the field, and
// nothing is submitted or saved; a saved one that no longer passes says
// it was the saved one.
func TestAnnexLaunchCustomizeRefusals(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	for _, tc := range []struct {
		custom      annex.Customization
		field, want string
	}{
		{annex.Customization{JobAttributes: map[string]string{"TargetAnnexName": `"x"`}}, "job_attributes", "TargetAnnexName cannot be set"},
		{annex.Customization{JobAttributes: map[string]string{"remote_Queue": `"x"`}}, "job_attributes", "remote_Queue cannot be set"},
		{annex.Customization{JobAttributes: map[string]string{"ProjectName": `"x`}}, "job_attributes", "not a ClassAd expression"},
		{annex.Customization{BatchArgs: "--partition=debug"}, "batch_args", "--partition is not allowed"},
		{annex.Customization{BatchArgs: "-A other"}, "batch_args", "-A is not allowed"},
	} {
		status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Customize: &tc.custom})
		e := decodeAs[annexFieldError](t, raw)
		if status != http.StatusBadRequest || e.Field != tc.field || !strings.Contains(e.Message, tc.want) {
			t.Errorf("%+v: %d %s", tc.custom, status, raw)
		}
	}
	if subs := f.schedd.SubmittedJobs(); len(subs) != 0 {
		t.Errorf("refused launches submitted %d ads", len(subs))
	}
	_, raw := f.do(t, alice, http.MethodGet, customizePath("agent:anvil", ""), nil)
	if got := decodeAs[AnnexCustomization](t, raw); got.UpdatedAt != nil {
		t.Errorf("a refused launch saved its customization: %s", raw)
	}

	// A row that would not pass today is refused as the saved one.
	if err := f.s.annexCustomizations().put(t.Context(), "alice", "agent:anvil", "anvil-alice",
		annex.Customization{BatchArgs: "--nodes=4"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil"})
	if e := decodeAs[annexFieldError](t, raw); status != http.StatusBadRequest || e.Field != "batch_args" ||
		!strings.Contains(e.Message, "The customization saved for annex anvil-alice: ") {
		t.Errorf("a bad saved customization: %d %s", status, raw)
	}
}

// GET answers what PUT saved, empty before; PUT refuses what a launch
// would, naming the field; TACC refuses batch options.
func TestAnnexCustomizeGetPut(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.bearer(t, "alice")
	status, raw := f.do(t, alice, http.MethodGet, customizePath("agent:anvil", ""), nil)
	empty := decodeAs[AnnexCustomization](t, raw)
	if status != http.StatusOK || empty.Cluster != "agent:anvil" || empty.AnnexName != "anvil-alice" ||
		empty.JobAttributes == nil || len(empty.JobAttributes) != 0 || empty.UpdatedAt != nil {
		t.Errorf("GET before any: %d %s", status, raw)
	}
	if !strings.Contains(string(raw), `"job_attributes":{}`) {
		t.Errorf("an empty customization should list its fields: %s", raw)
	}

	put := annex.Customization{JobAttributes: map[string]string{"ProjectName": `"PATh-Thing"`}, ExecuteConfig: "A = 1"}
	status, raw = f.do(t, alice, http.MethodPut, customizePath("agent:anvil", "mine"), put)
	res := decodeAs[AnnexCustomizeResult](t, raw)
	if status != http.StatusOK || res.AnnexName != "mine" || res.QueuedUpdated != 0 || res.Note == "" || res.UpdatedAt == nil {
		t.Fatalf("PUT: %d %s", status, raw)
	}
	status, raw = f.do(t, alice, http.MethodGet, customizePath("agent:anvil", "mine"), nil)
	if got := decodeAs[AnnexCustomization](t, raw); status != http.StatusOK || got.JobAttributes["ProjectName"] != `"PATh-Thing"` ||
		got.ExecuteConfig != "A = 1\n" || got.BatchArgs != "" {
		t.Errorf("GET after PUT: %d %s", status, raw)
	}

	for _, tc := range []struct {
		path        string
		body        any
		status      int
		field, want string
	}{
		{customizePath("agent:anvil", ""), annex.Customization{BatchArgs: "--mem=4G"}, 400, "batch_args", "--mem is not allowed"},
		{customizePath("tapis:vista", ""), annex.Customization{BatchArgs: "--qos=high"}, 400, "batch_args", "not supported on TACC's clusters"},
		{customizePath("agent:anvil", ""), annex.Customization{JobAttributes: map[string]string{"SiteAnnexName": `"x"`}}, 400, "job_attributes", "SiteAnnexName"},
		{customizePath("anvil", ""), annex.Customization{}, 400, "", "Name the cluster by its id"},
		{customizePath("agent:anvil", "bad name"), annex.Customization{}, 400, "", "is not valid"},
		{customizePath("agent:anvil", ""), map[string]any{"job_attrs": map[string]string{}}, 400, "", "unknown field"},
	} {
		status, raw := f.do(t, alice, http.MethodPut, tc.path, tc.body)
		e := decodeAs[annexFieldError](t, raw)
		if status != tc.status || e.Field != tc.field || !strings.Contains(e.Message, tc.want) {
			t.Errorf("PUT %s %+v: %d %s", tc.path, tc.body, status, raw)
		}
	}
	if status, raw := f.do(t, alice, http.MethodPost, customizePath("agent:anvil", ""), annex.Customization{}); status != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d %s", status, raw)
	}
	// TACC's clusters take the rest.
	status, raw = f.do(t, alice, http.MethodPut, customizePath("tapis:vista", ""), annex.Customization{ExecuteConfig: "A = 1"})
	if status != http.StatusOK {
		t.Errorf("PUT on TACC: %d %s", status, raw)
	}
}

// A PUT sets the job attributes on the annex's glideins that have not
// started, as the caller: not on its running ones, another annex's, or
// another user's.
func TestAnnexCustomizePutEditsOnlyQueuedGlideins(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	mine := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil", Nodes: 3})
	more := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil"})
	other := f.launch(t, alice, AnnexLaunchRequest{Cluster: "agent:anvil", AnnexName: "other"})
	// mine's second node is running, its third finished.
	var cluster, proc int
	if _, err := fmt.Sscanf(mine.JobIDs[0], "%d.%d", &cluster, &proc); err != nil {
		t.Fatal(err)
	}
	if err := f.schedd.SetJobAttr(cluster, 1, "JobStatus", "2"); err != nil {
		t.Fatal(err)
	}
	if err := f.schedd.SetJobAttr(cluster, 2, "JobStatus", "4"); err != nil {
		t.Fatal(err)
	}
	// Bob's glidein of an annex of the same name.
	bobs := fakeschedd.JobAd(900, 0, "bob", 1)
	bobs.InsertAttrBool(annex.Marker, true)
	bobs.InsertAttrString(annex.MarkerName, "anvil-alice")
	bobs.InsertAttrString(annex.MarkerCluster, "agent:anvil")
	f.schedd.AddJobs(bobs)

	status, raw := f.do(t, alice, http.MethodPut, customizePath("agent:anvil", "anvil-alice"),
		annex.Customization{JobAttributes: map[string]string{"ProjectName": `"PATh-Thing"`, "Weight": "2*3"}, BatchArgs: "--qos=high"})
	res := decodeAs[AnnexCustomizeResult](t, raw)
	if status != http.StatusOK || res.QueuedUpdated != 2 || len(res.Warnings) != 0 {
		t.Fatalf("PUT: %d %s", status, raw)
	}
	// Each launch of the annex: its first node's, and the second launch's.
	edits := f.schedd.Edits()
	var ids []string
	for _, e := range edits {
		ids = append(ids, fmt.Sprintf("%d.%d", e.Cluster, e.Proc))
		if e.User != "alice@test.domain" || e.Attrs["ProjectName"] != `"PATh-Thing"` || e.Attrs["Weight"] != "(2 * 3)" {
			t.Errorf("edit %+v, want ProjectName and Weight, by alice", e)
		}
	}
	slices.Sort(ids)
	if want := []string{mine.JobIDs[0], more.JobIDs[0]}; !slices.Equal(ids, want) {
		t.Errorf("edited %v, want %v", ids, want)
	}
	for _, e := range edits {
		if id := fmt.Sprintf("%d.%d", e.Cluster, e.Proc); id == other.JobIDs[0] || id == "900.0" {
			t.Errorf("%s was edited", id)
		}
	}
}

// One user's customizations are theirs: another reads none of them, and
// saving under the same names touches only their own.
func TestAnnexCustomizeIsPerUser(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice, bob := f.bearer(t, "alice"), f.bearer(t, "bob")
	path := customizePath("agent:anvil", "anvil-alice")
	if status, raw := f.do(t, alice, http.MethodPut, path,
		annex.Customization{JobAttributes: map[string]string{"ProjectName": `"alice"`}}); status != http.StatusOK {
		t.Fatalf("alice's PUT: %d %s", status, raw)
	}
	status, raw := f.do(t, bob, http.MethodGet, path, nil)
	if got := decodeAs[AnnexCustomization](t, raw); status != http.StatusOK || len(got.JobAttributes) != 0 || got.UpdatedAt != nil {
		t.Errorf("bob reads alice's: %d %s", status, raw)
	}
	if status, raw := f.do(t, bob, http.MethodPut, path,
		annex.Customization{JobAttributes: map[string]string{"ProjectName": `"bob"`}}); status != http.StatusOK {
		t.Fatalf("bob's PUT: %d %s", status, raw)
	}
	_, raw = f.do(t, alice, http.MethodGet, path, nil)
	if got := decodeAs[AnnexCustomization](t, raw); got.JobAttributes["ProjectName"] != `"alice"` {
		t.Errorf("bob's PUT changed alice's: %s", raw)
	}
	if edits := f.schedd.Edits(); len(edits) != 0 {
		t.Errorf("edits with no glideins queued: %+v", edits)
	}
}
