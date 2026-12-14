package scim

import (
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/audit"
)

// coreUserAttrs are RFC 7643 User attributes this server accepts in a
// request and does not keep. The Schemas document leaves them out, so a
// client can see they are not stored.
var coreUserAttrs = map[string]bool{
	"name": true, "displayname": true, "nickname": true, "profileurl": true,
	"title": true, "usertype": true, "preferredlanguage": true, "locale": true,
	"timezone": true, "password": true, "emails": true, "phonenumbers": true,
	"ims": true, "photos": true, "addresses": true, "entitlements": true,
	"roles": true, "x509certificates": true,
}

func (h *Handler) userSpec() *resourceSpec {
	return userFilterSpec(h.dir.Domain())
}

func (h *Handler) serveUsers(w http.ResponseWriter, r *http.Request, caller *Caller, rest []string) {
	if len(rest) == 0 || rest[0] == "" {
		switch r.Method {
		case http.MethodGet:
			h.listUsers(w, r, caller)
		case http.MethodPost:
			h.createUser(w, r, caller)
		default:
			h.methodNotAllowed(w, "GET, POST")
		}
		return
	}
	id := rest[0]
	if r.Method != http.MethodGet && r.Method != http.MethodHead && h.refuseProtected(w, r, id) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.getUser(w, r, id)
	case http.MethodPut:
		h.putUser(w, r, caller, id)
	case http.MethodPatch:
		h.patchUser(w, r, caller, id)
	case http.MethodDelete:
		h.deleteUser(w, r, caller, id)
	default:
		h.methodNotAllowed(w, "GET, PUT, PATCH, DELETE")
	}
}

func (h *Handler) getUser(w http.ResponseWriter, r *http.Request, id string) {
	u, info, err := h.dir.GetUser(r.Context(), id, ReadOptions{Authoritative: noCache(r)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	rep, etag := h.withMeta(r, userRepresentation(u), "User", u.ID)
	setReadHeaders(w, info)
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && weakMatch(parseETagList(inm), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.writeJSON(w, http.StatusOK, rep)
}

func (h *Handler) listUsers(w http.ResponseWriter, r *http.Request, caller *Caller) {
	q, start, count, hasCount, qerr := h.listQuery(r, caller, h.userSpec())
	if qerr != nil {
		h.writeError(w, qerr)
		return
	}
	users, info, err := h.dir.ListUsers(r.Context(), q, ReadOptions{Authoritative: noCache(r)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	lo, hi, perr := h.page(len(users), start, count, hasCount)
	if perr != nil {
		h.writeError(w, perr)
		return
	}
	res := make([]any, 0, hi-lo)
	for _, u := range users[lo:hi] {
		rep, _ := h.withMeta(r, userRepresentation(u), "User", u.ID)
		res = append(res, rep)
	}
	setReadHeaders(w, info)
	h.writeList(w, res, len(users), start)
}

// readAuthoritativeUser reads a user from the source, never the mirror.
func (h *Handler) readAuthoritativeUser(r *http.Request, id string) (*User, string, *Error) {
	u, _, err := h.dir.GetUser(r.Context(), id, ReadOptions{Authoritative: true})
	if err != nil {
		return nil, "", asError(err)
	}
	return u, computeETag(userRepresentation(u)), nil
}

// respondUser answers a write with a fresh authoritative read.
func (h *Handler) respondUser(w http.ResponseWriter, r *http.Request, id string, status int) {
	u, _, err := h.dir.GetUser(r.Context(), id, ReadOptions{Authoritative: true})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	rep, etag := h.withMeta(r, userRepresentation(u), "User", u.ID)
	w.Header().Set("ETag", etag)
	if status == http.StatusCreated {
		w.Header().Set("Location", rep["meta"].(map[string]any)["location"].(string))
	}
	h.writeJSON(w, status, rep)
}

// userWriteFromBody reads a full User from a POST or PUT body. id, when
// set, is the resource being replaced.
func userWriteFromBody(body map[string]any, id string) (UserWrite, *Error) {
	w := UserWrite{Active: true}
	if id == "" {
		v, _ := lookupKey(body, "userName")
		name, err := checkName(v, "userName")
		if err != nil {
			return w, err
		}
		w.ID = name
	} else {
		w.ID = id
		v, ok := lookupKey(body, "userName")
		if !ok || v == nil {
			return w, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "userName is required")
		}
		if v != id {
			return w, errorf(http.StatusBadRequest, ScimTypeMutability, "userName is immutable here")
		}
		if v, ok := lookupKey(body, "id"); ok && v != id {
			return w, errorf(http.StatusBadRequest, ScimTypeMutability, "id is immutable")
		}
	}
	if v, ok := lookupKey(body, "active"); ok && v != nil {
		b, err := asBool(v, "active")
		if err != nil {
			return w, err
		}
		w.Active = b
	}
	if v, ok := lookupKey(body, "externalId"); ok {
		s, err := asString(v, "externalId")
		if err != nil {
			return w, err
		}
		w.ExternalID = s
	}
	if v, ok := lookupKey(body, SchemaUserExtension); ok && v != nil {
		ext, ok := v.(map[string]any)
		if !ok {
			return w, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be an object", SchemaUserExtension)
		}
		if rv, ok := lookupKey(ext, "disableReason"); ok && rv != nil {
			s, err := asString(rv, "disableReason")
			if err != nil {
				return w, err
			}
			w.DisableReason = s
		}
		for k, ev := range ext {
			op := "body"
			if ev == nil {
				op = "remove"
			}
			if _, err := applyUserExtAttr(&w, k, ev, op); err != nil {
				return w, err
			}
		}
	}
	return w, nil
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request, caller *Caller) {
	body, berr := readBody(r)
	if berr != nil {
		h.writeError(w, berr)
		return
	}
	uw, verr := userWriteFromBody(body, "")
	if verr != nil {
		h.writeError(w, verr)
		return
	}
	if h.refuseProtected(w, r, uw.ID) {
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.CreateUser(ctx, uw)
	op := "create"
	if res.Retaken {
		op = "retake"
	}
	reason := ""
	if !uw.Active {
		reason = disableReason(uw.DisableReason, true, "")
	}
	h.record(r, caller, auditRecord{typ: audit.AppSCIMUser, op: op, target: uw.ID, reason: reason, res: res, err: errAs(err)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	h.respondUser(w, r, uw.ID, http.StatusCreated)
}

// userOp names a user write for the audit record.
func userOp(cur *User, w UserWrite) string {
	switch {
	case cur.Active && !w.Active:
		return "deactivate"
	case !cur.Active && w.Active:
		return "activate"
	default:
		return "replace"
	}
}

func (h *Handler) putUser(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
	body, berr := readBody(r)
	if berr != nil {
		h.writeError(w, berr)
		return
	}
	cur, etag, rerr := h.readAuthoritativeUser(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	uw, verr := userWriteFromBody(body, cur.ID)
	if verr == nil {
		verr = refuseOsUserChange(cur, uw)
	}
	if verr != nil {
		h.writeError(w, verr)
		return
	}
	h.applyUser(w, r, caller, cur, etag, uw)
}

// applyUser runs a PUT or PATCH once the desired state is known: the
// If-Match check against the source, the write, the answer.
func (h *Handler) applyUser(w http.ResponseWriter, r *http.Request, caller *Caller, cur *User, etag string, uw UserWrite) {
	op := userOp(cur, uw)
	reason := ""
	if !uw.Active {
		reason = disableReason(uw.DisableReason, cur.Active, cur.DisableReason)
	}
	if e := checkIfMatch(r, etag); e != nil {
		h.record(r, caller, auditRecord{typ: audit.AppSCIMUser, op: op, target: cur.ID, reason: reason, err: e})
		h.writeError(w, e)
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.UpdateUser(ctx, cur, uw)
	h.record(r, caller, auditRecord{typ: audit.AppSCIMUser, op: op, target: cur.ID, reason: reason, res: res, err: errAs(err)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	h.respondUser(w, r, cur.ID, http.StatusOK)
}

// patchOp is one operation of a PatchOp request.
type patchOp struct {
	op    string // add, replace, remove
	path  string
	value any
	hasV  bool
}

func readPatch(body map[string]any) ([]patchOp, *Error) {
	if v, ok := lookupKey(body, "schemas"); ok {
		list, _ := v.([]any)
		found := false
		for _, s := range list {
			if str, _ := s.(string); str == SchemaPatchOp {
				found = true
			}
		}
		if !found {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "a PATCH body's schemas must name %s", SchemaPatchOp)
		}
	}
	v, ok := lookupKey(body, "Operations")
	list, isList := v.([]any)
	if !ok || !isList || len(list) == 0 {
		return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "a PATCH body needs a non-empty Operations list")
	}
	out := make([]patchOp, 0, len(list))
	for i, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "operation %d is not an object", i)
		}
		opv, _ := lookupKey(m, "op")
		op, _ := opv.(string)
		op = strings.ToLower(op)
		if op != "add" && op != "replace" && op != "remove" {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "operation %d: op must be add, replace or remove", i)
		}
		p := patchOp{op: op}
		if pv, ok := lookupKey(m, "path"); ok {
			p.path, _ = pv.(string)
		}
		p.value, p.hasV = lookupKey(m, "value")
		out = append(out, p)
	}
	return out, nil
}

// splitPath reduces a PATCH path to (inExtension, attribute), accepting the
// core or the extension schema URN as a prefix.
func splitPath(path, core, ext string) (bool, string) {
	lower := strings.ToLower(path)
	switch {
	case strings.HasPrefix(lower, strings.ToLower(ext)+":"):
		return true, path[len(ext)+1:]
	case strings.HasPrefix(lower, strings.ToLower(ext)+"."):
		return true, path[len(ext)+1:]
	case strings.EqualFold(path, ext):
		return true, ""
	case strings.HasPrefix(lower, strings.ToLower(core)+":"):
		return false, path[len(core)+1:]
	}
	return false, path
}

func (h *Handler) patchUser(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
	body, berr := readBody(r)
	if berr != nil {
		h.writeError(w, berr)
		return
	}
	ops, perr := readPatch(body)
	if perr != nil {
		h.writeError(w, perr)
		return
	}
	cur, etag, rerr := h.readAuthoritativeUser(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	uw := UserWrite{ID: cur.ID, Active: cur.Active, ExternalID: cur.ExternalID, curIdentities: cur.Identities, curAccess: cur.Access}
	if !cur.Active {
		uw.DisableReason = cur.DisableReason
	}
	for _, op := range ops {
		if err := applyUserPatch(&uw, op); err != nil {
			h.writeError(w, err)
			return
		}
	}
	if err := refuseOsUserChange(cur, uw); err != nil {
		h.writeError(w, err)
		return
	}
	h.applyUser(w, r, caller, cur, etag, uw)
}

// applyUserPatch applies one operation to the desired state.
func applyUserPatch(uw *UserWrite, op patchOp) *Error {
	if op.path == "" {
		if op.op == "remove" {
			return errorf(http.StatusBadRequest, ScimTypeNoTarget, "remove needs a path")
		}
		m, ok := op.value.(map[string]any)
		if !ok {
			return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "an operation with no path needs an object value")
		}
		for k, v := range m {
			if err := applyUserAttr(uw, k, v, op.op); err != nil {
				return err
			}
		}
		return nil
	}
	if op.op != "remove" && !op.hasV {
		return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s %s needs a value", op.op, op.path)
	}
	return applyUserAttr(uw, op.path, op.value, op.op)
}

func applyUserAttr(uw *UserWrite, path string, v any, op string) *Error {
	set := op != "remove"
	inExt, attr := splitPath(path, SchemaUser, SchemaUserExtension)
	lower := strings.ToLower(attr)
	if inExt {
		switch lower {
		case "":
			m, ok := v.(map[string]any)
			if !set {
				uw.DisableReason = ""
				uw.ClearReason = true
				return nil
			}
			if !ok {
				return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be an object", SchemaUserExtension)
			}
			for k, ev := range m {
				if strings.EqualFold(k, "schemas") {
					continue
				}
				if err := applyUserAttr(uw, SchemaUserExtension+":"+k, ev, op); err != nil {
					return err
				}
			}
			return nil
		case "disablereason":
			if !set {
				uw.DisableReason = ""
				uw.ClearReason = true
				return nil
			}
			s, err := asString(v, "disableReason")
			if err != nil {
				return err
			}
			uw.DisableReason = s
			return nil
		}
		if known, err := applyUserExtAttr(uw, attr, v, op); known {
			return err
		}
		return errorf(http.StatusBadRequest, ScimTypeInvalidPath, "no attribute %q in %s", attr, SchemaUserExtension)
	}
	switch lower {
	case "active":
		if !set {
			return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "active is required and cannot be removed")
		}
		b, err := asBool(v, "active")
		if err != nil {
			return err
		}
		uw.Active = b
	case "externalid":
		if !set {
			uw.ExternalID = ""
			return nil
		}
		s, err := asString(v, "externalId")
		if err != nil {
			return err
		}
		uw.ExternalID = s
	case "username", "id":
		if !set || v != uw.ID {
			return errorf(http.StatusBadRequest, ScimTypeMutability, "%s is immutable here", attr)
		}
	case "groups":
		return errorf(http.StatusBadRequest, ScimTypeMutability, "groups is read-only; change a Group's members instead")
	case "schemas", "meta":
		// Echoed back by some clients; nothing to change.
	default:
		base := lower
		if i := strings.IndexAny(base, ".["); i >= 0 {
			base = base[:i]
		}
		if !coreUserAttrs[base] {
			return errorf(http.StatusBadRequest, ScimTypeInvalidPath, "no attribute %q on a User", attr)
		}
		// Accepted and not stored.
	}
	return nil
}

func (h *Handler) deleteUser(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
	cur, etag, rerr := h.readAuthoritativeUser(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	reason := reasonDeleted
	if !cur.Active && cur.DisableReason != "" {
		reason = cur.DisableReason
	}
	if e := checkIfMatch(r, etag); e != nil {
		h.record(r, caller, auditRecord{typ: audit.AppSCIMUser, op: "delete", target: cur.ID, reason: reason, err: e})
		h.writeError(w, e)
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.DeleteUser(ctx, cur, reason)
	h.record(r, caller, auditRecord{typ: audit.AppSCIMUser, op: "delete", target: cur.ID, reason: reason, res: res, err: errAs(err)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
