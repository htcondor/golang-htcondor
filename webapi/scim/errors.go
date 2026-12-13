package scim

import (
	"errors"
	"fmt"
	"net/http"

	htcondor "github.com/htcondor/golang-htcondor"
)

// SCIM scimType values (RFC 7644 section 3.12) this server sends.
const (
	ScimTypeInvalidFilter = "invalidFilter"
	ScimTypeTooMany       = "tooMany"
	ScimTypeUniqueness    = "uniqueness"
	ScimTypeMutability    = "mutability"
	ScimTypeInvalidSyntax = "invalidSyntax"
	ScimTypeInvalidPath   = "invalidPath"
	ScimTypeInvalidValue  = "invalidValue"
	ScimTypeNoTarget      = "noTarget"
)

// retryAfterSeconds is the Retry-After a 503 carries.
const retryAfterSeconds = 30

// Error is a SCIM error response: an HTTP status, an optional scimType and a
// detail for the client.
type Error struct {
	Status   int
	ScimType string
	Detail   string
	// ETag, when set, is sent as the response's ETag header: a 412 carries
	// the resource's current one.
	ETag string
}

func (e *Error) Error() string {
	if e.ScimType != "" {
		return fmt.Sprintf("%d %s: %s", e.Status, e.ScimType, e.Detail)
	}
	return fmt.Sprintf("%d: %s", e.Status, e.Detail)
}

func errorf(status int, scimType, format string, args ...any) *Error {
	return &Error{Status: status, ScimType: scimType, Detail: fmt.Sprintf(format, args...)}
}

// errNotFound is a resource that does not exist, or a deleted user.
func errNotFound(kind, id string) *Error {
	return errorf(http.StatusNotFound, "", "%s %q not found", kind, id)
}

// errUnavailable is a source that could not be reached.
func errUnavailable(format string, args ...any) *Error {
	return errorf(http.StatusServiceUnavailable, "", format, args...)
}

// asError maps an error from a source to a SCIM error. A *Error passes
// through; a schedd or placementd refusal keeps its message in detail; any
// other error is a source that could not be reached.
func asError(err error) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	var uerr *htcondor.UserRecordError
	if errors.As(err, &uerr) {
		if uerr.Code == htcondor.UserRecordErrNotFound {
			return errorf(http.StatusNotFound, "", "the schedd has no such record: %s", uerr.Message)
		}
		return errorf(http.StatusInternalServerError, "", "the schedd refused the change: %s", uerr.Error())
	}
	var perr *htcondor.PlacementError
	if errors.As(err, &perr) {
		name := perr.Name()
		switch perr.Code {
		case htcondor.PlacementErrNotFound:
			return errorf(http.StatusNotFound, "", "placementd: %s: %s", name, perr.Message)
		case htcondor.PlacementErrOwnedBySource:
			return errorf(http.StatusConflict, ScimTypeMutability,
				"placementd: %s: the mapfile owns this entry; an administrator must adopt it first: %s", name, perr.Message)
		case htcondor.PlacementErrDuplicate:
			return errorf(http.StatusConflict, ScimTypeUniqueness, "placementd: %s: %s", name, perr.Message)
		case htcondor.PlacementErrInvalidArgument:
			return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "placementd: %s: %s", name, perr.Message)
		case htcondor.PlacementErrVersionMismatch:
			return errorf(http.StatusConflict, "", "placementd: %s: %s", name, perr.Message)
		}
		if name == "" {
			name = fmt.Sprintf("error %d", perr.Code)
		}
		return errorf(http.StatusInternalServerError, "", "placementd: %s: %s", name, perr.Message)
	}
	return errUnavailable("%v", err)
}
