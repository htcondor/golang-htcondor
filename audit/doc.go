// Package audit keeps a daemon's audit trail: a durable journal of the
// security events cedar reports (handshakes, authentication, sessions,
// authorization) and of application events, one record per line.
//
// # Records
//
// Each record is one line of new-ClassAd text, "[ ... ]" and a newline.
// Every record carries StreamId, Seq (1, 2, 3, ... within the stream),
// PrevHash, Time (Unix nanoseconds) and Type, and the daemon's Host, Subsys
// and DaemonName. The rest follow the event: Outcome, Reason, Error,
// Direction, Peer, Stage, Opening, SessionRef, SessionPeer, Command,
// CommandName, Levels, Limits, AuthMethod, CryptoMethod, Authenticated,
// Encrypted, AuthenticatedAs, User, a nested Credential ad, Expires and
// Credential Expires (Unix seconds), Lease (seconds) and ValidCommands.
// Application events carry Actor, OnBehalfOf, Target, Subject and a nested
// Details ad. An attribute that would be zero or empty is left out.
//
// Opening is on a handshake.failed at Stage "command" when the peer sent
// anything: the first bytes it sent, at most eight, as lowercase hex
// ("474554202f204854" for "GET / HT"). Hex keeps arbitrary bytes exact,
// where a string would not.
//
// A session id is never written. SessionRef is a keyed hash of it (see
// cedar's audit.SessionRef), so the events of one session join without the
// id, which a peer could use to resume the session.
//
// # Hash chain
//
// PrevHash is the hex SHA-256 of the previous line's exact bytes, newline
// included; the first record of a stream hashes its StreamId instead.
// Verify checks the chain without any canonical ClassAd form: it hashes
// each line and compares the next line's PrevHash. A removed, altered or
// reordered line, or a missing file, breaks the chain where it happened.
//
// # Rotation and expiry
//
// When the active file reaches its size limit, the writer appends an
// audit.rotated record with Position "end", the file's RotationSeq (1 for
// the stream's first rotation), FirstSeq, LastSeq (the rotation record's
// own Seq) and FileHash, the SHA-256 of every byte before that line. It
// renames the file to <name>.<RotationSeq>, opens a new active file whose
// first record is audit.rotated with Position "start" and the same
// RotationSeq, naming the Predecessor, and compresses the rotated file in
// the background, as Options.Compression says: to <name>.<RotationSeq>.zst
// with zstd (the default; read it with zstdcat), or to
// <name>.<RotationSeq>.gz with gzip (read it with zcat). The compressed
// file is synced and renamed into place before the plain file is removed.
// Reader, Verify and AUDIT_READ read plain, zstd and gzip files in any mix.
// When more than MaxNum rotated files exist, the oldest is deleted and an
// audit.expired record names it and its Seq range. These are ordinary
// chained records. A RotationSeq is never used twice: if the rename fails,
// the file stays active and the next rotation takes the next number.
//
// # Discontinuities
//
// Before each batch the writer checks that the path still names the file
// it has open and that the file is the size it left it. If the file was
// moved, replaced, truncated or appended to from outside, the writer opens
// the path afresh and records audit.discontinuity with what it Found.
//
// On Open, the writer continues the stream from the active file's last
// complete record. A partial last line, or lines after the last record that
// are not records, are skipped: the writer ends them with a newline and
// records audit.discontinuity with SkippedBytes, the bytes after the last
// record including that newline. If the active file holds no record, the
// writer continues from the newest rotated file; if none is readable, it
// starts a new stream with a new StreamId, whose first record is
// audit.discontinuity naming the PrevStreamId when one is known. If the
// active file ends with a closing audit.rotated record (a crash between it
// and the rename), the writer completes that rotation; if the newest
// rotated file was renamed but no new file started, it starts one.
//
// A write that fails loses the records it did not complete. The writer
// takes the chain back to the last record in the file, and the next batch
// starts with audit.discontinuity (Found "write_error") naming the lost Seq
// range in LostFirstSeq and LostLastSeq; those Seq are never reused. Lost
// events are counted and written as audit.dropped with Reason
// "write_error", and drop counts carried by lost records are written again.
//
// # Queue and overflow
//
// Record and RecordApp never block. They put the event on a bounded queue
// that one writer goroutine drains in batches, syncing the file after each
// batch. Each event type has a priority (PriorityOf). A full queue drops by
// priority. Low-priority events are sampled: each is kept with probability
// 2^-k, and when the queue is full, k goes up by one and each queued
// low-priority event (and an incoming one) is kept with probability 1/2,
// until there is room. k returns to 0 once no low-priority event is
// queued. A low-priority record written while k > 0 carries SampleWeight =
// 2^k, so the weights of those written sum to an unbiased count of those
// that arrived. With no low-priority event queued, an incoming event is
// dropped. Drops
// are counted by type and priority, and the counts are written next as an
// audit.dropped record. The counts live outside the queue, so the
// notification is never itself dropped.
//
// Failure and denial events from unauthenticated peers are rate-limited per
// (peer host, Reason) with a token bucket (Options.RateLimit and RateBurst;
// AUDIT_RATE_LIMIT and AUDIT_RATE_BURST); the excess becomes counts in an
// audit.dropped record naming the peer. When there are too many peers to
// track, new ones share a bucket per Reason. Events from authenticated sessions
// are never rate-limited. authz.allowed events are recorded only for the
// configured CommandLevels, and counted otherwise.
//
// Strings are written with NUL as U+2400 and invalid UTF-8 as U+FFFD, so
// every line parses. An attribute that still cannot be written is kept
// hex-encoded in Unencodable.
//
// # Application events
//
// An application event (AppEvent, recorded with RecordApp; AppRecorder is
// the interface) has a Type starting "app.". Actor is who acted,
// OnBehalfOf the identity they acted as or for, Target whose resource it
// was, and Subject what was touched. Outcome is "success", "failure" (the
// action was attempted and failed, or the server refused a request it
// could not attribute) or "denied" (a policy refused it). Peer is the
// client's address when there is a client. Reason is a stable code;
// Details carry the rest. No event holds a token, an API key's secret, a
// cookie, a password, a device user code or a command's text.
//
// The web API (htcondor-api) records these types:
//
//   - app.superuser.mode: superuser mode armed or disarmed (Details.Action);
//     OnBehalfOf is the identity it acts as, and Reason
//     "no_longer_permitted" when the server disarmed it.
//   - app.superuser.action: an action on another user's job under
//     superuser mode or as a project lead. Actor is the person, OnBehalfOf
//     the identity the schedd saw, Target the job's owner, Subject the job.
//   - app.superuser.refused: a project lead refused ("no_such_job",
//     "outside_led_project", "target_refused"), or a job application
//     refused while the mode is on ("job_app_while_armed").
//   - app.apikey.created, app.apikey.revoked: Subject is the key id.
//   - app.apikey.used: a key authenticated a request; at most once an
//     hour per key and client address.
//   - app.apikey.entitlement: a key's entitlement scopes withheld
//     ("creator_not_entitled", "unconfirmed"); at most once an hour per
//     key and reason.
//   - app.consent: a person approved (success) or denied (denied) a
//     client's request for access, or the server refused the attempt
//     (failure: "stale_form", "rate_limited"). Details.Flow is
//     "authorize", "device", "placement_device" or "ssh_login"; Subject
//     is the client id.
//   - app.oauth.grant_revoked: by an administrator ("admin"), by the user
//     ("user"), or by the server's re-authorization policy ("policy", with
//     no Actor). app.oauth.grant_changed: an administrator changed a
//     grant's scopes.
//   - app.oauth.client_changed: an administrator changed an OAuth2
//     client's scopes or grant types; Subject is the client id, Details
//     carry WasScopes and NowScopes, or WasGrantTypes and NowGrantTypes,
//     for what changed.
//   - app.token.issued, app.token.revoked: Details.Kind is "job_idtoken"
//     or "job_ap_token" (with their Jti), "placement_token", "ssh_certificate" or
//     "connector_token" (at most once an hour per user and connector).
//   - app.identity.mapped: a sign-in through the placementd mapping; Actor
//     is the external identity, Target the account.
//   - app.session.signin: an SSO sign-in's end. Actor is the local account
//     ("" when the sign-in maps to none), Peer the client, Subject the
//     OAuth2 client for a sign-in that authorizes one. Details: Flow
//     ("browser", "authorize"), Issuer, IdPSubject, Session ("full",
//     "placement_only"), PlacementIdentity, Mapping ("placementd"),
//     IdPError. Reasons: "sso_not_configured", "idp_refused",
//     "incomplete_callback", "invalid_state", "browser_mismatch",
//     "code_exchange_failed", "userinfo_failed", "no_subject",
//     "mapping_failed", "session_failed" (failure); "login_requirements"
//     (HTTP_API_OAUTH2_REQUIREMENTS), "unmapped_identity", "group_policy"
//     (denied). A failure before the provider named anybody is recorded
//     at most once a minute per reason and address.
//   - app.session.signout: a session ended by sign-out; Actor is its user.
//   - app.session.upgraded, app.session.ended: a placement-only session
//     replaced with a full one; a placementd session ended because its
//     identity no longer maps to its account.
//   - app.request.refused: a request refused before anyone was identified
//     ("cross_site", "untrusted_user_header_source", "unauthenticated"
//     for a /api/v1 request answered 401 or 403, "mcp_invalid_token"; at
//     most once a minute per reason and address), or routed to an access
//     point that disables the caller ("access_point_disables_caller").
//   - app.api.request: an authenticated /api/v1 request. Subject is the
//     job id of a job route. Details: Method, Route (the route template,
//     never the path or query), Status, DurationMs, Auth
//     ("session_cookie", "oauth", "api_key", "htcondor_token",
//     "user_header"), Client, ClientID (an OAuth2 client). Outcome is
//     denied for 401 and 403 and failure for other statuses from 400. A
//     GET or HEAD is recorded at most once a minute per actor, client,
//     route, job, address and status; Details.Repeats counts the ones held
//     back since the last.
//   - app.mcp.initialize: an MCP session's initialize, on either
//     transport. Details: ClientName, ClientVersion, ClientProtocolVersion,
//     ProtocolVersion (negotiated), Transport ("builtin", "sdk"), Auth
//     ("oauth", "htcondor_token"), ClientID.
//   - app.mcp.tool_call: one MCP tools/call. Details: Tool, IsError,
//     DurationMs, TraceID, Client, Transport, Auth, ClientID, Args (the
//     argument names), ArgValues (values of identifier arguments only:
//     job_id, job_ids, cluster, cluster_id, proc, proc_id, schedd,
//     access_point, ap, watch_id, session, service). Subject is the job it
//     names. Reasons: "tool_error", "unknown_tool", "invalid_params"
//     (failure), "refused" (denied: disabled, read-only, outside the
//     granted scopes, or stopped by the built-in transport's scope gate),
//     "awaiting_person" (success: the call asked for confirmation).
//   - app.stream.ended: a watch or stream ended because its caller may no
//     longer read it ("privilege_lapsed").
//   - app.job.exec: the MCP exec_in_job tool, attempted or run: Details
//     carry CommandSHA256 and CommandBytes, and the exit code.
//   - app.job.ssh: a shell opened in a job, by the web terminal or the
//     SSH gateway (Details.Via).
//   - app.job.desktop: a job's declared VNC desktop opened through the
//     RFB bridge, or refused. Details: Socket.
//   - app.sshgateway.lockout.start, app.sshgateway.lockout.end: the SSH
//     gateway locking out a source that kept failing to log in, and the
//     lockout ending. Subject is the host or network locked out, Peer the
//     address whose failure started it, Reason "host" or "network",
//     Outcome "enforced". Details: Failure (what started it), Strike,
//     Until; on the end also Duration (seconds), Refused (connections
//     refused) and Cause ("expired", "login_succeeded", or "stopped" when
//     the server shut down).
//   - app.placement.changeset: one PLACEMENT_EDIT batch this server sent,
//     with its operations and the entities they touched (not field
//     values). app.placement.access_request: an access request denied,
//     resolved without a change, or edited before its approval (Reason
//     "edit"; Details: Revision, Changed, Before, After).
//     app.placement.record: a schedd user record suspended or
//     unsuspended.
//   - app.scim.user, app.scim.group: a SCIM write (Details.Op: create,
//     replace, activate, deactivate, delete, member_add, member_remove,
//     retake), with the target, the credential and its holder, the
//     DisableReason where there is one and, in multi-AP mode, each
//     access point's result. A refused write, including a failed
//     If-Match, is recorded with the SCIM error.
//   - app.access.grant, app.access.extend, app.access.promote,
//     app.access.expire, app.access.revoke: a database-managed access
//     group membership (access:provisional and other access:<name>
//     groups) granted, its expiry moved, moved to a standing group or
//     ended, ended at expiry, or ended by hand. Target is the account,
//     Details carry Group, Role ("admin", "lead:<project>", "scim",
//     "system"), OldExpires and NewExpires (epoch seconds, 0 for none)
//     and RequestID where a request led to it. A refused or failed
//     attempt is recorded with Outcome "denied" and the reason.
//   - app.access.group_create, app.access.group_delete: an access group
//     created or deleted through the admin API. Subject is the group;
//     a refused attempt is recorded with Outcome "denied" and the reason.
//   - app.project, app.project.member: a project on the schedd's records
//     created, edited, disabled, enabled or deleted (Details.Op), and a
//     member or lead added, changed, removed or expired, with the
//     project, the actor's role ("admin", "lead:<project>", "scim",
//     "system") and the expiry. Leads' refused attempts are recorded with
//     Outcome "denied" and the reason.
//   - app.siteagent.enrollment, app.siteagent.session,
//     app.siteagent.cluster_removed, app.siteagent.job: site-agent
//     enrollment decisions, agent sessions, removed clusters, and remote
//     job submit, cancel, hold and release (by the owner, or by the
//     server with Reason "agent_away" or "agent_back").
//   - app.siteapp.incarnation: a site-app incarnation opened or closed
//     (Details.Action; Reason "serving", "new", "changed", "withdrawn").
//     The site-app incarnation table remains the record of them.
//
// # Reading
//
// NewReader reads the files in order; Journal.Follow returns a reader that
// waits for new records (Journal.Wait) rather than ending. ReadServer serves
// a journal over the AUDIT_READ command, sending each record as its exact
// line so the reader can check the chain, and ReadRemote reads one. See
// serve.go for the protocol.
//
// Files are created mode 0600.
package audit
