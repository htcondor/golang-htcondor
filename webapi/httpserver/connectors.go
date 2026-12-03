package httpserver

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Wiring the connectors package into the server: where a definition
// comes from, and which of the two sources wins.
//
// Nothing is snapshotted here. The config source holds the
// *config.Config and reads on each lookup, as siteapps.ConfigPolicy
// does, so there is one copy of the answer and no second one to go
// stale; a reconfigure replaces the whole source. See
// SetConnectorConfig.

// newConnectors builds the connector machinery at startup.
func (s *Handler) newConnectors(params *config.Config) {
	s.connectorConfig = connectorConfigFor(params)
	s.connectorStored = connectors.NewStore(s.db, s.sealer)
	s.connectorFlows = connectors.NewFlow()
	s.connectorOutputSweepInterval = s.outputSweepIntervalFor(params)
	s.setCreddKeepalive(params)
}

// outputSweepIntervalFor reads HTTP_API_CONNECTOR_OUTPUT_SWEEP_INTERVAL.
//
// Unset is OFF, unlike most intervals here, because what this one starts
// writes to a user's Google account while they are not present. An
// operator turns that on by naming a cadence; there is no default
// cadence to fall back to, so a malformed value leaves it off rather
// than silently picking one.
//
// Read at startup. The running ticker does not re-read it, so changing
// it takes a restart rather than a condor_reconfig -- said here because
// the rest of the connector configuration does reload.
func (s *Handler) outputSweepIntervalFor(params *config.Config) time.Duration {
	if params == nil {
		return 0
	}
	key := knobs.ConnectorOutputSweepInterval.Name()
	raw, ok := params.Get(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0
	}
	raw = strings.TrimSpace(raw)
	// A bare number has no unit, which time.ParseDuration refuses --
	// and that refusal is wanted: "5" could be seconds or minutes, and
	// guessing wrong on this knob means sweeping 60 times too often.
	d, err := time.ParseDuration(raw)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP,
			"Could not read the connector output sweep interval; the sweep stays off",
			"parameter", key, "value", raw, "error", err,
			"expected", "a duration with a unit, such as 5m")
		return 0
	}
	if d <= 0 {
		return 0
	}
	// A sub-minute sweep asks the queue and Google about the same
	// finished jobs faster than they can change, and a provider's rate
	// limit is a real consequence. Raise it and say so.
	if d < time.Minute {
		s.logger.Warn(logging.DestinationHTTP,
			"The connector output sweep interval is below one minute; using one minute",
			"parameter", key, "value", raw)
		d = time.Minute
	}
	return d
}

// connectorConfigFor builds the configuration-backed source.
//
// The nil check is load-bearing, exactly as it is in
// siteapps.configPolicyFor: a nil *config.Config placed in an interface
// makes an interface that is NOT nil, so every lookup would call a
// method on a nil pointer rather than finding nothing.
func connectorConfigFor(params *config.Config) *connectors.ConfigSource {
	if params == nil {
		return connectors.NewConfigSource(nil)
	}
	return connectors.NewConfigSource(params)
}

// SetConnectorConfig installs connector policy from a freshly-loaded
// configuration.
//
// Called on EVERY reconfigure rather than when a parameter is seen to
// change, for the reason site apps is: a connector's definition is
// spread over a parameter per connector per setting, and declaring a
// new connector adds names nothing was watching. A diff over the names
// that existed before cannot see a name that did not.
//
// The client secret is re-read by whoever uses it rather than cached
// here, so a rotated secret at an unchanged path takes effect too --
// the path is in the configuration and the bytes are not, so no diff
// could see that edit either.
func (s *Handler) SetConnectorConfig(params *config.Config) {
	s.connectorConfig = connectorConfigFor(params)
	s.setCreddKeepalive(params)
	if dups := connectors.MacroCollision(s.connectorConfig.IDs()); len(dups) > 0 {
		for macro, ids := range dups {
			s.logger.Error(logging.DestinationHTTP,
				"two connectors share one configuration parameter name; neither is usable",
				"parameter", macro, "connectors", fmt.Sprint(ids))
		}
	}
}

func (s *Handler) connectorStore() *connectors.Store {
	if s == nil {
		return nil
	}
	return s.connectorStored
}

func (s *Handler) connectorFlow() *connectors.Flow {
	if s.connectorFlows == nil {
		s.connectorFlows = connectors.NewFlow()
	}
	return s.connectorFlows
}

// connectorDefinition resolves one connector from whichever source
// declares it.
//
// THE CONFIGURATION WINS. A stored row for an id the configuration also
// declares is shadowed, and the admin page reports it as shadowed
// rather than hiding it -- a row that silently loses is an operator
// editing a form to no effect and finding out from a user.
func (s *Handler) connectorDefinition(id connectors.ID) (connectors.Definition, bool) {
	if d, ok := s.connectorConfig.Definition(id); ok {
		return d, true
	}
	store := s.connectorStore()
	if store == nil {
		return connectors.Definition{}, false
	}
	stored, found, err := store.Connector(context.Background(), id)
	if err != nil || !found {
		return connectors.Definition{}, false
	}
	return s.definitionFromStored(stored), true
}

// connectorDefinitions lists every connector either source declares,
// configuration first, by id.
func (s *Handler) connectorDefinitions() []connectors.Definition {
	byID := map[string]connectors.Definition{}

	if store := s.connectorStore(); store != nil {
		rows, err := store.Connectors(context.Background())
		if err != nil {
			s.logger.Warn(logging.DestinationHTTP, "could not list stored connectors", "error", err)
		}
		for _, row := range rows {
			byID[row.ID.String()] = s.definitionFromStored(row)
		}
	}
	// Second, so a configured connector overwrites a stored one of the
	// same id rather than the other way round.
	for _, id := range s.connectorConfig.IDs() {
		if d, ok := s.connectorConfig.Definition(id); ok {
			byID[id.String()] = d
		}
	}

	out := make([]connectors.Definition, 0, len(byID))
	for _, d := range byID {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID.String() < out[j].ID.String() })
	return out
}

// definitionFromStored turns a database row into a definition, filling
// in whatever its builtin ships.
func (s *Handler) definitionFromStored(row connectors.Stored) connectors.Definition {
	d := connectors.Definition{
		ID:               row.ID,
		Kind:             row.Kind,
		ClientID:         row.ClientID,
		AuthorizationURL: row.AuthorizationURL,
		TokenURL:         row.TokenURL,
		Scopes:           row.Scopes,
		Groups:           row.Groups,
		Transfer:         row.Transfer,
		TokenFormat:      row.TokenFormat,
		Credd:            row.Credd,
		Enabled:          row.Enabled,
		Service:          row.ID.Service(s.connectorConfig.ServicePrefix()),
		Origin:           "stored",
	}
	if b, ok := connectors.Lookup(row.ID); ok {
		if d.AuthorizationURL == "" {
			d.AuthorizationURL = b.AuthorizationURL
		}
		if d.TokenURL == "" {
			d.TokenURL = b.TokenURL
		}
		if len(d.Scopes) == 0 {
			d.Scopes = b.DefaultScopes
		}
		if d.Kind == "" {
			d.Kind = b.Kind
		}
		d.AuthStyle = b.AuthStyle
	}
	d.ApplyTokenFormat()
	return d
}

// connectorSecret reads a connector's client secret.
//
// From the file the configuration names, or from the sealed column for
// a stored one. Re-read on each use rather than cached, so a rotated
// secret takes effect without a restart.
func (s *Handler) connectorSecret(ctx context.Context, d connectors.Definition) (string, error) {
	if d.ClientSecretFile != "" {
		b, err := d.ClientSecret()
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	store := s.connectorStore()
	if store == nil {
		return "", fmt.Errorf("connector %s has no stored client secret and no %s",
			d.ID, d.ID.ConfigKey("CLIENT_SECRET_FILE"))
	}
	b, err := store.ClientSecret(ctx, d.ID)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// --- the browser picker, and the policy that has to allow it ---------

// PickerOrigins is the set of origins a connector's file chooser needs
// the Content-Security-Policy to allow.
//
// Google's Picker is not a library this server can host: it loads from
// apis.google.com, renders its chooser in a docs.google.com IFRAME, and
// talks to googleapis.com. The page's CSP is default-src 'self', so
// every one of those is refused by the browser unless named -- and this
// repository has already shipped a browser-side feature that was
// blocked in every real browser and silent about it (the site-apps
// update badge). So the directives are widened here, from the
// connector's own definition, and asserted in a test.
type PickerOrigins struct {
	// Script is where the chooser's own code is loaded from.
	Script []string
	// Frame is where it renders. A CSP with no frame-src falls back to
	// default-src, so an iframe to another origin is blocked without
	// this and the chooser appears as an empty box.
	Frame []string
	// Connect is what it calls.
	Connect []string
	// Img is where its thumbnails come from.
	Img []string
}

// pickerOrigins returns the origins the configured CHOOSERS need.
//
// Driven by the pickers, not by the connectors. A chooser is a
// provider's and belongs to the page; two connectors for the same
// provider share one, and a connector with no chooser contributes
// nothing however it is configured. An earlier version drove this from
// a boolean on each connector, which widened the policy for sites that
// only ever named job inputs.
//
// Deduplicated by ORIGIN, because that is what the directive holds:
// two choosers for one provider must not list it twice.
func (s *Handler) pickerOrigins() PickerOrigins {
	// A test points every directive at its stand-in, so the policy
	// under test is the policy that ships.
	if s.connectorPickerOverride != nil {
		return *s.connectorPickerOverride
	}

	var out PickerOrigins
	seen := map[string]bool{}
	add := func(dst *[]string, origins []string) {
		for _, o := range origins {
			key := fmt.Sprintf("%p:%s", dst, o)
			if seen[key] {
				continue
			}
			seen[key] = true
			*dst = append(*dst, o)
		}
	}
	for _, p := range s.connectorConfig.Pickers() {
		def, ok := p.Def()
		if !ok {
			continue
		}
		add(&out.Script, def.Script)
		add(&out.Frame, def.Frame)
		add(&out.Connect, def.Connect)
		add(&out.Img, def.Img)
	}
	return out
}
