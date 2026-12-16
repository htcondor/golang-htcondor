package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A new tool must say what it does for a caller limited to a project; until
// it does, such a caller is refused it.
func TestEveryToolIsClassifiedForProjectLimits(t *testing.T) {
	if len(toolAnnotations) < 50 {
		t.Fatalf("only %d tools to check", len(toolAnnotations))
	}
	for name := range toolAnnotations {
		if _, ok := projectTools[name]; !ok {
			t.Errorf("%s is not in projectTools. Does it confine itself to ownerscope.Project(ctx)? "+
				"If so it is projectToolLimited; if it serves no project's data, projectToolOpen; otherwise projectToolRefused.", name)
		}
	}
	for name := range projectTools {
		if _, ok := toolAnnotations[name]; !ok {
			t.Errorf("projectTools names %s, which is not a tool", name)
		}
	}
}

func projectLimitedContext(project string, scopes ...string) context.Context {
	ctx := ownerscope.WithProject(htcondor.WithAuthenticatedUser(context.Background(), "alice@uid.domain"), project)
	return WithGrantedScopes(ctx, scopes)
}

// The catalogue and the call agree, and the catalogue cached for a limited
// grant is not another's.
func TestProjectLimitedCatalogue(t *testing.T) {
	s := newDocTestServer(t)
	scopes := []string{"mcp:read", "mcp:write"}
	limited := projectLimitedContext("lab", scopes...)
	offered := map[string]bool{}
	for _, tool := range s.toolsFor(limited) {
		offered[tool.Name] = true
		if !projectToolAllowed(tool.Name) {
			t.Errorf("%s is offered to a limited caller", tool.Name)
		}
	}
	for _, name := range []string{"query_jobs", "submit_job", "whoami"} {
		if !offered[name] {
			t.Errorf("%s is not offered to a limited caller", name)
		}
	}
	withDAG := false
	for _, tool := range s.toolsFor(projectLimitedContext("", scopes...)) {
		withDAG = withDAG || tool.Name == "submit_dag"
	}
	if !withDAG {
		t.Error("submit_dag is not offered without a limit")
	}

	for name, class := range projectTools {
		if class != projectToolRefused {
			continue
		}
		params, _ := json.Marshal(map[string]any{"name": name, "arguments": map[string]any{}})
		if _, err := s.handleCallTool(limited, params); err == nil || !strings.Contains(err.Error(), "limited to project lab") {
			t.Errorf("calling %s: err = %v", name, err)
		}
	}

	if scopeKey(grantFromContext(limited)) == scopeKey(grantFromContext(projectLimitedContext("", scopes...))) {
		t.Error("a limited grant shares a cached catalogue with an unlimited one")
	}
}

// No scope and no list lifts the limit, and every scope a tool builds names
// the project.
func TestProjectLimitConfinesEveryScope(t *testing.T) {
	s := &Server{adminUsers: map[string]struct{}{"alice@uid.domain": {}}}
	ctx := projectLimitedContext("lab", scopeMCPAdmin, scopeMCPSuperuser, ScopeAnyUserRead, ScopeAnyUserWrite)
	clause := ownerscope.ProjectClause("lab")
	for _, tier := range []privTier{tierRead, tierMutate} {
		scope, ok := s.ownerScope(ctx, tier)
		if !ok || scope.AllUsers || !strings.Contains(scope.clause, clause) {
			t.Errorf("%s: scope %+v", tier, scope)
		}
		if !strings.Contains(scope.Note(), `project "lab"`) {
			t.Errorf("the note does not name the project: %s", scope.Note())
		}
		for _, c := range []string{"", "JobStatus == 5"} {
			got, err := s.scopeToOwner(ctx, c, tier)
			if err != nil || !strings.Contains(got, clause) || !strings.Contains(got, `Owner == "alice"`) {
				t.Errorf("%s: scopeToOwner(%q) = %q, %v", tier, c, got, err)
			}
		}
	}
	live, _, err := s.liveJobQuery(ctx, 1, 0)
	if err != nil || !strings.Contains(live, clause) {
		t.Errorf("liveJobQuery = %q, %v", live, err)
	}

	res, err := s.toolWhoami(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"limited_to_project":"lab"`) || strings.Contains(string(raw), `"admin":true`) {
		t.Errorf("whoami: %s", raw)
	}
}
