package daemon

import (
	"testing"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/golang-htcondor/config"
)

// TestServerSecurityConfigSharedPortID: behind a shared port the server
// config names the daemon's sock id, so FS channel binding checks the id a
// 25.14+ client dialled; on a directly bound socket it names none.
func TestServerSecurityConfigSharedPortID(t *testing.T) {
	d := &Daemon{subsys: "TEST"}
	d.cfg.Store(spConfig(t, "UID_DOMAIN = uid.example\n"))

	sc, err := d.ServerSecurityConfig(int(commands.DC_NOP), "DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	if sc.SharedPortID != "" {
		t.Errorf("no shared port: SharedPortID = %q, want empty", sc.SharedPortID)
	}

	d.sharedPortName = "collector_123_abcd"
	for _, lvl := range []string{"DEFAULT", "READ", "DAEMON"} {
		sc, err = d.ServerSecurityConfig(int(commands.DC_NOP), lvl)
		if err != nil {
			t.Fatal(err)
		}
		if sc.SharedPortID != "collector_123_abcd" {
			t.Errorf("%s: SharedPortID = %q, want the daemon's sock id", lvl, sc.SharedPortID)
		}
		if sc.UIDDomain != "uid.example" {
			t.Errorf("%s: UIDDomain = %q, want uid.example", lvl, sc.UIDDomain)
		}
	}
}

// A daemon behind TCP_FORWARDING_HOST and shared port hands cedar its advertised
// address, so FS accepts a client in the same pod that dialed that address.
func TestServerSecurityConfigCarriesTheAdvertisedAddress(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("SHARED_PORT_DEFAULT_ID", "collector")
	d := testDaemon(t, cfg)
	d.sharedPortName = "collector"
	d.sharedPortAdvertised = "128.105.83.239:9618?PrivAddr=%3c10.129.173.3:9618%3fsock%3dcollector%3e&PrivNet=cm-pod&alias=cm-pod&noUDP&sock=collector"

	sc, err := d.ServerSecurityConfig(0, "DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	if want := "<" + d.sharedPortAdvertised + ">"; sc.CommandSinful != want {
		t.Errorf("CommandSinful = %q, want %q", sc.CommandSinful, want)
	}
	if sc.SharedPortID != "collector" {
		t.Errorf("SharedPortID = %q, want collector", sc.SharedPortID)
	}
	if sc.SharedPortDefaultID != "collector" {
		t.Errorf("SharedPortDefaultID = %q, want collector", sc.SharedPortDefaultID)
	}
}

// Before Listener there is no address to advertise, and the FS check stays on the
// local socket alone.
func TestServerSecurityConfigWithoutAnAddress(t *testing.T) {
	d := testDaemon(t, config.NewEmpty())
	sc, err := d.ServerSecurityConfig(0, "DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	if sc.CommandSinful != "" || sc.SharedPortDefaultID != "" {
		t.Errorf("CommandSinful = %q, SharedPortDefaultID = %q, want both empty", sc.CommandSinful, sc.SharedPortDefaultID)
	}
}
