// Code generated from knobs.yaml by go generate; DO NOT EDIT.

package knobs

import (
	"time"

	"github.com/htcondor/golang-htcondor/config"
)

// AccountDirectory is HTTP_API_ACCOUNT_DIRECTORY.
//
// Where accounts, projects and access approvals are written:
// placementd (condor_placementd's directory) or records (the schedd's
// owner and project records). It decides where SCIM, the user and
// project pages and access approvals write, and where SCIM Groups and
// project membership are read from. With records, the placementd's
// directory is not written. Set it to records when
// HTTP_API_PLACEMENT_DISABLE is true: the server refuses to start with
// placement off and this at placementd. Any other value refuses to
// start. See "Accounts on the schedd's records" in the operator guide.
var AccountDirectory = config.DefineString("HTTP_API_ACCOUNT_DIRECTORY", "placementd", config.Startup,
	"Where accounts, projects and access approvals are written: placementd (condor_placementd's directory) or records (the schedd's owner and project records). It decides where SCIM, the user and project pages and access approvals write, and where SCIM Groups and project membership are read from. With records, the placementd's directory is not written. Set it to records when HTTP_API_PLACEMENT_DISABLE is true: the server refuses to start with placement off and this at placementd. Any other value refuses to start. See \"Accounts on the schedd's records\" in the operator guide.")

// Advertise is HTTP_API_ADVERTISE.
//
// Advertise this API server to the collector, as an HTCondorAPI ad
// carrying the endpoint, the schedd, mirror health and versions. On by
// default, and a no-op without COLLECTOR_HOST -- so this only matters
// as a way to opt OUT where a collector is configured. A non-boolean
// refuses to start.
var Advertise = config.DefineBool("HTTP_API_ADVERTISE", true, config.Startup,
	"Advertise this API server to the collector, as an HTCondorAPI ad carrying the endpoint, the schedd, mirror health and versions. On by default, and a no-op without COLLECTOR_HOST -- so this only matters as a way to opt OUT where a collector is configured. A non-boolean refuses to start.")

// Annex is HTTP_API_ANNEX.
//
// Let users launch annexes from this server: glideins on their
// site-agent clusters and on TACC's clusters through a Tapis
// connector, submitted as the user, each with an IDTOKEN minted under
// HTTP_API_JOB_IDTOKEN_SCOPES and _GROUPS. Off by default. With it off
// the /api/v1/annexes endpoints answer 503 naming this setting. A
// value that is not a boolean refuses to start. See "Annexes" in the
// operator guide.
var Annex = config.DefineBool("HTTP_API_ANNEX", false, config.Startup,
	"Let users launch annexes from this server: glideins on their site-agent clusters and on TACC's clusters through a Tapis connector, submitted as the user, each with an IDTOKEN minted under HTTP_API_JOB_IDTOKEN_SCOPES and _GROUPS. Off by default. With it off the /api/v1/annexes endpoints answer 503 naming this setting. A value that is not a boolean refuses to start. See \"Annexes\" in the operator guide.")

// AnyUserReadGroups is HTTP_API_ANYUSER_READ_GROUPS.
//
// Groups whose members may request the anyuser:read entitlement, which
// reads every user's jobs on this access point rather than only the
// caller's own. Comma-separated, or a JSON array to spell a group name
// containing a comma. Unset means nobody may request it, so the
// entitlement is off until this or HTTP_API_ANYUSER_READ_USERS names
// somebody. Membership is permission to ask for the entitlement, never
// the entitlement itself: a credential holds it only by requesting it
// and being granted it.
var AnyUserReadGroups = config.DefineString("HTTP_API_ANYUSER_READ_GROUPS", "", config.Reconfig,
	"Groups whose members may request the anyuser:read entitlement, which reads every user's jobs on this access point rather than only the caller's own. Comma-separated, or a JSON array to spell a group name containing a comma. Unset means nobody may request it, so the entitlement is off until this or HTTP_API_ANYUSER_READ_USERS names somebody. Membership is permission to ask for the entitlement, never the entitlement itself: a credential holds it only by requesting it and being granted it.")

// AnyUserReadUsers is HTTP_API_ANYUSER_READ_USERS.
//
// Users who may request the anyuser:read entitlement, named
// individually rather than through a group -- which is the only half
// that works where HTTP_API_GROUP_SOURCE is token and the token
// carries no groups. Identities are compared the way HTCondor compares
// two users: the domain case-insensitively, the part before the @
// exactly, and a bare name matches only a bare name. Write
// alice@example.org, not alice, where the access point reports
// fully-qualified users.
var AnyUserReadUsers = config.DefineString("HTTP_API_ANYUSER_READ_USERS", "", config.Reconfig,
	"Users who may request the anyuser:read entitlement, named individually rather than through a group -- which is the only half that works where HTTP_API_GROUP_SOURCE is token and the token carries no groups. Identities are compared the way HTCondor compares two users: the domain case-insensitively, the part before the @ exactly, and a bare name matches only a bare name. Write alice@example.org, not alice, where the access point reports fully-qualified users.")

// AnyUserWriteGroups is HTTP_API_ANYUSER_WRITE_GROUPS.
//
// Groups whose members may request the anyuser:write entitlement,
// which removes, holds, releases and edits any user's jobs on this
// access point. Deliberately not implied by anyuser:read and not
// implying it: seeing every job and being able to remove every job are
// different privileges, and the group that should hold the second is
// usually much smaller. Unset means nobody may request it, here or in
// HTTP_API_ANYUSER_WRITE_USERS.
var AnyUserWriteGroups = config.DefineString("HTTP_API_ANYUSER_WRITE_GROUPS", "", config.Reconfig,
	"Groups whose members may request the anyuser:write entitlement, which removes, holds, releases and edits any user's jobs on this access point. Deliberately not implied by anyuser:read and not implying it: seeing every job and being able to remove every job are different privileges, and the group that should hold the second is usually much smaller. Unset means nobody may request it, here or in HTTP_API_ANYUSER_WRITE_USERS.")

// AnyUserWriteUsers is HTTP_API_ANYUSER_WRITE_USERS.
//
// Users who may request the anyuser:write entitlement, named
// individually rather than through a group. Identities are compared as
// for HTTP_API_ANYUSER_READ_USERS.
var AnyUserWriteUsers = config.DefineString("HTTP_API_ANYUSER_WRITE_USERS", "", config.Reconfig,
	"Users who may request the anyuser:write entitlement, named individually rather than through a group. Identities are compared as for HTTP_API_ANYUSER_READ_USERS.")

// APIKeyEntitlementTTL is HTTP_API_API_KEY_ENTITLEMENT_TTL.
//
// How long an ordinary API key keeps an entitlement that nothing has
// been able to confirm, after which it lapses. It does not apply to a
// service key, which carries its entitlement until it expires. See
// "Service keys and entitlements" in the operator guide.
var APIKeyEntitlementTTL = config.DefineDuration("HTTP_API_API_KEY_ENTITLEMENT_TTL", time.Duration(0) /* 0s */, config.Startup,
	"How long an ordinary API key keeps an entitlement that nothing has been able to confirm, after which it lapses. It does not apply to a service key, which carries its entitlement until it expires. See \"Service keys and entitlements\" in the operator guide.")

// APAssignment is HTTP_API_AP_ASSIGNMENT.
//
// The ordered chain of assignment backends: static, mapfile and rest.
// The first to answer wins. An unknown name refuses to start, because
// a chain with a backend silently dropped from it would send users to
// the wrong access point rather than fail. See "AP assignment" in the
// operator guide.
var APAssignment = config.DefineList("HTTP_API_AP_ASSIGNMENT", nil, config.Startup,
	"The ordered chain of assignment backends: static, mapfile and rest. The first to answer wins. An unknown name refuses to start, because a chain with a backend silently dropped from it would send users to the wrong access point rather than fail. See \"AP assignment\" in the operator guide.")

// APAssignmentDefault is HTTP_API_AP_ASSIGNMENT_DEFAULT.
//
// The access point for a user no backend has an answer for, and the
// one the static backend assigns to everybody. See "AP assignment" in
// the operator guide.
var APAssignmentDefault = config.DefineString("HTTP_API_AP_ASSIGNMENT_DEFAULT", "", config.Startup,
	"The access point for a user no backend has an answer for, and the one the static backend assigns to everybody. See \"AP assignment\" in the operator guide.")

// APAssignmentMapfile is HTTP_API_AP_ASSIGNMENT_MAPFILE.
//
// The mapfile backend's file, in HTCondor mapfile syntax. Re-read when
// it changes and on a reconfigure. One that does not parse at startup
// refuses to start; a bad edit afterwards keeps the last good map
// rather than emptying it, since a map that suddenly matches nobody
// would look exactly like a map that matched nobody on purpose. See
// "AP assignment" in the operator guide.
var APAssignmentMapfile = config.DefineString("HTTP_API_AP_ASSIGNMENT_MAPFILE", "", config.Startup,
	"The mapfile backend's file, in HTCondor mapfile syntax. Re-read when it changes and on a reconfigure. One that does not parse at startup refuses to start; a bad edit afterwards keeps the last good map rather than emptying it, since a map that suddenly matches nobody would look exactly like a map that matched nobody on purpose. See \"AP assignment\" in the operator guide.")

// APAssignmentRESTTokenFile is HTTP_API_AP_ASSIGNMENT_REST_TOKEN_FILE.
//
// A file whose contents are sent to the assignment service as
// Authorization: Bearer. Re-read when it changes, so rotating the
// token does not need a restart. See "AP assignment" in the operator
// guide.
var APAssignmentRESTTokenFile = config.DefineString("HTTP_API_AP_ASSIGNMENT_REST_TOKEN_FILE", "", config.Startup,
	"A file whose contents are sent to the assignment service as Authorization: Bearer. Re-read when it changes, so rotating the token does not need a restart. See \"AP assignment\" in the operator guide.")

// APAssignmentRESTURL is HTTP_API_AP_ASSIGNMENT_REST_URL.
//
// Base URL of the site's assignment service, for the rest backend.
// /v1/assignment is appended. https unless it is loopback. See "AP
// assignment" in the operator guide.
var APAssignmentRESTURL = config.DefineString("HTTP_API_AP_ASSIGNMENT_REST_URL", "", config.Startup,
	"Base URL of the site's assignment service, for the rest backend. /v1/assignment is appended. https unless it is loopback. See \"AP assignment\" in the operator guide.")

// APAssignmentStaleSeconds is HTTP_API_AP_ASSIGNMENT_STALE_SECONDS.
//
// How long a user's last known good assignment is used while a backend
// is failing. A literal 0 never uses one, so a failing backend refuses
// the submission instead; anything that is not a whole non-negative
// number refuses to start. See "AP assignment" in the operator guide.
var APAssignmentStaleSeconds = config.DefineInt("HTTP_API_AP_ASSIGNMENT_STALE_SECONDS", 0, config.Startup,
	"How long a user's last known good assignment is used while a backend is failing. A literal 0 never uses one, so a failing backend refuses the submission instead; anything that is not a whole non-negative number refuses to start. See \"AP assignment\" in the operator guide.")

// BaseURL is HTTP_API_BASE_URL.
//
// The externally-visible URL of this server. OAuth2 redirects, share
// links and the address a job's helper is told to call back on are
// built from it. Set it where a proxy or a load balancer means the
// Host a client sends is not the name others must use.
var BaseURL = config.DefineString("HTTP_API_BASE_URL", "", config.Startup,
	"The externally-visible URL of this server. OAuth2 redirects, share links and the address a job's helper is told to call back on are built from it. Set it where a proxy or a load balancer means the Host a client sends is not the name others must use.")

// BuildDefaultCPUs is HTTP_API_BUILD_DEFAULT_CPUS.
//
// CPUs a container build requests when the caller does not say. A
// value that is not a whole number, or is negative, is reported and
// ignored rather than refusing to start: the rest of the server has
// nothing to do with container builds, and a typo in a build setting
// should not take the API down.
var BuildDefaultCPUs = config.DefineInt("HTTP_API_BUILD_DEFAULT_CPUS", 0, config.Startup,
	"CPUs a container build requests when the caller does not say. A value that is not a whole number, or is negative, is reported and ignored rather than refusing to start: the rest of the server has nothing to do with container builds, and a typo in a build setting should not take the API down.")

// BuildDefaultDiskMB is HTTP_API_BUILD_DEFAULT_DISK_MB.
//
// Disk in MiB a container build requests when the caller does not say.
// Ignored with a report when it is not a non-negative whole number, as
// above.
var BuildDefaultDiskMB = config.DefineInt("HTTP_API_BUILD_DEFAULT_DISK_MB", 0, config.Startup,
	"Disk in MiB a container build requests when the caller does not say. Ignored with a report when it is not a non-negative whole number, as above.")

// BuildDefaultMemoryMB is HTTP_API_BUILD_DEFAULT_MEMORY_MB.
//
// Memory in MiB a container build requests when the caller does not
// say. Ignored with a report when it is not a non-negative whole
// number, as above.
var BuildDefaultMemoryMB = config.DefineInt("HTTP_API_BUILD_DEFAULT_MEMORY_MB", 0, config.Startup,
	"Memory in MiB a container build requests when the caller does not say. Ignored with a report when it is not a non-negative whole number, as above.")

// BuildExtraSubmit is HTTP_API_BUILD_EXTRA_SUBMIT.
//
// Extra submit-file lines added to every container build job, for
// whatever else a site's build slots need.
var BuildExtraSubmit = config.DefineString("HTTP_API_BUILD_EXTRA_SUBMIT", "", config.Startup,
	"Extra submit-file lines added to every container build job, for whatever else a site's build slots need.")

// BuildMaxCPUs is HTTP_API_BUILD_MAX_CPUS.
//
// Most CPUs one container build may request; a larger request is
// clamped to it rather than refused. Worth setting, because build
// slots are large -- CHTC's are 128-core, 256 GB machines -- and an
// agent asking for plenty should not be able to claim a whole one.
var BuildMaxCPUs = config.DefineInt("HTTP_API_BUILD_MAX_CPUS", 0, config.Startup,
	"Most CPUs one container build may request; a larger request is clamped to it rather than refused. Worth setting, because build slots are large -- CHTC's are 128-core, 256 GB machines -- and an agent asking for plenty should not be able to claim a whole one.")

// BuildMaxDiskMB is HTTP_API_BUILD_MAX_DISK_MB.
//
// Most disk in MiB one container build may request, clamped rather
// than refused, for the reason above.
var BuildMaxDiskMB = config.DefineInt("HTTP_API_BUILD_MAX_DISK_MB", 0, config.Startup,
	"Most disk in MiB one container build may request, clamped rather than refused, for the reason above.")

// BuildMaxMemoryMB is HTTP_API_BUILD_MAX_MEMORY_MB.
//
// Most memory in MiB one container build may request, clamped rather
// than refused, for the reason above.
var BuildMaxMemoryMB = config.DefineInt("HTTP_API_BUILD_MAX_MEMORY_MB", 0, config.Startup,
	"Most memory in MiB one container build may request, clamped rather than refused, for the reason above.")

// BuildRequirements is HTTP_API_BUILD_REQUIREMENTS.
//
// ClassAd expression selecting the slots a container build may run on,
// for a site where no schedd transform does it. A site picks its build
// machines by its own convention and the tool cannot guess it, so an
// unconfigured server submits an ordinary job and relies on the caller
// naming a destination.
var BuildRequirements = config.DefineString("HTTP_API_BUILD_REQUIREMENTS", "", config.Startup,
	"ClassAd expression selecting the slots a container build may run on, for a site where no schedd transform does it. A site picks its build machines by its own convention and the tool cannot guess it, so an unconfigured server submits an ordinary job and relies on the caller naming a destination.")

// BuildStagingBase is HTTP_API_BUILD_STAGING_BASE.
//
// Where built images are published when the caller gives a bare name.
// Unset means every call has to name its own destination. It may be a
// template: {user} expands to the authenticated caller and {initial}
// to the first letter of that name, so a per-user staging area can be
// written osdf:///chtc/staging/{initial}/{user}. A base with no
// placeholder is used verbatim.
var BuildStagingBase = config.DefineString("HTTP_API_BUILD_STAGING_BASE", "", config.Startup,
	"Where built images are published when the caller gives a bare name. Unset means every call has to name its own destination. It may be a template: {user} expands to the authenticated caller and {initial} to the first letter of that name, so a per-user staging area can be written osdf:///chtc/staging/{initial}/{user}. A base with no placeholder is used verbatim.")

// BulkFreshSeconds is HTTP_API_BULK_FRESH_SECONDS.
//
// Opt in to letting a bulk action skip an access point when the hub
// says nothing there matches, as long as the hub's copy of that access
// point is at most this many seconds behind. It trades a round trip
// for the chance of missing a job the hub has not heard about yet,
// which is why it is off until a site asks for it. See "Multi-AP mode"
// in the operator guide.
var BulkFreshSeconds = config.DefineInt("HTTP_API_BULK_FRESH_SECONDS", 0, config.Startup,
	"Opt in to letting a bulk action skip an access point when the hub says nothing there matches, as long as the hub's copy of that access point is at most this many seconds behind. It trades a round trip for the chance of missing a job the hub has not heard about yet, which is why it is off until a site asks for it. See \"Multi-AP mode\" in the operator guide.")

// CCBLearnedTTL is HTTP_API_CCB_LEARNED_TTL.
//
// How long what this server learned about a broker -- whether execute
// nodes can reach it, whether it can relay -- is reused before being
// rechecked. A value that is not a POSITIVE duration refuses to start:
// a bare number is ambiguous by a factor of sixty, and zero would mean
// rechecking on every dial. See "Reaching jobs behind CCB" in the
// operator guide.
var CCBLearnedTTL = config.DefineDuration("HTTP_API_CCB_LEARNED_TTL", time.Duration(0) /* 0s */, config.Startup,
	"How long what this server learned about a broker -- whether execute nodes can reach it, whether it can relay -- is reused before being rechecked. A value that is not a POSITIVE duration refuses to start: a bare number is ambiguous by a factor of sixty, and zero would mean rechecking on every dial. See \"Reaching jobs behind CCB\" in the operator guide.")

// CCBStreaming is HTTP_API_CCB_STREAMING.
//
// Allow asking the broker to relay a CCB connection instead of being
// dialed back. Unset follows how the server was started -- on
// standalone, off under condor_master -- which is the right answer for
// both; set it only to work around a reachability problem the default
// gets wrong. With HTTP_API_SHARED_PORT set, relaying is the FALLBACK
// rather than the first choice. A non-boolean refuses to start. See
// "Reaching jobs behind CCB" in the operator guide.
var CCBStreaming = config.DefineBool("HTTP_API_CCB_STREAMING", false, config.Startup,
	"Allow asking the broker to relay a CCB connection instead of being dialed back. Unset follows how the server was started -- on standalone, off under condor_master -- which is the right answer for both; set it only to work around a reachability problem the default gets wrong. With HTTP_API_SHARED_PORT set, relaying is the FALLBACK rather than the first choice. A non-boolean refuses to start. See \"Reaching jobs behind CCB\" in the operator guide.")

// ClientDir is HTTP_API_CLIENT_DIR.
//
// A directory of command-line client builds,
// htcondor-api-client-<os>-<arch>, as the release ships them, which
// /install.sh and /install-ssh.sh install on users' machines. A build
// found here is served before one compiled into this server. See "The
// command-line client" in the operator guide.
var ClientDir = config.DefineString("HTTP_API_CLIENT_DIR", "", config.Startup,
	"A directory of command-line client builds, htcondor-api-client-<os>-<arch>, as the release ships them, which /install.sh and /install-ssh.sh install on users' machines. A build found here is served before one compiled into this server. See \"The command-line client\" in the operator guide.")

// CommandListenAddr is HTTP_API_COMMAND_LISTEN_ADDR.
//
// A host:port to serve HTCondor commands on: condor_ping,
// condor_reconfig and condor_off sent to this daemon, and AUDIT_READ
// of its audit journal. Unset, the default, binds nothing. It is a TCP
// port of its own, never the HTTP listener or a shared-port endpoint.
// ALLOW_DAEMON and the other ALLOW_ and DENY_ settings, with their
// _HTTP_API variants, decide who may send each command; AUDIT_READ
// needs READ and ALLOW_AUDIT, or DAEMON while ALLOW_AUDIT is unset.
// While it is set, the collector ad's MyAddress is this address. See
// "The audit journal" in the operator guide.
var CommandListenAddr = config.DefineString("HTTP_API_COMMAND_LISTEN_ADDR", "", config.Startup,
	"A host:port to serve HTCondor commands on: condor_ping, condor_reconfig and condor_off sent to this daemon, and AUDIT_READ of its audit journal. Unset, the default, binds nothing. It is a TCP port of its own, never the HTTP listener or a shared-port endpoint. ALLOW_DAEMON and the other ALLOW_ and DENY_ settings, with their _HTTP_API variants, decide who may send each command; AUDIT_READ needs READ and ALLOW_AUDIT, or DAEMON while ALLOW_AUDIT is unset. While it is set, the collector ad's MyAddress is this address. See \"The audit journal\" in the operator guide.")

// ConnectorCreddKeepalive is HTTP_API_CONNECTOR_CREDD_KEEPALIVE.
//
// How long after a user last stored a direct connector's token in the
// credd this server keeps replacing it before it expires. A store
// request restarts the clock. The server also stops once the credd no
// longer holds the token, which is what the credd does for a user with
// no jobs, so this bounds the work for a user who keeps a job queued
// without storing again. Long, because an HPC pilot can wait in a
// batch queue for days.
var ConnectorCreddKeepalive = config.DefineDuration("HTTP_API_CONNECTOR_CREDD_KEEPALIVE", time.Duration(604800000000000) /* 168h */, config.Reconfig,
	"How long after a user last stored a direct connector's token in the credd this server keeps replacing it before it expires. A store request restarts the clock. The server also stops once the credd no longer holds the token, which is what the credd does for a user with no jobs, so this bounds the work for a user who keeps a job queued without storing again. Long, because an HPC pilot can wait in a batch queue for days.")

// ConnectorOutputSweepInterval is HTTP_API_CONNECTOR_OUTPUT_SWEEP_INTERVAL.
//
// How often finished jobs are swept for output to deliver to a
// connected account, as a duration with a unit. A bare number is
// refused rather than guessed at, and anything under a minute is
// raised to one with a message: sweeping faster asks the queue and the
// provider about the same finished jobs more often than they can
// change, and a provider's rate limit is a real consequence. Read at
// startup; the running ticker does not re-read it, so a change needs a
// restart even though the rest of the connector configuration reloads.
var ConnectorOutputSweepInterval = config.DefineDuration("HTTP_API_CONNECTOR_OUTPUT_SWEEP_INTERVAL", time.Duration(0) /* 0s */, config.Startup,
	"How often finished jobs are swept for output to deliver to a connected account, as a duration with a unit. A bare number is refused rather than guessed at, and anything under a minute is raised to one with a message: sweeping faster asks the queue and the provider about the same finished jobs more often than they can change, and a provider's rate limit is a real consequence. Read at startup; the running ticker does not re-read it, so a change needs a restart even though the rest of the connector configuration reloads.")

// ConnectorPrefix is HTTP_API_CONNECTOR_PREFIX.
//
// The prefix of the credd service names this server stores
// connected-account credentials under. Change it only to keep two
// servers sharing one credd from seeing each other's credentials.
var ConnectorPrefix = config.DefineString("HTTP_API_CONNECTOR_PREFIX", "webapi", config.Startup,
	"The prefix of the credd service names this server stores connected-account credentials under. Change it only to keep two servers sharing one credd from seeing each other's credentials.")

// CreddAddress is HTTP_API_CREDD_ADDRESS.
//
// Pin the credd this server talks to, as a sinful address, overriding
// discovery. Single-AP mode only -- refused in multi-AP mode, where
// each access point's schedd names its own. Normally unnecessary: the
// credd is read from the schedd itself, which publishes CredDIpAddr in
// its ad and address file, the same binding DCSchedd::getCreddAddress
// uses. Set it when fronting a remote schedd that does not advertise
// one, since a credd that is not the submitting schedd's accepts
// credentials and leaves jobs held anyway.
var CreddAddress = config.DefineString("HTTP_API_CREDD_ADDRESS", "", config.Startup,
	"Pin the credd this server talks to, as a sinful address, overriding discovery. Single-AP mode only -- refused in multi-AP mode, where each access point's schedd names its own. Normally unnecessary: the credd is read from the schedd itself, which publishes CredDIpAddr in its ad and address file, the same binding DCSchedd::getCreddAddress uses. Set it when fronting a remote schedd that does not advertise one, since a credd that is not the submitting schedd's accepts credentials and leaves jobs held anyway.")

// DagmanEnvironment is HTTP_API_DAGMAN_ENVIRONMENT.
//
// Extra environment for the DAGMan manager job, as
// whitespace-separated KEY=VALUE pairs. A scheduler-universe job gets
// only the environment its ad carries, and getenv cannot help because
// it would capture THIS server's environment rather than the access
// point's. PATH is set for you. Set CONDOR_CONFIG here if the access
// point keeps its configuration somewhere other than the default. A
// DAG's own ENV SET pairs merge in underneath, so what is configured
// here wins and a workflow cannot redirect CONDOR_CONFIG by writing
// one line of DAG. A malformed entry is logged and skipped rather than
// fatal: losing one variable is a smaller failure than an access point
// that will not start.
var DagmanEnvironment = config.DefineString("HTTP_API_DAGMAN_ENVIRONMENT", "", config.Startup,
	"Extra environment for the DAGMan manager job, as whitespace-separated KEY=VALUE pairs. A scheduler-universe job gets only the environment its ad carries, and getenv cannot help because it would capture THIS server's environment rather than the access point's. PATH is set for you. Set CONDOR_CONFIG here if the access point keeps its configuration somewhere other than the default. A DAG's own ENV SET pairs merge in underneath, so what is configured here wins and a workflow cannot redirect CONDOR_CONFIG by writing one line of DAG. A malformed entry is logged and skipped rather than fatal: losing one variable is a smaller failure than an access point that will not start.")

// DagmanPath is HTTP_API_DAGMAN_PATH.
//
// An absolute path to condor_dagman on the ACCESS POINT. Normally
// unnecessary: set it only where the schedd refuses the READ-level
// config query that discovery uses.
var DagmanPath = config.DefineString("HTTP_API_DAGMAN_PATH", "", config.Startup,
	"An absolute path to condor_dagman on the ACCESS POINT. Normally unnecessary: set it only where the schedd refuses the READ-level config query that discovery uses.")

// DBMirrorAddress is HTTP_API_DBMIRROR_ADDRESS.
//
// Dial this sinful string instead of the mirror's advertised
// MyAddress, for a mirror reachable only over NAT, a tunnel, or a
// Kubernetes Service. Freshness still comes from the collector ad --
// this changes where to connect, not whether the mirror is current
// enough to trust -- and it applies whether the mirror was found
// through the collector or not.
var DBMirrorAddress = config.DefineString("HTTP_API_DBMIRROR_ADDRESS", "", config.Startup,
	"Dial this sinful string instead of the mirror's advertised MyAddress, for a mirror reachable only over NAT, a tunnel, or a Kubernetes Service. Freshness still comes from the collector ad -- this changes where to connect, not whether the mirror is current enough to trust -- and it applies whether the mirror was found through the collector or not.")

// DBMirrorMaxLimit is HTTP_API_DBMIRROR_MAX_LIMIT.
//
// The most records one mirror-served response carries when the request
// asks for whole records. A larger match set is not an error: the
// response sets has_more and the rest is fetched a page at a time.
// Raise it for a reporting client that would rather make one big
// request than many small ones.
var DBMirrorMaxLimit = config.DefineInt("HTTP_API_DBMIRROR_MAX_LIMIT", 2000, config.Startup,
	"The most records one mirror-served response carries when the request asks for whole records. A larger match set is not an error: the response sets has_more and the rest is fetched a page at a time. Raise it for a reporting client that would rather make one big request than many small ones.")

// DBMirrorMaxProjectedLimit is HTTP_API_DBMIRROR_MAX_PROJECTED_LIMIT.
//
// The same ceiling for a request that names a projection. Higher than
// the one above because a projected row is a few hundred bytes rather
// than tens of kilobytes.
var DBMirrorMaxProjectedLimit = config.DefineInt("HTTP_API_DBMIRROR_MAX_PROJECTED_LIMIT", 10000, config.Startup,
	"The same ceiling for a request that names a projection. Higher than the one above because a projected row is a few hundred bytes rather than tens of kilobytes.")

// DBMirrorName is HTTP_API_DBMIRROR_NAME.
//
// Pin job-queue routing to the htcondordb mirror advertising this
// Name. Set it when more than one mirror advertises to the pool:
// nothing in the ad says which schedd each one mirrors, so without a
// pin the freshest is chosen, which is a guess. See "Mirror routing"
// in the operator guide.
var DBMirrorName = config.DefineString("HTTP_API_DBMIRROR_NAME", "", config.Startup,
	"Pin job-queue routing to the htcondordb mirror advertising this Name. Set it when more than one mirror advertises to the pool: nothing in the ad says which schedd each one mirrors, so without a pin the freshest is chosen, which is a guess. See \"Mirror routing\" in the operator guide.")

// DBMirrorRequired is HTTP_API_DBMIRROR_REQUIRED.
//
// Never fall back to the schedd. A read the mirror cannot serve fails
// instead of becoming load on the access point it was meant to spare.
// See "Which failures are 503 and which are 400" in the operator
// guide.
var DBMirrorRequired = config.DefineBool("HTTP_API_DBMIRROR_REQUIRED", false, config.Startup,
	"Never fall back to the schedd. A read the mirror cannot serve fails instead of becoming load on the access point it was meant to spare. See \"Which failures are 503 and which are 400\" in the operator guide.")

// DBMirrorTokenSubject is HTTP_API_DBMIRROR_TOKEN_SUBJECT.
//
// The identity the token this server presents to the htcondordb mirror
// asserts. Set it when the mirror authorizes a different name.
var DBMirrorTokenSubject = config.DefineString("HTTP_API_DBMIRROR_TOKEN_SUBJECT", "", config.Startup,
	"The identity the token this server presents to the htcondordb mirror asserts. Set it when the mirror authorizes a different name.")

// DBPath is HTTP_API_DB_PATH.
//
// The unified SQLite database holding sessions, OAuth2 and IDP state,
// templates and API keys. It runs in WAL mode, so expect -wal and -shm
// files beside it: back up or copy all three together, and put it on a
// filesystem with working locking -- a local disk rather than NFS. See
// "The database" in the operator guide.
var DBPath = config.DefineString("HTTP_API_DB_PATH", "", config.Startup,
	"The unified SQLite database holding sessions, OAuth2 and IDP state, templates and API keys. It runs in WAL mode, so expect -wal and -shm files beside it: back up or copy all three together, and put it on a filesystem with working locking -- a local disk rather than NFS. See \"The database\" in the operator guide.")

// DesktopImage is HTTP_API_DESKTOP_IMAGE.
//
// The container image a desktop session runs when the caller names
// none. Unlike HTTP_API_VSCODE_IMAGE, a caller's image is honoured: a
// desktop's applications come from its image, and a caller can already
// submit a job with any image. It needs TurboVNC, a desktop
// environment, and a passwd entry for the job's UID (Apptainer adds
// one; under Docker the image needs nss_wrapper). With neither this
// nor a caller's image, creating a desktop is refused. A profile's
// IMAGE wins over it for sessions launched with that profile. See
// "Desktop sessions" in the operator guide.
var DesktopImage = config.DefineString("HTTP_API_DESKTOP_IMAGE", "", config.Startup,
	"The container image a desktop session runs when the caller names none. Unlike HTTP_API_VSCODE_IMAGE, a caller's image is honoured: a desktop's applications come from its image, and a caller can already submit a job with any image. It needs TurboVNC, a desktop environment, and a passwd entry for the job's UID (Apptainer adds one; under Docker the image needs nss_wrapper). With neither this nor a caller's image, creating a desktop is refused. A profile's IMAGE wins over it for sessions launched with that profile. See \"Desktop sessions\" in the operator guide.")

// DesktopVMImage is HTTP_API_DESKTOP_VM_IMAGE.
//
// The VM disk image a desktop session boots when the caller chooses a
// VM image and names none. It is a URL the execute point downloads
// (osdf://, pelican://, https://), and its file name ends in .qcow2,
// .img or .raw. The image must start straight into a logged-in
// desktop. A caller's image is honoured, as for
// HTTP_API_DESKTOP_IMAGE. The session runs in the VM universe, on
// execute points that offer it. See "Desktop sessions" in the operator
// guide.
var DesktopVMImage = config.DefineString("HTTP_API_DESKTOP_VM_IMAGE", "", config.Startup,
	"The VM disk image a desktop session boots when the caller chooses a VM image and names none. It is a URL the execute point downloads (osdf://, pelican://, https://), and its file name ends in .qcow2, .img or .raw. The image must start straight into a logged-in desktop. A caller's image is honoured, as for HTTP_API_DESKTOP_IMAGE. The session runs in the VM universe, on execute points that offer it. See \"Desktop sessions\" in the operator guide.")

// EnableIDP is HTTP_API_ENABLE_IDP.
//
// Run the built-in identity provider, so this server signs users in
// itself instead of sending them to an external one. Off by default.
// The provider shares the unified application database; the separate
// HTTP_API_IDP_DB_PATH it once had is no longer read.
var EnableIDP = config.DefineBool("HTTP_API_ENABLE_IDP", false, config.Startup,
	"Run the built-in identity provider, so this server signs users in itself instead of sending them to an external one. Off by default. The provider shares the unified application database; the separate HTTP_API_IDP_DB_PATH it once had is no longer read.")

// EnableMCP is HTTP_API_ENABLE_MCP.
//
// Serve the MCP endpoint at /mcp, the /mcp/oauth2/* spelling of the
// OAuth2 endpoints, and the mcp:read and mcp:write scopes in OAuth2
// metadata. Required by the chat assistant. OAuth2 itself is served
// whenever the web UI OR MCP is on, so a web UI with this off still
// logs people in and serves the device flow. See "Agents: MCP, site
// skills, chat" in the operator guide.
var EnableMCP = config.DefineBool("HTTP_API_ENABLE_MCP", false, config.Startup,
	"Serve the MCP endpoint at /mcp, the /mcp/oauth2/* spelling of the OAuth2 endpoints, and the mcp:read and mcp:write scopes in OAuth2 metadata. Required by the chat assistant. OAuth2 itself is served whenever the web UI OR MCP is on, so a web UI with this off still logs people in and serves the device flow. See \"Agents: MCP, site skills, chat\" in the operator guide.")

// GenericOsUsers is HTTP_API_GENERIC_OS_USERS.
//
// The pool of generic OS accounts this server assigns, at access
// approval or for a SCIM User with osUser "pool", to somebody with no
// Unix account of their own: names and ranges separated by commas or
// spaces, a range being a format with one integer verb followed by
// :lo-hi (gen%04d:1-500 is gen0001 to gen0500). The accounts must
// exist on the access point. Names the schedd's own
// AP_GENERIC_OS_USERS holds are never assigned. Unset means no pool. A
// value that does not parse refuses to start, as does setting this and
// HTTP_API_GENERIC_OS_USERS_KNOB together. See "Generic accounts" in
// the operator guide.
var GenericOsUsers = config.DefineString("HTTP_API_GENERIC_OS_USERS", "", config.Startup,
	"The pool of generic OS accounts this server assigns, at access approval or for a SCIM User with osUser \"pool\", to somebody with no Unix account of their own: names and ranges separated by commas or spaces, a range being a format with one integer verb followed by :lo-hi (gen%04d:1-500 is gen0001 to gen0500). The accounts must exist on the access point. Names the schedd's own AP_GENERIC_OS_USERS holds are never assigned. Unset means no pool. A value that does not parse refuses to start, as does setting this and HTTP_API_GENERIC_OS_USERS_KNOB together. See \"Generic accounts\" in the operator guide.")

// GenericOsUsersKnob is HTTP_API_GENERIC_OS_USERS_KNOB.
//
// Read the generic account pool from this knob of the access point's
// configuration instead, in the same format as
// HTTP_API_GENERIC_OS_USERS, each time it is needed. See "Generic
// accounts" in the operator guide.
var GenericOsUsersKnob = config.DefineString("HTTP_API_GENERIC_OS_USERS_KNOB", "", config.Startup,
	"Read the generic account pool from this knob of the access point's configuration instead, in the same format as HTTP_API_GENERIC_OS_USERS, each time it is needed. See \"Generic accounts\" in the operator guide.")

// GenericOsUserQuarantine is HTTP_API_GENERIC_OS_USER_QUARANTINE.
//
// How long a generic account stays out of the pool after its user is
// retired, when no administrator marks it cleaned first. A value
// without a unit refuses to start. See "Generic accounts" in the
// operator guide.
var GenericOsUserQuarantine = config.DefineDuration("HTTP_API_GENERIC_OS_USER_QUARANTINE", time.Duration(0) /* 0s */, config.Startup,
	"How long a generic account stays out of the pool after its user is retired, when no administrator marks it cleaned first. A value without a unit refuses to start. See \"Generic accounts\" in the operator guide.")

// GroupSource is HTTP_API_GROUP_SOURCE.
//
// Where group membership comes from, as a comma-separated list: token
// (or oidc) keeps the groups the token carried, system (or unix) reads
// the account database, and file:<path> reads a groups file. Local
// sources are unioned, but token may NOT be mixed with one: groups
// come either from the token or from this machine, and a list naming
// both refuses to start rather than picking. db adds the database
// access groups (access:<name>, provisional access among them) as a
// separate set, matched only by access: entries of
// HTTP_API_WEBUI_ACCESS_GROUPS and HTTP_API_MCP_ACCESS_GROUPS; it
// combines with token or with local sources. Unset means token, which
// is the default and the only option in a container, where there is no
// account database to read. Independent of HTTP_API_IDENTITY_MAP. See
// "Local identity mapping" in the operator guide. See "Provisional
// access" in the operator guide.
var GroupSource = config.DefineString("HTTP_API_GROUP_SOURCE", "", config.Startup,
	"Where group membership comes from, as a comma-separated list: token (or oidc) keeps the groups the token carried, system (or unix) reads the account database, and file:<path> reads a groups file. Local sources are unioned, but token may NOT be mixed with one: groups come either from the token or from this machine, and a list naming both refuses to start rather than picking. db adds the database access groups (access:<name>, provisional access among them) as a separate set, matched only by access: entries of HTTP_API_WEBUI_ACCESS_GROUPS and HTTP_API_MCP_ACCESS_GROUPS; it combines with token or with local sources. Unset means token, which is the default and the only option in a container, where there is no account database to read. Independent of HTTP_API_IDENTITY_MAP. See \"Local identity mapping\" in the operator guide. See \"Provisional access\" in the operator guide.")

// HubAddress is HTTP_API_HUB_ADDRESS.
//
// Dial one hub at this sinful string rather than finding it in the
// collector. It goes with at most one name: an address with several
// names is refused rather than guessed at. See "Two hubs" in the
// operator guide.
var HubAddress = config.DefineString("HTTP_API_HUB_ADDRESS", "", config.Startup,
	"Dial one hub at this sinful string rather than finding it in the collector. It goes with at most one name: an address with several names is refused rather than guessed at. See \"Two hubs\" in the operator guide.")

// HubFailAfter is HTTP_API_HUB_FAIL_AFTER.
//
// How many federation_sources reads of the active hub must fail in a
// row before reads move to another. See "Two hubs" in the operator
// guide.
var HubFailAfter = config.DefineInt("HTTP_API_HUB_FAIL_AFTER", 2, config.Startup,
	"How many federation_sources reads of the active hub must fail in a row before reads move to another. See \"Two hubs\" in the operator guide.")

// HubName is HTTP_API_HUB_NAME.
//
// Name the federation hubs to read from, instead of discovering every
// HTCondorDB ad that carries FederationConstraint. See "Two hubs" in
// the operator guide.
var HubName = config.DefineList("HTTP_API_HUB_NAME", nil, config.Startup,
	"Name the federation hubs to read from, instead of discovering every HTCondorDB ad that carries FederationConstraint. See \"Two hubs\" in the operator guide.")

// HubSettleSeconds is HTTP_API_HUB_SETTLE_SECONDS.
//
// How long after a switch the new hub's access points are reported
// settling rather than fresh, and a by-id miss on it is asked of the
// access point as well. The default is htcondordb's own fresh
// threshold of 60 seconds and a margin. See "Two hubs" in the operator
// guide.
var HubSettleSeconds = config.DefineInt("HTTP_API_HUB_SETTLE_SECONDS", 90, config.Startup,
	"How long after a switch the new hub's access points are reported settling rather than fresh, and a by-id miss on it is asked of the access point as well. The default is htcondordb's own fresh threshold of 60 seconds and a margin. See \"Two hubs\" in the operator guide.")

// HubSwitchMargin is HTTP_API_HUB_SWITCH_MARGIN.
//
// How many more fresh access points another hub must hold to count as
// fresher. See "Two hubs" in the operator guide.
var HubSwitchMargin = config.DefineInt("HTTP_API_HUB_SWITCH_MARGIN", 1, config.Startup,
	"How many more fresh access points another hub must hold to count as fresher. See \"Two hubs\" in the operator guide.")

// HubSwitchSeconds is HTTP_API_HUB_SWITCH_SECONDS.
//
// How long another hub must hold more fresh access points before reads
// move to it, and the least time between two such switches. See "Two
// hubs" in the operator guide.
var HubSwitchSeconds = config.DefineInt("HTTP_API_HUB_SWITCH_SECONDS", 120, config.Startup,
	"How long another hub must hold more fresh access points before reads move to it, and the least time between two such switches. See \"Two hubs\" in the operator guide.")

// IdempotencyKeyCheck is HTTP_API_IDEMPOTENCY_KEY_CHECK.
//
// How much of the idempotency-key guarantee this access point
// enforces. NONE does not check at all; QUEUE checks the live job
// queue; FULL checks the queue and the mirrored history, which is what
// makes a key reused after its job finished still a duplicate; AUTO is
// FULL where an htcondordb mirror is configured and QUEUE where none
// is. OFF and FALSE read as NONE, TRUE as FULL. Anything else is
// reported and AUTO applies.
var IdempotencyKeyCheck = config.DefineString("HTTP_API_IDEMPOTENCY_KEY_CHECK", "", config.Startup,
	"How much of the idempotency-key guarantee this access point enforces. NONE does not check at all; QUEUE checks the live job queue; FULL checks the queue and the mirrored history, which is what makes a key reused after its job finished still a duplicate; AUTO is FULL where an htcondordb mirror is configured and QUEUE where none is. OFF and FALSE read as NONE, TRUE as FULL. Anything else is reported and AUTO applies.")

// IdempotencyKeyHistoryWindow is HTTP_API_IDEMPOTENCY_KEY_HISTORY_WINDOW.
//
// How far back, in whole seconds, the history lookup reads, as a floor
// on EnteredHistoryTime. It trades the guarantee for the cost of the
// read: a key reused after the window reads as unused. Unset consults
// the whole history, which is what the index is there for, so set this
// only where that read is measurably too expensive.
var IdempotencyKeyHistoryWindow = config.DefineInt("HTTP_API_IDEMPOTENCY_KEY_HISTORY_WINDOW", 0, config.Startup,
	"How far back, in whole seconds, the history lookup reads, as a floor on EnteredHistoryTime. It trades the guarantee for the cost of the read: a key reused after the window reads as unused. Unset consults the whole history, which is what the index is there for, so set this only where that read is measurably too expensive.")

// IdempotencyKeyRetention is HTTP_API_IDEMPOTENCY_KEY_RETENTION.
//
// How long, in whole seconds, a key this server submitted stays
// claimed in memory. It covers the window in which a finished job is
// in neither the live queue nor the mirrored history yet, so it wants
// to be longer than the gap between the schedd writing a job out and
// the mirror carrying it. A value that is not a non-negative whole
// number is reported and the default applies.
var IdempotencyKeyRetention = config.DefineInt("HTTP_API_IDEMPOTENCY_KEY_RETENTION", 0, config.Startup,
	"How long, in whole seconds, a key this server submitted stays claimed in memory. It covers the window in which a finished job is in neither the live queue nor the mirrored history yet, so it wants to be longer than the gap between the schedd writing a job out and the mirror carrying it. A value that is not a non-negative whole number is reported and the default applies.")

// IdempotencyKeyTimeout is HTTP_API_IDEMPOTENCY_KEY_TIMEOUT.
//
// How long, in whole seconds, the queue and history lookups get
// between them. A keyed submission waits on them, so this is also the
// longest the check can delay one. Reported and defaulted the same way
// as above when it is not a non-negative whole number.
var IdempotencyKeyTimeout = config.DefineInt("HTTP_API_IDEMPOTENCY_KEY_TIMEOUT", 0, config.Startup,
	"How long, in whole seconds, the queue and history lookups get between them. A keyed submission waits on them, so this is also the longest the check can delay one. Reported and defaulted the same way as above when it is not a non-negative whole number.")

// IdentityMap is HTTP_API_IDENTITY_MAP.
//
// Ordered strategies for turning a token subject into a local account,
// separated by commas; the first to answer wins. gecos matches the
// subject against accounts' GECOS names, username treats it as a login
// name, placementd asks condor_placementd, and userrec finds the
// schedd owner record whose _htc_SignInIdentities lists the sign-in
// identity. Unset does no mapping. An unparseable list refuses to
// start rather than falling back to an unmapped identity, which would
// own no jobs. See "Local identity mapping" in the operator guide. See
// "Mapping sign-ins through the records" in the operator guide.
var IdentityMap = config.DefineString("HTTP_API_IDENTITY_MAP", "", config.Startup,
	"Ordered strategies for turning a token subject into a local account, separated by commas; the first to answer wins. gecos matches the subject against accounts' GECOS names, username treats it as a login name, placementd asks condor_placementd, and userrec finds the schedd owner record whose _htc_SignInIdentities lists the sign-in identity. Unset does no mapping. An unparseable list refuses to start rather than falling back to an unmapped identity, which would own no jobs. See \"Local identity mapping\" in the operator guide. See \"Mapping sign-ins through the records\" in the operator guide.")

// IdentityMapPasswdFile is HTTP_API_IDENTITY_MAP_PASSWD_FILE.
//
// Read accounts from this file instead of /etc/passwd. Both the index
// and the re-check use it, so the two cannot disagree. Read only when
// subject mapping or a local group source is configured.
var IdentityMapPasswdFile = config.DefineString("HTTP_API_IDENTITY_MAP_PASSWD_FILE", "", config.Startup,
	"Read accounts from this file instead of /etc/passwd. Both the index and the re-check use it, so the two cannot disagree. Read only when subject mapping or a local group source is configured.")

// IdentityMapRequirements is HTTP_API_IDENTITY_MAP_REQUIREMENTS.
//
// Which sign-ins the gecos and username strategies of
// HTTP_API_IDENTITY_MAP may match to a local account, as a ClassAd
// expression over the token's claims, for example idp ==
// "https://login.wisc.edu/idp/shibboleth". A sign-in it is not true
// for goes on to the other strategies. Who may sign in at all is
// HTTP_API_OAUTH2_REQUIREMENTS. It may name the claims eppn, eptid,
// email, email_verified, given_name, family_name, name, idp, idp_name,
// affiliation, ou, sub and iss; one that names another, or does not
// parse, stops the server at startup. See "Local identity mapping" in
// the operator guide.
var IdentityMapRequirements = config.DefineString("HTTP_API_IDENTITY_MAP_REQUIREMENTS", "", config.Startup,
	"Which sign-ins the gecos and username strategies of HTTP_API_IDENTITY_MAP may match to a local account, as a ClassAd expression over the token's claims, for example idp == \"https://login.wisc.edu/idp/shibboleth\". A sign-in it is not true for goes on to the other strategies. Who may sign in at all is HTTP_API_OAUTH2_REQUIREMENTS. It may name the claims eppn, eptid, email, email_verified, given_name, family_name, name, idp, idp_name, affiliation, ou, sub and iss; one that names another, or does not parse, stops the server at startup. See \"Local identity mapping\" in the operator guide.")

// IdentityMapStripDomain is HTTP_API_IDENTITY_MAP_STRIP_DOMAIN.
//
// Also try the local part of a scoped subject, so bockelman@wisc.edu
// matches a GECOS of bockelman. The full subject is tried first, so
// this only ever adds a fallback. Which providers' sign-ins are
// matched is decided by HTTP_API_IDENTITY_MAP_REQUIREMENTS, not here.
// Refuses to start on a non-boolean.
var IdentityMapStripDomain = config.DefineBool("HTTP_API_IDENTITY_MAP_STRIP_DOMAIN", false, config.Startup,
	"Also try the local part of a scoped subject, so bockelman@wisc.edu matches a GECOS of bockelman. The full subject is tried first, so this only ever adds a fallback. Which providers' sign-ins are matched is decided by HTTP_API_IDENTITY_MAP_REQUIREMENTS, not here. Refuses to start on a non-boolean.")

// IdentityMapTTL is HTTP_API_IDENTITY_MAP_TTL.
//
// How long the account index, group answers and GECOS answers are
// reused. The index is rebuilt in the background on this interval. A
// login that finds it older than this is answered from it while a
// rebuild runs, and waits for a rebuild only when there is no index or
// it is more than ten times this old. After a failed rebuild, logins
// start another at most once a minute. When a group or GECOS answer
// has expired and the lookup replacing it fails or takes longer than
// one second, the expired answer is used, for up to one hour after it
// was read; a slow lookup finishes in the background. A value that is
// not a positive duration is reported and the default kept, rather
// than refusing to start: a stale index is a performance question, not
// a correctness one.
var IdentityMapTTL = config.DefineDuration("HTTP_API_IDENTITY_MAP_TTL", time.Duration(300000000000) /* 5m */, config.Startup,
	"How long the account index, group answers and GECOS answers are reused. The index is rebuilt in the background on this interval. A login that finds it older than this is answered from it while a rebuild runs, and waits for a rebuild only when there is no index or it is more than ten times this old. After a failed rebuild, logins start another at most once a minute. When a group or GECOS answer has expired and the lookup replacing it fails or takes longer than one second, the expired answer is used, for up to one hour after it was read; a slow lookup finishes in the background. A value that is not a positive duration is reported and the default kept, rather than refusing to start: a stale index is a performance question, not a correctness one.")

// IdleTimeout is HTTP_API_IDLE_TIMEOUT.
//
// How long a keep-alive connection may sit idle before the server
// closes it, as a Go duration.
var IdleTimeout = config.DefineDuration("HTTP_API_IDLE_TIMEOUT", time.Duration(120000000000) /* 120s */, config.Startup,
	"How long a keep-alive connection may sit idle before the server closes it, as a Go duration.")

// IDPAccessTokenLifespan is HTTP_API_IDP_ACCESS_TOKEN_LIFESPAN.
//
// How long an access token the built-in identity provider issues stays
// valid, as a Go duration. A value that is not a duration, or is not
// positive, refuses to start rather than being quietly ignored -- a
// token lifetime is not something to get wrong silently. Read only
// when HTTP_API_ENABLE_IDP is on.
var IDPAccessTokenLifespan = config.DefineDuration("HTTP_API_IDP_ACCESS_TOKEN_LIFESPAN", time.Duration(0) /* 0s */, config.Startup,
	"How long an access token the built-in identity provider issues stays valid, as a Go duration. A value that is not a duration, or is not positive, refuses to start rather than being quietly ignored -- a token lifetime is not something to get wrong silently. Read only when HTTP_API_ENABLE_IDP is on.")

// IDPIssuer is HTTP_API_IDP_ISSUER.
//
// The issuer the built-in identity provider names in its own
// documents. Unset derives it the same way HTTP_API_OAUTH2_ISSUER is
// derived, from the externally-visible URL. Read only when
// HTTP_API_ENABLE_IDP is on.
var IDPIssuer = config.DefineString("HTTP_API_IDP_ISSUER", "", config.Startup,
	"The issuer the built-in identity provider names in its own documents. Unset derives it the same way HTTP_API_OAUTH2_ISSUER is derived, from the externally-visible URL. Read only when HTTP_API_ENABLE_IDP is on.")

// IDPRefreshTokenLifespan is HTTP_API_IDP_REFRESH_TOKEN_LIFESPAN.
//
// How long a refresh token the built-in identity provider issues stays
// valid. It has to be at least the access token lifespan, or the
// provider refuses to start: a refresh token that dies first makes
// every refresh fail after the access token expires. Read only when
// HTTP_API_ENABLE_IDP is on, and refused the same way as above when it
// is not a positive duration.
var IDPRefreshTokenLifespan = config.DefineDuration("HTTP_API_IDP_REFRESH_TOKEN_LIFESPAN", time.Duration(0) /* 0s */, config.Startup,
	"How long a refresh token the built-in identity provider issues stays valid. It has to be at least the access token lifespan, or the provider refuses to start: a refresh token that dies first makes every refresh fail after the access token expires. Read only when HTTP_API_ENABLE_IDP is on, and refused the same way as above when it is not a positive duration.")

// InteractiveDesktop is HTTP_API_INTERACTIVE_DESKTOP.
//
// Offer desktop sessions (a Linux desktop in the browser). On by
// default, and otherwise exactly as above.
var InteractiveDesktop = config.DefineBool("HTTP_API_INTERACTIVE_DESKTOP", true, config.Reconfig,
	"Offer desktop sessions (a Linux desktop in the browser). On by default, and otherwise exactly as above.")

// InteractiveExtraSubmit is HTTP_API_INTERACTIVE_EXTRA_SUBMIT.
//
// Extra submit-file lines added to every interactive session job --
// terminal, VS Code, desktop and JupyterLab. Operator-only
// configuration, spliced in as written, as with the submit-file
// settings above.
var InteractiveExtraSubmit = config.DefineString("HTTP_API_INTERACTIVE_EXTRA_SUBMIT", "", config.Startup,
	"Extra submit-file lines added to every interactive session job -- terminal, VS Code, desktop and JupyterLab. Operator-only configuration, spliced in as written, as with the submit-file settings above.")

// InteractiveJupyter is HTTP_API_INTERACTIVE_JUPYTER.
//
// Offer JupyterLab sessions. On by default. Turning it off refuses new
// ones while sessions already running keep working, so they drain
// rather than being dropped -- which is why it is applied by a
// reconfigure and not by a restart. A value that is not a boolean
// refuses to start. See "Which applications this access point offers"
// in the operator guide.
var InteractiveJupyter = config.DefineBool("HTTP_API_INTERACTIVE_JUPYTER", true, config.Reconfig,
	"Offer JupyterLab sessions. On by default. Turning it off refuses new ones while sessions already running keep working, so they drain rather than being dropped -- which is why it is applied by a reconfigure and not by a restart. A value that is not a boolean refuses to start. See \"Which applications this access point offers\" in the operator guide.")

// InteractiveRequirements is HTTP_API_INTERACTIVE_REQUIREMENTS.
//
// ClassAd expression ANDed into the Requirements of every interactive
// session job. A terminal is only worth starting on a machine it can
// be attached to, and whether that works is a property of the machine.
// An expression that does not parse refuses to start rather than being
// dropped, since a dropped requirement sends sessions to machines they
// cannot be used on.
var InteractiveRequirements = config.DefineString("HTTP_API_INTERACTIVE_REQUIREMENTS", "", config.Startup,
	"ClassAd expression ANDed into the Requirements of every interactive session job. A terminal is only worth starting on a machine it can be attached to, and whether that works is a property of the machine. An expression that does not parse refuses to start rather than being dropped, since a dropped requirement sends sessions to machines they cannot be used on.")

// InteractiveTerminal is HTTP_API_INTERACTIVE_TERMINAL.
//
// Offer terminal sessions. On by default, and otherwise as above.
// Turning it off also withdraws the MCP interactive_session_start
// tool, which starts the same thing.
var InteractiveTerminal = config.DefineBool("HTTP_API_INTERACTIVE_TERMINAL", true, config.Reconfig,
	"Offer terminal sessions. On by default, and otherwise as above. Turning it off also withdraws the MCP interactive_session_start tool, which starts the same thing.")

// InteractiveVSCode is HTTP_API_INTERACTIVE_VSCODE.
//
// Offer VS Code sessions. On by default, and otherwise exactly as
// above.
var InteractiveVSCode = config.DefineBool("HTTP_API_INTERACTIVE_VSCODE", true, config.Reconfig,
	"Offer VS Code sessions. On by default, and otherwise exactly as above.")

// JobAPToken is HTTP_API_JOB_AP_TOKEN.
//
// Give a job that names htcondor_ap in use_oauth_services an IDTOKEN
// for its owner, and replace it while the job is in the queue. The
// terminals, interactive sessions, notebooks and applications this
// server starts ask for one and are set up to use it, so condor_submit
// and condor_q in them reach this access point. The token carries READ
// and WRITE, and is on the execute node while the job runs. Needs a
// condor_credd with SEC_CREDENTIAL_DIRECTORY_OAUTH, and does nothing
// in multi-AP mode. See "Submitting from inside a job" in the operator
// guide.
var JobAPToken = config.DefineBool("HTTP_API_JOB_AP_TOKEN", false, config.Startup,
	"Give a job that names htcondor_ap in use_oauth_services an IDTOKEN for its owner, and replace it while the job is in the queue. The terminals, interactive sessions, notebooks and applications this server starts ask for one and are set up to use it, so condor_submit and condor_q in them reach this access point. The token carries READ and WRITE, and is on the execute node while the job runs. Needs a condor_credd with SEC_CREDENTIAL_DIRECTORY_OAUTH, and does nothing in multi-AP mode. See \"Submitting from inside a job\" in the operator guide.")

// JobAPTokenLifetime is HTTP_API_JOB_AP_TOKEN_LIFETIME.
//
// How long such a token is valid, as a Go duration. It is replaced at
// half of that, so a job always holds one with time left. Less than
// 30m is raised to 30m. See "Submitting from inside a job" in the
// operator guide.
var JobAPTokenLifetime = config.DefineDuration("HTTP_API_JOB_AP_TOKEN_LIFETIME", time.Duration(7200000000000) /* 2h */, config.Startup,
	"How long such a token is valid, as a Go duration. It is replaced at half of that, so a job always holds one with time left. Less than 30m is raised to 30m. See \"Submitting from inside a job\" in the operator guide.")

// JobFileShareMaxBytes is HTTP_API_JOB_FILE_SHARE_MAX_BYTES.
//
// The largest file a job-file download URL serves: one file read out
// of a running job's scratch directory over condor_ssh_to_job, as
// create_job_file_download_url and POST
// /api/v1/jobs/{id}/jobfile/share mint them. A bigger file is refused
// with 413 when the URL is fetched, and the tool refuses to mint a URL
// for one. It also bounds the output an exec_in_job or
// interactive_session_exec call with stdout=url keeps: past it the
// output is discarded and the call reports the overflow. The earlier
// outputs a job keeps come to no more than this between them, so url
// mode holds at most twice it in a job. Written as a byte count or a
// size -- 64M, 1G -- in powers of 1024. The file is streamed from the
// job and never stored here. At most 2 downloads of one URL and 4 from
// one job run at once (more get 429); each download may take 2 minutes
// plus a second per 256 KiB of the file, and is ended if the job sends
// nothing for a minute.
var JobFileShareMaxBytes = config.DefineBytes("HTTP_API_JOB_FILE_SHARE_MAX_BYTES", 268435456 /* 256M */, config.Startup,
	"The largest file a job-file download URL serves: one file read out of a running job's scratch directory over condor_ssh_to_job, as create_job_file_download_url and POST /api/v1/jobs/{id}/jobfile/share mint them. A bigger file is refused with 413 when the URL is fetched, and the tool refuses to mint a URL for one. It also bounds the output an exec_in_job or interactive_session_exec call with stdout=url keeps: past it the output is discarded and the call reports the overflow. The earlier outputs a job keeps come to no more than this between them, so url mode holds at most twice it in a job. Written as a byte count or a size -- 64M, 1G -- in powers of 1024. The file is streamed from the job and never stored here. At most 2 downloads of one URL and 4 from one job run at once (more get 429); each download may take 2 minutes plus a second per 256 KiB of the file, and is ended if the job sends nothing for a minute.")

// JobIDTokenGroups is HTTP_API_JOB_IDTOKEN_GROUPS.
//
// Group(s) whose members may have an IDTOKEN minted into their job's
// input sandbox. Comma-separated, or a JSON array to spell a group
// name containing a comma; "*" is every signed-in user. Unset means
// nobody, as for a connector's or a site app's GROUPS: an empty value
// is far more often a mistake than a deliberate "everyone". The groups
// are read from the caller's sign-in session, or from this machine's
// account database for a request made without one; a caller whose
// membership neither can report is refused. See "An IDTOKEN in a job's
// sandbox" in the operator guide.
var JobIDTokenGroups = config.DefineString("HTTP_API_JOB_IDTOKEN_GROUPS", "", config.Startup,
	"Group(s) whose members may have an IDTOKEN minted into their job's input sandbox. Comma-separated, or a JSON array to spell a group name containing a comma; \"*\" is every signed-in user. Unset means nobody, as for a connector's or a site app's GROUPS: an empty value is far more often a mistake than a deliberate \"everyone\". The groups are read from the caller's sign-in session, or from this machine's account database for a request made without one; a caller whose membership neither can report is refused. See \"An IDTOKEN in a job's sandbox\" in the operator guide.")

// JobIDTokenMaxLifetime is HTTP_API_JOB_IDTOKEN_MAX_LIFETIME.
//
// The longest, in whole seconds, an IDTOKEN minted into a job's input
// sandbox may be valid. A request for longer is refused rather than
// shortened. A pilot can wait in a batch queue for days before it
// starts, so this wants to cover that wait. A value that is not a
// positive whole number is reported and the default applies. See "An
// IDTOKEN in a job's sandbox" in the operator guide.
var JobIDTokenMaxLifetime = config.DefineInt("HTTP_API_JOB_IDTOKEN_MAX_LIFETIME", 0, config.Startup,
	"The longest, in whole seconds, an IDTOKEN minted into a job's input sandbox may be valid. A request for longer is refused rather than shortened. A pilot can wait in a batch queue for days before it starts, so this wants to cover that wait. A value that is not a positive whole number is reported and the default applies. See \"An IDTOKEN in a job's sandbox\" in the operator guide.")

// JobIDTokenScopes is HTTP_API_JOB_IDTOKEN_SCOPES.
//
// The HTCondor authorization levels an IDTOKEN minted into a job's
// input sandbox may carry, separated by commas or whitespace, e.g.
// "READ, ADVERTISE_STARTD, ADVERTISE_MASTER" for a pilot startd
// reporting to this access point. A request names the levels it wants,
// and each must be in this list and held by the credential the request
// was made with. Only READ, WRITE, ADVERTISE_MASTER, ADVERTISE_STARTD
// and ADVERTISE_SCHEDD may be listed; any other entry is reported and
// ignored. The token is the user's own, readable by them in the job's
// spool, so this is what they could get from condor_token_fetch,
// bounded by this list. See "An IDTOKEN in a job's sandbox" in the
// operator guide.
var JobIDTokenScopes = config.DefineList("HTTP_API_JOB_IDTOKEN_SCOPES", nil, config.Startup,
	"The HTCondor authorization levels an IDTOKEN minted into a job's input sandbox may carry, separated by commas or whitespace, e.g. \"READ, ADVERTISE_STARTD, ADVERTISE_MASTER\" for a pilot startd reporting to this access point. A request names the levels it wants, and each must be in this list and held by the credential the request was made with. Only READ, WRITE, ADVERTISE_MASTER, ADVERTISE_STARTD and ADVERTISE_SCHEDD may be listed; any other entry is reported and ignored. The token is the user's own, readable by them in the job's spool, so this is what they could get from condor_token_fetch, bounded by this list. See \"An IDTOKEN in a job's sandbox\" in the operator guide.")

// JobIDCodec is HTTP_API_JOB_ID_CODEC.
//
// The text form of a job id in URLs and SSH gateway usernames. The one
// built-in codec is "at", which spells a job 123.0@ap40.example.org.
// An unknown name refuses to start. See "Multi-AP mode" in the
// operator guide.
var JobIDCodec = config.DefineString("HTTP_API_JOB_ID_CODEC", "", config.Startup,
	"The text form of a job id in URLs and SSH gateway usernames. The one built-in codec is \"at\", which spells a job 123.0@ap40.example.org. An unknown name refuses to start. See \"Multi-AP mode\" in the operator guide.")

// JobQueueLog is HTTP_API_JOB_QUEUE_LOG.
//
// The schedd's job queue log, tailed to serve the job change stream,
// or the word none to switch the stream off. Unset falls back to
// JOB_QUEUE_LOG where the file is there, which is the case when this
// server shares a host with its schedd; where it does not -- an API
// server in its own container, the usual deployment -- there is
// nothing to tail and that is not a misconfiguration. Named explicitly
// and absent is an operator error, and is reported as one.
var JobQueueLog = config.DefineString("HTTP_API_JOB_QUEUE_LOG", "", config.Startup,
	"The schedd's job queue log, tailed to serve the job change stream, or the word none to switch the stream off. Unset falls back to JOB_QUEUE_LOG where the file is there, which is the case when this server shares a host with its schedd; where it does not -- an API server in its own container, the usual deployment -- there is nothing to tail and that is not a misconfiguration. Named explicitly and absent is an operator error, and is reported as one.")

// JupyterKernelIdleSec is HTTP_API_JUPYTER_KERNEL_IDLE_SEC.
//
// How long in whole seconds a JupyterLab kernel may sit without
// executing before it is culled and the server shuts down. Measured
// from kernel execution rather than HTTP traffic, so a tab polling in
// the background does not look busy. Zero disables it, and an
// unreadable value is reported as above.
var JupyterKernelIdleSec = config.DefineInt("HTTP_API_JUPYTER_KERNEL_IDLE_SEC", 3600, config.Startup,
	"How long in whole seconds a JupyterLab kernel may sit without executing before it is culled and the server shuts down. Measured from kernel execution rather than HTTP traffic, so a tab polling in the background does not look busy. Zero disables it, and an unreadable value is reported as above.")

// JupyterMaxLifetimeSec is HTTP_API_JUPYTER_MAX_LIFETIME_SEC.
//
// Wall-clock ceiling on a JupyterLab session in whole seconds, counted
// from when it starts running. Enforced by the schedd through
// periodic_remove, so it holds whatever the sandbox or the browser are
// doing. It bounds the other browser applications too, VS Code among
// them: both are a browser app in a job, and an operator who has
// decided how long one may live has decided for the other. Zero
// disables it. A value that is not a non-negative whole number is
// reported and the default applies.
var JupyterMaxLifetimeSec = config.DefineInt("HTTP_API_JUPYTER_MAX_LIFETIME_SEC", 28800, config.Startup,
	"Wall-clock ceiling on a JupyterLab session in whole seconds, counted from when it starts running. Enforced by the schedd through periodic_remove, so it holds whatever the sandbox or the browser are doing. It bounds the other browser applications too, VS Code among them: both are a browser app in a job, and an operator who has decided how long one may live has decided for the other. Zero disables it. A value that is not a non-negative whole number is reported and the default applies.")

// JupyterReconnectGraceSec is HTTP_API_JUPYTER_RECONNECT_GRACE_SEC.
//
// How long in whole seconds a session whose tunnel dropped is kept for
// its helper to dial back. Meanwhile the session stays listed and its
// proxy answers 503 with Retry-After; past it the session is closed
// and a late redial is refused, which ends the job. Not turnable off
// either: zero, negative and unreadable values fall back to the
// default and anything above 3600 is clamped, each with a report.
var JupyterReconnectGraceSec = config.DefineInt("HTTP_API_JUPYTER_RECONNECT_GRACE_SEC", 300, config.Startup,
	"How long in whole seconds a session whose tunnel dropped is kept for its helper to dial back. Meanwhile the session stays listed and its proxy answers 503 with Retry-After; past it the session is closed and a late redial is refused, which ends the job. Not turnable off either: zero, negative and unreadable values fall back to the default and anything above 3600 is clamped, each with a report.")

// JupyterStartGraceSec is HTTP_API_JUPYTER_START_GRACE_SEC.
//
// How long in whole seconds a JupyterLab job may wait to start
// executing, counted from submission. Past it the schedd removes the
// job and the token it would have connected with expires ten minutes
// later, so a job never starts holding a token that is already dead. A
// job that ran and went back to the queue -- evicted, or held and
// released -- is removed too, because it would rerun with a token its
// first run spent. This cannot be turned off: zero, negative and
// unreadable values fall back to the default and anything above 604800
// (seven days) is clamped, each with a report.
var JupyterStartGraceSec = config.DefineInt("HTTP_API_JUPYTER_START_GRACE_SEC", 14400, config.Startup,
	"How long in whole seconds a JupyterLab job may wait to start executing, counted from submission. Past it the schedd removes the job and the token it would have connected with expires ten minutes later, so a job never starts holding a token that is already dead. A job that ran and went back to the queue -- evicted, or held and released -- is removed too, because it would rerun with a token its first run spent. This cannot be turned off: zero, negative and unreadable values fall back to the default and anything above 604800 (seven days) is clamped, each with a report.")

// JupyterWorkDir is HTTP_API_JUPYTER_WORK_DIR.
//
// Where the helper binary and token files for JupyterLab submissions
// are staged. The helper itself is built into this binary, so nothing
// has to be found on disk; this is only where it is written out to be
// transferred.
var JupyterWorkDir = config.DefineString("HTTP_API_JUPYTER_WORK_DIR", "", config.Startup,
	"Where the helper binary and token files for JupyterLab submissions are staged. The helper itself is built into this binary, so nothing has to be found on disk; this is only where it is written out to be transferred.")

// KEKFile is HTTP_API_KEK_FILE.
//
// A file holding the master key-encryption key the application
// database's secrets are sealed with: 32 raw bytes or 64 hex
// characters, mode 0600 or 0400. Generate one with "openssl rand -hex
// 32 > <path> && chmod 0600 <path>". Set it only to supply the key
// from somewhere staged out of band; the contents are checked when the
// key is loaded, not when this is read, so a bad file is reported by
// the server that needs it rather than here. See "Sealed secrets" in
// the operator guide.
var KEKFile = config.DefineString("HTTP_API_KEK_FILE", "", config.Startup,
	"A file holding the master key-encryption key the application database's secrets are sealed with: 32 raw bytes or 64 hex characters, mode 0600 or 0400. Generate one with \"openssl rand -hex 32 > <path> && chmod 0600 <path>\". Set it only to supply the key from somewhere staged out of band; the contents are checked when the key is loaded, not when this is read, so a bad file is reported by the server that needs it rather than here. See \"Sealed secrets\" in the operator guide.")

// Listen is HTTP_API_LISTEN.
//
// Obsolete: superseded by HTTP_API_LISTEN_ADDR. An older spelling of
// the listen address, honored when HTTP_API_LISTEN_ADDR is unset and
// reported as an alias when it is used. HTTP_API_LISTEN_ADDR wins
// where both are set.
//
// Deprecated: superseded by HTTP_API_LISTEN_ADDR.
var Listen = config.DefineString("HTTP_API_LISTEN", "", config.Startup,
	"Obsolete: superseded by HTTP_API_LISTEN_ADDR. An older spelling of the listen address, honored when HTTP_API_LISTEN_ADDR is unset and reported as an alias when it is used. HTTP_API_LISTEN_ADDR wins where both are set.")

// ListenAddr is HTTP_API_LISTEN_ADDR.
//
// The address to listen on. Bound in addition to the shared-port
// endpoint when condor_master started this server, not instead of it.
// The -listen command-line flag overrides it, for trying a port
// without editing configuration. An older spelling of this setting is
// still honoured and names this one in the log when it is used.
var ListenAddr = config.DefineString("HTTP_API_LISTEN_ADDR", ":8080", config.Startup,
	"The address to listen on. Bound in addition to the shared-port endpoint when condor_master started this server, not instead of it. The -listen command-line flag overrides it, for trying a port without editing configuration. An older spelling of this setting is still honoured and names this one in the log when it is used.")

// LLMAPIKeyFile is HTTP_API_LLM_API_KEY_FILE.
//
// File holding the API key for the model this server talks to. Setting
// it is what enables the chat assistant. The file must not be
// world-accessible: 0600, 0400 or 0440, the last being what a
// Kubernetes secret volume is under fsGroup. Holds or names a
// credential: keep it readable only by the account the server runs as.
var LLMAPIKeyFile = config.DefineString("HTTP_API_LLM_API_KEY_FILE", "", config.Startup,
	"File holding the API key for the model this server talks to. Setting it is what enables the chat assistant. The file must not be world-accessible: 0600, 0400 or 0440, the last being what a Kubernetes secret volume is under fsGroup. Holds or names a credential: keep it readable only by the account the server runs as.")

// LLMAPIURL is HTTP_API_LLM_API_URL.
//
// The full URL of the upstream messages endpoint, for a proxy or
// gateway in place of the vendor's own. Unset talks to the vendor
// directly.
var LLMAPIURL = config.DefineString("HTTP_API_LLM_API_URL", "", config.Startup,
	"The full URL of the upstream messages endpoint, for a proxy or gateway in place of the vendor's own. Unset talks to the vendor directly.")

// LLMAuthScheme is HTTP_API_LLM_AUTH_SCHEME.
//
// How the key is presented upstream: x-api-key, which is what the
// vendor's own API reads, or bearer, which is what an OpenAI-style
// gateway fronting it authenticates.
var LLMAuthScheme = config.DefineString("HTTP_API_LLM_AUTH_SCHEME", "", config.Startup,
	"How the key is presented upstream: x-api-key, which is what the vendor's own API reads, or bearer, which is what an OpenAI-style gateway fronting it authenticates.")

// LLMModel is HTTP_API_LLM_MODEL.
//
// The model to use, as the upstream knows it -- which behind a gateway
// is the gateway's name for it rather than the vendor's. Unset uses
// the built-in default.
var LLMModel = config.DefineString("HTTP_API_LLM_MODEL", "", config.Startup,
	"The model to use, as the upstream knows it -- which behind a gateway is the gateway's name for it rather than the vendor's. Unset uses the built-in default.")

// LLMOperatorInstructionsFile is HTTP_API_LLM_OPERATOR_INSTRUCTIONS_FILE.
//
// File of site-policy text appended to every chat system prompt, last,
// so that it outranks the standard prompts. Re-read on reconfigure
// whether or not the path changed, and a read that fails keeps the
// previous text rather than dropping the policy. Like the key file it
// must not be world-accessible. Holds or names a credential: keep it
// readable only by the account the server runs as.
var LLMOperatorInstructionsFile = config.DefineString("HTTP_API_LLM_OPERATOR_INSTRUCTIONS_FILE", "", config.Reconfig,
	"File of site-policy text appended to every chat system prompt, last, so that it outranks the standard prompts. Re-read on reconfigure whether or not the path changed, and a read that fails keeps the previous text rather than dropping the policy. Like the key file it must not be world-accessible. Holds or names a credential: keep it readable only by the account the server runs as.")

// Log is HTTP_API_LOG.
//
// Where this daemon writes its log: a file, or the words stdout or
// stderr. A named file that cannot be written falls back to stdout
// with a message -- except under condor_master, where stdout is
// discarded and there would be nowhere to report anything, so the
// daemon refuses to start and the reason goes to the master's log
// instead.
var Log = config.DefineString("HTTP_API_LOG", "", config.Startup,
	"Where this daemon writes its log: a file, or the words stdout or stderr. A named file that cannot be written falls back to stdout with a message -- except under condor_master, where stdout is discarded and there would be nowhere to report anything, so the daemon refuses to start and the reason goes to the master's log instead.")

// MCPAccessGroup is HTTP_API_MCP_ACCESS_GROUP.
//
// Obsolete: superseded by HTTP_API_MCP_ACCESS_GROUPS. An older
// spelling of HTTP_API_MCP_ACCESS_GROUPS, honored where that is unset
// and named as superseded in the startup log when it is read. It
// already accepted a list, which is why the replacement is plural.
//
// Deprecated: superseded by HTTP_API_MCP_ACCESS_GROUPS.
var MCPAccessGroup = config.DefineString("HTTP_API_MCP_ACCESS_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_MCP_ACCESS_GROUPS. An older spelling of HTTP_API_MCP_ACCESS_GROUPS, honored where that is unset and named as superseded in the startup log when it is read. It already accepted a list, which is why the replacement is plural.")

// MCPAccessGroups is HTTP_API_MCP_ACCESS_GROUPS.
//
// Groups whose members may reach /mcp at all. Comma-separated, or a
// JSON array to spell a group name containing a comma. Unset, with
// HTTP_API_MCP_ACCESS_USERS unset too, places no requirement on the
// surface and every authenticated caller reaches it; naming anybody in
// either half restricts it to the people named. See "Authorization
// groups" in the operator guide.
var MCPAccessGroups = config.DefineString("HTTP_API_MCP_ACCESS_GROUPS", "", config.Reconfig,
	"Groups whose members may reach /mcp at all. Comma-separated, or a JSON array to spell a group name containing a comma. Unset, with HTTP_API_MCP_ACCESS_USERS unset too, places no requirement on the surface and every authenticated caller reaches it; naming anybody in either half restricts it to the people named. See \"Authorization groups\" in the operator guide.")

// MCPAccessUsers is HTTP_API_MCP_ACCESS_USERS.
//
// Users who may reach /mcp, named individually rather than through a
// group -- which is the only half that decides anything where
// HTTP_API_GROUP_SOURCE is token and the token carries no groups.
// Identities are compared the way HTCondor compares two users: the
// domain case-insensitively, the part before the @ exactly, and a bare
// name matches only a bare name. Write alice@example.org, not alice,
// where the access point reports fully-qualified users. Naming
// somebody here restricts the surface to the people named, here or in
// HTTP_API_MCP_ACCESS_GROUPS. See "Authorization groups" in the
// operator guide.
var MCPAccessUsers = config.DefineString("HTTP_API_MCP_ACCESS_USERS", "", config.Reconfig,
	"Users who may reach /mcp, named individually rather than through a group -- which is the only half that decides anything where HTTP_API_GROUP_SOURCE is token and the token carries no groups. Identities are compared the way HTCondor compares two users: the domain case-insensitively, the part before the @ exactly, and a bare name matches only a bare name. Write alice@example.org, not alice, where the access point reports fully-qualified users. Naming somebody here restricts the surface to the people named, here or in HTTP_API_MCP_ACCESS_GROUPS. See \"Authorization groups\" in the operator guide.")

// MCPAdminGroup is HTTP_API_MCP_ADMIN_GROUP.
//
// Obsolete: superseded by HTTP_API_ANYUSER_READ_GROUPS. Group(s) whose
// members may read every user's jobs. Honored where
// HTTP_API_ANYUSER_READ_GROUPS is unset, and named as superseded in
// the startup log when it is read -- which is the only place an
// operator still running it meets the replacement, since this setting
// appears in no page. Read as a raw string and split downstream, so a
// change to how lists are parsed does not change who is privileged.
//
// Deprecated: superseded by HTTP_API_ANYUSER_READ_GROUPS.
var MCPAdminGroup = config.DefineString("HTTP_API_MCP_ADMIN_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_ANYUSER_READ_GROUPS. Group(s) whose members may read every user's jobs. Honored where HTTP_API_ANYUSER_READ_GROUPS is unset, and named as superseded in the startup log when it is read -- which is the only place an operator still running it meets the replacement, since this setting appears in no page. Read as a raw string and split downstream, so a change to how lists are parsed does not change who is privileged.")

// MCPBaseURL is HTTP_API_MCP_BASE_URL.
//
// The externally-visible base URL of the MCP listener, for a
// deployment that serves MCP on an address of its own. Unset, MCP is
// reached at HTTP_API_BASE_URL like everything else.
var MCPBaseURL = config.DefineString("HTTP_API_MCP_BASE_URL", "", config.Startup,
	"The externally-visible base URL of the MCP listener, for a deployment that serves MCP on an address of its own. Unset, MCP is reached at HTTP_API_BASE_URL like everything else.")

// MCPCIMD is HTTP_API_MCP_CIMD.
//
// Resolve an https:// MCP client_id as a Client ID Metadata Document,
// making the client a public one. On by default, which is the
// open-ecosystem posture: the SSRF guards apply whatever this is set
// to, and HTTP_API_MCP_CIMD_ALLOWED_HOSTS narrows which hosts a
// document may be fetched from. Set false to require dynamic client
// registration instead. See "MCP OAuth2 clients" in the operator
// guide.
var MCPCIMD = config.DefineBool("HTTP_API_MCP_CIMD", true, config.Startup,
	"Resolve an https:// MCP client_id as a Client ID Metadata Document, making the client a public one. On by default, which is the open-ecosystem posture: the SSRF guards apply whatever this is set to, and HTTP_API_MCP_CIMD_ALLOWED_HOSTS narrows which hosts a document may be fetched from. Set false to require dynamic client registration instead. See \"MCP OAuth2 clients\" in the operator guide.")

// MCPCIMDAllowedHosts is HTTP_API_MCP_CIMD_ALLOWED_HOSTS.
//
// Host or .domain patterns a CIMD client_id may point at, separated by
// commas or whitespace. Empty allows any host, with the SSRF guards
// still applying. Worth setting in production: without it,
// unauthenticated callers choose which public hosts this server
// fetches from. Read as a raw string and split downstream, on
// whitespace as well as commas, so a list written either way keeps
// working.
var MCPCIMDAllowedHosts = config.DefineList("HTTP_API_MCP_CIMD_ALLOWED_HOSTS", nil, config.Startup,
	"Host or .domain patterns a CIMD client_id may point at, separated by commas or whitespace. Empty allows any host, with the SSRF guards still applying. Worth setting in production: without it, unauthenticated callers choose which public hosts this server fetches from. Read as a raw string and split downstream, on whitespace as well as commas, so a list written either way keeps working.")

// MCPConfirmRemoveOver is HTTP_API_MCP_CONFIRM_REMOVE_OVER.
//
// The same, for the number of jobs remove_jobs would remove. Zero is
// off. Counting the matches costs one extra queue query per gated
// call, which is why it is not on by default.
var MCPConfirmRemoveOver = config.DefineInt("HTTP_API_MCP_CONFIRM_REMOVE_OVER", 0, config.Reconfig,
	"The same, for the number of jobs remove_jobs would remove. Zero is off. Counting the matches costs one extra queue query per gated call, which is why it is not on by default.")

// MCPConfirmSubmitOver is HTTP_API_MCP_CONFIRM_SUBMIT_OVER.
//
// Ask the person running the client to confirm before submit_job
// submits more than this many jobs. Zero, the default, is off. This is
// a prompt and not a limit: a client that cannot present the question
// -- including any client older than MCP protocol 2026-07-28 --
// proceeds unasked, logged at WARN. See "Asking a person before a bulk
// operation" in the operator guide.
var MCPConfirmSubmitOver = config.DefineInt("HTTP_API_MCP_CONFIRM_SUBMIT_OVER", 0, config.Reconfig,
	"Ask the person running the client to confirm before submit_job submits more than this many jobs. Zero, the default, is off. This is a prompt and not a limit: a client that cannot present the question -- including any client older than MCP protocol 2026-07-28 -- proceeds unasked, logged at WARN. See \"Asking a person before a bulk operation\" in the operator guide.")

// MCPDCR is HTTP_API_MCP_DCR.
//
// Accept dynamic client registration (RFC 7591) at /oauth2/register,
// and at /mcp/oauth2/register where MCP is on. On by default. Set
// false for a deployment whose clients are all seeded,
// operator-provisioned or CIMD: registration is then refused with 403
// and the endpoint is not advertised. See "MCP OAuth2 clients" in the
// operator guide.
var MCPDCR = config.DefineBool("HTTP_API_MCP_DCR", true, config.Startup,
	"Accept dynamic client registration (RFC 7591) at /oauth2/register, and at /mcp/oauth2/register where MCP is on. On by default. Set false for a deployment whose clients are all seeded, operator-provisioned or CIMD: registration is then refused with 403 and the endpoint is not advertised. See \"MCP OAuth2 clients\" in the operator guide.")

// MCPDisabledTools is HTTP_API_MCP_DISABLED_TOOLS.
//
// MCP tools this access point does not offer, as glob patterns
// separated by commas or whitespace. See "Disabling tools" in the
// operator guide.
var MCPDisabledTools = config.DefineString("HTTP_API_MCP_DISABLED_TOOLS", "", config.Reconfig,
	"MCP tools this access point does not offer, as glob patterns separated by commas or whitespace. See \"Disabling tools\" in the operator guide.")

// MCPListenAddr is HTTP_API_MCP_LISTEN_ADDR.
//
// A second address to serve MCP on, separate from
// HTTP_API_LISTEN_ADDR. Unset serves MCP on the one listener, which is
// what almost every deployment wants; this is for separating the agent
// surface onto its own port or interface.
var MCPListenAddr = config.DefineString("HTTP_API_MCP_LISTEN_ADDR", "", config.Startup,
	"A second address to serve MCP on, separate from HTTP_API_LISTEN_ADDR. Unset serves MCP on the one listener, which is what almost every deployment wants; this is for separating the agent surface onto its own port or interface.")

// MCPMaxRequestDuration is HTTP_API_MCP_MAX_REQUEST_DURATION.
//
// Hard stop on an MCP request that is still making progress. While one
// runs its write deadline is moved forward, so HTTP_API_WRITE_TIMEOUT
// -- an absolute deadline meant for ordinary replies -- does not
// decide how long a deliberately waiting tool may wait. A request that
// stops making progress is still cut off on its last window; this is
// the backstop for one that never finishes at all. It needs a unit,
// and a value without one refuses to start.
var MCPMaxRequestDuration = config.DefineDuration("HTTP_API_MCP_MAX_REQUEST_DURATION", time.Duration(0) /* 0s */, config.Startup,
	"Hard stop on an MCP request that is still making progress. While one runs its write deadline is moved forward, so HTTP_API_WRITE_TIMEOUT -- an absolute deadline meant for ordinary replies -- does not decide how long a deliberately waiting tool may wait. A request that stops making progress is still cut off on its last window; this is the backstop for one that never finishes at all. It needs a unit, and a value without one refuses to start.")

// MCPOAuth2 is HTTP_API_MCP_OAUTH2.
//
// Whether MCP offers OAuth2 at all. False serves MCP by the
// forwarded-HTCondor-token path alone: no authorize, token or
// registration endpoint, no protected-resource document for /mcp, no
// /mcp/oauth2/* spelling, and an OAuth2 token presented to /mcp is
// refused. For a deployment behind a gateway that forwards a per-user
// IDTOKEN on every request and holds no pool signing key. A web UI
// keeps its own OAuth2 either way. See "MCP without OAuth2" in the
// operator guide.
var MCPOAuth2 = config.DefineBool("HTTP_API_MCP_OAUTH2", true, config.Startup,
	"Whether MCP offers OAuth2 at all. False serves MCP by the forwarded-HTCondor-token path alone: no authorize, token or registration endpoint, no protected-resource document for /mcp, no /mcp/oauth2/* spelling, and an OAuth2 token presented to /mcp is refused. For a deployment behind a gateway that forwards a per-user IDTOKEN on every request and holds no pool signing key. A web UI keeps its own OAuth2 either way. See \"MCP without OAuth2\" in the operator guide.")

// MCPReadGroup is HTTP_API_MCP_READ_GROUP.
//
// Obsolete: superseded by HTTP_API_MCP_READ_GROUPS. An older spelling
// of HTTP_API_MCP_READ_GROUPS, honored where that is unset and named
// as superseded in the startup log.
//
// Deprecated: superseded by HTTP_API_MCP_READ_GROUPS.
var MCPReadGroup = config.DefineString("HTTP_API_MCP_READ_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_MCP_READ_GROUPS. An older spelling of HTTP_API_MCP_READ_GROUPS, honored where that is unset and named as superseded in the startup log.")

// MCPReadGroups is HTTP_API_MCP_READ_GROUPS.
//
// Groups whose members are granted the mcp:read scope, which reads the
// caller's own jobs through /mcp. Unset, with HTTP_API_MCP_READ_USERS
// unset too, the scope follows the access gate instead: whoever may
// reach /mcp may read through it. See "Authorization groups" in the
// operator guide.
var MCPReadGroups = config.DefineString("HTTP_API_MCP_READ_GROUPS", "", config.Reconfig,
	"Groups whose members are granted the mcp:read scope, which reads the caller's own jobs through /mcp. Unset, with HTTP_API_MCP_READ_USERS unset too, the scope follows the access gate instead: whoever may reach /mcp may read through it. See \"Authorization groups\" in the operator guide.")

// MCPReadOnly is HTTP_API_MCP_READ_ONLY.
//
// Serve MCP with no tool that changes anything, for every caller
// whatever their scopes. Off by default. While it is on, mcp:write is
// neither advertised nor granted. See "A read-only access point" in
// the operator guide.
var MCPReadOnly = config.DefineBool("HTTP_API_MCP_READ_ONLY", false, config.Reconfig,
	"Serve MCP with no tool that changes anything, for every caller whatever their scopes. Off by default. While it is on, mcp:write is neither advertised nor granted. See \"A read-only access point\" in the operator guide.")

// MCPReadUsers is HTTP_API_MCP_READ_USERS.
//
// Users granted the mcp:read scope, named individually rather than
// through a group. Identities are compared as for
// HTTP_API_MCP_ACCESS_USERS. See "Authorization groups" in the
// operator guide.
var MCPReadUsers = config.DefineString("HTTP_API_MCP_READ_USERS", "", config.Reconfig,
	"Users granted the mcp:read scope, named individually rather than through a group. Identities are compared as for HTTP_API_MCP_ACCESS_USERS. See \"Authorization groups\" in the operator guide.")

// MCPRedactDisabledRules is HTTP_API_MCP_REDACT_DISABLED_RULES.
//
// Masking rules to turn off, as glob patterns over rule ids separated
// by commas or whitespace.
var MCPRedactDisabledRules = config.DefineString("HTTP_API_MCP_REDACT_DISABLED_RULES", "", config.Reconfig,
	"Masking rules to turn off, as glob patterns over rule ids separated by commas or whitespace.")

// MCPRedactSecrets is HTTP_API_MCP_REDACT_SECRETS.
//
// Mask credential-shaped text in MCP tool results. On by default, and
// worth leaving on: a tool result is read by a model and then often by
// a log. See "Masking credentials in tool results" in the operator
// guide.
var MCPRedactSecrets = config.DefineBool("HTTP_API_MCP_REDACT_SECRETS", true, config.Reconfig,
	"Mask credential-shaped text in MCP tool results. On by default, and worth leaving on: a tool result is read by a model and then often by a log. See \"Masking credentials in tool results\" in the operator guide.")

// MCPSkillsDir is HTTP_API_MCP_SKILLS_DIR.
//
// Directory of site-authored Markdown skills published to agents.
// Re-read periodically and on reconfigure, so a checkout updated in
// place is noticed without either. See "Site skills" in the operator
// guide.
var MCPSkillsDir = config.DefineString("HTTP_API_MCP_SKILLS_DIR", "", config.Reconfig,
	"Directory of site-authored Markdown skills published to agents. Re-read periodically and on reconfigure, so a checkout updated in place is noticed without either. See \"Site skills\" in the operator guide.")

// MCPSkillsReloadInterval is HTTP_API_MCP_SKILLS_RELOAD_INTERVAL.
//
// How often that directory is re-read, so a checkout updated
// underneath the daemon is noticed without a reconfigure. Zero
// disables the poll and leaves reloads to condor_reconfig. The check
// is stat-only until something actually changes. A value under one
// second is raised to one second rather than honoured: it would stat
// the tree hundreds of times a minute to learn nothing.
var MCPSkillsReloadInterval = config.DefineDuration("HTTP_API_MCP_SKILLS_RELOAD_INTERVAL", time.Duration(300000000000) /* 5m */, config.Startup,
	"How often that directory is re-read, so a checkout updated underneath the daemon is noticed without a reconfigure. Zero disables the poll and leaves reloads to condor_reconfig. The check is stat-only until something actually changes. A value under one second is raised to one second rather than honoured: it would stat the tree hundreds of times a minute to learn nothing.")

// MCPSuperuserGroup is HTTP_API_MCP_SUPERUSER_GROUP.
//
// Obsolete: superseded by HTTP_API_ANYUSER_WRITE_GROUPS. Group(s)
// whose members may change any user's jobs. Honored where
// HTTP_API_ANYUSER_WRITE_GROUPS is unset, and named as superseded in
// the startup log when it is read. Read as a raw string and split
// downstream, as above.
//
// Deprecated: superseded by HTTP_API_ANYUSER_WRITE_GROUPS.
var MCPSuperuserGroup = config.DefineString("HTTP_API_MCP_SUPERUSER_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_ANYUSER_WRITE_GROUPS. Group(s) whose members may change any user's jobs. Honored where HTTP_API_ANYUSER_WRITE_GROUPS is unset, and named as superseded in the startup log when it is read. Read as a raw string and split downstream, as above.")

// MCPTokenExchangeIssuers is HTTP_API_MCP_TOKEN_EXCHANGE_ISSUERS.
//
// External issuers whose tokens this server will exchange, as a JSON
// array of objects. Each needs issuer, jwks_uri and audience; jwks_uri
// must be https, and identity_domain is optional and defaults to the
// issuer's host. Unset disables external exchange entirely. See "Token
// exchange (RFC 8693)" in the operator guide.
var MCPTokenExchangeIssuers = config.DefineString("HTTP_API_MCP_TOKEN_EXCHANGE_ISSUERS", "", config.Startup,
	"External issuers whose tokens this server will exchange, as a JSON array of objects. Each needs issuer, jwks_uri and audience; jwks_uri must be https, and identity_domain is optional and defaults to the issuer's host. Unset disables external exchange entirely. See \"Token exchange (RFC 8693)\" in the operator guide.")

// MCPTransport is HTTP_API_MCP_TRANSPORT.
//
// Which MCP transport serves /mcp: builtin or sdk. The SDK transport
// is stricter about the request -- notably it requires an Accept
// header naming both application/json and text/event-stream, which a
// spec-compliant client sends and a hand-written curl usually does
// not. An unrecognised value refuses to start rather than silently
// choosing, because which transport is serving decides what a client
// must send.
var MCPTransport = config.DefineString("HTTP_API_MCP_TRANSPORT", "", config.Startup,
	"Which MCP transport serves /mcp: builtin or sdk. The SDK transport is stricter about the request -- notably it requires an Accept header naming both application/json and text/event-stream, which a spec-compliant client sends and a hand-written curl usually does not. An unrecognised value refuses to start rather than silently choosing, because which transport is serving decides what a client must send.")

// MCPWatchMaxWait is HTTP_API_MCP_WATCH_MAX_WAIT.
//
// Cap on how long the MCP check_watches and watch_jobs tools may block
// in-call before returning. This number is advertised to the agent in
// the tool schema, so it has to be one the whole path can deliver and
// not just this server. 45 seconds is not a server limit -- the server
// will hold a request far longer -- it is what an MCP client is
// observed to wait for before abandoning the call, which returns
// nothing at all to the agent rather than a timeout it could act on.
// Set it lower where a gateway or proxy with a tighter timeout sits in
// front of this server, and higher only where the clients reaching
// this deployment are known to be configured for a longer tool
// timeout. It needs a unit, as above.
var MCPWatchMaxWait = config.DefineDuration("HTTP_API_MCP_WATCH_MAX_WAIT", time.Duration(0) /* 0s */, config.Startup,
	"Cap on how long the MCP check_watches and watch_jobs tools may block in-call before returning. This number is advertised to the agent in the tool schema, so it has to be one the whole path can deliver and not just this server. 45 seconds is not a server limit -- the server will hold a request far longer -- it is what an MCP client is observed to wait for before abandoning the call, which returns nothing at all to the agent rather than a timeout it could act on. Set it lower where a gateway or proxy with a tighter timeout sits in front of this server, and higher only where the clients reaching this deployment are known to be configured for a longer tool timeout. It needs a unit, as above.")

// MCPWriteGroup is HTTP_API_MCP_WRITE_GROUP.
//
// Obsolete: superseded by HTTP_API_MCP_WRITE_GROUPS. An older spelling
// of HTTP_API_MCP_WRITE_GROUPS, honored where that is unset and named
// as superseded in the startup log.
//
// Deprecated: superseded by HTTP_API_MCP_WRITE_GROUPS.
var MCPWriteGroup = config.DefineString("HTTP_API_MCP_WRITE_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_MCP_WRITE_GROUPS. An older spelling of HTTP_API_MCP_WRITE_GROUPS, honored where that is unset and named as superseded in the startup log.")

// MCPWriteGroups is HTTP_API_MCP_WRITE_GROUPS.
//
// Groups whose members are granted the mcp:write scope -- and
// condor:/WRITE, which mints an IDTOKEN carrying the same
// authorization, so the two follow one policy rather than offering the
// same power under two names. Unset, with HTTP_API_MCP_WRITE_USERS
// unset too, the scope follows the access gate. See "Authorization
// groups" in the operator guide.
var MCPWriteGroups = config.DefineString("HTTP_API_MCP_WRITE_GROUPS", "", config.Reconfig,
	"Groups whose members are granted the mcp:write scope -- and condor:/WRITE, which mints an IDTOKEN carrying the same authorization, so the two follow one policy rather than offering the same power under two names. Unset, with HTTP_API_MCP_WRITE_USERS unset too, the scope follows the access gate. See \"Authorization groups\" in the operator guide.")

// MCPWriteUsers is HTTP_API_MCP_WRITE_USERS.
//
// Users granted the mcp:write scope, named individually rather than
// through a group. Identities are compared as for
// HTTP_API_MCP_ACCESS_USERS. See "Authorization groups" in the
// operator guide.
var MCPWriteUsers = config.DefineString("HTTP_API_MCP_WRITE_USERS", "", config.Reconfig,
	"Users granted the mcp:write scope, named individually rather than through a group. Identities are compared as for HTTP_API_MCP_ACCESS_USERS. See \"Authorization groups\" in the operator guide.")

// MetricsPublic is HTTP_API_METRICS_PUBLIC.
//
// Remove the API-key gate on /metrics. Off by default, so Prometheus
// must present an API key carrying the metrics scope. See "Metrics and
// usage statistics" in the operator guide.
var MetricsPublic = config.DefineBool("HTTP_API_METRICS_PUBLIC", false, config.Startup,
	"Remove the API-key gate on /metrics. Off by default, so Prometheus must present an API key carrying the metrics scope. See \"Metrics and usage statistics\" in the operator guide.")

// MultiAPStale is HTTP_API_MULTI_AP_STALE.
//
// Whether a degraded access point's rows are included in or excluded
// from list reads: "include" or "exclude". Either way the access point
// is named in the response's sources.degraded, so a caller that cares
// can tell -- this decides only whether the rows it did return come
// with it. See "Multi-AP mode" in the operator guide.
var MultiAPStale = config.DefineString("HTTP_API_MULTI_AP_STALE", "", config.Startup,
	"Whether a degraded access point's rows are included in or excluded from list reads: \"include\" or \"exclude\". Either way the access point is named in the response's sources.degraded, so a caller that cares can tell -- this decides only whether the rows it did return come with it. See \"Multi-AP mode\" in the operator guide.")

// OAuth2AccessTokenLifespan is HTTP_API_OAUTH2_ACCESS_TOKEN_LIFESPAN.
//
// How long an access token this server issues as an OAuth2
// authorization server stays valid, as a Go duration. Refused the same
// way as the identity provider's when it is not a positive duration.
var OAuth2AccessTokenLifespan = config.DefineDuration("HTTP_API_OAUTH2_ACCESS_TOKEN_LIFESPAN", time.Duration(0) /* 0s */, config.Startup,
	"How long an access token this server issues as an OAuth2 authorization server stays valid, as a Go duration. Refused the same way as the identity provider's when it is not a positive duration.")

// OAuth2AuthURL is HTTP_API_OAUTH2_AUTH_URL.
//
// The provider's authorization endpoint, used when discovery is not
// configured or did not answer.
var OAuth2AuthURL = config.DefineString("HTTP_API_OAUTH2_AUTH_URL", "", config.Startup,
	"The provider's authorization endpoint, used when discovery is not configured or did not answer.")

// OAuth2ClientID is HTTP_API_OAUTH2_CLIENT_ID.
//
// The client id this server registered with that identity provider.
var OAuth2ClientID = config.DefineString("HTTP_API_OAUTH2_CLIENT_ID", "", config.Startup,
	"The client id this server registered with that identity provider.")

// OAuth2ClientSecretFile is HTTP_API_OAUTH2_CLIENT_SECRET_FILE.
//
// File holding the client secret for that registration. Read as root
// where the ordinary read is denied, since a secret staged on an
// access point is usually root-owned and this daemon has dropped
// privilege by then. An unreadable file is a warning and no secret,
// not a refusal to start. Holds or names a credential: keep it
// readable only by the account the server runs as.
var OAuth2ClientSecretFile = config.DefineString("HTTP_API_OAUTH2_CLIENT_SECRET_FILE", "", config.Startup,
	"File holding the client secret for that registration. Read as root where the ordinary read is denied, since a secret staged on an access point is usually root-owned and this daemon has dropped privilege by then. An unreadable file is a warning and no secret, not a refusal to start. Holds or names a credential: keep it readable only by the account the server runs as.")

// OAuth2DBPath is HTTP_API_OAUTH2_DB_PATH.
//
// Deprecated and ignored. The application database is
// HTTP_API_DB_PATH; the legacy oauth.db schema conflicts with the
// unified migration, so setting this is reported and has no effect.
var OAuth2DBPath = config.DefineString("HTTP_API_OAUTH2_DB_PATH", "", config.Startup,
	"Deprecated and ignored. The application database is HTTP_API_DB_PATH; the legacy oauth.db schema conflicts with the unified migration, so setting this is reported and has no effect.")

// OAuth2GroupsClaim is HTTP_API_OAUTH2_GROUPS_CLAIM.
//
// Which claim in the token carries the user's groups, for the settings
// that gate access on group membership.
var OAuth2GroupsClaim = config.DefineString("HTTP_API_OAUTH2_GROUPS_CLAIM", "groups", config.Startup,
	"Which claim in the token carries the user's groups, for the settings that gate access on group membership.")

// OAuth2IDP is HTTP_API_OAUTH2_IDP.
//
// An external identity provider to sign users in through, as the base
// URL of its OIDC discovery document. Discovery supplies the
// authorization, token and userinfo endpoints; the explicit
// HTTP_API_OAUTH2_*_URL settings are the fallback when it fails, which
// is logged as a warning rather than refused.
var OAuth2IDP = config.DefineString("HTTP_API_OAUTH2_IDP", "", config.Startup,
	"An external identity provider to sign users in through, as the base URL of its OIDC discovery document. Discovery supplies the authorization, token and userinfo endpoints; the explicit HTTP_API_OAUTH2_*_URL settings are the fallback when it fails, which is logged as a warning rather than refused.")

// OAuth2Issuer is HTTP_API_OAUTH2_ISSUER.
//
// The issuer this server names in its own OAuth2 documents. Unset, it
// is derived from the externally-visible URL, assuming https.
var OAuth2Issuer = config.DefineString("HTTP_API_OAUTH2_ISSUER", "", config.Startup,
	"The issuer this server names in its own OAuth2 documents. Unset, it is derived from the externally-visible URL, assuming https.")

// OAuth2MaxGrantLifetime is HTTP_API_OAUTH2_MAX_GRANT_LIFETIME.
//
// How long a grant may go unused before the user has to consent again.
// Measured from the grant's last use rather than from consent, so a
// client that refreshes inside the window keeps its grant
// indefinitely, which is what lets an unattended integration keep
// working; an abandoned grant still expires. What bounds a grant in
// active use is the revocation oracles, not this. See "Refresh-grant
// re-authorization" in the operator guide.
var OAuth2MaxGrantLifetime = config.DefineDuration("HTTP_API_OAUTH2_MAX_GRANT_LIFETIME", time.Duration(0) /* 0s */, config.Startup,
	"How long a grant may go unused before the user has to consent again. Measured from the grant's last use rather than from consent, so a client that refreshes inside the window keeps its grant indefinitely, which is what lets an unattended integration keep working; an abandoned grant still expires. What bounds a grant in active use is the revocation oracles, not this. See \"Refresh-grant re-authorization\" in the operator guide.")

// OAuth2RedirectURL is HTTP_API_OAUTH2_REDIRECT_URL.
//
// Where the provider sends the user back to, which has to be a
// redirect URI registered with it. Unset, it is the issuer followed by
// this server's callback path, which is the right answer whenever the
// issuer is how users reach it: /mcp/oauth2/callback on a server whose
// only surface is MCP, /oauth2/callback everywhere else. Both paths
// are served wherever MCP is on, so an authorization started before an
// upgrade still lands; but what has to be registered at the provider
// is the URI this server sends, so a build that gains the web UI needs
// /oauth2/callback added there -- or this set, to keep sending the old
// one.
var OAuth2RedirectURL = config.DefineString("HTTP_API_OAUTH2_REDIRECT_URL", "", config.Startup,
	"Where the provider sends the user back to, which has to be a redirect URI registered with it. Unset, it is the issuer followed by this server's callback path, which is the right answer whenever the issuer is how users reach it: /mcp/oauth2/callback on a server whose only surface is MCP, /oauth2/callback everywhere else. Both paths are served wherever MCP is on, so an authorization started before an upgrade still lands; but what has to be registered at the provider is the URI this server sends, so a build that gains the web UI needs /oauth2/callback added there -- or this set, to keep sending the old one.")

// OAuth2RefreshTokenLifespan is HTTP_API_OAUTH2_REFRESH_TOKEN_LIFESPAN.
//
// How long one refresh token this server issues stays valid. Every
// refresh resets it, which is why HTTP_API_OAUTH2_MAX_GRANT_LIFETIME
// exists: without a cap, a client that keeps refreshing keeps its
// grant forever. See "Refresh-grant re-authorization" in the operator
// guide.
var OAuth2RefreshTokenLifespan = config.DefineDuration("HTTP_API_OAUTH2_REFRESH_TOKEN_LIFESPAN", time.Duration(0) /* 0s */, config.Startup,
	"How long one refresh token this server issues stays valid. Every refresh resets it, which is why HTTP_API_OAUTH2_MAX_GRANT_LIFETIME exists: without a cap, a client that keeps refreshing keeps its grant forever. See \"Refresh-grant re-authorization\" in the operator guide.")

// OAuth2Requirements is HTTP_API_OAUTH2_REQUIREMENTS.
//
// Login policy as a ClassAd expression over the token's claims; a
// login proceeds only where it evaluates true. Which logins are
// matched to local accounts is HTTP_API_IDENTITY_MAP_REQUIREMENTS. It
// is parsed at startup and a malformed one stops the server, rather
// than failing at somebody's first login. See "Local identity mapping"
// in the operator guide.
var OAuth2Requirements = config.DefineString("HTTP_API_OAUTH2_REQUIREMENTS", "", config.Startup,
	"Login policy as a ClassAd expression over the token's claims; a login proceeds only where it evaluates true. Which logins are matched to local accounts is HTTP_API_IDENTITY_MAP_REQUIREMENTS. It is parsed at startup and a malformed one stops the server, rather than failing at somebody's first login. See \"Local identity mapping\" in the operator guide.")

// OAuth2RevocationOracles is HTTP_API_OAUTH2_REVOCATION_ORACLES.
//
// Which oracles are consulted to decide whether a grant is still good,
// when an authorization code or device code is exchanged for its first
// tokens and on every refresh, as a comma-separated list. The names
// this setting accepts are schedd-userrec, which honours condor_qusers
// -disable by reading the schedd's per-user record;
// schedd-userrec-strict, which is the same but treats a missing record
// as a denial rather than as no opinion; and schedd-acl, which probes
// the schedd's ALLOW_READ and ALLOW_WRITE and strips what they refuse.
// Only schedd-userrec runs by default: it costs one indexed lookup, it
// fires only on an explicit administrative decision, and it cannot
// misfire on a pool that has never used user records. The ACL probe is
// opt-in because it costs extra round trips per refresh and tells you
// nothing in a pool whose ACLs are wildcards. The literal "none"
// disables all of them, and exists because a configuration file cannot
// otherwise express "empty" as distinct from "unset"; mixing it with a
// real name honours the real one and logs the contradiction. An
// unrecognised name is logged and skipped rather than refusing to
// start, since an oracle is defence in depth and a typo should not
// stop the server serving.
var OAuth2RevocationOracles = config.DefineString("HTTP_API_OAUTH2_REVOCATION_ORACLES", "", config.Startup,
	"Which oracles are consulted to decide whether a grant is still good, when an authorization code or device code is exchanged for its first tokens and on every refresh, as a comma-separated list. The names this setting accepts are schedd-userrec, which honours condor_qusers -disable by reading the schedd's per-user record; schedd-userrec-strict, which is the same but treats a missing record as a denial rather than as no opinion; and schedd-acl, which probes the schedd's ALLOW_READ and ALLOW_WRITE and strips what they refuse. Only schedd-userrec runs by default: it costs one indexed lookup, it fires only on an explicit administrative decision, and it cannot misfire on a pool that has never used user records. The ACL probe is opt-in because it costs extra round trips per refresh and tells you nothing in a pool whose ACLs are wildcards. The literal \"none\" disables all of them, and exists because a configuration file cannot otherwise express \"empty\" as distinct from \"unset\"; mixing it with a real name honours the real one and logs the contradiction. An unrecognised name is logged and skipped rather than refusing to start, since an oracle is defence in depth and a typo should not stop the server serving.")

// OAuth2Scopes is HTTP_API_OAUTH2_SCOPES.
//
// Scopes requested at sign-in, space separated as RFC 6749 writes
// them, e.g. "openid profile email org.cilogon.userinfo". Unset uses
// the built-in defaults. Every scope has to be approved for this
// client at the provider: CILogon rejects an unapproved scope
// outright, where it used to ignore it silently, and that refusal
// fails every login. offline_access is added to whatever is set here
// unless HTTP_API_UPSTREAM_REFRESH is off; that one this server adds
// itself, so a refusal of it is absorbed rather than failing logins.
var OAuth2Scopes = config.DefineWords("HTTP_API_OAUTH2_SCOPES", nil, config.Startup,
	"Scopes requested at sign-in, space separated as RFC 6749 writes them, e.g. \"openid profile email org.cilogon.userinfo\". Unset uses the built-in defaults. Every scope has to be approved for this client at the provider: CILogon rejects an unapproved scope outright, where it used to ignore it silently, and that refusal fails every login. offline_access is added to whatever is set here unless HTTP_API_UPSTREAM_REFRESH is off; that one this server adds itself, so a refusal of it is absorbed rather than failing logins.")

// OAuth2TokenURL is HTTP_API_OAUTH2_TOKEN_URL.
//
// The provider's token endpoint, used when discovery is not configured
// or did not answer.
var OAuth2TokenURL = config.DefineString("HTTP_API_OAUTH2_TOKEN_URL", "", config.Startup,
	"The provider's token endpoint, used when discovery is not configured or did not answer.")

// OAuth2UserinfoURL is HTTP_API_OAUTH2_USERINFO_URL.
//
// The provider's userinfo endpoint, used when discovery is not
// configured or did not answer.
var OAuth2UserinfoURL = config.DefineString("HTTP_API_OAUTH2_USERINFO_URL", "", config.Startup,
	"The provider's userinfo endpoint, used when discovery is not configured or did not answer.")

// OAuth2UsernameClaim is HTTP_API_OAUTH2_USERNAME_CLAIM.
//
// Which claim names the account that owns the jobs, e.g. eppn, where
// the provider's subject is not it. Unset uses the subject. See "Local
// identity mapping" in the operator guide.
var OAuth2UsernameClaim = config.DefineString("HTTP_API_OAUTH2_USERNAME_CLAIM", "", config.Startup,
	"Which claim names the account that owns the jobs, e.g. eppn, where the provider's subject is not it. Unset uses the subject. See \"Local identity mapping\" in the operator guide.")

// OsUserMinUid is HTTP_API_OS_USER_MIN_UID.
//
// The lowest uid an OS account named for a user may have (a SCIM
// osUser, an approval's OS account), when this host knows the account
// (through SSSD, systemd-userdb or /etc/passwd): accounts below it are
// system accounts, and are refused, as are root, condor, condor_pool,
// nobody and the schedd's QUEUE_SUPER_USERS. The default refuses
// typical macOS user accounts, whose uids start at 501; lower it
// there. A value that is not a positive integer is reported and the
// default kept. See "OS accounts" in the operator guide.
var OsUserMinUid = config.DefineInt("HTTP_API_OS_USER_MIN_UID", 1000, config.Startup,
	"The lowest uid an OS account named for a user may have (a SCIM osUser, an approval's OS account), when this host knows the account (through SSSD, systemd-userdb or /etc/passwd): accounts below it are system accounts, and are refused, as are root, condor, condor_pool, nobody and the schedd's QUEUE_SUPER_USERS. The default refuses typical macOS user accounts, whose uids start at 501; lower it there. A value that is not a positive integer is reported and the default kept. See \"OS accounts\" in the operator guide.")

// OTelEndpoint is HTTP_API_OTEL_ENDPOINT.
//
// The OTLP/HTTP base URL to send traces to, e.g.
// http://otel-collector:4318; spans are posted to v1/traces under it,
// as with OTEL_EXPORTER_OTLP_ENDPOINT. Unset or empty turns tracing
// OFF: nothing is installed and requests pay nothing for it. Set,
// every HTTP request gets a server span named by its route, and a
// sampled request's trace context is passed to htcondordb on each
// dbrpc call so the database's work appears under it. A value that is
// not an http:// or https:// URL with a host refuses to start. See
// "Tracing" in the operator guide.
var OTelEndpoint = config.DefineString("HTTP_API_OTEL_ENDPOINT", "", config.Startup,
	"The OTLP/HTTP base URL to send traces to, e.g. http://otel-collector:4318; spans are posted to v1/traces under it, as with OTEL_EXPORTER_OTLP_ENDPOINT. Unset or empty turns tracing OFF: nothing is installed and requests pay nothing for it. Set, every HTTP request gets a server span named by its route, and a sampled request's trace context is passed to htcondordb on each dbrpc call so the database's work appears under it. A value that is not an http:// or https:// URL with a host refuses to start. See \"Tracing\" in the operator guide.")

// OTelSampleRatio is HTTP_API_OTEL_SAMPLE_RATIO.
//
// The fraction of requests traced when HTTP_API_OTEL_ENDPOINT is set,
// from 0 to 1. A traceparent header sent by a client does not decide
// it: the server is reachable from the internet, so an incoming trace
// is recorded as a link on a new trace rather than as its parent, and
// only this ratio chooses what is recorded. A value that is not a
// number in [0,1] refuses to start. See "Tracing" in the operator
// guide.
var OTelSampleRatio = config.DefineString("HTTP_API_OTEL_SAMPLE_RATIO", "0.1", config.Startup,
	"The fraction of requests traced when HTTP_API_OTEL_ENDPOINT is set, from 0 to 1. A traceparent header sent by a client does not decide it: the server is reachable from the internet, so an incoming trace is recorded as a link on a new trace rather than as its parent, and only this ratio chooses what is recorded. A value that is not a number in [0,1] refuses to start. See \"Tracing\" in the operator guide.")

// PingInterval is HTTP_API_PING_INTERVAL.
//
// How often the daemon pings the pool to decide what /readyz reports,
// as a duration with a unit. A bare 0 switches the ping off and is the
// one value exempt from the unit rule, since there is no ambiguity in
// zero. Switching it off is what a deployment holding no local
// HTCondor credential needs: where every request authenticates with a
// forwarded token and the daemon itself has nothing to ping with, the
// ping can only fail and drag /readyz down with it. A value with no
// unit, or one that does not parse, refuses to start rather than being
// guessed at -- 5 could be seconds or minutes.
var PingInterval = config.DefineDuration("HTTP_API_PING_INTERVAL", time.Duration(60000000000) /* 1m */, config.Startup,
	"How often the daemon pings the pool to decide what /readyz reports, as a duration with a unit. A bare 0 switches the ping off and is the one value exempt from the unit rule, since there is no ambiguity in zero. Switching it off is what a deployment holding no local HTCondor credential needs: where every request authenticates with a forwarded token and the daemon itself has nothing to ping with, the ping can only fail and drag /readyz down with it. A value with no unit, or one that does not parse, refuses to start rather than being guessed at -- 5 could be seconds or minutes.")

// PlacementdName is HTTP_API_PLACEMENTD_NAME.
//
// The placementd to use, by the Name in its collector ad or as a
// sinful string. Set it only for a placementd that serves this access
// point from another host; discovery otherwise accepts only this
// access point's own. See "Placement" in the operator guide.
var PlacementdName = config.DefineString("HTTP_API_PLACEMENTD_NAME", "", config.Startup,
	"The placementd to use, by the Name in its collector ad or as a sinful string. Set it only for a placementd that serves this access point from another host; discovery otherwise accepts only this access point's own. See \"Placement\" in the operator guide.")

// PlacementCollectorHost is HTTP_API_PLACEMENT_COLLECTOR_HOST.
//
// The COLLECTOR_HOST shown to a user alongside their token, for the
// same reason as the schedd host above. See "Placement" in the
// operator guide.
var PlacementCollectorHost = config.DefineString("HTTP_API_PLACEMENT_COLLECTOR_HOST", "", config.Startup,
	"The COLLECTOR_HOST shown to a user alongside their token, for the same reason as the schedd host above. See \"Placement\" in the operator guide.")

// PlacementDeviceClients is HTTP_API_PLACEMENT_DEVICE_CLIENTS.
//
// The client_ids the placement device flow accepts, separated by
// commas only. Set it to the empty string to accept none. The default
// keeps pdwebapp's, trailing comma included: that empty entry admits a
// client that sends no client_id at all, which is what curl does by
// default, so dropping it would turn away callers that work today. See
// "Placement" in the operator guide.
var PlacementDeviceClients = config.DefineString("HTTP_API_PLACEMENT_DEVICE_CLIENTS", "", config.Startup,
	"The client_ids the placement device flow accepts, separated by commas only. Set it to the empty string to accept none. The default keeps pdwebapp's, trailing comma included: that empty entry admits a client that sends no client_id at all, which is what curl does by default, so dropping it would turn away callers that work today. See \"Placement\" in the operator guide.")

// PlacementDisable is HTTP_API_PLACEMENT_DISABLE.
//
// Stop using the placementd, whether or not one is running: no
// placementd is looked for, the admin Placement page is not offered,
// and onboarding (onboarding sessions and access requests) runs on the
// schedd's records instead. Tokens for accounts the schedd's records
// map stay on: the placement token endpoints, the device flow's
// placement scope and htcondor:idtoken grants, each checked against
// the record. HTTP_API_IDENTITY_MAP naming placementd, or
// HTTP_API_ACCOUNT_DIRECTORY at placementd (its default), refuses to
// start with this true. A value that is not a boolean refuses to
// start. See "Placement" in the operator guide.
var PlacementDisable = config.DefineBool("HTTP_API_PLACEMENT_DISABLE", false, config.Startup,
	"Stop using the placementd, whether or not one is running: no placementd is looked for, the admin Placement page is not offered, and onboarding (onboarding sessions and access requests) runs on the schedd's records instead. Tokens for accounts the schedd's records map stay on: the placement token endpoints, the device flow's placement scope and htcondor:idtoken grants, each checked against the record. HTTP_API_IDENTITY_MAP naming placementd, or HTTP_API_ACCOUNT_DIRECTORY at placementd (its default), refuses to start with this true. A value that is not a boolean refuses to start. See \"Placement\" in the operator guide.")

// PlacementDisplayNameClaims is HTTP_API_PLACEMENT_DISPLAY_NAME_CLAIMS.
//
// The claims, in order, a placement user is greeted by. The first that
// answers wins. See "Placement" in the operator guide.
var PlacementDisplayNameClaims = config.DefineList("HTTP_API_PLACEMENT_DISPLAY_NAME_CLAIMS", nil, config.Startup,
	"The claims, in order, a placement user is greeted by. The first that answers wins. See \"Placement\" in the operator guide.")

// PlacementIdentityClaims is HTTP_API_PLACEMENT_IDENTITY_CLAIMS.
//
// The userinfo claims, in order, a session's placement identity is
// taken from. The first that answers wins. See "Placement" in the
// operator guide.
var PlacementIdentityClaims = config.DefineList("HTTP_API_PLACEMENT_IDENTITY_CLAIMS", nil, config.Startup,
	"The userinfo claims, in order, a session's placement identity is taken from. The first that answers wins. See \"Placement\" in the operator guide.")

// PlacementPrefillDomains is HTTP_API_PLACEMENT_PREFILL_DOMAINS.
//
// Identity domains where the part of an identity before its last "@"
// is the same person as that name in UID_DOMAIN. An access request
// from an identity in one of these is suggested that account, whether
// or not it exists; any other request is suggested a name no account
// has. Unset lists no domain. See "Placement" in the operator guide.
var PlacementPrefillDomains = config.DefineList("HTTP_API_PLACEMENT_PREFILL_DOMAINS", nil, config.Startup,
	"Identity domains where the part of an identity before its last \"@\" is the same person as that name in UID_DOMAIN. An access request from an identity in one of these is suggested that account, whether or not it exists; any other request is suggested a name no account has. Unset lists no domain. See \"Placement\" in the operator guide.")

// PlacementRequestRetention is HTTP_API_PLACEMENT_REQUEST_RETENTION.
//
// How long an approved, denied or withdrawn access request is kept
// before it is swept. A value without a unit refuses to start, since a
// bare number is ambiguous by a factor of sixty and this one decides
// how long a record of somebody's request survives. See "Placement" in
// the operator guide.
var PlacementRequestRetention = config.DefineDuration("HTTP_API_PLACEMENT_REQUEST_RETENTION", time.Duration(0) /* 0s */, config.Startup,
	"How long an approved, denied or withdrawn access request is kept before it is swept. A value without a unit refuses to start, since a bare number is ambiguous by a factor of sixty and this one decides how long a record of somebody's request survives. See \"Placement\" in the operator guide.")

// PlacementScheddHost is HTTP_API_PLACEMENT_SCHEDD_HOST.
//
// The SCHEDD_HOST shown to a user alongside their token, for
// ~/.condor/user_config. It is what the user will put in a config
// file, so it is separate from how this server reaches the schedd. See
// "Placement" in the operator guide.
var PlacementScheddHost = config.DefineString("HTTP_API_PLACEMENT_SCHEDD_HOST", "", config.Startup,
	"The SCHEDD_HOST shown to a user alongside their token, for ~/.condor/user_config. It is what the user will put in a config file, so it is separate from how this server reaches the schedd. See \"Placement\" in the operator guide.")

// PlacementTokenLifetime is HTTP_API_PLACEMENT_TOKEN_LIFETIME.
//
// How long a placement token this server mints itself lives: one for
// an account the schedd's owner records map (HTTP_API_IDENTITY_MAP =
// userrec). The default is placementd's own token lifetime. A token
// never outlives the account's access. Tokens the placementd issues
// keep the placementd's lifetime. See "Placement tokens for records
// accounts" in the operator guide.
var PlacementTokenLifetime = config.DefineDuration("HTTP_API_PLACEMENT_TOKEN_LIFETIME", time.Duration(86400000000000) /* 24h */, config.Startup,
	"How long a placement token this server mints itself lives: one for an account the schedd's owner records map (HTTP_API_IDENTITY_MAP = userrec). The default is placementd's own token lifetime. A token never outlives the account's access. Tokens the placementd issues keep the placementd's lifetime. See \"Placement tokens for records accounts\" in the operator guide.")

// PoolQueryExtraAttrs is HTTP_API_POOL_QUERY_EXTRA_ATTRS.
//
// Machine attributes to add to the allowlist used under "restricted".
// It is an allowlist rather than a list to strip, because a site
// advertises whatever it likes through STARTD_ATTRS and no denylist
// could be complete; an attribute nobody listed is withheld, which is
// the safe direction to be wrong in. Has no effect under the other two
// modes. See "Pool queries and other users' identities" in the
// operator guide.
var PoolQueryExtraAttrs = config.DefineList("HTTP_API_POOL_QUERY_EXTRA_ATTRS", nil, config.Startup,
	"Machine attributes to add to the allowlist used under \"restricted\". It is an allowlist rather than a list to strip, because a site advertises whatever it likes through STARTD_ATTRS and no denylist could be complete; an attribute nobody listed is withheld, which is the safe direction to be wrong in. Has no effect under the other two modes. See \"Pool queries and other users' identities\" in the operator guide.")

// PoolQueryIdentity is HTTP_API_POOL_QUERY_IDENTITY.
//
// How much of the pool a caller may read: "open", "restricted" or
// "admin". Restricted confines callers WITHOUT the cross-user read
// privilege to attributes that describe machines rather than the
// people on them; admin requires that privilege for any pool query at
// all. A value this server does not understand restricts pool queries
// to administrators until it is corrected, rather than falling back to
// open: this setting exists to withhold data, so a typo that left the
// pool readable is the one failure that matters. Refusing is noticed
// and fixed in minutes; quietly publishing identities is not noticed
// at all. See "Pool queries and other users' identities" in the
// operator guide.
var PoolQueryIdentity = config.DefineString("HTTP_API_POOL_QUERY_IDENTITY", "", config.Startup,
	"How much of the pool a caller may read: \"open\", \"restricted\" or \"admin\". Restricted confines callers WITHOUT the cross-user read privilege to attributes that describe machines rather than the people on them; admin requires that privilege for any pool query at all. A value this server does not understand restricts pool queries to administrators until it is corrected, rather than falling back to open: this setting exists to withhold data, so a typo that left the pool readable is the one failure that matters. Refusing is noticed and fixed in minutes; quietly publishing identities is not noticed at all. See \"Pool queries and other users' identities\" in the operator guide.")

// PprofListenAddr is HTTP_API_PPROF_LISTEN_ADDR.
//
// An address to serve Go's pprof profiling endpoints on, for
// diagnosing a CPU or memory problem in this daemon. Unset, the
// default, binds nothing. A reconfigure starts and stops the profiler,
// so it can be turned on without restarting the process whose memory
// is in question. There is no authentication in front of these
// endpoints: whoever reaches this address can read profiles and make
// the daemon spend CPU producing them. Bind it to loopback --
// 127.0.0.1:6060 -- and reach it through an SSH tunnel. A non-loopback
// address is bound as asked and logged as a warning. An address that
// cannot be bound stops the daemon at startup, and is logged as an
// error on a reconfigure. See "Collecting a profile" in the operator
// guide.
var PprofListenAddr = config.DefineString("HTTP_API_PPROF_LISTEN_ADDR", "", config.Reconfig,
	"An address to serve Go's pprof profiling endpoints on, for diagnosing a CPU or memory problem in this daemon. Unset, the default, binds nothing. A reconfigure starts and stops the profiler, so it can be turned on without restarting the process whose memory is in question. There is no authentication in front of these endpoints: whoever reaches this address can read profiles and make the daemon spend CPU producing them. Bind it to loopback -- 127.0.0.1:6060 -- and reach it through an SSH tunnel. A non-loopback address is bound as asked and logged as a warning. An address that cannot be bound stops the daemon at startup, and is logged as an error on a reconfigure. See \"Collecting a profile\" in the operator guide.")

// ProjectLeadsFile is HTTP_API_PROJECT_LEADS_FILE.
//
// A file naming each project's leads. Re-read when it changes and on a
// reconfigure, since editing it is the usual reason to send one. See
// "Project leads" in the operator guide.
var ProjectLeadsFile = config.DefineString("HTTP_API_PROJECT_LEADS_FILE", "", config.Reconfig,
	"A file naming each project's leads. Re-read when it changes and on a reconfigure, since editing it is the usual reason to send one. See \"Project leads\" in the operator guide.")

// ProjectLeadsGroup is HTTP_API_PROJECT_LEADS_GROUP.
//
// A group-name pattern containing {project}, such as
// "{project}-leads": members of the group it names for a project lead
// that project. A pattern rather than a list, which is why it is one
// setting and not a groups-and-users pair. See "Project leads" in the
// operator guide.
var ProjectLeadsGroup = config.DefineString("HTTP_API_PROJECT_LEADS_GROUP", "", config.Reconfig,
	"A group-name pattern containing {project}, such as \"{project}-leads\": members of the group it names for a project lead that project. A pattern rather than a list, which is why it is one setting and not a groups-and-users pair. See \"Project leads\" in the operator guide.")

// ProjectMemberMaxDuration is HTTP_API_PROJECT_MEMBER_MAX_DURATION.
//
// How far ahead a project lead may set a member's expiry, on the
// project pages and when approving a join request. Administrators may
// set any expiry, or none. A value without a unit refuses to start.
// See "Projects" in the operator guide.
var ProjectMemberMaxDuration = config.DefineDuration("HTTP_API_PROJECT_MEMBER_MAX_DURATION", time.Duration(0) /* 0s */, config.Startup,
	"How far ahead a project lead may set a member's expiry, on the project pages and when approving a join request. Administrators may set any expiry, or none. A value without a unit refuses to start. See \"Projects\" in the operator guide.")

// ProvisionalDefaultDuration is HTTP_API_PROVISIONAL_DEFAULT_DURATION.
//
// How long provisional access lasts from approval when no expiry is
// given. Longer than HTTP_API_PROVISIONAL_MAX_DURATION refuses to
// start. See "Provisional access" in the operator guide.
var ProvisionalDefaultDuration = config.DefineDuration("HTTP_API_PROVISIONAL_DEFAULT_DURATION", time.Duration(2592000000000000) /* 720h */, config.Startup,
	"How long provisional access lasts from approval when no expiry is given. Longer than HTTP_API_PROVISIONAL_MAX_DURATION refuses to start. See \"Provisional access\" in the operator guide.")

// ProvisionalGroup is HTTP_API_PROVISIONAL_GROUP.
//
// The database access group an access approval grants, with a required
// expiry. It must be in the access: namespace. It admits somebody to
// the web interface only when HTTP_API_WEBUI_ACCESS_GROUPS (or
// HTTP_API_MCP_ACCESS_GROUPS) lists it, and only with db in
// HTTP_API_GROUP_SOURCE. A name outside access: refuses to start. See
// "Provisional access" in the operator guide.
var ProvisionalGroup = config.DefineString("HTTP_API_PROVISIONAL_GROUP", "access:provisional", config.Startup,
	"The database access group an access approval grants, with a required expiry. It must be in the access: namespace. It admits somebody to the web interface only when HTTP_API_WEBUI_ACCESS_GROUPS (or HTTP_API_MCP_ACCESS_GROUPS) lists it, and only with db in HTTP_API_GROUP_SOURCE. A name outside access: refuses to start. See \"Provisional access\" in the operator guide.")

// ProvisionalMaxDuration is HTTP_API_PROVISIONAL_MAX_DURATION.
//
// How far ahead provisional access may be set, at any time: a grant or
// extension past it is refused. See "Provisional access" in the
// operator guide.
var ProvisionalMaxDuration = config.DefineDuration("HTTP_API_PROVISIONAL_MAX_DURATION", time.Duration(7776000000000000) /* 2160h */, config.Startup,
	"How far ahead provisional access may be set, at any time: a grant or extension past it is refused. See \"Provisional access\" in the operator guide.")

// ReadTimeout is HTTP_API_READ_TIMEOUT.
//
// How long a request may take to arrive in full, as a Go duration. A
// value that cannot be parsed is logged and the default applies.
var ReadTimeout = config.DefineDuration("HTTP_API_READ_TIMEOUT", time.Duration(30000000000) /* 30s */, config.Startup,
	"How long a request may take to arrive in full, as a Go duration. A value that cannot be parsed is logged and the default applies.")

// RequiredCredentials is HTTP_API_REQUIRED_CREDENTIALS.
//
// OAuth service credentials that must exist before a job may be
// submitted, separated by commas or whitespace. Some access points
// hold every job submitted without them, whatever the job actually
// uses. Each submit path checks the caller's credentials first and
// stores a placeholder for any that is missing, so somebody using the
// web UI does not get a held job for a reason unrelated to what they
// asked for; a real credential obtained later through the OAuth flow
// replaces the placeholder. Presence is cached per user for five
// minutes. Best effort: if the credd is unavailable or refuses, the
// submit still proceeds and the reason is logged. Unset requires
// nothing.
var RequiredCredentials = config.DefineString("HTTP_API_REQUIRED_CREDENTIALS", "", config.Startup,
	"OAuth service credentials that must exist before a job may be submitted, separated by commas or whitespace. Some access points hold every job submitted without them, whatever the job actually uses. Each submit path checks the caller's credentials first and stores a placeholder for any that is missing, so somebody using the web UI does not get a held job for a reason unrelated to what they asked for; a real credential obtained later through the OAuth flow replaces the placeholder. Presence is cached per user for five minutes. Best effort: if the credd is unavailable or refuses, the submit still proceeds and the reason is logged. Unset requires nothing.")

// Reservations is HTTP_API_RESERVATIONS.
//
// Run the reservations subsystem: the admin API, the admin page and
// the controller. Off by default. With it off the endpoints answer 503
// naming this setting and the admin page is not offered at all. A
// value that is not a boolean refuses to start rather than being read
// as off -- the two ways to misread it are "offered" and "not
// offered", and a daemon that guesses should not come up.
var Reservations = config.DefineBool("HTTP_API_RESERVATIONS", false, config.Startup,
	"Run the reservations subsystem: the admin API, the admin page and the controller. Off by default. With it off the endpoints answer 503 naming this setting and the admin page is not offered at all. A value that is not a boolean refuses to start rather than being read as off -- the two ways to misread it are \"offered\" and \"not offered\", and a daemon that guesses should not come up.")

// ReservationClaims is HTTP_API_RESERVATION_CLAIMS.
//
// Hold always-on reservations as persistent claims (OCUs) on this
// access point's schedd, instead of by pushing machine attributes. Off
// by default and separate from HTTP_API_RESERVATIONS, because it
// changes where a running reservation's capacity comes from and needs
// the schedd to accept the request: this access point has to be a
// queue super user there, or be named in OCU_SUPER_USERS. Scheduled
// reservations are unaffected. Refuses to start on a non-boolean, as
// above.
var ReservationClaims = config.DefineBool("HTTP_API_RESERVATION_CLAIMS", false, config.Startup,
	"Hold always-on reservations as persistent claims (OCUs) on this access point's schedd, instead of by pushing machine attributes. Off by default and separate from HTTP_API_RESERVATIONS, because it changes where a running reservation's capacity comes from and needs the schedd to accept the request: this access point has to be a queue super user there, or be named in OCU_SUPER_USERS. Scheduled reservations are unaffected. Refuses to start on a non-boolean, as above.")

// ReservationEPConstraint is HTTP_API_RESERVATION_EP_CONSTRAINT.
//
// ClassAd expression over the slot ad limiting which execute points
// reservations may draw seats from. Empty means every startd the
// collector reports, which is rarely what a site wants: a class should
// take the teaching nodes rather than whatever the collector happens
// to hold.
var ReservationEPConstraint = config.DefineString("HTTP_API_RESERVATION_EP_CONSTRAINT", "", config.Startup,
	"ClassAd expression over the slot ad limiting which execute points reservations may draw seats from. Empty means every startd the collector reports, which is rarely what a site wants: a class should take the teaching nodes rather than whatever the collector happens to hold.")

// ReservationStampBudget is HTTP_API_RESERVATION_STAMP_BUDGET.
//
// How many cluster ads one stamping pass writes. The write is per
// cluster rather than per job, so the default covers an idle queue far
// larger than most access points have; this exists for a queue that is
// pathological rather than merely large. A value that is not a
// non-negative whole number refuses to start.
var ReservationStampBudget = config.DefineInt("HTTP_API_RESERVATION_STAMP_BUDGET", 0, config.Startup,
	"How many cluster ads one stamping pass writes. The write is per cluster rather than per job, so the default covers an idle queue far larger than most access points have; this exists for a queue that is pathological rather than merely large. A value that is not a non-negative whole number refuses to start.")

// RESTStats is HTTP_API_REST_STATS.
//
// Count REST API requests. On by default; false turns off the REST
// counting while leaving the MCP counting alone. See "REST API
// requests" in the operator guide.
var RESTStats = config.DefineBool("HTTP_API_REST_STATS", true, config.Startup,
	"Count REST API requests. On by default; false turns off the REST counting while leaving the MCP counting alone. See \"REST API requests\" in the operator guide.")

// RuntimeEstimateBackfill is HTTP_API_RUNTIME_ESTIMATE_BACKFILL.
//
// How much job history runtime estimates read at startup, and how long
// a group of similar jobs is remembered without a new completion. At
// most 500,000 of the newest records are read however far back this
// reaches; the log says when that cap is hit. A malformed value
// refuses to start, as above. See "Runtime estimates" in the operator
// guide.
var RuntimeEstimateBackfill = config.DefineDuration("HTTP_API_RUNTIME_ESTIMATE_BACKFILL", time.Duration(0) /* 0s */, config.Startup,
	"How much job history runtime estimates read at startup, and how long a group of similar jobs is remembered without a new completion. At most 500,000 of the newest records are read however far back this reaches; the log says when that cap is hit. A malformed value refuses to start, as above. See \"Runtime estimates\" in the operator guide.")

// RuntimeEstimateInterval is HTTP_API_RUNTIME_ESTIMATE_INTERVAL.
//
// How often runtime estimates read newly completed jobs from the
// htcondordb mirror. A literal 0 turns runtime estimates off entirely,
// and is the one value exempt from the unit rule since there is no
// ambiguity in zero; anything else malformed refuses to start, as
// HTTP_API_PING_INTERVAL does. WITHOUT A MIRROR THEY ARE OFF whatever
// this says, so setting it on a deployment that has none changes
// nothing. See "Runtime estimates" in the operator guide.
var RuntimeEstimateInterval = config.DefineDuration("HTTP_API_RUNTIME_ESTIMATE_INTERVAL", time.Duration(0) /* 0s */, config.Startup,
	"How often runtime estimates read newly completed jobs from the htcondordb mirror. A literal 0 turns runtime estimates off entirely, and is the one value exempt from the unit rule since there is no ambiguity in zero; anything else malformed refuses to start, as HTTP_API_PING_INTERVAL does. WITHOUT A MIRROR THEY ARE OFF whatever this says, so setting it on a deployment that has none changes nothing. See \"Runtime estimates\" in the operator guide.")

// SandboxCacheDir is HTTP_API_SANDBOX_CACHE_DIR.
//
// Where the +jobs file service keeps sandbox output it has already
// fetched. Unset means no cache and every read fetches the sandbox
// again. It has to be real local storage with room for the budget
// below: on tmpfs the cache is memory the kernel cannot reclaim. Its
// contents are discarded at every start and may be deleted by hand
// while the server runs.
var SandboxCacheDir = config.DefineString("HTTP_API_SANDBOX_CACHE_DIR", "", config.Startup,
	"Where the +jobs file service keeps sandbox output it has already fetched. Unset means no cache and every read fetches the sandbox again. It has to be real local storage with room for the budget below: on tmpfs the cache is memory the kernel cannot reclaim. Its contents are discarded at every start and may be deleted by hand while the server runs.")

// SandboxCacheMB is HTTP_API_SANDBOX_CACHE_MB.
//
// That cache's budget in MiB. A negative number disables the cache. A
// value that is not a whole number refuses to start.
var SandboxCacheMB = config.DefineInt("HTTP_API_SANDBOX_CACHE_MB", 0, config.Startup,
	"That cache's budget in MiB. A negative number disables the cache. A value that is not a whole number refuses to start.")

// SandboxMaxGB is HTTP_API_SANDBOX_MAX_GB.
//
// The largest job sandbox the +jobs file service will serve, in GiB. A
// negative number means no limit. Refused the same way as above when
// it is not a whole number.
var SandboxMaxGB = config.DefineInt("HTTP_API_SANDBOX_MAX_GB", 0, config.Startup,
	"The largest job sandbox the +jobs file service will serve, in GiB. A negative number means no limit. Refused the same way as above when it is not a whole number.")

// ScheddAdminIdentity is HTTP_API_SCHEDD_ADMIN_IDENTITY.
//
// The identity this server presents to its schedd when it reads or
// writes user and project records and when it reads the access point's
// configuration (QUEUE_SUPER_USERS, AP_GENERIC_OS_USERS), in a token
// it mints with HTTP_API_SIGNING_KEY limited to READ and
// ADMINISTRATOR. The schedd must grant it both: ADMINISTRATOR for
// ENABLE_USERREC, EDIT_USERREC and DISABLE_USERREC. A name with no
// domain gets UID_DOMAIN. Without a signing key and TRUST_DOMAIN,
// these calls use the daemon's own credential instead. See "Accounts
// on the schedd's records" in the operator guide.
var ScheddAdminIdentity = config.DefineString("HTTP_API_SCHEDD_ADMIN_IDENTITY", "", config.Startup,
	"The identity this server presents to its schedd when it reads or writes user and project records and when it reads the access point's configuration (QUEUE_SUPER_USERS, AP_GENERIC_OS_USERS), in a token it mints with HTTP_API_SIGNING_KEY limited to READ and ADMINISTRATOR. The schedd must grant it both: ADMINISTRATOR for ENABLE_USERREC, EDIT_USERREC and DISABLE_USERREC. A name with no domain gets UID_DOMAIN. Without a signing key and TRUST_DOMAIN, these calls use the daemon's own credential instead. See \"Accounts on the schedd's records\" in the operator guide.")

// ScheddConstraint is HTTP_API_SCHEDD_CONSTRAINT.
//
// A ScheddAd constraint selecting the access points this server
// serves. Setting it IS what turns multi-AP mode on, so naming a
// single schedd as well is a contradiction and is refused rather than
// resolved in either direction. See "Multi-AP mode" in the operator
// guide.
var ScheddConstraint = config.DefineString("HTTP_API_SCHEDD_CONSTRAINT", "", config.Startup,
	"A ScheddAd constraint selecting the access points this server serves. Setting it IS what turns multi-AP mode on, so naming a single schedd as well is a contradiction and is refused rather than resolved in either direction. See \"Multi-AP mode\" in the operator guide.")

// ScimAPIKeyMaxLifetime is HTTP_API_SCIM_API_KEY_MAX_LIFETIME.
//
// The longest an API key carrying scim:read or scim:write may live. A
// key with one of those scopes must have an expiry, at most this far
// after it is minted.
var ScimAPIKeyMaxLifetime = config.DefineDuration("HTTP_API_SCIM_API_KEY_MAX_LIFETIME", time.Duration(7776000000000000) /* 2160h */, config.Startup,
	"The longest an API key carrying scim:read or scim:write may live. A key with one of those scopes must have an expiry, at most this far after it is minted.")

// ScimEnable is HTTP_API_SCIM_ENABLE.
//
// Serve SCIM 2.0 at /scim/v2/: Users are the schedd's owner records,
// Groups the placementd's projects. Callers need an administrator's
// API key or OAuth2 token holding scim:read or scim:write. See "SCIM"
// in the operator guide.
var ScimEnable = config.DefineBool("HTTP_API_SCIM_ENABLE", false, config.Startup,
	"Serve SCIM 2.0 at /scim/v2/: Users are the schedd's owner records, Groups the placementd's projects. Callers need an administrator's API key or OAuth2 token holding scim:read or scim:write. See \"SCIM\" in the operator guide.")

// ScimGroups is HTTP_API_SCIM_GROUPS.
//
// Serve SCIM Groups: auto serves them when a placementd at API version
// 2 is available; false never does.
var ScimGroups = config.DefineString("HTTP_API_SCIM_GROUPS", "auto", config.Startup,
	"Serve SCIM Groups: auto serves them when a placementd at API version 2 is available; false never does.")

// ScimMaxResults is HTTP_API_SCIM_MAX_RESULTS.
//
// The largest page a SCIM list returns, advertised as maxResults. A
// list that matches more without paging answers 400 tooMany.
var ScimMaxResults = config.DefineInt("HTTP_API_SCIM_MAX_RESULTS", 200, config.Startup,
	"The largest page a SCIM list returns, advertised as maxResults. A list that matches more without paging answers 400 tooMany.")

// ScimMirror is HTTP_API_SCIM_MIRROR.
//
// Read SCIM Users and project records from the htcondordb mirror when
// it is fresh: auto uses the mirror HTTP_API_DBMIRROR_* finds; false
// always reads the schedd, and the constraint extension then answers
// 503.
var ScimMirror = config.DefineString("HTTP_API_SCIM_MIRROR", "auto", config.Startup,
	"Read SCIM Users and project records from the htcondordb mirror when it is fresh: auto uses the mirror HTTP_API_DBMIRROR_* finds; false always reads the schedd, and the constraint extension then answers 503.")

// ScimMirrorMaxStaleness is HTTP_API_SCIM_MIRROR_MAX_STALENESS.
//
// How far behind the htcondordb mirror may be and still serve a SCIM
// read: its job queue lag, plus how long its heartbeat has stood
// still, plus one heartbeat interval.
var ScimMirrorMaxStaleness = config.DefineDuration("HTTP_API_SCIM_MIRROR_MAX_STALENESS", time.Duration(30000000000) /* 30s */, config.Startup,
	"How far behind the htcondordb mirror may be and still serve a SCIM read: its job queue lag, plus how long its heartbeat has stood still, plus one heartbeat interval.")

// ScimProtectedUsers is HTTP_API_SCIM_PROTECTED_USERS.
//
// Accounts SCIM refuses to create, enable, disable or delete, as shell
// patterns over the account name or the name with its domain, beyond
// root, condor, QUEUE_SUPER_USERS and this server's service subjects.
var ScimProtectedUsers = config.DefineList("HTTP_API_SCIM_PROTECTED_USERS", nil, config.Startup,
	"Accounts SCIM refuses to create, enable, disable or delete, as shell patterns over the account name or the name with its domain, beyond root, condor, QUEUE_SUPER_USERS and this server's service subjects.")

// ScimUidDomain is HTTP_API_SCIM_UID_DOMAIN.
//
// The domain stripped from a record's User to make a SCIM userName.
// Records in other domains are not served.
var ScimUidDomain = config.DefineString("HTTP_API_SCIM_UID_DOMAIN", "", config.Startup,
	"The domain stripped from a record's User to make a SCIM userName. Records in other domains are not served.")

// ServiceKeyMaxLifetime is HTTP_API_SERVICE_KEY_MAX_LIFETIME.
//
// The furthest out a service key carrying an entitlement may set its
// expires_at. A request for longer is refused rather than quietly
// shortened, so whoever asked finds out. See "Service keys and
// entitlements" in the operator guide.
var ServiceKeyMaxLifetime = config.DefineDuration("HTTP_API_SERVICE_KEY_MAX_LIFETIME", time.Duration(0) /* 0s */, config.Startup,
	"The furthest out a service key carrying an entitlement may set its expires_at. A request for longer is refused rather than quietly shortened, so whoever asked finds out. See \"Service keys and entitlements\" in the operator guide.")

// SessionIdleTimeout is HTTP_API_SESSION_IDLE_TIMEOUT.
//
// How long a web interface sign-in lasts without a request. Requests
// extend it, at most once an hour, after re-checking the user's
// access; a user no longer admitted is signed out.
// HTTP_API_SESSION_MAX_LIFETIME bounds it however it is used. See
// "Browser sessions" in the operator guide.
var SessionIdleTimeout = config.DefineDuration("HTTP_API_SESSION_IDLE_TIMEOUT", time.Duration(0) /* 0s */, config.Startup,
	"How long a web interface sign-in lasts without a request. Requests extend it, at most once an hour, after re-checking the user's access; a user no longer admitted is signed out. HTTP_API_SESSION_MAX_LIFETIME bounds it however it is used. See \"Browser sessions\" in the operator guide.")

// SessionMaxLifetime is HTTP_API_SESSION_MAX_LIFETIME.
//
// How long a web interface sign-in may last from sign-in, however it
// is used. After it the user signs in again through the identity
// provider. See "Browser sessions" in the operator guide.
var SessionMaxLifetime = config.DefineDuration("HTTP_API_SESSION_MAX_LIFETIME", time.Duration(0) /* 0s */, config.Startup,
	"How long a web interface sign-in may last from sign-in, however it is used. After it the user signs in again through the identity provider. See \"Browser sessions\" in the operator guide.")

// SharedPort is HTTP_API_SHARED_PORT.
//
// Open an inbound HTCondor port, as a port or host:port, so this
// server can be reached by execute nodes behind a Condor Connection
// Broker. Off by default. With it set, relaying through the broker
// becomes the fallback rather than the first choice. See "Reaching
// jobs behind CCB" in the operator guide.
var SharedPort = config.DefineString("HTTP_API_SHARED_PORT", "", config.Startup,
	"Open an inbound HTCondor port, as a port or host:port, so this server can be reached by execute nodes behind a Condor Connection Broker. Off by default. With it set, relaying through the broker becomes the fallback rather than the first choice. See \"Reaching jobs behind CCB\" in the operator guide.")

// SharedPortAddress is HTTP_API_SHARED_PORT_ADDRESS.
//
// The host or host:port execute nodes should dial to reach that port,
// for when it differs from what this process binds -- behind NAT, a
// container port map, or a Kubernetes Service. Unset uses
// TCP_FORWARDING_HOST, else FULL_HOSTNAME, paired with the listen
// port. See "Reaching jobs behind CCB" in the operator guide.
var SharedPortAddress = config.DefineString("HTTP_API_SHARED_PORT_ADDRESS", "", config.Startup,
	"The host or host:port execute nodes should dial to reach that port, for when it differs from what this process binds -- behind NAT, a container port map, or a Kubernetes Service. Unset uses TCP_FORWARDING_HOST, else FULL_HOSTNAME, paired with the listen port. See \"Reaching jobs behind CCB\" in the operator guide.")

// SigningKey is HTTP_API_SIGNING_KEY.
//
// The pool signing key this server mints per-request tokens with. It
// is the pool's own key, so the default is the one HTCondor already
// names; set this only where the server reads a different copy of it.
// See "Sealed secrets" in the operator guide.
var SigningKey = config.DefineString("HTTP_API_SIGNING_KEY", "", config.Startup,
	"The pool signing key this server mints per-request tokens with. It is the pool's own key, so the default is the one HTCondor already names; set this only where the server reads a different copy of it. See \"Sealed secrets\" in the operator guide.")

// SiteAgent is HTTP_API_SITE_AGENT.
//
// Let users enroll site agents: a program run on a cluster's login
// node that connects back to this server and does work there for its
// user. Off by default. With it off the agent and cluster endpoints
// answer 503 naming this setting. A value that is not a boolean
// refuses to start. See "Site agents" in the operator guide.
var SiteAgent = config.DefineBool("HTTP_API_SITE_AGENT", false, config.Startup,
	"Let users enroll site agents: a program run on a cluster's login node that connects back to this server and does work there for its user. Off by default. With it off the agent and cluster endpoints answer 503 naming this setting. A value that is not a boolean refuses to start. See \"Site agents\" in the operator guide.")

// SiteAgentCacheLimit is HTTP_API_SITE_AGENT_CACHE_LIMIT.
//
// The most disk each agent's input cache may use on its cluster,
// written as a byte count or a size -- 500M, 2G -- in powers of 1024.
// It can only lower an agent's own limit, never raise it. See "Site
// agents" in the operator guide.
var SiteAgentCacheLimit = config.DefineBytes("HTTP_API_SITE_AGENT_CACHE_LIMIT", 0 /* 0 */, config.Startup,
	"The most disk each agent's input cache may use on its cluster, written as a byte count or a size -- 500M, 2G -- in powers of 1024. It can only lower an agent's own limit, never raise it. See \"Site agents\" in the operator guide.")

// SiteAgentDir is HTTP_API_SITE_AGENT_DIR.
//
// A directory of agent builds, htcondor-site-agent-<os>-<arch>, as the
// release ships them. A build found here is served before one compiled
// into this server. See "Site agents" in the operator guide.
var SiteAgentDir = config.DefineString("HTTP_API_SITE_AGENT_DIR", "", config.Startup,
	"A directory of agent builds, htcondor-site-agent-<os>-<arch>, as the release ships them. A build found here is served before one compiled into this server. See \"Site agents\" in the operator guide.")

// SiteAgentGroups is HTTP_API_SITE_AGENT_GROUPS.
//
// Group(s) whose members may enroll site agents. Comma-separated, or a
// JSON array to spell a group name containing a comma; "*" is every
// signed-in user. Unset means nobody, as for a connector's or a site
// app's GROUPS. See "Site agents" in the operator guide.
var SiteAgentGroups = config.DefineString("HTTP_API_SITE_AGENT_GROUPS", "", config.Startup,
	"Group(s) whose members may enroll site agents. Comma-separated, or a JSON array to spell a group name containing a comma; \"*\" is every signed-in user. Unset means nobody, as for a connector's or a site app's GROUPS. See \"Site agents\" in the operator guide.")

// SiteAgentHoldAfter is HTTP_API_SITE_AGENT_HOLD_AFTER.
//
// How long a cluster's agent may be silent before its remote jobs are
// held. The hold reason says when the agent was last seen and how to
// start it again; a job submitted to such a cluster waits this long
// for the agent, then is held too. An agent that comes back lifts
// these holds, and releasing a job puts it back as it was. See "Site
// agents" in the operator guide.
var SiteAgentHoldAfter = config.DefineDuration("HTTP_API_SITE_AGENT_HOLD_AFTER", time.Duration(86400000000000) /* 24h */, config.Startup,
	"How long a cluster's agent may be silent before its remote jobs are held. The hold reason says when the agent was last seen and how to start it again; a job submitted to such a cluster waits this long for the agent, then is held too. An agent that comes back lifts these holds, and releasing a job puts it back as it was. See \"Site agents\" in the operator guide.")

// SiteAgentLease is HTTP_API_SITE_AGENT_LEASE.
//
// How long an agent's session holds its cluster without renewing. One
// agent serves a cluster at a time; another that connects while the
// lease holds is turned away, and takes over once it lapses. See "Site
// agents" in the operator guide.
var SiteAgentLease = config.DefineDuration("HTTP_API_SITE_AGENT_LEASE", time.Duration(90000000000) /* 90s */, config.Startup,
	"How long an agent's session holds its cluster without renewing. One agent serves a cluster at a time; another that connects while the lease holds is turned away, and takes over once it lapses. See \"Site agents\" in the operator guide.")

// SiteAgentMaxActiveJobs is HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS.
//
// How many remote jobs one user may have that have not ended and been
// cleaned up, across all of their clusters. Creating one past this is
// refused with 429. See "Site agents" in the operator guide.
var SiteAgentMaxActiveJobs = config.DefineInt("HTTP_API_SITE_AGENT_MAX_ACTIVE_JOBS", 10000, config.Startup,
	"How many remote jobs one user may have that have not ended and been cleaned up, across all of their clusters. Creating one past this is refused with 429. See \"Site agents\" in the operator guide.")

// SiteAgentMaxClusters is HTTP_API_SITE_AGENT_MAX_CLUSTERS.
//
// How many clusters this server holds in all. See "Site agents" in the
// operator guide.
var SiteAgentMaxClusters = config.DefineInt("HTTP_API_SITE_AGENT_MAX_CLUSTERS", 5000, config.Startup,
	"How many clusters this server holds in all. See \"Site agents\" in the operator guide.")

// SiteAgentMaxClustersPerUser is HTTP_API_SITE_AGENT_MAX_CLUSTERS_PER_USER.
//
// How many clusters one user may have. Approving an enrollment past
// this is refused. See "Site agents" in the operator guide.
var SiteAgentMaxClustersPerUser = config.DefineInt("HTTP_API_SITE_AGENT_MAX_CLUSTERS_PER_USER", 50, config.Startup,
	"How many clusters one user may have. Approving an enrollment past this is refused. See \"Site agents\" in the operator guide.")

// SiteAgentMaxInputBytes is HTTP_API_SITE_AGENT_MAX_INPUT_BYTES.
//
// The largest input file this server relays to a site agent. Creating
// a remote job that lists a bigger one is refused with 413. Written as
// a byte count or a size -- 500M, 2G -- in powers of 1024. The server
// streams files and stores none of them, so this bounds how long one
// transfer holds a connection, not disk. See "Site agents" in the
// operator guide.
var SiteAgentMaxInputBytes = config.DefineBytes("HTTP_API_SITE_AGENT_MAX_INPUT_BYTES", 1073741824 /* 1G */, config.Startup,
	"The largest input file this server relays to a site agent. Creating a remote job that lists a bigger one is refused with 413. Written as a byte count or a size -- 500M, 2G -- in powers of 1024. The server streams files and stores none of them, so this bounds how long one transfer holds a connection, not disk. See \"Site agents\" in the operator guide.")

// SiteAgentMaxPendingEnrollments is HTTP_API_SITE_AGENT_MAX_PENDING_ENROLLMENTS.
//
// How many enrollments may wait for approval at once, across all
// users. A new one past this is refused with 429; anyone can start an
// enrollment, so this bounds what an anonymous caller can make the
// server hold. See "Site agents" in the operator guide.
var SiteAgentMaxPendingEnrollments = config.DefineInt("HTTP_API_SITE_AGENT_MAX_PENDING_ENROLLMENTS", 500, config.Startup,
	"How many enrollments may wait for approval at once, across all users. A new one past this is refused with 429; anyone can start an enrollment, so this bounds what an anonymous caller can make the server hold. See \"Site agents\" in the operator guide.")

// SiteAgentMaxPendingTasks is HTTP_API_SITE_AGENT_MAX_PENDING_TASKS.
//
// How many tasks may wait for one cluster's agent. Queuing past this
// is refused with 429. See "Site agents" in the operator guide.
var SiteAgentMaxPendingTasks = config.DefineInt("HTTP_API_SITE_AGENT_MAX_PENDING_TASKS", 1000, config.Startup,
	"How many tasks may wait for one cluster's agent. Queuing past this is refused with 429. See \"Site agents\" in the operator guide.")

// SiteAgentMaxTransfers is HTTP_API_SITE_AGENT_MAX_TRANSFERS.
//
// How many remote-job file transfers this server relays at once,
// across all users. See "Site agents" in the operator guide.
var SiteAgentMaxTransfers = config.DefineInt("HTTP_API_SITE_AGENT_MAX_TRANSFERS", 512, config.Startup,
	"How many remote-job file transfers this server relays at once, across all users. See \"Site agents\" in the operator guide.")

// SiteAgentMaxTransfersPerUser is HTTP_API_SITE_AGENT_MAX_TRANSFERS_PER_USER.
//
// How many file transfers one user's remote jobs may have under way at
// once, inputs and outputs together. A transfer past this is refused
// with 429 and asked for again. See "Site agents" in the operator
// guide.
var SiteAgentMaxTransfersPerUser = config.DefineInt("HTTP_API_SITE_AGENT_MAX_TRANSFERS_PER_USER", 16, config.Startup,
	"How many file transfers one user's remote jobs may have under way at once, inputs and outputs together. A transfer past this is refused with 429 and asked for again. See \"Site agents\" in the operator guide.")

// SiteAgentMinVersion is HTTP_API_SITE_AGENT_MIN_VERSION.
//
// The oldest agent version this server accepts. An older agent is told
// to update itself before it is given work. See "Site agents" in the
// operator guide.
var SiteAgentMinVersion = config.DefineString("HTTP_API_SITE_AGENT_MIN_VERSION", "", config.Startup,
	"The oldest agent version this server accepts. An older agent is told to update itself before it is given work. See \"Site agents\" in the operator guide.")

// SiteAppsDir is HTTP_API_SITE_APPS_DIR.
//
// A directory of <id>.zip bundles, each with an <id>.yaml policy file
// beside it naming the groups that may see it. See "Site apps" in the
// operator guide.
var SiteAppsDir = config.DefineString("HTTP_API_SITE_APPS_DIR", "", config.Startup,
	"A directory of <id>.zip bundles, each with an <id>.yaml policy file beside it naming the groups that may see it. See \"Site apps\" in the operator guide.")

// SiteAppsGitHub is HTTP_API_SITE_APPS_GITHUB.
//
// Whether a bundle may be fetched from a GitHub release instead of
// attached. On by default: it publishes nothing the upload grant above
// does not already allow, and it is only consulted where that grant is
// on -- with HTTP_API_SITE_APPS_UPLOAD false there is no publishing of
// either kind and this says nothing. The reason to turn it off while
// uploads stay on is an access point with no egress, where the
// alternative is a button that only ever times out. See "Site apps" in
// the operator guide.
var SiteAppsGitHub = config.DefineBool("HTTP_API_SITE_APPS_GITHUB", true, config.Startup,
	"Whether a bundle may be fetched from a GitHub release instead of attached. On by default: it publishes nothing the upload grant above does not already allow, and it is only consulted where that grant is on -- with HTTP_API_SITE_APPS_UPLOAD false there is no publishing of either kind and this says nothing. The reason to turn it off while uploads stay on is an access point with no egress, where the alternative is a button that only ever times out. See \"Site apps\" in the operator guide.")

// SiteAppsReloadInterval is HTTP_API_SITE_APPS_RELOAD_INTERVAL.
//
// How often that directory is rescanned. Deploying a bundle is an scp
// by somebody who is about to reload the page, and nothing outside
// this process can signal the daemon, so the daemon looks. A value
// that is not a positive duration is reported and the default kept.
// See "Site apps" in the operator guide.
var SiteAppsReloadInterval = config.DefineDuration("HTTP_API_SITE_APPS_RELOAD_INTERVAL", time.Duration(0) /* 0s */, config.Startup,
	"How often that directory is rescanned. Deploying a bundle is an scp by somebody who is about to reload the page, and nothing outside this process can signal the daemon, so the daemon looks. A value that is not a positive duration is reported and the default kept. See \"Site apps\" in the operator guide.")

// SiteAppsUpload is HTTP_API_SITE_APPS_UPLOAD.
//
// Whether an administrator may publish a bundle through the web
// interface. Off unless the site says otherwise: an uploaded app is
// served same-origin and can do anything its visitor can, so this is a
// grant separate from administering the server. Has no effect without
// HTTP_API_SITE_APPS_DIR. See "Site apps" in the operator guide.
var SiteAppsUpload = config.DefineBool("HTTP_API_SITE_APPS_UPLOAD", false, config.Startup,
	"Whether an administrator may publish a bundle through the web interface. Off unless the site says otherwise: an uploaded app is served same-origin and can do anything its visitor can, so this is a grant separate from administering the server. Has no effect without HTTP_API_SITE_APPS_DIR. See \"Site apps\" in the operator guide.")

// SpoolBufferDir is HTTP_API_SPOOL_BUFFER_DIR.
//
// Where an archive dropped in the SSH gateway's /submit/, or posted to
// the REST upload endpoints, is buffered while it is unpacked. Unset
// holds it in memory instead, under a much smaller ceiling.
var SpoolBufferDir = config.DefineString("HTTP_API_SPOOL_BUFFER_DIR", "", config.Startup,
	"Where an archive dropped in the SSH gateway's /submit/, or posted to the REST upload endpoints, is buffered while it is unpacked. Unset holds it in memory instead, under a much smaller ceiling.")

// SpoolMaxUploadBytes is HTTP_API_SPOOL_MAX_UPLOAD_BYTES.
//
// The most bytes one upload command may transfer: a PUT or POST to a
// job's input, a redeemed upload URL, or an upload_job_input tool
// call. A cluster-wide upload counts the archive once per proc it
// serves, so a 10 MiB archive spooled to 50 procs is 500 MiB against
// this and not 10. Written as a byte count or a size -- 1000M, 2G,
// 1000MiB all work, and units are powers of 1024. A cluster-wide call
// that cannot fit spools what it can and reports the remainder, so the
// limit costs an extra call rather than failing; a single-proc upload
// over it is refused. A value that is zero, negative or unreadable is
// reported and the default applies: the cap can be raised but not
// turned off, because reading a typo as "no ceiling" would turn one
// bad line into an unbounded fan-out, which is the thing the limit is
// for.
var SpoolMaxUploadBytes = config.DefineBytes("HTTP_API_SPOOL_MAX_UPLOAD_BYTES", 0 /* 0 */, config.Startup,
	"The most bytes one upload command may transfer: a PUT or POST to a job's input, a redeemed upload URL, or an upload_job_input tool call. A cluster-wide upload counts the archive once per proc it serves, so a 10 MiB archive spooled to 50 procs is 500 MiB against this and not 10. Written as a byte count or a size -- 1000M, 2G, 1000MiB all work, and units are powers of 1024. A cluster-wide call that cannot fit spools what it can and reports the remainder, so the limit costs an extra call rather than failing; a single-proc upload over it is refused. A value that is zero, negative or unreadable is reported and the default applies: the cap can be raised but not turned off, because reading a typo as \"no ceiling\" would turn one bad line into an unbounded fan-out, which is the thing the limit is for.")

// SSHCAKeyFile is HTTP_API_SSH_CA_KEY_FILE.
//
// The CA key user certificates are signed with. Unset, one is
// generated and sealed as above. Without a CA key certificates are
// simply unavailable and the device flow still works. Holds or names a
// credential: keep it readable only by the account the server runs as.
var SSHCAKeyFile = config.DefineString("HTTP_API_SSH_CA_KEY_FILE", "", config.Startup,
	"The CA key user certificates are signed with. Unset, one is generated and sealed as above. Without a CA key certificates are simply unavailable and the device flow still works. Holds or names a credential: keep it readable only by the account the server runs as.")

// SSHGatewayAddress is HTTP_API_SSH_GATEWAY_ADDRESS.
//
// Where the SSH gateway listens, e.g. :2222. Unset disables the
// gateway entirely. See "The SSH gateway" in the operator guide.
var SSHGatewayAddress = config.DefineString("HTTP_API_SSH_GATEWAY_ADDRESS", "", config.Startup,
	"Where the SSH gateway listens, e.g. :2222. Unset disables the gateway entirely. See \"The SSH gateway\" in the operator guide.")

// SSHGatewayHost is HTTP_API_SSH_GATEWAY_HOST.
//
// The name or names users actually ssh to, e.g. ap.example.edu,
// separated by commas. It is what the web interface prints as the ssh
// command, and also what the host certificate and the published
// known_hosts line are narrowed to, so list every name and alias in
// use. It cannot be derived: the listen address is usually not what
// anybody types, since a container listening on :2222 sits behind a
// service publishing 22 somewhere else. Unset prints no command and
// falls host verification back to a wildcard pattern.
var SSHGatewayHost = config.DefineString("HTTP_API_SSH_GATEWAY_HOST", "", config.Startup,
	"The name or names users actually ssh to, e.g. ap.example.edu, separated by commas. It is what the web interface prints as the ssh command, and also what the host certificate and the published known_hosts line are narrowed to, so list every name and alias in use. It cannot be derived: the listen address is usually not what anybody types, since a container listening on :2222 sits behind a service publishing 22 somewhere else. Unset prints no command and falls host verification back to a wildcard pattern.")

// SSHGatewayIssuer is HTTP_API_SSH_GATEWAY_ISSUER.
//
// The OAuth2 issuer the gateway's device flow runs against. Unset uses
// this server's own issuer; set it where this process cannot reach its
// own public URL. A login that fails with "could not start the login
// flow" is usually this, left pointing at the default
// http://localhost:8080.
var SSHGatewayIssuer = config.DefineString("HTTP_API_SSH_GATEWAY_ISSUER", "", config.Startup,
	"The OAuth2 issuer the gateway's device flow runs against. Unset uses this server's own issuer; set it where this process cannot reach its own public URL. A login that fails with \"could not start the login flow\" is usually this, left pointing at the default http://localhost:8080.")

// SSHGatewayLockoutDisable is HTTP_API_SSH_GATEWAY_LOCKOUT_DISABLE.
//
// Turn the lockout off. Written true, t, 1, yes or on -- the last two
// are accepted here although HTCondor configuration does not take them
// generally, because this setting always has. It is on by default,
// because the gateway listens on a public SSH port where
// unauthenticated traffic from people who are not users is the
// background noise rather than an exception, and a default of counting
// nothing would mean nobody gets the protection unless they went
// looking for it.
var SSHGatewayLockoutDisable = config.DefineBool("HTTP_API_SSH_GATEWAY_LOCKOUT_DISABLE", false, config.Startup,
	"Turn the lockout off. Written true, t, 1, yes or on -- the last two are accepted here although HTCondor configuration does not take them generally, because this setting always has. It is on by default, because the gateway listens on a public SSH port where unauthenticated traffic from people who are not users is the background noise rather than an exception, and a default of counting nothing would mean nobody gets the protection unless they went looking for it.")

// SSHGatewayLockoutMaxTime is HTTP_API_SSH_GATEWAY_LOCKOUT_MAX_TIME.
//
// Where the doubling stops. Needs a unit, as above.
var SSHGatewayLockoutMaxTime = config.DefineDuration("HTTP_API_SSH_GATEWAY_LOCKOUT_MAX_TIME", time.Duration(0) /* 0s */, config.Startup,
	"Where the doubling stops. Needs a unit, as above.")

// SSHGatewayLockoutNetThreshold is HTTP_API_SSH_GATEWAY_LOCKOUT_NET_THRESHOLD.
//
// The same budget for the network around a host, shared by every
// address in it, so a spray across a handful of addresses is caught
// where each one alone would not be.
var SSHGatewayLockoutNetThreshold = config.DefineInt("HTTP_API_SSH_GATEWAY_LOCKOUT_NET_THRESHOLD", 0, config.Startup,
	"The same budget for the network around a host, shared by every address in it, so a spray across a handful of addresses is caught where each one alone would not be.")

// SSHGatewayLockoutThreshold is HTTP_API_SSH_GATEWAY_LOCKOUT_THRESHOLD.
//
// How many failed logins one host may accumulate inside the window
// before new connections from it are refused. See "Locking out what
// keeps knocking" in the operator guide.
var SSHGatewayLockoutThreshold = config.DefineInt("HTTP_API_SSH_GATEWAY_LOCKOUT_THRESHOLD", 0, config.Startup,
	"How many failed logins one host may accumulate inside the window before new connections from it are refused. See \"Locking out what keeps knocking\" in the operator guide.")

// SSHGatewayLockoutTime is HTTP_API_SSH_GATEWAY_LOCKOUT_TIME.
//
// How long the first lockout of a source lasts. Each subsequent one
// doubles. Needs a unit, as above.
var SSHGatewayLockoutTime = config.DefineDuration("HTTP_API_SSH_GATEWAY_LOCKOUT_TIME", time.Duration(0) /* 0s */, config.Startup,
	"How long the first lockout of a source lasts. Each subsequent one doubles. Needs a unit, as above.")

// SSHGatewayLockoutTrusted is HTTP_API_SSH_GATEWAY_LOCKOUT_TRUSTED.
//
// Addresses and CIDR blocks that are never counted and never locked
// out, separated by commas or spaces or both. Put the office and the
// monitoring host here so that testing the gateway cannot lock you out
// of it, and put a load balancer here if one fronts the port --
// otherwise every client behind it shares one source address and one
// budget. A value that does not parse refuses to start rather than
// being ignored: the setting exists so an operator cannot be shut out
// of their own gateway, and passing over a typo in it would leave them
// believing they are safe. See "Behind a load balancer" in the
// operator guide.
var SSHGatewayLockoutTrusted = config.DefineString("HTTP_API_SSH_GATEWAY_LOCKOUT_TRUSTED", "", config.Startup,
	"Addresses and CIDR blocks that are never counted and never locked out, separated by commas or spaces or both. Put the office and the monitoring host here so that testing the gateway cannot lock you out of it, and put a load balancer here if one fronts the port -- otherwise every client behind it shares one source address and one budget. A value that does not parse refuses to start rather than being ignored: the setting exists so an operator cannot be shut out of their own gateway, and passing over a typo in it would leave them believing they are safe. See \"Behind a load balancer\" in the operator guide.")

// SSHGatewayLockoutWindow is HTTP_API_SSH_GATEWAY_LOCKOUT_WINDOW.
//
// How long a failed login is remembered against its source. Needs a
// unit, and a value without one refuses to start rather than being
// guessed at.
var SSHGatewayLockoutWindow = config.DefineDuration("HTTP_API_SSH_GATEWAY_LOCKOUT_WINDOW", time.Duration(0) /* 0s */, config.Startup,
	"How long a failed login is remembered against its source. Needs a unit, and a value without one refuses to start rather than being guessed at.")

// SSHGatewaySessionCPUs is HTTP_API_SSH_GATEWAY_SESSION_CPUS.
//
// CPUs requested by a session the gateway creates on demand, for a
// caller who connected by name rather than to a job they already have.
var SSHGatewaySessionCPUs = config.DefineInt("HTTP_API_SSH_GATEWAY_SESSION_CPUS", 0, config.Startup,
	"CPUs requested by a session the gateway creates on demand, for a caller who connected by name rather than to a job they already have.")

// SSHGatewaySessionDiskMB is HTTP_API_SSH_GATEWAY_SESSION_DISK_MB.
//
// Disk in MiB for the same session. The default is 8 GiB rather than
// something batch-sized because a VS Code Remote server installs
// itself into the sandbox and dies unpacking it in less -- as a kernel
// out-of-space error deep in a client log, not as anything HTCondor
// reports.
var SSHGatewaySessionDiskMB = config.DefineInt("HTTP_API_SSH_GATEWAY_SESSION_DISK_MB", 0, config.Startup,
	"Disk in MiB for the same session. The default is 8 GiB rather than something batch-sized because a VS Code Remote server installs itself into the sandbox and dies unpacking it in less -- as a kernel out-of-space error deep in a client log, not as anything HTCondor reports.")

// SSHGatewaySessionMemoryMB is HTTP_API_SSH_GATEWAY_SESSION_MEMORY_MB.
//
// Memory in MiB for the same session.
var SSHGatewaySessionMemoryMB = config.DefineInt("HTTP_API_SSH_GATEWAY_SESSION_MEMORY_MB", 0, config.Startup,
	"Memory in MiB for the same session.")

// SSHHostKeyFile is HTTP_API_SSH_HOST_KEY_FILE.
//
// The host key clients pin. Unset, one is generated and kept sealed in
// the application database, which is what most deployments want. Holds
// or names a credential: keep it readable only by the account the
// server runs as.
var SSHHostKeyFile = config.DefineString("HTTP_API_SSH_HOST_KEY_FILE", "", config.Startup,
	"The host key clients pin. Unset, one is generated and kept sealed in the application database, which is what most deployments want. Holds or names a credential: keep it readable only by the account the server runs as.")

// SSHToJob is HTTP_API_SSH_TO_JOB.
//
// Whether anything may reach into a running job. False withdraws the
// SSH gateway, the job page's terminal, the job proxy, the VS Code and
// Terminal applications, and the MCP tools that run commands in a job.
// JupyterLab, job output and the live tail are unaffected, since none
// of them enters the job. See "Sites that forbid condor_ssh_to_job" in
// the operator guide.
var SSHToJob = config.DefineBool("HTTP_API_SSH_TO_JOB", true, config.Startup,
	"Whether anything may reach into a running job. False withdraws the SSH gateway, the job page's terminal, the job proxy, the VS Code and Terminal applications, and the MCP tools that run commands in a job. JupyterLab, job output and the live tail are unaffected, since none of them enters the job. See \"Sites that forbid condor_ssh_to_job\" in the operator guide.")

// SubmitFileDefaults is HTTP_API_SUBMIT_FILE_DEFAULTS.
//
// Submit-file lines added to every submission, but only where the
// submit file is silent, so a user who sets the same command keeps
// their own value. Written as HTCondor configuration, so several lines
// need that syntax for a multi-line value. Operator-only
// configuration, spliced in as written.
var SubmitFileDefaults = config.DefineString("HTTP_API_SUBMIT_FILE_DEFAULTS", "", config.Startup,
	"Submit-file lines added to every submission, but only where the submit file is silent, so a user who sets the same command keeps their own value. Written as HTCondor configuration, so several lines need that syntax for a multi-line value. Operator-only configuration, spliced in as written.")

// SubmitFileOverrides is HTTP_API_SUBMIT_FILE_OVERRIDES.
//
// Submit-file lines added to every submission that win over whatever
// the submit file says. For requirements that are not the user's to
// opt out of -- an access point that will not have a log written
// outside the home directory, say. Otherwise as above: HTCondor
// configuration syntax, operator-only, spliced in as written.
var SubmitFileOverrides = config.DefineString("HTTP_API_SUBMIT_FILE_OVERRIDES", "", config.Startup,
	"Submit-file lines added to every submission that win over whatever the submit file says. For requirements that are not the user's to opt out of -- an access point that will not have a log written outside the home directory, say. Otherwise as above: HTCondor configuration syntax, operator-only, spliced in as written.")

// SuperuserFallbackIdentity is HTTP_API_SUPERUSER_FALLBACK_IDENTITY.
//
// The identity superuser mode acts under when the operator is not
// themselves a usable queue superuser. The default suits a schedd
// running as the condor user, where real_owner_is_condor matches the
// daemon's own OS user. It does NOT suit a personal condor, where that
// branch is disabled and the equivalent identity is the user the pool
// runs as -- so a deployment running the schedd as anything else needs
// this. See "Superuser mode" in the operator guide.
var SuperuserFallbackIdentity = config.DefineString("HTTP_API_SUPERUSER_FALLBACK_IDENTITY", "", config.Startup,
	"The identity superuser mode acts under when the operator is not themselves a usable queue superuser. The default suits a schedd running as the condor user, where real_owner_is_condor matches the daemon's own OS user. It does NOT suit a personal condor, where that branch is disabled and the equivalent identity is the user the pool runs as -- so a deployment running the schedd as anything else needs this. See \"Superuser mode\" in the operator guide.")

// SuperuserGroup is HTTP_API_SUPERUSER_GROUP.
//
// Group(s) whose members may use superuser mode, acting on another
// user's jobs AS that user. Distinct from the anyuser entitlements,
// which act as the caller: superuser mode mints a credential for the
// other identity, so it also needs a pool signing key and stays off
// without one however this is set. It is ignored in multi-AP mode. See
// "Superuser mode" in the operator guide.
var SuperuserGroup = config.DefineString("HTTP_API_SUPERUSER_GROUP", "", config.Reconfig,
	"Group(s) whose members may use superuser mode, acting on another user's jobs AS that user. Distinct from the anyuser entitlements, which act as the caller: superuser mode mints a credential for the other identity, so it also needs a pool signing key and stays off without one however this is set. It is ignored in multi-AP mode. See \"Superuser mode\" in the operator guide.")

// TemplateGlobalPath is HTTP_API_TEMPLATE_GLOBAL_PATH.
//
// A YAML file of operator-curated batch-submission templates. Unset
// offers only the built-in templates, which always ship whatever this
// says.
var TemplateGlobalPath = config.DefineString("HTTP_API_TEMPLATE_GLOBAL_PATH", "", config.Startup,
	"A YAML file of operator-curated batch-submission templates. Unset offers only the built-in templates, which always ship whatever this says.")

// TLSCACert is HTTP_API_TLS_CA_CERT.
//
// CA bundle used to verify client certificates. Unset asks for no
// client certificate.
var TLSCACert = config.DefineString("HTTP_API_TLS_CA_CERT", "", config.Startup,
	"CA bundle used to verify client certificates. Unset asks for no client certificate.")

// TLSCert is HTTP_API_TLS_CERT.
//
// PEM certificate for serving HTTPS directly, rather than behind a
// terminating proxy. Needs HTTP_API_TLS_KEY; neither alone enables
// TLS. The restart above is for this SETTING, the path: the file at
// that path is re-read about every five minutes and swapped, so a
// certificate renewed in place takes effect on its own. Put the chain
// here beside the leaf.
var TLSCert = config.DefineString("HTTP_API_TLS_CERT", "", config.Startup,
	"PEM certificate for serving HTTPS directly, rather than behind a terminating proxy. Needs HTTP_API_TLS_KEY; neither alone enables TLS. The restart above is for this SETTING, the path: the file at that path is re-read about every five minutes and swapped, so a certificate renewed in place takes effect on its own. Put the chain here beside the leaf.")

// TLSKey is HTTP_API_TLS_KEY.
//
// Private key for HTTP_API_TLS_CERT, re-read with it. Keep it readable
// only by the account that OWNS it: it is read through the privileged
// path, like the KEK, so a root-owned key works with the daemon
// dropped to condor and does not need widening.
var TLSKey = config.DefineString("HTTP_API_TLS_KEY", "", config.Startup,
	"Private key for HTTP_API_TLS_CERT, re-read with it. Keep it readable only by the account that OWNS it: it is read through the privileged path, like the KEK, so a root-owned key works with the daemon dropped to condor and does not need widening.")

// TokenRequireProject is HTTP_API_TOKEN_REQUIRE_PROJECT.
//
// Put a project in every token: placement tokens, htcondor:idtoken
// grants' tokens (htcondor-api token fetch --idtoken), the short-lived
// tokens presented to the schedd for each web request, and the
// credential for the access point (HTTP_API_JOB_AP_TOKEN), for records
// and local accounts alike. A token names the project that was asked
// for: a placement token's, a grant's project limit, or the one a web
// session selected. With none asked for, true names the account's
// _htc_DefaultProject, else its only project, and refuses the token
// when it has neither; false leaves the token without a project claim.
// A named project is always checked against the account's membership.
// A value that is not a boolean refuses to start. See "The project
// claim" in the operator guide.
var TokenRequireProject = config.DefineBool("HTTP_API_TOKEN_REQUIRE_PROJECT", false, config.Startup,
	"Put a project in every token: placement tokens, htcondor:idtoken grants' tokens (htcondor-api token fetch --idtoken), the short-lived tokens presented to the schedd for each web request, and the credential for the access point (HTTP_API_JOB_AP_TOKEN), for records and local accounts alike. A token names the project that was asked for: a placement token's, a grant's project limit, or the one a web session selected. With none asked for, true names the account's _htc_DefaultProject, else its only project, and refuses the token when it has neither; false leaves the token without a project claim. A named project is always checked against the account's membership. A value that is not a boolean refuses to start. See \"The project claim\" in the operator guide.")

// TokenRetention is HTTP_API_TOKEN_RETENTION.
//
// How long rows for dead OAuth2 tokens are kept before being swept, as
// a duration with a unit, or off (equivalently 0) to keep them
// forever. A bare number is refused rather than read as nanoseconds,
// which is what parsing "90" would otherwise mean and is never what
// anybody intends; so is anything else that does not parse, and the
// server refuses to start rather than sweeping on a figure nobody
// chose. Only rows that are already dead -- revoked or expired -- are
// ever removed, because a live grant is somebody's session whatever
// its age.
var TokenRetention = config.DefineString("HTTP_API_TOKEN_RETENTION", "", config.Startup,
	"How long rows for dead OAuth2 tokens are kept before being swept, as a duration with a unit, or off (equivalently 0) to keep them forever. A bare number is refused rather than read as nanoseconds, which is what parsing \"90\" would otherwise mean and is never what anybody intends; so is anything else that does not parse, and the server refuses to start rather than sweeping on a figure nobody chose. Only rows that are already dead -- revoked or expired -- are ever removed, because a live grant is somebody's session whatever its age.")

// ToolStatsFlushInterval is HTTP_API_TOOL_STATS_FLUSH_INTERVAL.
//
// How often the usage counters are written to the application
// database. They are also written at shutdown whatever this says, so
// this decides how much a crash loses rather than whether the numbers
// are kept. See "Usage statistics" in the operator guide.
var ToolStatsFlushInterval = config.DefineDuration("HTTP_API_TOOL_STATS_FLUSH_INTERVAL", time.Duration(0) /* 0s */, config.Startup,
	"How often the usage counters are written to the application database. They are also written at shutdown whatever this says, so this decides how much a crash loses rather than whether the numbers are kept. See \"Usage statistics\" in the operator guide.")

// ToolStatsMaxLabelValues is HTTP_API_TOOL_STATS_MAX_LABEL_VALUES.
//
// The most distinct values any single /metrics label may take. Past it
// the quietest values render as "other". The durable table is
// unaffected and keeps every one, so this narrows the scrape and not
// the record. See "Usage statistics" in the operator guide.
var ToolStatsMaxLabelValues = config.DefineInt("HTTP_API_TOOL_STATS_MAX_LABEL_VALUES", 0, config.Startup,
	"The most distinct values any single /metrics label may take. Past it the quietest values render as \"other\". The durable table is unaffected and keeps every one, so this narrows the scrape and not the record. See \"Usage statistics\" in the operator guide.")

// ToolStatsMaxSeries is HTTP_API_TOOL_STATS_MAX_SERIES.
//
// The most distinct call combinations held per kind, in memory and in
// the database alike. Past it a new combination folds into "other".
// This is the cap that bounds memory and disk, rather than just what a
// scrape renders. See "Usage statistics" in the operator guide.
var ToolStatsMaxSeries = config.DefineInt("HTTP_API_TOOL_STATS_MAX_SERIES", 0, config.Startup,
	"The most distinct call combinations held per kind, in memory and in the database alike. Past it a new combination folds into \"other\". This is the cap that bounds memory and disk, rather than just what a scrape renders. See \"Usage statistics\" in the operator guide.")

// ToolStatsOmitUser is HTTP_API_TOOL_STATS_OMIT_USER.
//
// Render every /metrics user label as a single placeholder, for a site
// that does not want account names on a scrapeable endpoint. The
// database still records the real name, so this is about who can read
// them rather than whether they are kept. See "Usernames on /metrics"
// in the operator guide.
var ToolStatsOmitUser = config.DefineBool("HTTP_API_TOOL_STATS_OMIT_USER", false, config.Startup,
	"Render every /metrics user label as a single placeholder, for a site that does not want account names on a scrapeable endpoint. The database still records the real name, so this is about who can read them rather than whether they are kept. See \"Usernames on /metrics\" in the operator guide.")

// TrustedProxies is HTTP_API_TRUSTED_PROXIES.
//
// CIDRs, or bare addresses, whose forwarding headers this server
// believes when recording a client's address -- a bare address needs
// no /32, which is the common case for one ingress. Unset trusts none
// of them and records the peer address. With it set, the
// X-Forwarded-For chain is walked from the right, and X-Real-IP is
// honored only as a fallback and only from a trusted peer. Separated
// by commas OR whitespace, unlike HTTP_API_USER_HEADER_TRUSTED_PROXIES
// below, which is comma-only.
var TrustedProxies = config.DefineString("HTTP_API_TRUSTED_PROXIES", "", config.Startup,
	"CIDRs, or bare addresses, whose forwarding headers this server believes when recording a client's address -- a bare address needs no /32, which is the common case for one ingress. Unset trusts none of them and records the peer address. With it set, the X-Forwarded-For chain is walked from the right, and X-Real-IP is honored only as a fallback and only from a trusted peer. Separated by commas OR whitespace, unlike HTTP_API_USER_HEADER_TRUSTED_PROXIES below, which is comma-only.")

// UpstreamRefresh is HTTP_API_UPSTREAM_REFRESH.
//
// Whether to ask the identity provider for offline_access and keep the
// refresh token it returns, which is what lets group membership be
// re-checked between logins where groups come from the token. auto
// asks and keeps one when offered; on is auto plus a warning per login
// when the provider returns none; off neither asks nor stores.
var UpstreamRefresh = config.DefineString("HTTP_API_UPSTREAM_REFRESH", "", config.Startup,
	"Whether to ask the identity provider for offline_access and keep the refresh token it returns, which is what lets group membership be re-checked between logins where groups come from the token. auto asks and keeps one when offered; on is auto plus a warning per login when the provider returns none; off neither asks nor stores.")

// UserHeader is HTTP_API_USER_HEADER.
//
// Trust this HTTP header to carry the authenticated username. For demo
// mode and for a deployment sitting behind a proxy that authenticates,
// and nothing else: anything that can reach this server directly can
// then claim to be any user. Setting it requires
// HTTP_API_USER_HEADER_TRUSTED_PROXIES, or the explicit unsafe
// override, or the server refuses to start. A value here overrides the
// -user-header command-line flag.
var UserHeader = config.DefineString("HTTP_API_USER_HEADER", "", config.Startup,
	"Trust this HTTP header to carry the authenticated username. For demo mode and for a deployment sitting behind a proxy that authenticates, and nothing else: anything that can reach this server directly can then claim to be any user. Setting it requires HTTP_API_USER_HEADER_TRUSTED_PROXIES, or the explicit unsafe override, or the server refuses to start. A value here overrides the -user-header command-line flag.")

// UserHeaderTrustedProxies is HTTP_API_USER_HEADER_TRUSTED_PROXIES.
//
// CIDRs the username header above is accepted from, separated by
// COMMAS ONLY -- whitespace does not separate here, though it does in
// HTTP_API_TRUSTED_PROXIES. An entry that is not a valid CIDR refuses
// to start, naming the value, so a list written space-separated fails
// loudly rather than trusting nobody in silence.
var UserHeaderTrustedProxies = config.DefineString("HTTP_API_USER_HEADER_TRUSTED_PROXIES", "", config.Startup,
	"CIDRs the username header above is accepted from, separated by COMMAS ONLY -- whitespace does not separate here, though it does in HTTP_API_TRUSTED_PROXIES. An entry that is not a valid CIDR refuses to start, naming the value, so a list written space-separated fails loudly rather than trusting nobody in silence.")

// UserHeaderTrustAny is HTTP_API_USER_HEADER_TRUST_ANY.
//
// Accept the user header from any source address. Written true, t, 1,
// yes or on -- the last two are accepted here although HTCondor
// configuration does not take them generally, because this setting
// always has. For demonstration and testing only: with it on, anything
// that can reach this server can claim to be any user, so it undoes
// authentication rather than relaxing it. Off by default, and the
// server logs a warning for as long as it is on. Leave it off anywhere
// a real person has an account.
var UserHeaderTrustAny = config.DefineBool("HTTP_API_USER_HEADER_TRUST_ANY", false, config.Startup,
	"Accept the user header from any source address. Written true, t, 1, yes or on -- the last two are accepted here although HTCondor configuration does not take them generally, because this setting always has. For demonstration and testing only: with it on, anything that can reach this server can claim to be any user, so it undoes authentication rather than relaxing it. Off by default, and the server logs a warning for as long as it is on. Leave it off anywhere a real person has an account.")

// UtilizationMaxJobs is HTTP_API_UTILIZATION_MAX_JOBS.
//
// The most finished jobs one utilization analysis may read; a larger
// limit in the request is clamped to it. An analysis holds roughly 250
// bytes per job while it runs, so the default peaks around a quarter
// of a gigabyte; what is cached afterwards is the answer, not the
// jobs. See "Usage statistics" in the operator guide.
var UtilizationMaxJobs = config.DefineInt("HTTP_API_UTILIZATION_MAX_JOBS", 0, config.Startup,
	"The most finished jobs one utilization analysis may read; a larger limit in the request is clamped to it. An analysis holds roughly 250 bytes per job while it runs, so the default peaks around a quarter of a gigabyte; what is cached afterwards is the answer, not the jobs. See \"Usage statistics\" in the operator guide.")

// VSCodeImage is HTTP_API_VSCODE_IMAGE.
//
// The container image a VS Code session runs. Any transfer scheme
// works, so a .sif staged on OSDF can be named directly. Set, it wins
// outright and a caller cannot override it; unset, a caller may name
// an image, which grants them nothing new since they can already
// submit a job with any image. Unset otherwise runs a published
// code-server image. A profile's IMAGE
// (HTTP_API_INTERACTIVE_PROFILE_<instance>_IMAGE) wins over it for
// sessions launched with that profile. See "VS Code sessions" in the
// operator guide.
var VSCodeImage = config.DefineString("HTTP_API_VSCODE_IMAGE", "", config.Startup,
	"The container image a VS Code session runs. Any transfer scheme works, so a .sif staged on OSDF can be named directly. Set, it wins outright and a caller cannot override it; unset, a caller may name an image, which grants them nothing new since they can already submit a job with any image. Unset otherwise runs a published code-server image. A profile's IMAGE (HTTP_API_INTERACTIVE_PROFILE_<instance>_IMAGE) wins over it for sessions launched with that profile. See \"VS Code sessions\" in the operator guide.")

// Webhooks is HTTP_API_WEBHOOKS.
//
// Whether this access point offers outbound webhooks at all. On by
// default. Set false where the deployment permits no egress: the
// endpoints then answer 503 and neither the evaluator nor the delivery
// worker runs. See "Outbound webhooks" in the operator guide.
var Webhooks = config.DefineBool("HTTP_API_WEBHOOKS", true, config.Startup,
	"Whether this access point offers outbound webhooks at all. On by default. Set false where the deployment permits no egress: the endpoints then answer 503 and neither the evaluator nor the delivery worker runs. See \"Outbound webhooks\" in the operator guide.")

// WebhookFanoutLimit is HTTP_API_WEBHOOK_FANOUT_LIMIT.
//
// Most jobs one webhook subscription may deliver for in a single pass.
// Past the cap it sends one summary a day and withholds the per-job
// deliveries until the selection drops back under it. Unset, or any
// value that is not positive, leaves the evaluator's own default of
// 500 -- deliberately well above a normal batch and well below a large
// cluster. A bad value is reported and ignored rather than refusing to
// start, because it costs a noisier page and not a wrong answer.
var WebhookFanoutLimit = config.DefineInt("HTTP_API_WEBHOOK_FANOUT_LIMIT", 0, config.Startup,
	"Most jobs one webhook subscription may deliver for in a single pass. Past the cap it sends one summary a day and withholds the per-job deliveries until the selection drops back under it. Unset, or any value that is not positive, leaves the evaluator's own default of 500 -- deliberately well above a normal batch and well below a large cluster. A bad value is reported and ignored rather than refusing to start, because it costs a noisier page and not a wrong answer.")

// WebUIAccessGroup is HTTP_API_WEBUI_ACCESS_GROUP.
//
// Obsolete: superseded by HTTP_API_WEBUI_ACCESS_GROUPS. An older
// spelling of HTTP_API_WEBUI_ACCESS_GROUPS, honored where that is
// unset and named as superseded in the startup log.
//
// Deprecated: superseded by HTTP_API_WEBUI_ACCESS_GROUPS.
var WebUIAccessGroup = config.DefineString("HTTP_API_WEBUI_ACCESS_GROUP", "", config.Reconfig,
	"Obsolete: superseded by HTTP_API_WEBUI_ACCESS_GROUPS. An older spelling of HTTP_API_WEBUI_ACCESS_GROUPS, honored where that is unset and named as superseded in the startup log.")

// WebUIAccessGroups is HTTP_API_WEBUI_ACCESS_GROUPS.
//
// Groups whose members may log in to the web interface. Separate from
// the MCP gate because the two answer different questions: somebody
// may be entitled to open this access point's pages without being
// entitled to drive it through an agent, and the reverse. Unset, with
// HTTP_API_WEBUI_ACCESS_USERS unset too, the MCP access gate applies
// instead -- which is what gated the browser before these were
// separate settings. See "Authorization groups" in the operator guide.
var WebUIAccessGroups = config.DefineString("HTTP_API_WEBUI_ACCESS_GROUPS", "", config.Reconfig,
	"Groups whose members may log in to the web interface. Separate from the MCP gate because the two answer different questions: somebody may be entitled to open this access point's pages without being entitled to drive it through an agent, and the reverse. Unset, with HTTP_API_WEBUI_ACCESS_USERS unset too, the MCP access gate applies instead -- which is what gated the browser before these were separate settings. See \"Authorization groups\" in the operator guide.")

// WebUIAccessUsers is HTTP_API_WEBUI_ACCESS_USERS.
//
// Users who may log in to the web interface, named individually rather
// than through a group. Identities are compared as for
// HTTP_API_MCP_ACCESS_USERS. Naming somebody here is enough to make
// the web interface answer to its own gate rather than the MCP one.
// See "Authorization groups" in the operator guide.
var WebUIAccessUsers = config.DefineString("HTTP_API_WEBUI_ACCESS_USERS", "", config.Reconfig,
	"Users who may log in to the web interface, named individually rather than through a group. Identities are compared as for HTTP_API_MCP_ACCESS_USERS. Naming somebody here is enough to make the web interface answer to its own gate rather than the MCP one. See \"Authorization groups\" in the operator guide.")

// WebUIAdminGroup is HTTP_API_WEBUI_ADMIN_GROUP.
//
// Group(s) whose members reach the web UI's admin pages. Read as a raw
// string and split downstream. On a deployment that has configured
// NEITHER HTTP_API_ANYUSER_READ_* nor HTTP_API_ANYUSER_WRITE_*,
// membership also carries cross-user job access -- its members read
// and change every user's job -- which is what this setting has always
// done and is kept so that upgrading takes nothing away. Setting
// either anyuser pair ends that, and this then gates the admin pages
// alone. The startup log says which of the two a deployment is on. See
// "What the admin group carries" in the operator guide.
var WebUIAdminGroup = config.DefineString("HTTP_API_WEBUI_ADMIN_GROUP", "", config.Reconfig,
	"Group(s) whose members reach the web UI's admin pages. Read as a raw string and split downstream. On a deployment that has configured NEITHER HTTP_API_ANYUSER_READ_* nor HTTP_API_ANYUSER_WRITE_*, membership also carries cross-user job access -- its members read and change every user's job -- which is what this setting has always done and is kept so that upgrading takes nothing away. Setting either anyuser pair ends that, and this then gates the admin pages alone. The startup log says which of the two a deployment is on. See \"What the admin group carries\" in the operator guide.")

// WebUIAppOnlyGroup is HTTP_API_WEBUI_APP_ONLY_GROUP.
//
// Group(s) whose members land in their site app rather than the
// dashboard, with the console navigation collapsed. Presentation only:
// it restricts nothing, and a member who navigates to a console page
// reaches it. See "App-only sessions" in the operator guide.
var WebUIAppOnlyGroup = config.DefineString("HTTP_API_WEBUI_APP_ONLY_GROUP", "", config.Reconfig,
	"Group(s) whose members land in their site app rather than the dashboard, with the console navigation collapsed. Presentation only: it restricts nothing, and a member who navigates to a console page reaches it. See \"App-only sessions\" in the operator guide.")

// WebUIBrandingDir is HTTP_API_WEBUI_BRANDING_DIR.
//
// A directory of the site's images, served read-only under /branding/.
// Only image types are served from it. See "Web UI branding" in the
// operator guide.
var WebUIBrandingDir = config.DefineString("HTTP_API_WEBUI_BRANDING_DIR", "", config.Reconfig,
	"A directory of the site's images, served read-only under /branding/. Only image types are served from it. See \"Web UI branding\" in the operator guide.")

// WebUICustomCSS is HTTP_API_WEBUI_CUSTOM_CSS.
//
// A stylesheet served at /branding.css and loaded after the app's own,
// so the --color-brand-* custom properties can be redefined. See "Web
// UI branding" in the operator guide.
var WebUICustomCSS = config.DefineString("HTTP_API_WEBUI_CUSTOM_CSS", "", config.Reconfig,
	"A stylesheet served at /branding.css and loaded after the app's own, so the --color-brand-* custom properties can be redefined. See \"Web UI branding\" in the operator guide.")

// WebUIFavicon is HTTP_API_WEBUI_FAVICON.
//
// URL for the browser tab icon. See "Web UI branding" in the operator
// guide.
var WebUIFavicon = config.DefineString("HTTP_API_WEBUI_FAVICON", "", config.Reconfig,
	"URL for the browser tab icon. See \"Web UI branding\" in the operator guide.")

// WebUIFooterLogos is HTTP_API_WEBUI_FOOTER_LOGOS.
//
// The footer's institutional band, as a JSON array of objects with
// src, alt and href. Unset keeps the shipped CHTC/Morgridge/UW band;
// an empty array removes it entirely, which is the way to have no band
// rather than somebody else's. See "Web UI branding" in the operator
// guide.
var WebUIFooterLogos = config.DefineString("HTTP_API_WEBUI_FOOTER_LOGOS", "", config.Reconfig,
	"The footer's institutional band, as a JSON array of objects with src, alt and href. Unset keeps the shipped CHTC/Morgridge/UW band; an empty array removes it entirely, which is the way to have no band rather than somebody else's. See \"Web UI branding\" in the operator guide.")

// WebUIPrivacyFile is HTTP_API_WEBUI_PRIVACY_FILE.
//
// A Markdown privacy policy, served at /privacy. The literal "default"
// serves the shipped template. Unset serves no page and puts no link
// in the footer: a policy page nobody has written is worse than none.
// An unreadable file does NOT fall through to the URL below -- the two
// say different things about where a site's policy lives, and
// publishing the other one because the first had a typo is how a site
// ends up pointing at the wrong document. It warns and serves neither.
// See "Policy pages" in the operator guide.
var WebUIPrivacyFile = config.DefineString("HTTP_API_WEBUI_PRIVACY_FILE", "", config.Reconfig,
	"A Markdown privacy policy, served at /privacy. The literal \"default\" serves the shipped template. Unset serves no page and puts no link in the footer: a policy page nobody has written is worse than none. An unreadable file does NOT fall through to the URL below -- the two say different things about where a site's policy lives, and publishing the other one because the first had a typo is how a site ends up pointing at the wrong document. It warns and serves neither. See \"Policy pages\" in the operator guide.")

// WebUIPrivacyURL is HTTP_API_WEBUI_PRIVACY_URL.
//
// Where /privacy redirects instead, for a site whose policy lives
// elsewhere. Site-relative or http(s); the file above wins when both
// are set. See "Policy pages" in the operator guide.
var WebUIPrivacyURL = config.DefineString("HTTP_API_WEBUI_PRIVACY_URL", "", config.Reconfig,
	"Where /privacy redirects instead, for a site whose policy lives elsewhere. Site-relative or http(s); the file above wins when both are set. See \"Policy pages\" in the operator guide.")

// WebUISiteName is HTTP_API_WEBUI_SITE_NAME.
//
// What the pages call this access point. See "Web UI branding" in the
// operator guide.
var WebUISiteName = config.DefineString("HTTP_API_WEBUI_SITE_NAME", "", config.Reconfig,
	"What the pages call this access point. See \"Web UI branding\" in the operator guide.")

// WebUISiteTagline is HTTP_API_WEBUI_SITE_TAGLINE.
//
// A line under the name, for whatever a site wants said beside it.
// Setting the site name alone clears it rather than leaving the
// shipped one: a site that calls itself an analysis facility does not
// also want "Access Point" underneath, and would otherwise have to set
// this to a space to be rid of it. See "Web UI branding" in the
// operator guide.
var WebUISiteTagline = config.DefineString("HTTP_API_WEBUI_SITE_TAGLINE", "", config.Reconfig,
	"A line under the name, for whatever a site wants said beside it. Setting the site name alone clears it rather than leaving the shipped one: a site that calls itself an analysis facility does not also want \"Access Point\" underneath, and would otherwise have to set this to a space to be rid of it. See \"Web UI branding\" in the operator guide.")

// WebUITermsFile is HTTP_API_WEBUI_TERMS_FILE.
//
// A Markdown terms document, served at /terms. As for the privacy file
// above, including that an unreadable one serves nothing rather than
// falling through to the URL. See "Policy pages" in the operator
// guide.
var WebUITermsFile = config.DefineString("HTTP_API_WEBUI_TERMS_FILE", "", config.Reconfig,
	"A Markdown terms document, served at /terms. As for the privacy file above, including that an unreadable one serves nothing rather than falling through to the URL. See \"Policy pages\" in the operator guide.")

// WebUITermsURL is HTTP_API_WEBUI_TERMS_URL.
//
// Where /terms redirects instead. As for the privacy URL above. See
// "Policy pages" in the operator guide.
var WebUITermsURL = config.DefineString("HTTP_API_WEBUI_TERMS_URL", "", config.Reconfig,
	"Where /terms redirects instead. As for the privacy URL above. See \"Policy pages\" in the operator guide.")

// WriteTimeout is HTTP_API_WRITE_TIMEOUT.
//
// How long a response may take to write, as a Go duration. This bounds
// a slow client, so it also bounds a deliberately long poll; see the
// note on streaming endpoints before lowering it.
var WriteTimeout = config.DefineDuration("HTTP_API_WRITE_TIMEOUT", time.Duration(30000000000) /* 30s */, config.Startup,
	"How long a response may take to write, as a Go duration. This bounds a slow client, so it also bounds a deliberately long poll; see the note on streaming endpoints before lowering it.")

// AnnexCESettings names the AnnexCE settings of one instance.
//
// An HTCondor-CE that annex glideins are sent to as grid jobs
// (grid_resource = condor), each authenticated with a SciToken this
// server signs for the job's owner with its built-in identity
// provider's key. Needs HTTP_API_ENABLE_IDP and an https issuer. A CE
// whose settings are not valid is left out, with an error in the log.
type AnnexCESettings struct{ id string }

// AnnexCE returns the settings of one AnnexCE instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func AnnexCE(instance string) AnnexCESettings {
	return AnnexCESettings{config.InstanceID(instance)}
}

// AnnexCEInstances is the parameter naming every AnnexCE that exists.
var AnnexCEInstances = config.DefineCommaList("HTTP_API_ANNEX_CES", nil, config.Startup,
	"Names the HTCondor-CEs users may launch annexes on (HTTP_API_ANNEX). Each is then configured by the HTTP_API_ANNEX_CE_<instance>_* settings. A name is 1 to 32 lower-case letters, digits or '-'.")

// Collector is HTTP_API_ANNEX_CE_<instance>_COLLECTOR.
//
// The CE's collector, host or host:port; the port defaults to 9619,
// HTCondor-CE's. Required.
func (s AnnexCESettings) Collector() config.StringKnob {
	return config.DefineString("HTTP_API_ANNEX_CE_"+s.id+"_COLLECTOR", "", config.Startup,
		"The CE's collector, host or host:port; the port defaults to 9619, HTCondor-CE's. Required.")
}

// Schedd is HTTP_API_ANNEX_CE_<instance>_SCHEDD.
//
// The CE's schedd name. Defaults to the collector's host, which is
// what HTCondor-CE names its schedd.
func (s AnnexCESettings) Schedd() config.StringKnob {
	return config.DefineString("HTTP_API_ANNEX_CE_"+s.id+"_SCHEDD", "", config.Startup,
		"The CE's schedd name. Defaults to the collector's host, which is what HTCondor-CE names its schedd.")
}

// Audience is HTTP_API_ANNEX_CE_<instance>_AUDIENCE.
//
// The aud of the SciToken the CE is sent. Defaults to the collector as
// host:port, which is HTCondor-CE's own default
// SCITOKENS_SERVER_AUDIENCE.
func (s AnnexCESettings) Audience() config.StringKnob {
	return config.DefineString("HTTP_API_ANNEX_CE_"+s.id+"_AUDIENCE", "", config.Startup,
		"The aud of the SciToken the CE is sent. Defaults to the collector as host:port, which is HTCondor-CE's own default SCITOKENS_SERVER_AUDIENCE.")
}

// Label is HTTP_API_ANNEX_CE_<instance>_LABEL.
//
// What the Annexes page calls the CE. Defaults to its name.
func (s AnnexCESettings) Label() config.StringKnob {
	return config.DefineString("HTTP_API_ANNEX_CE_"+s.id+"_LABEL", "", config.Startup,
		"What the Annexes page calls the CE. Defaults to its name.")
}

// Groups is HTTP_API_ANNEX_CE_<instance>_GROUPS.
//
// Group(s) whose members may see and launch on the CE, read as
// HTTP_API_JOB_IDTOKEN_GROUPS is: comma-separated, or a JSON array;
// "*" is every signed-in user. Unset offers it to nobody.
func (s AnnexCESettings) Groups() config.StringKnob {
	return config.DefineString("HTTP_API_ANNEX_CE_"+s.id+"_GROUPS", "", config.Startup,
		"Group(s) whose members may see and launch on the CE, read as HTTP_API_JOB_IDTOKEN_GROUPS is: comma-separated, or a JSON array; \"*\" is every signed-in user. Unset offers it to nobody.")
}

// ConnectorSettings names the Connector settings of one instance.
//
// An external account users may connect, so a job can read their files
// from it. HTTP_API_CONNECTORS names the connectors offered; each is
// configured by the settings below with its id folded in, e.g.
// HTTP_API_CONNECTOR_BUILTIN_GDRIVE_GROUPS for builtin:gdrive.
type ConnectorSettings struct{ id string }

// Connector returns the settings of one Connector instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func Connector(instance string) ConnectorSettings {
	return ConnectorSettings{config.InstanceID(instance)}
}

// ConnectorInstances is the parameter naming every Connector that exists.
var ConnectorInstances = config.DefineCommaList("HTTP_API_CONNECTORS", nil, config.Reconfig,
	"Names the external accounts this access point offers to connect. Each is then configured by the HTTP_API_CONNECTOR_<instance>_* settings.")

// Kind is HTTP_API_CONNECTOR_<instance>_KIND.
//
// Which shipped connector definition to use, for an id that is not
// itself one.
func (s ConnectorSettings) Kind() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_KIND", "", config.Reconfig,
		"Which shipped connector definition to use, for an id that is not itself one.")
}

// ClientID is HTTP_API_CONNECTOR_<instance>_CLIENT_ID.
//
// The OAuth2 client id this access point registered with the provider.
func (s ConnectorSettings) ClientID() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_CLIENT_ID", "", config.Reconfig,
		"The OAuth2 client id this access point registered with the provider.")
}

// ClientSecretFile is HTTP_API_CONNECTOR_<instance>_CLIENT_SECRET_FILE.
//
// File holding the OAuth2 client secret, re-read on each use so a
// rotated secret at an unchanged path needs no restart. A connector
// may instead carry a secret stored through the admin pages; this
// setting wins where both exist. A connector whose secret cannot be
// read is still LISTED, and fails when somebody tries to connect it
// with a 503 naming it -- so check a new connector with the admin test
// rather than waiting for a user to find it. Holds or names a
// credential: keep it readable only by the account the server runs as.
func (s ConnectorSettings) ClientSecretFile() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_CLIENT_SECRET_FILE", "", config.Reconfig,
		"File holding the OAuth2 client secret, re-read on each use so a rotated secret at an unchanged path needs no restart. A connector may instead carry a secret stored through the admin pages; this setting wins where both exist. A connector whose secret cannot be read is still LISTED, and fails when somebody tries to connect it with a 503 naming it -- so check a new connector with the admin test rather than waiting for a user to find it. Holds or names a credential: keep it readable only by the account the server runs as.")
}

// AuthorizationURL is HTTP_API_CONNECTOR_<instance>_AUTHORIZATION_URL.
//
// The provider's authorization endpoint, for a connector that is not a
// shipped one.
func (s ConnectorSettings) AuthorizationURL() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_AUTHORIZATION_URL", "", config.Reconfig,
		"The provider's authorization endpoint, for a connector that is not a shipped one.")
}

// TokenURL is HTTP_API_CONNECTOR_<instance>_TOKEN_URL.
//
// The provider's token endpoint, for a connector that is not a shipped
// one.
func (s ConnectorSettings) TokenURL() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_TOKEN_URL", "", config.Reconfig,
		"The provider's token endpoint, for a connector that is not a shipped one.")
}

// Scopes is HTTP_API_CONNECTOR_<instance>_SCOPES.
//
// The scopes requested when a user connects this account, separated by
// spaces as RFC 6749 delimits them -- the spelling a provider's own
// documentation uses, so it can be pasted. HTTP_API_OAUTH2_SCOPES is
// read the same way.
func (s ConnectorSettings) Scopes() config.ListKnob {
	return config.DefineList("HTTP_API_CONNECTOR_"+s.id+"_SCOPES", nil, config.Reconfig,
		"The scopes requested when a user connects this account, separated by spaces as RFC 6749 delimits them -- the spelling a provider's own documentation uses, so it can be pasted. HTTP_API_OAUTH2_SCOPES is read the same way.")
}

// Groups is HTTP_API_CONNECTOR_<instance>_GROUPS.
//
// Group(s) whose members may connect this account. A connector with
// none may be connected by NOBODY, the same way a site app with no
// groups is not published: an empty value is far more often a mistake
// than a deliberate "nobody". Write "*" for every signed-in user.
// Membership is re-read on each use rather than recorded when the
// account was connected, so removing somebody from the group takes
// their access away.
func (s ConnectorSettings) Groups() config.CommaListKnob {
	return config.DefineCommaList("HTTP_API_CONNECTOR_"+s.id+"_GROUPS", nil, config.Reconfig,
		"Group(s) whose members may connect this account. A connector with none may be connected by NOBODY, the same way a site app with no groups is not published: an empty value is far more often a mistake than a deliberate \"nobody\". Write \"*\" for every signed-in user. Membership is re-read on each use rather than recorded when the account was connected, so removing somebody from the group takes their access away.")
}

// Transfer is HTTP_API_CONNECTOR_<instance>_TRANSFER.
//
// How files a job names from this account reach it. spool (the
// default): this server fetches them and spools them as job input, and
// no token leaves it. direct: the transfer plugin on the execute point
// fetches them with the user's token from the credd, which needs CREDD
// = true.
func (s ConnectorSettings) Transfer() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_TRANSFER", "", config.Reconfig,
		"How files a job names from this account reach it. spool (the default): this server fetches them and spools them as job input, and no token leaves it. direct: the transfer plugin on the execute point fetches them with the user's token from the credd, which needs CREDD = true.")
}

// Credd is HTTP_API_CONNECTOR_<instance>_CREDD.
//
// Whether users may keep this account's access token in their credd,
// under this connector's service name, for a GAHP or a transfer plugin
// to read. A user stores it with POST /api/v1/connect/<id>/credd;
// while they keep using it, this server replaces it before it expires.
// A job that names the service in use_oauth_services gets the token on
// its execute point.
func (s ConnectorSettings) Credd() config.BoolKnob {
	return config.DefineBool("HTTP_API_CONNECTOR_"+s.id+"_CREDD", false, config.Reconfig,
		"Whether users may keep this account's access token in their credd, under this connector's service name, for a GAHP or a transfer plugin to read. A user stores it with POST /api/v1/connect/<id>/credd; while they keep using it, this server replaces it before it expires. A job that names the service in use_oauth_services gets the token on its execute point.")
}

// TokenFormat is HTTP_API_CONNECTOR_<instance>_TOKEN_FORMAT.
//
// How the provider's token endpoint shapes its answers. oauth2 (the
// default) is RFC 6749. tapis is the Tapis v3 Authenticator, which
// wraps its tokens in a result envelope; with it, the client
// credentials go in a Basic Authorization header.
func (s ConnectorSettings) TokenFormat() config.StringKnob {
	return config.DefineString("HTTP_API_CONNECTOR_"+s.id+"_TOKEN_FORMAT", "", config.Reconfig,
		"How the provider's token endpoint shapes its answers. oauth2 (the default) is RFC 6749. tapis is the Tapis v3 Authenticator, which wraps its tokens in a result envelope; with it, the client credentials go in a Basic Authorization header.")
}

// KeepRefreshToken is HTTP_API_CONNECTOR_<instance>_KEEP_REFRESH_TOKEN.
//
// Keep renewing with the refresh token from the user's original grant
// and ignore any new one the provider returns. For a provider that
// issues a new refresh token on each renewal and then refuses it, as
// the OA4MP 5.3 token issuer does. Leave it false for any other
// provider: one that rotates refresh tokens may revoke the whole grant
// when an old token is reused.
func (s ConnectorSettings) KeepRefreshToken() config.BoolKnob {
	return config.DefineBool("HTTP_API_CONNECTOR_"+s.id+"_KEEP_REFRESH_TOKEN", false, config.Reconfig,
		"Keep renewing with the refresh token from the user's original grant and ignore any new one the provider returns. For a provider that issues a new refresh token on each renewal and then refuses it, as the OA4MP 5.3 token issuer does. Leave it false for any other provider: one that rotates refresh tokens may revoke the whole grant when an old token is reused.")
}

// Enabled is HTTP_API_CONNECTOR_<instance>_ENABLED.
//
// Whether the connector is offered at all. Default true, so a
// connector is turned off by setting this rather than by removing its
// configuration.
func (s ConnectorSettings) Enabled() config.BoolKnob {
	return config.DefineBool("HTTP_API_CONNECTOR_"+s.id+"_ENABLED", true, config.Reconfig,
		"Whether the connector is offered at all. Default true, so a connector is turned off by setting this rather than by removing its configuration.")
}

// DataSourceSettings names the DataSource settings of one instance.
//
// A collection in a Pelican federation that users of this server can
// list, through GET /api/v1/data/<name>/list and the list_data MCP
// tool. Without a CONNECTOR, listing is anonymous, so only public data
// can be listed.
type DataSourceSettings struct{ id string }

// DataSource returns the settings of one DataSource instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func DataSource(instance string) DataSourceSettings {
	return DataSourceSettings{config.InstanceID(instance)}
}

// DataSourceInstances is the parameter naming every DataSource that exists.
var DataSourceInstances = config.DefineCommaList("HTTP_API_DATA_SOURCES", nil, config.Reconfig,
	"Names the data sources this server lists on its users' behalf. Each is then configured by the HTTP_API_DATA_SOURCE_<instance>_* settings.")

// Federation is HTTP_API_DATA_SOURCE_<instance>_FEDERATION.
//
// The discovery host of the federation, such as osg-htc.org for the
// OSDF.
func (s DataSourceSettings) Federation() config.StringKnob {
	return config.DefineString("HTTP_API_DATA_SOURCE_"+s.id+"_FEDERATION", "", config.Reconfig,
		"The discovery host of the federation, such as osg-htc.org for the OSDF.")
}

// Root is HTTP_API_DATA_SOURCE_<instance>_ROOT.
//
// The collection a listing starts at and cannot go above, such as
// /ospool/uc-shared/public. It may be a template: {user} expands to
// the authenticated caller and {initial} to the first letter of that
// name, so a per-user area can be written /ospool/ap40/data/{user}.
func (s DataSourceSettings) Root() config.StringKnob {
	return config.DefineString("HTTP_API_DATA_SOURCE_"+s.id+"_ROOT", "", config.Reconfig,
		"The collection a listing starts at and cannot go above, such as /ospool/uc-shared/public. It may be a template: {user} expands to the authenticated caller and {initial} to the first letter of that name, so a per-user area can be written /ospool/ap40/data/{user}.")
}

// Connector is HTTP_API_DATA_SOURCE_<instance>_CONNECTOR.
//
// An oauth2 connector, one of HTTP_API_CONNECTORS such as site:ospool,
// whose token this source is listed with: each caller's own, so they
// see what their token allows. A caller who has not connected that
// account is told to. Unset lists anonymously.
func (s DataSourceSettings) Connector() config.StringKnob {
	return config.DefineString("HTTP_API_DATA_SOURCE_"+s.id+"_CONNECTOR", "", config.Reconfig,
		"An oauth2 connector, one of HTTP_API_CONNECTORS such as site:ospool, whose token this source is listed with: each caller's own, so they see what their token allows. A caller who has not connected that account is told to. Unset lists anonymously.")
}

// InteractiveProfileSettings names the InteractiveProfile settings of one instance.
//
// A named launch of one interactive application -- its image and
// resources, and who is offered it -- listed by GET
// /api/v1/interactive/profiles and started by naming it in the
// application's launch request. A profile is the whole launch: a
// request naming it must leave image, cpus, memory_mb, disk_mb, gpus,
// the GPU constraints and submit_lines out, or at zero or empty, and
// what the profile leaves unset gets the server's default. A profile
// whose settings are not valid is left out, with an error in the log
// naming the setting; the others still load.
type InteractiveProfileSettings struct{ id string }

// InteractiveProfile returns the settings of one InteractiveProfile instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func InteractiveProfile(instance string) InteractiveProfileSettings {
	return InteractiveProfileSettings{config.InstanceID(instance)}
}

// InteractiveProfileInstances is the parameter naming every InteractiveProfile that exists.
var InteractiveProfileInstances = config.DefineCommaList("HTTP_API_INTERACTIVE_PROFILES", nil, config.Reconfig,
	"Names the interactive session profiles this access point offers, in the order they are listed. Each is then configured by the HTTP_API_INTERACTIVE_PROFILE_<instance>_* settings. A profile's id is its name lower-cased: letters, digits, '-' and '_'.")

// Type is HTTP_API_INTERACTIVE_PROFILE_<instance>_TYPE.
//
// The interactive application the profile starts: jupyter, vscode,
// desktop or terminal. Required. A profile is not offered while its
// application is turned off.
func (s InteractiveProfileSettings) Type() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_TYPE", "", config.Reconfig,
		"The interactive application the profile starts: jupyter, vscode, desktop or terminal. Required. A profile is not offered while its application is turned off.")
}

// Label is HTTP_API_INTERACTIVE_PROFILE_<instance>_LABEL.
//
// What the profile is called on the launch page. Required.
func (s InteractiveProfileSettings) Label() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_LABEL", "", config.Reconfig,
		"What the profile is called on the launch page. Required.")
}

// Description is HTTP_API_INTERACTIVE_PROFILE_<instance>_DESCRIPTION.
//
// One sentence saying what the profile is for.
func (s InteractiveProfileSettings) Description() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_DESCRIPTION", "", config.Reconfig,
		"One sentence saying what the profile is for.")
}

// Image is HTTP_API_INTERACTIVE_PROFILE_<instance>_IMAGE.
//
// The container image, for an application that takes one (jupyter,
// vscode, desktop). A bare name is given docker://, as the launch
// request's image is; whitespace is refused. It takes precedence over
// HTTP_API_VSCODE_IMAGE and HTTP_API_DESKTOP_IMAGE. Unset runs the
// application's default image; a desktop profile with neither this nor
// HTTP_API_DESKTOP_IMAGE is left out.
func (s InteractiveProfileSettings) Image() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_IMAGE", "", config.Reconfig,
		"The container image, for an application that takes one (jupyter, vscode, desktop). A bare name is given docker://, as the launch request's image is; whitespace is refused. It takes precedence over HTTP_API_VSCODE_IMAGE and HTTP_API_DESKTOP_IMAGE. Unset runs the application's default image; a desktop profile with neither this nor HTTP_API_DESKTOP_IMAGE is left out.")
}

// CPUs is HTTP_API_INTERACTIVE_PROFILE_<instance>_CPUS.
//
// CPU cores requested.
func (s InteractiveProfileSettings) CPUs() config.IntKnob {
	return config.DefineInt("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_CPUS", 0, config.Reconfig,
		"CPU cores requested.")
}

// Memory is HTTP_API_INTERACTIVE_PROFILE_<instance>_MEMORY.
//
// Memory requested, read as request_memory is: a bare number is MB,
// and K, M, G or T scale it.
func (s InteractiveProfileSettings) Memory() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_MEMORY", "", config.Reconfig,
		"Memory requested, read as request_memory is: a bare number is MB, and K, M, G or T scale it.")
}

// Disk is HTTP_API_INTERACTIVE_PROFILE_<instance>_DISK.
//
// Scratch disk requested, in MB, with the same units as MEMORY.
func (s InteractiveProfileSettings) Disk() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_DISK", "", config.Reconfig,
		"Scratch disk requested, in MB, with the same units as MEMORY.")
}

// Gpus is HTTP_API_INTERACTIVE_PROFILE_<instance>_GPUS.
//
// GPUs requested, for an application that takes them (jupyter,
// terminal).
func (s InteractiveProfileSettings) Gpus() config.IntKnob {
	return config.DefineInt("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_GPUS", 0, config.Reconfig,
		"GPUs requested, for an application that takes them (jupyter, terminal).")
}

// Groups is HTTP_API_INTERACTIVE_PROFILE_<instance>_GROUPS.
//
// Group(s) whose members may see and launch the profile, read as
// HTTP_API_SITE_APP_<instance>_GROUPS is: comma-separated, or a JSON
// array; "*" is every signed-in user. A value naming no group leaves
// the profile out. It decides who is offered the preset, not who may
// use what the preset selects: any user can submit a job with the same
// image, requests and submit lines. Restrict those with HTCondor
// policy (START expressions, schedd submit transforms).
func (s InteractiveProfileSettings) Groups() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_GROUPS", "", config.Reconfig,
		"Group(s) whose members may see and launch the profile, read as HTTP_API_SITE_APP_<instance>_GROUPS is: comma-separated, or a JSON array; \"*\" is every signed-in user. A value naming no group leaves the profile out. It decides who is offered the preset, not who may use what the preset selects: any user can submit a job with the same image, requests and submit lines. Restrict those with HTCondor policy (START expressions, schedd submit transforms).")
}

// ExtraSubmit is HTTP_API_INTERACTIVE_PROFILE_<instance>_EXTRA_SUBMIT.
//
// Submit-file lines added to every session the profile starts, after
// HTTP_API_INTERACTIVE_EXTRA_SUBMIT. Operator-only configuration,
// spliced in as written. Not shown to users. A block that
// HTTP_API_SUBMIT_FILE_OVERRIDES would refuse leaves the profile out.
func (s InteractiveProfileSettings) ExtraSubmit() config.StringKnob {
	return config.DefineString("HTTP_API_INTERACTIVE_PROFILE_"+s.id+"_EXTRA_SUBMIT", "", config.Reconfig,
		"Submit-file lines added to every session the profile starts, after HTTP_API_INTERACTIVE_EXTRA_SUBMIT. Operator-only configuration, spliced in as written. Not shown to users. A block that HTTP_API_SUBMIT_FILE_OVERRIDES would refuse leaves the profile out.")
}

// PickerSettings names the Picker settings of one instance.
//
// A file chooser the submit page offers, so a user can pick input
// files out of a connected account instead of uploading them.
// HTTP_API_PICKERS names the choosers that exist; a chooser is
// configured by the settings below with its name folded in, e.g.
// HTTP_API_PICKER_LAB_A_API_KEY for the chooser named lab-a.
type PickerSettings struct{ id string }

// Picker returns the settings of one Picker instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func Picker(instance string) PickerSettings {
	return PickerSettings{config.InstanceID(instance)}
}

// PickerInstances is the parameter naming every Picker that exists.
var PickerInstances = config.DefineCommaList("HTTP_API_PICKERS", nil, config.Reconfig,
	"Names the file choosers this access point offers. Each is then configured by the HTTP_API_PICKER_<instance>_* settings.")

// Provider is HTTP_API_PICKER_<instance>_PROVIDER.
//
// Which shipped chooser to run. Defaults to the chooser's own name, so
// the common case needs one line.
func (s PickerSettings) Provider() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_PROVIDER", "", config.Reconfig,
		"Which shipped chooser to run. Defaults to the chooser's own name, so the common case needs one line.")
}

// Connector is HTTP_API_PICKER_<instance>_CONNECTOR.
//
// The connector whose credential the chooser shows files with. Without
// one the chooser is not offered.
func (s PickerSettings) Connector() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_CONNECTOR", "", config.Reconfig,
		"The connector whose credential the chooser shows files with. Without one the chooser is not offered.")
}

// APIKey is HTTP_API_PICKER_<instance>_API_KEY.
//
// The provider's developer key, where its chooser needs one to run in
// the browser. Holds or names a credential: keep it readable only by
// the account the server runs as.
func (s PickerSettings) APIKey() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_API_KEY", "", config.Reconfig,
		"The provider's developer key, where its chooser needs one to run in the browser. Holds or names a credential: keep it readable only by the account the server runs as.")
}

// AppID is HTTP_API_PICKER_<instance>_APP_ID.
//
// The provider's application id, where its chooser needs one alongside
// the developer key.
func (s PickerSettings) AppID() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_APP_ID", "", config.Reconfig,
		"The provider's application id, where its chooser needs one alongside the developer key.")
}

// Origin is HTTP_API_PICKER_<instance>_ORIGIN.
//
// The origin the chooser is loaded from, when it is not the provider's
// default.
func (s PickerSettings) Origin() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_ORIGIN", "", config.Reconfig,
		"The origin the chooser is loaded from, when it is not the provider's default.")
}

// Source is HTTP_API_PICKER_<instance>_SOURCE.
//
// For a pelican chooser, the data source it browses, one of
// HTTP_API_DATA_SOURCES. Defaults to the chooser's own name.
func (s PickerSettings) Source() config.StringKnob {
	return config.DefineString("HTTP_API_PICKER_"+s.id+"_SOURCE", "", config.Reconfig,
		"For a pelican chooser, the data source it browses, one of HTTP_API_DATA_SOURCES. Defaults to the chooser's own name.")
}

// SiteAppSettings names the SiteApp settings of one instance.
//
// A lab's own web interface, published to the people it belongs to.
// Each bundle in HTTP_API_SITE_APPS_DIR is configured by the settings
// below with its id folded in, e.g. HTTP_API_SITE_APP_CRYOEM_GROUPS
// for the bundle cryoem. GROUPS is what declares an app: a bundle
// nobody has given groups to is not published. A bundle may also
// declare settings of its own in its app.yaml; each is read as
// HTTP_API_SITE_APP_<ID>_<NAME>, re-read on every reconfigure, and
// handed to the app's pages.
type SiteAppSettings struct{ id string }

// SiteApp returns the settings of one SiteApp instance. The name is
// folded into the parameter form here, once, so no caller repeats it.
func SiteApp(instance string) SiteAppSettings {
	return SiteAppSettings{config.InstanceID(instance)}
}

// Groups is HTTP_API_SITE_APP_<instance>_GROUPS.
//
// Group(s) whose members this app is published to. An app with none is
// not published at all -- an empty value is far more often a mistake
// than a deliberate "nobody".
func (s SiteAppSettings) Groups() config.CommaListKnob {
	return config.DefineCommaList("HTTP_API_SITE_APP_"+s.id+"_GROUPS", nil, config.Reconfig,
		"Group(s) whose members this app is published to. An app with none is not published at all -- an empty value is far more often a mistake than a deliberate \"nobody\".")
}

// Home is HTTP_API_SITE_APP_<instance>_HOME.
//
// Whether this app is what its people land on instead of the
// dashboard.
func (s SiteAppSettings) Home() config.BoolKnob {
	return config.DefineBool("HTTP_API_SITE_APP_"+s.id+"_HOME", false, config.Reconfig,
		"Whether this app is what its people land on instead of the dashboard.")
}

// Enabled is HTTP_API_SITE_APP_<instance>_ENABLED.
//
// Whether the app is served. Default true when the setting is present
// at all, so an app is turned off by setting this to false rather than
// by removing its groups.
func (s SiteAppSettings) Enabled() config.BoolKnob {
	return config.DefineBool("HTTP_API_SITE_APP_"+s.id+"_ENABLED", true, config.Reconfig,
		"Whether the app is served. Default true when the setting is present at all, so an app is turned off by setting this to false rather than by removing its groups.")
}

// Name is HTTP_API_SITE_APP_<instance>_NAME.
//
// What the app is called in the navigation, instead of its bundle id.
func (s SiteAppSettings) Name() config.StringKnob {
	return config.DefineString("HTTP_API_SITE_APP_"+s.id+"_NAME", "", config.Reconfig,
		"What the app is called in the navigation, instead of its bundle id.")
}

// Description is HTTP_API_SITE_APP_<instance>_DESCRIPTION.
//
// One line about the app, shown beside its name.
func (s SiteAppSettings) Description() config.StringKnob {
	return config.DefineString("HTTP_API_SITE_APP_"+s.id+"_DESCRIPTION", "", config.Reconfig,
		"One line about the app, shown beside its name.")
}

// Icon is HTTP_API_SITE_APP_<instance>_ICON.
//
// The icon shown beside the app's name.
func (s SiteAppSettings) Icon() config.StringKnob {
	return config.DefineString("HTTP_API_SITE_APP_"+s.id+"_ICON", "", config.Reconfig,
		"The icon shown beside the app's name.")
}

// All is every declared knob -- the settings above and each family's
// enumerating parameter -- for the configuration reference and for tests
// that check the table against the code. A family's per-instance settings
// are not here: they have no name until an instance does.
var All = []config.Knob{
	AccountDirectory.Knob,
	Advertise.Knob,
	Annex.Knob,
	AnyUserReadGroups.Knob,
	AnyUserReadUsers.Knob,
	AnyUserWriteGroups.Knob,
	AnyUserWriteUsers.Knob,
	APIKeyEntitlementTTL.Knob,
	APAssignment.Knob,
	APAssignmentDefault.Knob,
	APAssignmentMapfile.Knob,
	APAssignmentRESTTokenFile.Knob,
	APAssignmentRESTURL.Knob,
	APAssignmentStaleSeconds.Knob,
	BaseURL.Knob,
	BuildDefaultCPUs.Knob,
	BuildDefaultDiskMB.Knob,
	BuildDefaultMemoryMB.Knob,
	BuildExtraSubmit.Knob,
	BuildMaxCPUs.Knob,
	BuildMaxDiskMB.Knob,
	BuildMaxMemoryMB.Knob,
	BuildRequirements.Knob,
	BuildStagingBase.Knob,
	BulkFreshSeconds.Knob,
	CCBLearnedTTL.Knob,
	CCBStreaming.Knob,
	ClientDir.Knob,
	CommandListenAddr.Knob,
	ConnectorCreddKeepalive.Knob,
	ConnectorOutputSweepInterval.Knob,
	ConnectorPrefix.Knob,
	CreddAddress.Knob,
	DagmanEnvironment.Knob,
	DagmanPath.Knob,
	DBMirrorAddress.Knob,
	DBMirrorMaxLimit.Knob,
	DBMirrorMaxProjectedLimit.Knob,
	DBMirrorName.Knob,
	DBMirrorRequired.Knob,
	DBMirrorTokenSubject.Knob,
	DBPath.Knob,
	DesktopImage.Knob,
	DesktopVMImage.Knob,
	EnableIDP.Knob,
	EnableMCP.Knob,
	GenericOsUsers.Knob,
	GenericOsUsersKnob.Knob,
	GenericOsUserQuarantine.Knob,
	GroupSource.Knob,
	HubAddress.Knob,
	HubFailAfter.Knob,
	HubName.Knob,
	HubSettleSeconds.Knob,
	HubSwitchMargin.Knob,
	HubSwitchSeconds.Knob,
	IdempotencyKeyCheck.Knob,
	IdempotencyKeyHistoryWindow.Knob,
	IdempotencyKeyRetention.Knob,
	IdempotencyKeyTimeout.Knob,
	IdentityMap.Knob,
	IdentityMapPasswdFile.Knob,
	IdentityMapRequirements.Knob,
	IdentityMapStripDomain.Knob,
	IdentityMapTTL.Knob,
	IdleTimeout.Knob,
	IDPAccessTokenLifespan.Knob,
	IDPIssuer.Knob,
	IDPRefreshTokenLifespan.Knob,
	InteractiveDesktop.Knob,
	InteractiveExtraSubmit.Knob,
	InteractiveJupyter.Knob,
	InteractiveRequirements.Knob,
	InteractiveTerminal.Knob,
	InteractiveVSCode.Knob,
	JobAPToken.Knob,
	JobAPTokenLifetime.Knob,
	JobFileShareMaxBytes.Knob,
	JobIDTokenGroups.Knob,
	JobIDTokenMaxLifetime.Knob,
	JobIDTokenScopes.Knob,
	JobIDCodec.Knob,
	JobQueueLog.Knob,
	JupyterKernelIdleSec.Knob,
	JupyterMaxLifetimeSec.Knob,
	JupyterReconnectGraceSec.Knob,
	JupyterStartGraceSec.Knob,
	JupyterWorkDir.Knob,
	KEKFile.Knob,
	Listen.Knob,
	ListenAddr.Knob,
	LLMAPIKeyFile.Knob,
	LLMAPIURL.Knob,
	LLMAuthScheme.Knob,
	LLMModel.Knob,
	LLMOperatorInstructionsFile.Knob,
	Log.Knob,
	MCPAccessGroup.Knob,
	MCPAccessGroups.Knob,
	MCPAccessUsers.Knob,
	MCPAdminGroup.Knob,
	MCPBaseURL.Knob,
	MCPCIMD.Knob,
	MCPCIMDAllowedHosts.Knob,
	MCPConfirmRemoveOver.Knob,
	MCPConfirmSubmitOver.Knob,
	MCPDCR.Knob,
	MCPDisabledTools.Knob,
	MCPListenAddr.Knob,
	MCPMaxRequestDuration.Knob,
	MCPOAuth2.Knob,
	MCPReadGroup.Knob,
	MCPReadGroups.Knob,
	MCPReadOnly.Knob,
	MCPReadUsers.Knob,
	MCPRedactDisabledRules.Knob,
	MCPRedactSecrets.Knob,
	MCPSkillsDir.Knob,
	MCPSkillsReloadInterval.Knob,
	MCPSuperuserGroup.Knob,
	MCPTokenExchangeIssuers.Knob,
	MCPTransport.Knob,
	MCPWatchMaxWait.Knob,
	MCPWriteGroup.Knob,
	MCPWriteGroups.Knob,
	MCPWriteUsers.Knob,
	MetricsPublic.Knob,
	MultiAPStale.Knob,
	OAuth2AccessTokenLifespan.Knob,
	OAuth2AuthURL.Knob,
	OAuth2ClientID.Knob,
	OAuth2ClientSecretFile.Knob,
	OAuth2DBPath.Knob,
	OAuth2GroupsClaim.Knob,
	OAuth2IDP.Knob,
	OAuth2Issuer.Knob,
	OAuth2MaxGrantLifetime.Knob,
	OAuth2RedirectURL.Knob,
	OAuth2RefreshTokenLifespan.Knob,
	OAuth2Requirements.Knob,
	OAuth2RevocationOracles.Knob,
	OAuth2Scopes.Knob,
	OAuth2TokenURL.Knob,
	OAuth2UserinfoURL.Knob,
	OAuth2UsernameClaim.Knob,
	OsUserMinUid.Knob,
	OTelEndpoint.Knob,
	OTelSampleRatio.Knob,
	PingInterval.Knob,
	PlacementdName.Knob,
	PlacementCollectorHost.Knob,
	PlacementDeviceClients.Knob,
	PlacementDisable.Knob,
	PlacementDisplayNameClaims.Knob,
	PlacementIdentityClaims.Knob,
	PlacementPrefillDomains.Knob,
	PlacementRequestRetention.Knob,
	PlacementScheddHost.Knob,
	PlacementTokenLifetime.Knob,
	PoolQueryExtraAttrs.Knob,
	PoolQueryIdentity.Knob,
	PprofListenAddr.Knob,
	ProjectLeadsFile.Knob,
	ProjectLeadsGroup.Knob,
	ProjectMemberMaxDuration.Knob,
	ProvisionalDefaultDuration.Knob,
	ProvisionalGroup.Knob,
	ProvisionalMaxDuration.Knob,
	ReadTimeout.Knob,
	RequiredCredentials.Knob,
	Reservations.Knob,
	ReservationClaims.Knob,
	ReservationEPConstraint.Knob,
	ReservationStampBudget.Knob,
	RESTStats.Knob,
	RuntimeEstimateBackfill.Knob,
	RuntimeEstimateInterval.Knob,
	SandboxCacheDir.Knob,
	SandboxCacheMB.Knob,
	SandboxMaxGB.Knob,
	ScheddAdminIdentity.Knob,
	ScheddConstraint.Knob,
	ScimAPIKeyMaxLifetime.Knob,
	ScimEnable.Knob,
	ScimGroups.Knob,
	ScimMaxResults.Knob,
	ScimMirror.Knob,
	ScimMirrorMaxStaleness.Knob,
	ScimProtectedUsers.Knob,
	ScimUidDomain.Knob,
	ServiceKeyMaxLifetime.Knob,
	SessionIdleTimeout.Knob,
	SessionMaxLifetime.Knob,
	SharedPort.Knob,
	SharedPortAddress.Knob,
	SigningKey.Knob,
	SiteAgent.Knob,
	SiteAgentCacheLimit.Knob,
	SiteAgentDir.Knob,
	SiteAgentGroups.Knob,
	SiteAgentHoldAfter.Knob,
	SiteAgentLease.Knob,
	SiteAgentMaxActiveJobs.Knob,
	SiteAgentMaxClusters.Knob,
	SiteAgentMaxClustersPerUser.Knob,
	SiteAgentMaxInputBytes.Knob,
	SiteAgentMaxPendingEnrollments.Knob,
	SiteAgentMaxPendingTasks.Knob,
	SiteAgentMaxTransfers.Knob,
	SiteAgentMaxTransfersPerUser.Knob,
	SiteAgentMinVersion.Knob,
	SiteAppsDir.Knob,
	SiteAppsGitHub.Knob,
	SiteAppsReloadInterval.Knob,
	SiteAppsUpload.Knob,
	SpoolBufferDir.Knob,
	SpoolMaxUploadBytes.Knob,
	SSHCAKeyFile.Knob,
	SSHGatewayAddress.Knob,
	SSHGatewayHost.Knob,
	SSHGatewayIssuer.Knob,
	SSHGatewayLockoutDisable.Knob,
	SSHGatewayLockoutMaxTime.Knob,
	SSHGatewayLockoutNetThreshold.Knob,
	SSHGatewayLockoutThreshold.Knob,
	SSHGatewayLockoutTime.Knob,
	SSHGatewayLockoutTrusted.Knob,
	SSHGatewayLockoutWindow.Knob,
	SSHGatewaySessionCPUs.Knob,
	SSHGatewaySessionDiskMB.Knob,
	SSHGatewaySessionMemoryMB.Knob,
	SSHHostKeyFile.Knob,
	SSHToJob.Knob,
	SubmitFileDefaults.Knob,
	SubmitFileOverrides.Knob,
	SuperuserFallbackIdentity.Knob,
	SuperuserGroup.Knob,
	TemplateGlobalPath.Knob,
	TLSCACert.Knob,
	TLSCert.Knob,
	TLSKey.Knob,
	TokenRequireProject.Knob,
	TokenRetention.Knob,
	ToolStatsFlushInterval.Knob,
	ToolStatsMaxLabelValues.Knob,
	ToolStatsMaxSeries.Knob,
	ToolStatsOmitUser.Knob,
	TrustedProxies.Knob,
	UpstreamRefresh.Knob,
	UserHeader.Knob,
	UserHeaderTrustedProxies.Knob,
	UserHeaderTrustAny.Knob,
	UtilizationMaxJobs.Knob,
	VSCodeImage.Knob,
	Webhooks.Knob,
	WebhookFanoutLimit.Knob,
	WebUIAccessGroup.Knob,
	WebUIAccessGroups.Knob,
	WebUIAccessUsers.Knob,
	WebUIAdminGroup.Knob,
	WebUIAppOnlyGroup.Knob,
	WebUIBrandingDir.Knob,
	WebUICustomCSS.Knob,
	WebUIFavicon.Knob,
	WebUIFooterLogos.Knob,
	WebUIPrivacyFile.Knob,
	WebUIPrivacyURL.Knob,
	WebUISiteName.Knob,
	WebUISiteTagline.Knob,
	WebUITermsFile.Knob,
	WebUITermsURL.Knob,
	WriteTimeout.Knob,
	AnnexCEInstances.Knob,
	ConnectorInstances.Knob,
	DataSourceInstances.Knob,
	InteractiveProfileInstances.Knob,
	PickerInstances.Knob,
}

// Obsolete maps each obsolete setting to the setting that replaces
// it, or to the empty string where nothing single replaces it. It is
// what the reference leaves out and what a test checks stays out of
// the documentation; a daemon can also use it to report a setting an
// operator still has in their configuration.
var Obsolete = map[string]string{
	"HTTP_API_LISTEN":              "HTTP_API_LISTEN_ADDR",
	"HTTP_API_MCP_ACCESS_GROUP":    "HTTP_API_MCP_ACCESS_GROUPS",
	"HTTP_API_MCP_ADMIN_GROUP":     "HTTP_API_ANYUSER_READ_GROUPS",
	"HTTP_API_MCP_READ_GROUP":      "HTTP_API_MCP_READ_GROUPS",
	"HTTP_API_MCP_SUPERUSER_GROUP": "HTTP_API_ANYUSER_WRITE_GROUPS",
	"HTTP_API_MCP_WRITE_GROUP":     "HTTP_API_MCP_WRITE_GROUPS",
	"HTTP_API_WEBUI_ACCESS_GROUP":  "HTTP_API_WEBUI_ACCESS_GROUPS",
}
