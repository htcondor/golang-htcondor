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

// Package kubetest is a fake Kubernetes API server for tests: pods and
// Secrets in one namespace, kept in memory, with the calls package kube
// makes. It checks the bearer token, keeps resourceVersions, pages
// lists, and applies JSON merge patches. Nothing runs a pod; a test
// sets pod status itself, or with OnCreate.
package kubetest

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent/kube"
)

// Server is the fake API server.
type Server struct {
	*httptest.Server
	Namespace string
	Token     string
	// PageSize is how many items a list page holds.
	PageSize int

	mu      sync.Mutex
	version int
	pods    map[string]*kube.Pod
	secrets map[string]*kube.Secret
	// Calls records each request as "METHOD resource[/name]".
	calls []string
	// FailPatches is how many of the next pod patches fail with 500.
	FailPatches int
	// OnCreate, OnPatch and OnDelete are called, without the lock,
	// after a pod is created, patched or deleted.
	OnCreate func(p kube.Pod)
	OnPatch  func(p kube.Pod)
	OnDelete func(name string)
}

// New starts a fake API server for namespace, which wants token.
func New(t testing.TB, namespace, token string) *Server {
	s := &Server{Namespace: namespace, Token: token, PageSize: 500,
		pods: map[string]*kube.Pod{}, secrets: map[string]*kube.Secret{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Client is a kube client for the server.
func (s *Server) Client() *kube.Client {
	return &kube.Client{Server: s.URL, Namespace: s.Namespace, Token: s.Token, HTTPClient: s.Server.Client()}
}

// Pod returns a copy of pod name, or nil.
func (s *Server) Pod(name string) *kube.Pod {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pods[name]
	if p == nil {
		return nil
	}
	c := clone(p)
	return &c
}

// Pods lists the pods' names.
func (s *Server) Pods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.pods))
}

// Secret returns a copy of Secret name, or nil.
func (s *Server) Secret(name string) *kube.Secret {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec := s.secrets[name]
	if sec == nil {
		return nil
	}
	c := clone(sec)
	return &c
}

// Secrets lists the Secrets' names.
func (s *Server) Secrets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.secrets))
}

// Calls returns the requests made so far.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// SetStatus sets pod name's status, as a kubelet would.
func (s *Server) SetStatus(name string, st kube.PodStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pods[name]; p != nil {
		p.Status = clone(&st)
		s.bump(&p.Metadata)
	}
}

// PutPod stores p as it is, as another client would.
func (s *Server) PutPod(p kube.Pod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := clone(&p)
	s.bump(&c.Metadata)
	s.pods[p.Metadata.Name] = &c
}

func clone[T any](v *T) T {
	raw, _ := json.Marshal(v)
	var out T
	_ = json.Unmarshal(raw, &out)
	return out
}

func (s *Server) bump(m *kube.ObjectMeta) {
	s.version++
	m.ResourceVersion = strconv.Itoa(s.version)
}

func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(kube.Status{Kind: "Status", Status: "Failure", Code: code, Reason: reason, Message: msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// matches reports whether labels satisfy a selector of key=value terms.
func matches(labels map[string]string, selector string) bool {
	if selector == "" {
		return true
	}
	for _, term := range strings.Split(selector, ",") {
		k, v, _ := strings.Cut(term, "=")
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		writeStatus(w, http.StatusUnauthorized, "Unauthorized", "")
		return
	}
	prefix := "/api/v1/namespaces/" + s.Namespace + "/"
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		writeStatus(w, http.StatusForbidden, "Forbidden", "outside the namespace")
		return
	}
	resource, name, _ := strings.Cut(rest, "/")
	s.mu.Lock()
	s.calls = append(s.calls, strings.TrimSuffix(r.Method+" "+resource+"/"+name, "/"))
	s.mu.Unlock()
	switch resource {
	case "pods":
		s.servePods(w, r, name)
	case "secrets":
		s.serveSecrets(w, r, name)
	default:
		writeStatus(w, http.StatusNotFound, "NotFound", resource)
	}
}

// page returns one page of the sorted names, after the continue token.
func (s *Server) page(names []string, r *http.Request) ([]string, string) {
	slices.Sort(names)
	start := 0
	if c := r.URL.Query().Get("continue"); c != "" {
		start, _ = strconv.Atoi(c)
	}
	end := min(start+s.PageSize, len(names))
	if start > end {
		start = end
	}
	next := ""
	if end < len(names) {
		next = strconv.Itoa(end)
	}
	return names[start:end], next
}

func (s *Server) servePods(w http.ResponseWriter, r *http.Request, name string) {
	switch {
	case name == "" && r.Method == http.MethodGet:
		s.mu.Lock()
		var names []string
		for n, p := range s.pods {
			if matches(p.Metadata.Labels, r.URL.Query().Get("labelSelector")) {
				names = append(names, n)
			}
		}
		names, next := s.page(names, r)
		list := kube.PodList{Metadata: kube.ListMeta{Continue: next}, Items: []kube.Pod{}}
		for _, n := range names {
			list.Items = append(list.Items, clone(s.pods[n]))
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, list)
	case name == "" && r.Method == http.MethodPost:
		var p kube.Pod
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		s.mu.Lock()
		if s.pods[p.Metadata.Name] != nil {
			s.mu.Unlock()
			writeStatus(w, http.StatusConflict, "AlreadyExists", "pod "+p.Metadata.Name+" exists")
			return
		}
		now := time.Now().UTC().Truncate(time.Second)
		p.Metadata.Namespace, p.Metadata.CreationTimestamp = s.Namespace, &now
		p.Status = kube.PodStatus{Phase: kube.PodPending}
		s.bump(&p.Metadata)
		s.pods[p.Metadata.Name] = &p
		c := clone(&p)
		on := s.OnCreate
		s.mu.Unlock()
		writeJSON(w, http.StatusCreated, c)
		if on != nil {
			on(c)
		}
	case r.Method == http.MethodGet:
		if p := s.Pod(name); p != nil {
			writeJSON(w, http.StatusOK, p)
			return
		}
		writeStatus(w, http.StatusNotFound, "NotFound", "pod "+name)
	case r.Method == http.MethodPatch:
		if r.Header.Get("Content-Type") != "application/merge-patch+json" {
			writeStatus(w, http.StatusUnsupportedMediaType, "UnsupportedMediaType", r.Header.Get("Content-Type"))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var patch map[string]any
		if err := json.Unmarshal(raw, &patch); err != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		s.mu.Lock()
		if s.FailPatches > 0 {
			s.FailPatches--
			s.mu.Unlock()
			writeStatus(w, http.StatusInternalServerError, "InternalError", "etcd is busy")
			return
		}
		p := s.pods[name]
		if p == nil {
			s.mu.Unlock()
			writeStatus(w, http.StatusNotFound, "NotFound", "pod "+name)
			return
		}
		var doc map[string]any
		cur, _ := json.Marshal(p)
		_ = json.Unmarshal(cur, &doc)
		merged, _ := json.Marshal(mergePatch(doc, patch))
		var np kube.Pod
		_ = json.Unmarshal(merged, &np)
		s.bump(&np.Metadata)
		s.pods[name] = &np
		c := clone(&np)
		on := s.OnPatch
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, c)
		if on != nil {
			on(c)
		}
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		_, ok := s.pods[name]
		delete(s.pods, name)
		on := s.OnDelete
		s.mu.Unlock()
		if !ok {
			writeStatus(w, http.StatusNotFound, "NotFound", "pod "+name)
			return
		}
		writeJSON(w, http.StatusOK, kube.Status{Status: "Success"})
		if on != nil {
			on(name)
		}
	default:
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// mergePatch applies an RFC 7386 merge patch.
func mergePatch(doc, patch map[string]any) map[string]any {
	if doc == nil {
		doc = map[string]any{}
	}
	for k, v := range patch {
		if v == nil {
			delete(doc, k)
			continue
		}
		if pm, ok := v.(map[string]any); ok {
			dm, _ := doc[k].(map[string]any)
			doc[k] = mergePatch(dm, pm)
			continue
		}
		doc[k] = v
	}
	return doc
}

func (s *Server) serveSecrets(w http.ResponseWriter, r *http.Request, name string) {
	switch {
	case name == "" && r.Method == http.MethodGet:
		s.mu.Lock()
		var names []string
		for n, sec := range s.secrets {
			if matches(sec.Metadata.Labels, r.URL.Query().Get("labelSelector")) {
				names = append(names, n)
			}
		}
		names, next := s.page(names, r)
		list := kube.SecretList{Metadata: kube.ListMeta{Continue: next}, Items: []kube.Secret{}}
		for _, n := range names {
			list.Items = append(list.Items, clone(s.secrets[n]))
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, list)
	case name == "" && r.Method == http.MethodPost:
		var sec kube.Secret
		if err := json.NewDecoder(r.Body).Decode(&sec); err != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.secrets[sec.Metadata.Name] != nil {
			writeStatus(w, http.StatusConflict, "AlreadyExists", "secret "+sec.Metadata.Name+" exists")
			return
		}
		sec.Metadata.Namespace = s.Namespace
		s.bump(&sec.Metadata)
		s.secrets[sec.Metadata.Name] = &sec
		writeJSON(w, http.StatusCreated, clone(&sec))
	case r.Method == http.MethodGet:
		if sec := s.Secret(name); sec != nil {
			writeJSON(w, http.StatusOK, sec)
			return
		}
		writeStatus(w, http.StatusNotFound, "NotFound", "secret "+name)
	case r.Method == http.MethodPut:
		var sec kube.Secret
		if err := json.NewDecoder(r.Body).Decode(&sec); err != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.secrets[name]
		switch {
		case cur == nil:
			writeStatus(w, http.StatusNotFound, "NotFound", "secret "+name)
			return
		case sec.Metadata.ResourceVersion != cur.Metadata.ResourceVersion:
			writeStatus(w, http.StatusConflict, "Conflict", fmt.Sprintf("secret %s was changed (version %s, not %s)",
				name, cur.Metadata.ResourceVersion, sec.Metadata.ResourceVersion))
			return
		}
		s.bump(&sec.Metadata)
		s.secrets[name] = &sec
		writeJSON(w, http.StatusOK, clone(&sec))
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.secrets[name] == nil {
			writeStatus(w, http.StatusNotFound, "NotFound", "secret "+name)
			return
		}
		delete(s.secrets, name)
		writeJSON(w, http.StatusOK, kube.Status{Status: "Success"})
	default:
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// FailNextPatches makes the next n pod patches fail.
func (s *Server) FailNextPatches(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.FailPatches = n
}

// DeletePod removes pod name, as another client would.
func (s *Server) DeletePod(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pods, name)
}

// BumpSecret changes Secret name's resourceVersion, as another writer
// would, so the next update of the old version conflicts.
func (s *Server) BumpSecret(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sec := s.secrets[name]; sec != nil {
		s.bump(&sec.Metadata)
	}
}
