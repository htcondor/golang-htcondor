package htcondor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// ErrOutsideProject is a submission or an edit refused because its context
// is limited to one project (WithSubmitProject) and it would leave a job
// outside that project.
var ErrOutsideProject = errors.New("this session is limited to one project")

type submitProjectKey struct{}

// WithSubmitProject returns a context under which Schedd.Submit and
// Schedd.SubmitRemote submit only to project: every job gets it as its
// ProjectName, and a submission is refused, before any job is created, when
// it names another project or asks for the scheduler or local universe. A
// job in those universes runs on the access point itself, where it can
// submit further jobs that this limit does not reach. Schedd.EditJob and
// Schedd.EditJobs refuse to change a job's ProjectName under it.
//
// An empty project limits nothing.
func WithSubmitProject(ctx context.Context, project string) context.Context {
	if project == "" {
		return ctx
	}
	return context.WithValue(ctx, submitProjectKey{}, project)
}

// SubmitProjectFromContext is the project submissions under ctx are limited
// to, or "".
func SubmitProjectFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	project, _ := ctx.Value(submitProjectKey{}).(string)
	return project
}

// attrProjectName is HTCondor's ATTR_PROJECT_NAME.
const attrProjectName = "ProjectName"

// stampSubmitProject applies WithSubmitProject to the finished ads of a
// submission. It runs on the ads rather than on the submit file because the
// file can spell a project several ways, macros included, and the ad is
// what the schedd is sent.
func stampSubmitProject(ctx context.Context, result *SubmitResult) error {
	project := SubmitProjectFromContext(ctx)
	if project == "" || result == nil {
		return nil
	}
	ads := make([]*classad.ClassAd, 0, len(result.ProcAds)+1)
	if result.ClusterAd != nil {
		ads = append(ads, result.ClusterAd)
	}
	for _, ad := range result.ProcAds {
		if ad != nil {
			ads = append(ads, ad)
		}
	}
	for _, ad := range ads {
		if _, set := ad.Lookup(attrProjectName); set {
			named, ok := ad.EvaluateAttrString(attrProjectName)
			if !ok {
				return fmt.Errorf("%w, %s, and the submit file sets ProjectName to something that is not a project name",
					ErrOutsideProject, project)
			}
			if !strings.EqualFold(named, project) {
				return fmt.Errorf("%w, %s, and the submit file names the project %s",
					ErrOutsideProject, project, named)
			}
		}
		if u, ok := ad.EvaluateAttrInt("JobUniverse"); ok && (u == UniverseScheduler || u == UniverseLocal) {
			return fmt.Errorf("%w, %s: it cannot submit jobs in the scheduler or local universe",
				ErrOutsideProject, project)
		}
	}
	for _, ad := range ads {
		ad.InsertAttrString(attrProjectName, project)
	}
	return nil
}

// checkEditProject refuses an edit of ProjectName under WithSubmitProject.
func checkEditProject(ctx context.Context, attributes map[string]string) error {
	project := SubmitProjectFromContext(ctx)
	if project == "" {
		return nil
	}
	for name := range attributes {
		if strings.EqualFold(name, attrProjectName) {
			return fmt.Errorf("%w, %s: it cannot change a job's project", ErrOutsideProject, project)
		}
	}
	return nil
}
