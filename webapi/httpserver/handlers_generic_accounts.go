package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
)

// Retiring accounts and the generic account quarantine, admin-gated:
//
//	POST /api/v1/admin/users/{account}/retire                 delete the record; quarantine its generic account
//	GET  /api/v1/admin/generic-accounts                       the pool: size, free, quarantine
//	POST /api/v1/admin/generic-accounts/{os_user}/cleaned     release a quarantined account
//
// Retire is the only way a generic account goes back to the pool: expiry
// and disable keep it, so a renewal finds the user's files where they were.
// The schedd disables a record jobs still refer to instead of deleting it;
// the delete is then retried until it is taken.

const (
	adminUsersPath           = "/api/v1/admin/users/"
	adminGenericAccountsPath = "/api/v1/admin/generic-accounts"
	retireReason             = "Retired by an administrator"
)

func (s *Handler) handleAdminUsersPath(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, adminUsersPath), "/"), "/")
	if len(parts) == 2 && parts[1] == "retire" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		account, err := url.PathUnescape(parts[0])
		if err != nil || account == "" {
			s.writeError(w, http.StatusNotFound, "Not found")
			return
		}
		s.retireAccount(w, r, account)
		return
	}
	s.writeError(w, http.StatusNotFound, "Not found")
}

func (s *Handler) retireAccount(w http.ResponseWriter, r *http.Request, account string) {
	ctx := r.Context()
	if s.accountDirectory != AccountDirectoryRecords {
		s.writeError(w, http.StatusConflict, "Accounts are retired on the records (HTTP_API_ACCOUNT_DIRECTORY = records).")
		return
	}
	if why := s.accountProtected(ctx, account); why != "" {
		s.writeError(w, http.StatusBadRequest, capitalize(why)+".")
		return
	}
	rec, err := s.ownerRecord(ctx, account)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the owner record: %v", err))
		return
	}
	if rec == nil {
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("No record for %s.", account))
		return
	}
	admin := s.sessionAdmin(r)
	osUser := recordString(*rec, "OsUser")
	generic := false
	if osUser != "" && s.genericOS.configured() {
		if generic, err = s.genericPoolHolds(ctx, osUser); err != nil {
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the generic account pool: %v", err))
			return
		}
	}

	// Memberships end and sessions go first: the account is leaving.
	if s.access.enabled {
		ms, _ := s.accessMembershipsOf(ctx, account)
		for i := range ms {
			if ms[i].State == accessActive {
				_ = s.revokeAccess(ctx, accessActor{Name: admin, Role: "admin"}, ms[i].Group, account)
			}
		}
	}
	if generic {
		if err := s.quarantineOSUser(ctx, osUser, account, admin); err != nil {
			s.writeError(w, http.StatusInternalServerError, "Could not quarantine the generic account.")
			return
		}
	}
	// Disabled for the retire first: the schedd keeps a record jobs still
	// name, disabled with no reason of its own, and a later retry deletes
	// only a record still disabled for this retire.
	off := false
	if _, err := s.placementRecords().UpdateUserRecord(htcondor.WithDaemonCredential(ctx, "retire: disable the owner record"),
		htcondor.UserRecordOwner, account, &off, htcondor.UserRecordAttrs{"DisableReason": retireReason}); err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the disable: %v", err))
		return
	}
	deleted, err := s.deleteRetiredRecord(ctx, account)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the delete: %v", err))
		return
	}
	if !deleted {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO account_retirements (account, os_user, retired_by, requested)
			VALUES (?, ?, ?, ?) ON CONFLICT(account) DO NOTHING`, account, osUser, admin, time.Now().Unix()); err != nil {
			s.logger.Warn(logging.DestinationHTTP, "Could not record a retire to retry", "account", account, "error", err)
		}
	}
	s.logger.Info(logging.DestinationSecurity, "Account retired",
		"admin", admin, "account", account, "os_user", osUser, "generic", generic, "deleted", deleted)
	ev := s.appEvent(r, audit.AppPlacementRecord, admin, audit.OutcomeSuccess)
	ev.Target = account
	ev.Subject = account
	ev.Details = map[string]any{"Kind": "Owner", "State": "retired", "OsUser": osUser, "Quarantined": generic, "Deleted": deleted}
	s.recordApp(ctx, ev)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"account": account, "os_user": osUser, "quarantined": generic, "deleted": deleted,
		// Pending: the schedd disabled the record because jobs still
		// refer to it; the delete is retried until it is taken.
		"pending": !deleted,
	})
}

// deleteRetiredRecord deletes account's record, and reports whether it is
// gone: the schedd disables a record jobs still name instead.
func (s *Handler) deleteRetiredRecord(ctx context.Context, account string) (bool, error) {
	records := s.placementRecords()
	if records == nil {
		return false, errNoSchedd
	}
	if _, err := records.DeleteUserRecord(htcondor.WithDaemonCredential(ctx, "retire: delete the owner record"),
		htcondor.UserRecordOwner, account, retireReason); err != nil {
		return false, err
	}
	rec, err := s.ownerRecord(ctx, account)
	if err != nil {
		return false, err
	}
	return rec == nil, nil
}

// retryRetirements retries the deletes the schedd answered by disabling.
func (s *Handler) retryRetirements(ctx context.Context) {
	if s.db == nil || s.placementRecords() == nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT account FROM account_retirements`)
	if err != nil {
		return
	}
	var accounts []string
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil {
			accounts = append(accounts, a)
		}
	}
	_ = rows.Close()
	for _, a := range accounts {
		// Only a record still disabled for the retire is deleted: one
		// enabled again, or disabled since for another reason, keeps its
		// record and the retire is dropped.
		rec, err := s.ownerRecord(ctx, a)
		if err != nil {
			continue
		}
		if rec != nil && (!rec.IsDisabled() || rec.DisableReason != retireReason) {
			s.cancelRetirement(ctx, a, "the record changed since the retire")
			continue
		}
		gone, err := s.deleteRetiredRecord(ctx, a)
		if err != nil || !gone {
			continue
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM account_retirements WHERE account = ?`, a)
		s.logger.Info(logging.DestinationSecurity, "A retired account's record is deleted now that no job refers to it", "account", a)
	}
}

// cancelRetirement drops account's pending retire, if it has one: the
// record was enabled or written again since.
func (s *Handler) cancelRetirement(ctx context.Context, account, why string) {
	if s.db == nil {
		return
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM account_retirements WHERE account = ?`, account)
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not drop a pending retire", "account", account, "error", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	s.logger.Info(logging.DestinationSecurity, "Dropped a pending retire", "account", account, "reason", why)
	ev := audit.NewAppEvent(audit.AppPlacementRecord, "system")
	ev.Outcome = audit.OutcomeSuccess
	ev.Target = account
	ev.Subject = account
	ev.Reason = why
	ev.Details = map[string]any{"Kind": "Owner", "State": "retire_cancelled"}
	s.recordApp(ctx, ev)
}

func (s *Handler) handleAdminGenericAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if !s.genericOS.configured() {
		s.writeError(w, http.StatusServiceUnavailable, errNoPool.Error())
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, adminGenericAccountsPath), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		free, state, err := s.genericFreeList(r.Context())
		if err != nil {
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the pool: %v", err))
			return
		}
		if len(free) > 200 {
			free = free[:200]
		}
		state.FreeNames = free
		q, err := s.listQuarantine(r.Context())
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Could not read the quarantine.")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"pool": state, "quarantine": q})
	case strings.HasSuffix(rest, "/cleaned") && r.Method == http.MethodPost:
		name, err := url.PathUnescape(strings.TrimSuffix(rest, "/cleaned"))
		if err != nil || name == "" || strings.Contains(name, "/") {
			s.writeError(w, http.StatusNotFound, "Not found")
			return
		}
		admin := s.sessionAdmin(r)
		if err := s.markOSUserCleaned(r.Context(), name, admin); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				s.writeError(w, http.StatusNotFound, fmt.Sprintf("%s is not in quarantine.", name))
				return
			}
			s.writeError(w, http.StatusInternalServerError, "Could not release the account.")
			return
		}
		s.logger.Info(logging.DestinationSecurity, "Generic account marked cleaned and released", "admin", admin, "os_user", name)
		ev := s.appEvent(r, audit.AppPlacementRecord, admin, audit.OutcomeSuccess)
		ev.Target = name
		ev.Details = map[string]any{"Kind": "GenericAccount", "State": "cleaned"}
		s.recordApp(r.Context(), ev)
		w.WriteHeader(http.StatusNoContent)
	default:
		s.writeError(w, http.StatusNotFound, "Not found")
	}
}
