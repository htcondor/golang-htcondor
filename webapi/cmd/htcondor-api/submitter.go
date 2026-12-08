package main

import (
	"net/url"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/version"
)

// registerSubmittingService records this deployment on every job the
// process submits. The host is taken from the public base URL rather than
// the machine, since behind an ingress or in a container the two differ.
func registerSubmittingService(baseURL string) {
	host := ""
	if u, err := url.Parse(baseURL); err == nil {
		host = u.Hostname()
	}
	htcondor.SetSubmittingService(htcondor.SubmittingService{
		Name:    "htcondor-api",
		Version: version.GetBuild().BuildID(),
		Host:    host,
	})
}
