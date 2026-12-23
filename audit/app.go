package audit

import "context"

// AppRecorder takes application events. *Journal is one; a nil *Journal
// records nothing.
type AppRecorder interface {
	RecordApp(ctx context.Context, e AppEvent)
}

var _ AppRecorder = (*Journal)(nil)

// Outcomes of an application event.
const (
	OutcomeSuccess = "success"
	OutcomeFailure = "failure"
	OutcomeDenied  = "denied"
)

// Application event types the web API (htcondor-api) records. See the
// package documentation for what each one carries.
//
//nolint:gosec // G101: event type names, not credentials
const (
	AppSuperuserMode    = "app.superuser.mode"
	AppSuperuserAction  = "app.superuser.action"
	AppSuperuserRefused = "app.superuser.refused"

	AppAPIKeyCreated     = "app.apikey.created"
	AppAPIKeyRevoked     = "app.apikey.revoked"
	AppAPIKeyUsed        = "app.apikey.used"
	AppAPIKeyEntitlement = "app.apikey.entitlement"

	AppConsent       = "app.consent"
	AppGrantRevoked  = "app.oauth.grant_revoked"
	AppGrantChanged  = "app.oauth.grant_changed"
	AppClientChanged = "app.oauth.client_changed"
	AppTokenIssued   = "app.token.issued"
	AppTokenRevoked  = "app.token.revoked"

	AppIdentityMapped  = "app.identity.mapped"
	AppSessionSignIn   = "app.session.signin"
	AppSessionSignOut  = "app.session.signout"
	AppSessionUpgraded = "app.session.upgraded"
	AppSessionEnded    = "app.session.ended"
	AppRequestRefused  = "app.request.refused"
	AppStreamEnded     = "app.stream.ended"

	AppAPIRequest = "app.api.request"

	AppMCPInitialize = "app.mcp.initialize"
	AppMCPToolCall   = "app.mcp.tool_call"

	AppJobExec    = "app.job.exec"
	AppJobSSH     = "app.job.ssh"
	AppJobDesktop = "app.job.desktop"

	AppSSHGatewayLockoutStart = "app.sshgateway.lockout.start"
	AppSSHGatewayLockoutEnd   = "app.sshgateway.lockout.end"

	AppPlacementChangeset     = "app.placement.changeset"
	AppPlacementAccessRequest = "app.placement.access_request"
	AppPlacementRecord        = "app.placement.record"

	AppSCIMUser  = "app.scim.user"
	AppSCIMGroup = "app.scim.group"

	// Database-managed access groups (access:<name>), provisional
	// access among them: a membership granted, its expiry moved, moved
	// to a standing group, ended at expiry, or ended by hand.
	AppAccessGrant   = "app.access.grant"
	AppAccessExtend  = "app.access.extend"
	AppAccessPromote = "app.access.promote"
	AppAccessExpire  = "app.access.expire"
	AppAccessRevoke  = "app.access.revoke"
	// An access group created or deleted.
	AppAccessGroupCreate = "app.access.group_create"
	AppAccessGroupDelete = "app.access.group_delete"

	// Projects on the schedd's records: a project created, edited,
	// disabled, enabled or deleted, and a member or lead added, changed
	// or removed.
	AppProject       = "app.project"
	AppProjectMember = "app.project.member"

	AppSiteAgentEnrollment     = "app.siteagent.enrollment"
	AppSiteAgentSession        = "app.siteagent.session"
	AppSiteAgentClusterRemoved = "app.siteagent.cluster_removed"
	AppSiteAgentJob            = "app.siteagent.job"

	AppSiteAppIncarnation = "app.siteapp.incarnation"
)
