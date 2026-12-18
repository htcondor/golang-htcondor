package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
)

// Generic OS accounts, assigned by this server at access approval.
//
// Somebody with no Unix account of their own gets a generic one from the
// pool (HTTP_API_GENERIC_OS_USERS, or the AP's own knob named by
// HTTP_API_GENERIC_OS_USERS_KNOB): the owner record is created with an
// explicit OsUser, so the assignment is persisted with the record, mirrored,
// and visible to condor_qusers and SCIM at once.
//
//   - Free list: the pool, minus every owner record's OsUser, minus the
//     quarantined accounts. The record holds the assignment; this server's
//     database holds only the quarantine.
//   - Assignments are serialized by a lease in the database
//     (generic_os_user_lock), so two replicas sharing it cannot hand out
//     the same account. After the write the records are read again; a
//     duplicate (an OsUser set by hand, which bypasses the lease) undoes
//     the newer record and picks again.
//   - Release: expiry and disable keep the account, so a renewal finds the
//     user's files where they were. Only an administrator's retire deletes
//     the record and puts the account in quarantine, until an
//     administrator marks it cleaned (or HTTP_API_GENERIC_OS_USER_QUARANTINE
//     passes, when set).
//   - The pool must not overlap the schedd's own AP_GENERIC_OS_USERS: an
//     overlapping name is never assigned.

// maxGenericPool bounds how many names the pool may expand to.
const maxGenericPool = 100000

// genericLockName is the lease row's key.
const genericLockName = "generic_os_users"

// genericLockLease is how long the lease is held at most, should its
// holder die mid-assignment.
const genericLockLease = 30 * time.Second

// genericAssignRetries is how many times an assignment picks again after a
// duplicate.
const genericAssignRetries = 3

var (
	// errPoolExhausted is no free account: approval answers 409.
	errPoolExhausted = errors.New("no generic account is free")
	// errNoPool is a request for a generic account with no pool.
	errNoPool = errors.New("no generic account pool is configured (HTTP_API_GENERIC_OS_USERS)")
	// errNotInPool is an explicit pick of a name the pool does not hold,
	// or one that is not free.
	errNotFree = errors.New("that generic account is not free")
)

// errPoolExhaustedSize is errPoolExhausted with the pool's size.
type errPoolExhaustedSize struct{ size int }

func (e errPoolExhaustedSize) Error() string {
	return fmt.Sprintf("%v: all %d accounts in the pool are assigned or in quarantine", errPoolExhausted, e.size)
}
func (e errPoolExhaustedSize) Unwrap() error { return errPoolExhausted }

// genericRangeRE is one range item: a printf format with one integer verb,
// a colon, and lo-hi.
var genericRangeRE = regexp.MustCompile(`^([^:%]*)%(0?)(\d*)d([^:%]*):(\d+)-(\d+)$`)

// genericNameRE is what a generic account's name may be.
var genericNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)

// maxGenericNameLen is the longest generic account name.
const maxGenericNameLen = 64

// ParseGenericOSUsers reads a pool: account names and ranges, separated by
// commas or whitespace. A range is a format with one integer verb, then
// :lo-hi -- gen%04d:1-500 is gen0001 to gen0500. The result is sorted and
// has each name once. Every item is checked before any range is expanded:
// together they name at most maxGenericPool accounts, and a range's names
// fit maxGenericNameLen.
func ParseGenericOSUsers(spec string) ([]string, error) {
	type rng struct {
		prefix, suffix string
		zero           bool
		width, lo, hi  int
	}
	var plain []string
	var ranges []rng
	total := 0
	for _, item := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		m := genericRangeRE.FindStringSubmatch(item)
		if m == nil {
			if strings.ContainsAny(item, "%:") {
				return nil, fmt.Errorf("%q is not a name or a range like gen%%04d:1-500", item)
			}
			plain = append(plain, item)
			total++
		} else {
			r := rng{prefix: m[1], suffix: m[4], zero: m[2] == "0"}
			var err1, err2, err3 error
			if m[3] != "" {
				r.width, err1 = strconv.Atoi(m[3])
			}
			r.lo, err2 = strconv.Atoi(m[5])
			r.hi, err3 = strconv.Atoi(m[6])
			if err1 != nil || err2 != nil || err3 != nil || r.lo > r.hi || r.hi-r.lo >= maxGenericPool {
				return nil, fmt.Errorf("range %q is not lo-hi with lo <= hi and at most %d names", item, maxGenericPool)
			}
			if len(r.prefix)+max(r.width, len(m[6]))+len(r.suffix) > maxGenericNameLen {
				return nil, fmt.Errorf("range %q makes names longer than %d characters", item, maxGenericNameLen)
			}
			ranges = append(ranges, r)
			total += r.hi - r.lo + 1
		}
		if total > maxGenericPool {
			return nil, fmt.Errorf("the pool names more than %d accounts", maxGenericPool)
		}
	}
	seen := make(map[string]bool, total)
	out := make([]string, 0, total)
	add := func(name string) error {
		if !genericNameRE.MatchString(name) {
			return fmt.Errorf("%q is not an account name", name)
		}
		if reservedOsUserNames[strings.ToLower(name)] {
			return fmt.Errorf("%q is reserved", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		return nil
	}
	for _, name := range plain {
		if err := add(name); err != nil {
			return nil, err
		}
	}
	for _, r := range ranges {
		for n := r.lo; n <= r.hi; n++ {
			num := strconv.Itoa(n)
			if len(num) < r.width {
				pad := " "
				if r.zero {
					pad = "0"
				}
				num = strings.Repeat(pad, r.width-len(num)) + num
			}
			if err := add(r.prefix + num + r.suffix); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// apGenericOSUsers reads the schedd's AP_GENERIC_OS_USERS as the schedd
// does: a plain list of names separated by commas or whitespace.
func apGenericOSUsers(v string) map[string]bool {
	out := map[string]bool{}
	for _, n := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		out[n] = true
	}
	return out
}

// genericPool is the Handler's generic account settings.
type genericPool struct {
	// spec is HTTP_API_GENERIC_OS_USERS; knob is
	// HTTP_API_GENERIC_OS_USERS_KNOB, the AP knob to read the pool from.
	spec, knob string
	// quarantine is HTTP_API_GENERIC_OS_USER_QUARANTINE; zero keeps a
	// retired account until it is marked cleaned.
	quarantine time.Duration
	// configVal reads a knob from the access point's configuration;
	// tests set it. Nil asks the schedd.
	configVal func(ctx context.Context, name string) (string, bool, error)
}

// apConfigVal reads name from the access point's configuration.
func (h *Handler) apConfigVal(ctx context.Context, name string) (string, bool, error) {
	if h.genericOS.configVal != nil {
		return h.genericOS.configVal(ctx, name)
	}
	schedd := h.getSchedd()
	if schedd == nil {
		return "", false, errNoSchedd
	}
	rctx, err := h.scheddConfigContext(ctx, "generic accounts: access point configuration")
	if err != nil {
		return "", false, err
	}
	return schedd.ConfigVal(rctx, name)
}

func (p *genericPool) configured() bool { return p.spec != "" || p.knob != "" }

// genericPoolNames is the pool, read now: from this server's setting, or
// from the AP's knob. Names the schedd's own AP_GENERIC_OS_USERS holds are
// left out (and reported), so the two never hand out the same account.
func (h *Handler) genericPoolNames(ctx context.Context) (names, overlap []string, err error) {
	p := &h.genericOS
	spec := p.spec
	if p.knob != "" {
		v, ok, err := h.apConfigVal(ctx, p.knob)
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s from the access point: %w", p.knob, err)
		}
		if !ok {
			return nil, nil, fmt.Errorf("the access point does not define %s", p.knob)
		}
		spec = v
	}
	if spec == "" {
		return nil, nil, errNoPool
	}
	names, err = ParseGenericOSUsers(spec)
	if err != nil {
		return nil, nil, err
	}
	// The schedd's own list must be read: a pool that cannot be checked
	// against it assigns nothing.
	v, ok, err := h.apConfigVal(ctx, "AP_GENERIC_OS_USERS")
	if err != nil {
		return nil, nil, fmt.Errorf("could not read AP_GENERIC_OS_USERS from the access point to keep the pool apart from it, "+
			"so no generic account is assigned: %w", err)
	}
	if ok {
		theirs := apGenericOSUsers(v)
		names = slices.DeleteFunc(names, func(n string) bool {
			if theirs[n] {
				overlap = append(overlap, n)
				return true
			}
			return false
		})
		if len(overlap) > 0 {
			h.logger.Warn(logging.DestinationHTTP,
				"The generic account pool overlaps the schedd's AP_GENERIC_OS_USERS; those names are never assigned",
				"overlap", len(overlap), "first", overlap[0])
		}
	}
	return names, overlap, nil
}

// genericPoolState is the pool as an approval form shows it.
type genericPoolState struct {
	Size int `json:"size"`
	Free int `json:"free"`
	// FreeNames are the free accounts, for an administrator to pick from;
	// at most the first 200.
	FreeNames   []string `json:"free_names,omitempty"`
	Quarantined int      `json:"quarantined"`
	Overlap     int      `json:"overlap,omitempty"`
}

// genericFreeList is the pool's free accounts: the pool, minus every owner
// record's OsUser, minus the quarantine. The records are read from the
// schedd, never the mirror: the answer decides an assignment.
func (h *Handler) genericFreeList(ctx context.Context) (free []string, state genericPoolState, err error) {
	pool, overlap, err := h.genericPoolNames(ctx)
	if err != nil {
		return nil, state, err
	}
	used, err := h.assignedOsUsers(ctx)
	if err != nil {
		return nil, state, err
	}
	quarantined, err := h.quarantinedOsUsers(ctx)
	if err != nil {
		return nil, state, err
	}
	for _, n := range pool {
		if !used[n] && !quarantined[n] {
			free = append(free, n)
		}
	}
	state = genericPoolState{Size: len(pool), Free: len(free), Quarantined: len(quarantined), Overlap: len(overlap)}
	return free, state, nil
}

// assignedOsUsers is every owner record's OsUser.
func (h *Handler) assignedOsUsers(ctx context.Context) (map[string]bool, error) {
	records := h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	recs, err := records.QueryUserRecords(htcondor.WithDaemonCredential(ctx, "generic accounts: assigned OsUser"),
		&htcondor.UserRecordQueryOptions{Projection: []string{"User", "OsUser"}})
	if err != nil {
		return nil, fmt.Errorf("reading the owner records: %w", err)
	}
	out := map[string]bool{}
	for i := range recs {
		if recs[i].Ad == nil {
			continue
		}
		if u, ok := recs[i].Ad.EvaluateAttrString("OsUser"); ok && u != "" {
			if at := strings.IndexByte(u, '@'); at > 0 {
				u = u[:at]
			}
			out[u] = true
		}
	}
	return out, nil
}

// quarantinedOsUsers is the accounts in quarantine now.
func (h *Handler) quarantinedOsUsers(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	if h.db == nil {
		return out, nil
	}
	now := time.Now().Unix()
	rows, err := h.db.QueryContext(ctx, `SELECT os_user FROM generic_os_user_quarantine
		WHERE cleaned_at = 0 AND (release_at = 0 OR release_at > ?)`, now)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out[n] = true
		}
	}
	return out, rows.Err()
}

// withGenericLock runs f holding the assignment lease.
func (h *Handler) withGenericLock(ctx context.Context, f func() error) error {
	if h.db == nil {
		return f()
	}
	holder, err := generateSessionID()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(genericLockLease)
	for {
		now := time.Now()
		res, err := h.db.ExecContext(ctx, `INSERT INTO generic_os_user_lock (name, holder, expires_at) VALUES (?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
			WHERE generic_os_user_lock.expires_at <= ?`, genericLockName, holder, now.Add(genericLockLease).Unix(), now.Unix())
		if err != nil {
			return fmt.Errorf("taking the generic account lock: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			break
		}
		if now.After(deadline) {
			return errors.New("the generic account lock is held elsewhere; try again")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer func() {
		_, _ = h.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM generic_os_user_lock WHERE name = ? AND holder = ?`,
			genericLockName, holder)
	}()
	return f()
}

// genericCreate is how an assignment writes the record that holds it.
type genericCreate func(ctx context.Context, osUser string) error

// assignGenericOSUser picks a free account for user and creates its record
// with create, under the lease. want, when set, is an administrator's pick,
// which must be free. After the write the records are read again: a
// duplicate means somebody set that OsUser by hand meanwhile, so the new
// record is undone (undo) and another account picked, up to
// genericAssignRetries times. Every retry is audited.
func (h *Handler) assignGenericOSUser(ctx context.Context, user, want string, create genericCreate, undo func(ctx context.Context) error) (string, error) {
	if !h.genericOS.configured() {
		return "", errNoPool
	}
	var chosen string
	err := h.withGenericLock(ctx, func() error {
		tried := map[string]bool{}
		for attempt := 0; attempt <= genericAssignRetries; attempt++ {
			free, state, err := h.genericFreeList(ctx)
			if err != nil {
				return err
			}
			free = slices.DeleteFunc(free, func(n string) bool { return tried[n] })
			pick := ""
			switch {
			case want != "":
				if !slices.Contains(free, want) {
					return errNotFree
				}
				pick = want
			case len(free) == 0:
				return errPoolExhaustedSize{size: state.Size}
			default:
				pick = free[0]
			}
			tried[pick] = true
			if err := create(ctx, pick); err != nil {
				return err
			}
			holders, err := h.recordsWithOsUser(ctx, pick)
			if err != nil {
				return err
			}
			if len(holders) <= 1 {
				chosen = pick
				return nil
			}
			h.logger.Warn(logging.DestinationSecurity, "A generic account was assigned twice; undoing the new record and picking again",
				"os_user", pick, "user", user, "holders", holders)
			ev := audit.NewAppEvent(audit.AppAccessGrant, "system")
			ev.Outcome = audit.OutcomeFailure
			ev.Target = user
			ev.Reason = "generic account " + pick + " already held by " + strings.Join(holders, ", ")
			ev.Details = map[string]any{"OsUser": pick, "Retry": attempt + 1}
			h.recordApp(ctx, ev)
			if err := undo(ctx); err != nil {
				return fmt.Errorf("undoing the duplicate assignment of %s: %w", pick, err)
			}
			if want != "" {
				return errNotFree
			}
		}
		return fmt.Errorf("the generic account pool kept changing; gave up after %d attempts", genericAssignRetries+1)
	})
	return chosen, err
}

// recordsWithOsUser is the owner records whose OsUser is osUser.
func (h *Handler) recordsWithOsUser(ctx context.Context, osUser string) ([]string, error) {
	records := h.placementRecords()
	recs, err := records.QueryUserRecords(htcondor.WithDaemonCredential(ctx, "generic accounts: re-read"),
		&htcondor.UserRecordQueryOptions{
			Constraint: "OsUser == " + htcondor.QuoteClassAdString(osUser),
			Projection: []string{"User", "OsUser"},
		})
	if err != nil {
		return nil, fmt.Errorf("re-reading the owner records: %w", err)
	}
	var out []string
	for i := range recs {
		if recs[i].Ad == nil {
			continue
		}
		if u, _ := recs[i].Ad.EvaluateAttrString("OsUser"); u == osUser {
			name, _ := recs[i].Ad.EvaluateAttrString("User")
			out = append(out, name)
		}
	}
	return out, nil
}

// quarantineOSUser puts a retired account in quarantine.
func (h *Handler) quarantineOSUser(ctx context.Context, osUser, account, by string) error {
	now := time.Now()
	var release int64
	if h.genericOS.quarantine > 0 {
		release = now.Add(h.genericOS.quarantine).Unix()
	}
	_, err := h.db.ExecContext(ctx, `INSERT INTO generic_os_user_quarantine
		(os_user, account, retired_by, retired_at, release_at, cleaned_at, cleaned_by) VALUES (?, ?, ?, ?, ?, 0, '')
		ON CONFLICT(os_user) DO UPDATE SET account = excluded.account, retired_by = excluded.retired_by,
		retired_at = excluded.retired_at, release_at = excluded.release_at, cleaned_at = 0, cleaned_by = ''`,
		osUser, account, by, now.Unix(), release)
	return err
}

// markOSUserCleaned releases a quarantined account.
func (h *Handler) markOSUserCleaned(ctx context.Context, osUser, by string) error {
	res, err := h.db.ExecContext(ctx, `UPDATE generic_os_user_quarantine SET cleaned_at = ?, cleaned_by = ?
		WHERE os_user = ? AND cleaned_at = 0`, time.Now().Unix(), by, osUser)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// genericQuarantineRow is one quarantined account, for the admin page.
type genericQuarantineRow struct {
	OsUser    string     `json:"os_user"`
	Account   string     `json:"account"`
	RetiredBy string     `json:"retired_by,omitempty"`
	RetiredAt time.Time  `json:"retired_at"`
	ReleaseAt *time.Time `json:"release_at,omitempty"`
}

func (h *Handler) listQuarantine(ctx context.Context) ([]genericQuarantineRow, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT os_user, account, retired_by, retired_at, release_at
		FROM generic_os_user_quarantine WHERE cleaned_at = 0 AND (release_at = 0 OR release_at > ?) ORDER BY os_user`,
		time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []genericQuarantineRow{}
	for rows.Next() {
		var r genericQuarantineRow
		var retired, release int64
		if err := rows.Scan(&r.OsUser, &r.Account, &r.RetiredBy, &retired, &release); err != nil {
			return nil, err
		}
		r.RetiredAt = time.Unix(retired, 0).UTC()
		if release > 0 {
			t := time.Unix(release, 0).UTC()
			r.ReleaseAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
