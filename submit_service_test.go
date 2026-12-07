package htcondor

import (
	"fmt"
	"testing"
)

// withService registers svc for the duration of the test.
func withService(t *testing.T, svc SubmittingService) {
	t.Helper()
	prev, had := RegisteredSubmittingService()
	SetSubmittingService(svc)
	t.Cleanup(func() {
		if had {
			SetSubmittingService(prev)
		} else {
			SetSubmittingService(SubmittingService{})
		}
	})
}

// TestSubmitterStampsLibraryVersionAlways: the library version is on
// every job, with or without a registered service.
func TestSubmitterStampsLibraryVersionAlways(t *testing.T) {
	withService(t, SubmittingService{})
	result := submitProcAds(t, "executable = /bin/true\nqueue 3\n")
	stampSubmitter(result)

	for i, ad := range result.ProcAds {
		got, ok := ad.EvaluateAttrString(AttrGolangHTCondorVersion)
		if !ok || got == "" || got != libraryVersion {
			t.Errorf("proc %d: %s = %q (present %v), want %q", i, AttrGolangHTCondorVersion, got, ok, libraryVersion)
		}
		for _, attr := range []string{AttrSubmitServiceName, AttrSubmitServiceVersion, AttrSubmitServiceHost} {
			if _, ok := ad.Lookup(attr); ok {
				t.Errorf("proc %d: %s set with no service registered", i, attr)
			}
		}
	}
}

// TestSubmitterStampsRegisteredService: every job, and the cluster ad a
// factory materializes from, carries the registered service.
func TestSubmitterStampsRegisteredService(t *testing.T) {
	svc := SubmittingService{Name: "htcondor-api", Version: "v0.30.0-cff3cfd40f93", Host: "ap2001-api.chtc.wisc.edu"}
	withService(t, svc)
	result := submitProcAds(t, "executable = /bin/true\nqueue 3\n")
	stampSubmitter(result)

	want := map[string]string{
		AttrSubmitServiceName:    svc.Name,
		AttrSubmitServiceVersion: svc.Version,
		AttrSubmitServiceHost:    svc.Host,
	}
	check := func(label string, get func(string) (string, bool)) {
		for attr, w := range want {
			if got, ok := get(attr); !ok || got != w {
				t.Errorf("%s: %s = %q (present %v), want %q", label, attr, got, ok, w)
			}
		}
	}
	for i, ad := range result.ProcAds {
		check(fmt.Sprintf("proc %d", i), ad.EvaluateAttrString)
	}
	check("cluster ad", result.ClusterAd.EvaluateAttrString)
}

// TestSubmitterBeatsTheSubmitFile: a submit file cannot name a library
// version or claim a service. Without a registered service its claims
// are removed, so the attributes' presence means a service set them.
func TestSubmitterBeatsTheSubmitFile(t *testing.T) {
	const raw = "executable = /bin/true\n" +
		"+GolangHTCondorVersion = \"v9.9.9\"\n" +
		"+SubmitServiceName = \"htcondor-api\"\n" +
		"+SubmitServiceHost = \"spoofed.example.com\"\n" +
		"queue\n"

	t.Run("no service", func(t *testing.T) {
		withService(t, SubmittingService{})
		result := submitProcAds(t, raw)
		stampSubmitter(result)
		ad := result.ProcAds[0]
		if got, _ := ad.EvaluateAttrString(AttrGolangHTCondorVersion); got != libraryVersion {
			t.Errorf("%s = %q, want %q", AttrGolangHTCondorVersion, got, libraryVersion)
		}
		for _, attr := range []string{AttrSubmitServiceName, AttrSubmitServiceHost} {
			if _, ok := ad.Lookup(attr); ok {
				t.Errorf("%s survived from the submit file", attr)
			}
		}
	})
	t.Run("registered service", func(t *testing.T) {
		withService(t, SubmittingService{Name: "htcondor-api", Host: "ap2001-api.chtc.wisc.edu"})
		result := submitProcAds(t, raw)
		stampSubmitter(result)
		ad := result.ProcAds[0]
		if got, _ := ad.EvaluateAttrString(AttrSubmitServiceHost); got != "ap2001-api.chtc.wisc.edu" {
			t.Errorf("%s = %q, want the registered host", AttrSubmitServiceHost, got)
		}
		// The service did not name a version, so the file's is not kept.
		if _, ok := ad.Lookup(AttrSubmitServiceVersion); ok {
			t.Errorf("%s set though the service named none", AttrSubmitServiceVersion)
		}
	})
}

// TestSetSubmittingServiceZeroClears: a zero value, or one that is only
// whitespace, is no registration.
func TestSetSubmittingServiceZeroClears(t *testing.T) {
	withService(t, SubmittingService{Name: "x"})
	SetSubmittingService(SubmittingService{Name: "  ", Host: "\t"})
	if svc, ok := RegisteredSubmittingService(); ok {
		t.Errorf("registered %+v after clearing", svc)
	}
}
