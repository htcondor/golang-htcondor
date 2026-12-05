package main

import "testing"

// Unset, HTTP_API_SITE_AGENT_DIR is where this build's package installs
// the agent builds: the RPM's directory under -tags package_rpm, and
// nothing otherwise. A value in the configuration wins either way.
func TestSiteAgentDirDefaultsToThePackagedDirectory(t *testing.T) {
	if got := siteAgentDir(cfgWith(t, nil)); got != packagedSiteAgentDir {
		t.Errorf("unset: %q, want %q", got, packagedSiteAgentDir)
	}
	cfg := cfgWith(t, map[string]string{"HTTP_API_SITE_AGENT_DIR": "/srv/agents"})
	if got := siteAgentDir(cfg); got != "/srv/agents" {
		t.Errorf("set: %q, want /srv/agents", got)
	}
}
