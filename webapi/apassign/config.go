package apassign

import (
	"fmt"
	"strings"
	"time"
)

// Backend names, as HTTP_API_AP_ASSIGNMENT lists them.
const (
	BackendStatic  = "static"
	BackendMapfile = "mapfile"
	BackendREST    = "rest"
)

// Config is the HTTP_API_AP_ASSIGNMENT* configuration.
type Config struct {
	// Backends is HTTP_API_AP_ASSIGNMENT, in order. Empty means static.
	Backends []string
	// Default is HTTP_API_AP_ASSIGNMENT_DEFAULT.
	Default string
	// Static is the schedd the static backend assigns. In multi-AP mode
	// it is Default.
	Static string
	// Mapfile is HTTP_API_AP_ASSIGNMENT_MAPFILE.
	Mapfile string
	// RESTURL and RESTTokenFile are HTTP_API_AP_ASSIGNMENT_REST_URL and
	// _REST_TOKEN_FILE.
	RESTURL       string
	RESTTokenFile string
	// REST tunes the rest backend (tests).
	REST RESTOptions
	// Stale is HTTP_API_AP_ASSIGNMENT_STALE_SECONDS; zero means
	// DefaultStale.
	Stale time.Duration
}

// ParseBackends validates the names in an HTTP_API_AP_ASSIGNMENT value,
// case-insensitive. An unknown name is an error, so a typo refuses to
// start the server instead of dropping a backend.
//
// It takes the list already split, rather than splitting a raw string
// itself. The setting is a list knob, so config.ParseList has done the
// separating -- by comma or by any whitespace, the way every other
// condor list is read, and it accepts a JSON array besides. Splitting
// here as well was a second copy of that rule, and not an identical
// one: it enumerated ',', ' ' and '\t' where strings.Fields also
// splits on a newline and a carriage return. I could not reach that
// difference from a config file, since the lexer joins a continuation
// without leaving a newline in the value -- so it was a duplicate
// rule rather than a live bug, which is reason enough to have one
// copy and not two.
func ParseBackends(names []string) ([]string, error) {
	var out []string
	for _, f := range names {
		name := strings.ToLower(strings.TrimSpace(f))
		switch name {
		case BackendStatic, BackendMapfile, BackendREST:
			out = append(out, name)
		default:
			return nil, fmt.Errorf("HTTP_API_AP_ASSIGNMENT: unknown backend %q (known: %s, %s, %s)",
				f, BackendStatic, BackendMapfile, BackendREST)
		}
	}
	return out, nil
}

// Build assembles the chain cfg describes. opts supplies validation,
// logging and the clock; its Default and Stale are taken from cfg.
func Build(cfg Config, opts Options) (*Chain, error) {
	names := cfg.Backends
	if len(names) == 0 {
		names = []string{BackendStatic}
	}
	var backends []Backend
	for _, name := range names {
		switch strings.ToLower(name) {
		case BackendStatic:
			backends = append(backends, Backend{Name: BackendStatic, Assigner: &Static{Schedd: cfg.Static}, DefaultTTL: fallbackTTL})
		case BackendMapfile:
			m, err := NewMapfile(cfg.Mapfile, opts.Logger)
			if err != nil {
				return nil, err
			}
			backends = append(backends, Backend{Name: BackendMapfile, Assigner: m, DefaultTTL: DefaultMapfileTTL})
		case BackendREST:
			r, err := NewREST(cfg.RESTURL, cfg.RESTTokenFile, cfg.REST)
			if err != nil {
				return nil, err
			}
			backends = append(backends, Backend{Name: BackendREST, Assigner: r, DefaultTTL: DefaultRESTTTL})
		default:
			return nil, fmt.Errorf("HTTP_API_AP_ASSIGNMENT: unknown backend %q", name)
		}
	}
	opts.Default = cfg.Default
	opts.Stale = cfg.Stale
	return NewChain(backends, opts)
}
