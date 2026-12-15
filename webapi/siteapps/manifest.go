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

// Package siteapps serves site-authored static web apps from zip
// bundles, scoped to authorization groups.
//
// A site app is somebody else's web application -- a lab's submission
// interface, a facility's dashboard -- served by this server, at
// /site/<id>/, to the groups an operator names. The server does not
// build it, run it, or know anything about it beyond where it lives
// and who may see it.
//
// The deployment unit is one zip file dropped into a directory, which
// is the WAR file's idea: copying a directory tree into a live
// server's content root is a sequence of non-atomic operations with a
// window in the middle where index.html is new and half the chunks it
// references are old. A rename over one file has no such window.
package siteapps

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

// BundleManifest is app.yaml INSIDE the bundle, written by the app's
// author. It describes what the app is.
//
// It deliberately has no Groups field and no ID. Who may see an app is
// the site's decision, made in the site's configuration (see Policy);
// the id comes from the bundle's file name.
type BundleManifest struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Icon        string `yaml:"icon"`
	// Version and Revision are the author's own labels for this build
	// -- a release number and whatever identifies the source it came
	// from, typically a git describe or commit. Both are free-form and
	// both are optional: an older bundle has neither.
	//
	// Nothing in the server reads them. They exist to be recorded, so
	// that "which build of this app was running in October?" is
	// answerable from the audit trail without having kept the
	// artifacts. A digest identifies a build uniquely but tells a
	// human nothing.
	Version  string `yaml:"version"`
	Revision string `yaml:"revision"`
	// Settings are the site settings the app reads. Each is configured
	// as HTTP_API_SITE_APP_<ID>_<NAME>; see AppSettings.
	Settings []SettingDecl `yaml:"settings"`
}

// SettingDecl is one setting an app declares in its app.yaml.
//
// The declaration is what makes a parameter readable at all: the
// server reads only the names a bundle declares, so a site's other
// HTTP_API_SITE_APP_* parameters never reach a page.
type SettingDecl struct {
	// Name is the setting's part of the parameter name, e.g. APPS for
	// HTTP_API_SITE_APP_INTERACTIVE_APPS.
	Name string `yaml:"name" json:"name"`
	// Description is shown to administrators.
	Description string `yaml:"description" json:"description,omitempty"`
	// Default is shown to administrators as the value the app uses when
	// the setting is unset. The server does not substitute it.
	Default string `yaml:"default" json:"default,omitempty"`
}

// maxSettings bounds how many settings one app may declare.
const maxSettings = 100

// MaxSettingValueBytes and MaxSettingsBytes bound one setting's value
// and the sum of an app's values. Every value is inlined into the head
// of every page the app serves, where escaping can grow it severalfold.
const (
	MaxSettingValueBytes = 4 << 10
	MaxSettingsBytes     = 64 << 10
)

// builtinSettings are the per-app parameters the server itself reads,
// in the order the admin page lists them. An app cannot declare one:
// its value is a policy decision, not something to hand the page.
var builtinSettings = []string{"GROUPS", "HOME", "ENABLED", "NAME", "DESCRIPTION", "ICON"}

// reservedSettingName reports whether an app may not declare name: a
// built-in, or a name ending in _ and a built-in. The second because
// the id and the name are joined with "_" and both may contain one:
// setting X_GROUPS of app "a" is HTTP_API_SITE_APP_A_X_GROUPS, which
// is also the GROUPS of an app "a_x" or "a-x".
func reservedSettingName(name string) bool {
	for _, b := range builtinSettings {
		if name == b || strings.HasSuffix(name, "_"+b) {
			return true
		}
	}
	return false
}

// validateSettings checks the declarations in an app.yaml.
func validateSettings(decls []SettingDecl) error {
	if len(decls) > maxSettings {
		return fmt.Errorf("app.yaml: setting count %d is over the limit of %d", len(decls), maxSettings)
	}
	seen := make(map[string]bool, len(decls))
	for _, d := range decls {
		if !validSettingName(d.Name) {
			return fmt.Errorf("app.yaml: setting name %q must be upper-case letters, digits "+
				"and underscores, beginning with a letter", d.Name)
		}
		if reservedSettingName(d.Name) {
			return fmt.Errorf("app.yaml: setting %s is refused: a setting may not be named "+
				"%s, nor end in _ followed by one of them",
				d.Name, strings.Join(builtinSettings, ", "))
		}
		if seen[d.Name] {
			return fmt.Errorf("app.yaml: setting %s is declared twice", d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// validSettingName reports whether name matches ^[A-Z][A-Z0-9_]*$.
func validSettingName(name string) bool {
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// App is one loaded, publishable site app.
type App struct {
	// ID is the bundle's file name without its extension, and the path
	// segment it is served under.
	ID          string
	Name        string
	Description string
	Icon        string
	Groups      []string
	Home        bool
	// Version and Revision are the bundle's own labels, carried
	// through for the audit trail.
	Version  string
	Revision string
	// Origin names where the policy that published this app came
	// from, for the audit trail and for an administrator asking why
	// an app is visible.
	Origin string
	// Digest is the bundle's SHA-256, when a .sha256 sidecar was
	// present and verified. Empty when the bundle was loaded
	// unverified or is a directory.
	Digest string
	// DeclaredSettings are the settings the bundle's app.yaml declares,
	// in its order.
	DeclaredSettings []SettingDecl
	// Settings are the declared settings that are set, by name. Only
	// declared names appear; an unset one is absent.
	Settings map[string]string
	// settingsFromConfig is whether Settings were read from the
	// configuration, where another app's parameters also live, rather
	// than from an uploaded app's own row.
	settingsFromConfig bool
}

// wildcardGroup in a site manifest's Groups means every authenticated
// user, as distinct from an empty list, which means nobody.
const wildcardGroup = "*"

// Merge combines the two manifests into a publishable App.
//
// The site manifest wins key by key, so an operator who only needs to
// set Groups writes only Groups and inherits the author's name and
// description.
//
// Groups is the exception that gives this package its shape: it is
// read ONLY from the site manifest, and a bundle that names groups is
// ignored rather than merged. The app's author ships a manifest and
// has no idea which groups exist at a given site; their natural
// placeholder is "everyone". If groups were inheritable, an operator
// who dropped a bundle in and forgot the policy file would publish
// whatever the author happened to write. Making it operator-only means
// that failure cannot happen, rather than being documented against.
//
// An empty Groups is an error, not "nobody": a site manifest that
// names no groups is far more likely to be a mistake than a deliberate
// request to publish an app to no one, and failing loudly at load is
// how the operator finds out.
func Merge(id string, bundle BundleManifest, policy Policy) (App, error) {
	if err := ValidateID(id); err != nil {
		return App{}, err
	}

	groups := make([]string, 0, len(policy.Groups))
	for _, g := range policy.Groups {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return App{}, fmt.Errorf("site app %q: %s names no groups; set it to the groups "+
			"that may see the app, or to * for every authenticated user",
			id, firstNonEmpty(policy.Origin, ConfigKey(id, "GROUPS")))
	}

	app := App{
		ID:          id,
		Name:        firstNonEmpty(policy.Name, bundle.Name, id),
		Description: firstNonEmpty(policy.Description, bundle.Description),
		Icon:        firstNonEmpty(policy.Icon, bundle.Icon),
		Groups:      groups,
		Version:     strings.TrimSpace(bundle.Version),
		Revision:    strings.TrimSpace(bundle.Revision),
		Origin:      policy.Origin,
	}
	if policy.Home != nil {
		app.Home = *policy.Home
	}
	app.DeclaredSettings = bundle.Settings
	app.Settings = AppSettings(bundle.Settings, policy.Settings)
	_, app.settingsFromConfig = policy.Settings.(configSettings)
	return app, nil
}

// AppSettings looks up each declared setting in src and returns those
// that are set.
//
// Only the declared names are asked for. That is the gate: a site's
// configuration holds other HTTP_API_SITE_APP_* parameters, and none of
// them may reach a page that did not declare it. Surrounding
// whitespace is trimmed, and a value left empty counts as unset, as it
// does for every other parameter. Values are otherwise passed through
// as written; the app parses them. Size limits are applied by the
// library, which can report them (see LimitSettings).
func AppSettings(decls []SettingDecl, src SettingSource) map[string]string {
	if src == nil || len(decls) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, d := range decls {
		if v, ok := src.Setting(d.Name); ok {
			if v = strings.TrimSpace(v); v != "" {
				out[d.Name] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// LimitSettings withholds values over the size limits and reports
// each. A value over MaxSettingValueBytes is dropped alone; if what
// remains is still over MaxSettingsBytes, all of the app's settings are
// withheld, so which ones reach the page never depends on map order.
func LimitSettings(id string, settings map[string]string) []error {
	var problems []error
	total := 0
	for name, v := range settings {
		if len(v) > MaxSettingValueBytes {
			problems = append(problems, fmt.Errorf("site app %q: %s is %d bytes, over the "+
				"limit of %d; not passed to the app", id, ConfigKey(id, name), len(v), MaxSettingValueBytes))
			delete(settings, name)
			continue
		}
		total += len(v)
	}
	if total > MaxSettingsBytes {
		problems = append(problems, fmt.Errorf("site app %q: its settings total %d bytes, over "+
			"the limit of %d; none is passed to the app", id, total, MaxSettingsBytes))
		clear(settings)
	}
	return problems
}

// VisibleTo reports whether a caller holding these groups may see the
// app.
//
// Comparison is case-insensitive because the group sources are not
// consistent with each other: a Unix group, a file, and an OIDC claim
// disagree about case often enough that an operator typing the group
// name the way their IdP shows it should not silently publish nothing.
func (a App) VisibleTo(callerGroups []string) bool {
	for _, want := range a.Groups {
		if want == wildcardGroup {
			return true
		}
		for _, have := range callerGroups {
			if strings.EqualFold(want, have) {
				return true
			}
		}
	}
	return false
}

// ParseBundleManifest reads app.yaml from inside a bundle.
//
// Unknown fields are refused. The most likely unknown field is
// "groups", written by an author who assumed it would work; failing
// loudly tells them it does not, where ignoring it would leave them
// believing their app is scoped when the site manifest alone decides.
func ParseBundleManifest(data []byte) (BundleManifest, error) {
	var m BundleManifest
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		// io.EOF is an empty document, not a parse failure. Letting it
		// through means an empty file falls to the name check below and
		// gets an error about what is missing, rather than "EOF".
		if strings.Contains(err.Error(), "field groups not found") {
			return BundleManifest{}, fmt.Errorf("app.yaml names groups, which a bundle cannot set: "+
				"who may see an app is the site's decision, made in the site's configuration (%w)", err)
		}
		return BundleManifest{}, fmt.Errorf("app.yaml: %w", err)
	}
	if strings.TrimSpace(m.Name) == "" {
		return BundleManifest{}, fmt.Errorf("app.yaml names no app")
	}
	if err := validateSettings(m.Settings); err != nil {
		return BundleManifest{}, err
	}
	return m, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
