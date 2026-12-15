// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package siteapps

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Who may see a site app is the site's decision, and it is made in the
// site's configuration rather than in a file beside the bundle.
//
// Every other group gate this server has -- HTTP_API_WEBUI_ACCESS_GROUP,
// HTTP_API_WEBUI_ADMIN_GROUP, HTTP_API_SUPERUSER_GROUP, the MCP ones --
// is an HTTP_API_* parameter. An administrator asked "who can see what
// here?" should be able to answer it from the configuration they
// already audit, with condor_config_val, rather than by reading a
// directory of YAML files. This feature's worst outcome is serving one
// group's science to another, so it is the last place to keep a private
// configuration mechanism.
//
// The bundle still carries app.yaml -- the author's name, description
// and icon. That is a description of what the app is, which its author
// knows; it is not a decision about who may see it, which they cannot.

// PolicySource answers the operator's decision about an app.
//
// It is an interface because the decision has more than one possible
// home. Today the only implementation reads the HTCondor configuration
// (ConfigPolicy), which is the right home for an access point
// provisioned by configuration management. An administrator uploading a
// bundle through the web interface would need somewhere writable --
// a database -- and that is a second implementation of this interface
// rather than a change to the loader.
//
// Where two sources ever disagree about an id, configuration wins:
// otherwise an upload becomes a way around the configuration.
type PolicySource interface {
	// Policy returns the operator's decision for an app id, and whether
	// one was made at all. A bundle whose id has no policy is not
	// published -- see Library.Reload.
	Policy(id string) (Policy, bool)
	// DeclaredIDs lists the ids this source has a policy for, so the
	// loader can report a policy that names no bundle. The strings are
	// in whatever spelling the source uses to identify an app; see
	// ConfigPolicy.DeclaredIDs for what that means there.
	DeclaredIDs() []string
}

// Policy is the operator's decision about one app.
//
// Pointer fields distinguish "the operator set this to false" from "the
// operator said nothing", which matters for Enabled: a plain bool's
// zero value would make every app that does not mention it disabled.
type Policy struct {
	// Groups may see the app. "*" means every authenticated user.
	Groups []string
	// Home sends members of an app-only group here rather than to the
	// dashboard.
	Home *bool
	// Enabled defaults to true when the operator says nothing.
	Enabled *bool
	// Name, Description and Icon override what the bundle calls itself,
	// for a site that wants its own wording.
	Name        string
	Description string
	Icon        string
	// Origin names where this policy came from, for a log line or an
	// administrator asking why an app is visible.
	Origin string
	// Settings answers the app's declared settings. Nil answers none.
	Settings SettingSource
}

// SettingSource answers an app's declared settings by name.
//
// It is asked only for names the bundle declares (see AppSettings), so
// an implementation may read whatever backs it without exposing
// anything undeclared.
type SettingSource interface {
	Setting(name string) (string, bool)
}

// SettingMap is a SettingSource over stored values.
type SettingMap map[string]string

// Setting implements SettingSource.
func (m SettingMap) Setting(name string) (string, bool) {
	v, ok := m[name]
	return v, ok
}

// configSettings reads an app's declared settings from the
// configuration, as HTTP_API_SITE_APP_<MACRO_ID>_<NAME>.
type configSettings struct {
	params Params
	id     string
}

// Setting implements SettingSource.
func (c configSettings) Setting(name string) (string, bool) {
	return c.params.Get(ConfigKey(c.id, name))
}

// IsEnabled reports whether the policy publishes the app. Saying
// nothing means enabled: an operator who named groups at all meant to
// publish the app, and should not have to say so twice.
func (p Policy) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// ParseGroupList splits a configured group list.
//
// Commas separate; surrounding whitespace is trimmed, because a list
// written to be read by a human ("smith_lab, jones_lab") should mean
// what it looks like. Empty entries are dropped, so a trailing comma is
// not a group named "".
//
// A value beginning with "[" is read as a JSON array of strings
// instead:
//
//	["CO:COU:CMS Connect COU:members:active", "wheel"]
//
// Directory-sourced names routinely hold characters the comma rule
// cannot spell -- a comma above all, but also leading or trailing
// space that is part of the name. JSON is the one quoting scheme an
// operator, a web form and a database column can all produce without
// this server inventing an escape of its own. Names inside the array
// are taken verbatim: nothing is trimmed, because a name spelled with
// a space on the end is spelled that way on purpose. Empty strings are
// still dropped. An empty array means what an empty value means --
// no group named -- and not "nobody".
//
// A "[" value that is NOT a JSON array of strings falls back to the
// comma rule rather than parsing as nothing. These lists decide who may
// act, and an empty one means "no group required" at several of the
// gates that read it: falling back yields names that match nobody,
// which refuses, where returning nil would open the gate.
//
// This is the rule every other configured group list in this server
// follows; httpserver.parseGroupList calls through to it so there is
// one implementation rather than two that can drift.
func ParseGroupList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if groups, ok := parseJSONGroupList(raw); ok {
		return groups
	}
	parts := strings.Split(raw, ",")
	groups := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			groups = append(groups, p)
		}
	}
	if len(groups) == 0 {
		return nil
	}
	return groups
}

// parseJSONGroupList reads the JSON-array form of a group list, and
// reports whether the value was one.
//
// False means "not a JSON array of strings" -- either it does not begin
// with "[", or it does not parse -- and ParseGroupList then applies the
// comma rule to it.
func parseJSONGroupList(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false
	}
	var names []string
	if err := json.Unmarshal([]byte(trimmed), &names); err != nil {
		return nil, false
	}
	groups := make([]string, 0, len(names))
	for _, n := range names {
		if n != "" {
			groups = append(groups, n)
		}
	}
	if len(groups) == 0 {
		return nil, true
	}
	return groups, true
}

// FormatGroupList renders a list as a string ParseGroupList reads back
// unchanged. The inverse of ParseGroupList, for the columns and form
// fields that store one of these lists as a single value.
//
// Comma-separated while that round-trips, so rows written before the
// JSON form existed keep their spelling and a human still recognizes
// what is in the column; JSON exactly when the comma rule would lose
// something -- a name holding a comma, a name whose own spelling has
// space at either end, or a first name beginning with "[", which would
// otherwise read back as a malformed JSON list.
func FormatGroupList(groups []string) string {
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		if g != "" {
			names = append(names, g)
		}
	}
	if len(names) == 0 {
		return ""
	}
	needJSON := strings.HasPrefix(strings.TrimSpace(names[0]), "[")
	for _, n := range names {
		if strings.ContainsRune(n, ',') || n != strings.TrimSpace(n) {
			needJSON = true
			break
		}
	}
	if !needJSON {
		return strings.Join(names, ",")
	}
	b, err := json.Marshal(names)
	if err != nil {
		// Unreachable for []string; a comma list is still the best
		// answer available, and losing a name beats losing the row.
		return strings.Join(names, ",")
	}
	return string(b)
}

// configPrefix is where an app's parameters live. An app "cryoem" is
// configured by HTTP_API_SITE_APP_CRYOEM_GROUPS and its siblings.
const configPrefix = "HTTP_API_SITE_APP_"

// MacroID is the id as it appears inside a configuration parameter
// name: upper-cased, with hyphens turned into underscores.
//
// Both substitutions are forced on us. HTCondor parameter names are
// case-insensitive, and a hyphen inside one is legal to set but reads
// as subtraction wherever a name is used in an expression. An id is
// already restricted to lowercase letters, digits, hyphen and
// underscore (ValidateID), so this mapping is total.
//
// It is not injective: "my-app" and "my_app" are different bundles and
// the same parameter name. Library.Reload refuses both rather than
// letting one silently take the other's policy -- see MacroCollision.
func MacroID(id string) string {
	return strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
}

// ConfigKey is the full parameter name for one of an app's settings,
// e.g. ConfigKey("cryoem", "GROUPS").
func ConfigKey(id, setting string) string {
	return configPrefix + MacroID(id) + "_" + setting
}

// MacroCollision reports ids that share a configuration parameter name,
// keyed by that shared name. An empty result means every id maps to a
// name of its own.
//
// Two bundles whose ids differ only by hyphen-versus-underscore are a
// configuration the operator cannot express: there is one
// HTTP_API_SITE_APP_MY_APP_GROUPS and two apps wanting it. Refusing
// both is the fail-closed answer -- publishing either would be
// publishing it under a policy that might have been written for the
// other.
func MacroCollision(ids []string) map[string][]string {
	byMacro := map[string][]string{}
	for _, id := range ids {
		m := MacroID(id)
		byMacro[m] = append(byMacro[m], id)
	}
	out := map[string][]string{}
	for m, group := range byMacro {
		if len(group) > 1 {
			sort.Strings(group)
			out[m] = group
		}
	}
	return out
}

// Params is the part of the HTCondor configuration this package reads.
// *config.Config satisfies it.
//
// An interface rather than the concrete type so the loader's tests can
// state a configuration as a map, and so a reconfigure can install a
// freshly-read configuration without this package knowing how one is
// loaded.
type Params interface {
	Get(key string) (string, bool)
	GetBool(key string, def bool) bool
	Keys() []string
}

// ConfigPolicy reads app policy from the HTCondor configuration.
//
//	HTTP_API_SITE_APP_CRYOEM_GROUPS      = smith_lab, jones_lab
//	HTTP_API_SITE_APP_CRYOEM_HOME        = true
//	HTTP_API_SITE_APP_CRYOEM_ENABLED     = false
//	HTTP_API_SITE_APP_CRYOEM_NAME        = CryoEM pipeline
//	HTTP_API_SITE_APP_CRYOEM_DESCRIPTION = Submit a reconstruction
//	HTTP_API_SITE_APP_CRYOEM_ICON        = microscope
//
// plus one parameter for each setting the bundle declares in app.yaml,
// e.g. HTTP_API_SITE_APP_CRYOEM_PIPELINES.
//
// GROUPS is what makes an app exist as far as this source is concerned.
// The others are modifiers on an app that is already declared, so a
// stray HTTP_API_SITE_APP_TYPO_HOME publishes nothing.
type ConfigPolicy struct{ params Params }

// NewConfigPolicy reads policy from a configuration. A nil params
// yields a source that declares nothing, which publishes no apps --
// the same answer as a configuration that mentions none.
func NewConfigPolicy(params Params) *ConfigPolicy { return &ConfigPolicy{params: params} }

// Policy implements PolicySource.
func (c *ConfigPolicy) Policy(id string) (Policy, bool) {
	if c == nil || c.params == nil {
		return Policy{}, false
	}
	set := knobs.SiteApp(id)
	// An empty GROUPS is not "nobody": far more likely a mistake, and
	// treating it as undeclared means Library.Reload reports it the
	// same way it reports a bundle nobody has configured. A knob reads
	// a value that expands to nothing as unset, so Lookup's presence
	// is exactly the test this used to make on the raw string.
	groups, declared := set.Groups().Lookup(c.params)
	if !declared {
		return Policy{}, false
	}
	p := Policy{
		Groups: groups,
		Origin: set.Groups().Name(),
	}
	if home := set.Home().Get(c.params); home {
		p.Home = &home
	}
	if enabled, present := set.Enabled().Lookup(c.params); present {
		p.Enabled = &enabled
	}
	p.Name = set.Name().Get(c.params)
	p.Description = set.Description().Get(c.params)
	p.Icon = set.Icon().Get(c.params)
	p.Settings = configSettings{params: c.params, id: id}
	return p, true
}

// DeclaredIDs implements PolicySource. The strings are macro ids --
// CRYOEM, not cryoem -- because a parameter name cannot be turned back
// into a file name: HTTP_API_SITE_APP_MY_APP_GROUPS could have been
// written for "my-app" or "my_app". The loader compares them against
// MacroID of each bundle it found, and reports what the operator typed.
func (c *ConfigPolicy) DeclaredIDs() []string {
	if c == nil || c.params == nil {
		return nil
	}
	var out []string
	for _, k := range c.params.Keys() {
		up := strings.ToUpper(k)
		if !strings.HasPrefix(up, configPrefix) || !strings.HasSuffix(up, "_GROUPS") {
			continue
		}
		macro := strings.TrimSuffix(strings.TrimPrefix(up, configPrefix), "_GROUPS")
		if macro == "" || !plausibleMacroID(macro) {
			// Not a name MacroID could ever produce, so it names no
			// app that could exist. Reporting it as a policy without a
			// bundle would send the operator looking for a file that
			// was never the point.
			continue
		}
		if raw, ok := c.params.Get(k); !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		out = append(out, macro)
	}
	sort.Strings(out)
	return out
}

// KnownIDs lists, as macro ids, every app the configuration gives any
// built-in parameter to -- GROUPS, but also ENABLED, HOME and the
// rest, set or empty. It is a wider question than DeclaredIDs: not
// "which apps are published" but "which ids have parameters here".
func (c *ConfigPolicy) KnownIDs() []string {
	if c == nil || c.params == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, k := range c.params.Keys() {
		up := strings.ToUpper(k)
		rest, ok := strings.CutPrefix(up, configPrefix)
		if !ok {
			continue
		}
		for _, b := range builtinSettings {
			macro, ok := strings.CutSuffix(rest, "_"+b)
			if ok && macro != "" && plausibleMacroID(macro) {
				seen[macro] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// knownIDs asks a source for every id it has anything for, falling
// back to DeclaredIDs for a source that cannot say more.
func knownIDs(src PolicySource) []string {
	if k, ok := src.(interface{ KnownIDs() []string }); ok {
		return k.KnownIDs()
	}
	return src.DeclaredIDs()
}

// UnconfiguredMessage is what an operator is told about a bundle with
// no policy: the exact line to add, rather than a description of it.
func UnconfiguredMessage(id, bundle string) error {
	return fmt.Errorf("site app %q: %s is present but no configuration names who may see it; "+
		"not published. Set %s to the groups that may see it, or to * for every "+
		"authenticated user, then run condor_reconfig",
		id, bundle, ConfigKey(id, "GROUPS"))
}

// plausibleMacroID reports whether a macro name could have come from a
// valid app id -- that is, whether MacroID of some id ValidateID
// accepts produces it. Ids are lowercase letters, digits, hyphen and
// underscore, so their macro names hold only upper-case letters,
// digits and underscore.
func plausibleMacroID(macro string) bool {
	for _, r := range macro {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}
