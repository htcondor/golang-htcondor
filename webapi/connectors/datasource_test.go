package connectors

import (
	"strings"
	"testing"
)

func TestDataSourcesAreReadFromTheConfiguration(t *testing.T) {
	src := NewConfigSource(fakeParams{
		"HTTP_API_DATA_SOURCES":                "osdf, home, osdf",
		"HTTP_API_DATA_SOURCE_OSDF_FEDERATION": "osg-htc.org",
		"HTTP_API_DATA_SOURCE_OSDF_ROOT":       "/ospool/uc-shared/public",
		"HTTP_API_DATA_SOURCE_HOME_FEDERATION": " osg-htc.org ",
		"HTTP_API_DATA_SOURCE_HOME_ROOT":       "/ospool/ap40/data/{user}",
	})
	got := src.DataSources()
	if len(got) != 2 || got[0].Name != "home" || got[1].Name != "osdf" {
		t.Fatalf("DataSources = %+v", got)
	}
	if got[0].Federation != "osg-htc.org" {
		t.Errorf("Federation = %q, want it trimmed", got[0].Federation)
	}
	for _, d := range got {
		if problems := d.Problems(); len(problems) != 0 {
			t.Errorf("%s: problems = %v", d.Name, problems)
		}
	}
	if _, ok := src.DataSource("missing"); ok {
		t.Error("found a data source nobody configured")
	}
	if n := len(NewConfigSource(nil).DataSources()); n != 0 {
		t.Errorf("read %d data sources with no configuration", n)
	}
}

func TestADataSourcesBadSettingsAreProblems(t *testing.T) {
	cases := []struct {
		federation, root string
		want             []string
	}{
		{"", "/pub", []string{"HTTP_API_DATA_SOURCE_OSDF_FEDERATION"}},
		{"https://osg-htc.org", "/pub", []string{"HTTP_API_DATA_SOURCE_OSDF_FEDERATION"}},
		{"osg-htc.org", "", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "pub", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "/pub/", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "/pub/../x", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "/data/{netid}", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "data/{user}", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"osg-htc.org", "/data/{user}/", []string{"HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
		{"", "", []string{"HTTP_API_DATA_SOURCE_OSDF_FEDERATION", "HTTP_API_DATA_SOURCE_OSDF_ROOT"}},
	}
	for _, tc := range cases {
		d := DataSource{Name: "osdf", Federation: tc.federation, Root: tc.root}
		problems := d.Problems()
		if len(problems) != len(tc.want) {
			t.Errorf("federation %q root %q: problems = %v, want %d", tc.federation, tc.root, problems, len(tc.want))
			continue
		}
		for i, key := range tc.want {
			if !strings.Contains(problems[i], key) {
				t.Errorf("federation %q root %q: problem %q does not name %s", tc.federation, tc.root, problems[i], key)
			}
		}
	}
}

func TestADataSourceNamesItsConnector(t *testing.T) {
	src := NewConfigSource(fakeParams{
		"HTTP_API_DATA_SOURCES":                "home",
		"HTTP_API_DATA_SOURCE_HOME_FEDERATION": "osg-htc.org",
		"HTTP_API_DATA_SOURCE_HOME_ROOT":       "/ospool/ap40/data/{user}",
		"HTTP_API_DATA_SOURCE_HOME_CONNECTOR":  " site:ospool ",
	})
	d, ok := src.DataSource("home")
	if !ok || d.Connector != "site:ospool" {
		t.Fatalf("DataSource = %+v, %v; want connector site:ospool, trimmed", d, ok)
	}
	if problems := d.Problems(); len(problems) != 0 {
		t.Errorf("problems = %v", problems)
	}
	for _, bad := range []string{"ospool", "nowhere:ospool", "site:OSPool"} {
		d.Connector = bad
		problems := d.Problems()
		if len(problems) != 1 || !strings.Contains(problems[0], "HTTP_API_DATA_SOURCE_HOME_CONNECTOR") {
			t.Errorf("connector %q: problems = %v", bad, problems)
		}
	}
}

func TestTwoSourcesFoldingOntoOneNameAreBothProblems(t *testing.T) {
	src := NewConfigSource(fakeParams{
		"HTTP_API_DATA_SOURCES":                 "lab-a, lab_a",
		"HTTP_API_DATA_SOURCE_LAB_A_FEDERATION": "osg-htc.org",
		"HTTP_API_DATA_SOURCE_LAB_A_ROOT":       "/pub",
	})
	for _, d := range src.DataSources() {
		if p := d.Problems(); len(p) != 1 || !strings.Contains(p[0], "HTTP_API_DATA_SOURCE_LAB_A_") {
			t.Errorf("%s: problems = %v", d.Name, p)
		}
	}
}

func TestRootForSubstitutesTheCaller(t *testing.T) {
	d := DataSource{Name: "home", Federation: "osg-htc.org", Root: "/ospool/ap40/data/{initial}/{user}"}
	if got, err := d.RootFor("Alice"); err != nil || got != "/ospool/ap40/data/a/Alice" {
		t.Errorf("RootFor = %q, %v", got, err)
	}
	for _, user := range []string{"", "..", "a/b", "a\x00b"} {
		if got, err := d.RootFor(user); err == nil {
			t.Errorf("RootFor(%q) = %q, want an error", user, got)
		}
	}
	fixed := DataSource{Name: "osdf", Federation: "osg-htc.org", Root: "/pub"}
	if got, err := fixed.RootFor(""); err != nil || got != "/pub" {
		t.Errorf("a fixed root needs no caller: %q, %v", got, err)
	}
	if got := d.URL("/ospool/ap40/data/a/Alice/x.csv"); got != "pelican://osg-htc.org/ospool/ap40/data/a/Alice/x.csv" {
		t.Errorf("URL = %q", got)
	}
}
