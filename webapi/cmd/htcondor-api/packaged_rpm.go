//go:build package_rpm

package main

// packagedSiteAgentDir is where the RPM installs the site agent builds,
// and so where this build looks when HTTP_API_SITE_AGENT_DIR is unset.
const packagedSiteAgentDir = "/usr/share/htcondor-api/site-agent"
