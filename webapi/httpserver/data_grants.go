package httpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// dataGrants is dataapi.Grants over this server's connectors: a data
// source with a connector is listed with the caller's own token from it.
type dataGrants struct{ h *Handler }

// grantSubject is the subject actor's grant of id is stored under.
//
// A grant is stored under the browser session's username, and a bearer
// caller is named as the schedd maps it, so the same local account can
// arrive as "alice" or as "alice@<UID_DOMAIN>". Within UID_DOMAIN the
// two are one account, so both spellings are tried. Nothing else is: a
// placementd account is matched exactly, since its domain is not this
// access point's.
func (g dataGrants) grantSubject(ctx context.Context, actor string, id connectors.ID) (string, bool) {
	store := g.h.connectorStore()
	if store == nil || actor == "" {
		return "", false
	}
	candidates := []string{actor}
	if !ownerscope.UserScoped(ctx) && g.h.uidDomain != "" {
		if i := strings.LastIndex(actor, "@"); i < 0 {
			candidates = append(candidates, actor+"@"+g.h.uidDomain)
		} else if i > 0 && strings.EqualFold(actor[i+1:], g.h.uidDomain) {
			candidates = append(candidates, actor[:i])
		}
	}
	for _, subject := range candidates {
		if _, found, err := store.Credential(ctx, subject, id); err == nil && found {
			return subject, true
		}
	}
	return "", false
}

// definition is the enabled connector id, or why a source using it
// cannot be listed.
func (g dataGrants) definition(id connectors.ID) (connectors.Definition, error) {
	def, ok := g.h.connectorDefinition(id)
	switch {
	case !ok:
		return def, dataapi.Refuse(dataapi.ErrUnavailable,
			fmt.Sprintf("the connector %s is not configured on this access point", id))
	case !def.Enabled:
		return def, dataapi.Refuse(dataapi.ErrUnavailable, fmt.Sprintf("the connector %s is turned off", id))
	case def.Kind != connectors.KindOAuth2:
		return def, dataapi.Refuse(dataapi.ErrUnavailable,
			fmt.Sprintf("the connector %s is not an oauth2 connector, so it holds no token to list with", id))
	}
	return def, nil
}

func (g dataGrants) Token(ctx context.Context, actor string, id connectors.ID) (string, error) {
	def, err := g.definition(id)
	if err != nil {
		return "", err
	}
	subject, ok := g.grantSubject(ctx, actor, id)
	if !ok {
		return "", dataapi.Refuse(dataapi.ErrNotConnected,
			fmt.Sprintf("you have not connected your %s account; connect it at %s", id, g.ConnectURL(id)))
	}
	if !g.h.permitsWithoutSession(ctx, def, subject) {
		return "", dataapi.Refuse(dataapi.ErrNotConnected,
			fmt.Sprintf("you are no longer in a group that may use the connector %s", id))
	}
	token, err := g.h.connectorListingToken(ctx, def, subject)
	switch {
	case errors.Is(err, errSecretUnreadable):
		return "", dataapi.Refuse(dataapi.ErrUnavailable, err.Error())
	case errors.Is(err, connectors.ErrNeedsConsent):
		return "", dataapi.Refuse(dataapi.ErrReconnect,
			fmt.Sprintf("your %s account has to be connected again; reconnect it at %s", id, g.ConnectURL(id)))
	}
	return token, err
}

func (g dataGrants) Connected(ctx context.Context, actor string, id connectors.ID) bool {
	_, ok := g.grantSubject(ctx, actor, id)
	return ok
}

// ConnectURL is absolute where this server knows its own address, so an
// agent can hand it to its user.
func (g dataGrants) ConnectURL(id connectors.ID) string {
	return strings.TrimSuffix(g.h.httpBaseURL, "/") + connectURL(id)
}
