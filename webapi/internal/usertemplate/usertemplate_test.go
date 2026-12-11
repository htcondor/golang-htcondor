package usertemplate

import (
	"errors"
	"testing"
)

func TestExpand(t *testing.T) {
	for _, tc := range []struct {
		name, tmpl, owner, want string
		wantErr                 bool
	}{
		{name: "per-user layout", tmpl: "/chtc/staging/{initial}/{user}", owner: "bbockelm", want: "/chtc/staging/b/bbockelm"},
		{name: "initial is lowercased", tmpl: "/s/{initial}/{user}", owner: "Bbockelm", want: "/s/b/Bbockelm"},
		{name: "user alone", tmpl: "/ospool/ap40/data/{user}", owner: "alice", want: "/ospool/ap40/data/alice"},
		{name: "fixed needs no caller", tmpl: "/ospool/uc-shared/public", want: "/ospool/uc-shared/public"},
		{name: "per-user needs a caller", tmpl: "/data/{user}", wantErr: true},
		{name: "unknown placeholder", tmpl: "/data/{netid}", owner: "alice", wantErr: true},
		{name: "unknown placeholder beside a known one", tmpl: "/data/{user}/{netid}", owner: "alice", wantErr: true},
		{name: "unknown placeholder in a fixed template", tmpl: "/data/{netid}", wantErr: true},
		{name: "a stray closing brace", tmpl: "/data/}", wantErr: true},
		{name: "separator in the name", tmpl: "/data/{user}", owner: "a/../../etc", wantErr: true},
		{name: "backslash in the name", tmpl: "/data/{user}", owner: `a\b`, wantErr: true},
		{name: "dot-dot name", tmpl: "/data/{user}", owner: "..", wantErr: true},
		{name: "dot name", tmpl: "/data/{user}", owner: ".", wantErr: true},
		{name: "percent-encoded dot-dot name", tmpl: "/data/{user}", owner: "%2e%2e", wantErr: true},
		{name: "dot-dot with a parameter", tmpl: "/data/{user}", owner: ".;x", wantErr: true},
		{name: "a name that is itself a placeholder", tmpl: "/data/{user}", owner: "{initial}", wantErr: true},
		{name: "control character in the name", tmpl: "/data/{user}", owner: "a\nb", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Expand(tc.tmpl, tc.owner)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Expand(%q, %q) = %q, want an error", tc.tmpl, tc.owner, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Expand(%q, %q): %v", tc.tmpl, tc.owner, err)
			}
			if got != tc.want {
				t.Errorf("Expand(%q, %q) = %q, want %q", tc.tmpl, tc.owner, got, tc.want)
			}
		})
	}
}

func TestExpandWithNoCallerIsErrNoCaller(t *testing.T) {
	if _, err := Expand("/data/{initial}", ""); !errors.Is(err, ErrNoCaller) {
		t.Fatalf("got %v, want ErrNoCaller", err)
	}
}

func TestPerUser(t *testing.T) {
	if !PerUser("/a/{user}") || !PerUser("/a/{initial}") || PerUser("/a/b") {
		t.Fatal("PerUser misreports which templates name the caller")
	}
}
