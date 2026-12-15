package httpserver

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/appjob"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/siteapps"
)

// Interactive session profiles: a named launch of one interactive
// application -- its image and resources, and who may use it -- set in
// the configuration:
//
//	HTTP_API_INTERACTIVE_PROFILES = qgis, jupyter_gpu
//	HTTP_API_INTERACTIVE_PROFILE_QGIS_TYPE  = vscode
//	HTTP_API_INTERACTIVE_PROFILE_QGIS_LABEL = QGIS desktop
//	...
//
// GET /api/v1/interactive/profiles lists the ones the caller may use. A
// launch request names one with "profile"; the server then takes the
// image and resources from the profile, not from the request, and adds
// its EXTRA_SUBMIT. Both the group restriction and EXTRA_SUBMIT are
// enforced here, because a client that copied the values would get
// neither.

// InteractiveProfile is one profile as GET /api/v1/interactive/profiles
// reports it. A resource the profile does not set is omitted.
type InteractiveProfile struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Image       string `json:"image,omitempty"`
	Cpus        *int   `json:"cpus,omitempty"`
	MemoryMB    *int   `json:"memory_mb,omitempty"`
	DiskMB      *int   `json:"disk_mb,omitempty"`
	Gpus        *int   `json:"gpus,omitempty"`

	// app is Type as the interactive-app registry names it.
	app interactiveApp
	// groups may use the profile; nil is everyone who may use app.
	groups []string
	// extraSubmit is added after HTTP_API_INTERACTIVE_EXTRA_SUBMIT.
	extraSubmit string
}

// InteractiveProfilesResponse is the body of GET /api/v1/interactive/profiles.
type InteractiveProfilesResponse struct {
	Profiles []InteractiveProfile `json:"profiles"`
}

// interactiveProfileSet is every profile the configuration defines
// validly, in configuration order.
type interactiveProfileSet struct {
	list []*InteractiveProfile
	byID map[string]*InteractiveProfile
}

// profileFields points at the fields of one launch request a profile
// sets. A nil pointer is a field that request does not take, which is
// what decides whether a profile of that application may set it.
type profileFields struct {
	image                        *string
	cpus, memoryMB, diskMB, gpus *int
	// alsoSet names the request's other resource fields that are set:
	// no profile sets them, and a launch with a profile may not either.
	alsoSet []string
	// submitLines is the request's own submit commands, which a launch
	// with a profile may not have: the profile decides the submit file.
	submitLines *string
}

// gpuDetailsSet names the GPU constraint fields a request sets.
func gpuDetailsSet(capability string, memory int, runtime, cuda, require string) []string {
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"gpus_minimum_capability", strings.TrimSpace(capability) != ""},
		{"gpus_minimum_memory", memory != 0},
		{"gpus_minimum_runtime", strings.TrimSpace(runtime) != ""},
		{"cuda_version", strings.TrimSpace(cuda) != ""},
		{"require_gpus", strings.TrimSpace(require) != ""},
	} {
		if f.set {
			out = append(out, f.name)
		}
	}
	return out
}

// profileRequest is a launch request a profile can be applied to.
type profileRequest interface {
	profileFields() profileFields
	applyDefaults()
	validate() error
}

func (req *JupyterCreateRequest) profileFields() profileFields {
	return profileFields{image: &req.Image, cpus: &req.Cpus, memoryMB: &req.MemoryMB, diskMB: &req.DiskMB, gpus: &req.Gpus,
		alsoSet:     gpuDetailsSet(req.GpusMinimumCapability, req.GpusMinimumMemory, req.GpusMinimumRuntime, req.CudaVersion, req.RequireGpus),
		submitLines: &req.SubmitLines}
}

func (r *AppCreateRequest) profileFields() profileFields {
	return profileFields{image: &r.Image, cpus: &r.Cpus, memoryMB: &r.MemoryMB, diskMB: &r.DiskMB, submitLines: &r.SubmitLines}
}

func (req *InteractiveCreateTerminalRequest) profileFields() profileFields {
	return profileFields{cpus: &req.Cpus, memoryMB: &req.MemoryMB, diskMB: &req.DiskMB, gpus: &req.Gpus,
		alsoSet:     gpuDetailsSet(req.GpusMinimumCapability, req.GpusMinimumMemory, req.GpusMinimumRuntime, req.CudaVersion, req.RequireGpus),
		submitLines: &req.SubmitLines}
}

// profileLaunch is how one application's launch reads a profile.
type profileLaunch struct {
	// request is an empty launch request of this application, which
	// says what it takes and validates what a profile puts in it.
	request func() profileRequest
	// imageRef renders an image as this application's launch does;
	// nil for one that takes no image.
	imageRef func(string) string
}

// profileLaunches is every application a profile can name. Each entry
// in interactiveAppParam needs one; TestEveryInteractiveAppTakesProfiles
// says so when an application is added without it.
var profileLaunches = map[interactiveApp]profileLaunch{
	appJupyter: {
		request:  func() profileRequest { return &JupyterCreateRequest{} },
		imageRef: jupyterContainerImageRef,
	},
	appVSCode: {
		request:  func() profileRequest { return &AppCreateRequest{Type: AppTypeCodeServer} },
		imageRef: appjob.ContainerImageRef,
	},
	appDesktop: {
		request:  func() profileRequest { return &AppCreateRequest{Type: AppTypeDesktop} },
		imageRef: appjob.ContainerImageRef,
	},
	appTerminal: {
		request: func() profileRequest { return &InteractiveCreateTerminalRequest{} },
	},
}

// profileEndpoint is the request that launches each application's
// profiles, for a refusal that sent one to the wrong place.
var profileEndpoint = map[interactiveApp]string{
	appJupyter:  "POST /api/v1/jupyter/instances",
	appVSCode:   `POST /api/v1/apps (type "code-server", or none)`,
	appDesktop:  `POST /api/v1/apps (type "desktop", or none)`,
	appTerminal: "POST /api/v1/interactive/terminal",
}

// appsEndpointTypes is the POST /api/v1/apps type that starts each
// application served there.
var appsEndpointTypes = map[interactiveApp]string{
	appVSCode:  AppTypeCodeServer,
	appDesktop: AppTypeDesktop,
}

// appsEndpointApp is the application a POST /api/v1/apps type starts.
func appsEndpointApp(typ string) (interactiveApp, bool) {
	for app, t := range appsEndpointTypes {
		if t == typ {
			return app, true
		}
	}
	return "", false
}

// profileIDPattern is what a profile's id may be: the name in
// HTTP_API_INTERACTIVE_PROFILES, lower-cased.
var profileIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// profileError is a profile left out, and the setting responsible.
type profileError struct {
	profile string
	param   string
	msg     string
}

func (e profileError) Error() string { return e.param + ": " + e.msg }

// profileValue is a setting's value, trimmed, and whether it is set. A
// value that expands to nothing is unset, as it is for every knob.
func profileValue(params *config.Config, k config.Knob) (string, bool) {
	if params == nil {
		return "", false
	}
	v, ok := params.Get(k.Name())
	v = strings.TrimSpace(v)
	return v, ok && v != ""
}

// profileChecks is what loading a profile checks it against besides its
// own settings, so that a profile every launch would refuse is refused
// once, at load.
type profileChecks struct {
	// extraSubmit is asked about each profile's EXTRA_SUBMIT, so a block
	// that would break the session's submit file is refused here.
	extraSubmit func(string) error
	// desktopImage is HTTP_API_DESKTOP_IMAGE: a desktop profile with no
	// IMAGE runs it, and with neither has nothing to run.
	desktopImage string
}

// loadInteractiveProfiles reads HTTP_API_INTERACTIVE_PROFILES and each
// profile's settings. A profile whose settings are not valid is left out
// and reported in errs; the others load.
func loadInteractiveProfiles(params *config.Config, checks profileChecks) (*interactiveProfileSet, []profileError) {
	set := &interactiveProfileSet{byID: map[string]*InteractiveProfile{}}
	if params == nil {
		return set, nil
	}
	listParam := knobs.InteractiveProfileInstances.Name()
	var errs []profileError
	var ids []string
	seen := map[string]bool{}
	for _, name := range knobs.InteractiveProfileInstances.Get(params) {
		id := strings.ToLower(strings.TrimSpace(name))
		if !profileIDPattern.MatchString(id) {
			errs = append(errs, profileError{name, listParam,
				fmt.Sprintf("%q is not a profile name: use 1 to 64 letters, digits, '-' or '_', starting with a letter or digit", name)})
			continue
		}
		if seen[id] {
			errs = append(errs, profileError{id, listParam, fmt.Sprintf("%q is listed more than once; the first is used", name)})
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	// "my-gis" and "my_gis" are two profiles and one set of parameters.
	// Neither is loaded: either would be loaded with settings that may
	// have been written for the other.
	collided := map[string]bool{}
	for macro, group := range config.InstanceCollisions(ids) {
		for _, id := range group {
			collided[id] = true
			errs = append(errs, profileError{id, listParam,
				fmt.Sprintf("profiles %s share the parameters HTTP_API_INTERACTIVE_PROFILE_%s_*; neither is offered",
					strings.Join(group, " and "), macro)})
		}
	}
	for _, id := range ids {
		if collided[id] {
			continue
		}
		p, err := readInteractiveProfile(params, id, checks)
		if err != nil {
			errs = append(errs, *err)
			continue
		}
		set.list = append(set.list, p)
		set.byID[id] = p
	}
	return set, errs
}

// readInteractiveProfile reads and checks one profile's settings.
func readInteractiveProfile(params *config.Config, id string, checks profileChecks) (*InteractiveProfile, *profileError) {
	k := knobs.InteractiveProfile(id)
	fail := func(knob config.Knob, format string, args ...any) (*InteractiveProfile, *profileError) {
		return nil, &profileError{id, knob.Name(), fmt.Sprintf(format, args...)}
	}

	typ, ok := profileValue(params, k.Type().Knob)
	if !ok {
		return fail(k.Type().Knob, "required: the interactive application the profile starts")
	}
	app := interactiveApp(strings.ToLower(typ))
	launch, known := profileLaunches[app]
	if _, registered := interactiveAppParam[app]; !registered || !known {
		return fail(k.Type().Knob, "%q is not an interactive application this server offers profiles for (%s)",
			typ, strings.Join(profileAppNames(), ", "))
	}
	p := &InteractiveProfile{ID: id, Type: string(app), app: app}
	takes := launch.request().profileFields()

	if p.Label, ok = profileValue(params, k.Label().Knob); !ok {
		return fail(k.Label().Knob, "required: what the launch page calls the profile")
	}
	p.Description, _ = profileValue(params, k.Description().Knob)

	if img, set := profileValue(params, k.Image().Knob); set {
		var msg string
		if p.Image, msg = profileImage(app, launch, takes, img); msg != "" {
			return fail(k.Image().Knob, "%s", msg)
		}
	}

	count := func(knob config.Knob, taken *int, least int, noun string) (*int, *profileError) {
		raw, set := profileValue(params, knob)
		if !set {
			return nil, nil
		}
		if taken == nil {
			return nil, &profileError{id, knob.Name(), fmt.Sprintf("a %s session takes no %s", app, noun)}
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < least {
			return nil, &profileError{id, knob.Name(), fmt.Sprintf("%q is not a whole number of at least %d", raw, least)}
		}
		return &n, nil
	}
	size := func(knob config.Knob, taken *int, noun string) (*int, *profileError) {
		raw, set := profileValue(params, knob)
		if !set {
			return nil, nil
		}
		if taken == nil {
			return nil, &profileError{id, knob.Name(), fmt.Sprintf("a %s session takes no %s", app, noun)}
		}
		mb, ok := htcondor.ParseSizeMiB(raw)
		if !ok || mb <= 0 || mb > math.MaxInt32 {
			return nil, &profileError{id, knob.Name(), fmt.Sprintf("%q is not a size: a number of MB, or one with a K, M, G or T unit", raw)}
		}
		n := int(mb)
		return &n, nil
	}
	var perr *profileError
	if p.Cpus, perr = count(k.CPUs().Knob, takes.cpus, 1, "CPU request"); perr != nil {
		return nil, perr
	}
	if p.Gpus, perr = count(k.Gpus().Knob, takes.gpus, 0, "GPUs"); perr != nil {
		return nil, perr
	}
	if p.MemoryMB, perr = size(k.Memory().Knob, takes.memoryMB, "memory request"); perr != nil {
		return nil, perr
	}
	if p.DiskMB, perr = size(k.Disk().Knob, takes.diskMB, "disk request"); perr != nil {
		return nil, perr
	}

	if raw, set := profileValue(params, k.Groups().Knob); set {
		if p.groups = siteapps.ParseGroupList(raw); len(p.groups) == 0 {
			return fail(k.Groups().Knob, "names no group; leave it unset to offer the profile to everyone, or set it to *")
		}
	}

	if extra, set := profileValue(params, k.ExtraSubmit().Knob); set {
		if checks.extraSubmit != nil {
			if err := checks.extraSubmit(extra); err != nil {
				return fail(k.ExtraSubmit().Knob, "%v", err)
			}
		}
		p.extraSubmit = extra
	}

	// The launch's own checks, over what the profile would put in a
	// request: a profile its application would refuse at every launch
	// is better refused once, here.
	req := launch.request()
	if err := p.fill(req.profileFields()); err != nil {
		return fail(knobs.InteractiveProfileInstances.Knob, "%v", err)
	}
	req.applyDefaults()
	if err := req.validate(); err != nil {
		return nil, &profileError{id, "HTTP_API_INTERACTIVE_PROFILE_" + config.InstanceID(id) + "_*", err.Error()}
	}
	if app == appDesktop && p.Image == "" && checks.desktopImage == "" {
		return fail(k.Image().Knob, "required: a desktop needs an image, and %s is not set", knobs.DesktopImage.Name())
	}
	return p, nil
}

// profileImage renders a profile's IMAGE as its launch would, or says
// why it cannot be used.
func profileImage(app interactiveApp, launch profileLaunch, takes profileFields, img string) (string, string) {
	if takes.image == nil || launch.imageRef == nil {
		return "", fmt.Sprintf("a %s session takes no image", app)
	}
	// The image is written into the submit file as one line, as every
	// app's is (appjob.ErrBadImage).
	if appjob.HasWhitespace(img) || strings.Contains(img, `"`) {
		return "", fmt.Sprintf("%q contains whitespace or a quote", img)
	}
	return launch.imageRef(img), ""
}

// profileAppNames lists the applications a profile can name, for an
// error message.
func profileAppNames() []string {
	var out []string
	for app := range interactiveAppParam {
		if _, ok := profileLaunches[app]; ok {
			out = append(out, string(app))
		}
	}
	slices.Sort(out)
	return out
}

// fill writes the profile's settings into a launch request. It refuses,
// naming them, the image and resource fields the request sets: the
// profile decides those, and where it leaves one unset the server's
// default does, not the caller. It refuses submit lines too: a profile
// is the whole launch, and a launch to customise is one without a
// profile.
func (p *InteractiveProfile) fill(f profileFields) error {
	var set []string
	// Any image at all, blank included: it is not the request's to set.
	if f.image != nil && *f.image != "" {
		set = append(set, "image")
	}
	for _, c := range []struct {
		name string
		to   *int
	}{
		{"cpus", f.cpus},
		{"memory_mb", f.memoryMB},
		{"disk_mb", f.diskMB},
		{"gpus", f.gpus},
	} {
		if c.to != nil && *c.to != 0 {
			set = append(set, c.name)
		}
	}
	set = append(set, f.alsoSet...)
	if len(set) > 0 {
		return fmt.Errorf("profile %q decides the image and resources; leave %s out of the request",
			p.ID, strings.Join(set, ", "))
	}
	if f.submitLines != nil && strings.TrimSpace(*f.submitLines) != "" {
		return fmt.Errorf("profile %q decides the submit file; leave submit_lines out", p.ID)
	}
	if p.Image != "" && f.image != nil {
		*f.image = p.Image
	}
	for _, c := range []struct {
		from *int
		to   *int
	}{{p.Cpus, f.cpus}, {p.MemoryMB, f.memoryMB}, {p.DiskMB, f.diskMB}, {p.Gpus, f.gpus}} {
		if c.from != nil && c.to != nil {
			*c.to = *c.from
		}
	}
	return nil
}

// allows reports whether a caller in groups may use the profile.
// answered is whether the caller's groups could be read at all.
func (p *InteractiveProfile) allows(groups []string, answered bool) bool {
	return p.groups == nil || everyoneOrMember(p.groups, groups, answered)
}

// SetInteractiveProfiles installs the profiles read from a freshly
// loaded configuration.
//
// Called at startup and on EVERY reconfigure, like SetConnectorConfig:
// a profile is a parameter per setting, and adding one adds names a
// diff of the old ones cannot see.
func (h *Handler) SetInteractiveProfiles(params *config.Config) {
	set, errs := loadInteractiveProfiles(params, profileChecks{
		extraSubmit:  h.checkProfileExtraSubmit,
		desktopImage: h.desktopImage,
	})
	for _, e := range errs {
		if h.logger != nil {
			h.logger.Error(logging.DestinationHTTP,
				"Leaving out an interactive profile whose settings are not valid",
				"profile", e.profile, "parameter", e.param, "error", e.msg)
		}
	}
	if h.logger != nil && len(set.list) > 0 {
		ids := make([]string, 0, len(set.list))
		for _, p := range set.list {
			ids = append(ids, p.ID)
		}
		h.logger.Info(logging.DestinationHTTP, "Interactive profiles offered",
			"profiles", strings.Join(ids, " "))
	}
	h.interactiveProfiles.Store(set)
}

// checkProfileExtraSubmit refuses a profile's EXTRA_SUBMIT that breaks
// the session's submit file: one the site submit policy refuses
// (HTTP_API_SUBMIT_FILE_OVERRIDES), one that does not parse, or one
// that discards HTTP_API_INTERACTIVE_REQUIREMENTS, which the server-wide
// block is refused at startup for (verifyInteractiveRequirementsSurvive).
func (h *Handler) checkProfileExtraSubmit(extra string) error {
	combined := h.profileExtraSubmit(extra)
	if h.interactiveRequirements != "" {
		return verifyInteractiveRequirementsSurvive(combined, h.submitPolicy)
	}
	src := buildInteractiveTerminalSubmitFile(interactive.SubmitArgs{
		InstanceID:       "probe",
		BatchName:        "probe",
		Cpus:             1,
		MemoryMB:         1024,
		DiskMB:           1024,
		ExtraSubmitLines: combined,
	})
	// As every launch is: the site policy first, which refuses a file
	// that sets an attribute it controls.
	src, err := h.submitPolicy.Apply(src)
	if err != nil {
		return fmt.Errorf("the session's submit file conflicts with HTTP_API_SUBMIT_FILE_OVERRIDES: %w", err)
	}
	if _, err := htcondor.ParseSubmitFile(strings.NewReader(src)); err != nil {
		return fmt.Errorf("the session's submit file does not parse with it: %w", err)
	}
	return nil
}

// profileExtraSubmit is the extra submit block a session gets:
// HTTP_API_INTERACTIVE_EXTRA_SUBMIT, then its profile's.
func (h *Handler) profileExtraSubmit(profileExtra string) string {
	if strings.TrimSpace(profileExtra) == "" {
		return h.interactiveExtraSubmit
	}
	if strings.TrimSpace(h.interactiveExtraSubmit) == "" {
		return profileExtra
	}
	return strings.TrimRight(h.interactiveExtraSubmit, "\n") + "\n" + profileExtra
}

// launchExtraSubmit is the extra submit block for a launch with profile
// p, which may be nil.
func (h *Handler) launchExtraSubmit(p *InteractiveProfile) string {
	if p == nil {
		return h.interactiveExtraSubmit
	}
	return h.profileExtraSubmit(p.extraSubmit)
}

// visibleProfiles are the profiles a caller may use, in configuration
// order: their application offered and, where the profile names groups,
// the caller in one. The caller's groups are read only when a profile
// names some.
func (h *Handler) visibleProfiles(ctx context.Context, r *http.Request, actor string) []*InteractiveProfile {
	set := h.interactiveProfiles.Load()
	if set == nil {
		return nil
	}
	var groups []string
	var answered, asked bool
	var out []*InteractiveProfile
	for _, p := range set.list {
		if !h.interactive.enabled(p.app) {
			continue
		}
		if p.groups != nil && !asked {
			groups, answered = h.requestGroups(ctx, r, actor)
			asked = true
		}
		if p.allows(groups, answered) {
			out = append(out, p)
		}
	}
	return out
}

// findProfile is the profile id names, if the caller may use it.
func (h *Handler) findProfile(ctx context.Context, r *http.Request, actor, id string) *InteractiveProfile {
	set := h.interactiveProfiles.Load()
	if set == nil {
		return nil
	}
	p, ok := set.byID[strings.ToLower(strings.TrimSpace(id))]
	if !ok || !h.interactive.enabled(p.app) {
		return nil
	}
	if p.groups != nil {
		groups, answered := h.requestGroups(ctx, r, actor)
		if !p.allows(groups, answered) {
			return nil
		}
	}
	return p
}

// applyProfile writes profile p, which a launch of app named as id, into
// the launch request. False means the refusal has been written.
//
// A profile the caller may not use is refused exactly as one that does
// not exist, so the answer says nothing about profiles offered to other
// groups.
func (h *Handler) applyProfile(w http.ResponseWriter, p *InteractiveProfile, id string, app interactiveApp, f profileFields) bool {
	if p == nil {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("no interactive profile %q is offered to you", id))
		return false
	}
	if p.app != app {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("profile %q is a %s profile, and this request starts %s; launch it with %s",
			p.ID, p.app, interactiveAppTitleOr(app), profileEndpoint[p.app]))
		return false
	}
	if err := p.fill(f); err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// launchProfile resolves the profile a launch of app names, if it names
// one, and writes it into the request. A nil profile with true is a
// request that names none.
func (h *Handler) launchProfile(ctx context.Context, w http.ResponseWriter, r *http.Request, actor string, app interactiveApp, id string, f profileFields) (*InteractiveProfile, bool) {
	if strings.TrimSpace(id) == "" {
		return nil, true
	}
	p := h.findProfile(ctx, r, actor, id)
	if !h.applyProfile(w, p, id, app, f) {
		return nil, false
	}
	return p, true
}

// appProfile resolves the profile a POST /api/v1/apps request names, if
// it names one, writes it into the request, and then applies the
// defaults decodeAppCreateRequest left for it. False means the refusal
// has been written.
//
// The request's type defaults to the profile's. A type the endpoint does
// not serve is left for validate to refuse by name.
func (h *Handler) appProfile(ctx context.Context, w http.ResponseWriter, r *http.Request, owner string, req *AppCreateRequest) (*InteractiveProfile, bool) {
	if strings.TrimSpace(req.Profile) == "" {
		return nil, true
	}
	profile := h.findProfile(ctx, r, owner, req.Profile)
	typ := strings.TrimSpace(req.Type)
	if typ == "" && profile != nil {
		typ = appsEndpointTypes[profile.app]
	}
	// A profile names its application as the registry does (vscode),
	// and a client may send that as the type too.
	if t, ok := appsEndpointTypes[interactiveApp(typ)]; ok {
		typ = t
	}
	req.Type = typ
	// No type at all is code-server, as applyDefaults decides.
	app, served := appVSCode, true
	if typ != "" {
		app, served = appsEndpointApp(typ)
	}
	if !served {
		profile = nil
	} else if !h.applyProfile(w, profile, req.Profile, app, req.profileFields()) {
		return nil, false
	}
	req.applyDefaults()
	return profile, true
}

func interactiveAppTitleOr(app interactiveApp) string {
	if t, ok := interactiveAppTitle[app]; ok {
		return t
	}
	return string(app) + " sessions"
}

// handleInteractiveProfiles serves GET /api/v1/interactive/profiles: the
// profiles the caller may use, in configuration order.
func (h *Handler) handleInteractiveProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, needsRedirect, err := h.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			h.redirectToLogin(w, r)
			return
		}
		h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		h.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return
	}
	visible := h.visibleProfiles(ctx, r, actor)
	resp := InteractiveProfilesResponse{Profiles: make([]InteractiveProfile, 0, len(visible))}
	for _, p := range visible {
		resp.Profiles = append(resp.Profiles, *p)
	}
	h.writeJSON(w, http.StatusOK, resp)
}
