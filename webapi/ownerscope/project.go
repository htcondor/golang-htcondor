package ownerscope

import (
	"context"
	"fmt"
	"strings"
)

// projectKey holds the project a context's caller is limited to.
type projectKey struct{}

// WithProject marks ctx as belonging to a caller limited to one project: of
// its own jobs it may read and act on only those whose ProjectName is
// project. A job with no ProjectName is in no project, so it is outside the
// limit. An empty project limits nothing.
func WithProject(ctx context.Context, project string) context.Context {
	if project == "" {
		return ctx
	}
	return context.WithValue(ctx, projectKey{}, project)
}

// Project is the project ctx's caller is limited to, or "".
func Project(ctx context.Context) string {
	p, _ := ctx.Value(projectKey{}).(string)
	return p
}

// ProjectClause is the ClassAd clause naming the jobs of project.
//
// ClassAd "==" ignores case, as project names do. The "=?= true" makes a job
// with no ProjectName false rather than undefined, so the clause means the
// same whatever it is combined with.
func ProjectClause(project string) string {
	return fmt.Sprintf("((ProjectName == %s) =?= true)", StringLit(project))
}

// InProject is clause confined to the project ctx's caller is limited to,
// or clause itself for a caller with no limit.
func InProject(ctx context.Context, clause string) string {
	p := Project(ctx)
	if p == "" {
		return clause
	}
	return fmt.Sprintf("(%s && %s)", clause, ProjectClause(p))
}

// Allows reports whether the caller behind ctx may touch a job in project,
// "" for a job in none.
func Allows(ctx context.Context, project string) bool {
	p := Project(ctx)
	return p == "" || strings.EqualFold(p, project)
}

// CacheKey is key for an answer computed under ctx's limit. An answer for a
// limited caller is never another caller's, limited or not.
func CacheKey(ctx context.Context, key string) string {
	p := Project(ctx)
	if p == "" {
		return key
	}
	return key + "|project=" + strings.ToLower(p)
}
