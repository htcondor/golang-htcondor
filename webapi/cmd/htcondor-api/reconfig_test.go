package main

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// fakeTarget records what a reconfigure applied to the running server.
type fakeTarget struct {
	instructions []string
	// groups records each authorization list the reconfigure installed,
	// keyed by knob, so a test can assert what actually reached the server.
	groups map[string][]string
}

func (f *fakeTarget) SetMCPInstructions(s string) { f.instructions = append(f.instructions, s) }

func (f *fakeTarget) record(knob, v string) {
	if f.groups == nil {
		f.groups = map[string][]string{}
	}
	f.groups[knob] = append(f.groups[knob], v)
}

func (f *fakeTarget) SetMCPAccessGroups(v string)    { f.record("mcp_access", v) }
func (f *fakeTarget) SetMCPAccessUsers(v string)     { f.record("mcp_access_users", v) }
func (f *fakeTarget) SetMCPReadGroups(v string)      { f.record("mcp_read", v) }
func (f *fakeTarget) SetMCPReadUsers(v string)       { f.record("mcp_read_users", v) }
func (f *fakeTarget) SetMCPWriteGroups(v string)     { f.record("mcp_write", v) }
func (f *fakeTarget) SetMCPWriteUsers(v string)      { f.record("mcp_write_users", v) }
func (f *fakeTarget) SetAnyUserReadGroups(v string)  { f.record("anyuser_read_groups", v) }
func (f *fakeTarget) SetAnyUserReadUsers(v string)   { f.record("anyuser_read_users", v) }
func (f *fakeTarget) SetAnyUserWriteGroups(v string) { f.record("anyuser_write_groups", v) }
func (f *fakeTarget) SetAnyUserWriteUsers(v string)  { f.record("anyuser_write_users", v) }
func (f *fakeTarget) SetWebUIAccessGroups(v string)  { f.record("webui_access", v) }
func (f *fakeTarget) SetWebUIAccessUsers(v string)   { f.record("webui_access_users", v) }
func (f *fakeTarget) SetWebUIAdminGroups(v string)   { f.record("webui_admin", v) }
func (f *fakeTarget) SetWebUIAppOnlyGroups(v string) { f.record("webui_app_only", v) }
func (f *fakeTarget) SetWebUISiteName(v string)      { f.record("webui_site_name", v) }
func (f *fakeTarget) SetWebUISiteTagline(v string)   { f.record("webui_site_tagline", v) }
func (f *fakeTarget) SetWebUIFooterLogos(v string)   { f.record("webui_footer_logos", v) }
func (f *fakeTarget) SetWebUIBrandingDir(v string)   { f.record("webui_branding_dir", v) }
func (f *fakeTarget) SetWebUICustomCSS(v string)     { f.record("webui_custom_css", v) }
func (f *fakeTarget) SetWebUIFavicon(v string)       { f.record("webui_favicon", v) }
func (f *fakeTarget) SetWebUIPrivacyFile(v string)   { f.record("webui_privacy_file", v) }
func (f *fakeTarget) SetWebUIPrivacyURL(v string)    { f.record("webui_privacy_url", v) }
func (f *fakeTarget) SetWebUITermsFile(v string)     { f.record("webui_terms_file", v) }
func (f *fakeTarget) SetWebUITermsURL(v string)      { f.record("webui_terms_url", v) }
func (f *fakeTarget) SetSuperuserGroups(v string)    { f.record("superuser", v) }
func (f *fakeTarget) SetMCPSkillsDir(v string)       { f.record("skills_dir", v) }
func (f *fakeTarget) SetPprofListenAddr(v string)    { f.record("pprof_listen_addr", v) }

// SetSiteAppPolicy records that the whole policy was re-read, which is
// what a reconfigure does with it; there is no single value to record.
func (f *fakeTarget) SetSiteAppPolicy(*config.Config) { f.record("site_app_policy", "reread") }

// SetConnectorConfig records the same way and for the same reason: a
// connector's definition spans several parameters, so there is no
// single value to diff or to record.
func (f *fakeTarget) SetConnectorConfig(*config.Config) { f.record("connector_config", "reread") }

func (f *fakeTarget) SetInteractiveProfiles(*config.Config) {
	f.record("interactive_profiles", "reread")
}
func (f *fakeTarget) SetMCPDisabledTools(v string)     { f.record("disabled_tools", v) }
func (f *fakeTarget) SetMCPReadOnly(v string)          { f.record("read_only", v) }
func (f *fakeTarget) SetMCPConfirmSubmitOver(v string) { f.record("confirm_submit_over", v) }
func (f *fakeTarget) SetMCPConfirmRemoveOver(v string) { f.record("confirm_remove_over", v) }

func (f *fakeTarget) SetInteractiveJupyter(v string)  { f.record("interactive_jupyter", v) }
func (f *fakeTarget) SetInteractiveVSCode(v string)   { f.record("interactive_vscode", v) }
func (f *fakeTarget) SetInteractiveDesktop(v string)  { f.record("interactive_desktop", v) }
func (f *fakeTarget) SetInteractiveTerminal(v string) { f.record("interactive_terminal", v) }

func (f *fakeTarget) SetMCPRedactSecrets(v string)       { f.record("redact_secrets", v) }
func (f *fakeTarget) SetMCPRedactDisabledRules(v string) { f.record("redact_disabled_rules", v) }

func (f *fakeTarget) SetChatInstructions(v string)  { f.record("chat_instructions", v) }
func (f *fakeTarget) ReloadAPAssignment()           { f.record("ap_assignment_reload", "") }
func (f *fakeTarget) SetProjectLeadsFile(v string)  { f.record("project_leads_file", v) }
func (f *fakeTarget) SetProjectLeadsGroup(v string) { f.record("project_leads_group", v) }

// configFrom builds a Config from literal file contents, the way the daemon
// builds one from CONDOR_CONFIG on reconfigure.
func configFrom(t *testing.T, body string) *config.Config {
	t.Helper()
	cfg, err := config.NewFromReader(strings.NewReader(body))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

// TestReconfigAppliesDynamicParam verifies a dynamic parameter reaches the
// running server, which is the whole point of the wiring: before this, SIGHUP
// reloaded the file and changed nothing but log levels.
func TestReconfigAppliesDynamicParam(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "MCP_INSTRUCTIONS = original\n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "MCP_INSTRUCTIONS = revised\n"))

	if want := []string{"MCP_INSTRUCTIONS"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if len(needRestart) != 0 {
		t.Errorf("needRestart = %v, want none", needRestart)
	}
	if want := []string{"revised"}; !reflect.DeepEqual(target.instructions, want) {
		t.Errorf("server received %v, want %v", target.instructions, want)
	}
}

// TestReconfigReportsRestartOnlyParam covers the case that prompted this: an
// operator edits HTTP_API_BASE_URL, sends SIGHUP, and needs to be told the
// running server is still using the old value.
func TestReconfigReportsRestartOnlyParam(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_BASE_URL = https://old.example.org\n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "HTTP_API_BASE_URL = https://new.example.org\n"))

	if want := []string{"HTTP_API_BASE_URL"}; !reflect.DeepEqual(needRestart, want) {
		t.Errorf("needRestart = %v, want %v", needRestart, want)
	}
	if len(applied) != 0 {
		t.Errorf("applied = %v, want none -- the value is only read at startup", applied)
	}
	if len(target.instructions) != 0 {
		t.Errorf("server was touched for a restart-only parameter: %v", target.instructions)
	}
}

// TestReconfigReportsEachChangeOnce verifies a restart-only change is reported
// when it happens and not on every reconfigure from then until restart. An
// operator who reconfigures for an unrelated reason should not be re-warned
// about something they already know.
func TestReconfigReportsEachChangeOnce(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_BASE_URL = https://old.example.org\n"), target, nil)
	changed := configFrom(t, "HTTP_API_BASE_URL = https://new.example.org\n")

	if _, needRestart := w.diff(changed); len(needRestart) != 1 {
		t.Fatalf("first reconfigure: needRestart = %v, want one entry", needRestart)
	}
	applied, needRestart := w.diff(changed)
	if len(needRestart) != 0 || len(applied) != 0 {
		t.Errorf("second reconfigure with the same config reported applied=%v needRestart=%v, want neither",
			applied, needRestart)
	}
}

// TestReconfigIgnoresUnchangedConfig guards the quiet path: reloading the same
// configuration must not re-apply anything, because applying is not always free
// (a setter can be observable to clients).
func TestReconfigIgnoresUnchangedConfig(t *testing.T) {
	body := "MCP_INSTRUCTIONS = steady\nHTTP_API_BASE_URL = https://example.org\n"
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, body), target, nil)

	applied, needRestart := w.diff(configFrom(t, body))

	if len(applied) != 0 || len(needRestart) != 0 {
		t.Errorf("unchanged config reported applied=%v needRestart=%v, want neither", applied, needRestart)
	}
	if len(target.instructions) != 0 {
		t.Errorf("unchanged config still pushed to the server: %v", target.instructions)
	}
}

// TestReconfigTreatsUnsetAndEmptyAlike verifies that spelling out a parameter
// the daemon already treats as empty is not reported as a change.
func TestReconfigTreatsUnsetAndEmptyAlike(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "# nothing set\n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "MCP_INSTRUCTIONS =\n"))

	if len(applied) != 0 || len(needRestart) != 0 {
		t.Errorf("empty value reported applied=%v needRestart=%v, want neither", applied, needRestart)
	}
}

// TestReconfigParamsAreUnique catches the copy-paste failure the table invites:
// a duplicated name would make one entry unreachable, and if the two disagreed
// about being dynamic, the parameter would silently stop being applied.
func TestReconfigParamsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range reconfigParams {
		if seen[p.name] {
			t.Errorf("duplicate entry for %s", p.name)
		}
		seen[p.name] = true
	}
}

// The authorization group lists must reach the running server on SIGHUP.
//
// These are the settings most often wrong on a first deployment -- somebody
// is locked out, or somebody is not -- and before this they were in the
// restart-required group, so every correction cost a daemon restart.
func TestReconfigAppliesAccessGroups(t *testing.T) {
	before := "" +
		"HTTP_API_MCP_ACCESS_GROUP = ap2001-login\n" +
		"HTTP_API_WEBUI_ACCESS_GROUP = chtc_staff\n" +
		"HTTP_API_WEBUI_ADMIN_GROUP = chtc_admin\n" +
		"HTTP_API_SUPERUSER_GROUP = chtc_admin\n"
	after := "" +
		"HTTP_API_MCP_ACCESS_GROUP = ap2001-login, ap2002-login\n" +
		"HTTP_API_WEBUI_ACCESS_GROUP = chtc_staff, chtc_guests\n" +
		"HTTP_API_WEBUI_ADMIN_GROUP = chtc_admin\n" +
		"HTTP_API_SUPERUSER_GROUP = chtc_admin\n"

	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, before), target, nil)

	applied, needRestart := w.diff(configFrom(t, after))

	// Reported under the names that superseded the two the file is
	// written with, which is the only place an operator still running
	// the old spelling meets the new one.
	want := []string{"HTTP_API_MCP_ACCESS_GROUPS", "HTTP_API_WEBUI_ACCESS_GROUPS"}
	sort.Strings(applied)
	sort.Strings(want)
	if !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	// The two that did not change must not be reported, and above all must
	// not be reported as needing a restart.
	if len(needRestart) != 0 {
		t.Errorf("needRestart = %v; these are all dynamic now", needRestart)
	}
	if got := target.groups["mcp_access"]; !reflect.DeepEqual(got, []string{"ap2001-login, ap2002-login"}) {
		t.Errorf("server received mcp_access %v", got)
	}
	if got := target.groups["webui_access"]; !reflect.DeepEqual(got, []string{"chtc_staff, chtc_guests"}) {
		t.Errorf("server received webui_access %v", got)
	}
}

// Clearing a group must reach the server too: that is how an operator
// turns the admin surface off without a restart.
func TestReconfigAppliesAnEmptiedGroup(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_WEBUI_ADMIN_GROUP = chtc_admin\n"), target, nil)

	applied, _ := w.diff(configFrom(t, "HTTP_API_WEBUI_ADMIN_GROUP =\n"))

	if want := []string{"HTTP_API_WEBUI_ADMIN_GROUP"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if got := target.groups["webui_admin"]; !reflect.DeepEqual(got, []string{""}) {
		t.Errorf("server received %v, want the empty value", got)
	}
}

// A tool withdrawn because site policy changed -- CHTC forbids
// condor_ssh_to_job, so the tools built on it can never work there --
// has to stop being offered on a reconfigure, without restarting the
// daemon and dropping every live session.
//
// The failure this guards against is the one the table exists for: the
// parameter is read at startup, the operator edits it, SIGHUP reports
// success, and the setting never takes.
func TestReconfigAppliesDisabledTools(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_MCP_DISABLED_TOOLS = \n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "HTTP_API_MCP_DISABLED_TOOLS = exec_in_job interactive_session_*\n"))

	if want := []string{"HTTP_API_MCP_DISABLED_TOOLS"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if len(needRestart) != 0 {
		t.Errorf("needRestart = %v, want none: this parameter is dynamic", needRestart)
	}
	if want := []string{"exec_in_job interactive_session_*"}; !reflect.DeepEqual(target.groups["disabled_tools"], want) {
		t.Errorf("server received %v, want %v", target.groups["disabled_tools"], want)
	}
}

// The setting an operator reaches for when an agent has just done
// something they did not expect, which is the worst possible moment to
// be told to restart the daemon.
func TestReconfigAppliesReadOnly(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_MCP_READ_ONLY = false\n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "HTTP_API_MCP_READ_ONLY = true\n"))

	if want := []string{"HTTP_API_MCP_READ_ONLY"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if len(needRestart) != 0 {
		t.Errorf("needRestart = %v, want none: this parameter is dynamic", needRestart)
	}
	if want := []string{"true"}; !reflect.DeepEqual(target.groups["read_only"], want) {
		t.Errorf("server received %v, want %v", target.groups["read_only"], want)
	}
}

// Restarting the daemon to stop new notebooks being made would drop
// every notebook already running, which is what these settings take
// care not to do -- so they have to be dynamic.
func TestReconfigAppliesInteractiveApps(t *testing.T) {
	for _, tc := range []struct {
		param string
		key   string
	}{
		{"HTTP_API_INTERACTIVE_JUPYTER", "interactive_jupyter"},
		{"HTTP_API_INTERACTIVE_VSCODE", "interactive_vscode"},
		{"HTTP_API_INTERACTIVE_TERMINAL", "interactive_terminal"},
	} {
		t.Run(tc.param, func(t *testing.T) {
			target := &fakeTarget{}
			w := newReconfigWatcher(configFrom(t, tc.param+" = true\n"), target, nil)

			applied, needRestart := w.diff(configFrom(t, tc.param+" = false\n"))

			if want := []string{tc.param}; !reflect.DeepEqual(applied, want) {
				t.Errorf("applied = %v, want %v", applied, want)
			}
			if len(needRestart) != 0 {
				t.Errorf("needRestart = %v, want none: this parameter is dynamic", needRestart)
			}
			if want := []string{"false"}; !reflect.DeepEqual(target.groups[tc.key], want) {
				t.Errorf("server received %v, want %v", target.groups[tc.key], want)
			}
		})
	}
}

// TestReconfigRereadsProjectLeadsFile: editing the leads file is the usual
// reason to reconfigure, and the path itself does not change when it is
// edited, so the file must be re-read on every reconfigure -- and a changed
// pattern must reach the server too.
func TestReconfigRereadsProjectLeadsFile(t *testing.T) {
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	body := "HTTP_API_PROJECT_LEADS_FILE = /etc/condor/project-leads\n"
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, body), target, logger)

	w.reconfigure(configFrom(t, body+"HTTP_API_PROJECT_LEADS_GROUP = {project}-leads\n"))

	if got, want := target.groups["project_leads_file"], []string{"/etc/condor/project-leads"}; !reflect.DeepEqual(got, want) {
		t.Errorf("leads file reloads = %v, want %v", got, want)
	}
	if got, want := target.groups["project_leads_group"], []string{"{project}-leads"}; !reflect.DeepEqual(got, want) {
		t.Errorf("leads pattern = %v, want %v", got, want)
	}
}

// A reconfigure of a multi-AP server re-reads the access point
// assignment's files whether or not any knob changed: editing the mapfile
// is the usual reason to send one.
func TestReconfigReloadsAPAssignment(t *testing.T) {
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatal(err)
	}
	body := "HTTP_API_SCHEDD_CONSTRAINT = regexp(\"^ap\", Name)\nHTTP_API_AP_ASSIGNMENT_MAPFILE = /etc/condor/assign.map\n"
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, body), target, logger)
	w.reconfigure(configFrom(t, body))
	if n := len(target.groups["ap_assignment_reload"]); n != 1 {
		t.Errorf("reconfigure reloaded the assignment %d times, want 1", n)
	}
	// Single-AP mode has no assignment to reload.
	single := &fakeTarget{}
	w = newReconfigWatcher(configFrom(t, ""), single, logger)
	w.reconfigure(configFrom(t, ""))
	if n := len(single.groups["ap_assignment_reload"]); n != 0 {
		t.Errorf("single-AP reconfigure reloaded the assignment %d times", n)
	}
}

// The obsolete spelling still reaches the running server on SIGHUP.
//
// An operator who has not migrated gets a reconfigure that works, under
// the name that replaced theirs: diff resolves the superseded setting
// when the current one is unset, so there is no table entry for the old
// name that could bypass the precedence.
func TestReconfigAppliesASupersededGroupSetting(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, "HTTP_API_MCP_ADMIN_GROUP = chtc_admin\n"), target, nil)

	applied, needRestart := w.diff(configFrom(t, "HTTP_API_MCP_ADMIN_GROUP = chtc_admin, chtc_ops\n"))

	if want := []string{"HTTP_API_ANYUSER_READ_GROUPS"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v -- a change to the old setting is reported under the new name", applied, want)
	}
	if len(needRestart) != 0 {
		t.Errorf("needRestart = %v; the superseded setting is still dynamic", needRestart)
	}
	if got := target.groups["anyuser_read_groups"]; !reflect.DeepEqual(got, []string{"chtc_admin, chtc_ops"}) {
		t.Errorf("server received %v", got)
	}
}

// The current setting wins where both are set, and the reconfigure path
// has to resolve it the same way the startup read does. If it did not,
// an operator who narrowed the privilege with the new setting would
// have the old one widen it back on the next SIGHUP -- silently, since
// nothing would report a change.
func TestCurrentGroupSettingOutranksTheSupersededOne(t *testing.T) {
	target := &fakeTarget{}
	const both = "HTTP_API_MCP_ADMIN_GROUP = everyone\n" +
		"HTTP_API_ANYUSER_READ_GROUPS = a-few\n"
	w := newReconfigWatcher(configFrom(t, "HTTP_API_MCP_ADMIN_GROUP = everyone\n"), target, nil)

	applied, _ := w.diff(configFrom(t, both))

	if want := []string{"HTTP_API_ANYUSER_READ_GROUPS"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if got := target.groups["anyuser_read_groups"]; !reflect.DeepEqual(got, []string{"a-few"}) {
		t.Errorf("server received %v, want the current setting's value alone", got)
	}
}

// Clearing the current setting falls back to the superseded one rather
// than to nothing, which is what the startup read does and therefore
// what a reconfigure must do: a daemon restarted at that moment would
// otherwise come up with a different policy from the one it was running.
func TestClearingTheCurrentSettingFallsBackRatherThanRevoking(t *testing.T) {
	target := &fakeTarget{}
	const both = "HTTP_API_MCP_ADMIN_GROUP = everyone\n" +
		"HTTP_API_ANYUSER_READ_GROUPS = a-few\n"
	w := newReconfigWatcher(configFrom(t, both), target, nil)

	w.diff(configFrom(t, "HTTP_API_MCP_ADMIN_GROUP = everyone\n"))

	if got := target.groups["anyuser_read_groups"]; !reflect.DeepEqual(got, []string{"everyone"}) {
		t.Errorf("server received %v, want the superseded setting's value", got)
	}
}

// The user halves have no superseded spelling -- they are new -- and
// must reach the server on their own.
func TestReconfigAppliesTheUserHalves(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, ""), target, nil)

	applied, _ := w.diff(configFrom(t,
		"HTTP_API_ANYUSER_READ_USERS = alice@example.org\n"+
			"HTTP_API_ANYUSER_WRITE_USERS = bob@example.org\n"))

	want := []string{"HTTP_API_ANYUSER_READ_USERS", "HTTP_API_ANYUSER_WRITE_USERS"}
	sort.Strings(applied)
	if !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if got := target.groups["anyuser_read_users"]; !reflect.DeepEqual(got, []string{"alice@example.org"}) {
		t.Errorf("server received read users %v", got)
	}
	if got := target.groups["anyuser_write_users"]; !reflect.DeepEqual(got, []string{"bob@example.org"}) {
		t.Errorf("server received write users %v", got)
	}
}

// Each access gate's superseded spelling still reaches the running
// server on SIGHUP, under the name that replaced it.
//
// The startup half is TestStartupResolvesSupersededAccessSettings. The
// two have to agree: a daemon that reloaded its configuration must not
// end up running a different policy from one restarted on the same
// file.
func TestReconfigAppliesTheSupersededAccessSettings(t *testing.T) {
	for _, tc := range []struct {
		old, current, record string
	}{
		{"HTTP_API_MCP_ACCESS_GROUP", "HTTP_API_MCP_ACCESS_GROUPS", "mcp_access"},
		{"HTTP_API_MCP_READ_GROUP", "HTTP_API_MCP_READ_GROUPS", "mcp_read"},
		{"HTTP_API_MCP_WRITE_GROUP", "HTTP_API_MCP_WRITE_GROUPS", "mcp_write"},
		{"HTTP_API_WEBUI_ACCESS_GROUP", "HTTP_API_WEBUI_ACCESS_GROUPS", "webui_access"},
	} {
		t.Run(tc.old, func(t *testing.T) {
			target := &fakeTarget{}
			w := newReconfigWatcher(configFrom(t, tc.old+" = before\n"), target, nil)

			applied, needRestart := w.diff(configFrom(t, tc.old+" = before, after\n"))

			if want := []string{tc.current}; !reflect.DeepEqual(applied, want) {
				t.Errorf("applied = %v, want %v -- a change to %s is reported under the name that replaced it",
					applied, want, tc.old)
			}
			if len(needRestart) != 0 {
				t.Errorf("needRestart = %v; %s is still dynamic", needRestart, tc.old)
			}
			if got := target.groups[tc.record]; !reflect.DeepEqual(got, []string{"before, after"}) {
				t.Errorf("server received %v", got)
			}
		})
	}
}

// The current spelling outranks the superseded one on reconfigure, as
// it does at startup. Without this an operator who narrowed a gate with
// the new setting would have the old one widen it back on the next
// SIGHUP -- silently, since nothing reports a change.
func TestCurrentAccessSettingOutranksTheSupersededOne(t *testing.T) {
	target := &fakeTarget{}
	const both = "HTTP_API_MCP_ACCESS_GROUP = everyone\n" +
		"HTTP_API_MCP_ACCESS_GROUPS = a-few\n"
	w := newReconfigWatcher(configFrom(t, "HTTP_API_MCP_ACCESS_GROUP = everyone\n"), target, nil)

	applied, _ := w.diff(configFrom(t, both))

	if want := []string{"HTTP_API_MCP_ACCESS_GROUPS"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	if got := target.groups["mcp_access"]; !reflect.DeepEqual(got, []string{"a-few"}) {
		t.Errorf("server received %v, want the current setting's value", got)
	}
}

// The access gates' user halves have no superseded spelling and must
// reach the server on their own.
func TestReconfigAppliesTheAccessUserHalves(t *testing.T) {
	target := &fakeTarget{}
	w := newReconfigWatcher(configFrom(t, ""), target, nil)

	applied, _ := w.diff(configFrom(t,
		"HTTP_API_MCP_ACCESS_USERS = alice@example.org\n"+
			"HTTP_API_MCP_READ_USERS = bob@example.org\n"+
			"HTTP_API_MCP_WRITE_USERS = carol@example.org\n"+
			"HTTP_API_WEBUI_ACCESS_USERS = dave@example.org\n"))

	want := []string{
		"HTTP_API_MCP_ACCESS_USERS", "HTTP_API_MCP_READ_USERS",
		"HTTP_API_MCP_WRITE_USERS", "HTTP_API_WEBUI_ACCESS_USERS",
	}
	sort.Strings(applied)
	sort.Strings(want)
	if !reflect.DeepEqual(applied, want) {
		t.Errorf("applied = %v, want %v", applied, want)
	}
	for record, user := range map[string]string{
		"mcp_access_users":   "alice@example.org",
		"mcp_read_users":     "bob@example.org",
		"mcp_write_users":    "carol@example.org",
		"webui_access_users": "dave@example.org",
	} {
		if got := target.groups[record]; !reflect.DeepEqual(got, []string{user}) {
			t.Errorf("server received %s = %v", record, got)
		}
	}
}
