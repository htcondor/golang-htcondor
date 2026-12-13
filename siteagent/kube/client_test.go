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

package kube_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/siteagent/kube"
	"github.com/htcondor/golang-htcondor/siteagent/kube/kubetest"
)

func pod(name string, labels map[string]string) *kube.Pod {
	return &kube.Pod{Metadata: kube.ObjectMeta{Name: name, Labels: labels},
		Spec: kube.PodSpec{RestartPolicy: "Never", Containers: []kube.Container{{Name: "job", Image: "busybox"}}}}
}

// Pods: created, read, listed by label across pages, patched by merge,
// deleted, and a second create of a name is told apart.
func TestPods(t *testing.T) {
	srv := kubetest.New(t, "ns1", "tok")
	srv.PageSize = 2
	c := srv.Client()
	ctx := t.Context()
	for i := range 5 {
		lab := map[string]string{"app": "a"}
		if i == 4 {
			lab["app"] = "b"
		}
		if _, err := c.CreatePod(ctx, pod(fmt.Sprintf("p%d", i), lab)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.CreatePod(ctx, pod("p0", nil)); !kube.IsAlreadyExists(err) || kube.IsConflict(err) {
		t.Fatalf("second create: %v", err)
	}
	list, err := c.ListPods(ctx, "app=a")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range list {
		names = append(names, p.Metadata.Name)
	}
	if !slices.Equal(names, []string{"p0", "p1", "p2", "p3"}) {
		t.Fatalf("listed %v", names)
	}
	if err := c.PatchPod(ctx, "p1", map[string]any{"metadata": map[string]any{"annotations": map[string]string{"x": "y"}}}); err != nil {
		t.Fatal(err)
	}
	p, err := c.GetPod(ctx, "p1")
	if err != nil || p.Metadata.Annotations["x"] != "y" || p.Metadata.Labels["app"] != "a" || p.Spec.Containers[0].Image != "busybox" {
		t.Fatalf("patched: %+v %v", p, err)
	}
	if err := c.DeletePod(ctx, "p1", 0); err != nil {
		t.Fatal(err)
	}
	if err := c.DeletePod(ctx, "p1", 0); err != nil {
		t.Fatalf("deleting a pod already gone: %v", err)
	}
	if _, err := c.GetPod(ctx, "p1"); !kube.IsNotFound(err) {
		t.Fatalf("get of a deleted pod: %v", err)
	}
	if err := c.PatchPod(ctx, "p1", map[string]any{}); !kube.IsNotFound(err) {
		t.Fatalf("patch of a deleted pod: %v", err)
	}
}

// Secrets: an update of a version changed since it was read is a
// conflict; the bytes round-trip through base64.
func TestSecrets(t *testing.T) {
	srv := kubetest.New(t, "ns1", "tok")
	c := srv.Client()
	ctx := t.Context()
	s, err := c.CreateSecret(ctx, &kube.Secret{Metadata: kube.ObjectMeta{Name: "s1", Labels: map[string]string{"j": "1"}},
		Data: map[string][]byte{"k": {0, 1, 2, 'x'}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.GetSecret(ctx, "s1")
	if err != nil || string(got.Data["k"]) != "\x00\x01\x02x" {
		t.Fatalf("read back %+v %v", got, err)
	}
	srv.BumpSecret("s1")
	s.Data["k"] = []byte("new")
	if _, err := c.UpdateSecret(ctx, s); !kube.IsConflict(err) || kube.IsAlreadyExists(err) {
		t.Fatalf("stale update: %v", err)
	}
	got, _ = c.GetSecret(ctx, "s1")
	got.Data["k"] = []byte("new")
	if _, err := c.UpdateSecret(ctx, got); err != nil {
		t.Fatal(err)
	}
	if list, err := c.ListSecrets(ctx, "j=1"); err != nil || len(list) != 1 || string(list[0].Data["k"]) != "new" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := c.DeleteSecret(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSecret(ctx, "s1"); err != nil {
		t.Fatalf("deleting a Secret already gone: %v", err)
	}
}

// The token is read from its file for every request, so a rotated
// ServiceAccount token is used as soon as the kubelet writes it; a
// refusal carries the API server's reason.
func TestTokenFileAndErrors(t *testing.T) {
	srv := kubetest.New(t, "ns1", "first")
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &kube.Client{Server: srv.URL, Namespace: "ns1", TokenFile: tokFile, HTTPClient: srv.Client().HTTPClient}
	ctx := t.Context()
	if _, err := c.ListPods(ctx, ""); err != nil {
		t.Fatal(err)
	}
	srv.Token = "second"
	_, err := c.ListPods(ctx, "")
	var ke *kube.Error
	if !errors.As(err, &ke) || ke.Code != http.StatusUnauthorized {
		t.Fatalf("with the old token: %v", err)
	}
	if err := os.WriteFile(tokFile, []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListPods(ctx, ""); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	// Another namespace is not reached.
	other := &kube.Client{Server: srv.URL, Namespace: "ns2", Token: "second", HTTPClient: srv.Client().HTTPClient}
	if _, err := other.ListPods(ctx, ""); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("another namespace: %v", err)
	}
}

// New takes the server, namespace and CA from the pod's ServiceAccount
// when none are given, and refuses a CA file with no certificate.
func TestNewFromConfig(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(kube.PodList{})
	}))
	defer ts.Close()
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.crt")
	_ = os.WriteFile(bad, []byte("not a certificate"), 0o600)
	if _, err := kube.New(kube.Config{Server: ts.URL, Namespace: "n", CAFile: bad, TokenFile: bad}); err == nil {
		t.Fatal("a CA file with no certificate was taken")
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := kube.New(kube.Config{Namespace: "n"}); err == nil || !strings.Contains(err.Error(), "not running in a Kubernetes pod") {
		t.Fatalf("no server outside a pod: %v", err)
	}
	c, err := kube.New(kube.Config{Server: ts.URL, Namespace: "n", Insecure: true, TokenFile: bad})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListPods(t.Context(), ""); err != nil {
		t.Fatalf("list: %v", err)
	}
}
