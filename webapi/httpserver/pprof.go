package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// pprofReadHeaderTimeout bounds how long a client may take to send its
// request line and headers. The response is deliberately not bounded --
// see StartPprof -- so this is the only thing stopping a stalled client
// from holding a connection open indefinitely.
const pprofReadHeaderTimeout = 10 * time.Second

// pprofStopTimeout bounds how long StartPprof and Shutdown wait for the
// old profiler to finish. A CPU profile or an execution trace in flight
// is what they wait for; past this it is abandoned, because an operator
// turning the profiler off should not be made to wait out somebody
// else's `?seconds=600`.
const pprofStopTimeout = 5 * time.Second

// newPprofMux is the profiling surface: Go's own handlers, on a mux of
// our own.
//
// net/http/pprof registers these in an init() on http.DefaultServeMux,
// which this daemon never serves, so registering them explicitly is
// what makes the endpoints exist. htcondordb's client profiler
// (capi/pprof.go) and its observability listener do the same.
//
// pprof.Index serves the index page and, through the trailing-slash
// pattern, every profile the runtime exposes by name: heap, allocs,
// goroutine, threadcreate, block and mutex. The four below have
// handlers of their own.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// isLoopbackAddr reports whether addr's host is a loopback address. A
// host that does not parse as an IP (a name, or an empty host meaning
// "all interfaces") is NOT treated as loopback: the point is to warn
// when the endpoint may be reachable, and "probably fine" is not that.
//
// The same function, by name and by rule, as htcondordb's
// capi/pprof.go. A warning about an exposed profiler means the same
// thing in both daemons.
//
// It is asked about the bound address rather than the configured
// string, which is the one place this is stricter: ":6060" and
// "localhost:6060" are a character apart in a config file and only the
// listener knows which one resolved to what.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// StartPprof serves Go's pprof endpoints on addr, stopping whatever was
// serving before. An empty addr stops the profiler and binds nothing.
//
// The bind is synchronous, so a refused address is returned here rather
// than from a goroutine nobody is watching. Serving then continues in
// the background until StopPprof or Shutdown.
//
// A listener of its own, never the main mux: these endpoints have no
// authentication in front of them, and the main listener is the one
// exposed to the world. htcondordb can put pprof beside /metrics
// because that listener is already a trusted one; here /metrics is on
// the public listener behind an API key, so there is no trusted
// listener to join.
//
// The server has no write timeout. A CPU profile or an execution trace
// holds its response open for the whole sampling window -- 30 seconds
// by default, longer when asked -- so a write timeout would cut the
// response off mid-profile. What comes back then is a truncated file
// that pprof refuses to open, reporting a corrupt gzip stream rather
// than a timeout.
func (s *Server) StartPprof(addr string) error {
	addr = strings.TrimSpace(addr)

	s.pprofMu.Lock()
	defer s.pprofMu.Unlock()

	s.stopPprofLocked()
	if addr == "" {
		return nil
	}

	// The context bounds the bind, which is immediate for TCP; it does
	// not govern the listener's lifetime.
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("binding the pprof address %s: %w", addr, err)
	}

	srv := &http.Server{
		Handler:           newPprofMux(),
		ReadHeaderTimeout: pprofReadHeaderTimeout,
	}
	s.pprofServer = srv
	s.pprofListener = ln

	bound := safeListenerAddr(ln)
	if isLoopbackAddr(bound) {
		s.logger.Info(logging.DestinationHTTP,
			"Serving pprof profiling endpoints", "address", bound)
	} else {
		// Not a refusal: a container reached through an exec, or a host
		// profiled across a private management network, are real
		// deployments and the operator asked for this address.
		s.logger.Warn(logging.DestinationHTTP,
			"pprof profiling endpoints are NOT on loopback: heap, goroutine stacks "+
				"and CPU profiles are reachable from the network",
			"address", bound)
	}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error(logging.DestinationHTTP,
				"the pprof listener stopped serving", "address", bound, "error", err)
		}
	}()
	return nil
}

// StopPprof stops the profiler. It is safe to call when none is
// running, which is the usual case.
func (s *Server) StopPprof() {
	s.pprofMu.Lock()
	defer s.pprofMu.Unlock()
	s.stopPprofLocked()
}

// stopPprofLocked shuts the running profiler down. The caller holds
// pprofMu.
//
// Shutdown rather than Close, so a profile already being written
// finishes instead of arriving truncated; pprofStopTimeout is what
// stops that wait being unbounded. Shutdown closes the listener, so
// there is nothing further to close.
func (s *Server) stopPprofLocked() {
	if s.pprofServer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pprofStopTimeout)
	defer cancel()
	if err := s.pprofServer.Shutdown(ctx); err != nil {
		s.logger.Error(logging.DestinationHTTP,
			"Failed to shut down the pprof listener", "error", err)
	}
	s.pprofServer = nil
	s.pprofListener = nil
}

// SetPprofListenAddr applies a change to HTTP_API_PPROF_LISTEN_ADDR on
// the running server, and is how `condor_reconfig` turns the profiler
// on and off.
//
// Turning it on without a restart is the point: a restart replaces the
// process whose memory was the question, so a profiler that needed one
// could only ever look at a daemon that had just started.
//
// Unlike every other setting a reconfigure applies, this one does I/O
// and can fail: the port may be taken, the address may be malformed,
// and a port below 1024 is refused once the daemon has dropped
// privilege. The apply has nowhere to return that, so a failed bind is
// logged as an error and the profiler stays off. At startup the same
// failure stops the daemon instead.
func (s *Server) SetPprofListenAddr(addr string) {
	if err := s.StartPprof(addr); err != nil {
		s.logger.Error(logging.DestinationHTTP,
			"HTTP_API_PPROF_LISTEN_ADDR changed but the profiler could not be started; "+
				"it is off until this is corrected and reconfigured again",
			"address", strings.TrimSpace(addr), "error", err)
	}
}
