package scim

import (
	"encoding/json"
	"strings"
	"testing"
)

// Request parsing never panics, whatever the body or filter.
func FuzzRequestParsing(f *testing.F) {
	for _, s := range []string{
		`{"userName":"alice","active":false}`,
		`{"displayName":"lab","members":[{"value":"alice","type":3}]}`,
		`{"members":{"value":"a"}}`,
		`{"Operations":[{"op":"replace","path":"members[value eq \"a\"]"}]}`,
		`{"Operations":[{"op":"add","value":{"urn:htcondor:params:scim:schemas:extension:access-point:2.0:User":{"schemas":[1]}}}]}`,
		`userName eq "a" and not (active eq true)`,
		`regexp("^a", Owner)`,
		`{"members":[null,{"value":null},{"type":null,"value":"x"}]}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, in string) {
		_, _ = parseFilter(in, userFilterSpec(testDomain))
		_, _ = parseFilter(in, groupFilterSpec())
		_, _ = parseConstraint(in)
		var body map[string]any
		dec := json.NewDecoder(strings.NewReader(in))
		dec.UseNumber()
		if dec.Decode(&body) != nil {
			return
		}
		_, _ = userWriteFromBody(body, "")
		_, _ = userWriteFromBody(body, "alice")
		_, _ = groupWriteFromBody(body, "")
		_, _ = groupWriteFromBody(body, "lab")
		if v, ok := body["members"]; ok {
			_, _ = readMembers(v)
		}
		if ops, err := readPatch(body); err == nil {
			uw := UserWrite{ID: "alice", Active: true}
			gw := GroupWrite{ID: "lab", Enabled: true}
			for _, op := range ops {
				_ = applyUserPatch(&uw, op)
				_ = applyGroupPatch(&gw, op)
			}
		}
	})
}
