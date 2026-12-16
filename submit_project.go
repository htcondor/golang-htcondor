package htcondor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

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
// it names another project, asks for the scheduler or local universe, or
// asks for AccessPointService. A job in those universes runs on the access
// point itself, where it can submit further jobs that this limit does not
// reach, and so can a job with that credential. Schedd.EditJob and
// Schedd.EditJobs refuse to change a job's ProjectName or OAuth services
// under it.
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

const (
	// attrProjectName is HTCondor's ATTR_PROJECT_NAME.
	attrProjectName = "ProjectName"
	// attrOAuthServicesNeeded is its ATTR_OAUTH_SERVICES_NEEDED.
	attrOAuthServicesNeeded = "OAuthServicesNeeded"

	// AccessPointService is the OAuth service whose credential is the job
	// owner's, for the access point the job is on.
	AccessPointService = "htcondor_ap"
)

// asksForAccessPoint reports whether a job asks for AccessPointService, or
// names its services in a way that cannot be read. A service with a handle
// is "service*handle" in the ad and "service_handle" once stored.
func asksForAccessPoint(ad *classad.ClassAd) bool {
	if _, set := ad.Lookup(attrOAuthServicesNeeded); !set {
		return false
	}
	services, ok := ad.EvaluateAttrString(attrOAuthServicesNeeded)
	if !ok {
		return true
	}
	for _, s := range strings.FieldsFunc(services, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if strings.EqualFold(strings.ReplaceAll(s, "*", "_"), AccessPointService) {
			return true
		}
	}
	return false
}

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
		if asksForAccessPoint(ad) {
			return fmt.Errorf("%w, %s: its jobs cannot have a credential for the access point (%s)",
				ErrOutsideProject, project, AccessPointService)
		}
	}
	for _, ad := range ads {
		ad.InsertAttrString(attrProjectName, project)
	}
	return nil
}

// checkEditProject refuses an edit of ProjectName, or of the job's OAuth
// services, under WithSubmitProject.
func checkEditProject(ctx context.Context, attributes map[string]string) error {
	project := SubmitProjectFromContext(ctx)
	if project == "" {
		return nil
	}
	for name := range attributes {
		if strings.EqualFold(name, attrProjectName) {
			return fmt.Errorf("%w, %s: it cannot change a job's project", ErrOutsideProject, project)
		}
		if strings.EqualFold(name, attrOAuthServicesNeeded) {
			return fmt.Errorf("%w, %s: it cannot change a job's OAuth services", ErrOutsideProject, project)
		}
	}
	return nil
}
