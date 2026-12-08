package main

import (
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

// TestRegisterSubmittingServiceUsesTheURLHost: the host recorded on jobs
// is the deployment's public name, without scheme or port.
func TestRegisterSubmittingServiceUsesTheURLHost(t *testing.T) {
	t.Cleanup(func() { htcondor.SetSubmittingService(htcondor.SubmittingService{}) })

	registerSubmittingService("https://ap2001-api.chtc.wisc.edu:8443")

	svc, ok := htcondor.RegisteredSubmittingService()
	if !ok {
		t.Fatal("no service registered")
	}
	if svc.Name != "htcondor-api" || svc.Host != "ap2001-api.chtc.wisc.edu" || svc.Version == "" {
		t.Errorf("registered %+v", svc)
	}
}
