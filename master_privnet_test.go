package htcondor

import (
	"testing"

	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/golang-htcondor/config"
)

// A condor_master behind TCP_FORWARDING_HOST with PRIVATE_NETWORK_INTERFACE and
// PRIVATE_NETWORK_NAME set, as C++ writes its address into CONDOR_INHERIT. The
// public address is not reachable from the master's own pod; the PrivAddr is.
const forwardedMasterSinful = "<128.105.83.239:9618?PrivAddr=%3c10.129.173.3:9618%3fsock%3dmaster_7_ab%3e" +
	"&PrivNet=cm-pod&addrs=128.105.83.239-9618&alias=cm.example.org&noUDP&sock=master_7_ab>"

func TestMasterDialAddress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ourNet   string // PRIVATE_NETWORK_NAME; "" leaves it unset
		address  string
		wantHost string
		wantSock string
	}{
		{"our private network: dial PrivAddr", "cm-pod", forwardedMasterSinful, "10.129.173.3", "master_7_ab"},
		{"another private network: dial the public address", "other-pod", forwardedMasterSinful, "128.105.83.239", "master_7_ab"},
		{"no PRIVATE_NETWORK_NAME: dial the public address", "", forwardedMasterSinful, "128.105.83.239", "master_7_ab"},
		{"master advertises no PrivNet", "cm-pod", "<10.0.0.5:9618?sock=master_7_ab>", "10.0.0.5", "master_7_ab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewEmpty()
			if tc.ourNet != "" {
				cfg.Set("PRIVATE_NETWORK_NAME", tc.ourNet)
			}
			got := (&cedarMasterSender{cfg: cfg}).dialAddress(tc.address)
			info, err := addresses.ParseSinful(got)
			if err != nil {
				t.Fatalf("dialAddress(%q) = %q, unparseable: %v", tc.address, got, err)
			}
			if info.Host != tc.wantHost || info.SharedPortID != tc.wantSock {
				t.Errorf("dialAddress(%q) = %q, want host %s sock %s", tc.address, got, tc.wantHost, tc.wantSock)
			}
			if info.Host == "10.129.173.3" && info.Alias != "cm.example.org" {
				t.Errorf("dialAddress(%q) = %q dropped the alias", tc.address, got)
			}
		})
	}
}

// The master's address stays the key the inherited sessions are found under:
// only the connection goes to the private address.
func TestMasterCommandKeepsAdvertisedPeerName(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("PRIVATE_NETWORK_NAME", "cm-pod")
	sec, err := secConfigForMasterCommand(t.Context(), cfg, DCChildAlive, forwardedMasterSinful)
	if err != nil {
		t.Fatal(err)
	}
	if sec.PeerName != forwardedMasterSinful {
		t.Errorf("PeerName = %q, want the master's advertised address %q", sec.PeerName, forwardedMasterSinful)
	}
}
