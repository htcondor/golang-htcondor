package httpserver

import (
	"context"
	"strings"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

const (
	// scheddNameTimeout bounds the collector query for the schedd's Name.
	scheddNameTimeout = 5 * time.Second
	// scheddNameRetry is how long an unanswered lookup waits before the
	// collector is asked again.
	scheddNameRetry = time.Minute
)

// scheddNameCache holds the Name the collector advertises for this
// server's schedd. Once found it is kept: a schedd's Name survives the
// restarts that change its address.
type scheddNameCache struct {
	inflight sync.Mutex // held by the one request asking the collector
	mu       sync.Mutex
	name     string    // the schedd ad's Name; final once set
	answer   string    // what to report until name is set
	asked    bool      // a lookup has finished
	retryAt  time.Time // when to ask the collector again
}

// accessPointName is the Name of the schedd this server submits to, as
// the collector advertises it, for single-AP mode.
//
// The configured name cannot be reported as is: it is empty when the
// schedd was found by address or by host, and when the daemon found the
// schedd's address file it is FULL_HOSTNAME, which is not the Name of a
// schedd with SCHEDD_NAME set or one run by an ordinary user. So the
// schedd's ad is read once, matched by the address this server talks to,
// else by the configured name. Until an answer comes back (no collector,
// a failed query) the configured name stands; when the collector answers
// that no ad matches, the result is empty.
func (h *Handler) accessPointName() string {
	if h.scheddNameQuery == nil {
		return h.scheddName
	}
	c := &h.scheddNames
	c.mu.Lock()
	name, answer, asked, due := c.name, c.answer, c.asked, !time.Now().Before(c.retryAt)
	c.mu.Unlock()
	if name != "" {
		return name
	}
	if due && c.inflight.TryLock() {
		defer c.inflight.Unlock()
		return h.lookupScheddName()
	}
	if !asked {
		return h.scheddName
	}
	return answer
}

// lookupScheddName asks the collector for the schedd's Name and records
// the result. The caller holds scheddNames.inflight.
func (h *Handler) lookupScheddName() string {
	addr := ""
	if s := h.getSchedd(); s != nil {
		addr = s.Address()
	}
	name, err := scheddAdName(h.scheddNameQuery, h.scheddName, addr)
	c := &h.scheddNames
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err != nil:
		h.logger.Debug(logging.DestinationSchedd, "Could not read the schedd's Name from the collector", "error", err)
		c.answer = h.scheddName
	case name != "":
		c.name = name
		c.answer = name
	default:
		h.logger.Debug(logging.DestinationSchedd, "No schedd ad matches this server's schedd",
			"schedd_name", h.scheddName, "address", addr)
		c.answer = ""
	}
	c.asked = true
	c.retryAt = time.Now().Add(scheddNameRetry)
	return c.answer
}

// scheddAdName returns the Name of the ScheddAd whose MyAddress is addr,
// else of the one named name (the ad's spelling). Empty when neither
// matches.
func scheddAdName(query adQueryFunc, name, addr string) (string, error) {
	var terms []string
	if addr != "" {
		terms = append(terms, "MyAddress == "+classadString(addr))
	}
	if name != "" {
		terms = append(terms, "Name == "+classadString(name))
	}
	if len(terms) == 0 {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(
		htcondor.WithDaemonCredential(context.Background(), "schedd name lookup"), scheddNameTimeout)
	defer cancel()
	ads, err := query(ctx, "ScheddAd", strings.Join(terms, " || "), []string{"Name", "MyAddress"})
	if err != nil {
		return "", err
	}
	byName := ""
	for _, ad := range ads {
		n, ok := ad.EvaluateAttrString("Name")
		if !ok || n == "" {
			continue
		}
		if a, _ := ad.EvaluateAttrString("MyAddress"); addr != "" && a == addr {
			return n, nil
		}
		if byName == "" && name != "" && strings.EqualFold(n, name) {
			byName = n
		}
	}
	return byName, nil
}

// singleAPQuery is the scheddNameQuery for a handler: the collector's, in
// single-AP mode only.
func singleAPQuery(multi *multiAPMode, c *htcondor.Collector) adQueryFunc {
	if multi != nil {
		return nil
	}
	return collectorAdQuery(c)
}
