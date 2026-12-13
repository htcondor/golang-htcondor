package main

import (
	"slices"
	"testing"
)

// HTTP_API_ANNEX_CES and each CE's settings: defaults filled in, groups
// read as a group list, a CE with bad settings left out, a name listed
// twice read once.
func TestLoadAnnexCEs(t *testing.T) {
	cfg := configFrom(t, `
HTTP_API_ANNEX_CES = osg, bad-port, nautilus, osg, no-collector
HTTP_API_ANNEX_CE_OSG_COLLECTOR = ce.example.org
HTTP_API_ANNEX_CE_OSG_GROUPS = physics, chem
HTTP_API_ANNEX_CE_BAD_PORT_COLLECTOR = ce.example.org:http
HTTP_API_ANNEX_CE_BAD_PORT_GROUPS = *
HTTP_API_ANNEX_CE_NAUTILUS_COLLECTOR = nrp-ce.example.org:9620
HTTP_API_ANNEX_CE_NAUTILUS_SCHEDD = nrp-ce-schedd.example.org
HTTP_API_ANNEX_CE_NAUTILUS_AUDIENCE = https://nrp-ce.example.org
HTTP_API_ANNEX_CE_NAUTILUS_LABEL = Nautilus
HTTP_API_ANNEX_CE_NAUTILUS_GROUPS = *
`)
	ces := loadAnnexCEs(cfg, nil)
	if len(ces) != 2 {
		t.Fatalf("%d CEs, want osg and nautilus: %+v", len(ces), ces)
	}
	osg, nrp := ces[0], ces[1]
	if osg.Name != "osg" || osg.Label != "osg" || osg.Schedd != "ce.example.org" || osg.Collector != "ce.example.org:9619" ||
		osg.Audience != "ce.example.org:9619" || !slices.Equal(osg.Groups, []string{"physics", "chem"}) {
		t.Errorf("osg: %+v", osg)
	}
	if nrp.Name != "nautilus" || nrp.Label != "Nautilus" || nrp.Schedd != "nrp-ce-schedd.example.org" ||
		nrp.Collector != "nrp-ce.example.org:9620" || nrp.Audience != "https://nrp-ce.example.org" ||
		!slices.Equal(nrp.Groups, []string{"*"}) {
		t.Errorf("nautilus: %+v", nrp)
	}
	if ces := loadAnnexCEs(configFrom(t, ""), nil); len(ces) != 0 {
		t.Errorf("no CEs configured: %+v", ces)
	}
}
