package htcondor

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// macroValue submits a one-job file whose MyAttr wraps $(name) and returns
// what the macro expanded to.
func macroValue(t *testing.T, name, extra string) (string, map[string]string) {
	t.Helper()
	src := extra + "+MyAttr = \"<$(" + name + ")>\"\nexecutable = /bin/sleep\nqueue"
	sf, err := ParseSubmitFileWithOptions(strings.NewReader(src), SubmitParseOptions{})
	if err != nil {
		t.Fatalf("$(%s): parse: %v", name, err)
	}
	ad, err := sf.MakeJobAd(JobID{Cluster: 1}, nil)
	if err != nil {
		t.Fatalf("$(%s): make ad: %v", name, err)
	}
	attrs := map[string]string{}
	for _, a := range ad.GetAttributes() {
		if e, ok := ad.Lookup(a); ok && e != nil {
			attrs[a] = e.Unparse()
		}
	}
	v := strings.Trim(attrs["MyAttr"], `"`)
	return strings.TrimSuffix(strings.TrimPrefix(v, "<"), ">"), attrs
}

// TestConfigKnobsAreNotSubmitMacros guards that a submit file is expanded
// against HTCondor's submit macro table and NOT against the configuration.
//
// condor_submit resolves $(NAME) in the submit macro set and then in one
// fixed table of about thirty entries; param_info is never consulted. Seeding
// the ~950 other knob names here made $(LOG) and $(JAVA) expand to a config
// default where condor_submit gives nothing, so a submit file meant something
// different under this library than under the tool.
//
// The names and values were measured against HTCondor 26.3.0.
func TestConfigKnobsAreNotSubmitMacros(t *testing.T) {
	// Knob names that must NOT expand, though param_info defines every one.
	for _, name := range []string{
		"BIN", "RELEASE_DIR", "LOG", "LIBEXEC", "JAVA", "DOCKER", "MAIL",
		"SUBSYSTEM", "FULL_HOSTNAME", "EXECUTE", "LOCAL_DIR", "HOSTNAME",
		// The time constants a configuration file has are not in scope
		// either -- and note DAY below, which IS in scope but means
		// something else entirely.
		"SECOND", "MINUTE", "HOUR", "WEEK",
	} {
		if got, _ := macroValue(t, name, ""); got != "" {
			t.Errorf("$(%s) = %q, want empty: a config knob is not a submit macro", name, got)
		}
	}

	// The static half of the submit table, which must still expand.
	for _, name := range []string{"ARCH", "OPSYS", "OPSYSANDVER", "OPSYSMAJORVER", "OPSYSVER", "SPOOL"} {
		if got, _ := macroValue(t, name, ""); got == "" {
			t.Errorf("$(%s) is empty, want HTCondor's submit-table value", name)
		}
	}

	// IsWindows/IsLinux are 1 or 0 in HTCondor's table, not Go's
	// "true"/"false".
	for _, name := range []string{"IsWindows", "IsLinux"} {
		got, _ := macroValue(t, name, "")
		if got != "0" && got != "1" {
			t.Errorf("$(%s) = %q, want 0 or 1", name, got)
		}
	}
}

// TestSubmitDateMacrosAreTheCalendar guards that $(Day), $(Month) and $(Year)
// are the submission's calendar date -- HTCondor's submit table -- and not the
// SECOND/MINUTE/HOUR/DAY time constants of a configuration file. $(DAY) read
// 86400 here, where condor_submit gives the day of the month.
func TestSubmitDateMacrosAreTheCalendar(t *testing.T) {
	// QDate is the submission's own clock, so the expected date comes from
	// the same ad rather than from a second call to time.Now().
	for _, c := range []struct {
		macro string
		want  func(time.Time) int
	}{
		{"Day", func(t time.Time) int { return t.Day() }},
		{"Month", func(t time.Time) int { return int(t.Month()) }},
		{"Year", func(t time.Time) int { return t.Year() }},
	} {
		got, attrs := macroValue(t, c.macro, "")
		qdate, err := strconv.ParseInt(attrs["QDate"], 10, 64)
		if err != nil {
			t.Fatalf("QDate %q: %v", attrs["QDate"], err)
		}
		want := strconv.Itoa(c.want(time.Unix(qdate, 0).UTC()))
		if got != want {
			t.Errorf("$(%s) = %q, want %q (from QDate)", c.macro, got, want)
		}
	}

	got, attrs := macroValue(t, "SUBMIT_TIME", "")
	if got != attrs["QDate"] {
		t.Errorf("$(SUBMIT_TIME) = %q, want QDate %q", got, attrs["QDate"])
	}
}

// TestNodeMacroIsNotTheProc guards that $(Node) is not the proc id. HTCondor
// leaves it unset except under the two universes that spread one job over
// several nodes, where it is a placeholder the starter fills in per node.
func TestNodeMacroIsNotTheProc(t *testing.T) {
	if got, _ := macroValue(t, "Node", ""); got != "" {
		t.Errorf("$(Node) = %q in a vanilla job, want empty", got)
	}
	if got, _ := macroValue(t, "Node", "universe = parallel\nmachine_count = 3\n"); got != "#pArAlLeLnOdE#" {
		t.Errorf("$(Node) = %q under parallel, want #pArAlLeLnOdE#", got)
	}
	if got, _ := macroValue(t, "Node", "universe = mpi\nmachine_count = 3\n"); got != "#MpInOdE#" {
		t.Errorf("$(Node) = %q under mpi, want #MpInOdE#", got)
	}
}
