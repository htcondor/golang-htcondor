package htcondor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// notDefinedReply is what daemon core sends when the requested parameter has
// no value. It is a literal string on the wire, not an error code, so it has
// to be recognized by content — see handle_config_val in daemon_core_main.cpp.
const notDefinedReply = "Not defined"

// ConfigVal asks a daemon for the value of one configuration parameter, the
// way `condor_config_val -<daemon>` does.
//
// This reads the DAEMON's view of its configuration, which is the point: the
// answer can differ from what this process would compute locally, because the
// daemon may run on another host, have been started with a different
// CONDOR_CONFIG, or simply not have been reconfigured since the file changed.
// For anything used to make an authorization decision, the daemon's own
// answer is the only one that means anything.
//
// The command is registered at READ authorization on the daemon side, so this
// needs no special privilege.
//
// A parameter with no value returns ("", false, nil) — an unset knob is a
// normal answer, not a failure. See ConfigValInfo for the rest of the
// daemon's reply: where the value came from and the default.
func (s *Schedd) ConfigVal(ctx context.Context, name string) (value string, ok bool, err error) {
	cv, err := s.ConfigValInfo(ctx, name)
	if err != nil {
		return "", false, err
	}
	if cv.Value == notDefinedReply {
		return "", false, nil
	}
	return cv.Value, true, nil
}

// ConfigValue is a daemon's whole answer to DC_CONFIG_VAL for one parameter.
//
// After the expanded value, daemon core's handle_config_val sends, in the
// same message, "<NAME_USED> = <raw value>", where the value was set
// ("<file>[, line N]", or "<Default>" for HTCondor's built-in default), the
// built-in default (possibly null) and a use count. For a parameter it does
// not know at all -- not in its configuration and without a default -- it
// sends only a null value.
type ConfigValue struct {
	// Name is the parameter as asked.
	Name string
	// Value is the value as the daemon expands it; "" when unset.
	Value string
	// Defined is false when the daemon knows no such parameter. Every
	// field below is then empty.
	Defined bool
	// NameUsed is the name the value was found under, upper-cased: the
	// parameter itself, or a subsystem- or local-name-qualified form of it
	// such as SCHEDD.MAX_JOBS_PER_OWNER.
	NameUsed string
	// Unexpanded is the value as written, before $(...) is expanded.
	Unexpanded string
	// Location is where the value was set: a configuration file and line,
	// or "<Default>" (see ConfigFromDefault).
	Location string
	// Default is HTCondor's built-in default, unexpanded; "" when there is
	// none.
	Default string
	// UseCount is the daemon's use (and reference) count for the
	// parameter, as it reports it.
	UseCount string
}

// ConfigLocationDefault is the Location of a value that is HTCondor's
// built-in default rather than anything the configuration set.
const ConfigLocationDefault = "<Default>"

// FromDefault reports whether the value is HTCondor's built-in default,
// untouched by the configuration.
func (v ConfigValue) FromDefault() bool { return v.Defined && v.Location == ConfigLocationDefault }

// ConfigValInfo asks a daemon for one configuration parameter, as
// ConfigVal does, and returns its whole reply.
//
// A daemon older than the extended reply, or one answering the deprecated
// CONFIG_VAL form, sends the value alone; that reads as a value whose
// source is unknown (Defined true when the value is set, Location empty).
func (s *Schedd) ConfigValInfo(ctx context.Context, name string) (cv ConfigValue, err error) {
	if strings.TrimSpace(name) == "" {
		return ConfigValue{}, fmt.Errorf("parameter name is required")
	}
	// A leading '?' selects daemon core's meta-commands (?names, ?stats)
	// rather than a parameter lookup. Those have a different reply shape,
	// so refuse rather than mis-parse the response; ConfigNames is ?names.
	if strings.HasPrefix(name, "?") {
		return ConfigValue{}, fmt.Errorf("meta-queries (%q) are not supported by ConfigVal", name)
	}
	cv.Name = name
	err = s.configValCommand(ctx, name, func(resp *message.Message) error {
		raw, err := resp.GetString(ctx)
		if err != nil {
			return fmt.Errorf("failed to read config value for %s: %w", name, err)
		}
		cv.Value = raw
		// The rest of the reply is read so the message ends where daemon
		// core ended it. It is optional: a short reply is an older
		// daemon's, and a failure past the value costs only the details,
		// never the value.
		fields, _ := readRemainingStrings(ctx, resp, 4)
		if len(fields) == 0 {
			cv.Defined = raw != "" && raw != notDefinedReply
			return nil
		}
		cv.Defined = true
		used, unexpanded, _ := strings.Cut(fields[0], " = ")
		cv.NameUsed, cv.Unexpanded = strings.TrimSpace(used), unexpanded
		if len(fields) > 1 {
			cv.Location = fields[1]
		}
		if len(fields) > 2 {
			cv.Default = fields[2]
		}
		if len(fields) > 3 {
			cv.UseCount = fields[3]
		}
		return nil
	})
	return cv, err
}

// maxConfigNames bounds how many names one ConfigNames reply may carry.
const maxConfigNames = 4096

// ErrConfigNamesUnsupported is returned by ConfigNames when the daemon does
// not support the ?names query.
var ErrConfigNamesUnsupported = errors.New("the daemon does not support listing configuration names")

// ConfigNames asks a daemon for the names of every parameter it has a
// value for -- set by its configuration, or given a built-in default --
// whose name matches pattern, in one command (DC_CONFIG_VAL "?names:").
// It returns names, never values.
//
// pattern is a PCRE2 regular expression the daemon matches without regard
// to case and unanchored, so anchor it with ^ and $ to match whole names.
// A name the configuration qualified with a subsystem or local name
// (SCHEDD.FOO) is returned so, and has to be allowed for in pattern. The
// names come back in no particular order and with the case they were
// written in.
//
// A pattern the daemon cannot compile is an error; a daemon that does not
// know the query returns ErrConfigNamesUnsupported where it says so. A
// daemon too old to know ?names at all takes it for a parameter it does
// not have and answers as for no match, so a caller that must tell the two
// apart should include a name the daemon always has.
func (s *Schedd) ConfigNames(ctx context.Context, pattern string) ([]string, error) {
	if pattern == "" || strings.HasPrefix(pattern, ".*|.summary") {
		// The latter is daemon core's magic pattern for the -summary
		// listing, which replies in another shape.
		return nil, fmt.Errorf("invalid configuration name pattern %q", pattern)
	}
	var names []string
	err := s.configValCommand(ctx, "?names:"+pattern, func(resp *message.Message) error {
		for {
			eom, err := resp.PeekEndOfMessage(ctx)
			if err != nil {
				return fmt.Errorf("failed to read configuration names: %w", err)
			}
			if eom {
				return nil
			}
			name, err := resp.GetString(ctx)
			if err != nil {
				return fmt.Errorf("failed to read configuration names: %w", err)
			}
			if len(names) == 0 && strings.HasPrefix(name, "!error:") {
				if strings.HasPrefix(name, "!error:unsup:") {
					return fmt.Errorf("%w: %s", ErrConfigNamesUnsupported, name)
				}
				// "!error:regex:<offset>: error code <n>". The daemon
				// closes the connection without ending the message.
				return fmt.Errorf("the daemon refused configuration name pattern %q: %s", pattern, name)
			}
			if name == "" {
				// The reply to no match is one empty string.
				continue
			}
			if len(names) == maxConfigNames {
				return fmt.Errorf("more than %d configuration names match %q", maxConfigNames, pattern)
			}
			names = append(names, name)
		}
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// configValCommand sends one DC_CONFIG_VAL command asking for name, on a
// connection of its own, and hands read the reply. daemon core answers one
// name per connection: handle_config_val returns without KEEP_STREAM, and
// DaemonCommandProtocol::finalize then closes the socket, so a second
// command on the same connection is never read.
func (s *Schedd) configValCommand(ctx context.Context, name string, read func(*message.Message) error) (err error) {
	secConfig, err := GetSecurityConfigOrDefault(ctx, s.cfg, int(commands.DC_CONFIG_VAL), "CLIENT", s.address)
	if err != nil {
		return fmt.Errorf("failed to create security config: %w", err)
	}

	htcondorClient, err := tracehook.ConnectAndAuthenticate(ctx, s.address, secConfig)
	if err != nil {
		return wrapScheddConnectError(s.address, err)
	}
	defer func() {
		if cerr := htcondorClient.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close connection: %w", cerr)
		}
	}()

	stream := htcondorClient.GetStream()

	req := message.NewMessageForStream(stream)
	if err := req.PutString(ctx, name); err != nil {
		return fmt.Errorf("failed to send parameter name: %w", err)
	}
	if err := req.FinishMessage(ctx); err != nil {
		return fmt.Errorf("failed to send config value request: %w", err)
	}

	return read(message.NewMessageFromStream(stream))
}

// readRemainingStrings reads up to max more strings from msg, stopping at
// the end of the message.
func readRemainingStrings(ctx context.Context, msg *message.Message, maxFields int) ([]string, error) {
	var out []string
	for len(out) < maxFields {
		eom, err := msg.PeekEndOfMessage(ctx)
		if err != nil {
			return out, err
		}
		if eom {
			break
		}
		v, err := msg.GetString(ctx)
		if err != nil {
			return out, err
		}
		out = append(out, v)
	}
	return out, nil
}

// QueueSuperUsers returns the schedd's effective QUEUE_SUPER_USERS set, in
// the identity form the schedd compares against: each configured name is
// returned both bare and qualified with the schedd's UID_DOMAIN.
//
// The qualification mirrors what the schedd does when it builds its own set
// (see the "Backward compatibility hack" in qmgmt.cpp): QUEUE_SUPER_USERS
// historically named OS users, while authenticated identities are
// "user@domain", so a configured "condor" also makes "condor@$(UID_DOMAIN)"
// a superuser. A caller comparing an authenticated identity against this set
// would otherwise never match.
//
// This does NOT reproduce every alternate identity the schedd accepts —
// condor@child, condor@parent and condor@password are session-internal
// identities that no web caller will ever present, and PERSONAL_CONDOR_IS_
// SUPER_USER adds the process owner in a way that is only observable inside
// the daemon. The set returned here is therefore a SUBSET of what the schedd
// will accept: a caller may conclude "not a superuser" for an identity the
// schedd would in fact allow. That direction is the safe one — it costs a
// fallback to a less specific identity, never an unearned privilege.
func (s *Schedd) QueueSuperUsers(ctx context.Context) ([]string, error) {
	raw, ok, err := s.ConfigVal(ctx, "QUEUE_SUPER_USERS")
	if err != nil {
		return nil, err
	}
	if !ok {
		// Unset means the schedd is using its compiled-in default. Do not
		// guess it here: returning the wrong set would silently change who
		// this server thinks may act as whom.
		return nil, nil
	}

	uidDomain, _, err := s.ConfigVal(ctx, "UID_DOMAIN")
	if err != nil {
		// The names are still usable unqualified; a caller comparing a
		// fully-qualified identity just won't match, which is the safe
		// direction.
		uidDomain = ""
	}

	return qualifySuperUsers(raw, uidDomain), nil
}

// qualifySuperUsers expands a QUEUE_SUPER_USERS value into the identity forms
// the schedd compares against, preserving order and dropping duplicates.
func qualifySuperUsers(raw, uidDomain string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, name := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	}) {
		add(name)
		if uidDomain != "" && !strings.Contains(name, "@") {
			add(name + "@" + uidDomain)
		}
	}
	return out
}
