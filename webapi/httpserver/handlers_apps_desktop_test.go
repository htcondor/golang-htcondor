package httpserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/webapi/desktop"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// A desktop is an app like VS Code: same queue, same proxy, its own
// socket and its own type on the wire.
func TestDesktopAppSummary(t *testing.T) {
	ad := appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 2; HTCondorAPIApp = "desktop"; JobBatchName = "`+desktop.BatchName("d1")+`" ]`)
	sum, ok := appSummaryFromAd(ad, "alice@example.com")
	if !ok {
		t.Fatal("a desktop job was not recognised as an app")
	}
	if sum.Type != AppTypeDesktop || sum.ID != "d1" {
		t.Errorf("summary = %+v, want type %q id d1", sum, AppTypeDesktop)
	}
	if want := "/api/v1/jobs/7.0/proxy/unix/" + desktop.SocketName + "/"; sum.URL != want {
		t.Errorf("URL = %q, want %q", sum.URL, want)
	}

	// The code-server summary is untouched by there being two types.
	vs, ok := appSummaryFromAd(appAd(t, `[ ClusterId = 8; ProcId = 0; JobStatus = 2; HTCondorAPIApp = "code-server"; JobBatchName = "`+vscode.BatchName("v1")+`" ]`), "alice@example.com")
	if !ok || vs.Type != AppTypeCodeServer || !strings.Contains(vs.URL, "/"+vscode.SocketName+"/") {
		t.Errorf("code-server summary = %+v", vs)
	}
}

// The batch name and the attribute are written together; a job where
// they disagree is not one of ours.
func TestAppWhoseAttributeContradictsItsBatchName(t *testing.T) {
	ad := appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 2; HTCondorAPIApp = "code-server"; JobBatchName = "`+desktop.BatchName("d1")+`" ]`)
	if _, ok := appSummaryFromAd(ad, "alice@example.com"); ok {
		t.Error("a job whose HTCondorAPIApp contradicts its batch name was reported as an app")
	}
}

// The constraints are evaluated by the schedd, so they are checked here
// by evaluating them, against both types and against neither.
func TestAppConstraintsMatchEveryType(t *testing.T) {
	desk := appAd(t, `[ HTCondorAPIApp = "desktop"; JobBatchName = "`+desktop.BatchName("abc")+`" ]`)
	code := appAd(t, `[ HTCondorAPIApp = "code-server"; JobBatchName = "`+vscode.BatchName("abc")+`" ]`)
	other := appAd(t, `[ JobBatchName = "`+desktop.BatchName("abc")+`" ]`)
	ads := map[string]*classad.ClassAd{"desk": desk, "code": code, "other": other}
	for _, tc := range []struct {
		name       string
		constraint string
		ad         string
		want       bool
	}{
		{"all apps: desktop", appConstraint, "desk", true},
		{"all apps: code-server", appConstraint, "code", true},
		{"all apps: no attribute", appConstraint, "other", false},
		{"one id: desktop", appBatchConstraint("abc"), "desk", true},
		{"one id: code-server", appBatchConstraint("abc"), "code", true},
		{"another id", appBatchConstraint("xyz"), "desk", false},
	} {
		if got := evalConstraint(t, tc.constraint, ads[tc.ad]); got != tc.want {
			t.Errorf("%s: %q = %v, want %v", tc.name, tc.constraint, got, tc.want)
		}
	}
}

// A desktop runs the caller's image when one is named -- the
// applications are what the image is for -- else the site's default,
// and with neither it is refused naming the setting.
func TestDesktopImagePrecedence(t *testing.T) {
	site := &Handler{desktopImage: "osdf:///chtc/staging/qgis.sif"}
	if got, _ := site.pickDesktopImage("example/other-desktop:1"); got != "example/other-desktop:1" {
		t.Errorf("caller's image = %q, want it honoured", got)
	}
	if got, _ := site.pickDesktopImage(""); got != "osdf:///chtc/staging/qgis.sif" {
		t.Errorf("default = %q, want the site's", got)
	}
	if _, err := (&Handler{}).pickDesktopImage(" "); err == nil || !strings.Contains(err.Error(), "HTTP_API_DESKTOP_IMAGE") {
		t.Errorf("no image anywhere: err = %v, want it to name HTTP_API_DESKTOP_IMAGE", err)
	}
	// The VS Code rule is unchanged: the operator's image wins.
	if got := (&Handler{vscodeImage: "site/code:1"}).appImage("caller/code:1"); got != "site/code:1" {
		t.Errorf("VS Code image = %q, want the operator's", got)
	}
}

func TestDesktopCreateRequestValidation(t *testing.T) {
	req := AppCreateRequest{Type: AppTypeDesktop}
	req.applyDefaults()
	if err := req.validate(); err != nil {
		t.Errorf("a desktop request with defaults does not validate: %v", err)
	}
	withWorkdir := req
	withWorkdir.Workdir = "/data"
	if err := withWorkdir.validate(); err == nil {
		t.Error("workdir, a code-server option, was accepted for a desktop")
	}
	hostile := req
	hostile.SubmitLines = "executable = /bin/sh"
	if err := hostile.validate(); err == nil {
		t.Error("submit_lines was allowed to redefine a desktop's executable")
	}
	for _, img := range []string{"x.sif\n+Owner = \"x\"", "x.sif\r+a = 1", "a b", "x\x00y", "x\u2028y"} {
		for _, typ := range []string{AppTypeDesktop, AppTypeCodeServer} {
			bad := AppCreateRequest{Type: typ, Image: img}
			bad.applyDefaults()
			if err := bad.validate(); err == nil {
				t.Errorf("%s image %q was accepted", typ, img)
			}
		}
	}
	padded := req
	padded.Image = "  docker://example/desktop:1  "
	if err := padded.validate(); err != nil {
		t.Errorf("surrounding spaces, which are trimmed, were refused: %v", err)
	}
}

// Each app is gated by its own setting, and which one is read from the
// request body.
func TestDesktopGate(t *testing.T) {
	post := func(h *Handler, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		var r *http.Request
		if body == "" {
			r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/apps", nil)
		} else {
			r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/apps", strings.NewReader(body))
		}
		h.handleAppsPath(w, r)
		return w
	}

	noDesktop := offeringHandler(true, true, false, true)
	w := post(noDesktop, `{"type":"desktop"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "HTTP_API_INTERACTIVE_DESKTOP") {
		t.Errorf("desktop off: %d %s, want 503 naming HTTP_API_INTERACTIVE_DESKTOP", w.Code, w.Body.String())
	}
	// VS Code is not taken with it: past the gate, it fails on
	// authentication instead.
	if w := post(noDesktop, ""); w.Code == http.StatusServiceUnavailable {
		t.Errorf("turning desktops off refused VS Code: %s", w.Body.String())
	}

	noVSCode := offeringHandler(true, false, true, true)
	if w := post(noVSCode, `{"type":"desktop"}`); w.Code == http.StatusServiceUnavailable {
		t.Errorf("turning VS Code off refused a desktop: %s", w.Body.String())
	}
}

// A desktop is submitted held, as every app is, until its launcher has
// spooled: that reads as waiting, and only a real hold reads as held.
func TestDesktopSpoolHoldIsWaiting(t *testing.T) {
	batch := desktop.BatchName("d1")
	spooling := appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 5; HoldReasonCode = 16; HoldReason = "Spooling input data files"; HTCondorAPIApp = "desktop"; JobBatchName = "`+batch+`" ]`)
	sum, ok := appSummaryFromAd(spooling, "alice")
	if !ok {
		t.Fatal("a desktop job was not read as an app")
	}
	if sum.State != appStateWaiting || strings.Contains(sum.Detail, "Spooling") {
		t.Errorf("spooling desktop: state %q detail %q, want waiting with our own words", sum.State, sum.Detail)
	}

	held := appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 5; HoldReasonCode = 13; HoldReason = "Transfer input files failure"; HTCondorAPIApp = "desktop"; JobBatchName = "`+batch+`" ]`)
	sum, _ = appSummaryFromAd(held, "alice")
	if sum.State != appStateHeld || sum.Detail != "Transfer input files failure" {
		t.Errorf("held desktop: state %q detail %q, want held with its reason", sum.State, sum.Detail)
	}
}

// A spool hold that has gone on past spoolHoldPatience is input that is
// not coming, and reads as held, saying so.
func TestDesktopStuckSpoolHoldIsHeld(t *testing.T) {
	batch := desktop.BatchName("d1")
	ad := func(extra string) *classad.ClassAd {
		return appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 5; HoldReasonCode = 16; HoldReason = "Spooling input data files"; HTCondorAPIApp = "desktop"; JobBatchName = "`+batch+`"; `+extra+` ]`)
	}
	hourAgo := time.Now().Add(-time.Hour).Unix()
	minuteAgo := time.Now().Add(-time.Minute).Unix()

	sum, _ := appSummaryFromAd(ad(fmt.Sprintf("QDate = %d", hourAgo)), "alice")
	if sum.State != appStateHeld || sum.Detail != appDetailSpoolStuck {
		t.Errorf("spooling for an hour: state %q detail %q, want held, %q", sum.State, sum.Detail, appDetailSpoolStuck)
	}
	sum, _ = appSummaryFromAd(ad(fmt.Sprintf("QDate = %d", minuteAgo)), "alice")
	if sum.State != appStateWaiting {
		t.Errorf("spooling for a minute: state %q, want waiting", sum.State)
	}
	sum, _ = appSummaryFromAd(ad(fmt.Sprintf("QDate = %d; StageInStart = %d", hourAgo, minuteAgo)), "alice")
	if sum.State != appStateWaiting {
		t.Errorf("an upload that began a minute ago: state %q, want waiting", sum.State)
	}
}

// A desktop from a VM image is the same app type, told apart by its
// universe, and opened on the RFB bridge rather than the socket proxy.
func TestDesktopVMAppSummary(t *testing.T) {
	ad := appAd(t, `[ ClusterId = 20; ProcId = 0; JobStatus = 2; JobUniverse = 13; User = "alice@test.htcondor.org"; JobVMVNCConsole = true; VNCSocket = "vnc.sock"; HTCondorAPIApp = "desktop"; JobBatchName = "`+desktop.BatchName("d2")+`" ]`)
	sum, ok := appSummaryFromAd(ad, "alice")
	if !ok || sum.Type != AppTypeDesktop || sum.ImageType != appImageVM {
		t.Fatalf("summary = %+v, want a vm desktop", sum)
	}
	if want := "/api/v1/jobs/20.0/proxy/rfb/vnc.sock"; sum.URL != want {
		t.Errorf("URL = %q, want %q", sum.URL, want)
	}
	if sum.vnc.vmName != "alice_test.htcondor.org_20.0" || !sum.vnc.vm {
		t.Errorf("target = %+v", sum.vnc)
	}

	container, _ := appSummaryFromAd(appAd(t, `[ ClusterId = 7; ProcId = 0; JobStatus = 2; JobUniverse = 5; HTCondorAPIApp = "desktop"; JobBatchName = "`+desktop.BatchName("d1")+`" ]`), "alice")
	if container.ImageType != appImageContainer || !strings.Contains(container.URL, "/proxy/unix/") {
		t.Errorf("container desktop = %+v", container)
	}
	vs, _ := appSummaryFromAd(appAd(t, `[ ClusterId = 8; ProcId = 0; JobStatus = 2; HTCondorAPIApp = "code-server"; JobBatchName = "`+vscode.BatchName("v1")+`" ]`), "alice")
	if vs.ImageType != "" {
		t.Errorf("code-server has image_type %q", vs.ImageType)
	}
}

func TestDesktopVMCreateRequest(t *testing.T) {
	ok := AppCreateRequest{Type: AppTypeDesktop, ImageType: appImageVM, Image: "osdf:///a/desk.qcow2"}
	ok.applyDefaults()
	if err := ok.validate(); err != nil {
		t.Errorf("vm desktop refused: %v", err)
	}
	for name, req := range map[string]AppCreateRequest{
		"code-server": {Type: AppTypeCodeServer, ImageType: appImageVM},
		"unknown":     {Type: AppTypeDesktop, ImageType: "bare-metal"},
		"profile":     {Type: AppTypeDesktop, ImageType: appImageVM, Profile: "qgis"},
	} {
		req.applyDefaults()
		if err := req.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	site := &Handler{desktopVMImage: "osdf:///site/desktop.qcow2", desktopImage: "site/desktop:1"}
	if got, _ := site.pickDesktopVMImage(""); got != "osdf:///site/desktop.qcow2" {
		t.Errorf("default = %q, want the site's", got)
	}
	if got, _ := site.pickDesktopVMImage("https://x/y.img"); got != "https://x/y.img" {
		t.Errorf("caller's = %q, want it honoured", got)
	}
	if _, err := (&Handler{}).pickDesktopVMImage(""); err == nil || !strings.Contains(err.Error(), "HTTP_API_DESKTOP_VM_IMAGE") {
		t.Errorf("no image: err = %v, want it to name HTTP_API_DESKTOP_VM_IMAGE", err)
	}

	submit, file, content, err := site.appJob(desktopApp, "abc", ok, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(submit, "universe = vm\n") || !strings.Contains(submit, "osdf:///a/desk.qcow2") {
		t.Errorf("submit file:\n%s", submit)
	}
	if file != desktop.VMSessionFile || content == "" {
		t.Errorf("spooled %q (%q), want %s", file, content, desktop.VMSessionFile)
	}
	if !strings.Contains(submit, desktop.VMSessionFile) {
		t.Errorf("the spooled file is not among the inputs:\n%s", submit)
	}
	bad := ok
	bad.Image = "osdf:///a/desk.vmdk"
	if _, _, _, err := site.appJob(desktopApp, "abc", bad, nil); err == nil {
		t.Error("an unusable disk image was accepted")
	}
}
