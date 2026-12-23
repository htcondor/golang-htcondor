package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// An administrator may change the scopes a client is registered for. The
// change bounds what the client may ASK for from then on; it grants nobody
// anything:
//
//   - a grant keeps the scopes it was authorized with. fosite's refresh
//     handler re-grants exactly the original grant's scopes, so a scope
//     added to the client reaches a user only through a new authorization,
//     and the consent page is shown for every authorization;
//   - a grant holding a scope the client no longer has fails its next
//     refresh with invalid_scope, since fosite checks each granted scope
//     against the client's, and its user authorizes again.
//
// idTokenScope is edited here like any other scope, but it is stored as the
// allow_idtoken column (withIDTokenScope); projectScopeRoot follows it.

// clientScopePolicy is the part of a client row a scope edit reads.
type clientScopePolicy struct {
	// Stored is the scopes column, which may name idTokenScope or
	// projectScopeRoot whatever allow_idtoken says.
	Stored       []string
	AllowIDToken bool
}

// Effective is the client's scopes as the admin page shows and edits them:
// the stored list with idTokenScope present exactly when the client may hold
// it, and without projectScopeRoot, which follows idTokenScope.
func (p clientScopePolicy) Effective() []string {
	return effectiveClientScopes(p.Stored, p.AllowIDToken)
}

// effectiveClientScopes is clientScopePolicy.Effective for a list row.
func effectiveClientScopes(stored []string, allowIDToken bool) []string {
	out := make([]string, 0, len(stored)+1)
	for _, s := range stored {
		if s != idTokenScope && s != projectScopeRoot {
			out = append(out, s)
		}
	}
	if allowIDToken {
		out = append(out, idTokenScope)
	}
	return out
}

// readClientScopePolicy reads a client's scopes and allow_idtoken. found is
// false when the table holds no such client.
func readClientScopePolicy(ctx context.Context, db *sql.DB, clientID string) (policy clientScopePolicy, found bool, err error) {
	var scopes string
	var allow int
	err = db.QueryRowContext(ctx,
		`SELECT scopes, allow_idtoken FROM oauth2_clients WHERE id = ?`, clientID).Scan(&scopes, &allow)
	if errors.Is(err, sql.ErrNoRows) {
		return clientScopePolicy{}, false, nil
	}
	if err != nil {
		return clientScopePolicy{}, false, err
	}
	return clientScopePolicy{Stored: decodeStringList(scopes), AllowIDToken: allow != 0}, true, nil
}

// clientScopeEdit is a validated scope change, ready to store.
type clientScopeEdit struct {
	// Stored is the new scopes column: the requested list without
	// idTokenScope and projectScopeRoot.
	Stored       []string
	AllowIDToken bool
	// Was and Now are the effective scopes before and after.
	Was, Now []string
}

// errClientScopeEdit is a scope change refused for what it asks, with the
// HTTP status to answer it with.
type errClientScopeEdit struct {
	status int
	msg    string
}

func (e *errClientScopeEdit) Error() string { return e.msg }

// planClientScopeEdit validates a requested scope list against the client's
// current one. A scope is accepted when client creation accepts it
// (supportedClientScopes) or when the client already holds it, so a client
// registered under a scope that is no longer offered can be edited without
// first losing it. idTokenAllowed, when the request also sets it, has to
// agree with whether the list names idTokenScope.
func planClientScopeEdit(clientID string, current clientScopePolicy, requested []string, idTokenAllowed *bool) (*clientScopeEdit, error) {
	// Its scope set is what keeps a placement token to the placement
	// endpoints, and seedPlacementClient resets it at every start.
	if clientID == placementClientID {
		return nil, &errClientScopeEdit{http.StatusConflict, "The placement client's scopes cannot be changed"}
	}
	if len(requested) == 0 {
		return nil, &errClientScopeEdit{http.StatusBadRequest, "At least one scope is required"}
	}

	held := make(map[string]bool, len(current.Stored))
	for _, s := range current.Stored {
		held[s] = true
	}
	seen := make(map[string]bool, len(requested))
	var unsupported, duplicate []string
	stored := make([]string, 0, len(requested))
	wantIDToken := false
	for _, s := range requested {
		if seen[s] {
			duplicate = append(duplicate, s)
			continue
		}
		seen[s] = true
		switch {
		case s == idTokenScope:
			wantIDToken = true
		case s == projectScopeRoot:
			// Follows idTokenScope; nothing to store.
		case supportedClientScopes[s] || held[s]:
			stored = append(stored, s)
		default:
			unsupported = append(unsupported, s)
		}
	}
	if len(unsupported) > 0 {
		return nil, &errClientScopeEdit{http.StatusBadRequest,
			fmt.Sprintf("Unsupported scope: %s", strings.Join(unsupported, ", "))}
	}
	if len(duplicate) > 0 {
		return nil, &errClientScopeEdit{http.StatusBadRequest,
			fmt.Sprintf("Duplicate scope: %s", strings.Join(duplicate, ", "))}
	}
	if idTokenAllowed != nil && *idTokenAllowed != wantIDToken {
		return nil, &errClientScopeEdit{http.StatusBadRequest,
			fmt.Sprintf("idtoken_allowed disagrees with whether scopes names %s; send one or the other", idTokenScope)}
	}

	return &clientScopeEdit{
		Stored:       stored,
		AllowIDToken: wantIDToken,
		Was:          current.Effective(),
		Now:          effectiveClientScopes(stored, wantIDToken),
	}, nil
}

// Changed reports whether the edit changes the client's effective scopes.
func (e *clientScopeEdit) Changed() bool {
	return !slices.Equal(e.Was, e.Now)
}

// storeClientScopes writes a scope edit. It reports false when there is no
// such client.
func storeClientScopes(ctx context.Context, db *sql.DB, clientID string, edit *clientScopeEdit) (bool, error) {
	scopesJSON, err := json.Marshal(edit.Stored)
	if err != nil {
		return false, err
	}
	allow := 0
	if edit.AllowIDToken {
		allow = 1
	}
	res, err := db.ExecContext(ctx,
		`UPDATE oauth2_clients SET scopes = ?, allow_idtoken = ? WHERE id = ?`,
		string(scopesJSON), allow, clientID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
