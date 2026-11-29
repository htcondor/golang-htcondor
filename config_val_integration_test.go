package htcondor

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"

	"github.com/htcondor/golang-htcondor/tracehook"
)

// TestConfigValAndNamesIntegration checks the reply shapes ConfigValInfo
// and ConfigNames parse against a real schedd: the extended DC_CONFIG_VAL
// reply for a set, a defaulted, a subsystem-qualified and an unknown
// parameter; and ?names, which matches without case, returns qualified
// names as written, leaves out parameters nobody set that have no
// default, and refuses a pattern it cannot compile.
//
// It also pins that daemon core serves one DC_CONFIG_VAL per connection,
// which is why a reading of many knobs cannot share one.
//
//nolint:gocyclo // one harness, many facts about it
func TestConfigValAndNamesIntegration(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	harness := SetupCondorHarnessWithConfig(t, `
MAX_JOBS_PER_OWNER = 77
SUBMIT_REQUIREMENT_NAMES = MinMem
SUBMIT_REQUIREMENT_MinMem = RequestMemory > 1
SCHEDD.SUBMIT_REQUIREMENT_MinMem_REASON = "too small"
CFGVAL_TEST_INDIRECT = $(MAX_JOBS_PER_OWNER)0
`)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	schedd := harnessSchedd(t, harness)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	set, err := schedd.ConfigValInfo(ctx, "MAX_JOBS_PER_OWNER")
	if err != nil {
		t.Fatal(err)
	}
	if set.Value != "77" || !set.Defined || set.FromDefault() || set.NameUsed != "MAX_JOBS_PER_OWNER" ||
		set.Unexpanded != "77" || set.Default == "" || !strings.Contains(set.Location, "condor_config") {
		t.Errorf("a set parameter: %+v", set)
	}

	def, err := schedd.ConfigValInfo(ctx, "MAX_JOBS_SUBMITTED")
	if err != nil {
		t.Fatal(err)
	}
	if !def.FromDefault() || def.Value == "" || def.Default == "" {
		t.Errorf("a defaulted parameter: %+v", def)
	}

	qualified, err := schedd.ConfigValInfo(ctx, "SUBMIT_REQUIREMENT_MINMEM_REASON")
	if err != nil {
		t.Fatal(err)
	}
	if qualified.Value != `"too small"` || qualified.NameUsed != "SCHEDD.SUBMIT_REQUIREMENT_MINMEM_REASON" {
		t.Errorf("a subsystem-qualified parameter: %+v", qualified)
	}

	indirect, err := schedd.ConfigValInfo(ctx, "CFGVAL_TEST_INDIRECT")
	if err != nil {
		t.Fatal(err)
	}
	if indirect.Value != "770" || indirect.Unexpanded != "$(MAX_JOBS_PER_OWNER)0" {
		t.Errorf("the value is expanded by the daemon, the raw form is not: %+v", indirect)
	}

	unknown, err := schedd.ConfigValInfo(ctx, "CFGVAL_TEST_NO_SUCH_KNOB")
	if err != nil {
		t.Fatal(err)
	}
	if unknown.Defined || unknown.Value != "" || unknown.Location != "" {
		t.Errorf("an unknown parameter: %+v", unknown)
	}
	if v, ok, err := schedd.ConfigVal(ctx, "MAX_JOBS_PER_OWNER"); err != nil || !ok || v != "77" {
		t.Errorf("ConfigVal = %q, %v, %v", v, ok, err)
	}

	names, err := schedd.ConfigNames(ctx,
		`^([^.]+\.)?(submit_requirement_.+|MAX_JOBS_PER_OWNER|MAX_JOBS_SUBMITTED|JOB_DEFAULT_REQUESTGPUS|CFGVAL_TEST_NO_SUCH_KNOB)$`)
	if err != nil {
		t.Fatal(err)
	}
	upper := make([]string, len(names))
	for i, n := range names {
		upper[i] = strings.ToUpper(n)
	}
	for _, want := range []string{"SUBMIT_REQUIREMENT_NAMES", "SUBMIT_REQUIREMENT_MINMEM",
		"SCHEDD.SUBMIT_REQUIREMENT_MINMEM_REASON", "MAX_JOBS_PER_OWNER", "MAX_JOBS_SUBMITTED"} {
		if !slices.Contains(upper, want) {
			t.Errorf("?names lacks %s: %v", want, names)
		}
	}
	for _, absent := range []string{"SUBMIT_REQUIREMENT_MINMEM_IS_WARNING", "JOB_DEFAULT_REQUESTGPUS", "CFGVAL_TEST_NO_SUCH_KNOB"} {
		if slices.Contains(upper, absent) {
			t.Errorf("?names has %s, which nobody set and has no default: %v", absent, names)
		}
	}

	none, err := schedd.ConfigNames(ctx, `^CFGVAL_TEST_NO_SUCH_KNOB$`)
	if err != nil || len(none) != 0 {
		t.Errorf("no match: %v, %v", none, err)
	}
	if _, err := schedd.ConfigNames(ctx, `^(unclosed`); err == nil || !strings.Contains(err.Error(), "!error:regex") {
		t.Errorf("a bad pattern: %v", err)
	}

	// One command per connection: a follow-on DC_CONFIG_VAL on the
	// connection that carried the first is never answered.
	sec, err := GetSecurityConfigOrDefault(ctx, schedd.cfg, int(commands.DC_CONFIG_VAL), "CLIENT", schedd.address)
	if err != nil {
		t.Fatal(err)
	}
	c, err := tracehook.ConnectAndAuthenticate(ctx, schedd.address, sec)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ask := func(name string, followOn bool) (string, error) {
		req := message.NewMessageForStream(c.GetStream())
		if followOn {
			if err := req.PutInt(ctx, commands.DC_CONFIG_VAL); err != nil {
				return "", err
			}
		}
		if err := req.PutString(ctx, name); err != nil {
			return "", err
		}
		if err := req.FinishMessage(ctx); err != nil {
			return "", err
		}
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		defer rcancel()
		resp := message.NewMessageFromStream(c.GetStream())
		v, err := resp.GetString(rctx)
		if err == nil {
			_, err = readRemainingStrings(rctx, resp, 4)
		}
		return v, err
	}
	if v, err := ask("MAX_JOBS_PER_OWNER", false); err != nil || v != "77" {
		t.Fatalf("first command: %q, %v", v, err)
	}
	if v, err := ask("MAX_JOBS_SUBMITTED", true); err == nil {
		t.Errorf("the schedd answered a follow-on command on the same connection (%q); "+
			"a reading could share connections", v)
	}
}

// harnessSchedd is the harness's schedd, located through its collector.
func harnessSchedd(t *testing.T, harness *CondorTestHarness) *Schedd {
	t.Helper()
	addr := harness.GetCollectorAddr()
	addr = strings.TrimPrefix(addr, "<")
	if i := strings.Index(addr, "?"); i > 0 {
		addr = addr[:i]
	}
	addr = strings.TrimSuffix(addr, ">")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var saddr string
	for saddr == "" {
		ads, err := NewCollector(addr).QueryAds(ctx, "Schedd", "")
		if err == nil && len(ads) > 0 {
			if e, ok := ads[0].Lookup("MyAddress"); ok {
				saddr, _ = e.Eval(nil).StringValue()
			}
		}
		if saddr == "" {
			select {
			case <-ctx.Done():
				t.Fatalf("no schedd ad: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return NewSchedd(harness.scheddName, saddr)
}
