package main

import (
	"slices"
	"sort"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Reconfigure: what a running htcondor-api does with SIGHUP (or condor_reconfig,
// which arrives as DC_RECONFIG and runs the same path).
//
// The daemon framework reloads the configuration file and re-applies log levels
// on its own. Everything else about this server is read once at startup and
// copied into the running objects, so until a parameter is listed here a change
// to it either does nothing or is not noticed at all. The second case is the
// one that costs an operator an afternoon: reconfigure appeared to succeed, and
// the setting they edited simply never took.
//
// So every parameter in this table is one the daemon has an answer for. Those
// with an apply function are installed on the running server; those without are
// reported as needing a restart, naming the parameter. Making a parameter
// dynamic means writing its setter (see httpserver/reconfig.go) and moving it
// up into the dynamic group -- the reporting half then takes care of itself.
type reconfigParam struct {
	// name is the bare parameter name. Lookup goes through config.Get, so
	// the daemon's subsystem and -local-name scoping applies, exactly as it
	// did when the value was first read at startup.
	//
	// Prefer fromKnob for a setting the knob table declares: the name
	// then comes from the declaration, and TestReconfigScopesMatchTheKnobs
	// checks that this table and the declared reload scope agree.
	name string
	// apply installs a new value on the running server. Nil means the
	// parameter is read only at startup and a change requires a restart.
	apply func(reconfigTarget, string)
	// supersedes names an obsolete spelling of this setting, read when
	// this one is unset -- the same precedence the startup read applies
	// (supersededGroupSetting in main.go), so a reconfigure cannot
	// resolve a value differently from the daemon that started.
	//
	// The resolved value is what diff remembers and compares, so a
	// change to the OLD setting is seen and applied too, without the
	// old name needing a table entry that would bypass the precedence.
	supersedes string
}

// fromKnob makes a restart-required entry for a declared setting: the
// daemon reads it once at startup, so a reconfigure reports it rather
// than applying it.
func fromKnob(k config.Knob) reconfigParam {
	return reconfigParam{name: k.Name()}
}

// A dynamic entry for a declared setting is written out rather than
// built by fromKnob, because it carries an apply as well as the name:
// see the two MCP group entries below. TestReconfigScopesMatchTheKnobs
// is what says so when one is declared scope: reconfig and listed
// without an apply.

// reconfigTarget is the running server a reconfigure updates. It is an
// interface, not *httpserver.Server, so the table and its bookkeeping can be
// exercised without standing up an HTTP server; *httpserver.Server satisfies it
// through the setters in httpserver/reconfig.go.
type reconfigTarget interface {
	SetMCPInstructions(string)
	SetMCPAccessGroups(string)
	SetMCPAccessUsers(string)
	SetMCPReadGroups(string)
	SetMCPReadUsers(string)
	SetMCPWriteGroups(string)
	SetMCPWriteUsers(string)
	SetAnyUserReadGroups(string)
	SetAnyUserReadUsers(string)
	SetAnyUserWriteGroups(string)
	SetAnyUserWriteUsers(string)
	SetWebUIAccessGroups(string)
	SetWebUIAccessUsers(string)
	SetWebUIAppOnlyGroups(string)
	SetWebUIAdminGroups(string)
	SetWebUISiteName(string)
	SetWebUISiteTagline(string)
	SetWebUIFooterLogos(string)
	SetWebUIBrandingDir(string)
	SetWebUICustomCSS(string)
	SetWebUIFavicon(string)
	SetWebUIPrivacyFile(string)
	SetWebUIPrivacyURL(string)
	SetWebUITermsFile(string)
	SetWebUITermsURL(string)
	SetSuperuserGroups(string)
	SetProjectLeadsFile(string)
	SetProjectLeadsGroup(string)
	SetMCPSkillsDir(string)
	SetPprofListenAddr(string)
	// SetSiteAppPolicy takes the configuration itself rather than one
	// value: an app's policy is several parameters, and which apps
	// exist is not known until they are read.
	SetSiteAppPolicy(*config.Config)
	// SetConnectorConfig takes the configuration itself for the same
	// reason SetSiteAppPolicy does: a diff cannot see a connector that
	// was not there before.
	SetConnectorConfig(*config.Config)
	// SetInteractiveProfiles takes the configuration itself for the
	// same reason: a profile is a parameter per setting.
	SetInteractiveProfiles(*config.Config)
	SetMCPDisabledTools(string)
	SetMCPReadOnly(string)
	SetMCPConfirmSubmitOver(string)
	SetMCPConfirmRemoveOver(string)
	SetInteractiveJupyter(string)
	SetInteractiveVSCode(string)
	SetInteractiveDesktop(string)
	SetInteractiveTerminal(string)
	SetMCPRedactSecrets(string)
	SetMCPRedactDisabledRules(string)
	SetChatInstructions(string)
	// ReloadAPAssignment re-reads the access point assignment's files
	// (the mapfile, the REST token) and drops cached answers.
	ReloadAPAssignment()
}

// reconfigParams is the table described above. It is deliberately a list of
// parameters this daemon actually consumes rather than every key in the
// configuration: a warning about a pool-wide knob htcondor-api never reads
// would be noise, and noise is what teaches operators to ignore warnings.
// Grouped by subsystem, with a comment on each group saying why its
// settings are dynamic or are not. ADD A NEW GROUP BESIDE THE ONES IT
// BELONGS WITH rather than at the end: appending every batch to the
// same place made unrelated batches conflict there, every time, over
// changes that never disagreed.
var reconfigParams = []reconfigParam{
	// --- Applied on reconfigure ---

	// Deployment-specific MCP guidance. Pure text handed to agents in the
	// initialize response, with nothing built from it, which is what makes
	// it safe to swap under live traffic.
	{
		name: "MCP_INSTRUCTIONS",
		apply: func(s reconfigTarget, v string) {
			s.SetMCPInstructions(v)
		},
	},

	// Which MCP tools this site offers. The catalogue is rebuilt per
	// call and the check runs on every dispatch, so nothing is
	// constructed from this and a change takes effect on the next
	// request -- including for sessions already connected, which is the
	// point: a tool withdrawn because policy changed should stop working
	// without waiting for agents to reconnect.
	{
		name: knobs.MCPDisabledTools.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPDisabledTools(v)
		},
	},

	// Whether this access point serves MCP read-only. Dynamic for the
	// same reason, and for one more: it is the setting an operator
	// reaches for when an agent has just done something they did not
	// expect, which is the worst possible moment to be told to restart
	// the daemon.
	{
		name: knobs.MCPReadOnly.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPReadOnly(v)
		},
	},

	// The job counts above which the MCP submit and remove tools ask a
	// person to confirm. Dynamic for the same reason as the setting
	// above, and reachable the same way: an operator who has just seen
	// an agent act at an unexpected scale wants the gate up for the
	// sessions already connected, not at the next restart.
	{
		name: knobs.MCPConfirmSubmitOver.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPConfirmSubmitOver(v)
		},
	},
	{
		name: knobs.MCPConfirmRemoveOver.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPConfirmRemoveOver(v)
		},
	},

	// The profiling listener. Dynamic because a restart replaces the
	// process whose memory was the question: a profiler that needed one
	// could only ever look at a daemon that had just started.
	//
	// The only apply here that does I/O, and so the only one that can
	// fail. SetPprofListenAddr logs a refused address and leaves the
	// profiler off; at startup the same failure stops the daemon.
	{
		name: knobs.PprofListenAddr.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetPprofListenAddr(v)
		},
	},

	// Whether anything may reach into a running job. NOT dynamic: the
	// SSH gateway's listener is built at startup, and a setting that
	// closed the tool surface while leaving the port open would be the
	// worst of both. An operator turning this off restarts the daemon,
	// and is told so rather than left to discover it.
	fromKnob(knobs.SSHToJob.Knob),

	// Which built-in interactive applications this access point offers.
	// Dynamic because nothing is built from them: each is a check made
	// when a session is created. Restarting the daemon to stop new
	// notebooks being made would drop every notebook already running,
	// which is precisely what these settings take care not to do.
	{
		name:  knobs.InteractiveJupyter.Name(),
		apply: func(s reconfigTarget, v string) { s.SetInteractiveJupyter(v) },
	},
	{
		name:  knobs.InteractiveVSCode.Name(),
		apply: func(s reconfigTarget, v string) { s.SetInteractiveVSCode(v) },
	},
	{
		name:  knobs.InteractiveDesktop.Name(),
		apply: func(s reconfigTarget, v string) { s.SetInteractiveDesktop(v) },
	},
	{
		name:  knobs.InteractiveTerminal.Name(),
		apply: func(s reconfigTarget, v string) { s.SetInteractiveTerminal(v) },
	},

	// Credential masking on MCP tool results. Both settings only decide
	// which rules a result is run through, and the rule set is rebuilt on
	// the reconfigure goroutine and swapped atomically, so a change takes
	// effect on the next tool call. Dynamic for the same reason the
	// disabled-tool list is: a site that discovers its output is leaking
	// a credential, or that a rule is eating something it needs, should
	// not have to restart the daemon to say so.
	{
		name: knobs.MCPRedactSecrets.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPRedactSecrets(v)
		},
	},
	{
		name: knobs.MCPRedactDisabledRules.Name(),
		apply: func(s reconfigTarget, v string) {
			s.SetMCPRedactDisabledRules(v)
		},
	},

	// Authorization group lists. Each is only a membership test on a
	// request -- nothing is constructed from one -- so they can be swapped
	// under live traffic. These are also the settings most often wrong on
	// a first deployment, where the alternative to a reconfigure is
	// restarting the daemon to find out whether the fix was right.
	//
	// Sessions already granted keep their grant until they refresh, at
	// which point the reauthorization path re-runs the policy.
	//
	// Each group setting carries the singular spelling it replaced, so
	// an operator who has not migrated still gets their value applied
	// -- and gets the plural setting's value instead the moment they
	// write one. The user halves are new and supersede nothing.
	{
		name: knobs.MCPAccessGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.MCPAccessGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetMCPAccessGroups(v) },
	},
	{
		name:  knobs.MCPAccessUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetMCPAccessUsers(v) },
	},
	{
		name: knobs.MCPReadGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.MCPReadGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetMCPReadGroups(v) },
	},
	{
		name:  knobs.MCPReadUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetMCPReadUsers(v) },
	},
	{
		name: knobs.MCPWriteGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.MCPWriteGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetMCPWriteGroups(v) },
	},
	{
		name:  knobs.MCPWriteUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetMCPWriteUsers(v) },
	},
	// Who may REQUEST the two cross-user entitlements. Each group
	// setting carries the obsolete spelling it replaced, so an operator
	// who has not migrated still gets their value applied on
	// reconfigure -- and gets the new setting's value instead the
	// moment they write one.
	//
	// staticcheck reports the read of the obsolete name for the reason
	// it does at the startup read in main.go.
	{
		name: knobs.AnyUserReadGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.MCPAdminGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetAnyUserReadGroups(v) },
	},
	{
		name:  knobs.AnyUserReadUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetAnyUserReadUsers(v) },
	},
	{
		name: knobs.AnyUserWriteGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.MCPSuperuserGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetAnyUserWriteGroups(v) },
	},
	{
		name:  knobs.AnyUserWriteUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetAnyUserWriteUsers(v) },
	},
	// Reloaded unconditionally in reconfigure() as well; this entry is what
	// handles the path being changed or cleared.
	//
	// A running daemon also polls this directory on its own
	// (HTTP_API_MCP_SKILLS_RELOAD_INTERVAL), so a checkout updated in place
	// no longer needs a reconfigure at all. What a reconfigure adds is
	// immediacy and an unconditional re-read: the poll skips files whose
	// size and modification time are unchanged, and this does not.
	{
		name:  knobs.MCPSkillsDir.Name(),
		apply: func(s reconfigTarget, v string) { s.SetMCPSkillsDir(v) },
	},
	// The web chat assistant's half of MCP_INSTRUCTIONS: the operator's
	// own rules, handed to the model on every turn. Re-read on every
	// reconfigure rather than only when the path changes, because the
	// usual reason to reload is that the file's contents were edited --
	// the same reasoning as HTTP_API_MCP_SKILLS_DIR above.
	{
		name:  knobs.LLMOperatorInstructionsFile.Name(),
		apply: func(s reconfigTarget, v string) { s.SetChatInstructions(v) },
	},
	{
		name: knobs.WebUIAccessGroups.Name(),
		//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
		supersedes: knobs.WebUIAccessGroup.Name(),
		apply:      func(s reconfigTarget, v string) { s.SetWebUIAccessGroups(v) },
	},
	{
		name:  knobs.WebUIAccessUsers.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIAccessUsers(v) },
	},
	{
		name:  knobs.WebUIAppOnlyGroup.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIAppOnlyGroups(v) },
	},
	{
		name:  knobs.WebUIAdminGroup.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIAdminGroups(v) },
	},

	// Web UI branding. Read when a page is served and nothing built
	// from any of it, so an operator trying their logos and colours out
	// sees each attempt on the next page load rather than on the next
	// restart. The file-valued ones are re-checked, so a path that was
	// wrong at startup starts working here.
	{
		name:  knobs.WebUISiteName.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUISiteName(v) },
	},
	{
		name:  knobs.WebUISiteTagline.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUISiteTagline(v) },
	},
	{
		name:  knobs.WebUIFooterLogos.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIFooterLogos(v) },
	},
	{
		name:  knobs.WebUIBrandingDir.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIBrandingDir(v) },
	},
	{
		name:  knobs.WebUICustomCSS.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUICustomCSS(v) },
	},
	{
		name:  knobs.WebUIFavicon.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIFavicon(v) },
	},
	// The site's policy pages. Reloadable on the same terms: the
	// document is read when the page is served, so an operator
	// correcting a sentence does not need a restart -- and neither
	// does one turning a page on for the first time.
	{
		name:  knobs.WebUIPrivacyFile.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIPrivacyFile(v) },
	},
	{
		name:  knobs.WebUIPrivacyURL.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUIPrivacyURL(v) },
	},
	{
		name:  knobs.WebUITermsFile.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUITermsFile(v) },
	},
	{
		name:  knobs.WebUITermsURL.Name(),
		apply: func(s reconfigTarget, v string) { s.SetWebUITermsURL(v) },
	},
	// Membership only: superuser mode is built at startup, so this cannot
	// switch it on in a running daemon. Emptying it does switch it off.
	{
		name:  knobs.SuperuserGroup.Name(),
		apply: func(s reconfigTarget, v string) { s.SetSuperuserGroups(v) },
	},
	// Project leads. Membership tests only, like the groups above, with
	// the same limit: they cannot switch superuser mode on in a daemon
	// that started without it. The file is also re-read unconditionally
	// in reconfigure(), since editing it is the usual reason to send one.
	{
		name:  knobs.ProjectLeadsFile.Name(),
		apply: func(s reconfigTarget, v string) { s.SetProjectLeadsFile(v) },
	},
	{
		name:  knobs.ProjectLeadsGroup.Name(),
		apply: func(s reconfigTarget, v string) { s.SetProjectLeadsGroup(v) },
	},

	// --- Restart required (read once at startup) ---

	// The server's own identity. Beyond the links it builds, this is the
	// OAuth2 and IDP issuer: it is the `iss` of every token already issued
	// and the origin of the redirect URIs registered clients hold, so it
	// cannot be swapped under live sessions without invalidating them.
	fromKnob(knobs.BaseURL.Knob),
	fromKnob(knobs.MCPBaseURL.Knob),

	// Where this daemon logs, opened once when the logger is built, and
	// the schedd log it tails for the job change stream, opened once
	// when the stream starts.
	fromKnob(knobs.Log.Knob),
	fromKnob(knobs.JobQueueLog.Knob),

	// Read when their one consumer is built: the staging directory for
	// JupyterLab submissions, the credd service-name prefix connected
	// accounts are stored under, and how often the pool is pinged for
	// what /readyz reports.
	fromKnob(knobs.JupyterWorkDir.Knob),
	fromKnob(knobs.ConnectorPrefix.Knob),
	fromKnob(knobs.PingInterval.Knob),

	// Listener and credentials, all bound or opened during startup.
	fromKnob(knobs.ListenAddr.Knob),
	// The separate MCP listener, bound at the same time.
	fromKnob(knobs.MCPListenAddr.Knob),
	// The older spelling of the same thing, listed so a change to it is
	// reported as needing a restart rather than silently ignored. An
	// operator still using the alias is the one most likely to be
	// surprised.
	//nolint:staticcheck // SA1019: honoring a setting an operator may still have set
	fromKnob(knobs.Listen.Knob),
	// The HTCondor command socket, bound at the same time.
	fromKnob(knobs.CommandListenAddr.Knob),
	fromKnob(knobs.SigningKey.Knob),
	fromKnob(knobs.KEKFile.Knob),
	fromKnob(knobs.TLSCert.Knob),
	fromKnob(knobs.TLSKey.Knob),
	// Read at startup like the pair above and, until now, listed
	// nowhere: a change to it did nothing and nothing said so.
	fromKnob(knobs.TLSCACert.Knob),

	// The built-in identity provider, stood up once at startup: turning
	// it on or off, and the issuer and token lifetimes it stamps into
	// everything it has already signed.
	fromKnob(knobs.EnableIDP.Knob),
	fromKnob(knobs.IDPIssuer.Knob),
	fromKnob(knobs.IDPAccessTokenLifespan.Knob),
	fromKnob(knobs.IDPRefreshTokenLifespan.Knob),

	// The reservations subsystem. Restart-required, and listed so a
	// change says so: the controller, the admin routes and the
	// stamping pass are all built once at startup from these, and
	// before this entry a change to any of them was neither applied
	// nor reported -- an operator who turned reservations on and
	// reconfigured was told nothing and got nothing.
	fromKnob(knobs.Reservations.Knob),
	fromKnob(knobs.ReservationClaims.Knob),
	fromKnob(knobs.ReservationEPConstraint.Knob),
	fromKnob(knobs.ReservationStampBudget.Knob),
	// Site agents: read once at startup, so a reconfigure reports that
	// a change needs a restart.
	fromKnob(knobs.SiteAgent.Knob),
	fromKnob(knobs.SiteAgentDir.Knob),
	// The client builds (client_dist.go), likewise.
	fromKnob(knobs.ClientDir.Knob),
	fromKnob(knobs.SiteAgentGroups.Knob),
	fromKnob(knobs.SiteAgentCacheLimit.Knob),
	fromKnob(knobs.SiteAgentHoldAfter.Knob),
	fromKnob(knobs.SiteAgentLease.Knob),
	fromKnob(knobs.SiteAgentMaxClusters.Knob),
	fromKnob(knobs.SiteAgentMaxClustersPerUser.Knob),
	fromKnob(knobs.SiteAgentMaxActiveJobs.Knob),
	fromKnob(knobs.SiteAgentMaxInputBytes.Knob),
	fromKnob(knobs.SiteAgentMaxTransfers.Knob),
	fromKnob(knobs.SiteAgentMaxTransfersPerUser.Knob),
	fromKnob(knobs.SiteAgentMaxPendingEnrollments.Knob),
	fromKnob(knobs.SiteAgentMaxPendingTasks.Knob),
	fromKnob(knobs.SiteAgentMinVersion.Knob),
	// Annexes: read once at startup, like the site agents, and the
	// HTCondor-CEs they may be launched on.
	fromKnob(knobs.Annex.Knob),
	fromKnob(knobs.AnnexCEInstances.Knob),

	// How an MCP client registers and connects. All restart-required:
	// the transport is chosen when /mcp is routed, and the two
	// registration mechanisms are decided when the OAuth2 server is
	// built. Listed so a change says so -- before this a change to any
	// of them was neither applied nor reported, and an operator who
	// turned dynamic client registration off and reconfigured was told
	// nothing while clients kept registering.
	fromKnob(knobs.MCPCIMD.Knob),
	fromKnob(knobs.MCPCIMDAllowedHosts.Knob),
	fromKnob(knobs.MCPDCR.Knob),
	fromKnob(knobs.MCPTokenExchangeIssuers.Knob),
	fromKnob(knobs.MCPTransport.Knob),

	// Who is in front of this server, and whether it believes a header
	// about who the user is. Restart-required: the trusted-proxy
	// networks are parsed once when the Handler is built, and the
	// username header is read into it there too. Listed so a change
	// says so -- before this, adding a proxy to either list and
	// reconfiguring was neither applied nor reported, which on the
	// username header is a security setting silently not taking
	// effect.
	fromKnob(knobs.TrustedProxies.Knob),
	fromKnob(knobs.UserHeader.Knob),
	fromKnob(knobs.UserHeaderTrustedProxies.Knob),

	// The same for the OAuth2 authorization server this one is. The
	// lifespans are handed to the provider when it is built, so a
	// change reaches nothing already issued and nothing issued next
	// either until a restart.
	fromKnob(knobs.OAuth2AccessTokenLifespan.Knob),
	fromKnob(knobs.OAuth2RefreshTokenLifespan.Knob),
	fromKnob(knobs.OAuth2MaxGrantLifetime.Knob),

	// Browser session lifetimes, handed to the session store when it is
	// built.
	fromKnob(knobs.SessionIdleTimeout.Knob),
	fromKnob(knobs.SessionMaxLifetime.Knob),

	// The retention sweep's window, read when the sweeper is started.
	fromKnob(knobs.TokenRetention.Knob),

	// Whether the user header is trusted from anywhere, decided when
	// the handler is built. Listed so that turning it off in the
	// configuration and reconfiguring does not look like it worked.
	fromKnob(knobs.UserHeaderTrustAny.Knob),

	// The SSH gateway. The listener is bound, and the host and CA keys
	// are loaded or generated, once at startup; the lockout is built
	// with the gateway and its banlist keeps its own counters, so a
	// reconfigure would have to restart the listener to change any of
	// it. None of these was listed before, so a change to any of them
	// did nothing and nothing said so.
	fromKnob(knobs.SSHGatewayAddress.Knob),
	fromKnob(knobs.SSHGatewayIssuer.Knob),
	fromKnob(knobs.SSHGatewayHost.Knob),
	fromKnob(knobs.SSHHostKeyFile.Knob),
	fromKnob(knobs.SSHCAKeyFile.Knob),
	fromKnob(knobs.SSHGatewayLockoutThreshold.Knob),
	fromKnob(knobs.SSHGatewayLockoutNetThreshold.Knob),
	fromKnob(knobs.SSHGatewayLockoutWindow.Knob),
	fromKnob(knobs.SSHGatewayLockoutTime.Knob),
	fromKnob(knobs.SSHGatewayLockoutMaxTime.Knob),
	fromKnob(knobs.SSHGatewayLockoutTrusted.Knob),
	fromKnob(knobs.SSHGatewayLockoutDisable.Knob),
	fromKnob(knobs.SSHGatewaySessionCPUs.Knob),
	fromKnob(knobs.SSHGatewaySessionMemoryMB.Knob),
	fromKnob(knobs.SSHGatewaySessionDiskMB.Knob),

	// The chat assistant's upstream. All four are read when the chat
	// engine is built and none was listed, so a site that pointed the
	// server at a different gateway and reconfigured kept talking to
	// the old one with nothing said. The site-policy file is the
	// exception and is applied dynamically, above.
	fromKnob(knobs.LLMAPIKeyFile.Knob),
	fromKnob(knobs.LLMAPIURL.Knob),
	fromKnob(knobs.LLMModel.Knob),
	fromKnob(knobs.LLMAuthScheme.Knob),

	// The two MCP request deadlines. Both are captured when the
	// handler is built and advertised to agents in a tool schema, so a
	// change reaches neither a running request nor a client that has
	// already read the schema. Neither was listed before.
	fromKnob(knobs.MCPMaxRequestDuration.Knob),
	fromKnob(knobs.MCPWatchMaxWait.Knob),

	// The JupyterLab limits and grace periods. Each is stamped into a
	// session's submit description when the session is created, so a
	// change reaches sessions created after a restart and no others --
	// and none of the four was listed before, so a change reached
	// nothing at all and nothing said so.
	fromKnob(knobs.JupyterMaxLifetimeSec.Knob),
	fromKnob(knobs.JupyterKernelIdleSec.Knob),
	fromKnob(knobs.JupyterStartGraceSec.Knob),
	fromKnob(knobs.JupyterReconnectGraceSec.Knob),

	// The +jobs sandbox cache, sized when the file service is built.
	fromKnob(knobs.SandboxCacheDir.Knob),
	fromKnob(knobs.SandboxCacheMB.Knob),
	fromKnob(knobs.SandboxMaxGB.Knob),

	// The HTTP server's timeouts, captured when it was built.
	fromKnob(knobs.ReadTimeout.Knob),
	fromKnob(knobs.WriteTimeout.Knob),
	fromKnob(knobs.IdleTimeout.Knob),

	// Where an upload buffers. Read once when the handler is built.
	fromKnob(knobs.SpoolBufferDir.Knob),

	// Whether MCP serves OAuth2 at all. It decides which routes the mux
	// is built with and whether the provider is constructed, both of
	// which happen once.
	fromKnob(knobs.MCPOAuth2.Knob),

	// OAuth2 / IDP wiring, captured when the provider was constructed.
	fromKnob(knobs.OAuth2Issuer.Knob),
	fromKnob(knobs.OAuth2IDP.Knob),
	fromKnob(knobs.OAuth2ClientID.Knob),
	// Discovery's fallbacks and the redirect, read with the rest of
	// the provider wiring and previously listed nowhere.
	fromKnob(knobs.OAuth2AuthURL.Knob),
	fromKnob(knobs.OAuth2TokenURL.Knob),
	fromKnob(knobs.OAuth2UserinfoURL.Knob),
	fromKnob(knobs.OAuth2RedirectURL.Knob),
	fromKnob(knobs.OAuth2ClientSecretFile.Knob),
	fromKnob(knobs.OAuth2Scopes.Knob),
	fromKnob(knobs.OAuth2UsernameClaim.Knob),
	fromKnob(knobs.OAuth2GroupsClaim.Knob),
	fromKnob(knobs.OAuth2Requirements.Knob),
	fromKnob(knobs.IdentityMapStripDomain.Knob),
	fromKnob(knobs.IdentityMapRequirements.Knob),

	// The rest of the identity-mapping cluster. Restart-required: the
	// strategies, the account index and the group lookup are all built
	// once when the Handler is. Listed so a change says so -- before
	// this, changing where groups come from, or which passwd file backs
	// the index, was neither applied nor reported.
	fromKnob(knobs.IdentityMap.Knob),
	fromKnob(knobs.IdentityMapPasswdFile.Knob),
	fromKnob(knobs.IdentityMapTTL.Knob),
	fromKnob(knobs.GroupSource.Knob),

	// The skills poll's ticker is started once, when the MCP server is
	// built. Changing how often it fires needs a restart; changing what it
	// reads does not (see HTTP_API_MCP_SKILLS_DIR above).
	{name: knobs.MCPSkillsReloadInterval.Name()},

	// The connector output sweep's ticker is likewise started once. Which
	// connectors exist, and their policy, do reload; how often finished
	// jobs' results are appended does not.
	fromKnob(knobs.ConnectorOutputSweepInterval.Knob),

	// Authorization groups. Worth making dynamic later -- they are consulted
	// per request -- but some are also folded into policy objects at
	// startup, so they need their setters before they can move up.
	{name: "MCP_ADMIN_USERS"},

	// API-key entitlement policy, read per request but off the Handler's
	// own fields, which are set once at construction.
	fromKnob(knobs.APIKeyEntitlementTTL.Knob),
	fromKnob(knobs.ServiceKeyMaxLifetime.Knob),

	// Pool query policy, compiled into the attribute allowlist at startup.
	fromKnob(knobs.PoolQueryIdentity.Knob),
	fromKnob(knobs.PoolQueryExtraAttrs.Knob),

	// Submit-time policy, compiled into the submit policy at startup.
	fromKnob(knobs.SubmitFileDefaults.Knob),
	fromKnob(knobs.SubmitFileOverrides.Knob),

	// Idempotency-key enforcement, folded into the Guard at startup.
	// Restart-only on purpose rather than for want of a setter: the
	// Guard holds the claims, and rebuilding it would drop every key
	// claimed in the retention window -- turning a reconfig into a
	// window in which a retry is accepted twice.
	fromKnob(knobs.IdempotencyKeyCheck.Knob),
	fromKnob(knobs.IdempotencyKeyRetention.Knob),
	fromKnob(knobs.IdempotencyKeyTimeout.Knob),
	fromKnob(knobs.IdempotencyKeyHistoryWindow.Knob),
	fromKnob(knobs.InteractiveRequirements.Knob),
	fromKnob(knobs.DagmanPath.Knob),
	fromKnob(knobs.DagmanEnvironment.Knob),
	fromKnob(knobs.InteractiveExtraSubmit.Knob),
	fromKnob(knobs.BuildExtraSubmit.Knob),
	fromKnob(knobs.BuildRequirements.Knob),
	fromKnob(knobs.BuildStagingBase.Knob),
	fromKnob(knobs.VSCodeImage.Knob),
	fromKnob(knobs.DesktopImage.Knob),
	fromKnob(knobs.DesktopVMImage.Knob),
	fromKnob(knobs.BuildDefaultCPUs.Knob),
	fromKnob(knobs.BuildDefaultMemoryMB.Knob),
	fromKnob(knobs.BuildDefaultDiskMB.Knob),
	fromKnob(knobs.BuildMaxCPUs.Knob),
	fromKnob(knobs.BuildMaxMemoryMB.Knob),
	fromKnob(knobs.BuildMaxDiskMB.Knob),

	// Tool-usage statistics. The flush ticker is started once and the
	// collector is registered once, both when the handler is built, so
	// every one of these is read at startup and nowhere else.
	fromKnob(knobs.ToolStatsFlushInterval.Knob),
	fromKnob(knobs.ToolStatsMaxLabelValues.Knob),
	fromKnob(knobs.ToolStatsMaxSeries.Knob),
	fromKnob(knobs.ToolStatsOmitUser.Knob),

	// The utilization page's ceiling on jobs per analysis, read when the
	// handler is built.
	fromKnob(knobs.UtilizationMaxJobs.Knob),

	// The ceiling on one upload command, copied into the handler and
	// into the MCP server it builds, both at startup.
	fromKnob(knobs.SpoolMaxUploadBytes.Knob),

	// The largest file a job-file download URL serves, copied into the
	// handler and into the MCP server it builds, both at startup.
	fromKnob(knobs.JobFileShareMaxBytes.Knob),

	// IDTOKENs minted into a job's input sandbox: which levels, and for
	// how long at most. Copied into the handler at startup.
	fromKnob(knobs.JobIDTokenScopes.Knob),
	fromKnob(knobs.JobIDTokenGroups.Knob),
	fromKnob(knobs.JobIDTokenMaxLifetime.Knob),

	// A job's credential for its own access point. The refresher is
	// started once, with both.
	fromKnob(knobs.JobAPToken.Knob),
	fromKnob(knobs.JobAPTokenLifetime.Knob),

	// Reaching daemons behind CCB. Restart-required: the dialer is
	// built once at startup. Listed so a change says so -- before
	// these a change to either was neither applied nor reported.
	fromKnob(knobs.CCBStreaming.Knob),
	fromKnob(knobs.CCBLearnedTTL.Knob),

	// Runtime estimates. Also restart-required: the refresh ticker and
	// the first backfill pass are started once.
	fromKnob(knobs.RuntimeEstimateInterval.Knob),
	fromKnob(knobs.RuntimeEstimateBackfill.Knob),

	// The inbound HTCondor port. Restart-required: the listener is
	// bound once, and the advertised address is computed from it then.
	fromKnob(knobs.SharedPort.Knob),
	fromKnob(knobs.SharedPortAddress.Knob),
	// Settings with no siblings. All restart-required: each is read
	// once into the Handler or into a client built at startup. Listed
	// so a change to any of them says so rather than being ignored.
	fromKnob(knobs.Advertise.Knob),
	fromKnob(knobs.CreddAddress.Knob),
	fromKnob(knobs.DBMirrorTokenSubject.Knob),
	fromKnob(knobs.ScheddAdminIdentity.Knob),
	fromKnob(knobs.DBPath.Knob),
	fromKnob(knobs.EnableMCP.Knob),
	fromKnob(knobs.MetricsPublic.Knob),
	fromKnob(knobs.OAuth2RevocationOracles.Knob),
	fromKnob(knobs.RequiredCredentials.Knob),
	fromKnob(knobs.RESTStats.Knob),
	fromKnob(knobs.SuperuserFallbackIdentity.Knob),
	fromKnob(knobs.TemplateGlobalPath.Knob),
	fromKnob(knobs.UpstreamRefresh.Knob),

	// Tracing. Restart-required: the TracerProvider, the HTTP span
	// middleware and the dbrpc trace option are installed at startup.
	fromKnob(knobs.OTelEndpoint.Knob),
	fromKnob(knobs.OTelSampleRatio.Knob),

	// Placement onboarding, read when the handler is built.
	fromKnob(knobs.PlacementDisable.Knob),
	fromKnob(knobs.PlacementIdentityClaims.Knob),
	fromKnob(knobs.PlacementDisplayNameClaims.Knob),
	fromKnob(knobs.PlacementDeviceClients.Knob),
	fromKnob(knobs.PlacementScheddHost.Knob),
	fromKnob(knobs.PlacementCollectorHost.Knob),
	fromKnob(knobs.PlacementPrefillDomains.Knob),
	fromKnob(knobs.PlacementRequestRetention.Knob),
	fromKnob(knobs.PlacementTokenLifetime.Knob),
	fromKnob(knobs.TokenRequireProject.Knob),
	// Where accounts and projects are written, decided when the handler
	// is built.
	fromKnob(knobs.AccountDirectory.Knob),
	// How far ahead a lead may set a member's expiry, read when the
	// handler is built.
	fromKnob(knobs.ProjectMemberMaxDuration.Knob),
	// The generic account pool, read when the handler is built.
	fromKnob(knobs.GenericOsUsers.Knob),
	fromKnob(knobs.GenericOsUsersKnob.Knob),
	fromKnob(knobs.GenericOsUserQuarantine.Knob),
	// Provisional access, read when the handler is built.
	fromKnob(knobs.ProvisionalGroup.Knob),
	fromKnob(knobs.ProvisionalDefaultDuration.Knob),
	fromKnob(knobs.ProvisionalMaxDuration.Knob),
	fromKnob(knobs.OsUserMinUid.Knob),
	// Which placementd discovery accepts, decided when the handler is
	// built.
	fromKnob(knobs.PlacementdName.Knob),
	{name: "PLACEMENTD_HOST"},

	// SCIM, mounted at startup.
	fromKnob(knobs.ScimEnable.Knob),
	fromKnob(knobs.ScimUidDomain.Knob),
	fromKnob(knobs.ScimMaxResults.Knob),
	fromKnob(knobs.ScimGroups.Knob),
	fromKnob(knobs.ScimMirror.Knob),
	fromKnob(knobs.ScimMirrorMaxStaleness.Knob),
	fromKnob(knobs.ScimAPIKeyMaxLifetime.Knob),
	fromKnob(knobs.ScimProtectedUsers.Knob),

	// Mirror routing, resolved into a discovery locator at startup.
	fromKnob(knobs.DBMirrorName.Knob),
	fromKnob(knobs.DBMirrorAddress.Knob),
	fromKnob(knobs.DBMirrorRequired.Knob),
	fromKnob(knobs.DBMirrorMaxLimit.Knob),
	fromKnob(knobs.DBMirrorMaxProjectedLimit.Knob),

	// Multi-AP mode: which mode the server runs in, and what it reads
	// from, are decided when the handler is built.
	fromKnob(knobs.ScheddConstraint.Knob),
	fromKnob(knobs.HubName.Knob),
	fromKnob(knobs.HubAddress.Knob),
	fromKnob(knobs.MultiAPStale.Knob),
	fromKnob(knobs.JobIDCodec.Knob),
	fromKnob(knobs.BulkFreshSeconds.Knob),
	fromKnob(knobs.HubSwitchSeconds.Knob),
	fromKnob(knobs.HubSwitchMargin.Knob),
	fromKnob(knobs.HubFailAfter.Knob),
	fromKnob(knobs.HubSettleSeconds.Knob),
	// The assignment chain is built at startup; the mapfile's and token
	// file's contents are re-read on every reconfigure (see reconfigure).
	fromKnob(knobs.APAssignment.Knob),
	fromKnob(knobs.APAssignmentDefault.Knob),
	fromKnob(knobs.APAssignmentMapfile.Knob),
	fromKnob(knobs.APAssignmentRESTURL.Knob),
	fromKnob(knobs.APAssignmentRESTTokenFile.Knob),
	fromKnob(knobs.APAssignmentStaleSeconds.Knob),
	// The site app library and its rescan timer are built at startup,
	// so moving the directory or changing the interval needs a
	// restart. The POLICY in HTTP_API_SITE_APP_* is not here: it is
	// not one parameter per app, and a new app brings parameters this
	// table could not have been watching, so it is re-read whole on
	// every reconfigure (see reconfigure). The same goes for the
	// settings a bundle declares in its app.yaml, which are named by
	// the bundle rather than by knobs.yaml.
	fromKnob(knobs.SiteAppsDir.Knob),
	// The two grants that decide where a bundle may come from. Both
	// restart-required: the upload route and the GitHub client are
	// built once. Before these entries a change to either was neither
	// applied nor reported.
	fromKnob(knobs.SiteAppsUpload.Knob),
	fromKnob(knobs.SiteAppsGitHub.Knob),

	// Outbound webhooks: whether they are offered at all, and the
	// fan-out ceiling. Restart-required -- the evaluator and the
	// delivery worker are built once -- and listed so a change says so
	// rather than being silently ignored.
	fromKnob(knobs.Webhooks.Knob),
	fromKnob(knobs.WebhookFanoutLimit.Knob),
	fromKnob(knobs.SiteAppsReloadInterval.Knob),
}

// reconfigWatcher remembers what each known parameter was set to, so a
// reconfigure can report what actually changed rather than re-applying
// everything blindly.
type reconfigWatcher struct {
	srv    reconfigTarget
	logger *logging.Logger
	params []reconfigParam
	// prev is the value each parameter had the last time it was observed:
	// at startup, then after each reconfigure.
	prev map[string]string
}

// newReconfigWatcher snapshots the current value of every known parameter.
// cfg must be the configuration the server was built from, so the first
// reconfigure compares against what is actually running.
func newReconfigWatcher(cfg *config.Config, srv reconfigTarget, logger *logging.Logger) *reconfigWatcher {
	w := &reconfigWatcher{srv: srv, logger: logger, params: reconfigParams, prev: map[string]string{}}
	for _, p := range w.params {
		w.prev[p.name] = configValue(cfg, p.name)
	}
	return w
}

// reconfigure applies the parameters that can be applied and reports the ones
// that cannot. It is registered with daemon.OnReconfig, so it runs on the
// daemon's signal goroutine while requests are being served.
func (w *reconfigWatcher) reconfigure(cfg *config.Config) {
	applied, needRestart := w.diff(cfg)

	// The skill library is reloaded from disk on every reconfigure, not
	// only when HTTP_API_MCP_SKILLS_DIR changes. The usual reason to
	// reload is that the checkout the path points at was updated -- a git
	// pull, a new deployment of the site's documentation -- which a diff
	// of the setting itself cannot see. This is the only parameter here
	// whose meaning lives outside the configuration file.
	if dir := configValue(cfg, knobs.MCPSkillsDir.Name()); dir != "" {
		w.srv.SetMCPSkillsDir(dir)
		if !slices.Contains(applied, knobs.MCPSkillsDir.Name()) {
			applied = append(applied, knobs.MCPSkillsDir.Name())
		}
	}

	// Site app policy is spread over a parameter per app per setting,
	// and publishing a new app adds names nothing was watching. A diff
	// of any one of them cannot see that, so the whole lot is re-read
	// and the bundle directory rescanned on every reconfigure. This is
	// also how an operator makes a policy edit take effect now rather
	// than at the end of the reload interval.
	// Connector definitions are spread over a parameter per connector
	// per setting, and declaring a new one adds names nothing was
	// watching, so the whole lot is re-read on every reconfigure. Same
	// shape as site app policy directly above, and for the same reason.
	w.srv.SetConnectorConfig(cfg)

	// Interactive profiles likewise: a parameter per profile per
	// setting, re-read whole.
	w.srv.SetInteractiveProfiles(cfg)

	w.srv.SetSiteAppPolicy(cfg)

	// Same for the project leads file: its contents live outside the
	// configuration, so a diff of the path cannot see an edit to it.
	if path := configValue(cfg, knobs.ProjectLeadsFile.Name()); path != "" {
		if !slices.Contains(applied, knobs.ProjectLeadsFile.Name()) {
			w.srv.SetProjectLeadsFile(path)
			applied = append(applied, knobs.ProjectLeadsFile.Name())
		}
	}

	// The access point assignment mapfile and REST token live outside the
	// configuration too, and editing the mapfile is the usual reason to
	// reconfigure a multi-AP server. The backends themselves are built
	// at startup; their files are re-read here.
	if configValue(cfg, knobs.ScheddConstraint.Name()) != "" {
		w.srv.ReloadAPAssignment()
	}

	// Values can be secrets, so log which parameters changed, never what
	// they changed to.
	if len(applied) > 0 {
		w.logger.Info(logging.DestinationGeneral, "reconfigure: applied configuration changes",
			"parameters", applied)
	}
	if len(needRestart) > 0 {
		w.logger.Warn(logging.DestinationGeneral,
			"reconfigure: these parameters changed but are only read at startup; the running server still uses the old values. Restart htcondor-api to apply them",
			"parameters", needRestart)
	}
	if len(applied) == 0 && len(needRestart) == 0 {
		w.logger.Info(logging.DestinationGeneral, "reconfigure: no known parameter changed")
	}
}

// diff applies every changed dynamic parameter and returns the names of what it
// applied and what it could not, each sorted. It updates the remembered values,
// so a restart-only parameter is reported when it changes and not on every
// reconfigure thereafter.
func (w *reconfigWatcher) diff(cfg *config.Config) (applied, needRestart []string) {
	for _, p := range w.params {
		newVal := configValue(cfg, p.name)
		if newVal == "" && p.supersedes != "" {
			newVal = configValue(cfg, p.supersedes)
		}
		if newVal == w.prev[p.name] {
			continue
		}
		// Record the new value either way. A restart-only parameter is
		// reported once, when it changes, rather than on every
		// reconfigure from here until the daemon is restarted.
		w.prev[p.name] = newVal
		if p.apply == nil {
			needRestart = append(needRestart, p.name)
			continue
		}
		p.apply(w.srv, newVal)
		applied = append(applied, p.name)
	}
	sort.Strings(applied)
	sort.Strings(needRestart)
	return applied, needRestart
}

// configValue returns the resolved value of a parameter, or "" when it is
// unset. Unset and empty compare equal on purpose: for every parameter here
// they mean the same thing to the server, and distinguishing them would report
// a change when a config file merely spells the default out.
func configValue(cfg *config.Config, name string) string {
	if v, ok := cfg.Get(name); ok {
		return v
	}
	return ""
}
