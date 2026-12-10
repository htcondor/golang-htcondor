package connectors

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/htcondor/golang-htcondor/droppriv"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"golang.org/x/oauth2"
)

// Reading connector definitions out of the HTCondor configuration.
//
// Nothing here is snapshotted into a struct of its own: a ConfigSource
// holds the Params and reads on each lookup, as siteapps.ConfigPolicy
// does, so there is one copy of the answer and no second one to go
// stale. A reconfigure replaces the whole source rather than mutating
// it -- see SetConnectorConfig in the HTTP server.

// Params is the part of the HTCondor configuration this package reads.
// *config.Config satisfies it.
//
// An interface rather than the concrete type so tests can state a
// configuration as a map, and so a reconfigure can install a
// freshly-read configuration without this package knowing how one is
// loaded.
type Params interface {
	Get(key string) (string, bool)
	GetBool(key string, def bool) bool
	Keys() []string
}

// Definition is one connector as this server will act on it: the shipped
// definition where there is one, with the operator's settings applied.
type Definition struct {
	ID   ID
	Kind Kind

	ClientID string
	// ClientSecretFile is where the bytes are. The bytes are NOT here
	// and never travel with a Definition: configuration values are
	// public, which is the whole reason the secret is a path.
	ClientSecretFile string

	AuthorizationURL string
	TokenURL         string
	Scopes           []string

	// Groups may use this connector. Empty means nobody, which is what
	// an absent setting means; "*" means every authenticated user.
	Groups []string

	Transfer Transfer
	Enabled  bool

	// Credd is whether users may keep this connector's access token in
	// their credd, for a GAHP or a transfer plugin to read. Separate
	// from Transfer: a GAHP that reads the token has nothing to do with
	// how files reach a job.
	Credd bool

	// Service is the credd service name this connector's credentials are
	// stored under. See ID.Service.
	Service string

	// Origin is the configuration parameter that declared this
	// connector, for the admin page to show and for an operator to grep
	// for afterwards.
	Origin string

	// AuthStyle is how client credentials go on a token request. The
	// zero value means probe; see BuiltinDef.AuthStyle for why that is
	// worth avoiding where the provider is known.
	AuthStyle oauth2.AuthStyle

	// TokenFormat is how the provider's token endpoint shapes its
	// answers. A value this server does not implement is kept as it was
	// written so the admin check can name it; Flow.Begin refuses it.
	TokenFormat TokenFormat

	// KeepRefreshToken renews with the refresh token from the original
	// grant, ignoring any new one a renewal returns.
	KeepRefreshToken bool
}

// ApplyTokenFormat sets what a token format implies about the rest of
// the definition. Called wherever a definition is built, so a connector
// stored from the admin pages behaves as one written in the
// configuration.
func (d *Definition) ApplyTokenFormat() {
	// The Tapis Authenticator reads client credentials from a Basic
	// Authorization header when one is present and from the body when
	// not (controllers.py, TokensResource). Saying which avoids the
	// probe BuiltinDef.AuthStyle describes.
	if d.TokenFormat == TokenFormatTapis && d.AuthStyle == oauth2.AuthStyleAutoDetect {
		d.AuthStyle = oauth2.AuthStyleInHeader
	}
}

// ClientSecret reads the secret from disk.
//
// A method rather than a field, deliberately. The bytes are re-read on
// each use so a rotated secret at an unchanged path takes effect without
// a restart -- a diff of the configuration cannot see an edit to a file
// the configuration merely names.
//
// The secret is a credential, so it is read as root: root whenever the
// process can become root, the process itself only when it cannot.
func (d Definition) ClientSecret() ([]byte, error) {
	if d.ClientSecretFile == "" {
		return nil, fmt.Errorf("connector %s has no %s", d.ID, d.ID.ConfigKey("CLIENT_SECRET_FILE"))
	}
	b, err := readAsRoot(d.ClientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("connector %s: reading %s: %w",
			d.ID, d.ID.ConfigKey("CLIENT_SECRET_FILE"), err)
	}
	return []byte(strings.TrimSpace(string(b))), nil
}

// Permits reports whether a caller in these groups may use the
// connector.
//
// Evaluated against CURRENT membership every time, never against a list
// snapshotted when the credential was granted: a snapshot catches an
// operator changing the policy and misses a user being removed from the
// group, which is the half that matters for taking access away.
func (d Definition) Permits(memberOf []string) bool {
	if len(d.Groups) == 0 {
		return false
	}
	for _, g := range d.Groups {
		if g == wildcardGroup {
			return true
		}
		for _, has := range memberOf {
			if strings.EqualFold(g, has) {
				return true
			}
		}
	}
	return false
}

// wildcardGroup in a connector's group list means every authenticated
// user. Spelled the same as site apps spells it.
const wildcardGroup = "*"

// ConfigSource reads connector definitions from the HTCondor
// configuration.
type ConfigSource struct {
	params Params
	prefix string
}

// NewConfigSource builds a source over a configuration.
//
// The nil check on params is load-bearing, exactly as it is in
// siteapps.configPolicyFor: a nil *config.Config placed in a Params
// interface makes an interface that is NOT nil, so every lookup would
// call a method on a nil pointer rather than finding nothing. A server
// with no HTCondor configuration declares no connectors instead.
func NewConfigSource(params Params) *ConfigSource {
	src := &ConfigSource{params: params, prefix: DefaultServicePrefix}
	if params != nil {
		if v := strings.TrimSpace(knobs.ConnectorPrefix.Get(params)); v != "" {
			src.prefix = v
		}
	}
	return src
}

// ServicePrefix is the credd service-name prefix in force.
func (c *ConfigSource) ServicePrefix() string {
	if c == nil || c.prefix == "" {
		return DefaultServicePrefix
	}
	return c.prefix
}

// IDs lists the connectors the configuration declares, in a fixed order.
//
// Driven by HTTP_API_CONNECTORS rather than by scanning for parameter
// names, so a half-written connector -- a CLIENT_ID typed but the
// connector not yet listed -- is not picked up. The listing is the
// operator saying "this one is ready".
func (c *ConfigSource) IDs() []ID {
	if c == nil || c.params == nil {
		return nil
	}
	names := knobs.ConnectorInstances.Get(c.params)
	if len(names) == 0 {
		return nil
	}
	var out []ID
	seen := map[string]bool{}
	for _, tok := range names {
		id, err := ParseID(tok)
		if err != nil {
			// A malformed entry is skipped here and reported by
			// Validate, which has somewhere to put the message.
			continue
		}
		if seen[id.String()] {
			continue
		}
		seen[id.String()] = true
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// Definition returns the configuration's definition of one connector,
// and whether the configuration declares it at all.
func (c *ConfigSource) Definition(id ID) (Definition, bool) {
	if c == nil || c.params == nil {
		return Definition{}, false
	}
	declared := false
	for _, got := range c.IDs() {
		if got == id {
			declared = true
			break
		}
	}
	if !declared {
		return Definition{}, false
	}

	d := Definition{
		ID:       id,
		Enabled:  true,
		Transfer: TransferSpool,
		Service:  id.Service(c.ServicePrefix()),
		Origin:   knobs.ConnectorInstances.Name(),
	}

	// A builtin supplies everything the operator should not have to
	// know. A site connector supplies nothing and must say all of it.
	if def, ok := Lookup(id); ok {
		d.Kind = def.Kind
		d.AuthorizationURL = def.AuthorizationURL
		d.TokenURL = def.TokenURL
		d.Scopes = append([]string(nil), def.DefaultScopes...)
		d.AuthStyle = def.AuthStyle
	}

	// Lookup, not Get: an absent setting keeps what the shipped
	// definition supplied, and an explicitly empty one overrides it
	// with nothing. SCOPES = [] means "no scopes", not "the shipped
	// scopes".
	set := knobs.Connector(id.MacroID())
	if v, ok := set.Kind().Lookup(c.params); ok {
		d.Kind = Kind(strings.ToLower(v))
	}
	if v, ok := set.ClientID().Lookup(c.params); ok {
		d.ClientID = v
	}
	if v, ok := set.ClientSecretFile().Lookup(c.params); ok {
		d.ClientSecretFile = v
	}
	if v, ok := set.AuthorizationURL().Lookup(c.params); ok {
		d.AuthorizationURL = v
	}
	if v, ok := set.TokenURL().Lookup(c.params); ok {
		d.TokenURL = v
	}
	if v, ok := set.Scopes().Lookup(c.params); ok {
		d.Scopes = v
	}
	if v, ok := set.Groups().Lookup(c.params); ok {
		d.Groups = v
	}
	if v, ok := set.Transfer().Lookup(c.params); ok {
		d.Transfer = Transfer(strings.ToLower(strings.TrimSpace(v)))
	}
	if v, ok := set.TokenFormat().Lookup(c.params); ok {
		f, err := ParseTokenFormat(v)
		if err != nil {
			f = TokenFormat(strings.TrimSpace(v))
		}
		d.TokenFormat = f
	}
	d.Credd = set.Credd().Get(c.params)
	d.Enabled = set.Enabled().Get(c.params)
	d.KeepRefreshToken = set.KeepRefreshToken().Get(c.params)
	d.ApplyTokenFormat()

	return d, true
}

// splitList reads a comma-separated or JSON-array list, the way site
// apps reads a group list. Whitespace around an item is not part of it.
func splitList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if items, ok := parseJSONList(raw); ok {
		return items
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readAsRoot reads a credential file with droppriv.OpenAsRoot.
func readAsRoot(path string) ([]byte, error) {
	f, err := droppriv.OpenAsRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
