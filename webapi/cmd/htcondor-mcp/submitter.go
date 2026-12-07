package main

import (
	"os"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/version"
)

// registerSubmittingService records this process on every job it
// submits. Run over stdio there is no public URL, so the host is the
// machine's.
func registerSubmittingService(cfg *config.Config) {
	host, _ := cfg.Get("FULL_HOSTNAME")
	if host == "" {
		host, _ = os.Hostname()
	}
	htcondor.SetSubmittingService(htcondor.SubmittingService{
		Name:    "htcondor-mcp",
		Version: version.GetBuild().BuildID(),
		Host:    host,
	})
}
