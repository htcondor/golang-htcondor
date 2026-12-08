package connectors

import (
	"fmt"
	"sort"
	"strings"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/internal/usertemplate"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// DataSource is a collection in a Pelican federation that this server
// lists on its users' behalf.
type DataSource struct {
	// Name is what the operator called it, e.g. "osdf".
	Name string
	// Federation is the federation's discovery host, e.g. osg-htc.org.
	Federation string
	// Root is the collection a listing starts at and never leaves. It
	// may name the caller; see RootFor.
	Root string
	// Connector, when set, is the connector whose token the caller
	// lists with. Empty lists anonymously.
	Connector string
	// shared is set when this source's name folds onto the same
	// parameters as another's.
	shared string
}

// dataSourceConfigPrefix is the start of every data source parameter.
const dataSourceConfigPrefix = "HTTP_API_DATA_SOURCE_"

// DataSourceConfigKey is the full parameter name for one of a data
// source's settings, for naming it in a message.
func DataSourceConfigKey(name, setting string) string {
	return dataSourceConfigPrefix + config.InstanceID(name) + "_" + setting
}

// RootFor is the collection user may list from: Root with the caller
// substituted for {user} and {initial}.
func (d DataSource) RootFor(user string) (string, error) {
	root, err := usertemplate.Expand(d.Root, user)
	if err != nil {
		return "", fmt.Errorf("the data source %q has root %q, which %w", d.Name, d.Root, err)
	}
	if !pelican.CleanPath(root) {
		return "", fmt.Errorf("the data source %q has root %q, which is not a collection path for %q",
			d.Name, d.Root, user)
	}
	return root, nil
}

// URL is how a submit file names the object at objectPath.
func (d DataSource) URL(objectPath string) string {
	return pelican.URL(d.Federation, objectPath)
}

// ReferencePrefix is what an object's path is appended to in a submit
// file: pelican://<federation>. The page builds references this way.
func (d DataSource) ReferencePrefix() string {
	return "pelican://" + d.Federation
}

// Problems reports what would stop this source being listed.
func (d DataSource) Problems() []string {
	if d.shared != "" {
		return []string{d.shared}
	}
	var out []string
	if err := pelican.CheckFederation(d.Federation); err != nil {
		out = append(out, fmt.Sprintf("its federation %s; set %s to the federation's discovery host, such as osg-htc.org",
			err, DataSourceConfigKey(d.Name, "FEDERATION")))
	}
	// A per-user root is checked as it would be for a plain name, so a
	// template that could never come out as a path is caught here and
	// not by the first person to list it.
	if d.Connector != "" {
		if _, err := ParseID(d.Connector); err != nil {
			out = append(out, fmt.Sprintf("its connector %q is not a connector id such as site:ospool: %v (set %s)",
				d.Connector, err, DataSourceConfigKey(d.Name, "CONNECTOR")))
		}
	}
	if err := usertemplate.Check(d.Root); err != nil {
		out = append(out, fmt.Sprintf("its root %q %s (set %s)", d.Root, err, DataSourceConfigKey(d.Name, "ROOT")))
	} else if root, err := usertemplate.Expand(d.Root, "user"); err != nil || !pelican.CleanPath(root) {
		out = append(out, fmt.Sprintf("its root %q is not an absolute collection path such as /ospool/uc-shared/public "+
			"or /ospool/ap40/data/{user} (set %s)", d.Root, DataSourceConfigKey(d.Name, "ROOT")))
	}
	return out
}

// DataSources returns the data sources the configuration declares, by
// name. Driven by HTTP_API_DATA_SOURCES, so a half-written one is not
// picked up.
func (c *ConfigSource) DataSources() []DataSource {
	if c == nil || c.params == nil {
		return nil
	}
	var names []string
	listed := map[string]bool{}
	for _, n := range knobs.DataSourceInstances.Get(c.params) {
		if !listed[n] {
			listed[n] = true
			names = append(names, n)
		}
	}

	shared := map[string]string{}
	for id, group := range config.InstanceCollisions(names) {
		for _, n := range group {
			shared[n] = fmt.Sprintf(
				"shares the configuration name %s%s_ with %s, so neither can be configured on its own; rename one of them",
				dataSourceConfigPrefix, id, strings.Join(quoteEach(exclude(group, n)), " and "))
		}
	}

	out := make([]DataSource, 0, len(names))
	for _, name := range names {
		set := knobs.DataSource(name)
		out = append(out, DataSource{
			Name:       name,
			Federation: strings.TrimSpace(set.Federation().Get(c.params)),
			Root:       strings.TrimSpace(set.Root().Get(c.params)),
			Connector:  strings.TrimSpace(set.Connector().Get(c.params)),
			shared:     shared[name],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DataSource returns the configured source called name.
func (c *ConfigSource) DataSource(name string) (DataSource, bool) {
	for _, d := range c.DataSources() {
		if d.Name == name {
			return d, true
		}
	}
	return DataSource{}, false
}
