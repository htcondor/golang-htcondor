package scim

import (
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/htcondor/golang-htcondor/audit"
)

func (h *Handler) serveGroups(w http.ResponseWriter, r *http.Request, caller *Caller, rest []string) {
	if !h.dir.GroupsServed(r.Context()) {
		h.writeError(w, errorf(http.StatusNotFound, "", "Groups are served only with a placementd at API version 2"))
		return
	}
	if len(rest) == 0 || rest[0] == "" {
		switch r.Method {
		case http.MethodGet:
			h.listGroups(w, r, caller)
		case http.MethodPost:
			h.createGroup(w, r, caller)
		default:
			h.methodNotAllowed(w, "GET, POST")
		}
		return
	}
	id := rest[0]
	switch r.Method {
	case http.MethodGet:
		h.getGroup(w, r, id)
	case http.MethodPut:
		h.putGroup(w, r, caller, id)
	case http.MethodPatch:
		h.patchGroup(w, r, caller, id)
	case http.MethodDelete:
		h.deleteGroup(w, r, caller, id)
	default:
		h.methodNotAllowed(w, "GET, PUT, PATCH, DELETE")
	}
}

func (h *Handler) getGroup(w http.ResponseWriter, r *http.Request, id string) {
	g, info, err := h.dir.GetGroup(r.Context(), id, ReadOptions{Authoritative: noCache(r)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	rep, etag := h.withMeta(r, groupRepresentation(g), "Group", g.ID)
	setReadHeaders(w, info)
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && weakMatch(parseETagList(inm), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.writeJSON(w, http.StatusOK, rep)
}

func (h *Handler) listGroups(w http.ResponseWriter, r *http.Request, caller *Caller) {
	q, start, count, hasCount, qerr := h.listQuery(r, caller, groupFilterSpec())
	if qerr != nil {
		h.writeError(w, qerr)
		return
	}
	groups, info, err := h.dir.ListGroups(r.Context(), q, ReadOptions{Authoritative: noCache(r)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	lo, hi, perr := h.page(len(groups), start, count, hasCount)
	if perr != nil {
		h.writeError(w, perr)
		return
	}
	res := make([]any, 0, hi-lo)
	for _, g := range groups[lo:hi] {
		rep, _ := h.withMeta(r, groupRepresentation(g), "Group", g.ID)
		res = append(res, rep)
	}
	setReadHeaders(w, info)
	h.writeList(w, res, len(groups), start)
}

func (h *Handler) readAuthoritativeGroup(r *http.Request, id string) (*Group, string, *Error) {
	g, _, err := h.dir.GetGroup(r.Context(), id, ReadOptions{Authoritative: true})
	if err != nil {
		return nil, "", asError(err)
	}
	return g, computeETag(groupRepresentation(g)), nil
}

func (h *Handler) respondGroup(w http.ResponseWriter, r *http.Request, id string, status int) {
	g, _, err := h.dir.GetGroup(r.Context(), id, ReadOptions{Authoritative: true})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	rep, etag := h.withMeta(r, groupRepresentation(g), "Group", g.ID)
	w.Header().Set("ETag", etag)
	if status == http.StatusCreated {
		w.Header().Set("Location", rep["meta"].(map[string]any)["location"].(string))
	}
	h.writeJSON(w, status, rep)
}

// readMembers reads a members value: a list of {"value": id}.
func readMembers(v any) ([]string, *Error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		// Some clients send a single member as an object.
		if m, isObj := v.(map[string]any); isObj {
			list = []any{m}
		} else {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "members must be a list of {\"value\": id}")
		}
	}
	var out []string
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "members must be a list of {\"value\": id}")
		}
		if t, ok := lookupKey(m, "type"); ok && t != nil {
			ts, isString := t.(string)
			if !isString || !strings.EqualFold(ts, "User") {
				return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "a member must be a User; groups do not nest here")
			}
		}
		v, _ := lookupKey(m, "value")
		id, err := checkName(v, "members.value")
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return sortedUnique(out), nil
}

// groupExtFromBody reads the extension's attributes into w.
func groupExtFromBody(body map[string]any, w *GroupWrite) *Error {
	v, ok := lookupKey(body, SchemaGroupExtension)
	if !ok || v == nil {
		return nil
	}
	ext, ok := v.(map[string]any)
	if !ok {
		return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be an object", SchemaGroupExtension)
	}
	for k, ev := range ext {
		// type, memberDetails and the creation metadata are read-only,
		// echoed in a full representation.
		if strings.EqualFold(k, "schemas") || strings.EqualFold(k, "type") || strings.EqualFold(k, "memberDetails") ||
			strings.EqualFold(k, "created") || strings.EqualFold(k, "createdBy") {
			continue
		}
		if err := applyGroupExtAttr(w, k, ev, true); err != nil {
			return err
		}
	}
	return nil
}

func applyGroupExtAttr(w *GroupWrite, attr string, v any, set bool) *Error {
	switch strings.ToLower(attr) {
	case "description":
		if !set {
			w.Description = ""
			return nil
		}
		s, err := asString(v, "description")
		if err != nil {
			return err
		}
		w.Description = s
	case "enabled":
		if !set {
			w.Enabled = true
			return nil
		}
		b, err := asBool(v, "enabled")
		if err != nil {
			return err
		}
		w.Enabled = b
	case "disablereason":
		if !set {
			w.DisableReason = ""
			return nil
		}
		s, err := asString(v, "disableReason")
		if err != nil {
			return err
		}
		w.DisableReason = s
	case "aps", "type", "memberdetails", "created", "createdby":
		return errorf(http.StatusBadRequest, ScimTypeMutability, "%s is read-only", attr)
	default:
		return errorf(http.StatusBadRequest, ScimTypeInvalidPath, "no attribute %q in %s", attr, SchemaGroupExtension)
	}
	return nil
}

func groupWriteFromBody(body map[string]any, id string) (GroupWrite, *Error) {
	w := GroupWrite{Enabled: true}
	if id == "" {
		v, _ := lookupKey(body, "displayName")
		if s, isString := v.(string); isString && isAccessName(s) {
			// An access group: the reserved prefix decides the type.
			if !accessNameRE.MatchString(s) {
				return w, errorf(http.StatusBadRequest, ScimTypeInvalidValue,
					"an access group's name is access: then letters, digits, '.', '_' or '-' (at most 64)")
			}
			w.ID = s
		} else {
			name, err := checkName(v, "displayName")
			if err != nil {
				return w, err
			}
			w.ID = name
		}
	} else {
		w.ID = id
		v, ok := lookupKey(body, "displayName")
		if !ok || v == nil {
			return w, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "displayName is required")
		}
		if v != id {
			return w, errorf(http.StatusBadRequest, ScimTypeMutability, "displayName is immutable here")
		}
		if v, ok := lookupKey(body, "id"); ok && v != id {
			return w, errorf(http.StatusBadRequest, ScimTypeMutability, "id is immutable")
		}
	}
	if v, ok := lookupKey(body, "members"); ok {
		m, err := readMembers(v)
		if err != nil {
			return w, err
		}
		w.Members = m
	}
	return w, groupExtFromBody(body, &w)
}

func (h *Handler) createGroup(w http.ResponseWriter, r *http.Request, caller *Caller) {
	body, berr := readBody(r)
	if berr != nil {
		h.writeError(w, berr)
		return
	}
	gw, verr := groupWriteFromBody(body, "")
	if verr != nil {
		h.writeError(w, verr)
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.CreateGroup(ctx, gw)
	h.record(r, caller, auditRecord{typ: audit.AppSCIMGroup, op: "create", target: gw.ID, reason: gw.DisableReason, res: res, err: errAs(err)})
	if err != nil {
		h.writeError(w, asError(err))
		return
	}
	h.respondGroup(w, r, gw.ID, http.StatusCreated)
}

func (h *Handler) putGroup(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
	body, berr := readBody(r)
	if berr != nil {
		h.writeError(w, berr)
		return
	}
	cur, etag, rerr := h.readAuthoritativeGroup(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	gw, verr := groupWriteFromBody(body, cur.ID)
	if verr != nil {
		h.writeError(w, verr)
		return
	}
	h.applyGroup(w, r, caller, cur, etag, gw)
}

// groupOp names a group write for the audit record.
func groupOp(cur *Group, w GroupWrite) string {
	added, removed := 0, 0
	for _, m := range w.Members {
		if !slices.Contains(cur.Members, m) {
			added++
		}
	}
	for _, m := range cur.Members {
		if !slices.Contains(w.Members, m) {
			removed++
		}
	}
	switch {
	case cur.Enabled && !w.Enabled:
		return "deactivate"
	case !cur.Enabled && w.Enabled:
		return "activate"
	case added > 0 && removed == 0 && w.Description == cur.Description:
		return "member_add"
	case removed > 0 && added == 0 && w.Description == cur.Description:
		return "member_remove"
	default:
		return "replace"
	}
}

func (h *Handler) applyGroup(w http.ResponseWriter, r *http.Request, caller *Caller, cur *Group, etag string, gw GroupWrite) {
	op := groupOp(cur, gw)
	reason := ""
	if !gw.Enabled {
		reason = disableReason(gw.DisableReason, cur.Enabled, cur.DisableReason)
	}
	if e := checkIfMatch(r, etag); e != nil {
		h.record(r, caller, auditRecord{typ: audit.AppSCIMGroup, op: op, target: cur.ID, reason: reason, err: e})
		h.writeError(w, e)
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.UpdateGroup(ctx, cur, gw, conditional(r))
	e := errAs(err)
	if e != nil && e.Status == http.StatusPreconditionFailed {
		e = h.preconditionFailedGroup(r, cur.ID)
	}
	h.record(r, caller, auditRecord{typ: audit.AppSCIMGroup, op: op, target: cur.ID, reason: reason, res: res, err: e})
	if e != nil {
		h.writeError(w, e)
		return
	}
	h.respondGroup(w, r, cur.ID, http.StatusOK)
}

// preconditionFailedGroup is a 412 carrying the group's current ETag.
func (h *Handler) preconditionFailedGroup(r *http.Request, id string) *Error {
	e := &Error{Status: http.StatusPreconditionFailed, Detail: "the group changed since it was read"}
	if g, _, err := h.dir.GetGroup(r.Context(), id, ReadOptions{Authoritative: true}); err == nil {
		e.ETag = computeETag(groupRepresentation(g))
	}
	return e
}

func (h *Handler) patchGroup(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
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
	cur, etag, rerr := h.readAuthoritativeGroup(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	gw := GroupWrite{ID: cur.ID, Members: slices.Clone(cur.Members), Description: cur.Description, Enabled: cur.Enabled}
	if !cur.Enabled {
		gw.DisableReason = cur.DisableReason
	}
	for _, op := range ops {
		if err := applyGroupPatch(&gw, op); err != nil {
			h.writeError(w, err)
			return
		}
	}
	gw.Members = sortedUnique(gw.Members)
	h.applyGroup(w, r, caller, cur, etag, gw)
}

// memberValuePath matches members[value eq "id"], the form clients use to
// remove one member.
var memberValuePath = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+"([^"]*)"\s*\]$`)

func applyGroupPatch(gw *GroupWrite, op patchOp) *Error {
	if op.path == "" {
		if op.op == "remove" {
			return errorf(http.StatusBadRequest, ScimTypeNoTarget, "remove needs a path")
		}
		m, ok := op.value.(map[string]any)
		if !ok {
			return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "an operation with no path needs an object value")
		}
		for k, v := range m {
			if err := applyGroupAttr(gw, op.op, k, v, true); err != nil {
				return err
			}
		}
		return nil
	}
	if op.op == "remove" {
		if sub := memberValuePath.FindStringSubmatch(op.path); sub != nil {
			gw.Members = slices.DeleteFunc(gw.Members, func(m string) bool { return m == sub[1] })
			return nil
		}
		return applyGroupAttr(gw, op.op, op.path, op.value, false)
	}
	if !op.hasV {
		return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s %s needs a value", op.op, op.path)
	}
	return applyGroupAttr(gw, op.op, op.path, op.value, true)
}

func applyGroupAttr(gw *GroupWrite, op, path string, v any, set bool) *Error {
	inExt, attr := splitPath(path, SchemaGroup, SchemaGroupExtension)
	if inExt {
		if attr == "" {
			if !set {
				gw.Description, gw.Enabled, gw.DisableReason = "", true, ""
				return nil
			}
			m, ok := v.(map[string]any)
			if !ok {
				return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be an object", SchemaGroupExtension)
			}
			for k, ev := range m {
				if strings.EqualFold(k, "schemas") {
					continue
				}
				if err := applyGroupExtAttr(gw, k, ev, true); err != nil {
					return err
				}
			}
			return nil
		}
		return applyGroupExtAttr(gw, attr, v, set)
	}
	switch strings.ToLower(attr) {
	case "members":
		if !set {
			if v == nil {
				gw.Members = nil
				return nil
			}
			drop, err := readMembers(v)
			if err != nil {
				return err
			}
			gw.Members = slices.DeleteFunc(gw.Members, func(m string) bool { return slices.Contains(drop, m) })
			return nil
		}
		ms, err := readMembers(v)
		if err != nil {
			return err
		}
		if op == "replace" {
			gw.Members = ms
		} else {
			gw.Members = append(gw.Members, ms...)
		}
	case "displayname", "id":
		if !set || v != gw.ID {
			return errorf(http.StatusBadRequest, ScimTypeMutability, "%s is immutable here", attr)
		}
	case "externalid":
		// Accepted and not kept.
	case "schemas", "meta":
	default:
		return errorf(http.StatusBadRequest, ScimTypeInvalidPath, "no attribute %q on a Group", attr)
	}
	return nil
}

func (h *Handler) deleteGroup(w http.ResponseWriter, r *http.Request, caller *Caller, id string) {
	cur, etag, rerr := h.readAuthoritativeGroup(r, id)
	if rerr != nil {
		h.writeError(w, rerr)
		return
	}
	if e := checkIfMatch(r, etag); e != nil {
		h.record(r, caller, auditRecord{typ: audit.AppSCIMGroup, op: "delete", target: cur.ID, err: e})
		h.writeError(w, e)
		return
	}
	ctx := withWriteCaller(r.Context(), WriteCaller{Credential: caller.Credential, Holder: caller.Holder})
	res, err := h.dir.DeleteGroup(ctx, cur, conditional(r))
	e := errAs(err)
	if e != nil && e.Status == http.StatusPreconditionFailed {
		e = h.preconditionFailedGroup(r, cur.ID)
	}
	h.record(r, caller, auditRecord{typ: audit.AppSCIMGroup, op: "delete", target: cur.ID, reason: reasonDeleted, res: res, err: e})
	if e != nil {
		h.writeError(w, e)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
