package main

import (
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Profiling is off unless an operator asks for it. "Off" has to mean no
// address at all, because an empty address is what main tests to decide
// whether to bind anything: a default that resolved to ":6060" would
// publish unauthenticated profiles on every interface of every
// installation.
func TestPprofIsOffByDefault(t *testing.T) {
	if got := knobs.PprofListenAddr.Get(cfgWith(t, nil)); got != "" {
		t.Errorf("HTTP_API_PPROF_LISTEN_ADDR defaults to %q, want empty (nothing bound)", got)
	}
}

// The name an operator writes in /etc/condor/config.d is the name the
// daemon reads. This is the one fact the profiling documentation cannot
// get wrong, since a misspelling there is silently nothing bound.
func TestPprofListenAddrReadsTheDocumentedName(t *testing.T) {
	cfg := cfgWith(t, map[string]string{"HTTP_API_PPROF_LISTEN_ADDR": "127.0.0.1:6060"})

	if got := knobs.PprofListenAddr.Get(cfg); got != "127.0.0.1:6060" {
		t.Errorf("HTTP_API_PPROF_LISTEN_ADDR = %q, want %q", got, "127.0.0.1:6060")
	}
}

// Surrounding whitespace is what a config file picks up around an "="
// and is not part of an address; main trims before testing for empty,
// so a line with nothing but spaces after the "=" must stay off rather
// than fail to bind " ".
func TestPprofListenAddrIsTrimmed(t *testing.T) {
	cfg := cfgWith(t, map[string]string{"HTTP_API_PPROF_LISTEN_ADDR": "  127.0.0.1:6060  "})

	if got := strings.TrimSpace(knobs.PprofListenAddr.Get(cfg)); got != "127.0.0.1:6060" {
		t.Errorf("trimmed address = %q, want %q", got, "127.0.0.1:6060")
	}
}
