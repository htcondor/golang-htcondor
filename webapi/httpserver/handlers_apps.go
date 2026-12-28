package httpserver

// Apps: long-lived servers running inside a job and reached through the
// job proxy.
//
//	POST   /api/v1/apps            submit one
//	GET    /api/v1/apps            the caller's
//	GET    /api/v1/apps/{id}       one, with a readiness probe
//	DELETE /api/v1/apps/{id}       remove its job
//
// Deliberately "apps" rather than "sessions": `interactive` already owns
// that word twice, for browser terminals and for MCP's named sessions,
// and a third meaning would be unreadable in condor_q output.
//
// Two types are implemented: code-server (VS Code) and desktop (a
// TurboVNC desktop shown with noVNC). The surface is app-shaped rather
// than code-server-shaped because what differs between them is only the
// launch -- which image, which command, which socket -- and appKind
// below is where that difference lives. Everything here (submit, spool, operator policy, discovery,
// state, teardown) is the same for all of them, and is where a third
// implementation of "run a server in a job" would otherwise appear:
// jupytertunnel and the interactive terminals are already two.
//
// There is no registry and nothing persisted. The queue is the record:
// an app is a job whose JobBatchName carries the prefix, so a restarted
// server finds them again with a query and nothing has to be adopted.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing/fstest"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/jobid"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/apaccess"
	"github.com/htcondor/golang-htcondor/webapi/apassign"
	"github.com/htcondor/golang-htcondor/webapi/appjob"
	"github.com/htcondor/golang-htcondor/webapi/apregistry"
	"github.com/htcondor/golang-htcondor/webapi/desktop"
	"github.com/htcondor/golang-htcondor/webapi/displayname"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/multiap"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// The app types, as a caller names them and as AppSummary.Type reports
// them.
const (
	AppTypeCodeServer = "code-server"
	AppTypeDesktop    = "desktop"
)

// appKind is everything that differs between app types outside their
// launchers.
type appKind struct {
	// typ is the type's name on the API.
	typ string
	// gate is the setting that offers it.
	gate interactiveApp
	// attrValue is the job's HTCondorAPIApp.
	attrValue string
	// batchPrefix starts the job's JobBatchName; the app's id follows.
	batchPrefix string
	// socket is the Unix socket in the sandbox the proxy reaches it on.
	socket string
	// noun is what is starting up, for a caller told to wait.
	noun string
	// removeReason is the RemoveReason when a caller ends it.
	removeReason string
}

var (
	codeServerApp = &appKind{
		typ: AppTypeCodeServer, gate: appVSCode,
		attrValue: vscode.AppAttrValue, batchPrefix: vscode.BatchPrefix, socket: vscode.SocketName,
		noun: "editor", removeReason: "VS Code app removed",
	}
	desktopApp = &appKind{
		typ: AppTypeDesktop, gate: appDesktop,
		attrValue: desktop.AppAttrValue, batchPrefix: desktop.BatchPrefix, socket: desktop.SocketName,
		noun: "desktop", removeReason: "Desktop app removed",
	}
	appKinds = []*appKind{codeServerApp, desktopApp}
)

// appKindFor names the type typ, or nil for one not implemented.
func appKindFor(typ string) *appKind {
	for _, k := range appKinds {
		if k.typ == typ {
			return k
		}
	}
	return nil
}

func (k *appKind) batchName(id string) string { return k.batchPrefix + id }

// proxyPath is where a browser opens the app, for its job id in text
// form (the complete id in multi-AP mode). See appProxyPath for why it
// ends in a slash.
func (k *appKind) proxyPath(jobID string) string {
	return fmt.Sprintf("/api/v1/jobs/%s/proxy/unix/%s/", jobID, k.socket)
}

// appKindOfAd reports which app a job is and its id, or false for a job
// that is not an app. The batch name decides, and HTCondorAPIApp has to
// agree with it when present: the two are written together.
func appKindOfAd(ad *classad.ClassAd) (*appKind, string, bool) {
	batchName, ok := ad.EvaluateAttrString("JobBatchName")
	if !ok {
		return nil, "", false
	}
	attr, hasAttr := ad.EvaluateAttrString(appjob.AppAttr)
	for _, k := range appKinds {
		id, ok := strings.CutPrefix(batchName, k.batchPrefix)
		if !ok || id == "" {
			continue
		}
		if hasAttr && attr != k.attrValue {
			return nil, "", false
		}
		return k, id, true
	}
	return nil, "", false
}

// appReadyProbeTimeout bounds the readiness probe. It runs on a cached
// transport after the first call, so this only really bounds the first
// one -- which is also the one that pays for the whole handshake.
const appReadyProbeTimeout = 20 * time.Second

// App states, as reported to a caller.
//
// The distinction that matters is waiting/starting versus anything that
// reads as broken. A queued app and a dead one look identical through
// the proxy, which answers both with 502, and queue latency is the
// thing most likely to make somebody give up on this feature. It should
// not also look like a failure.
const (
	appStateWaiting  = "waiting"  // idle: no slot yet
	appStateStarting = "starting" // running, but the server is not listening yet
	appStateRunning  = "running"  // reachable
	appStateHeld     = "held"
	appStateEnded    = "ended"

	// appDetailSpooling is a waiting app's detail while its job is
	// held for its input files to arrive.
	appDetailSpooling = "sending the session's files to the access point"
	// appDetailSpoolStuck is a held app's detail once that has gone on
	// past spoolHoldPatience.
	appDetailSpoolStuck = "the session's files never finished uploading"
)

// AppSummary is one app as reported to a caller.
type AppSummary struct {
	// ID names the app in /api/v1/apps/{id}. In multi-AP mode it is
	// "<id>@<schedd>", naming the access point the app is on.
	ID    string `json:"id"`
	Type  string `json:"type"`
	JobID string `json:"job_id"`
	// Schedd is the access point the app is on, in multi-AP mode, where
	// JobID is the complete id.
	Schedd string `json:"schedd,omitempty"`
	Owner  string `json:"owner,omitempty"`
	State  string `json:"state"`
	// Detail says why, for a state a caller would otherwise have to
	// guess at: what it is waiting for, or why it is held.
	Detail string `json:"detail,omitempty"`
	// URL is where to open it, once there is something to open.
	URL string `json:"url,omitempty"`
	// Submitted is the queue date, so a caller can say how long a
	// wait has been going on.
	Submitted int64 `json:"submitted,omitempty"`
	// DisplayName is the name the caller gave the app, read off its
	// job ad. Absent when it was given none.
	DisplayName string `json:"display_name,omitempty"`
	// ImageType is, for a desktop, what it runs from: "container" or
	// "vm". A "vm" desktop's URL is the RFB bridge, which the viewer
	// opens as it is.
	ImageType string `json:"image_type,omitempty"`

	// vnc is how a running desktop is reached, for the probe.
	vnc jobVNCTarget
}

// What a desktop runs from.
const (
	appImageContainer = "container"
	appImageVM        = "vm"
)

// AppCreateRequest is the body of POST /api/v1/apps.
type AppCreateRequest struct {
	Type     string `json:"type,omitempty"`
	Cpus     int    `json:"cpus,omitempty"`
	MemoryMB int    `json:"memory_mb,omitempty"`
	DiskMB   int    `json:"disk_mb,omitempty"`
	Image    string `json:"image,omitempty"`
	// ImageType is what a desktop runs from: "container" (the default),
	// with Image a container image, or "vm", with Image a VM disk
	// image's URL.
	ImageType   string `json:"image_type,omitempty"`
	Workdir     string `json:"workdir,omitempty"`
	SubmitLines string `json:"submit_lines,omitempty"`
	// Profile names an interactive profile whose image and resources
	// the app gets; the request may not also set them, or submit_lines.
	// Without a Type, the profile's decides it.
	Profile string `json:"profile,omitempty"`

	// DisplayName is a free-text name for the app; see displayname.Check.
	DisplayName string `json:"display_name,omitempty"`
}

// AppListResponse is the body of GET /api/v1/apps.
type AppListResponse struct {
	Apps []AppSummary `json:"apps"`
}

func (r *AppCreateRequest) applyDefaults() {
	if strings.TrimSpace(r.Type) == "" {
		r.Type = AppTypeCodeServer
	}
	if r.Cpus <= 0 {
		r.Cpus = 1
	}
	if r.MemoryMB <= 0 {
		r.MemoryMB = 4096
	}
	if r.DiskMB <= 0 {
		r.DiskMB = 10240
	}
}

func (r *AppCreateRequest) validate() error {
	if appKindFor(r.Type) == nil {
		return fmt.Errorf("unknown app type %q; the types implemented are %q and %q", r.Type, AppTypeCodeServer, AppTypeDesktop)
	}
	if r.Type != AppTypeCodeServer && strings.TrimSpace(r.Workdir) != "" {
		return fmt.Errorf("workdir applies only to %q apps", AppTypeCodeServer)
	}
	switch strings.TrimSpace(r.ImageType) {
	case "", appImageContainer:
	case appImageVM:
		if r.Type != AppTypeDesktop {
			return fmt.Errorf("image_type %q applies only to %q apps", appImageVM, AppTypeDesktop)
		}
		if strings.TrimSpace(r.Profile) != "" {
			return fmt.Errorf("a profile's desktop runs from a container image; image_type %q cannot be used with a profile", appImageVM)
		}
	default:
		return fmt.Errorf("image_type %q is neither %q nor %q", r.ImageType, appImageContainer, appImageVM)
	}
	if r.Cpus > 64 {
		return fmt.Errorf("cpus %d is more than an interactive app has any use for", r.Cpus)
	}
	// The image is pasted into the submit file as one line, as JupyterLab's is.
	if appjob.HasWhitespace(strings.TrimSpace(r.Image)) {
		return fmt.Errorf("image contains whitespace")
	}
	// The user's own submit lines go into the submit file verbatim, so
	// they get the same validation the interactive terminals use --
	// which refuses the commands that would redefine what the job is.
	if err := interactive.ValidateCallerSubmitLines(r.SubmitLines); err != nil {
		return fmt.Errorf("submit_lines: %w", err)
	}
	name, err := displayname.Check(r.DisplayName)
	if err != nil {
		return err
	}
	r.DisplayName = name
	return nil
}

// handleAppsPath dispatches /api/v1/apps and /api/v1/apps/{id}.
func (s *Handler) handleAppsPath(w http.ResponseWriter, r *http.Request) {
	const prefix = "/api/v1/apps"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	rest = strings.Trim(rest, "/")

	if rest == "" {
		switch r.Method {
		case http.MethodPost:
			// The body says which app, and so which setting gates it.
			// Read here, before authentication, only so that the gate
			// can answer first: a type that is not implemented, or a
			// body that does not decode, is left to handleAppCreate to
			// refuse after it has authenticated the caller.
			req, decodeErr := decodeAppCreateRequest(w, r)
			// As with JupyterLab: creation is refused, and everything
			// that serves an app already running is not, so a site can
			// stop offering an app without stranding the sessions
			// somebody is working in.
			if k := appKindFor(req.Type); decodeErr == nil && k != nil && !s.requireInteractiveApp(w, k.gate) {
				return
			}
			s.handleAppCreate(w, r, req, decodeErr)
		case http.MethodGet:
			s.handleAppList(w, r)
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}
	if strings.Contains(rest, "/") {
		s.writeError(w, http.StatusNotFound, "no such endpoint")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.handleAppGet(w, r, rest)
	case http.MethodDelete:
		s.handleAppDelete(w, r, rest)
	default:
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// newAppID returns the identifier that ends up in the JobBatchName.
func newAppID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// appImage picks the image a code-server app runs.
//
// The operator's setting wins outright when there is one: a site that
// has pinned an image -- to its own build, or to a .sif staged on OSDF
// -- has decided, and this is the seam where that decision is enforced.
// Otherwise the caller may name one, which grants nothing new, since
// anyone who can create an app can already submit a job with any image
// through /api/v1/jobs. Failing those, the built-in recommendation.
func (s *Handler) appImage(requested string) string {
	if img := strings.TrimSpace(s.vscodeImage); img != "" {
		return img
	}
	if img := strings.TrimSpace(requested); img != "" {
		return img
	}
	return vscode.RecommendedImage
}

// decodeAppCreateRequest reads the body of POST /api/v1/apps, with the
// defaults applied. No body at all is a request for every default.
//
// A request that names a profile is left as sent: appProfile applies the
// profile, refusing the fields it may not set, and the defaults after
// it. A default filled in here would read as a field the caller set.
func decodeAppCreateRequest(w http.ResponseWriter, r *http.Request) (AppCreateRequest, error) {
	var req AppCreateRequest
	if r.Body != nil {
		setBodyLimit(w, r, 1<<20)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			return req, err
		}
	}
	if strings.TrimSpace(req.Profile) == "" {
		req.applyDefaults()
	}
	return req, nil
}

// pickDesktopImage picks the image a desktop app runs: the caller's, else
// HTTP_API_DESKTOP_IMAGE.
//
// The caller's wins, unlike for code-server. A desktop is chosen for
// the applications in its image -- QGIS in one, something else in
// another -- so an operator default that overrode the caller would make
// every desktop the same desktop. It grants nothing new: anyone who can
// create an app can already submit a job with any image through
// /api/v1/jobs. With neither there is no sensible default to fall back
// on, since this project publishes no desktop image.
//
// A profile's image is the request's by the time this is asked
// (applyProfile writes it there), so it wins the same way.
func (s *Handler) pickDesktopImage(requested string) (string, error) {
	if img := strings.TrimSpace(requested); img != "" {
		return img, nil
	}
	if img := strings.TrimSpace(s.desktopImage); img != "" {
		return img, nil
	}
	return "", fmt.Errorf("a desktop needs a container image: name one in the request, or set %s for this access point",
		knobs.DesktopImage.Name())
}

// pickDesktopVMImage picks the disk image a desktop from a VM image
// boots: the caller's, else HTTP_API_DESKTOP_VM_IMAGE, for the reasons
// pickDesktopImage gives.
func (s *Handler) pickDesktopVMImage(requested string) (string, error) {
	if img := strings.TrimSpace(requested); img != "" {
		return img, nil
	}
	if img := strings.TrimSpace(s.desktopVMImage); img != "" {
		return img, nil
	}
	return "", fmt.Errorf("a desktop from a VM image needs a disk image: name one in the request, or set %s for this access point",
		knobs.DesktopVMImage.Name())
}

// appImageFor is appImage, except that a profile's image wins over
// HTTP_API_VSCODE_IMAGE: both are the operator's, and the profile is the
// narrower decision.
func (s *Handler) appImageFor(requested string, p *InteractiveProfile) string {
	if p != nil && p.Image != "" {
		return p.Image
	}
	return s.appImage(requested)
}

// appJob renders the submit file and the launcher for one app, launched
// with profile, which may be nil.
func (s *Handler) appJob(k *appKind, id string, req AppCreateRequest, profile *InteractiveProfile) (submitFile, executable, script string, err error) {
	switch {
	case k == desktopApp && strings.TrimSpace(req.ImageType) == appImageVM:
		image, err := s.pickDesktopVMImage(req.Image)
		if err != nil {
			return "", "", "", err
		}
		submitFile, err = desktop.BuildVMSubmitFile(desktop.VMSubmitArgs{
			SessionID:         id,
			Image:             image,
			Cpus:              req.Cpus,
			MemoryMB:          req.MemoryMB,
			DiskMB:            req.DiskMB,
			MaxLifetime:       s.appMaxLifetime(),
			ExtraRequirements: s.interactiveRequirements,
			CallerSubmitLines: req.SubmitLines,
			ExtraSubmitLines:  s.launchExtraSubmit(profile),
			DisplayName:       req.DisplayName,
		})
		return submitFile, desktop.VMSessionFile, desktop.VMSessionNote(id, image), err
	case k == desktopApp:
		image, err := s.pickDesktopImage(req.Image)
		if err != nil {
			return "", "", "", err
		}
		submitFile, err = desktop.BuildSubmitFile(desktop.SubmitArgs{
			SessionID:         id,
			Image:             image,
			Cpus:              req.Cpus,
			MemoryMB:          req.MemoryMB,
			DiskMB:            req.DiskMB,
			MaxLifetime:       s.appMaxLifetime(),
			ExtraRequirements: s.interactiveRequirements,
			CallerSubmitLines: req.SubmitLines,
			ExtraSubmitLines:  s.launchExtraSubmit(profile),
			DisplayName:       req.DisplayName,
		})
		return submitFile, desktop.ExecutableName, desktop.LaunchScript(desktop.ScriptArgs{}), err
	default:
		submitFile, err = vscode.BuildSubmitFile(vscode.SubmitArgs{
			SessionID:         id,
			Universe:          "container",
			Image:             s.appImageFor(req.Image, profile),
			Cpus:              req.Cpus,
			MemoryMB:          req.MemoryMB,
			DiskMB:            req.DiskMB,
			MaxLifetime:       s.appMaxLifetime(),
			ExtraRequirements: s.interactiveRequirements,
			CallerSubmitLines: req.SubmitLines,
			ExtraSubmitLines:  s.launchExtraSubmit(profile),
			DisplayName:       req.DisplayName,
		})
		return submitFile, vscode.ExecutableName, vscode.LaunchScript(vscode.ScriptArgs{Workdir: req.Workdir}), err
	}
}

func (s *Handler) handleAppCreate(w http.ResponseWriter, r *http.Request, req AppCreateRequest, decodeErr error) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	owner := htcondor.GetAuthenticatedUserFromContext(ctx)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return
	}

	if decodeErr != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", decodeErr))
		return
	}
	profile, proceed := s.appProfile(ctx, w, r, owner, &req)
	if !proceed {
		return
	}
	if err := req.validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	kind := appKindFor(req.Type)

	id, err := newAppID()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "could not generate an app id")
		return
	}

	// Rendered before placing the app, so a request that cannot be
	// submitted (a desktop with no image) is refused before an access
	// point is chosen for it.
	submitFile, executable, script, err := s.appJob(kind, id, req, profile)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// In multi-AP mode the app goes to the AP the caller's assignment
	// names for interactive work, and its id names that AP from then on.
	if s.multi != nil {
		var m apregistry.Member
		var ok bool
		if ctx, m, ok = s.multiAssign(ctx, w, r, owner, apassign.KindInteractive); !ok {
			return
		}
		defer s.multi.svc.NoteWrite(m.Name)
	}

	// A VM runs nothing of ours, so there is no script to give the
	// access point's directory to.
	vm := kind == desktopApp && strings.TrimSpace(req.ImageType) == appImageVM
	if settings, ok := s.jobAPSession(ctx); ok && !vm {
		submitFile = apaccess.AddToSubmit(submitFile)
		script = apaccess.AddToScript(script, settings, true)
	}

	clusterID, procAds, err := s.submitJob(ctx, submitFile)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "app submit failed",
			"app", id, "owner", owner, "error", err)
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("schedd submit failed: %v", err))
		return
	}

	// Remote-submit then spool from an in-memory FS: no on-disk state
	// to clean up if the request fails partway through.
	mode := fs.FileMode(0o755)
	if vm {
		mode = 0o644
	}
	stage := fstest.MapFS{
		executable: &fstest.MapFile{Data: []byte(script), Mode: mode},
	}
	if err := s.scheddFor(ctx).SpoolJobFilesFromFS(ctx, procAds, stage); err != nil {
		// The submit succeeded, so the job is sitting held with
		// SpoolingInput. Remove it rather than leaving a job that can
		// never run and that the caller has no handle on.
		s.removeAppJob(ctx, clusterID, kind.removeReason)
		s.logger.Error(logging.DestinationHTTP, "app spool failed",
			"app", id, "cluster", clusterID, "owner", owner, "error", err)
		s.writeError(w, http.StatusBadGateway,
			fmt.Sprintf("schedd accepted the submit but spooling the launcher failed: %v", err))
		return
	}

	s.logger.Info(logging.DestinationHTTP, "app submitted",
		"app", id, "type", req.Type, "cluster", clusterID, "owner", owner, "access_point", routedSchedd(ctx))

	s.writeJSON(w, http.StatusCreated, AppSummary{
		ID:          s.appIDText(id, routedSchedd(ctx)),
		Type:        req.Type,
		JobID:       s.jobPathID(ctx, clusterID, 0),
		Schedd:      routedSchedd(ctx),
		Owner:       owner,
		State:       appStateWaiting,
		Detail:      "submitted; waiting for a slot",
		Submitted:   time.Now().Unix(),
		DisplayName: req.DisplayName,
		ImageType:   createdImageType(kind, vm),
	})
}

// createdImageType is AppSummary.ImageType for an app just created.
func createdImageType(k *appKind, vm bool) string {
	switch {
	case k != desktopApp:
		return ""
	case vm:
		return appImageVM
	default:
		return appImageContainer
	}
}

// appMaxLifetime is the ceiling the sandbox cannot talk its way out of.
//
// It reuses the Jupyter setting rather than adding a knob nobody asked
// for: all of them are "a browser app in a job", and an operator who has
// decided how long one may live has decided for the other.
func (s *Handler) appMaxLifetime() time.Duration {
	if s.jupyterMaxLifetimeSec <= 0 {
		return 0
	}
	return time.Duration(s.jupyterMaxLifetimeSec) * time.Second
}

func (s *Handler) handleAppList(w http.ResponseWriter, r *http.Request) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	owner := htcondor.GetAuthenticatedUserFromContext(ctx)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return
	}
	if s.multi != nil {
		s.multiListApps(ctx, w, owner)
		return
	}

	ads, err := s.queryAppAds(ctx, r, owner)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("schedd query failed: %v", err))
		return
	}

	out := make([]AppSummary, 0, len(ads))
	for _, ad := range ads {
		if sum, ok := appSummaryFromAd(ad, owner); ok {
			out = append(out, sum)
		}
	}
	s.writeJSON(w, http.StatusOK, AppListResponse{Apps: out})
}

// queryAppAds returns the caller's app jobs, for the app list: from the
// htcondordb mirror when it may answer, else the schedd (readQueue).
//
// The constraint names the caller's own jobs (scopeToActor), and both
// stores are asked it. The mirror has nothing else to confine the read
// by. The schedd also gets FetchMyJobs with the raw, unstripped identity,
// as before, but that is no confinement on its own: a schedd drops the
// MyJobs filter for a connection it authenticated as a queue superuser,
// as the jobs listing explains.
//
// Only the list comes here. Looking one app up (findApp) stays on the
// schedd: it is what a client polls right after creating an app, and what
// a delete acts on.
func (s *Handler) queryAppAds(ctx context.Context, r *http.Request, owner string) ([]*classad.ClassAd, error) {
	scope, err := scopeToActor(ctx, owner, appConstraint)
	if err != nil {
		return nil, err
	}
	ads, from, err := s.readQueue(ctx, requestCaller(r), scope, htcondor.QueryOptions{
		Limit:      appListLimit,
		Projection: appAdAttrs,
		FetchOpts:  htcondor.FetchMyJobs,
		Owner:      owner,
	}, "schedd.query_apps")
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "app list query failed", "owner", owner, "error", err)
		return nil, err
	}
	s.logger.Debug(logging.DestinationHTTP, "app list read", "apps", len(ads), "from", from)
	return ads, nil
}

// appListLimit bounds an app listing, and a lookup of one.
const appListLimit = 200

// appConstraint matches any of our app jobs. Equality on a custom
// attribute rather than a prefix match on JobBatchName: it is what
// every schedd understands, and it is evaluated by the SCHEDD, so a
// caller with hundreds of jobs in the queue still gets their apps back.
// Filtering here instead would lose them to the query limit.
//
// One clause per app type, ORed and parenthesised so that ANDing more
// onto it binds as meant.
var appConstraint = func() string {
	clauses := make([]string, 0, len(appKinds))
	for _, k := range appKinds {
		clauses = append(clauses, fmt.Sprintf("%s =?= %q", appjob.AppAttr, k.attrValue))
	}
	return "(" + strings.Join(clauses, " || ") + ")"
}()

// appAdAttrs is what an app listing reads off a job.
var appAdAttrs = []string{
	"ClusterId", "ProcId", "JobStatus", "JobBatchName",
	"HoldReason", "HoldReasonCode", "QDate", "StageInStart", "Owner", appjob.AppAttr,
	displayname.Attr,
	// What a desktop runs from, and how it is reached.
	"JobUniverse", "User", jobvnc.Attr, jobvnc.VMConsoleAttr,
}

// appBatchConstraint matches the one app whose id is id, of any type.
func appBatchConstraint(id string) string {
	names := make([]string, 0, len(appKinds))
	for _, k := range appKinds {
		names = append(names, fmt.Sprintf("JobBatchName =?= %q", k.batchName(id)))
	}
	return fmt.Sprintf("%s && (%s)", appConstraint, strings.Join(names, " || "))
}

// errNoSuchApp is a lookup that found no app of the caller's by that id.
var errNoSuchApp = errors.New("no such app")

// queryAppAdsWithConstraint reads owner's app jobs that constraint
// selects, from the schedd ctx goes to: the one schedd, or in multi-AP
// mode the AP ctx was routed to.
//
// The read is confined to owner by the constraint: actorClause (Owner, or
// User for a placementd account), or User on the routed AP in multi-AP
// mode. FetchMyJobs is also sent, but the schedd drops it for a
// connection it authenticates as a queue superuser, and an app id is
// what the caller typed, so it alone would let a lookup find, and a
// delete then remove, another user's app.
func (s *Handler) queryAppAdsWithConstraint(ctx context.Context, owner, constraint string) ([]*classad.ClassAd, error) {
	scoped, err := s.appOwnerScope(ctx, owner, constraint)
	if err != nil {
		return nil, err
	}
	ads, _, err := s.scheddFor(ctx).QueryWithOptions(ctx, scoped, &htcondor.QueryOptions{
		Limit:      appListLimit,
		Projection: appAdAttrs,
		FetchOpts:  htcondor.FetchMyJobs,
		Owner:      owner,
	})
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "app list query failed", "owner", owner, "error", err)
		return nil, err
	}
	return ads, nil
}

// appOwnerScope confines constraint to owner's jobs for an app lookup.
func (s *Handler) appOwnerScope(ctx context.Context, owner, constraint string) (string, error) {
	if s.multi != nil {
		user, err := s.multi.svc.UserFor(owner)
		if err != nil {
			return "", err
		}
		return andScope(fmt.Sprintf("User == %s", classadStringLit(user)), constraint)
	}
	return scopeToActor(ctx, owner, constraint)
}

func (s *Handler) handleAppGet(w http.ResponseWriter, r *http.Request, id string) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	owner := htcondor.GetAuthenticatedUserFromContext(ctx)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return
	}

	sum, ctx, err := s.lookupApp(ctx, owner, id)
	if err != nil {
		s.writeAppLookupError(w, err)
		return
	}

	// Probe only here, never in the list. A running job is not the same
	// as a reachable one -- the server takes seconds to bind its socket
	// -- and this is the call a client polls after creating an app, so
	// it is where the distinction is worth paying for. The list would
	// pay it once per app.
	if sum.State == appStateRunning {
		sum.State, sum.Detail = s.probeApp(ctx, r, sum)
		if sum.State != appStateRunning {
			sum.URL = ""
		}
	}
	s.writeJSON(w, http.StatusOK, sum)
}

// probeApp reports whether the app is actually listening yet.
//
// A request with no identity or no credential to key a transport by is
// reported as still starting rather than probed: the transport cache
// refuses such a key, and the caller has already been refused unless
// it has an identity.
func (s *Handler) probeApp(ctx context.Context, r *http.Request, sum AppSummary) (state, detail string) {
	k := appKindFor(sum.Type)
	if k == nil {
		k = codeServerApp
	}
	cluster, proc, err := s.disconnectJobID(sum.JobID)
	if err != nil {
		return appStateRunning, ""
	}
	starting := fmt.Sprintf("the job is running; the %s is still starting up", k.noun)
	key, err := jobTransportKey(ctx, bearerFromRequest(r), nil, cluster, proc)
	if err != nil {
		return appStateStarting, starting
	}
	cache, err := s.getOrCreateJobSSHCache()
	if err != nil {
		return appStateRunning, ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, appReadyProbeTimeout)
	defer cancel()
	if sum.ImageType == appImageVM {
		// The VM's display answers from the moment the VM starts, so
		// a session reads as running while its guest is still booting:
		// the boot is what the person then sees.
		route, err := resolveJobVNC(probeCtx, cache, key, sum.vnc)
		if err != nil {
			return appStateStarting, "the job is running; " + vmDisplayWaitDetail(err)
		}
		conn, err := route.dial(probeCtx)
		if err != nil {
			return appStateStarting, "the job is running; the virtual machine is still starting up"
		}
		_ = conn.Close()
		return appStateRunning, ""
	}
	conn, err := cache.DialJobUnix(probeCtx, key, k.socket)
	if err != nil {
		return appStateStarting, starting
	}
	_ = conn.Close()
	return appStateRunning, ""
}

func (s *Handler) handleAppDelete(w http.ResponseWriter, r *http.Request, id string) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	owner := htcondor.GetAuthenticatedUserFromContext(ctx)
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return
	}

	sum, ctx, err := s.lookupApp(ctx, owner, id)
	if err != nil {
		s.writeAppLookupError(w, err)
		return
	}
	cluster, _, err := s.disconnectJobID(sum.JobID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "app has an unparseable job id")
		return
	}
	reason := codeServerApp.removeReason
	if k := appKindFor(sum.Type); k != nil {
		reason = k.removeReason
	}
	s.removeAppJob(ctx, cluster, reason)
	s.logger.Info(logging.DestinationHTTP, "app removed", "app", id, "type", sum.Type, "cluster", cluster, "owner", owner)
	sum.State = appStateEnded
	sum.Detail = "removed"
	sum.URL = ""
	s.writeJSON(w, http.StatusOK, sum)
}

// removeAppJob removes an app's job on the schedd ctx goes to: the one
// schedd, or the app's AP in multi-AP mode.
func (s *Handler) removeAppJob(ctx context.Context, cluster int, reason string) {
	constraint := fmt.Sprintf("ClusterId == %d", cluster)
	if _, err := s.scheddFor(ctx).RemoveJobs(ctx, constraint, reason); err != nil {
		s.logger.Warn(logging.DestinationHTTP, "removing an app job failed",
			"cluster", cluster, "error", err)
	}
}

// lookupApp finds one of the caller's apps by id, and returns the
// context to act on it with: unchanged with one schedd, routed to the
// app's AP in multi-AP mode.
func (s *Handler) lookupApp(ctx context.Context, owner, id string) (AppSummary, context.Context, error) {
	if s.multi != nil {
		return s.multiFindApp(ctx, owner, id)
	}
	sum, err := s.findApp(ctx, owner, id)
	if err != nil {
		return AppSummary{}, nil, err
	}
	return sum, ctx, nil
}

// writeAppLookupError answers a failed lookupApp.
func (s *Handler) writeAppLookupError(w http.ResponseWriter, err error) {
	if errors.Is(err, errNoSuchApp) {
		s.writeError(w, http.StatusNotFound, "no such app")
		return
	}
	var me *multiap.Error
	if errors.As(err, &me) {
		s.multiAPError(w, err)
		return
	}
	// The schedd could not be asked.
	s.writeError(w, http.StatusBadGateway, err.Error())
}

// appSummary is appSummaryFromAd for a job on schedd: in multi-AP mode
// the id, job id and URL name that AP.
func (s *Handler) appSummary(ad *classad.ClassAd, owner, schedd string) (AppSummary, bool) {
	sum, ok := appSummaryFromAd(ad, owner)
	if !ok || s.multi == nil || schedd == "" {
		return sum, ok
	}
	cluster, _ := ad.EvaluateAttrInt("ClusterId")
	proc, _ := ad.EvaluateAttrInt("ProcId")
	full := s.multi.codec.Format(jobid.ID{Schedd: schedd, Cluster: cluster, Proc: proc})
	sum.ID = s.appIDText(sum.ID, schedd)
	sum.JobID = full
	sum.Schedd = schedd
	if sum.URL != "" {
		sum.URL = appURL(sum, full)
	}
	return sum, true
}

// appURL is where a browser opens a running app whose job id, in text
// form, is jobID. A desktop from a VM image is opened on the RFB
// bridge; anything else on its socket through the job proxy.
func appURL(sum AppSummary, jobID string) string {
	if sum.ImageType == appImageVM {
		return rfbBridgePath(jobID, sum.vnc.socket)
	}
	k := appKindFor(sum.Type)
	if k == nil {
		k = codeServerApp
	}
	return k.proxyPath(jobID)
}

// findApp locates one of the caller's apps by id.
//
// Asks the schedd for that one job rather than for all of them: an app
// belonging to somebody with a busy queue would otherwise fall off the
// end of the limit and read as "no such app".
//
// A query that fails is that error, never errNoSuchApp: a schedd that
// could not be asked, during a restart say, has not said the app is
// gone, and a client told 404 stops watching a session that is fine.
func (s *Handler) findApp(ctx context.Context, owner, id string) (AppSummary, error) {
	ads, err := s.queryAppAdsWithConstraint(ctx, owner, appBatchConstraint(id))
	if err != nil {
		return AppSummary{}, err
	}
	for _, ad := range ads {
		if sum, ok := appSummaryFromAd(ad, owner); ok && sum.ID == id {
			return sum, nil
		}
	}
	return AppSummary{}, errNoSuchApp
}

// appSummaryFromAd turns a job ad into an AppSummary, reporting false
// for a job that is not one of ours.
func appSummaryFromAd(ad *classad.ClassAd, owner string) (AppSummary, bool) {
	kind, id, ok := appKindOfAd(ad)
	if !ok {
		return AppSummary{}, false
	}
	cluster, _ := ad.EvaluateAttrInt("ClusterId")
	proc, _ := ad.EvaluateAttrInt("ProcId")
	status, _ := ad.EvaluateAttrInt("JobStatus")
	qdate, _ := ad.EvaluateAttrInt("QDate")

	sum := AppSummary{
		ID:          id,
		Type:        kind.typ,
		JobID:       fmt.Sprintf("%d.%d", cluster, proc),
		Owner:       owner,
		Submitted:   qdate,
		DisplayName: displayname.FromAd(ad),
	}
	if kind == desktopApp {
		sum.ImageType = appImageContainer
		if universe, _ := ad.EvaluateAttrInt("JobUniverse"); universe == jobvnc.VMUniverse {
			sum.ImageType = appImageVM
			target, _, _ := jobVNCTargetFromAd(ad)
			if target.socket == "" {
				target.socket = jobvnc.VMSocketName
			}
			sum.vnc = target
		}
	}

	switch status {
	case 1:
		sum.State = appStateWaiting
		sum.Detail = "waiting for a slot"
	case 2:
		sum.State = appStateRunning
		sum.URL = appURL(sum, fmt.Sprintf("%d.%d", cluster, proc))
	case 5:
		// Every app is submitted held on SpoolingInput until its
		// launcher is spooled: that is still submitting, not a hold
		// anybody needs to read about -- unless it has gone on so long
		// that the files are not coming.
		if code, _ := ad.EvaluateAttrInt("HoldReasonCode"); code == holdReasonCodeSpoolingInput {
			if spoolHoldIsRecent(ad, time.Now()) {
				sum.State = appStateWaiting
				sum.Detail = appDetailSpooling
			} else {
				sum.State = appStateHeld
				sum.Detail = appDetailSpoolStuck
			}
			break
		}
		sum.State = appStateHeld
		if reason, ok := ad.EvaluateAttrString("HoldReason"); ok {
			sum.Detail = reason
		} else {
			sum.Detail = "held"
		}
	default:
		sum.State = appStateEnded
	}
	return sum, true
}

// appProxyPath is where a browser opens a code-server app; each type's
// own is appKind.proxyPath.
//
// The trailing slash is not decoration: the app is served by stripping
// this prefix and emits relative URLs, so without it every asset
// resolves one path component too high. The proxy redirects to this
// form; handing it out already correct saves the round trip.
func appProxyPath(cluster, proc int) string {
	return codeServerApp.proxyPath(fmt.Sprintf("%d.%d", cluster, proc))
}
