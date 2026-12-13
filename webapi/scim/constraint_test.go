package scim

import (
	"strings"
	"testing"
)

// The constraint validator is pinned to htcondordb's rules for a row policy
// (table-acl section 5.6): each construct the rules refuse is refused here.
func TestConstraintRefusals(t *testing.T) {
	refused := map[string]string{
		`time() > 0`:                          "time",
		`random(10) > 1`:                      "random",
		`eval("Enabled")`:                     "eval",
		`formatTime(0, "%Y") == "1970"`:       "formatTime",
		`countMatches(Owner, {}) > 0`:         "countMatches",
		`evalInEachContext(Owner, {}) =?= {}`: "evalInEachContext",
		`myUserFunction(Owner)`:               "myUserFunction",
		`TARGET.Owner == "alice"`:             "TARGET",
		`target.Owner == "alice"`:             "TARGET",
		`PARENT.Owner == "alice"`:             "PARENT",
		`parent.x`:                            "PARENT",
		`CurrentTime > 0`:                     "clock",
		`Enabled && (`:                        "does not parse",
		``:                                    "empty",
		`Owner == "` + strings.Repeat("x", maxConstraintLen) + `"`: "longer",
	}
	for in, want := range refused {
		_, err := parseConstraint(in)
		if err == nil {
			t.Errorf("%q accepted", in)
			continue
		}
		if err.Status != 400 || err.ScimType != ScimTypeInvalidFilter {
			t.Errorf("%q: %d %s", in, err.Status, err.ScimType)
		}
		if !strings.Contains(err.Detail, want) {
			t.Errorf("%q: detail %q does not name %q", in, err.Detail, want)
		}
	}
	deep := strings.Repeat("!", maxConstraintDepth+5) + "true"
	if _, err := parseConstraint(deep); err == nil {
		t.Error("a constraint deeper than the cap was accepted")
	}
}

func TestConstraintAcceptsPureExpressions(t *testing.T) {
	for _, in := range []string{
		`DisableReason == "Account review"`,
		`regexp("^lab-", Owner)`,
		`MY.Enabled =?= 0 && stringListMember("x", Tags)`,
		`ifThenElse(isUndefined(ScimExternalId), false, size(ScimExternalId) > 3)`,
		`toLower(Owner) == "alice" || member(Owner, {"a", "b"})`,
		`[a = 1].a == 1`,
		`{1,2}[0] == 1`,
		`NumRunning > 0`,
	} {
		if _, err := parseConstraint(in); err != nil {
			t.Errorf("%q refused: %v", in, err)
		}
	}
}
