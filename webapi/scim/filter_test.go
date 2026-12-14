package scim

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

const testDomain = "ap.example"

func TestFilterTranslationTable(t *testing.T) {
	spec := userFilterSpec(testDomain)
	cases := map[string]string{
		`userName eq "alice"`:                     `(isString(User) && User == "alice@ap.example")`,
		`id ne "alice"`:                           `!(isString(User) && User == "alice@ap.example")`,
		`userName co "li"`:                        `(isString(Owner) && regexp("[lL][iI]", Owner))`,
		`userName sw "a.b"`:                       `(isString(Owner) && regexp("^[aA]\\.[bB]", Owner))`,
		`userName pr`:                             `(isString(Owner) && Owner != "")`,
		`externalId eq "x:1"`:                     `((isString(_htc_ScimExternalId) && _htc_ScimExternalId == "x:1") || (_htc_ScimExternalId =?= undefined && (isString(ScimExternalId) && ScimExternalId == "x:1")))`,
		`active eq true`:                          `!(Enabled =?= false || Enabled =?= 0)`,
		`active eq false`:                         `(Enabled =?= false || Enabled =?= 0)`,
		`active ne false`:                         `!(Enabled =?= false || Enabled =?= 0)`,
		`active pr`:                               `true`,
		`disableReason co "r1"`:                   `(isString(DisableReason) && regexp("[rR]1", DisableReason))`,
		SchemaUserExtension + `:disableReason pr`: `(isString(DisableReason) && DisableReason != "")`,
		`not (active eq true) and externalId pr`:  `(!(!(Enabled =?= false || Enabled =?= 0)) && ((isString(_htc_ScimExternalId) && _htc_ScimExternalId != "") || (_htc_ScimExternalId =?= undefined && (isString(ScimExternalId) && ScimExternalId != ""))))`,
		`userName eq "a" or userName eq "b" and active eq false`: `((isString(User) && User == "a@ap.example") || ((isString(User) && User == "b@ap.example") && (Enabled =?= false || Enabled =?= 0)))`,
		`USERNAME EQ "alice"`:   `(isString(User) && User == "alice@ap.example")`,
		`externalId eq ""`:      `false`,
		`userName eq "q\"uote"`: `(isString(User) && User == "q\"uote@ap.example")`,
	}
	for in, want := range cases {
		n, err := parseFilter(in, spec)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got := toClassAd(n); got != want {
			t.Errorf("%s:\n got %s\nwant %s", in, got, want)
		}
		if _, perr := classad.ParseExpr(toClassAd(n)); perr != nil {
			t.Errorf("%s: translation does not parse: %v", in, perr)
		}
	}
	if len(cases) < 15 {
		t.Fatal("table shrank")
	}
}

// Every construct outside the subset is refused with invalidFilter, and the
// detail names it.
func TestFilterRefusesOutsideTheSubset(t *testing.T) {
	spec := userFilterSpec(testDomain)
	cases := map[string]string{
		`userName gt "a"`:                   "gt",
		`userName ge "a"`:                   "ge",
		`userName lt "a"`:                   "lt",
		`userName le "a"`:                   "le",
		`userName ew "a"`:                   "ew",
		`emails[type eq "work"]`:            "value path",
		`emails.value eq "a@b"`:             "sub-attribute",
		`displayName eq "a"`:                "not filterable",
		`meta.lastModified gt "2020"`:       "sub-attribute",
		`active eq "true"`:                  "true or false",
		`active co "t"`:                     "eq, ne and pr",
		`userName eq 3`:                     "string",
		`userName eq null`:                  "string",
		`userName eq "a\\b"`:                "backslash",
		`userName eq "a` + "\x01" + `"`:     "", // JSON refuses raw control characters
		`not active eq true`:                "parenthesised",
		`(userName eq "a"`:                  "not closed",
		`userName eq "a")`:                  "unexpected",
		`userName`:                          "operator",
		`userName zz "a"`:                   "unknown operator",
		`urn:other:schema:thing eq "a"`:     "not in a schema",
		``:                                  "empty",
		strings.Repeat(" ", maxFilterLen+1): "longer",
	}
	for in, want := range cases {
		_, err := parseFilter(in, spec)
		if err == nil {
			t.Errorf("%q accepted", in)
			continue
		}
		if err.Status != http.StatusBadRequest || err.ScimType != ScimTypeInvalidFilter {
			t.Errorf("%q: %d %s, want 400 invalidFilter", in, err.Status, err.ScimType)
		}
		if want != "" && !strings.Contains(err.Detail, want) {
			t.Errorf("%q: detail %q does not name %q", in, err.Detail, want)
		}
	}
	deep := strings.Repeat("not (", maxFilterDepth+1) + `active eq true` + strings.Repeat(")", maxFilterDepth+1)
	if _, err := parseFilter(deep, spec); err == nil || !strings.Contains(err.Detail, "deeper") {
		t.Errorf("a filter %d deep was not refused: %v", maxFilterDepth+1, err)
	}
	ok := strings.Repeat("not (", maxFilterDepth-1) + `active eq true` + strings.Repeat(")", maxFilterDepth-1)
	if _, err := parseFilter(ok, spec); err != nil {
		t.Errorf("a filter %d deep was refused: %v", maxFilterDepth-1, err)
	}
}

func TestGroupFilterAttributes(t *testing.T) {
	spec := groupFilterSpec()
	for _, in := range []string{`displayName eq "lab"`, `id sw "l"`, `enabled eq false`, SchemaGroupExtension + `:disableReason pr`} {
		if _, err := parseFilter(in, spec); err != nil {
			t.Errorf("%s: %v", in, err)
		}
	}
	for _, in := range []string{`members eq "alice"`, `description co "x"`, `userName eq "a"`} {
		if _, err := parseFilter(in, spec); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}

// The values records hold, chosen to hit the edges of each translation:
// absent attributes, empty strings, case differences, regexp
// metacharacters, and Enabled as 1, 0, true, false and absent.
var (
	diffNames    = []string{"alice", "Alice", "bob", "al.ice", "a+b", "carol_x", "dave-1", "élan", "ALI"}
	diffExternal = []any{nil, "", "comanage:1", "COMANAGE:2", "x(y)", "a.b*c", "^start", "end$", "q\"uote"}
	diffEnabled  = []any{nil, 1, 0, true, false}
	diffReasons  = []any{nil, "", "Account review", "account REVIEW 5678", "[brackets]", "dot.dot"}
)

// diffRecords builds owner records over every combination, as the schedd and
// the mirror hold them.
func diffRecords() []*classad.ClassAd {
	var out []*classad.ClassAd
	i := 0
	for _, n := range diffNames {
		for _, ext := range diffExternal {
			for _, en := range diffEnabled {
				i++
				r := diffReasons[i%len(diffReasons)]
				ad := classad.New()
				ad.InsertAttrString("User", n+"@"+testDomain)
				ad.InsertAttrString("Owner", n)
				switch v := en.(type) {
				case int:
					ad.InsertAttr("Enabled", int64(v))
				case bool:
					ad.InsertAttrBool("Enabled", v)
				}
				if s, ok := ext.(string); ok {
					ad.InsertAttrString(AttrExternalID, s)
				}
				if s, ok := r.(string); ok {
					ad.InsertAttrString("DisableReason", s)
				}
				out = append(out, ad)
			}
		}
	}
	return out
}

// randomFilter builds a filter from the subset over the values above, so
// comparisons hit and miss.
func randomFilter(r *rand.Rand, depth int) string {
	if depth > 0 && r.IntN(3) == 0 {
		switch r.IntN(3) {
		case 0:
			return randomFilter(r, depth-1) + " and " + randomFilter(r, depth-1)
		case 1:
			return randomFilter(r, depth-1) + " or " + randomFilter(r, depth-1)
		default:
			return "not (" + randomFilter(r, depth-1) + ")"
		}
	}
	values := []string{"alice", "ALICE", "al", "LI", "a.", ".", "a+b", "+", "comanage", "COMANAGE:1", "(", "*", "^", "$",
		"review", "Account Review", "[", "dot.dot", "", "é", "élan", "ÉLAN", "x", `q"uote`, "e$"}
	v := values[r.IntN(len(values))]
	quoted := fmt.Sprintf("%q", v)
	attrs := []string{"id", "userName", "externalId", "disableReason", SchemaUserExtension + ":disableReason"}
	switch r.IntN(6) {
	case 0:
		return fmt.Sprintf("active %s %v", []string{"eq", "ne"}[r.IntN(2)], r.IntN(2) == 0)
	case 1:
		return []string{"active pr", "externalId pr", "userName pr", "disableReason pr"}[r.IntN(4)]
	default:
		op := []string{"eq", "ne", "co", "sw"}[r.IntN(4)]
		return attrs[r.IntN(len(attrs))] + " " + op + " " + quoted
	}
}

// The translation selects the same records as evaluating the filter on the
// SCIM JSON, over every record above and a few thousand filters.
func TestFilterTranslationDifferential(t *testing.T) {
	spec := userFilterSpec(testDomain)
	records := diffRecords()
	reps := make([]map[string]any, len(records))
	for i, ad := range records {
		u, ok := userFromRecord(ad, testDomain)
		if !ok {
			t.Fatalf("record %s did not map", ad)
		}
		reps[i] = userRepresentation(u)
	}
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed seed, for a reproducible test
	filters, selected, compared := 0, 0, 0
	for range 3000 {
		f := randomFilter(r, 3)
		n, err := parseFilter(f, spec)
		if err != nil {
			t.Fatalf("generated filter %q refused: %v", f, err)
		}
		expr, perr := classad.ParseExpr(toClassAd(n))
		if perr != nil {
			t.Fatalf("translation of %q does not parse: %v", f, perr)
		}
		filters++
		for i, ad := range records {
			v := expr.Eval(ad)
			got, berr := v.BoolValue()
			if berr != nil {
				t.Fatalf("%q on %s evaluated to %v, not a boolean", f, ad, v)
			}
			want := matchJSON(n, reps[i], SchemaUserExtension)
			compared++
			if got {
				selected++
			}
			if got != want {
				t.Fatalf("%q disagrees on %s: ClassAd %v, SCIM JSON %v\ntranslation: %s",
					f, ad, got, want, toClassAd(n))
			}
		}
	}
	if filters != 3000 || compared != 3000*len(records) {
		t.Fatalf("ran %d filters, %d comparisons", filters, compared)
	}
	// A differential where nothing ever matched would prove nothing.
	if selected < compared/20 || selected > compared*19/20 {
		t.Fatalf("selected %d of %d: the generator is too narrow to compare anything", selected, compared)
	}
	t.Logf("%d filters over %d records: %d comparisons, %d selected", filters, len(records), compared, selected)
}
