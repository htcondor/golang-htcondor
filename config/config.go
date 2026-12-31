// Package config implements HTCondor configuration file parsing and management.
//
// The HTCondor configuration language supports:
// - Variable definitions with macro expansion
// - Include directives for importing other config files
// - Conditional evaluation (if/elif/else/endif)
// - Function macros ($ENV, $INT, $SUBSTR, etc.)
// - Subsystem-specific variables (e.g., MASTER.VARIABLE)
// - Comment and line continuation support
//
// Example usage:
//
//	cfg, err := config.New()
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	value, ok := cfg.Get("COLLECTOR_HOST")
//	if !ok {
//	    log.Fatal("COLLECTOR_HOST not defined")
//	}
package config

//go:generate go run ../param/generate.go

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// ConfigOptions contains configuration parameters for creating a Config
//
//nolint:revive // Name is consistent with HTCondor conventions
type ConfigOptions struct {
	// LocalName is the local name for this HTCondor instance (e.g., "manager", "worker")
	// This affects variable prefix resolution
	LocalName string

	// Subsystem is the HTCondor subsystem (e.g., "MASTER", "SCHEDD", "STARTD")
	// This affects subsystem-specific variable resolution (e.g., MASTER.VARIABLE)
	Subsystem string

	// HTCondorCompat restricts the parser to HTCondor's exact grammar,
	// disabling Go-only extensions so a config behaves the same here as under
	// condor_config. It gates the richer `if` conditions (HTCondor accepts
	// only a bare boolean or number, `defined X` and `version <op> x`; Go
	// also allows comparisons and && / ||) and the stripping of quotes
	// around an include path, and makes a line ending in '+', which HTCondor
	// reads past the end of, an ErrHTCondorUndefined error. The differential
	// config fuzzer sets it.
	HTCondorCompat bool

	// NoLocalAccess, when true, refuses everything configuration text
	// can name on the host doing the parsing: `include` and `include
	// command` directives (the latter runs a shell command), the
	// $ENV() macro function, and a LOCAL_CONFIG_DIR or LOCAL_CONFIG_FILE
	// when LoadFromEnvironment reaches the local chain, which would read
	// those files or run that command. Set it when parsing
	// configuration text that arrived from somewhere else — a submit
	// file posted to an API daemon, say — so a remote caller cannot
	// make the parse read the daemon's files or environment, or run
	// commands as the daemon's user.
	//
	// It applies to the whole Config, whatever the text came from: a
	// Config cannot hold both the host's own configuration chain, which
	// needs all of these, and untrusted text. Read each into a Config of
	// its own. The root file LoadFromEnvironment reads (ConfigFile or
	// $CONDOR_CONFIG) is named by the program, not by text, and is still
	// read. With FS, includes are refused and the local chain is read
	// from the FS.
	NoLocalAccess bool

	// NoInclude, when true, refuses `include` and `include command`
	// directives -- the half of NoLocalAccess that reads files and runs
	// commands -- while still letting $ENV() read the environment. The
	// differential config fuzzer uses it, with HTCondor's
	// CONFIG_OPT_NO_INCLUDE_FILE on the C++ side, so a fuzz input never
	// touches the host. It refuses includes from FS too. Unlike
	// NoLocalAccess it does not touch LOCAL_CONFIG_DIR or
	// LOCAL_CONFIG_FILE, which HTCondor's option does not either.
	NoInclude bool

	// SkipDefaults, when true, suppresses initBuiltins(): no param_info
	// defaults, no param overrides, no time constants (SECOND/MINUTE/...), and
	// no auto-detected macros (FULL_HOSTNAME, DETECTED_CPUS, TILDE, ...). The
	// resulting Config contains only what the parsed source defines. This
	// mirrors HTCondor reading a config file into a fresh MACRO_SET with a NULL
	// defaults table, which is what the differential config fuzzer compares
	// against; it is also useful for parsing standalone snippets whose meaning
	// must not depend on host state.
	SkipDefaults bool

	// TimeConstants, with SkipDefaults, still defines MINUTE and HOUR,
	// the two time constants in HTCondor's param table, so a standalone
	// snippet parsed without host state can write 8 * $(HOUR). They are
	// built-ins, as in the param table: AssignedNames does not list them,
	// IsDefault reports true for them until something sets them, and
	// Origin reports <Default>. HTCondor defines no SECOND, DAY or WEEK,
	// and neither does this.
	//
	// Without SkipDefaults this has no effect. Those Configs define
	// SECOND, DAY and WEEK as well, as this package always has, though
	// HTCondor does not; Origin reports them as <Default> too.
	TimeConstants bool

	// NoEnvOverrides, when true, leaves out the _CONDOR_<PARAM>
	// environment overrides: the configuration is the files' alone. A
	// long-running client that must reach the same daemons however it was
	// started -- from a user's shell, which may set _CONDOR_SCHEDD_NAME,
	// or from cron, which sets nothing -- sets it.
	NoEnvOverrides bool

	// ConfigFile, when non-empty, is the root configuration file to read in
	// place of $CONDOR_CONFIG and the default locations. The local
	// configuration chain it names is read as usual, _CONDOR_* environment
	// overrides still apply, and CONFIG_ROOT is its directory. It lets one
	// process hold the configurations of several pools without touching the
	// process environment.
	ConfigFile string

	// FS, when non-nil, is where every configuration file is read from:
	// ConfigFile, `include` and `include ifexist` (a glob pattern is
	// matched with fs.Glob), the LOCAL_CONFIG_DIR directories (listed
	// with fs.ReadDir, files in name order, LOCAL_CONFIG_DIR_EXCLUDE_REGEXP
	// applied as usual) and LOCAL_CONFIG_FILE. No configuration file is
	// read from the local disk. With no ConfigFile no root file is read,
	// since $CONDOR_CONFIG and the default locations name files on the
	// local disk, and CONFIG_ROOT is ConfigFile's directory in the FS, or
	// "." without one.
	//
	// Paths are FS paths, slash-separated. HTCondor opens an include path
	// as written, so a relative path is relative to the working directory
	// and not to the file that names it; here the FS root plays the
	// working directory's part. "./x" and "a//b" are cleaned. An absolute
	// path, a path with a ".." element and an empty path are errors, in an
	// `include ifexist` too. Files and Origin report the cleaned FS path,
	// and the circular-include guard keys on it.
	//
	// An FS also refuses the constructs NoLocalAccess refuses, except that
	// includes read from the FS: `include command` in every form, a
	// LOCAL_CONFIG_FILE entry ending in '|', and $ENV(). NoLocalAccess and
	// NoInclude keep their meaning alongside it: either refuses every
	// include directive, so with an FS only ConfigFile and the
	// LOCAL_CONFIG_DIR and LOCAL_CONFIG_FILE chain are read from it.
	//
	// What is not a configuration source still comes from the host: the
	// _CONDOR_ environment overrides, unless NoEnvOverrides, and, unless
	// SkipDefaults, the detected values -- host names, addresses,
	// /proc/cpuinfo, /proc/meminfo, /etc/os-release and the like.
	//
	// Symlinks behave as the FS has them behave: os.DirFS follows a
	// symlink out of its directory, and the FS of an os.Root (os.OpenRoot)
	// does not.
	FS fs.FS

	// MaxNestingDepth, when positive, is how deep includes and metaknobs
	// may nest, counted together as HTCondor counts them; the root text is
	// depth 0. Zero means HTCondor's CONFIG_MAX_NESTING_DEPTH, 20. A larger
	// value than 20 reads what HTCondor refuses.
	MaxNestingDepth int

	// MaxSourceBytes, when positive, is the most configuration text the
	// Config reads, summed over the root text, every file and command
	// output it includes, ReadSource text and the local configuration
	// chain. A file included by two others counts each time it is read.
	// Reading past it fails with ErrMaxSourceBytes. Zero means no limit.
	MaxSourceBytes int64
}

// ErrMaxSourceBytes is the error of reading more configuration text than
// ConfigOptions.MaxSourceBytes.
var ErrMaxSourceBytes = errors.New("config: more configuration text than MaxSourceBytes")

// Config represents an HTCondor configuration with key-value pairs
type Config struct {
	values map[string]string
	// folded maps an upper-cased key to the spelling actually stored in values,
	// so a lookup can match the way HTCondor does: case-insensitively.
	folded map[string]string
	// Track included files to prevent cycles
	includedFiles map[string]bool
	// includeDepth is the nesting depth of the text being read: 0 for the
	// root, one more for each include around it.
	includeDepth int
	// sourceBytes is the configuration text read so far, for MaxSourceBytes.
	sourceBytes int64
	// Configuration options
	options ConfigOptions
	// builtinDefaults is a snapshot of values as they stood once the
	// built-ins were in place (initDefaults, or NewSubmitMacroSet's fixed
	// entries) — HTCondor's compiled-in param defaults plus the
	// auto-detected macros, or with SkipDefaults only the time constants
	// TimeConstants asks for. Anything differing from it afterwards came
	// from the deployment: a config file, the environment, or Set. nil
	// when the Config was built with SkipDefaults and nothing else, in
	// which case "is this a default?" has no meaning and IsDefault
	// reports false.
	builtinDefaults map[string]string
	// assignedByText records every name an executed assignment statement
	// set, keyed upper-cased and holding the spelling the file used.
	//
	// Recorded in insertMacro, the one chokepoint both the statement
	// executor and the line reader pass through, and cleared again when
	// the built-ins are snapshotted -- so it means "a file or a caller
	// said this" rather than "a value of this name exists". The
	// param_info seeding goes to putValue directly and is never recorded
	// at all. That distinction is the whole point: a set that could not
	// tell a file's assignment from a compiled-in default would resurrect
	// the defaults that submit's assigned-name gate exists to suppress.
	//
	// It exists because an included file's assignments never appear as
	// statements to the caller: includeFile re-enters the LINE reader
	// (parseAndExecute -> parseMacros), not the statement executor, so
	// nothing above this layer ever sees them. See AssignedNames.
	assignedByText map[string]string
	// hosts answers the host-name lookups for HOSTNAME and FULL_HOSTNAME,
	// remembering canonical names for the life of this Config.
	hosts *memoHosts
	// knobErr is told about a declared setting whose value cannot be
	// read as its type; see SetKnobErrorHandler. nil discards those
	// reports, which is what a library embedding this wants.
	knobErr KnobErrorFunc
	// files and commands are the configuration files read and the
	// commands whose output was read, in the order first read. See
	// Files and Commands.
	// fileSeen and commandSeen hold the same entries, to keep each
	// listed once.
	files       []string
	commands    []string
	fileSeen    map[string]bool
	commandSeen map[string]bool
	// origins maps an upper-cased name to where its stored value was
	// set. A name with no entry holds one of HTCondor's defaults. See
	// Origin.
	origins map[string]Origin
	// frame is the source being read right now, nil between sources.
	frame *sourceFrame
}

// localHostSystem is the machine HOSTNAME and FULL_HOSTNAME are computed
// from; tests replace it.
var localHostSystem hostSystem = systemHosts{}

// New creates a new Config from the runtime environment
func New() (*Config, error) {
	return NewWithOptions(ConfigOptions{})
}

// NewEmpty creates a new empty Config without loading from environment
// This is useful for submit files where we want to parse explicitly
func NewEmpty() *Config {
	return NewEmptyWithOptions(ConfigOptions{})
}

// NewEmptyWithOptions is NewEmpty with parse options — notably
// NoLocalAccess, for parsing text that came from a remote caller.
func NewEmptyWithOptions(opts ConfigOptions) *Config {
	cfg := &Config{
		values:        make(map[string]string),
		includedFiles: make(map[string]bool),
		options:       opts,
	}

	// Initialize with built-in macros and param defaults
	cfg.initDefaults()

	return cfg
}

// submitScopeMacro is one entry of HTCondor's SubmitMacroDefaults table
// (src/condor_utils/submit_utils.cpp) whose value does not change from job
// to job. The live half -- Cluster, Process, Row, Day, SUBMIT_TIME and the
// rest -- is set per proc by the submit parser, which is the only thing
// that knows the job.
type submitScopeMacro struct {
	name  string
	value func() string
}

var submitScopeMacros = []submitScopeMacro{
	{"ARCH", func() string { return detectPlatform().Arch }},
	{"OPSYS", func() string { return detectPlatform().Opsys }},
	{"OPSYSANDVER", func() string { return detectPlatform().AndVer }},
	{"OPSYSMAJORVER", func() string { return positiveMacro(detectPlatform().MajorVer) }},
	{"OPSYSVER", func() string { return positiveMacro(detectPlatform().Ver) }},
	{"IsLinux", func() string { return boolMacro(runtime.GOOS == "linux") }},
	{"IsWindows", func() string { return boolMacro(isWindows()) }},
	{"SPOOL", spoolDefault},
}

// positiveMacro renders a detected version, or nothing when detection
// found none -- HTCondor defines no such macro rather than one reading 0.
func positiveMacro(v int) string {
	if v > 0 {
		return fmt.Sprintf("%d", v)
	}
	return ""
}

// boolMacro renders a submit-scope boolean the way HTCondor's macro table
// does, as "1" or "0" rather than Go's "true"/"false".
func boolMacro(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// spoolDefault expands HTCondor's built-in SPOOL default ($(LOCAL_DIR)/spool,
// itself $(TILDE)/spool) without the rest of the param table in scope.
func spoolDefault() string {
	tilde := getCondorUserHomeDir()
	local, ok := BuiltinDefault("LOCAL_DIR")
	if !ok {
		local = "$(TILDE)"
	}
	local = strings.ReplaceAll(local, "$(TILDE)", tilde)
	spool, ok := BuiltinDefault("SPOOL")
	if !ok {
		spool = "$(LOCAL_DIR)/spool"
	}
	return strings.ReplaceAll(spool, "$(LOCAL_DIR)", local)
}

// NewSubmitMacroSet returns the macro set a submit file is expanded against.
//
// A submit file is NOT expanded against the configuration. condor_submit
// resolves $(NAME) in the submit macro set and then in one fixed table of
// about thirty entries (SubmitMacroDefaults in submit_utils.cpp) -- never in
// param_info. So $(LOG), $(JAVA), $(RELEASE_DIR) and the ~950 other knob
// names expand to nothing there, and seeding them here made a submit file
// mean something different than it does under condor_submit.
//
// Only the entries that do not change from job to job are set here. The live
// ones -- Cluster, Process, Row, ItemIndex, Day, Month, Year, SUBMIT_TIME,
// Node and so on -- belong to whoever knows the job, and the submit parser
// sets them per proc.
func NewSubmitMacroSet(opts ConfigOptions) *Config {
	opts.SkipDefaults = true
	opts.TimeConstants = false
	cfg := NewEmptyWithOptions(opts)
	for _, m := range submitScopeMacros {
		if v := m.value(); v != "" {
			// putValue, not Set: these are HTCondor's defaults table, not
			// something the submit file assigned. Set would record them as
			// assigned and they would turn up in a late-materialization
			// digest, which carries only what the submission itself said.
			cfg.putValue(m.name, v)
		}
	}
	cfg.snapshotBuiltins()
	return cfg
}

// Options returns the options this Config was constructed with. It lets a caller reload
// (e.g. on condor_reconfig) while preserving subsystem and local-name prefix resolution —
// a bare config.New() reload would drop them and stop resolving <SUBSYS>.PARAM overrides.
func (c *Config) Options() ConfigOptions { return c.options }

// NewWithOptions creates a new Config with specified options.
func NewWithOptions(opts ConfigOptions) (*Config, error) {
	cfg := &Config{
		values:        make(map[string]string),
		folded:        make(map[string]string),
		includedFiles: make(map[string]bool),
		options:       opts,
	}

	// Initialize with built-in macros and param defaults
	cfg.initDefaults()

	// Load from environment
	return cfg, cfg.LoadFromEnvironment()
}

// NewFromReader creates a Config from an io.Reader using the parser
func NewFromReader(r io.Reader) (*Config, error) {
	return NewFromReaderWithOptions(r, ConfigOptions{})
}

// NewFromReaderWithOptions creates a Config from an io.Reader with specified options
func NewFromReaderWithOptions(r io.Reader, opts ConfigOptions) (*Config, error) {
	cfg := &Config{
		values:        make(map[string]string),
		includedFiles: make(map[string]bool),
		options:       opts,
	}

	// Initialize built-in macros and param defaults
	cfg.initDefaults()

	// Parse and execute using the new parser
	if err := cfg.readText(OriginText, "", r); err != nil {
		return nil, err
	}

	return cfg, nil
}

// putValue stores a value, recording the key's spelling so it can later be
// found case-insensitively.
//
// A knob redefined with different capitalization replaces the earlier spelling
// rather than sitting beside it: HTCondor treats the two as one parameter, and
// leaving both would make the winner depend on map iteration order.
func (c *Config) putValue(key, value string) {
	if c.folded == nil {
		c.folded = make(map[string]string, len(c.values))
	}
	upper := asciiUpper(key)
	if previous, ok := c.folded[upper]; ok && previous != key {
		delete(c.values, previous)
	}
	c.folded[upper] = key
	c.values[key] = value
}

// resolveKey returns the stored spelling of key, matching case-insensitively.
//
// HTCondor's configuration language does not distinguish case in parameter
// names, so neither can this: a daemon given "-local-name cache_a" has to find
// a CACHE_A.* definition, and a lookup of "pelican_port" has to find
// PELICAN_PORT.
func (c *Config) resolveKey(key string) (string, bool) {
	if _, ok := c.values[key]; ok {
		return key, true
	}
	if actual, ok := c.folded[asciiUpper(key)]; ok {
		return actual, true
	}
	return "", false
}

// lookupValue returns the value stored for a parameter, applying the
// subsystem/local-name scoping Get uses and matching the parameter name
// case-insensitively.
//
// Macro expansion used to index c.values directly. scopedLookupKey hands back
// the bare name unchanged when no scoped definition exists, and a raw map index
// on that name is case-sensitive -- so `$(cluster)` in a submit file expanded to
// the empty string while `$(Cluster)` expanded to the cluster id. HTCondor macro
// names do not distinguish case (condor_submit writes `$(cluster)` itself in the
// DAGMan submit file it generates), so neither can this.
func (c *Config) lookupValue(key string) (string, bool) {
	actual, ok := c.resolveKey(c.scopedLookupKey(key))
	if !ok {
		return "", false
	}
	return c.values[actual], true
}

// hasKey reports whether a parameter is defined, case-insensitively.
func (c *Config) hasKey(key string) bool {
	_, ok := c.resolveKey(key)
	return ok
}

// stripMacroRef is key without a $( ) around it: Get("$(LOG)") is
// Get("LOG").
func stripMacroRef(key string) string {
	if strings.HasPrefix(key, "$(") && strings.HasSuffix(key, ")") {
		return key[2 : len(key)-1]
	}
	return key
}

// Get retrieves a configuration value, honoring HTCondor's subsystem and
// local-name prefix precedence. For a Config created with a Subsystem and/or
// LocalName, a more specific definition overrides the bare parameter, most
// specific first:
//
//	<SUBSYS>.<LOCALNAME>.<KEY>   (e.g. COLLECTOR.HTCVIEW.CONDOR_VIEW_HOST)
//	<LOCALNAME>.<KEY>            (e.g. HTCVIEW.CONDOR_VIEW_HOST)
//	<SUBSYS>.<KEY>               (e.g. COLLECTOR.CONDOR_VIEW_HOST)
//	<KEY>                        (the bare parameter)
//
// This is what lets two daemons of the same subsystem run under one
// condor_master with distinct config -- e.g. the stock C++ condor_collector and
// an htc-collector view host (started with -local-name HTCVIEW) taking different
// COLLECTOR_LOG, COLLECTOR_ADDRESS_FILE, and CONDOR_VIEW_HOST values.
func (c *Config) Get(key string) (string, bool) {
	key = stripMacroRef(key)

	key = c.scopedLookupKey(key)

	actual, ok := c.resolveKey(key)
	if !ok {
		return "", false
	}
	val := c.values[actual]

	// Expand macros and function macros in the value. Expansion keeps
	// its state per call, so concurrent Gets are safe.
	expanded, err := c.expandMacro(val)
	if err != nil {
		return val, true // Return unexpanded on error
	}

	return expanded, true
}

// GetChecked is Get, but reports an expansion that fails -- a reference
// cycle (ErrMacroLoop) or a refused $ENV() -- instead of returning the raw
// value.
func (c *Config) GetChecked(key string) (string, bool, error) {
	actual, ok := c.resolveKey(c.scopedLookupKey(key))
	if !ok {
		return "", false, nil
	}
	expanded, err := c.expandMacro(c.values[actual])
	if err != nil {
		return "", true, err
	}
	return expanded, true, nil
}

// Expand expands every macro reference in value. A reference cycle is
// reported as ErrMacroLoop.
func (c *Config) Expand(value string) (string, error) {
	return c.expandMacro(value)
}

// scopedLookupKey returns the most specific map key that exists for the bare
// parameter name, applying the Config's subsystem/local-name prefixes in
// HTCondor precedence order (see Get). It leaves an already-qualified key (one
// containing '.') untouched so an explicit dotted lookup is not re-prefixed, and
// returns key unchanged when neither subsystem nor local name is set or no scoped
// definition exists.
func (c *Config) scopedLookupKey(key string) string {
	subsys, local := c.options.Subsystem, c.options.LocalName
	if (subsys == "" && local == "") || strings.ContainsRune(key, '.') {
		return key
	}
	// Most specific first; only override when a scoped definition actually exists.
	if subsys != "" && local != "" {
		if c.hasKey(subsys + "." + local + "." + key) {
			return subsys + "." + local + "." + key
		}
	}
	if local != "" {
		if c.hasKey(local + "." + key) {
			return local + "." + key
		}
	}
	if subsys != "" {
		if c.hasKey(subsys + "." + key) {
			return subsys + "." + key
		}
	}
	return key
}

// Set sets a configuration value, as a `key = value` line in a config file
// would: references to key itself ($(key), $(key:default)) are replaced by
// its previous value (empty when it had none), and the rest of the value is
// stored unexpanded.
func (c *Config) Set(key, value string) {
	if v, err := c.expandSelfMacro(value, key); err == nil {
		value = v
	}
	if err := c.insertMacro(key, value); err != nil {
		c.putValue(key, value)
		c.recordOrigin(key)
	}
}

// SetLive sets a value the way HTCondor binds a queue statement's loop
// variables (set_live_submit_variable): the text is stored exactly as given.
// Unlike Set, a reference to key inside value is not replaced by the previous
// value, so expanding key then fails with ErrMacroLoop.
func (c *Config) SetLive(key, value string) {
	c.recordAssigned(key)
	c.putValue(key, value)
	c.recordOrigin(key)
}

// Keys returns all configuration keys
func (c *Config) Keys() []string {
	keys := make([]string, 0, len(c.values))
	for k := range c.values {
		keys = append(keys, k)
	}
	return keys
}

// initBuiltins initializes built-in predefined macros
func (c *Config) initBuiltins() {
	// First, load defaults from param_info.in (unexpanded)
	// These act as the base defaults that can be overridden
	for _, pd := range paramDefaults {
		// Use Win32Default on Windows if available, otherwise use Default
		defaultVal := pd.Default
		if pd.Win32Default != "" && isWindows() {
			defaultVal = pd.Win32Default
		}
		// Set the value (unexpanded - will be expanded on Get())
		c.putValue(pd.Name, defaultVal)
	}

	// Apply hand-curated overrides from param_overrides.go. These
	// patch entries whose generated defaults have drifted from
	// HTCondor's actual built-in defaults — see param_overrides.go for
	// the rationale on each one. Applied AFTER paramDefaults so they
	// win, BEFORE any CONDOR_CONFIG file load so user values still win
	// over them.
	for _, po := range paramOverrides {
		c.putValue(po.Name, po.Default)
	}

	// Time constants (these override param defaults), with the three
	// HTCondor lacks.
	c.defineTimeConstants(true)

	// Everything else set here is computed from the host.
	defer c.enterSource(OriginDetected, "")()

	// Auto-detected values. HOSTNAME and FULL_HOSTNAME are computed as C++
	// HTCondor computes them (localHostnames), so UID_DOMAIN and
	// FILESYSTEM_DOMAIN, which default to $(FULL_HOSTNAME), and every config
	// gated on `"$(FULL_HOSTNAME)" == "host.example.org"` agree with the C++
	// daemons on the same machine. They are computed again once the
	// configuration is read (applyLocalHostname).
	c.hosts = &memoHosts{hostSystem: localHostSystem}
	short, fqdn := localHostnames(c.Get, c.hosts)
	c.Set("HOSTNAME", short)
	c.Set("FULL_HOSTNAME", fqdn)

	// IP address detection
	ipv4Addr, ipv6Addr, ipAddr := detectIPAddresses()
	if ipv4Addr != "" {
		c.Set("IPV4_ADDRESS", ipv4Addr)
	}
	if ipv6Addr != "" {
		c.Set("IPV6_ADDRESS", ipv6Addr)
	}
	if ipAddr != "" {
		c.Set("IP_ADDRESS", ipAddr)
		// Set IP_ADDRESS_IS_V6 based on whether IP_ADDRESS is IPv6
		isV6 := "false"
		if strings.Contains(ipAddr, ":") {
			isV6 = "true"
		}
		c.Set("IP_ADDRESS_IS_V6", isV6)
	}

	// User and directory information
	if tilde := getCondorUserHomeDir(); tilde != "" {
		c.Set("TILDE", tilde)
	}
	if username := getCurrentUsername(); username != "" {
		c.Set("USERNAME", username)
	}

	// Config root directory
	switch {
	case c.options.FS != nil && c.options.ConfigFile != "":
		c.Set("CONFIG_ROOT", path.Dir(c.options.ConfigFile))
	case c.options.FS != nil:
		c.Set("CONFIG_ROOT", ".")
	case c.options.ConfigFile != "":
		c.Set("CONFIG_ROOT", filepath.Dir(c.options.ConfigFile))
	default:
		c.Set("CONFIG_ROOT", getConfigRoot())
	}

	// CPU and memory detection (Priority 2)
	logicalCPUs, physicalCPUs := detectCPUs()
	c.Set("DETECTED_CPUS", fmt.Sprintf("%d", logicalCPUs))
	c.Set("DETECTED_CORES", fmt.Sprintf("%d", logicalCPUs)) // Alias for DETECTED_CPUS
	c.Set("DETECTED_PHYSICAL_CPUS", fmt.Sprintf("%d", physicalCPUs))

	memory := detectMemory()
	if memory > 0 {
		c.Set("DETECTED_MEMORY", fmt.Sprintf("%d", memory))
	}

	// The platform family, under the names real_config inserts them. These
	// were OPSYS_VER and OPSYS_AND_VER here, which HTCondor defines under no
	// name at all -- a config file asking for $(OPSYSANDVER) got nothing --
	// and the rest of the family was missing. See platform.go.
	plat := detectPlatform()
	c.Set("ARCH", plat.Arch)
	c.Set("OPSYS", plat.Opsys)
	setIfNotEmpty(c, "OPSYSLEGACY", plat.Legacy)
	setIfNotEmpty(c, "OPSYSNAME", plat.Name)
	setIfNotEmpty(c, "OPSYSSHORTNAME", plat.Short)
	setIfNotEmpty(c, "OPSYSLONGNAME", plat.Long)
	setIfNotEmpty(c, "OPSYSANDVER", plat.AndVer)
	if plat.Ver > 0 {
		c.Set("OPSYSVER", fmt.Sprintf("%d", plat.Ver))
	}
	if plat.MajorVer > 0 {
		c.Set("OPSYSMAJORVER", fmt.Sprintf("%d", plat.MajorVer))
	}

	// UNAME_* and UTSNAME_* are uname's own values, NOT HTCondor's renaming
	// of them: sysapi_uname_arch returns buf.machine untouched, so UNAME_ARCH
	// is "arm64" where ARCH is also "arm64" but "x86_64" where ARCH is
	// "X86_64". Uppercasing them, as this package used to, made UNAME_OPSYS
	// read DARWIN where HTCondor says Darwin.
	uts := unameValues()
	setIfNotEmpty(c, "UNAME_ARCH", uts.Machine)
	setIfNotEmpty(c, "UNAME_OPSYS", uts.Sysname)
	setIfNotEmpty(c, "UTSNAME_SYSNAME", uts.Sysname)
	setIfNotEmpty(c, "UTSNAME_NODENAME", uts.Nodename)
	setIfNotEmpty(c, "UTSNAME_RELEASE", uts.Release)
	setIfNotEmpty(c, "UTSNAME_VERSION", uts.Version)
	setIfNotEmpty(c, "UTSNAME_MACHINE", uts.Machine)

	// Process information
	c.Set("PID", fmt.Sprintf("%d", os.Getpid()))
	c.Set("PPID", fmt.Sprintf("%d", os.Getppid()))

	// CPU limit detection (uses DETECTED_CPUS set above)
	limit := getDetectedCPUsLimit(logicalCPUs)
	c.Set("DETECTED_CPUS_LIMIT", fmt.Sprintf("%d", limit))

	// Subsystem - use configured subsystem or default to TOOL
	if c.options.Subsystem != "" {
		c.Set("SUBSYSTEM", c.options.Subsystem)
	} else {
		c.Set("SUBSYSTEM", "TOOL")
	}

	// Local name if specified
	if c.options.LocalName != "" {
		c.Set("LOCAL_NAME", c.options.LocalName)
	}

	// Everything set above is a built-in. Snapshot it before any config
	// file, environment variable, or caller Set can land, so IsDefault can
	// later separate "HTCondor ships this" from "this site chose this".
	c.snapshotBuiltins()
	// The built-ins are not assignments anybody made. Clearing here is
	// what keeps insertMacro's record meaning "a file or a caller set
	// this", the same line snapshotBuiltins draws for IsDefault.
	c.assignedByText = nil
}

// recordAssigned notes that something outside the built-ins set this
// name, keeping the first spelling used. See assignedByText.
func (c *Config) recordAssigned(name string) {
	key := strings.ToUpper(strings.TrimSpace(name))
	if key == "" {
		return
	}
	if c.assignedByText == nil {
		c.assignedByText = make(map[string]string)
	}
	if _, seen := c.assignedByText[key]; !seen {
		c.assignedByText[key] = name
	}
}

// snapshotBuiltins records the current values as the built-in baseline.
// Called at the end of initBuiltins, which runs before the config file chain
// and LoadFromEnvironment.
func (c *Config) snapshotBuiltins() {
	c.builtinDefaults = make(map[string]string, len(c.values))
	for k, v := range c.values {
		c.builtinDefaults[k] = v
	}
}

// DefaultValue returns the built-in default for key — the value it held
// before any config file, environment variable, or Set touched it — and
// whether such a default exists.
//
// The value is returned unexpanded, exactly as stored, so that it can be
// compared like-for-like against the stored current value. Expanding either
// side would make a knob whose default is "$(SOMETHING)" look modified
// whenever SOMETHING is defined.
func (c *Config) DefaultValue(key string) (string, bool) {
	if c.builtinDefaults == nil {
		return "", false
	}
	if actual, ok := c.resolveKey(key); ok {
		if v, ok := c.builtinDefaults[actual]; ok {
			return v, true
		}
	}
	// The key may have been removed or re-spelled since; fall back to a
	// case-insensitive sweep of the snapshot.
	upper := strings.ToUpper(key)
	for k, v := range c.builtinDefaults {
		if strings.ToUpper(k) == upper {
			return v, true
		}
	}
	return "", false
}

// BuiltinDefault is HTCondor's built-in default for a knob -- the value
// a Config starts with before any file is read -- or false when HTCondor
// ships none. Like DefaultValue it is the raw, unexpanded string, and it
// needs no Config: it answers for an HTCondor configuration this process
// has not loaded, such as a remote daemon's.
func BuiltinDefault(name string) (string, bool) {
	for _, po := range paramOverrides {
		if strings.EqualFold(po.Name, name) {
			return po.Default, true
		}
	}
	for _, pd := range paramDefaults {
		if strings.EqualFold(pd.Name, name) {
			if pd.Win32Default != "" && isWindows() {
				return pd.Win32Default, true
			}
			return pd.Default, true
		}
	}
	return "", false
}

// IsDefault reports whether key still holds the value HTCondor built in.
//
// False means the deployment set it: a config file, the environment, or a
// caller. A key with no built-in default at all is also "not default" — it
// exists only because someone defined it.
//
// Both sides of the comparison are the raw stored strings, not expanded
// values; see DefaultValue.
func (c *Config) IsDefault(key string) bool {
	def, ok := c.DefaultValue(key)
	if !ok {
		return false
	}
	actual, ok := c.resolveKey(key)
	if !ok {
		return false
	}
	return c.values[actual] == def
}

// isWindows checks if running on Windows
func isWindows() bool {
	return os.PathSeparator == '\\'
}

// detectIPAddresses detects IP addresses from network interfaces
// Returns: ipv4Address, ipv6Address, mostPublicIP
func detectIPAddresses() (string, string, string) {
	// Get all network interfaces
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", "", ""
	}

	// Sort interfaces alphabetically by name
	sort.Slice(interfaces, func(i, j int) bool {
		return interfaces[i].Name < interfaces[j].Name
	})

	var ipv4Addresses []string
	var ipv6Addresses []string

	// Categorize addresses by priority
	type addressWithPriority struct {
		addr     string
		priority int // 0=best (non-link-local, non-loopback), 1=link-local, 2=loopback
	}
	var ipv4WithPrio []addressWithPriority
	var ipv6WithPrio []addressWithPriority

	for _, iface := range interfaces {
		// Skip down interfaces
		if iface.Flags&net.FlagUp == 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}

			if ip == nil {
				continue
			}

			ipStr := ip.String()
			priority := 0

			// Determine priority
			switch {
			case ip.IsLoopback():
				priority = 2 // Lowest priority
			case ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast():
				priority = 1 // Medium priority
			default:
				priority = 0 // Highest priority
			}

			// Categorize by IP version
			if ip.To4() != nil {
				//nolint:staticcheck // SA4010: False positive - slice is sorted and used later
				ipv4Addresses = append(ipv4Addresses, ipStr)
				ipv4WithPrio = append(ipv4WithPrio, addressWithPriority{ipStr, priority})
			} else if ip.To16() != nil {
				//nolint:staticcheck // SA4010: False positive - slice is sorted and used later
				ipv6Addresses = append(ipv6Addresses, ipStr)
				ipv6WithPrio = append(ipv6WithPrio, addressWithPriority{ipStr, priority})
			}
		}
	} // Sort by priority (lowest priority value first)
	sort.Slice(ipv4WithPrio, func(i, j int) bool {
		if ipv4WithPrio[i].priority != ipv4WithPrio[j].priority {
			return ipv4WithPrio[i].priority < ipv4WithPrio[j].priority
		}
		return ipv4WithPrio[i].addr < ipv4WithPrio[j].addr
	})
	sort.Slice(ipv6WithPrio, func(i, j int) bool {
		if ipv6WithPrio[i].priority != ipv6WithPrio[j].priority {
			return ipv6WithPrio[i].priority < ipv6WithPrio[j].priority
		}
		return ipv6WithPrio[i].addr < ipv6WithPrio[j].addr
	})

	// Get the best addresses
	var ipv4Best, ipv6Best, mostPublic string

	if len(ipv4WithPrio) > 0 {
		ipv4Best = ipv4WithPrio[0].addr
	}
	if len(ipv6WithPrio) > 0 {
		ipv6Best = ipv6WithPrio[0].addr
	}

	// Most public is the best IPv4, or if none, the best IPv6
	if ipv4Best != "" {
		mostPublic = ipv4Best
	} else if ipv6Best != "" {
		mostPublic = ipv6Best
	}

	return ipv4Best, ipv6Best, mostPublic
}

// getCondorUserHomeDir gets the home directory of the 'condor' user
func getCondorUserHomeDir() string {
	u, err := user.Lookup("condor")
	if err != nil {
		// If condor user doesn't exist, return empty string
		return ""
	}
	return u.HomeDir
}

// getCurrentUsername gets the current user's username
func getCurrentUsername() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}

// getConfigRoot gets the directory containing the main config file
func getConfigRoot() string {
	// Check CONDOR_CONFIG environment variable
	condorConfig := os.Getenv("CONDOR_CONFIG")
	if condorConfig != "" {
		// Return the parent directory
		return filepath.Dir(condorConfig)
	}

	// Default based on OS
	if isWindows() {
		return "C:\\Condor"
	}
	return "/etc/condor"
}

// getDetectedCPUsLimit returns the minimum of DETECTED_CPUS and environment limits
func getDetectedCPUsLimit(detectedCPUs int) int {
	limit := detectedCPUs

	// Check OMP_THREAD_LIMIT
	if ompLimit := os.Getenv("OMP_THREAD_LIMIT"); ompLimit != "" {
		if val, err := strconv.Atoi(ompLimit); err == nil && val > 0 && val < limit {
			limit = val
		}
	}

	// Check SLURM_CPUS_ON_NODE
	if slurmLimit := os.Getenv("SLURM_CPUS_ON_NODE"); slurmLimit != "" {
		if val, err := strconv.Atoi(slurmLimit); err == nil && val > 0 && val < limit {
			limit = val
		}
	}

	return limit
}

// detectCPUs detects CPU counts
// Returns: logicalCPUs (with HT), physicalCPUs (without HT)
func detectCPUs() (int, int) {
	// Try to read /proc/cpuinfo on Linux
	if runtime.GOOS == "linux" {
		if logical, physical, ok := detectCPUsLinux(); ok {
			return logical, physical
		}
	}

	// Fallback to runtime.NumCPU()
	numCPU := runtime.NumCPU()
	return numCPU, numCPU
}

// detectCPUsLinux parses /proc/cpuinfo to detect CPU counts
func detectCPUsLinux() (int, int, bool) {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return 0, 0, false
	}

	// Count unique (physical id, core id) pairs for physical cores
	// Count processor entries for logical CPUs
	type physCore struct {
		physicalID int
		coreID     int
	}
	physicalCores := make(map[physCore]bool)
	logicalCPUs := 0
	currentPhysID := -1
	currentCoreID := -1

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "processor"):
			logicalCPUs++
			// Reset for next processor
			currentPhysID = -1
			currentCoreID = -1
		case strings.HasPrefix(line, "physical id"):
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				if id, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
					currentPhysID = id
				}
			}
		case strings.HasPrefix(line, "core id"):
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				if id, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
					currentCoreID = id
				}
			}
		}

		// If we have both IDs, record this physical core
		if currentPhysID >= 0 && currentCoreID >= 0 {
			physicalCores[physCore{currentPhysID, currentCoreID}] = true
		}
	} // If we didn't find physical/core IDs, assume no hyperthreading
	physCount := len(physicalCores)
	if physCount == 0 {
		physCount = logicalCPUs
	}

	if logicalCPUs > 0 {
		return logicalCPUs, physCount, true
	}
	return 0, 0, false
}

// detectMemory detects system memory in MiB
func detectMemory() int {
	// Try to read /proc/meminfo on Linux
	if runtime.GOOS == "linux" {
		if mem, ok := detectMemoryLinux(); ok {
			return mem
		}
	}

	// Fallback to syscall for other platforms
	return detectMemorySyscall()
}

// detectMemoryLinux parses /proc/meminfo
func detectMemoryLinux() (int, bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					// Convert KB to MiB
					return int(kb / 1024), true
				}
			}
		}
	}
	return 0, false
}

// detectMemorySyscall uses syscall to detect memory
func detectMemorySyscall() int {
	// Platform-specific syscall
	if runtime.GOOS == "darwin" || runtime.GOOS == "freebsd" {
		// Use sysctl for BSD-like systems
		return detectMemorySysctl()
	}
	// Default fallback
	return 0
}

// detectMemorySysctl gets memory from sysctl on BSD-like systems. See
// sysctlMemoryBytes: this asks the kernel directly rather than running
// sysctl(8), so it cannot block.
func detectMemorySysctl() int {
	n, ok := sysctlMemoryBytes()
	if !ok {
		return 0
	}
	// Convert bytes to MiB. Clamped because the result is an int: a 32-bit
	// build cannot hold the MiB count of a machine with more than 2 PiB,
	// and reporting math.MaxInt beats wrapping to a negative.
	mib := n / (1024 * 1024)
	if mib > math.MaxInt {
		return math.MaxInt
	}
	return int(mib)
}

// htcondorArch maps a uname machine name as sysapi_condor_arch does.
func htcondorArch(machine string) string {
	switch machine {
	case "i386", "i486", "i586", "i686":
		return "INTEL"
	case "x86_64", "amd64":
		return "X86_64"
	case "ia64":
		return "IA64"
	case "Power Macintosh", "ppc", "ppc32":
		return "PPC"
	case "ppc64":
		return "PPC64"
	default:
		// Unknown, just use what uname gave -- including arm64, aarch64,
		// ppc64le and s390x, none of which HTCondor renames.
		return machine
	}
}

// unameMachine is the machine name uname reports, which is what
// sysapi_condor_arch reads. GOARCH is a build-time constant with its own
// spellings, so it is translated to uname's where the two differ.
func unameMachine(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "386":
		return "i386"
	case "arm64":
		// uname says arm64 on Darwin and aarch64 on Linux.
		if runtime.GOOS == "darwin" {
			return "arm64"
		}
		return "aarch64"
	default:
		return goarch
	}
}

// goOSToHTCondorOS converts Go's GOOS to HTCondor OPSYS format
func goOSToHTCondorOS(goos string) string {
	switch goos {
	case "linux":
		return "LINUX"
	case "darwin":
		// OSX is OPSYS_LEGACY, not OPSYS: arch.cpp sets opsys = "macOS" and
		// opsys_legacy = "OSX", and a modern macOS startd advertises
		// OpSys = "macOS", so requiring "OSX" matches nothing.
		return "macOS"
	case "windows":
		return "WINDOWS"
	case "freebsd":
		return "FREEBSD"
	case "openbsd":
		return "OPENBSD"
	case "netbsd":
		return "NETBSD"
	case "solaris":
		return "SOLARIS"
	default:
		return strings.ToUpper(goos)
	}
}

// LoadFromEnvironment loads configuration from the process environment.
//
// The configuration file chain is read first, then _CONDOR_<PARAM> environment
// overrides are applied LAST so they win over any file value. This matches
// condor_config's real_config, which inserts environment macros only after the
// global config source, LOCAL_CONFIG_DIR (config.d), and LOCAL_CONFIG_FILE have
// all been processed: an env var therefore overrides a configuration file, not
// the other way around, and env vars do not influence which files are read.
func (c *Config) LoadFromEnvironment() error {
	if err := c.loadConfigFileChain(); err != nil {
		return err
	}
	if !c.options.NoEnvOverrides {
		c.applyCondorEnvOverrides()
	}
	c.applyLocalHostname()
	return nil
}

// applyLocalHostname computes HOSTNAME and FULL_HOSTNAME again from the
// configuration read so far, as C++ real_config does after the root config
// file and again after the whole chain (reset_local_hostname and
// reinsert_specials). NETWORK_HOSTNAME, DEFAULT_DOMAIN_NAME and NO_DNS are
// normally set in a config file, often gated on the FULL_HOSTNAME the host
// boots under, so their effect is only known once the files are read. Like
// C++, it replaces a FULL_HOSTNAME or HOSTNAME a config file set.
//
// A site sets NETWORK_HOSTNAME when the OS/DNS hostname and the name HTCondor
// advertises differ -- e.g. a host whose DNS name is
// path-ap2101.chtc.wisc.edu but whose schedd advertises itself as
// ap1.facility.path-cc.io. Everything derived from FULL_HOSTNAME -- the
// default daemon name used to find the daemon in the collector, UID_DOMAIN,
// FILESYSTEM_DOMAIN -- must then follow it, or it fails to match what the
// C++ daemons advertise.
//
// A Config built with SkipDefaults has no detected macros and gets none.
func (c *Config) applyLocalHostname() {
	if c.options.SkipDefaults {
		return
	}
	if c.hosts == nil {
		c.hosts = &memoHosts{hostSystem: localHostSystem}
	}
	short, fqdn := localHostnames(c.Get, c.hosts)
	defer c.enterSource(OriginDetected, "")()
	c.Set("HOSTNAME", short)
	c.Set("FULL_HOSTNAME", fqdn)
}

// loadConfigFileChain reads the root configuration file (CONDOR_CONFIG or a
// default location) followed by the local configuration chain. It is a no-op
// when CONDOR_CONFIG is "ONLY_ENV" or no root config file can be found; in both
// cases the caller still applies the environment overrides afterward.
func (c *Config) loadConfigFileChain() error {
	// An explicit root file (ConfigOptions.ConfigFile) is read and nothing
	// else is searched for.
	if c.options.ConfigFile != "" {
		if err := c.parseConfigFile(c.options.ConfigFile); err != nil {
			return err
		}
		return c.loadLocalConfigChain()
	}
	// $CONDOR_CONFIG and the default locations are on the local disk.
	if c.options.FS != nil {
		return nil
	}

	// Locate the root configuration file: CONDOR_CONFIG, or a default location.
	rootPath := os.Getenv("CONDOR_CONFIG")
	if rootPath == "ONLY_ENV" {
		// Explicit request to skip all file loading.
		return nil
	}
	if rootPath == "" {
		for _, path := range []string{"/etc/condor/condor_config", "/usr/local/etc/condor_config"} {
			if _, err := os.Stat(path); err == nil {
				rootPath = path
				break
			}
		}
	}
	if rootPath == "" {
		// No config file found, that's OK.
		return nil
	}

	if err := c.parseConfigFile(rootPath); err != nil {
		return err
	}
	return c.loadLocalConfigChain()
}

// loadLocalConfigChain reads the local configuration chain that follows the
// root configuration file.
func (c *Config) loadLocalConfigChain() error {
	// C++ inserts HOSTNAME and FULL_HOSTNAME after the root config file, so
	// the local chain sees a DEFAULT_DOMAIN_NAME or NETWORK_HOSTNAME set there.
	c.applyLocalHostname()
	// HTCondor then reads the local configuration chain, with later sources
	// overriding earlier ones: the LOCAL_CONFIG_DIR directories (config.d, files
	// in lexicographic order) followed by the LOCAL_CONFIG_FILE list. Without
	// this, anything defined there -- commonly LOG, LOCAL_DIR, security, and pool
	// knobs on a production install -- is silently missed and the built-in
	// param defaults win instead (e.g. LOG resolves to $(LOCAL_DIR)/log rather
	// than the config.d override).
	//
	// The order mirrors condor_config.cpp real_config: read LOCAL_CONFIG_DIR,
	// then LOCAL_CONFIG_FILE, then -- crucially -- read LOCAL_CONFIG_DIR ONCE
	// MORE if the file chain changed it. A common production layout defines
	// LOCAL_CONFIG_DIR inside condor_config.local (the LOCAL_CONFIG_FILE), so on
	// the first pass it is still unset and the config.d is never scanned; the
	// recheck is what lets that config.d (holding TRUST_DOMAIN, security, and
	// pool knobs) take effect, matching condor_config_val. Comparing against the
	// pre-file value also fires when a scanned dir file appended a directory.
	//
	// The first LOCAL_CONFIG_DIR pass reads the list as it stands, as C++
	// process_directory does; a directory a file in it appends is left to
	// the second pass, which reads the whole new list. The second pass
	// also follows directories appended while it runs, which C++ does
	// not; see processLocalConfigDir.
	dirlistBefore, _ := c.Get("LOCAL_CONFIG_DIR")
	if err := c.readLocalConfigDirs(false); err != nil {
		return err
	}
	if err := c.processLocalConfigFile(); err != nil {
		return err
	}
	if dirlistAfter, _ := c.Get("LOCAL_CONFIG_DIR"); dirlistAfter != "" && dirlistAfter != dirlistBefore {
		if err := c.processLocalConfigDir(); err != nil {
			return err
		}
	}
	return nil
}

// localChainRefused is the error for reading the local chain knob name,
// whose value is list, when NoLocalAccess forbids it, or nil. An FS keeps
// the chain off the host, so with one the chain is read from it.
func (c *Config) localChainRefused(name, list string) error {
	if !c.options.NoLocalAccess || c.options.FS != nil {
		return nil
	}
	return fmt.Errorf("%s = %s is not allowed here: this configuration is read without access to the local host", name, list)
}

// applyCondorEnvOverrides applies _CONDOR_<PARAM> (and _condor_<param>)
// environment variables as configuration overrides. In HTCondor these have the
// highest precedence -- they override values from every configuration file --
// so this must run after the file chain has been read.
func (c *Config) applyCondorEnvOverrides() {
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "_CONDOR_") || strings.HasPrefix(env, "_condor_") {
			parts := strings.SplitN(env, "=", 2)
			if len(parts) == 2 {
				key := strings.TrimPrefix(parts[0], "_CONDOR_")
				key = strings.TrimPrefix(key, "_condor_")
				leave := c.enterSource(OriginEnvironment, parts[0])
				c.Set(key, parts[1])
				leave()
			}
		}
	}
}

// parseConfigFile opens and parses a single configuration file at path.
//
// The root file gets the same grammar as every other configuration
// source (parseAndExecute): include, include command, use, if/else and
// heredocs all work here. It used to be read by a KEY = VALUE scanner
// instead, which silently dropped all of that — a root file that was a
// thin wrapper around `include : <real config>` came up with nothing
// but defaults and no diagnostic.
func (c *Config) parseConfigFile(path string) (err error) {
	// With an FS, a path it cannot name is refused before anything is
	// opened.
	absPath, err := c.sourceName(path)
	if err != nil {
		return err
	}
	f, err := c.openSource(path, absPath)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close config file: %w", cerr)
		}
	}()

	// Cycle guard, keyed the way includeFile keys it, so a root file
	// that includes itself (directly or around a chain) is reported
	// rather than recursed.
	if c.includedFiles[absPath] {
		return fmt.Errorf("circular include detected: %s", path)
	}
	c.includedFiles[absPath] = true
	defer delete(c.includedFiles, absPath)

	c.noteFile(absPath)
	return c.readText(OriginFile, absPath, f)
}

// processLocalConfigDir processes directories listed in LOCAL_CONFIG_DIR.
// Directories are processed left-to-right, files within each directory in
// lexicographic order.
//
// A config file inside a scanned directory may itself append to LOCAL_CONFIG_DIR
// (for example LOCAL_CONFIG_DIR = $(LOCAL_CONFIG_DIR),/extra/dir). Without
// follow (readLocalConfigDirs), the list is read once as it stood, as C++
// process_directory reads it, and loadLocalConfigChain calls again with follow, as real_config does
// when the list changed. With follow, after each pass we re-read the list and
// scan any directory this call has not scanned yet, so a chain of appends
// (a.d appends b.d, b.d appends c.d) is followed to its end; C++ stops after
// the second pass. Directories scanned in this call are tracked so their
// files are not re-parsed (which would re-apply a self-referential append),
// and the number of passes is bounded so a config that keeps appending cannot
// loop forever.
func (c *Config) processLocalConfigDir() error {
	return c.readLocalConfigDirs(true)
}

// readLocalConfigDirs is processLocalConfigDir, following appended
// directories only when follow is set.
func (c *Config) readLocalConfigDirs(follow bool) error {
	scanned := make(map[string]bool)
	// Real configurations converge in one or two passes; the bound only guards a
	// pathological config that appends a fresh directory on every pass.
	maxPasses := 128
	if !follow {
		maxPasses = 1
	}
	for pass := 0; pass < maxPasses; pass++ {
		dirList, ok := c.Get("LOCAL_CONFIG_DIR")
		if !ok || dirList == "" {
			return nil
		}
		if err := c.localChainRefused("LOCAL_CONFIG_DIR", dirList); err != nil {
			return err
		}

		// Files whose basename matches LOCAL_CONFIG_DIR_EXCLUDE_REGEXP are skipped --
		// this is how HTCondor keeps editor backups, package leftovers (.rpmnew,
		// .dpkg-dist), and helper scripts (.py/.sh/.pl) out of config.d parsing. A
		// config.d without this filter would try to parse those as config and fail
		// or mis-set values. Re-read each pass since a config file may set it.
		var excludeRe *regexp.Regexp
		if pat, ok := c.Get("LOCAL_CONFIG_DIR_EXCLUDE_REGEXP"); ok && pat != "" {
			if re, err := regexp.Compile(pat); err == nil {
				excludeRe = re
			}
		}

		progressed := false
		for _, dir := range SplitConfigList(dirList) {
			dir = strings.TrimSpace(dir)
			if dir == "" {
				continue
			}
			if c.options.FS != nil {
				p, err := fsPath(dir)
				if err != nil {
					return fmt.Errorf("LOCAL_CONFIG_DIR: %w", err)
				}
				dir = p
			} else {
				dir = filepath.Clean(dir)
			}
			if scanned[dir] {
				continue // already scanned on an earlier pass
			}
			scanned[dir] = true
			progressed = true
			if err := c.scanConfigDir(dir, excludeRe); err != nil {
				return err
			}
		}
		if !progressed {
			// No directory appeared that we had not already scanned: converged.
			return nil
		}
	}
	return nil
}

// scanConfigDir parses every eligible configuration file in a single directory,
// in lexicographic order. A non-existent directory or a non-directory path is
// skipped; a file whose basename matches excludeRe is skipped.
func (c *Config) scanConfigDir(dir string, excludeRe *regexp.Regexp) error {
	info, err := c.statSource(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // Skip non-existent directories
		}
		return fmt.Errorf("error accessing directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil // Skip non-directories
	}

	// os.ReadDir and fs.ReadDir return entries sorted by filename
	// (lexicographic order).
	entries, err := c.readSourceDir(dir)
	if err != nil {
		return fmt.Errorf("error reading directory %s: %w", dir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue // Skip subdirectories
		}
		if excludeRe != nil && excludeRe.MatchString(entry.Name()) {
			continue // Excluded by LOCAL_CONFIG_DIR_EXCLUDE_REGEXP
		}

		filePath := c.joinSource(dir, entry.Name())
		name, err := c.sourceName(filePath)
		if err != nil {
			return err
		}
		// Open and parse the file
		f, err := c.openSource(filePath, name)
		if err != nil {
			return fmt.Errorf("error opening %s: %w", filePath, err)
		}
		err = c.readText(OriginFile, name, f)
		// C++ process_directory lists a config.d file after reading it,
		// so the files it includes come before it in Files.
		c.noteFile(name)
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close file: %w", cerr)
		}
		if err != nil {
			return fmt.Errorf("error parsing %s: %w", filePath, err)
		}
	}
	return nil
}

// processLocalConfigFile processes files listed in LOCAL_CONFIG_FILE
// Files are processed left-to-right
func (c *Config) processLocalConfigFile() error {
	fileList, ok := c.Get("LOCAL_CONFIG_FILE")
	if !ok || fileList == "" {
		return nil
	}
	if err := c.localChainRefused("LOCAL_CONFIG_FILE", fileList); err != nil {
		return err
	}

	// A value with a '|' anywhere in it is one command, arguments and
	// all, not a list (is_piped_command in C++ process_locals); the
	// trailing '|' and spaces are not part of it (fixup_pipe_source).
	if strings.Contains(fileList, "|") {
		cmdLine := strings.TrimRight(fileList, "| ")
		if err := c.commandRefused(cmdLine); err != nil {
			return fmt.Errorf("LOCAL_CONFIG_FILE: %w", err)
		}
		if err := c.includeCommand(cmdLine); err != nil {
			return fmt.Errorf("error executing command %q: %w", cmdLine, err)
		}
		return nil
	}

	// Split on comma and/or space
	files := SplitConfigList(fileList)

	for _, file := range files {
		file = strings.TrimSpace(file)
		if file == "" {
			continue
		}

		// Regular file - open and parse
		name, err := c.sourceName(file)
		if err != nil {
			return fmt.Errorf("LOCAL_CONFIG_FILE: %w", err)
		}
		f, err := c.openSource(file, name)
		if err != nil {
			// A missing LOCAL_CONFIG_FILE is tolerated unless
			// REQUIRE_LOCAL_CONFIG_FILE is true (HTCondor's shipped config sets it
			// false and points LOCAL_CONFIG_FILE at a file that need not exist).
			required, _ := c.Get("REQUIRE_LOCAL_CONFIG_FILE")
			if errors.Is(err, fs.ErrNotExist) && !c.isTruthy(required) {
				continue
			}
			return fmt.Errorf("error opening %s: %w", file, err)
		}
		c.noteFile(name)
		err = c.readText(OriginFile, name, f)
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close file: %w", cerr)
		}

		if err != nil {
			return fmt.Errorf("error parsing %s: %w", file, err)
		}
	}

	return nil
}

// SplitConfigList splits a configuration list on commas and/or spaces -- the
// delimiters of an HTCondor StringList. Use it for any config value that names a
// list (auth/crypto methods, directories, ...), so "A,B", "A B", and "A, B" are
// all equivalent.
func SplitConfigList(list string) []string {
	// Replace commas with spaces
	list = strings.ReplaceAll(list, ",", " ")

	// Split on whitespace
	parts := strings.Fields(list)

	return parts
}

// RawValue returns a parameter's stored value with no macro expansion, and
// whether it is defined. Names match case-insensitively, as everywhere else.
//
// Get is what almost every caller wants. This is for the one that has to see
// the macro references themselves rather than what they expand to: a submit
// digest sends the unexpanded text to the schedd, which expands it once per
// job it materializes.
func (c *Config) RawValue(key string) (string, bool) {
	actual, ok := c.resolveKey(c.scopedLookupKey(key))
	if !ok {
		return "", false
	}
	return c.values[actual], true
}

// setIfNotEmpty sets a macro only when there is a value for it. An absent
// macro expands to nothing, which is what HTCondor does when sysapi could not
// determine the value; a macro set to the empty string is a different thing to
// anything testing whether it is defined.
func setIfNotEmpty(c *Config, name, value string) {
	if value != "" {
		c.Set(name, value)
	}
}
