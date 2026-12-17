package config

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
)

// OriginKind says what kind of source set a configuration value.
type OriginKind int

const (
	// OriginDefault is HTCondor's compiled-in param table, including the
	// time constants MINUTE and HOUR. condor_config_val calls it
	// <Default>. A Config with the full defaults also reports SECOND, DAY
	// and WEEK, which it defines and HTCondor does not, as <Default>.
	OriginDefault OriginKind = iota
	// OriginDetected is a value computed from the host when the Config
	// was made: HOSTNAME, DETECTED_CPUS, ARCH and the like. HTCondor's
	// <Detected>.
	OriginDetected
	// OriginFile is a configuration file: the root file, an include, or
	// a file in LOCAL_CONFIG_DIR or LOCAL_CONFIG_FILE.
	OriginFile
	// OriginCommand is the output of a command: `include command`, or a
	// LOCAL_CONFIG_FILE entry ending in '|'.
	OriginCommand
	// OriginText is text given to ReadSource or NewFromReader.
	OriginText
	// OriginEnvironment is a _CONDOR_<NAME> environment variable.
	// HTCondor's <Environment>.
	OriginEnvironment
	// OriginSet is a call to (*Config).Set, or a statement run by
	// ExecuteStatements. condor_config_val has no exact counterpart;
	// String spells it <Over>, HTCondor's name for a value put in from
	// outside the configuration files.
	OriginSet
)

// Origin is where a configuration value was set: what
// `condor_config_val -v` prints after "# at:".
type Origin struct {
	// Kind is the kind of source.
	Kind OriginKind
	// Name names the source. For OriginFile it is the file's absolute
	// path, or its path in ConfigOptions.FS when there is one, for OriginCommand the command line, for OriginText the name
	// passed to ReadSource (empty for NewFromReader), and for
	// OriginEnvironment the variable, e.g. _CONDOR_SCHEDD_NAME. It is
	// empty for the other kinds.
	Name string
	// Line is the line of Name that set the value, counting from 1: the
	// last line of a line continued with '\', or the closing line of an
	// @= block, as HTCondor counts. Zero when the value did not come
	// from text.
	Line int
	// Use is the metaknob that set the value, as CATEGORY:Knob, when it
	// came from a `use` line; Line is then the line of the `use`.
	Use string
	// UseLine is the line within the metaknob's body that set the value,
	// counting from 0, as condor_config_val prints after the '+'.
	UseLine int
	// Param is the parameter whose value is in effect, spelled as it was
	// defined. For a Config with a subsystem or local name it may be a
	// scoped definition, such as ZYGOTE.ALLOWED_IMAGES for a lookup of
	// ALLOWED_IMAGES.
	Param string
}

// String renders an origin as condor_config_val -v does:
//
//	/etc/condor/condor_config.local, line 12
//	/etc/condor/condor_config, line 3, use ROLE:Personal+2
//	echo FOO = 1 |, line 1
//	<Default>
//	<Environment>
func (o Origin) String() string {
	switch o.Kind {
	case OriginDefault:
		return "<Default>"
	case OriginDetected:
		return "<Detected>"
	case OriginEnvironment:
		return "<Environment>"
	case OriginSet:
		return "<Over>"
	}
	name := o.Name
	switch {
	case o.Kind == OriginCommand:
		name += " |"
	case name == "":
		name = "<Text>"
	}
	if o.Line <= 0 {
		return name
	}
	s := name + ", line " + strconv.Itoa(o.Line)
	if o.Use != "" {
		s += ", use " + o.Use + "+" + strconv.Itoa(o.UseLine)
	}
	return s
}

// sourceFrame is the source being read: the origin every value it sets
// gets, and the reader whose line count says which line set it.
type sourceFrame struct {
	origin Origin
	// lines is the file reader of this source, attached by parseMacros
	// when it starts; nil for a source that is not read line by line.
	lines *lineSource
}

// enterSource makes kind/name the source of the values set until the
// returned function is called.
func (c *Config) enterSource(kind OriginKind, name string) func() {
	saved := c.frame
	c.frame = &sourceFrame{origin: Origin{Kind: kind, Name: name}}
	return func() { c.frame = saved }
}

// readText parses r as a source of the given kind.
func (c *Config) readText(kind OriginKind, name string, r io.Reader) error {
	defer c.enterSource(kind, name)()
	return c.parseAndExecute(r)
}

// noteFile records a configuration file as read. A path on disk is made
// absolute, not resolved through symlinks; a path in ConfigOptions.FS is
// recorded as it is. A file read twice is listed once.
func (c *Config) noteFile(path string) {
	if c.options.FS == nil {
		path = absOrSelf(path)
	}
	if c.fileSeen[path] {
		return
	}
	if c.fileSeen == nil {
		c.fileSeen = make(map[string]bool)
	}
	c.fileSeen[path] = true
	c.files = append(c.files, path)
}

// noteCommand records a command whose output was read as configuration.
func (c *Config) noteCommand(command string) {
	if c.commandSeen[command] {
		return
	}
	if c.commandSeen == nil {
		c.commandSeen = make(map[string]bool)
	}
	c.commandSeen[command] = true
	c.commands = append(c.commands, command)
}

// recordOrigin notes that name's value was just set by the current
// source, or by Set when no source is being read.
func (c *Config) recordOrigin(name string) {
	o := Origin{Kind: OriginSet}
	if c.frame != nil {
		o = c.frame.origin
		if c.frame.lines != nil {
			o.Line = c.frame.lines.line
		}
	}
	o.Param = name
	if c.origins == nil {
		c.origins = make(map[string]Origin)
	}
	c.origins[asciiUpper(name)] = o
}

// ReadSource reads configuration text into c as if it were a file read
// at this point in the configuration chain: later assignments win over
// earlier ones, $(NAME) refers to anything defined so far, and `use`,
// `if` and @= blocks work as they do in a file. name identifies the text
// in errors and in Origin; it need not be a path.
//
// A Config made with NoLocalAccess refuses `include`, `include command`
// and $ENV() in the text, and a LOCAL_CONFIG_DIR or LOCAL_CONFIG_FILE it
// sets if LoadFromEnvironment is called later, so text that arrived from
// elsewhere -- a file in a fleet repository, say -- cannot read the
// host's files or environment or run commands. The options apply to the
// whole Config: read the host's own chain into a different Config.
// Without NoLocalAccess, an include in the text is read as an include in
// a file would be: from ConfigOptions.FS when there is one, and an FS
// refuses `include command` and $ENV() as NoLocalAccess does.
//
// Values set before the error stay set when ReadSource fails, as they
// do for a file. The text is not one of Files.
//
// To read embedded defaults before a configuration chain, make the
// Config with NewEmptyWithOptions, read the defaults, then call
// LoadFromEnvironment. Text read after LoadFromEnvironment wins over the
// _CONDOR_ environment overrides it applied.
func (c *Config) ReadSource(name string, r io.Reader) error {
	if err := c.readText(OriginText, name, r); err != nil {
		return fmt.Errorf("error parsing %s: %w", name, err)
	}
	return nil
}

// Files returns the configuration files read into c, in the order they
// were first read: the root file, then every include, LOCAL_CONFIG_DIR
// entry and LOCAL_CONFIG_FILE entry as it was reached. Paths are
// absolute but not resolved through symlinks, so a caller checking who
// owns each file should check the link and its target. With
// ConfigOptions.FS they are paths in the FS: relative to its root,
// slash-separated and cleaned. An optional
// include that did not exist is not listed, and neither is text given to
// ReadSource. Commands whose output was read are listed by Commands.
func (c *Config) Files() []string {
	return append([]string(nil), c.files...)
}

// Commands returns the commands whose output was read as configuration
// (`include command`, or a LOCAL_CONFIG_FILE entry ending in '|'), in the
// order they were first run, without the '|'.
func (c *Config) Commands() []string {
	return append([]string(nil), c.commands...)
}

// Origin reports where the value Get(key) returns was set, as
// condor_config_val -v does: a file and line, a command, a ReadSource
// name, the environment, or HTCondor's defaults. It applies the same
// subsystem and local-name scoping as Get, and Origin.Param names the
// definition that won. The second result is false when key is not
// defined. Like Get, it takes $(NAME) for NAME.
func (c *Config) Origin(key string) (Origin, bool) {
	key = stripMacroRef(key)
	actual, ok := c.resolveKey(c.scopedLookupKey(key))
	if !ok {
		return Origin{}, false
	}
	if o, ok := c.origins[asciiUpper(actual)]; ok {
		o.Param = actual
		return o, true
	}
	// Only HTCondor's tables are stored without a record: the param
	// defaults and the submit macro set's fixed entries.
	return Origin{Kind: OriginDefault, Param: actual}, true
}

// timeConstants are the param table's MINUTE and HOUR: HTCondor has no
// other.
var timeConstants = [...]struct{ name, value string }{
	{"MINUTE", "60"},
	{"HOUR", "3600"},
}

// extraTimeConstants are SECOND, DAY and WEEK, which HTCondor does not
// define. A Config with the full defaults has always defined them, and
// still does so as not to break a configuration that uses them.
var extraTimeConstants = [...]struct{ name, value string }{
	{"SECOND", "1"},
	{"DAY", "86400"},
	{"WEEK", "604800"},
}

// defineTimeConstants stores the time constants as built-ins: not
// assignments anybody made, and reported as <Default>. extra adds
// SECOND, DAY and WEEK.
func (c *Config) defineTimeConstants(extra bool) {
	for _, tc := range timeConstants {
		c.putValue(tc.name, tc.value)
	}
	if extra {
		for _, tc := range extraTimeConstants {
			c.putValue(tc.name, tc.value)
		}
	}
}

// initDefaults seeds a new Config as its options say: everything
// initBuiltins sets, or with SkipDefaults nothing but, if asked, the
// time constants.
func (c *Config) initDefaults() {
	switch {
	case !c.options.SkipDefaults:
		c.initBuiltins()
	case c.options.TimeConstants:
		c.defineTimeConstants(false)
		c.snapshotBuiltins()
	}
}

// absOrSelf is path made absolute, or path itself when it cannot be.
func absOrSelf(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}
