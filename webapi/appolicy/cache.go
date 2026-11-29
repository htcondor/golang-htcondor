// Package appolicy reads the part of an access point's configuration that
// decides how a user's jobs are submitted and treated -- job limits,
// submit requirements, transforms, request defaults, the system hold and
// remove policy, transfer limits, DAGMan throttles -- and renders it as
// prose an agent can act on.
//
// The values come from the SCHEDD (DC_CONFIG_VAL), never from this
// server's own configuration. The server may run in a container with a
// configuration of its own; what applies to a job is what the access
// point's daemons were configured with.
//
// What is read is an allowlist. An HTCondor configuration holds paths,
// hostnames and secrets, and nothing outside the knobs named here is ever
// asked for or returned.
package appolicy

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
)

// ConfigSource is the part of *htcondor.Schedd the policy is read through.
//
// Each knob is one DC_CONFIG_VAL command on a connection of its own.
// daemon core answers one name per command and then closes the
// connection (DaemonCommandProtocol::finalize deletes an accepted socket
// whose handler did not return KEEP_STREAM, and handle_config_val does
// not), so knobs cannot share a connection; a reading's cost is a dial
// and a session resumption per knob.
type ConfigSource interface {
	ConfigVal(ctx context.Context, name string) (value string, ok bool, err error)
}

// InfoSource is a ConfigSource that also returns the rest of daemon
// core's DC_CONFIG_VAL reply: whether the value is HTCondor's built-in
// default and what that default is. *htcondor.Schedd is one. A reading
// through one tells a site's value from the default by what the daemon
// says, not by comparing against this module's copy of the defaults.
type InfoSource interface {
	ConfigValInfo(ctx context.Context, name string) (htcondor.ConfigValue, error)
}

// NameLister is a ConfigSource that can list, in one command, which
// parameters a daemon has a value for (DC_CONFIG_VAL "?names:").
// *htcondor.Schedd is one. A reading through one asks only for the knobs
// that exist: most of a reading is <prefix><name><suffix> knobs formed
// from the *_NAMES lists, and many of those (a _SUBCODE, an _IS_WARNING)
// are usually not set.
//
// The listing is only ever a filter on the allowlist. A knob is read
// because the allowlist names it, never because the listing does, and
// the listing's own reply is names, not values.
type NameLister interface {
	ConfigNames(ctx context.Context, pattern string) ([]string, error)
}

// Defaults for a Cache.
const (
	// DefaultTTL is how long one reading of an access point's policy is
	// served before a new one is made. Configuration changes rarely, and
	// each knob costs the schedd a connection.
	DefaultTTL = 10 * time.Minute
	// DefaultMaxStale bounds how old a reading may be and still be
	// served while a new one is made in the background. Past it a caller
	// waits for the new reading -- and, should that fail, still gets the
	// old one rather than nothing.
	DefaultMaxStale = time.Hour
	// DefaultConcurrency bounds the connections one reading opens at once.
	DefaultConcurrency = 8
	// DefaultFetchTimeout bounds one reading of every knob.
	DefaultFetchTimeout = 60 * time.Second
	// retryAfterFailure is how long a failed reading holds off the next
	// background refresh. A caller with nothing fresh enough to serve
	// still starts one; this only keeps traffic against a schedd that
	// is down from becoming a reading per request.
	retryAfterFailure = time.Minute
	// maxNames bounds each *_NAMES list. A list longer than this is a
	// configuration mistake, and following it would open a connection
	// per name.
	maxNames = 32
	// tracerScope names this package's tracer.
	tracerScope = "github.com/htcondor/golang-htcondor/webapi/appolicy"
)

// Value is one knob as the schedd reported it.
type Value struct {
	// Raw is the value, trimmed, or "" when unset.
	Raw string
	// Set is true when the knob has a non-empty value.
	Set bool
	// Err is why the schedd could not be asked; Raw and Set are then
	// meaningless.
	Err error
	// Asked is false for a knob this reading never requested.
	Asked bool
	// Sourced is true when the schedd said where the value came from
	// (see InfoSource); FromDefault, Default and Unexpanded are
	// meaningful only then.
	Sourced bool
	// FromDefault is true when the value is HTCondor's built-in default,
	// untouched by the configuration.
	FromDefault bool
	// Default is the built-in default as the schedd has it, unexpanded,
	// or "" when there is none.
	Default string
	// Unexpanded is the value as the configuration wrote it.
	Unexpanded string
}

// Snapshot is one reading of an access point's policy.
type Snapshot struct {
	// AccessPoint names the access point, as the caller did.
	AccessPoint string
	// FetchedAt is when the reading finished.
	FetchedAt time.Time
	values    map[string]Value
	// truncated records *_NAMES lists cut at maxNames, by list knob.
	truncated map[string]int
}

// Get returns one knob. A knob this reading never asked for comes back
// with Asked false.
func (s *Snapshot) Get(name string) Value {
	if s == nil {
		return Value{}
	}
	return s.values[strings.ToUpper(name)]
}

// NewSnapshot builds a Snapshot from known values, for tests and for a
// caller that read the knobs some other way. Every knob not named reads
// as asked and unset.
func NewSnapshot(ap string, at time.Time, values map[string]string) *Snapshot {
	upper := make(map[string]string, len(values))
	for k, v := range values {
		upper[strings.ToUpper(k)] = v
	}
	s := &Snapshot{AccessPoint: ap, FetchedAt: at, values: map[string]Value{}, truncated: map[string]int{}}
	for _, name := range knobsToRead(func(name string) string { return upper[strings.ToUpper(name)] }) {
		raw := strings.TrimSpace(upper[strings.ToUpper(name)])
		s.values[strings.ToUpper(name)] = Value{Raw: raw, Set: raw != "", Asked: true}
	}
	for k, v := range upper {
		if _, ok := s.values[k]; !ok {
			raw := strings.TrimSpace(v)
			s.values[k] = Value{Raw: raw, Set: raw != "", Asked: true}
		}
	}
	return s
}

// Cache holds the readings of each access point's policy.
//
// A reading has two parts. The first is the handful of knobs the submit
// engine takes from the access point (RequestDefaultKnobs); the second
// is everything else the policy report covers -- about eighty more, each
// a connection of its own. A submission waits for the first part only,
// and only when nothing usable is cached; the report waits for both.
//
// A reading older than the TTL is still served, up to the max-stale
// bound, while one new reading is made in the background. No caller
// pays for an expired entry, and concurrent callers start one reading,
// not one each.
//
// A reading is shared by everyone who asks during it, and is made on a
// context detached from the caller who started it: an agent that gives
// up must not cancel the reading every other waiter is waiting on. It
// keeps that caller's values -- the credentials the schedd is asked
// with among them -- since the configuration is the same whoever asks.
// Whatever part of it the caller does not wait for is traced apart from
// the caller's request, in a span of its own that links back to it.
type Cache struct {
	ttl          time.Duration
	maxStale     time.Duration
	retryAfter   time.Duration
	concurrency  int
	fetchTimeout time.Duration
	now          func() time.Time

	mu      sync.Mutex
	entries map[string]*cacheEntry
}

// cacheEntry is one access point's readings. Guarded by Cache.mu.
type cacheEntry struct {
	// full is the latest complete reading. Only it is ever rendered.
	full *Snapshot
	// defaults is the latest reading of RequestDefaultKnobs: the first
	// part of a reading, and then the complete reading that follows it.
	defaults *Snapshot
	// err and failedAt are the last failed reading's error and time;
	// a successful reading clears them.
	err      error
	failedAt time.Time
	// reading is the reading in progress, or nil.
	reading *reading
}

// reading is one reading in progress.
type reading struct {
	// defaultsDone is closed once the request defaults are in, or the
	// reading has failed.
	defaultsDone chan struct{}
	// done is closed when the reading has finished.
	done chan struct{}
}

// want is which part of a reading a caller needs.
type want int

const (
	// wantNothing is a background refresh: nobody waits.
	wantNothing want = iota
	// wantDefaults waits for RequestDefaultKnobs.
	wantDefaults
	// wantFull waits for the whole reading.
	wantFull
)

// Option configures a Cache.
type Option func(*Cache)

// WithTTL sets how long a reading is served before a new one is made.
func WithTTL(d time.Duration) Option { return func(c *Cache) { c.ttl = d } }

// WithMaxStale sets how old a reading may be and still be served while
// a new one is made. A value below the TTL is raised to it.
func WithMaxStale(d time.Duration) Option { return func(c *Cache) { c.maxStale = d } }

// WithConcurrency bounds the connections one reading opens at once.
func WithConcurrency(n int) Option { return func(c *Cache) { c.concurrency = n } }

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) Option { return func(c *Cache) { c.now = now } }

// NewCache returns an empty Cache.
func NewCache(opts ...Option) *Cache {
	c := &Cache{
		ttl:          DefaultTTL,
		maxStale:     DefaultMaxStale,
		retryAfter:   retryAfterFailure,
		concurrency:  DefaultConcurrency,
		fetchTimeout: DefaultFetchTimeout,
		now:          time.Now,
		entries:      map[string]*cacheEntry{},
	}
	for _, o := range opts {
		o(c)
	}
	if c.concurrency < 1 {
		c.concurrency = 1
	}
	if c.maxStale < c.ttl {
		c.maxStale = c.ttl
	}
	return c
}

// TTL reports how long a reading is served before a new one is made.
func (c *Cache) TTL() time.Duration {
	if c == nil {
		return 0
	}
	return c.ttl
}

// Get returns the access point's complete policy.
//
// A reading inside the TTL is returned as it is. One past the TTL but
// inside the max-stale bound is returned too, and a new reading started
// in the background. Only with no reading, or one past the bound, does
// Get wait for the schedd.
//
// It fails only when the schedd cannot be asked at all. A knob it
// refuses or does not know comes back unknown or unset, and a reading
// that fails outright still returns the previous one, if there is one:
// configuration an hour old describes the access point better than none.
//
// A nil Cache reads every time and keeps nothing.
func (c *Cache) Get(ctx context.Context, ap string, src ConfigSource) (*Snapshot, error) {
	if src == nil {
		return nil, fmt.Errorf("no schedd to read the access point's configuration from")
	}
	if c == nil {
		return NewCache().Get(ctx, ap, src)
	}
	return c.lookup(ctx, ap, src, wantFull)
}

// requestDefaults returns a reading that answers RequestDefaultKnobs: a
// complete one or the first part of one, on the same terms as Get.
func (c *Cache) requestDefaults(ctx context.Context, ap string, src ConfigSource) (*Snapshot, error) {
	return c.lookup(ctx, ap, src, wantDefaults)
}

// lookup serves the part of a reading w names, as Get describes.
func (c *Cache) lookup(ctx context.Context, ap string, src ConfigSource, w want) (*Snapshot, error) {
	c.mu.Lock()
	e := c.entries[strings.ToLower(ap)]
	if e == nil {
		e = &cacheEntry{}
		c.entries[strings.ToLower(ap)] = e
	}
	now := c.now()
	if snap := e.held(w); snap != nil {
		age := now.Sub(snap.FetchedAt)
		if age < c.ttl {
			c.mu.Unlock()
			return snap, nil
		}
		if age < c.maxStale {
			if e.reading == nil && now.Sub(e.failedAt) >= c.retryAfter {
				c.start(ctx, e, ap, src, wantNothing)
			}
			c.mu.Unlock()
			return snap, nil
		}
	}
	r := e.reading
	if r == nil {
		r = c.start(ctx, e, ap, src, w)
	}
	done := r.done
	if w == wantDefaults {
		done = r.defaultsDone
	}
	c.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		c.mu.Lock()
		stale := e.held(w)
		c.mu.Unlock()
		if stale != nil {
			return stale, nil
		}
		return nil, ctx.Err()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if snap := e.held(w); snap != nil {
		return snap, nil
	}
	return nil, e.err
}

// held is the reading e holds that answers w, or nil.
func (e *cacheEntry) held(w want) *Snapshot {
	if w == wantDefaults {
		return e.defaults
	}
	return e.full
}

// start begins a reading of the access point for a caller that waits
// for w of it. Called with c.mu held.
func (c *Cache) start(ctx context.Context, e *cacheEntry, ap string, src ConfigSource, w want) *reading {
	r := &reading{defaultsDone: make(chan struct{}), done: make(chan struct{})}
	e.reading = r
	go c.read(context.WithoutCancel(ctx), e, r, ap, src, w)
	return r
}

// read makes reading r: the request defaults, published as soon as they
// are in, then the rest of the policy. The parts the starting caller
// waits for are traced under its request; the rest under a span of its
// own (see detach).
func (c *Cache) read(base context.Context, e *cacheEntry, r *reading, ap string, src ConfigSource, w want) {
	fctx, cancel := context.WithTimeout(base, c.fetchTimeout)
	defer cancel()
	var bg context.Context
	var bgSpan trace.Span
	background := func() context.Context {
		if bg == nil {
			bg, bgSpan = detach(fctx)
		}
		return bg
	}
	defer func() {
		if bgSpan != nil {
			bgSpan.End()
		}
	}()

	first := fctx
	if w == wantNothing {
		first = background()
	}
	defaults, err := c.fetchDefaults(first, ap, src)
	c.mu.Lock()
	if err != nil {
		e.err, e.failedAt, e.reading = err, c.now(), nil
		c.mu.Unlock()
		close(r.defaultsDone)
		close(r.done)
		return
	}
	e.defaults, e.err, e.failedAt = defaults, nil, time.Time{}
	c.mu.Unlock()
	close(r.defaultsDone)

	rest := fctx
	if w != wantFull {
		rest = background()
	}
	full := c.fetchRest(rest, ap, src, defaults)
	c.mu.Lock()
	e.full, e.defaults, e.reading = full, full, nil
	c.mu.Unlock()
	close(r.done)
}

// Cached returns the complete reading held for an access point, however
// old, or nil. It never contacts the schedd.
func (c *Cache) Cached(ap string) *Snapshot {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[strings.ToLower(ap)]; e != nil {
		return e.full
	}
	return nil
}

// fetchDefaults reads RequestDefaultKnobs, all at once.
//
// When every one fails the schedd is taken to be unreachable, and the
// reading ends there rather than going on to pay a connection timeout
// per knob. Otherwise each knob fails on its own.
func (c *Cache) fetchDefaults(ctx context.Context, ap string, src ConfigSource) (*Snapshot, error) {
	snap := &Snapshot{AccessPoint: ap, values: map[string]Value{}, truncated: map[string]int{}}
	c.readAll(ctx, src, RequestDefaultKnobs, snap)
	var firstErr error
	for _, name := range RequestDefaultKnobs {
		v := snap.values[name]
		if v.Err == nil {
			snap.FetchedAt = c.now()
			return snap, nil
		}
		if firstErr == nil {
			firstErr = v.Err
		}
	}
	return nil, fmt.Errorf("could not read the configuration of access point %s: %w", ap, firstErr)
}

// fetchRest completes a reading begun by fetchDefaults: every other
// static knob, then the knobs the *_NAMES lists name.
//
// When src can list the parameters the schedd has (NameLister), a knob
// the listing leaves out is recorded unset without being asked for:
// daemon core would answer it with a null value, which reads the same.
func (c *Cache) fetchRest(ctx context.Context, ap string, src ConfigSource, defaults *Snapshot) *Snapshot {
	snap := &Snapshot{AccessPoint: ap, values: maps.Clone(defaults.values), truncated: map[string]int{}}
	defined := listDefined(ctx, src, defaults)
	skipUndefined := func(names []string) {
		if defined == nil {
			return
		}
		for _, name := range names {
			if _, done := snap.values[name]; !done && !defined[name] {
				snap.values[name] = Value{Asked: true}
			}
		}
	}
	static := staticKnobs()
	skipUndefined(static)
	c.readAll(ctx, src, static, snap)

	var named []string
	for _, l := range namedLists {
		names, cut := splitNames(snap.Get(l.names).Raw)
		if cut > 0 {
			snap.truncated[l.names] = cut
		}
		for _, n := range names {
			for _, suffix := range l.suffixes {
				named = append(named, strings.ToUpper(l.prefix+n+suffix))
			}
		}
	}
	skipUndefined(named)
	c.readAll(ctx, src, named, snap)

	snap.FetchedAt = c.now()
	return snap
}

// listDefined asks src which allowlisted knobs the schedd has a value
// for, upper-cased and without any subsystem or local-name qualifier, or
// returns nil when src cannot say or its answer is not to be trusted.
//
// The answer is checked against the request defaults already read: a
// knob the schedd reported set is one it has, so a listing that leaves
// one out -- as a daemon too old for ?names does, by answering as for no
// match -- is discarded and every knob is read as before.
func listDefined(ctx context.Context, src ConfigSource, defaults *Snapshot) map[string]bool {
	l, ok := src.(NameLister)
	if !ok {
		return nil
	}
	names, err := l.ConfigNames(ctx, definedPattern())
	if err != nil {
		return nil
	}
	defined := make(map[string]bool, len(names))
	for _, n := range names {
		if i := strings.LastIndexByte(n, '.'); i >= 0 {
			n = n[i+1:]
		}
		defined[strings.ToUpper(n)] = true
	}
	vouched := false
	for _, name := range RequestDefaultKnobs {
		if v := defaults.Get(name); v.Set {
			if !defined[strings.ToUpper(name)] {
				return nil
			}
			vouched = true
		}
	}
	if !vouched {
		return nil
	}
	return defined
}

// definedPattern is the ?names pattern for every knob a reading may ask
// for: the static knobs by name, and the prefixes the *_NAMES lists form
// knobs under. daemon core matches it without case (PCRE2_CASELESS) and
// unanchored, and a configuration may qualify a name with a subsystem or
// local name (SCHEDD.SUBMIT_REQUIREMENT_X_REASON), which the schedd's own
// lookup honors.
func definedPattern() string {
	alts := make([]string, 0, len(staticGroups)*8)
	for _, name := range staticKnobs() {
		alts = append(alts, regexp.QuoteMeta(name))
	}
	for _, l := range namedLists {
		alts = append(alts, regexp.QuoteMeta(l.prefix)+".+")
	}
	return `^([^.]+\.)?(` + strings.Join(alts, "|") + `)$`
}

// detach returns ctx with the caller's span replaced by a new root span,
// "appolicy.refresh", linked to the caller's, for the part of a reading
// nobody waits for. Left under the caller, its connections would be
// traced as the request's long after the request ended. With tracing
// off it only drops the caller's span.
func detach(ctx context.Context) (context.Context, trace.Span) {
	link := trace.LinkFromContext(ctx)
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	if !tracing.Enabled() {
		return ctx, trace.SpanFromContext(ctx)
	}
	opts := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindInternal)}
	if link.SpanContext.IsValid() {
		opts = append(opts, trace.WithLinks(link))
	}
	return otel.GetTracerProvider().Tracer(tracerScope).Start(ctx, "appolicy.refresh", opts...)
}

// readAll reads names concurrently, at most c.concurrency at a time.
func (c *Cache) readAll(ctx context.Context, src ConfigSource, names []string, snap *Snapshot) {
	// Settle what to read before any reader runs: snap.values is
	// written by the readers, so it cannot be consulted alongside them.
	todo := make([]string, 0, len(names))
	queued := map[string]bool{}
	for _, name := range names {
		if _, done := snap.values[name]; done || queued[name] {
			continue
		}
		queued[name] = true
		todo = append(todo, name)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, c.concurrency)
	for _, name := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(name string) {
			defer wg.Done()
			defer func() { <-sem }()
			v := readKnob(ctx, src, name)
			mu.Lock()
			snap.values[name] = v
			mu.Unlock()
		}(name)
	}
	wg.Wait()
}

// readKnob reads one knob. daemon core reports an unset parameter as the
// literal "Not defined" (CONFIG_VAL) or a null string (DC_CONFIG_VAL);
// both, and an empty value, are "unset".
func readKnob(ctx context.Context, src ConfigSource, name string) Value {
	if is, ok := src.(InfoSource); ok {
		cv, err := is.ConfigValInfo(ctx, name)
		if err != nil {
			return Value{Err: err, Asked: true}
		}
		raw := strings.TrimSpace(cv.Value)
		if !cv.Defined || strings.HasPrefix(raw, "Not defined") {
			raw = ""
		}
		return Value{
			Raw: raw, Set: raw != "", Asked: true,
			Sourced:     cv.Location != "",
			FromDefault: cv.FromDefault(),
			Default:     strings.TrimSpace(cv.Default),
			Unexpanded:  strings.TrimSpace(cv.Unexpanded),
		}
	}
	raw, ok, err := src.ConfigVal(ctx, name)
	if err != nil {
		return Value{Err: err, Asked: true}
	}
	raw = strings.TrimSpace(raw)
	if !ok || strings.HasPrefix(raw, "Not defined") {
		raw = ""
	}
	return Value{Raw: raw, Set: raw != "", Asked: true}
}

// splitNames splits a *_NAMES list the way the schedd does (comma and
// whitespace separated), dropping the reserved word NAMES -- which would
// name the list itself -- and repeats, compared without case, as the
// names are. It returns at most maxNames, and how many it dropped.
func splitNames(list string) (names []string, dropped int) {
	seen := map[string]bool{}
	for _, n := range strings.FieldsFunc(list, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		u := strings.ToUpper(n)
		if u == "NAMES" || seen[u] {
			continue
		}
		seen[u] = true
		if len(names) == maxNames {
			dropped++
			continue
		}
		names = append(names, n)
	}
	return names, dropped
}

// knobsToRead lists every knob a reading asks for, given a way to look
// up the *_NAMES lists. Used by NewSnapshot so a hand-built Snapshot
// answers the same questions a fetched one does.
func knobsToRead(lookup func(string) string) []string {
	out := staticKnobs()
	for _, l := range namedLists {
		names, _ := splitNames(lookup(l.names))
		for _, n := range names {
			for _, suffix := range l.suffixes {
				out = append(out, l.prefix+n+suffix)
			}
		}
	}
	return out
}
