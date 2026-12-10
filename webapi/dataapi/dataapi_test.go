package dataapi

import "testing"

func TestResolvePath(t *testing.T) {
	const root = "/chtc/staging/b/bbockelm"
	for _, tc := range []struct {
		federation, raw, want string
		ok                    bool
	}{
		{"osg-htc.org", "", root, true},
		{"osg-htc.org", root, root, true},
		{"osg-htc.org", root + "/", root, true},
		{"osg-htc.org", "sub/dir", root + "/sub/dir", true},
		{"osg-htc.org", "pelican://osg-htc.org" + root + "/sub", root + "/sub", true},
		{"osg-htc.org", "osdf://" + root + "/sub", root + "/sub", true},
		{"osg-htc.org", "stash://" + root, root, true},
		{"osg-htc.org", "OSDF://" + root, root, true},
		{"osg-htc.org", "/", "/", true},
		// Another federation, a host on an OSDF URL, the OSDF's schemes
		// elsewhere, a scheme that names no federation, a query.
		{"osg-htc.org", "pelican://elsewhere.example" + root, "", false},
		{"osg-htc.org", "osdf://somewhere" + root, "", false},
		{"other.example", "osdf://" + root, "", false},
		{"osg-htc.org", "https://osg-htc.org" + root, "", false},
		{"osg-htc.org", "pelican://osg-htc.org" + root + "?recursive", "", false},
		{"osg-htc.org", "pelican://osg-htc.org" + root + "?", "", false},
		{"osg-htc.org", "pelican://osg-htc.org" + root + "#", "", false},
		{"osg-htc.org", "pelican://user:pw@osg-htc.org" + root, "", false},
		{"osg-htc.org", "osdf:" + root, "", false},
		{"osg-htc.org", "pelican:" + root, "", false},
		{"osg-htc.org", "Stash:/" + root, "", false},
	} {
		got, ok := resolvePath(tc.federation, root, tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("resolvePath(%q, %q) = %q, %v; want %q, %v", tc.federation, tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}
