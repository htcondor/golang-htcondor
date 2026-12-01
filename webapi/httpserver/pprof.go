package httpserver

import (
	"net"
	"net/http"
	"net/http/pprof"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// pprofReadHeaderTimeout bounds how long a client may take to send its
// request line and headers. The response is deliberately not bounded --
// see ServePprofListener -- so this is the only thing stopping a
// stalled client from holding a connection open indefinitely.
const pprofReadHeaderTimeout = 10 * time.Second

// newPprofMux is the profiling surface: Go's own handlers, on a mux of
// our own.
//
// net/http/pprof registers these in an init() on http.DefaultServeMux.
// This daemon never serves DefaultServeMux, so importing the package
// alone would publish nothing; registering explicitly is both what
// makes the endpoints real and what keeps them off a mux we did not
// choose. Anything else in the process that imports net/http/pprof --
// a dependency, now or later -- writes to DefaultServeMux and not to
// this. htcondordb's client profiler (capi/pprof.go) and its
// observability listener (cmd/htcondordb/obsserver.go) register the
// same five for the same reason.
//
// pprof.Index serves the index page and, through the trailing-slash
// pattern, every profile the runtime exposes by name: heap, allocs,
// goroutine, threadcreate, block and mutex. The four below are the
// ones with handlers of their own.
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
// Deliberately the same function, by name and by rule, as htcondordb's
// capi/pprof.go. A warning about an exposed profiler should mean the
// same thing in both daemons.
//
// It is called with the bound listener's address rather than the
// configured string, which is the one place this is stricter: ":6060"
// and "localhost:6060" are a character apart in a config file and only
// the listener knows which one resolved to what.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ServePprofListener serves Go's pprof endpoints on ln, and nothing
// else. It returns http.ErrServerClosed after Shutdown, like the
// standard library.
//
// A listener of its own, never the main mux: these endpoints have no
// authentication in front of them, and the main listener is the one
// exposed to the world. htcondordb can put pprof beside /metrics
// because that listener is already a trusted one; here /metrics is on
// the public listener behind an API key, so there is no trusted
// listener to join and this binds its own.
//
// The server deliberately has no write timeout. A CPU profile or an
// execution trace holds its response open for the whole sampling
// window -- 30 seconds by default, and longer when asked -- so the
// main server's write timeout would cut the response off mid-profile.
// What comes back then is a truncated file that pprof refuses to open,
// with an error about the gzip stream rather than about a timeout.
func (s *Server) ServePprofListener(ln net.Listener) error {
	srv := &http.Server{
		Handler:           newPprofMux(),
		ReadHeaderTimeout: pprofReadHeaderTimeout,
	}
	// Published before Serve, and atomically: the caller runs this in a
	// goroutine, so Shutdown reads this field from a different one.
	s.pprofServer.Store(srv)

	addr := safeListenerAddr(ln)
	if isLoopbackAddr(addr) {
		s.logger.Info(logging.DestinationHTTP,
			"Serving pprof profiling endpoints", "address", addr)
	} else {
		// Not a refusal: a container reached through an exec, or a host
		// profiled across a private management network, are real
		// deployments and the operator asked for this address. But an
		// unauthenticated profiling port on a routable interface is
		// worth saying out loud, once, where it will be read.
		s.logger.Warn(logging.DestinationHTTP,
			"pprof profiling endpoints are NOT on loopback: heap, goroutine stacks "+
				"and CPU profiles are reachable from the network",
			"address", addr)
	}
	return srv.Serve(ln)
}
