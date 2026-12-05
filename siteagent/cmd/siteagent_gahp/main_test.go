// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/golang-gahp/server"

	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

// Unconfigured, the GAHP still starts and answers, and each submit
// fails saying what to set: it must not exit under the gridmanager.
func TestUnconfiguredGAHPHoldsJobs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SITE_GAHP_SERVERS", "")
	t.Setenv("SITE_GAHP_SERVER_URL", "")
	in, w := io.Pipe()
	go func() {
		_, _ = io.WriteString(w, "COMMANDS\r\nBLAH_PING 1 site\r\n"+
			"BLAH_JOB_SUBMIT 2 [gridtype=\"site\";Cmd=\"/bin/true\";Iwd=\"/tmp\";SiteCluster=\"anvil\";JobDirectory=\"home_bl_x_y_1.0_1\"]\r\n")
		// The results are asynchronous: ask for them once they are in.
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(w, "RESULTS\r\nQUIT\r\n")
		_ = w.Close()
	}()
	var out lockedOutput
	err := run([]string{"-no-condor-config", "-state-dir", t.TempDir()}, in, &out)
	if err != nil && !errors.Is(err, server.ErrQuit) && !errors.Is(err, io.EOF) {
		t.Fatalf("run: %v", err)
	}
	got := out.String()
	for _, want := range []string{"\n1 0 No\\ error", "\n2 1 The\\ site\\ GAHP\\ is\\ not\\ set\\ up:\\ SITE_GAHP_SERVERS\\ is\\ not\\ set"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output lacks %q:\n%s", want, got)
		}
	}
}

type lockedOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedOutput) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedOutput) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestSettingsPrecedence(t *testing.T) {
	flagVal, empty := "from-flag", ""
	s := &settings{flags: map[string]*string{"SITE_GAHP_STATE_DIR": &flagVal, "SITE_GAHP_LOG": &empty}}
	t.Setenv("SITE_GAHP_STATE_DIR", "from-env")
	t.Setenv("SITE_GAHP_LOG", "env-log")
	if got := s.get("SITE_GAHP_STATE_DIR"); got != "from-flag" {
		t.Fatalf("flag: %q", got)
	}
	if got := s.get("SITE_GAHP_LOG"); got != "env-log" {
		t.Fatalf("env: %q", got)
	}
	t.Setenv("SITE_GAHP_SUBMIT_WAIT", "15")
	if got := s.seconds("SITE_GAHP_SUBMIT_WAIT", 0); got.Seconds() != 15 {
		t.Fatalf("seconds: %v", got)
	}
	t.Setenv("SITE_GAHP_USE_CREDD", "yes")
	if !s.boolean("SITE_GAHP_USE_CREDD", false) {
		t.Fatal("boolean")
	}
}

func TestTokenSourceChoice(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	file := filepath.Join(t.TempDir(), "tok")
	s := &settings{flags: map[string]*string{}}
	t.Setenv("SITE_GAHP_TOKEN_FILE", file)
	t.Setenv("SITE_GAHP_USE_CREDD", "")
	ts, err := tokenSource(s, log)
	if _, ok := ts.(*gahp.FileTokens); err != nil || !ok {
		t.Fatalf("file: %T %v", ts, err)
	}
	t.Setenv("SITE_GAHP_USE_CREDD", "true")
	if _, err := tokenSource(s, log); err == nil {
		t.Fatal("a token file and the credd both were accepted")
	}
	t.Setenv("SITE_GAHP_TOKEN_FILE", "")
	if _, err := tokenSource(s, log); err == nil || !strings.Contains(err.Error(), "HTCondor configuration") {
		t.Fatalf("no configuration: %v", err)
	}
}

func TestServerSettings(t *testing.T) {
	s := &settings{flags: map[string]*string{}}
	t.Setenv("SITE_GAHP_SERVER_URL", "")
	t.Setenv("SITE_GAHP_SERVERS", "HTTPS://AP.example.org:443/, https://hub.example.org/htc/")
	urls, err := serverURLs(s)
	if err != nil || strings.Join(urls, " ") != "https://ap.example.org https://hub.example.org/htc" {
		t.Fatalf("servers: %q %v", urls, err)
	}
	for raw, want := range map[string]string{
		"":                        "SITE_GAHP_SERVERS is not set",
		"ftp://x":                 "not an http or https URL",
		"not a url":               "not an http or https URL",
		"https://":                "has no host",
		"https://u:p@ap.example":  "has a user name",
		"https://ap.example/?a=b": "has a query",
		"https://ap.example/#x":   "has a fragment",
		"https://ap.example/dev https://ap.example/prod": "the same host ap.example",
	} {
		t.Setenv("SITE_GAHP_SERVERS", raw)
		if _, err := serverURLs(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SITE_GAHP_SERVERS=%q: %v, want %q", raw, err, want)
		}
	}
	// The old setting alone is named as replaced.
	t.Setenv("SITE_GAHP_SERVERS", "")
	t.Setenv("SITE_GAHP_SERVER_URL", "https://ap.example.org")
	if _, err := serverURLs(s); err == nil || !strings.Contains(err.Error(), "SITE_GAHP_SERVER_URL is replaced by SITE_GAHP_SERVERS") {
		t.Fatalf("SITE_GAHP_SERVER_URL alone: %v", err)
	}
	t.Setenv("SITE_GAHP_SERVERS", "https://hub.example.org")
	if urls, err := serverURLs(s); err != nil || len(urls) != 1 || urls[0] != "https://hub.example.org" {
		t.Fatalf("both set: %q %v", urls, err)
	}

	// One client per server, sharing the credential.
	t.Setenv("SITE_GAHP_TOKEN_FILE", filepath.Join(t.TempDir(), "tok"))
	t.Setenv("SITE_GAHP_USE_CREDD", "")
	t.Setenv("SITE_GAHP_SERVERS", "https://ap.example.org, https://hub.example.org:8443/")
	clients, err := newClients(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil || len(clients) != 2 || clients[0].BaseURL != "https://ap.example.org" ||
		clients[1].BaseURL != "https://hub.example.org:8443" || clients[0].HTTPClient != clients[1].HTTPClient {
		t.Fatalf("clients: %+v %v", clients, err)
	}
}
