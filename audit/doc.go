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
// Direction, Peer, Stage, SessionRef, SessionPeer, Command, CommandName,
// Levels, Limits, AuthMethod, CryptoMethod, Authenticated, Encrypted,
// AuthenticatedAs, User, a nested Credential ad, Expires and Credential
// Expires (Unix seconds), Lease (seconds) and ValidCommands. Application
// events carry Actor, OnBehalfOf, Target, Subject and a nested Details ad.
// An attribute that would be zero or empty is left out.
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
// RotationSeq, naming the Predecessor, and, when compression is on, gzips
// the rotated file in the background to <name>.<RotationSeq>.gz. When more
// than MaxNum rotated files exist, the oldest is deleted and an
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
// (peer host, Reason) with a token bucket; the excess becomes counts in an
// audit.dropped record naming the peer. When there are too many peers to
// track, new ones share a bucket per Reason. Events from authenticated sessions
// are never rate-limited. authz.allowed events are recorded only for the
// configured CommandLevels, and counted otherwise.
//
// Strings are written with NUL as U+2400 and invalid UTF-8 as U+FFFD, so
// every line parses. An attribute that still cannot be written is kept
// hex-encoded in Unencodable.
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
