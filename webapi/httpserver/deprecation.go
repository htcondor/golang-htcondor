package httpserver

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/htcondor/golang-htcondor/logging"
)

// Deprecated paths: the placement-named user and group management paths,
// kept as aliases of their successors.
//
// Each keeps working as it did, and its answer carries
//
//	Deprecation: @<epoch>                        (RFC 9745) the day the successor shipped
//	Link: <successor>; rel="successor-version"
//
// Each use is logged at most once an hour per path and client, and counted
// in htcondor_api_http_deprecated_requests_total{route, successor}. No
// Sunset header is sent: no removal date is set. Placement-token issuance
// (/api/v1/placement/me, /me/token, /me/device/*) and the placementd's own
// directory are not deprecated.

// deprecatedSince is when the successors shipped: Deprecation's value.
var deprecatedSince = time.Date(2026, time.December, 14, 0, 0, 0, 0, time.UTC)

// deprecatedLogEvery bounds how often one path and client is logged.
const deprecatedLogEvery = time.Hour

// deprecatedRoute is one deprecated path family and its successor.
type deprecatedRoute struct {
	// prefix is the old path; exact unless it ends in "/".
	prefix string
	// route is the old path's template, for logs and the metric.
	route string
	// successor maps the rest of the old path (after prefix) to the new
	// path.
	successor func(rest string) string
}

func exactly(s string) func(string) string { return func(string) string { return s } }

func under(base string) func(string) string {
	return func(rest string) string {
		if rest == "" {
			return base
		}
		return base + "/" + strings.TrimPrefix(rest, "/")
	}
}

// deprecatedRoutes are the deprecated paths, most specific first.
var deprecatedRoutes = []deprecatedRoute{
	{prefix: "/api/v1/placement/me/request", route: "/api/v1/placement/me/request", successor: exactly("/api/v1/me/access")},
	{prefix: "/api/v1/placement/me/project", route: "/api/v1/placement/me/project", successor: exactly("/api/v1/me/project")},
	{prefix: "/api/v1/placement/admin/requests", route: "/api/v1/placement/admin/requests[...]", successor: under("/api/v1/admin/access-requests")},
	{prefix: "/api/v1/placement/records/accounts/", route: "/api/v1/placement/records/accounts/{name}[...]", successor: under("/api/v1/admin/users")},
	{prefix: "/api/v1/placement/records/projects", route: "/api/v1/placement/records/projects[...]", successor: under("/api/v1/projects")},
	{prefix: "/api/v1/placement/admin/projects", route: "/api/v1/placement/admin/projects[...]", successor: under("/api/v1/projects")},
}

// deprecatedSuccessor is the successor of urlPath and the old route's
// template, or ok false when urlPath is not deprecated.
func deprecatedSuccessor(urlPath string) (successor, route string, ok bool) {
	for _, d := range deprecatedRoutes {
		if strings.HasSuffix(d.prefix, "/") {
			if rest, found := strings.CutPrefix(urlPath, d.prefix); found {
				return d.successor(rest), d.route, true
			}
			continue
		}
		if urlPath == d.prefix {
			return d.successor(""), d.route, true
		}
		if rest, found := strings.CutPrefix(urlPath, d.prefix+"/"); found {
			return d.successor(rest), d.route, true
		}
	}
	return "", "", false
}

// deprecationLog remembers when each path and client was last logged.
type deprecationLog struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (l *deprecationLog) due(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if t, ok := l.last[key]; ok && now.Sub(t) < deprecatedLogEvery {
		return false
	}
	if len(l.last) > 10000 {
		// Bounded: forget everything rather than grow without limit.
		l.last = map[string]time.Time{}
	}
	l.last[key] = now
	return true
}

// newDeprecatedCounter is htcondor_api_http_deprecated_requests_total.
func newDeprecatedCounter() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: metricsNamespace,
		Subsystem: "http",
		Name:      "deprecated_requests_total",
		Help:      "Requests to deprecated paths, labeled by the old route and its successor.",
	}, []string{"route", "successor"})
}

// withDeprecation marks the answers of deprecated paths under next.
func (h *Handler) withDeprecation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if successor, route, ok := deprecatedSuccessor(r.URL.Path); ok {
			h.markDeprecated(w, r, successor, route)
		}
		next.ServeHTTP(w, r)
	})
}

// markDeprecated sets the deprecation headers, counts the use, and logs it
// when this path and client have not been logged in the last hour.
func (h *Handler) markDeprecated(w http.ResponseWriter, r *http.Request, successor, route string) {
	w.Header().Set("Deprecation", "@"+strconv.FormatInt(deprecatedSince.Unix(), 10))
	w.Header().Add("Link", "<"+successor+`>; rel="successor-version"`)
	successorRoute := successor
	for _, d := range deprecatedRoutes {
		if d.route == route {
			successorRoute = d.successor("")
		}
	}
	if h.httpMetricsState != nil && h.httpMetricsState.deprecated != nil {
		h.httpMetricsState.deprecated.WithLabelValues(route, successorRoute).Inc()
	}
	client := clientIP(r, h.trustedProxies)
	if ua := r.UserAgent(); ua != "" {
		client += " " + ua
	}
	if h.deprecations.due(route+"|"+client, time.Now()) {
		h.logger.Warn(logging.DestinationHTTP, "A deprecated path was used; it keeps working, but clients should move to its successor",
			"path", r.URL.Path, "route", route, "successor", successor, "client", client, "method", r.Method)
	}
}
