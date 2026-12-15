package httpserver

import (
	"strconv"
	"strings"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Dynamic parameters: the setters a reconfigure (SIGHUP, or condor_reconfig via
// DC_RECONFIG) calls on an already-running server.
//
// Most of this server's configuration is read once, at startup, and copied into
// the Handler and its sub-servers, so changing it in the config file does
// nothing until the daemon restarts. A parameter becomes dynamic by growing a
// setter here and an entry in the daemon's reconfigure table; anything without
// one is reported to the operator as requiring a restart rather than silently
// ignored.
//
// A setter runs on the reconfigure goroutine while requests are being served,
// so it must be safe to call concurrently with the reads it affects. That is
// the constraint that decides whether a parameter can be dynamic at all: values
// baked into a constructed object (a database handle, a listener, an OAuth2
// issuer that signed already-outstanding tokens) cannot simply be swapped.

// SetMCPInstructions installs new deployment-specific MCP instructions.
// No-op when MCP is disabled, since there is then no server to tell.
//
// Only sessions that initialize after this call see the new text; MCP hands an
// agent its instructions once, in the initialize response.
func (h *Handler) SetMCPInstructions(instructions string) {
	if h.mcpServer == nil {
		return
	}
	h.mcpServer.SetInstructions(instructions)
}

// SetMCPSkillsDir reloads the site skill library.
//
// Called on every reconfigure, not only when the configured path changes:
// the usual reason to reload is that the checkout the path points at has
// been updated, which a diff of the setting cannot see. Reading a few
// dozen Markdown files is cheap enough to do unconditionally.
//
// No-op when MCP is disabled, since there is then no server to tell.
func (h *Handler) SetMCPSkillsDir(dir string) {
	if h.mcpServer == nil {
		return
	}
	h.mcpSkillsDir = dir
	h.mcpServer.SetSkillsDir(dir)
}

// SetMCPDisabledTools installs the site's disabled-tool patterns.
//
// No-op when MCP is disabled, since there is then no server to tell.
func (h *Handler) SetMCPDisabledTools(spec string) {
	if h.mcpServer == nil {
		return
	}
	h.mcpServer.SetDisabledTools(spec)
}

// SetMCPReadOnly turns the site-wide read-only MCP surface on or off.
//
// Dynamic for the reason the disabled-tool list is: an operator who
// discovers their agents can act when they meant them only to look
// should be able to stop it now, for the sessions already connected,
// rather than at the next restart.
//
// The grant side is not re-run here. Tokens already carrying mcp:write
// keep carrying it until they refresh, and it buys them nothing: the
// refusal is in the tool server, which every transport passes through.
//
// No-op when MCP is disabled, since there is then no server to tell.
func (h *Handler) SetMCPReadOnly(spec string) {
	if h.mcpServer == nil {
		return
	}
	readOnly := h.reconfigBool(knobs.MCPReadOnly.Name(), spec, false)
	h.mcpReadOnly.Store(readOnly)
	h.mcpServer.SetReadOnly(readOnly)
}

// reconfigOffered reads a setting for a feature that is ON unless the
// operator turns it off, returning that default for an empty or
// unparseable value and saying so in the log.
//
// Deliberately not reconfigBool(name, spec, true): there the default is
// the caller's to choose, and it is chosen differently by different
// settings. Here it is the same for all three, and a parameter that
// every caller passes the same value to is one a reader has to check.
func (h *Handler) reconfigOffered(name, spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return true
	}
	v, err := strconv.ParseBool(spec)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP,
			"Reconfigure: ignoring a setting that is not a boolean; the feature stays offered",
			"setting", name, "value", spec)
		return true
	}
	return v
}

// SetInteractiveJupyter turns the JupyterLab application on or off.
//
// This and the two below are dynamic because nothing is constructed
// from them: each is a check made when a session is created, and the
// list /auth/me publishes is read per request, so a reconfigure reaches
// the next launch and the next page load. The alternative -- restarting
// the daemon -- drops every live notebook and terminal to stop new ones
// being made, which is the opposite of what these settings are careful
// about.
func (h *Handler) SetInteractiveJupyter(spec string) {
	h.interactive.set(appJupyter, h.reconfigOffered(knobs.InteractiveJupyter.Name(), spec))
}

// SetInteractiveVSCode turns the VS Code application on or off.
//
// This and the desktop and terminal setters cannot turn an application
// on where HTTP_API_SSH_TO_JOB = false: each reaches into the job, and
// that setting, read at startup, forced them off (see NewHandler).
func (h *Handler) SetInteractiveVSCode(spec string) {
	h.interactive.set(appVSCode, h.reconfigOffered(knobs.InteractiveVSCode.Name(), spec) && h.sshToJobEnabled())
}

// SetInteractiveDesktop turns the desktop application on or off.
func (h *Handler) SetInteractiveDesktop(spec string) {
	h.interactive.set(appDesktop, h.reconfigOffered(knobs.InteractiveDesktop.Name(), spec) && h.sshToJobEnabled())
}

// SetInteractiveTerminal turns the Terminal application on or off,
// and with it the MCP tool that starts the same kind of session.
func (h *Handler) SetInteractiveTerminal(spec string) {
	on := h.reconfigOffered(knobs.InteractiveTerminal.Name(), spec)
	h.interactive.set(appTerminal, on && h.sshToJobEnabled())
	// The MCP interactive-session tools are the other front door onto
	// the same thing, so they follow it. See interactive_apps.go.
	if h.mcpServer != nil {
		h.mcpServer.SetInteractiveSessionsOffered(on)
	}
}

// SetMCPRedactSecrets turns credential masking on tool results on or off.
//
// The two masking settings are applied together because the rule set is
// built from both, and a reconfigure delivers one parameter at a time --
// so each setter records its own and re-applies the pair.
//
// No-op when MCP is disabled, since there is then no server to tell.
func (h *Handler) SetMCPRedactSecrets(spec string) {
	if h.mcpServer == nil {
		return
	}
	h.mcpDisableSecretRedaction = !h.reconfigBool(knobs.MCPRedactSecrets.Name(), spec, true)
	h.applyMCPRedaction()
}

// reconfigBool parses a boolean setting delivered by a reconfigure,
// keeping def when it is unset or unparseable.
//
// Startup fails hard on a malformed boolean, because an operator who got
// one wrong should find out before the daemon is serving. A reconfigure
// cannot do that -- the daemon is already up and holding connections --
// so a typo keeps the previous meaning and is logged. Which value a typo
// falls back to is the whole decision here, and for masking it is "on":
// the alternative is a setting that silently stops protecting anything
// and reads, in the config file, as though it still does.
func (h *Handler) reconfigBool(name, spec string, def bool) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return def
	}
	v, err := strconv.ParseBool(spec)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP,
			"Reconfigure: ignoring a setting that is not a boolean; keeping the default",
			"setting", name, "value", spec, "default", def)
		return def
	}
	return v
}

// SetMCPRedactDisabledRules installs the site's turned-off masking rules.
//
// No-op when MCP is disabled, since there is then no server to tell.
func (h *Handler) SetMCPRedactDisabledRules(spec string) {
	if h.mcpServer == nil {
		return
	}
	h.mcpRedactDisabledRules = spec
	h.applyMCPRedaction()
}

func (h *Handler) applyMCPRedaction() {
	h.mcpServer.SetSecretRedaction(!h.mcpDisableSecretRedaction, h.mcpRedactDisabledRules)
}

// The authorization group lists are dynamic.
//
// They are the settings an operator most often gets wrong on a first
// deployment -- somebody is locked out, or somebody is not locked out --
// and each is only a membership test on a request, with nothing
// constructed from it. Swapping one therefore cannot invalidate an
// outstanding token or a live connection the way the issuer or the
// database path would.
//
// A groupSet stores its list in an atomic pointer, so these run on the
// reconfigure goroutine while requests read the same lists.
//
// Existing SESSIONS are not re-evaluated here. A login already granted
// keeps its grant until it refreshes, at which point the reauthorization
// path re-runs the policy against the new lists -- so tightening a group
// takes effect on the next refresh rather than mid-request.

// SetMCPAccessGroups installs the groups required for MCP access.
//
// Emptying it, with no users named either, restores the unrestricted
// default: these gates are opt-in, so requiring nobody requires
// nothing. That is the opposite of the AnyUser setters below, and it is
// decided once, where the set is built.
func (h *Handler) SetMCPAccessGroups(raw string) { h.mcpAccessGroups.setGroups(raw) }

// SetMCPAccessUsers installs the identities admitted to MCP without
// belonging to a configured group.
func (h *Handler) SetMCPAccessUsers(raw string) { h.mcpAccessGroups.setUsers(raw) }

// SetMCPReadGroups installs the groups required for MCP read access.
func (h *Handler) SetMCPReadGroups(raw string) {
	if h.refuseAccessEntries(knobs.MCPReadGroups.Name(), raw) {
		return
	}
	h.mcpReadGroups.setGroups(raw)
}

// SetMCPReadUsers installs the identities granted MCP read access
// without belonging to a configured group.
func (h *Handler) SetMCPReadUsers(raw string) { h.mcpReadGroups.setUsers(raw) }

// SetMCPWriteGroups installs the groups required for MCP write access.
func (h *Handler) SetMCPWriteGroups(raw string) {
	if h.refuseAccessEntries(knobs.MCPWriteGroups.Name(), raw) {
		return
	}
	h.mcpWriteGroups.setGroups(raw)
}

// SetMCPWriteUsers installs the identities granted MCP write access
// without belonging to a configured group.
func (h *Handler) SetMCPWriteUsers(raw string) { h.mcpWriteGroups.setUsers(raw) }

// SetAnyUserReadGroups installs the groups whose members may request
// the anyuser:read entitlement -- reading every user's jobs. Emptying
// it revokes the privilege for everyone named by a group: these two,
// unlike the read/write groups above, have no fallback to a broader
// group. The user half is set separately and is not affected.
func (h *Handler) SetAnyUserReadGroups(raw string) {
	if h.refuseAccessEntries(knobs.AnyUserReadGroups.Name(), raw) {
		return
	}
	h.anyUserRead.setGroups(raw)
}

// SetAnyUserReadUsers installs the identities that may request
// anyuser:read without belonging to a configured group.
func (h *Handler) SetAnyUserReadUsers(raw string) { h.anyUserRead.setUsers(raw) }

// SetAnyUserWriteGroups installs the groups whose members may request
// the anyuser:write entitlement -- changing any user's jobs.
func (h *Handler) SetAnyUserWriteGroups(raw string) {
	if h.refuseAccessEntries(knobs.AnyUserWriteGroups.Name(), raw) {
		return
	}
	h.anyUserWrite.setGroups(raw)
}

// SetAnyUserWriteUsers installs the identities that may request
// anyuser:write without belonging to a configured group.
func (h *Handler) SetAnyUserWriteUsers(raw string) { h.anyUserWrite.setUsers(raw) }

// SetWebUIAccessGroups installs the groups required to log in to the web
// interface. Emptying it, with no users named either, restores the
// fallback to the MCP access gate.
func (h *Handler) SetWebUIAccessGroups(raw string) { h.webuiAccessGroups.setGroups(raw) }

// SetWebUIAccessUsers installs the identities admitted to the web
// interface without belonging to a configured group.
func (h *Handler) SetWebUIAccessUsers(raw string) { h.webuiAccessGroups.setUsers(raw) }

// SetWebUIAppOnlyGroups installs the groups whose members land in their
// site app rather than the dashboard. Reloadable for the same reason
// the others are: a site adds a lab mid-semester.
func (h *Handler) SetWebUIAppOnlyGroups(raw string) {
	if h.refuseAccessEntries(knobs.WebUIAppOnlyGroup.Name(), raw) {
		return
	}
	h.webuiAppOnlyGroups.set(raw)
}

// SetWebUIAdminGroups installs the groups required for the admin pages.
//
// Emptying it disables the admin UI, which is what an empty value has
// always meant, so this can switch the admin surface off without a
// restart as well as change who reaches it.
func (h *Handler) SetWebUIAdminGroups(raw string) {
	if h.refuseAccessEntries(knobs.WebUIAdminGroup.Name(), raw) {
		return
	}
	h.webuiAdminGroups.set(raw)
}

// The web UI's branding is dynamic.
//
// Each setting is read when a page or an asset is served and nothing is
// built from any of it, so a site can try a logo, a colour or a name and
// see the result on the next page load. The two that name files --
// the branding directory and the stylesheet -- are re-checked here as
// well, which is how a path that was wrong at startup starts working
// without a restart.

// SetWebUISiteName installs the name in the sidebar and the browser tab.
func (h *Handler) SetWebUISiteName(v string) {
	h.branding.update(func(o *brandingOptions) { o.SiteName = v })
}

// SetWebUISiteTagline installs the line under the name in the sidebar.
func (h *Handler) SetWebUISiteTagline(v string) {
	h.branding.update(func(o *brandingOptions) { o.SiteTagline = v })
}

// SetWebUIFooterLogos installs the footer's institutional band. A value
// that does not parse leaves the previous band in place and says so in
// the log.
func (h *Handler) SetWebUIFooterLogos(v string) {
	h.branding.update(func(o *brandingOptions) { o.FooterLogos = v })
}

// SetWebUIBrandingDir installs the directory served under /branding/.
func (h *Handler) SetWebUIBrandingDir(v string) {
	h.branding.update(func(o *brandingOptions) { o.Dir = v })
}

// SetWebUICustomCSS installs the stylesheet served at /branding.css.
func (h *Handler) SetWebUICustomCSS(v string) {
	h.branding.update(func(o *brandingOptions) { o.CSSFile = v })
}

// SetWebUIFavicon installs the browser tab icon.
func (h *Handler) SetWebUIFavicon(v string) {
	h.branding.update(func(o *brandingOptions) { o.Favicon = v })
}

// SetWebUIPrivacyFile installs the privacy notice served at /privacy.
func (h *Handler) SetWebUIPrivacyFile(v string) {
	h.branding.update(func(o *brandingOptions) { o.PrivacyFile = v })
}

// SetWebUIPrivacyURL installs where /privacy redirects, for a site
// whose privacy notice lives elsewhere.
func (h *Handler) SetWebUIPrivacyURL(v string) {
	h.branding.update(func(o *brandingOptions) { o.PrivacyURL = v })
}

// SetWebUITermsFile installs the terms of use served at /terms.
func (h *Handler) SetWebUITermsFile(v string) {
	h.branding.update(func(o *brandingOptions) { o.TermsFile = v })
}

// SetWebUITermsURL installs where /terms redirects.
func (h *Handler) SetWebUITermsURL(v string) {
	h.branding.update(func(o *brandingOptions) { o.TermsURL = v })
}

// SetSuperuserGroups installs the groups permitted to use superuser mode.
//
// Membership only. Superuser mode builds a policy object and a signing
// identity at startup, and only when a group was configured then, so this
// cannot switch the feature ON in a running daemon -- it says so rather
// than appearing to succeed. Emptying it DOES switch it off, since every
// check goes through the group list.
func (h *Handler) SetSuperuserGroups(raw string) {
	if h.refuseAccessEntries(knobs.SuperuserGroup.Name(), raw) {
		return
	}
	h.superuserGroups.set(raw)
	h.warnIfSuperuserNeedsRestart(knobs.SuperuserGroup.Name())
}

// SetProjectLeadsFile installs HTTP_API_PROJECT_LEADS_FILE and re-reads it.
//
// Called on every reconfigure, not only when the path changes: the usual
// reason to reconfigure is that the file was edited. (The file is also
// re-checked for changes on its own every few seconds, so an edit takes
// effect without a reconfigure; this makes it immediate.)
//
// Like SetSuperuserGroups, this cannot switch superuser mode ON in a running
// daemon that started without it.
func (h *Handler) SetProjectLeadsFile(path string) {
	h.projectLeads.SetFile(path)
	h.warnIfSuperuserNeedsRestart(knobs.ProjectLeadsFile.Name())
}

// ReloadAPAssignment re-reads the access point assignment's files -- the
// mapfile, the REST token file -- and drops cached answers, so an edited
// mapfile places the next submission. A mapfile that no longer parses
// keeps the last good map, and says so in the log. A no-op outside
// multi-AP mode.
func (h *Handler) ReloadAPAssignment() {
	if h.multi == nil || h.multi.assign == nil {
		return
	}
	if err := h.multi.assign.Reload(); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reconfigure: could not reload the access point assignment; keeping what was loaded",
			"error", err)
		return
	}
	h.logger.Info(logging.DestinationHTTP, "Reconfigure: reloaded the access point assignment",
		"backends", h.multi.assign.Backends())
}

// SetProjectLeadsGroup installs HTTP_API_PROJECT_LEADS_GROUP.
func (h *Handler) SetProjectLeadsGroup(pattern string) {
	if h.refuseAccessEntries(knobs.ProjectLeadsGroup.Name(), pattern) {
		return
	}
	h.projectLeads.SetPattern(pattern)
	h.warnIfSuperuserNeedsRestart(knobs.ProjectLeadsGroup.Name())
}

// warnIfSuperuserNeedsRestart says so when a reconfigure configured somebody
// to use superuser mode on a daemon that started with it off.
func (h *Handler) warnIfSuperuserNeedsRestart(param string) {
	if h.superuserPolicy == nil && (h.superuserGroups.configured() || h.projectLeads.configured()) {
		h.logger.Warn(logging.DestinationHTTP,
			param+" now configures superuser mode, but it was not started; "+
				"it is built at startup and needs a restart to enable")
	}
}

// SetMCPConfirmSubmitOver and SetMCPConfirmRemoveOver set the job counts
// above which the MCP submit and remove tools ask the person running the
// client to confirm.
//
// Dynamic for the reason the read-only setting is: an operator who has
// just watched an agent act at a scale they did not expect wants the
// gate up now, for the sessions already connected.
//
// One setter each, because the reconfigure table is keyed by setting and
// an operator may raise one without restating the other. Each reads the
// other's current value back out so the tool server is told both, which
// is the only shape its setter has.
func (h *Handler) SetMCPConfirmSubmitOver(spec string) {
	if h.mcpServer == nil {
		return
	}
	v := h.reconfigCount(knobs.MCPConfirmSubmitOver.Name(), spec)
	h.mcpConfirmSubmitOver.Store(int64(v))
	h.mcpServer.SetConfirmThresholds(v, int(h.mcpConfirmRemoveOver.Load()))
}

// SetMCPConfirmRemoveOver is the removal half; see
// SetMCPConfirmSubmitOver above.
func (h *Handler) SetMCPConfirmRemoveOver(spec string) {
	if h.mcpServer == nil {
		return
	}
	v := h.reconfigCount(knobs.MCPConfirmRemoveOver.Name(), spec)
	h.mcpConfirmRemoveOver.Store(int64(v))
	h.mcpServer.SetConfirmThresholds(int(h.mcpConfirmSubmitOver.Load()), v)
}

// reconfigCount reads a non-negative job count, returning 0 -- off --
// for anything empty, negative or unreadable, and saying so in the log
// when the operator wrote something that was not a count.
func (h *Handler) reconfigCount(name, spec string) int {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0
	}
	v, err := strconv.Atoi(spec)
	if err != nil || v < 0 {
		h.logger.Warn(logging.DestinationHTTP,
			"Ignoring an unreadable job count; the confirmation it gates is off",
			"setting", name, "value", spec)
		return 0
	}
	return v
}
