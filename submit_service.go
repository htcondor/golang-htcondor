package htcondor

import (
	"strings"
	"sync/atomic"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/version"
)

// Attributes recording which software submitted a job.
//
// SubmitVersion already names a build, but it is the build of the
// running binary's main module, which in a program built on top of this
// library is not this library. These name the library itself and, when
// one is registered, the service that submitted on a user's behalf and
// the deployment it ran as.
const (
	// AttrGolangHTCondorVersion is this library's version; see
	// version.Build.Library.
	AttrGolangHTCondorVersion = "GolangHTCondorVersion"
	// AttrSubmitServiceName, AttrSubmitServiceVersion and
	// AttrSubmitServiceHost describe the registered SubmittingService.
	AttrSubmitServiceName    = "SubmitServiceName"
	AttrSubmitServiceVersion = "SubmitServiceVersion"
	AttrSubmitServiceHost    = "SubmitServiceHost"
)

// SubmittingService identifies a service that submits jobs on behalf of
// its users.
type SubmittingService struct {
	// Name is the service's name, e.g. "htcondor-api".
	Name string
	// Version is the service's own version.
	Version string
	// Host is the name the deployment is reached by -- the host of its
	// public URL -- which behind an ingress or in a container is not the
	// machine's own hostname.
	Host string
}

var submittingService atomic.Pointer[SubmittingService]

// SetSubmittingService registers the service this process is, so that
// every job it submits records it. It is process-wide rather than carried
// on a context because the service is a property of the process: jobs
// submitted by background work, with no request behind them, are its
// jobs too.
//
// A zero SubmittingService clears the registration.
func SetSubmittingService(svc SubmittingService) {
	svc.Name = strings.TrimSpace(svc.Name)
	svc.Version = strings.TrimSpace(svc.Version)
	svc.Host = strings.TrimSpace(svc.Host)
	if svc == (SubmittingService{}) {
		submittingService.Store(nil)
		return
	}
	submittingService.Store(&svc)
}

// RegisteredSubmittingService reports the service SetSubmittingService
// registered, if any.
func RegisteredSubmittingService() (SubmittingService, bool) {
	if p := submittingService.Load(); p != nil {
		return *p, true
	}
	return SubmittingService{}, false
}

// libraryVersion is computed once; the build cannot change at runtime.
var libraryVersion = version.GetBuild().Library()

// stampSubmitter records on every ad of a submission which library and
// which service submitted it.
//
// Called on the finished ads for the reason given on stampSubmitMethod:
// custom attributes are applied last inside MakeJobAd, so stamping here
// is what keeps a submit file from writing these itself. With no service
// registered, the service attributes are removed rather than left as the
// submit file wrote them, so their presence always means a registered
// service set them.
func stampSubmitter(result *SubmitResult) {
	if result == nil {
		return
	}
	svc, ok := RegisteredSubmittingService()
	stamp := func(ad *classad.ClassAd) {
		ad.InsertAttrString(AttrGolangHTCondorVersion, libraryVersion)
		for attr, val := range map[string]string{
			AttrSubmitServiceName:    svc.Name,
			AttrSubmitServiceVersion: svc.Version,
			AttrSubmitServiceHost:    svc.Host,
		} {
			if ok && val != "" {
				ad.InsertAttrString(attr, val)
			} else {
				ad.Delete(attr)
			}
		}
	}
	if result.ClusterAd != nil {
		stamp(result.ClusterAd)
	}
	for _, ad := range result.ProcAds {
		if ad != nil {
			stamp(ad)
		}
	}
}
