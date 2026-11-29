//go:build integration

package appolicy

import (
	"context"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// countingSchedd counts the DC_CONFIG_VAL commands a reading sends a real
// schedd. With plain set it hides ConfigNames and ConfigValInfo, so the
// reading asks for every knob by value alone, as it did before them.
type countingSchedd struct {
	s     *htcondor.Schedd
	calls atomic.Int64
}

func (c *countingSchedd) ConfigVal(ctx context.Context, name string) (string, bool, error) {
	c.calls.Add(1)
	return c.s.ConfigVal(ctx, name)
}

type listingSchedd struct{ countingSchedd }

func (c *listingSchedd) ConfigNames(ctx context.Context, pattern string) ([]string, error) {
	c.calls.Add(1)
	return c.s.ConfigNames(ctx, pattern)
}

func (c *listingSchedd) ConfigValInfo(ctx context.Context, name string) (htcondor.ConfigValue, error) {
	c.calls.Add(1)
	return c.s.ConfigValInfo(ctx, name)
}

// TestListingReadingIntegration reads a real schedd's policy twice --
// asking for every knob, and asking ?names first and only for what it
// lists -- and checks the two readings agree knob for knob, with a name
// the configuration qualified with the subsystem among them. It also
// checks what the schedd's own account of defaults does to [site].
func TestListingReadingIntegration(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("integration test (forks a real HTCondor)")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not in PATH")
	}
	harness := htcondor.SetupCondorHarnessWithConfig(t, `
JOB_DEFAULT_REQUESTMEMORY = 777
MAX_JOBS_PER_OWNER = 100000
SUBMIT_REQUIREMENT_NAMES = NotHuge Warn
SUBMIT_REQUIREMENT_NotHuge = RequestMemory < 100000
SCHEDD.SUBMIT_REQUIREMENT_NotHuge_REASON = "Ask for less than 100 GB"
SUBMIT_REQUIREMENT_Warn = true
SUBMIT_REQUIREMENT_Warn_IS_WARNING = true
SYSTEM_PERIODIC_HOLD_NAMES = Runtime
SYSTEM_PERIODIC_HOLD_Runtime = false
JOB_TRANSFORM_NAMES = Tag Other
JOB_TRANSFORM_Tag = SET PolicyTagged true
`)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("daemons failed to start: %v", err)
	}
	loc, err := htcondor.NewCollector(harness.GetCollectorAddr()).LocateDaemon(context.Background(), "Schedd", "")
	if err != nil {
		t.Fatal(err)
	}
	schedd := htcondor.NewSchedd(loc.Name, loc.Address)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	plain := &countingSchedd{s: schedd}
	all, err := NewCache().Get(ctx, "ap", plain)
	if err != nil {
		t.Fatal(err)
	}
	listed := &listingSchedd{countingSchedd{s: schedd}}
	some, err := NewCache().Get(ctx, "ap", listed)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DC_CONFIG_VAL commands for a full reading: %d asking for every knob, %d with ?names",
		plain.calls.Load(), listed.calls.Load())
	if listed.calls.Load() >= plain.calls.Load() {
		t.Errorf("?names saved nothing: %d vs %d", listed.calls.Load(), plain.calls.Load())
	}
	for name, v := range all.values {
		w := some.Get(name)
		if !w.Asked || w.Raw != v.Raw || w.Set != v.Set || (w.Err == nil) != (v.Err == nil) {
			t.Errorf("%s: %+v with ?names, %+v without", name, w, v)
		}
	}
	if v := some.Get("SUBMIT_REQUIREMENT_NOTHUGE_REASON"); v.Raw != `"Ask for less than 100 GB"` {
		t.Errorf("the subsystem-qualified reason: %+v", v)
	}

	text := Render(some, RenderOptions{}).Text(0)
	t.Logf("policy:\n%s", text)
	for _, want := range []string{
		"- JOB_DEFAULT_REQUESTMEMORY = 777 [site]:",
		// Set in the configuration to the default's own value.
		"- MAX_JOBS_PER_OWNER = 100000:",
		// $(SPOOL)/epoch_history, left alone: the schedd says it is its default.
		"- JOB_EPOCH_HISTORY = ",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("policy lacks %q", want)
		}
	}
	if strings.Contains(text, "- JOB_EPOCH_HISTORY = enabled [site]") {
		t.Error("JOB_EPOCH_HISTORY left at its default is marked [site]")
	}
}
