//go:build !package_rpm

package main

// packagedSiteAgentDir is empty outside the RPM's build (-tags
// package_rpm): a tarball or container carries its agent builds
// compiled in, and has no directory of them to default to.
const packagedSiteAgentDir = ""

// packagedClientDir is empty outside the RPM's build, for the same reason.
const packagedClientDir = ""
