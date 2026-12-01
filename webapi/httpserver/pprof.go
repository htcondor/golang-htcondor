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
// see ServePprofListener -- so this is the only thing stopping an idle
// connection from holding a slot indefinitely.
const pprofReadHeaderTimeout = 10 * time.Second

// newPprofMux is the profiling surface: Go's own handlers, on a mux of
// our own.
//
// net/http/pprof registers these in an init() on http.DefaultServeMux.
// This daemon never serves DefaultServeMux, so importing the package
// alone would publish nothing; registering explicitly is both what makes
// the endpoints real and what keeps them off any mux we did not choose.
// Anything else in the process that imports net/http/pprof -- a
// dependency, now or later -- writes to DefaultServeMux and not to this.
//
// pprof.Index serves the index page and, through the trailing-slash
// pattern, every profile the runtime exposes by name: heap, allocs,
// goroutine, threadcreate, block and mutex. The four below are the ones
// with handlers of their own.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// listenerIsLoopback reports whether ln is bound to an address only this
// host can reach.
//
// The question is asked of the bound listener rather than the configured
// string because only the listener knows what the string resolved to:
// "localhost:6060" is loopback, ":6060" is every interface, and the two
// are a character apart in a config file.
func listenerIsLoopback(ln net.Listener) bool {
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return false
	}
	return addr.IP.IsLoopback()
}

// ServePprofListener serves Go's pprof endpoints on ln, and nothing
// else. It returns http.ErrServerClosed after Shutdown, like the
// standard library.
//
// A listener of its own, never the main mux: these endpoints have no
// authentication in front of them, and the main listener is the one
// exposed to the world. Keeping them on a separate socket means the
// decision to expose them is the decision to bind an address, which an
// operator makes once, in one place, and can see in `ss -ltnp`.
//
// The server deliberately has no write timeout. A CPU profile or an
// execution trace holds its response open for the whole sampling window
// -- 30 seconds by default, and longer when asked -- so the main
// server's write timeout would cut the response off mid-profile. What
// comes back then is a truncated file that pprof refuses to open, with
// an error about the gzip stream rather than about a timeout.
func (s *Server) ServePprofListener(ln net.Listener) error {
	srv := &http.Server{
		Handler:           newPprofMux(),
		ReadHeaderTimeout: pprofReadHeaderTimeout,
	}
	s.pprofServer = srv

	addr := safeListenerAddr(ln)
	if listenerIsLoopback(ln) {
		s.logger.Info(logging.DestinationHTTP,
			"Serving pprof profiling endpoints", "address", addr)
	} else {
		// Not a refusal: a container reached through an exec, or a host
		// profiled across a private management network, are real
		// deployments and the operator asked for this address. But an
		// unauthenticated profiling port on a routable interface is
		// worth saying out loud, once, where it will be read.
		s.logger.Warn(logging.DestinationHTTP,
			"Serving pprof profiling endpoints on a non-loopback address. "+
				"They are unauthenticated: anyone who can reach this address can read "+
				"profiles and make this daemon spend CPU producing them. Bind "+
				"127.0.0.1 and use an SSH tunnel instead.",
			"address", addr)
	}
	return srv.Serve(ln)
}
