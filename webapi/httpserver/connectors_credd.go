package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// A direct connector's access token in the credd.
//
// What goes there is an ACCESS token, in the credmon's .use form, never
// the refresh token and never the client secret. The credd hands a user
// their own credentials back (CREDD_GET_TOKEN), so whatever is stored
// there is something the user can read; a refresh token is only useful
// with the client secret, and the secret never leaves this server. So
// this server stays the one party that refreshes, and replaces the
// stored token before it expires for as long as the user keeps using it
// (see startConnectorCreddRefresher).
//
// Stored with NeedRefresh=false under the connector's own service name
// and with no .meta, per CONNECTORS.md "The credd is a directory we
// share with the sysadmin": no credmon picks it up.

// creddActLifetime is the life of the credential minted to act as the
// owner against the credd. Used at once and never handed out.
const creddActLifetime = 2 * time.Minute

// creddAuthz is what storing and reading one's own credential needs:
// STORE_CRED and CREDD_GET_TOKEN are both registered at WRITE
// (condor_credd/credd.cpp).
var creddAuthz = []string{"WRITE"}

// creddRefreshInterval is how often the refresher looks. Each look is
// one credd read per active user; a refresh happens only past the
// token's half-life.
const creddRefreshInterval = 5 * time.Minute

// creddToken is the stored document: the credmon .use fields, plus
// issued_at so the refresher can find the token's half-life.
type creddToken struct {
	AccessToken string  `json:"access_token"`
	TokenType   string  `json:"token_type"`
	ExpiresIn   int64   `json:"expires_in,omitempty"`
	ExpiresAt   float64 `json:"expires_at,omitempty"`
	IssuedAt    float64 `json:"issued_at,omitempty"`
}

// connectorLocks serializes work on one grant, so a request and the
// refresher do not refresh it at once, write the credd out of order, or
// overwrite a grant being replaced or forgotten.
//
// A one-slot channel rather than a mutex, so a waiter gives up when its
// own context ends: a provider that stops answering must not hold every
// request for that grant past its deadline.
type connectorLocks struct{ m sync.Map }

func (l *connectorLocks) lock(ctx context.Context, subject string, id connectors.ID) (func(), error) {
	v, _ := l.m.LoadOrStore(subject+"\x00"+id.String(), make(chan struct{}, 1))
	slot := v.(chan struct{})
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for another use of this credential: %w", ctx.Err())
	}
}

// connectorRefreshTimeout bounds one refresh and credd write, so a
// provider or credd that accepts a connection and never answers cannot
// hold a grant's lock, or the refresher, indefinitely.
const connectorRefreshTimeout = time.Minute

// refreshConnectorGrant exchanges a user's stored grant for an access
// token, and records the refresh -- including a refresh token the
// provider rotated, which would otherwise be lost and leave the grant to
// end when the first one does.
func (s *Handler) refreshConnectorGrant(
	ctx context.Context,
	def connectors.Definition,
	user string,
) (connectors.AccessToken, error) {
	store := s.connectorStore()
	if store == nil {
		return connectors.AccessToken{}, errors.New("no credential store is configured")
	}
	refresh, err := store.RefreshToken(ctx, user, def.ID)
	if err != nil {
		return connectors.AccessToken{}, errNotConnected
	}
	secret, err := s.connectorSecret(ctx, def)
	if err != nil {
		return connectors.AccessToken{}, fmt.Errorf("%w: %w", errSecretUnreadable, err)
	}
	ctx, cancel := context.WithTimeout(ctx, connectorRefreshTimeout)
	defer cancel()
	tok, err := s.connectorFlow().Refresh(ctx, def, secret, string(refresh))
	if err != nil {
		return connectors.AccessToken{}, err
	}
	if err := store.Refreshed(ctx, user, def.ID, []byte(tok.RefreshToken)); err != nil {
		// The access token is good. Losing a rotated refresh token
		// shortens the grant, so it is worth an error line, not a
		// failed request.
		s.logger.Error(logging.DestinationHTTP, "could not record a connector refresh",
			"connector", def.ID.String(), "user", user, "rotated", tok.RefreshToken != "", "error", err)
	}
	return tok, nil
}

// errNotConnected is a user with no stored grant for the connector.
var errNotConnected = errors.New("not connected")

// errSecretUnreadable is a connector whose client secret could not be
// read: the server's configuration, not the provider, and answered 503
// as finishConnect answers it.
var errSecretUnreadable = errors.New("its client secret could not be read")

// exportToCredd refreshes user's grant and stores the access token in
// the credd as user. ctx must already act as user (actAsOwner).
//
// byUser is whether the user asked. Only that counts as use: it is what
// HTTP_API_CONNECTOR_CREDD_KEEPALIVE measures from, and a refresher that
// recorded its own writes as use would never let the keepalive run out.
func (s *Handler) exportToCredd(
	ctx context.Context,
	def connectors.Definition,
	user string,
	byUser bool,
) (creddToken, error) {
	credd := s.getCredd()
	if credd == nil || !s.creddAvailable.Load() {
		return creddToken{}, errCreddUnavailable
	}
	tok, err := s.refreshConnectorGrant(ctx, def, user)
	if err != nil {
		return creddToken{}, err
	}
	now := time.Now()
	doc := creddToken{
		AccessToken: tok.Token,
		TokenType:   "Bearer",
		IssuedAt:    float64(now.Unix()),
	}
	if !tok.Expiry.IsZero() {
		doc.ExpiresAt = float64(tok.Expiry.Unix())
		doc.ExpiresIn = int64(time.Until(tok.Expiry).Seconds())
	}
	// The access token is marshaled on purpose: this document is what
	// goes to the credd for the user's jobs to read.
	raw, err := json.Marshal(doc) //nolint:gosec // G117: see above
	if err != nil {
		return creddToken{}, err
	}
	noRefresh := false
	putCtx, cancel := context.WithTimeout(ctx, connectorRefreshTimeout)
	defer cancel()
	if err := credd.PutServiceCred(putCtx, htcondor.CredTypeOAuth, raw, def.Service, "", "", &noRefresh); err != nil {
		return creddToken{}, fmt.Errorf("storing the token in the credd: %w", err)
	}
	if byUser {
		if err := s.connectorStore().MarkUsed(ctx, user, def.ID); err != nil {
			s.logger.Warn(logging.DestinationHTTP, "could not record connector use",
				"connector", def.ID.String(), "user", user, "error", err)
		}
	}
	return doc, nil
}

var errCreddUnavailable = errors.New("the credd is not available")

// readCreddToken reads the stored document back. Found is false when the
// credd holds nothing under the service. ctx must act as the owner.
func (s *Handler) readCreddToken(ctx context.Context, def connectors.Definition) (creddToken, bool, error) {
	credd := s.getCredd()
	if credd == nil || !s.creddAvailable.Load() {
		return creddToken{}, false, errCreddUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, connectorRefreshTimeout)
	defer cancel()
	raw, err := credd.GetCredential(ctx, htcondor.CredTypeOAuth, def.Service, "", "")
	if errors.Is(err, htcondor.ErrCredentialNotFound) {
		return creddToken{}, false, nil
	}
	if err != nil {
		return creddToken{}, false, err
	}
	var doc creddToken
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Something else wrote this name. Report it as present and
		// unreadable rather than overwrite it on a timer.
		return creddToken{}, true, fmt.Errorf("the credd's %s credential is not one this server wrote: %w",
			def.Service, err)
	}
	return doc, true, nil
}

// connectorCredd answers /api/v1/connect/{ns}:{name}/credd:
//
//	GET     whether the token is in the credd, and until when
//	POST    store a fresh token there (and keep it fresh while used)
//	DELETE  remove it
//
// Browser session only, like every connect endpoint. The token itself is
// never in a response: the credd and the job are where it goes.
func (s *Handler) connectorCredd(w http.ResponseWriter, r *http.Request, session *SessionData, def connectors.Definition) {
	if def.Kind != connectors.KindOAuth2 || def.Transfer != connectors.TransferDirect {
		s.writeError(w, http.StatusConflict, fmt.Sprintf(
			"Connector %q does not store tokens in the credd (its transfer is %q, not direct)",
			def.ID, def.Transfer))
		return
	}
	if s.multi != nil {
		// Which credd is the routed AP's problem (CONNECTORS.md,
		// "Multi-AP: which credd?"), and the refresher could not reach
		// it without a request anyway.
		s.writeError(w, http.StatusNotImplemented,
			"Storing connector tokens in the credd is not available in multi-AP mode")
		return
	}
	ctx, err := s.actAsOwner(r.Context(), session.Username, creddAuthz, creddActLifetime)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "could not act as the user for the credd",
			"connector", def.ID.String(), "user", session.Username, "error", err)
		s.writeError(w, http.StatusServiceUnavailable, "Could not reach the credd as you")
		return
	}

	unlock, err := s.connectorGrantLocks.lock(r.Context(), session.Username, def.ID)
	if err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "This credential is busy; try again")
		return
	}
	defer unlock()

	resp := map[string]any{"connector": def.ID.String(), "service": def.Service}
	switch r.Method {
	case http.MethodGet:
		doc, found, err := s.readCreddToken(ctx, def)
		if err != nil && !found {
			s.creddError(w, def, session.Username, err)
			return
		}
		resp["stored"] = found
		if found && doc.ExpiresAt > 0 {
			resp["expires_at"] = time.Unix(int64(doc.ExpiresAt), 0).UTC()
		}
	case http.MethodPost:
		doc, err := s.exportToCredd(ctx, def, session.Username, true)
		if err != nil {
			s.creddError(w, def, session.Username, err)
			return
		}
		s.logger.Info(logging.DestinationHTTP, "stored a connector token in the credd",
			"connector", def.ID.String(), "user", session.Username, "service", def.Service)
		resp["stored"] = true
		if doc.ExpiresAt > 0 {
			resp["expires_at"] = time.Unix(int64(doc.ExpiresAt), 0).UTC()
		}
	case http.MethodDelete:
		if err := s.deleteCreddToken(ctx, def); err != nil {
			s.creddError(w, def, session.Username, err)
			return
		}
		resp["stored"] = false
	default:
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, resp)
}

func (s *Handler) deleteCreddToken(ctx context.Context, def connectors.Definition) error {
	credd := s.getCredd()
	if credd == nil || !s.creddAvailable.Load() {
		return errCreddUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, connectorRefreshTimeout)
	defer cancel()
	err := credd.DeleteServiceCred(ctx, htcondor.CredTypeOAuth, def.Service, "", "")
	if errors.Is(err, htcondor.ErrCredentialNotFound) {
		return nil
	}
	return err
}

// creddError answers a failed credd operation with something a page can
// act on.
func (s *Handler) creddError(w http.ResponseWriter, def connectors.Definition, user string, err error) {
	switch {
	case errors.Is(err, errNotConnected):
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"connector":   def.ID.String(),
			"connected":   false,
			"connect_url": connectURL(def.ID),
		})
	case errors.Is(err, connectors.ErrNeedsConsent):
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"connector":     def.ID.String(),
			"connected":     false,
			"needs_consent": true,
			"connect_url":   connectURL(def.ID),
		})
	case errors.Is(err, errCreddUnavailable):
		s.writeError(w, http.StatusServiceUnavailable, "Credential service (credd) is not available")
	case errors.Is(err, errSecretUnreadable):
		s.logger.Error(logging.DestinationHTTP, "connector has no usable client secret",
			"connector", def.ID.String(), "error", err)
		s.writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("Connector %q is not usable; its client secret could not be read", def.ID))
	default:
		s.logger.Warn(logging.DestinationHTTP, "a connector credd operation failed",
			"connector", def.ID.String(), "user", user, "error", err)
		s.writeError(w, http.StatusBadGateway, "Could not store or read the token")
	}
}

// --- the refresher ---------------------------------------------------

// setCreddKeepalive reads HTTP_API_CONNECTOR_CREDD_KEEPALIVE, at
// startup and on every reconfigure.
func (s *Handler) setCreddKeepalive(params *config.Config) {
	s.connectorCreddKeepalive.Store(int64(knobs.ConnectorCreddKeepalive.Get(params)))
}

func (s *Handler) creddKeepalive() time.Duration {
	return time.Duration(s.connectorCreddKeepalive.Load())
}

// startConnectorCreddRefresher keeps direct connectors' tokens in the
// credd from expiring under jobs that use them.
//
// It replaces a stored token past its half-life, for a user who stored
// one within HTTP_API_CONNECTOR_CREDD_KEEPALIVE, and only while the
// credd still holds it: the credd drops a user's credentials once they
// have had no jobs for a while, and that is taken as the user being done
// rather than undone on a timer.
//
// Acts as each owner (actAsOwner), never as this daemon. Refused in
// multi-AP mode for the reason startConnectorOutputSweeper is.
func (s *Handler) startConnectorCreddRefresher(ctx context.Context) {
	if s.multi != nil || s.connectorStore() == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(creddRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.refreshCreddTokens(ctx, time.Now())
			case <-ctx.Done():
				return
			}
		}
	}()
}

// refreshCreddTokens is one pass of the refresher.
func (s *Handler) refreshCreddTokens(ctx context.Context, now time.Time) {
	store := s.connectorStore()
	if store == nil || s.getCredd() == nil || !s.creddAvailable.Load() {
		return
	}
	keepalive := s.creddKeepalive()
	for _, def := range s.connectorDefinitions() {
		if !def.Enabled || def.Kind != connectors.KindOAuth2 || def.Transfer != connectors.TransferDirect {
			continue
		}
		creds, err := store.CredentialsFor(ctx, def.ID)
		if err != nil {
			s.logger.Warn(logging.DestinationHTTP, "could not list connector credentials",
				"connector", def.ID.String(), "error", err)
			continue
		}
		for _, c := range creds {
			if ctx.Err() != nil {
				return
			}
			if c.LastUsedAt.IsZero() || now.Sub(c.LastUsedAt) > keepalive {
				continue
			}
			s.refreshOneCreddToken(ctx, def, c.Subject, now)
		}
	}
}

// refreshOneCreddToken replaces one user's stored token if it is past
// its half-life. Errors are logged, never fatal to the pass.
func (s *Handler) refreshOneCreddToken(ctx context.Context, def connectors.Definition, user string, now time.Time) {
	// Group membership is re-read now, not taken from when the user
	// connected: removing somebody from the group stops this.
	if !s.permitsWithoutSession(ctx, def, user) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*connectorRefreshTimeout)
	defer cancel()
	actCtx, err := s.actAsOwner(ctx, user, creddAuthz, creddActLifetime)
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "connector credd refresh: could not act as the user",
			"connector", def.ID.String(), "user", user, "error", err)
		return
	}
	unlock, err := s.connectorGrantLocks.lock(ctx, user, def.ID)
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "connector credd refresh: the credential stayed busy",
			"connector", def.ID.String(), "user", user)
		return
	}
	defer unlock()

	doc, found, err := s.readCreddToken(actCtx, def)
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "connector credd refresh: could not read the stored token",
			"connector", def.ID.String(), "user", user, "error", err)
		return
	}
	if !found || !creddTokenDue(doc, now) {
		return
	}
	if _, err := s.exportToCredd(actCtx, def, user, false); err != nil {
		s.logger.Warn(logging.DestinationHTTP, "connector credd refresh failed",
			"connector", def.ID.String(), "user", user,
			"needs_consent", errors.Is(err, connectors.ErrNeedsConsent), "error", err)
		return
	}
	s.logger.Info(logging.DestinationHTTP, "replaced a connector token in the credd",
		"connector", def.ID.String(), "user", user)
}

// creddTokenDue reports whether a stored token should be replaced: past
// half its life, within an hour of expiry when its life is unknown, or
// an hour after it was stored when its expiry is unknown too.
func creddTokenDue(doc creddToken, now time.Time) bool {
	if doc.ExpiresAt <= 0 {
		if doc.IssuedAt <= 0 {
			return true
		}
		return now.Sub(time.Unix(int64(doc.IssuedAt), 0)) >= time.Hour
	}
	exp := time.Unix(int64(doc.ExpiresAt), 0)
	if doc.IssuedAt > 0 {
		iat := time.Unix(int64(doc.IssuedAt), 0)
		if exp.After(iat) {
			return now.After(iat.Add(exp.Sub(iat) / 2))
		}
	}
	return exp.Sub(now) < time.Hour
}

// permitsWithoutSession is Definition.Permits for a user with no request
// in hand, decided as the output sweep decides it (connectorStillPermitted):
// a user whose membership can be read and who has left is refused; where
// nothing can report membership, which is most access points with an
// identity provider, the refresh proceeds and says so.
func (s *Handler) permitsWithoutSession(ctx context.Context, def connectors.Definition, user string) bool {
	if !connectorGroupCheckNeeded(def) {
		return true
	}
	groups, answered := s.liveGroupsFor(ctx, user)
	allowed, note := connectorStillPermitted(def, groups, answered)
	switch {
	case !allowed:
		s.logger.Warn(logging.DestinationHTTP, "connector credd refresh: "+note,
			"connector", def.ID.String(), "user", user)
	case note != "":
		s.logger.Debug(logging.DestinationHTTP, "connector credd refresh: "+note,
			"connector", def.ID.String(), "user", user)
	}
	return allowed
}
