package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/version"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
)

// tracingShutdownTimeout bounds the flush of buffered spans on exit, so an
// unreachable collector cannot hold up a shutdown.
const tracingShutdownTimeout = 5 * time.Second

// loadTracingConfig reads HTTP_API_OTEL_ENDPOINT and
// HTTP_API_OTEL_SAMPLE_RATIO. An empty endpoint is tracing off, and the
// ratio is then not read at all.
func loadTracingConfig(cfg *config.Config) (tracing.Config, error) {
	out := tracing.Config{Endpoint: strings.TrimSpace(knobs.OTelEndpoint.Get(cfg))}
	if out.Endpoint == "" {
		return out, nil
	}
	if _, err := tracing.TracesURL(out.Endpoint); err != nil {
		return out, fmt.Errorf("invalid %s: %w", knobs.OTelEndpoint.Name(), err)
	}
	raw := strings.TrimSpace(knobs.OTelSampleRatio.Get(cfg))
	if raw == "" {
		raw = knobs.OTelSampleRatio.Default()
	}
	ratio, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(ratio) || ratio < 0 || ratio > 1 {
		return out, fmt.Errorf("invalid %s=%q: must be a number from 0 to 1", knobs.OTelSampleRatio.Name(), raw)
	}
	out.SampleRatio = ratio
	if v := version.GetBuild().Version; v != "" && v != "dev" {
		out.ServiceVersion = v
	}
	if h, ok := cfg.Get("FULL_HOSTNAME"); ok {
		out.HostName = strings.TrimSpace(h)
	}
	return out, nil
}

// startTracing installs tracing when it is configured and returns the
// function that flushes it on exit. Off, it installs nothing and the
// returned function does nothing.
func startTracing(cfg *config.Config, logger *logging.Logger) (stop func(), err error) {
	tc, err := loadTracingConfig(cfg)
	if err != nil {
		return nil, err
	}
	shutdown, err := tracing.Setup(context.Background(), tc)
	if err != nil {
		return nil, fmt.Errorf("starting tracing: %w", err)
	}
	if tc.Endpoint == "" {
		return func() {}, nil
	}
	tracesURL, _ := tracing.TracesURL(tc.Endpoint)
	logger.Info(logging.DestinationGeneral, "OpenTelemetry tracing enabled",
		"export", tracesURL, "sample_ratio", tc.SampleRatio)
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), tracingShutdownTimeout)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			logger.Warn(logging.DestinationGeneral, "Flushing traces on exit failed", "error", err.Error())
		}
	}, nil
}
