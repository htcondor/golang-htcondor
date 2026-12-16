package ownerscope

import (
	"context"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// The clause decides, for each of the caller's own jobs and another user's,
// whether a caller limited to "lab" may see it.
func TestProjectLimitsTheOwnerClause(t *testing.T) {
	jobs := []struct {
		name, ad string
		want     bool
	}{
		{"in the project", "Owner = \"alice\"\nUser = \"alice@d\"\nProjectName = \"lab\"", true},
		{"in the project, other case", "Owner = \"alice\"\nUser = \"alice@d\"\nProjectName = \"LAB\"", true},
		{"in another project", "Owner = \"alice\"\nUser = \"alice@d\"\nProjectName = \"other\"", false},
		{"in no project", "Owner = \"alice\"\nUser = \"alice@d\"", false},
		{"a project that is not a string", "Owner = \"alice\"\nUser = \"alice@d\"\nProjectName = 7", false},
		{"another user's, in the project", "Owner = \"bob\"\nUser = \"bob@d\"\nProjectName = \"lab\"", false},
	}
	limited := WithProject(context.Background(), "lab")
	for _, ctx := range []context.Context{limited, WithUserScope(limited), CopyUserScope(context.Background(), WithUserScope(limited))} {
		for _, constraint := range []string{"", "true", "true || true", `ProjectName == "other" || true`, "isUndefined(ProjectName) || true"} {
			got, err := ConstrainActor(ctx, "alice@d", constraint)
			if err != nil {
				t.Fatalf("%q: %v", constraint, err)
			}
			expr, err := classad.ParseExpr(got)
			if err != nil {
				t.Fatalf("%q does not parse: %v", got, err)
			}
			for _, j := range jobs {
				ad, err := classad.ParseOld(j.ad)
				if err != nil {
					t.Fatal(err)
				}
				v, err := expr.Eval(ad).BoolValue()
				if match := err == nil && v; match != j.want {
					t.Errorf("%s: %q matches = %v, want %v", j.name, got, match, j.want)
				}
			}
		}
	}
}

func TestNoProjectLimitChangesNothing(t *testing.T) {
	ctx := WithProject(context.Background(), "")
	if got, _ := OwnerClause(ctx, "alice@d"); got != `Owner == "alice"` {
		t.Errorf("clause = %s", got)
	}
	if !Allows(ctx, "") || !Allows(ctx, "other") || CacheKey(ctx, "k") != "k" {
		t.Error("a caller with no limit was limited")
	}
}

func TestLimitedCallersDoNotShareCacheEntries(t *testing.T) {
	base := context.Background()
	lab, other := WithProject(base, "lab"), WithProject(base, "other")
	keys := map[string]bool{CacheKey(base, "k"): true, CacheKey(lab, "k"): true, CacheKey(other, "k"): true}
	if len(keys) != 3 {
		t.Errorf("keys collide: %v", keys)
	}
	if Allows(lab, "") || Allows(lab, "other") || !Allows(lab, "Lab") {
		t.Error("Allows disagrees with the clause")
	}
}
