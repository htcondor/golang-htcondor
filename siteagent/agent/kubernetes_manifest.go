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

package agent

// `kubernetes manifest`: the manifests that run the agent in a
// namespace, for the person to apply with their own kubectl. The agent
// gets a ServiceAccount allowed pods and Secrets in that namespace and
// nothing else, a claim for its state, and a one-replica Deployment.

import (
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"text/template"
)

// AgentImageRepository is where the agent's image is published.
const AgentImageRepository = "ghcr.io/htcondor/golang-htcondor/site-agent"

// DefaultAgentImage is this build's own image.
func DefaultAgentImage() string {
	v := ReportedVersion()
	if v == "dev" || strings.HasPrefix(v, "0.0.0-") {
		return AgentImageRepository + ":devel"
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	return AgentImageRepository + ":" + v
}

// agentStateDir is where the agent's state claim is mounted; HOME
// there keeps its credentials and state on the claim.
const agentStateDir = "/var/lib/htcondor-site-agent"

var (
	dnsLabel      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	quantityValue = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$`)
)

type manifestValues struct {
	Server, Namespace, Image, DefaultImage, StorageSize, StorageClass, Name string
	// JobUser is run's --job-user, as given.
	JobUser string
}

var manifestTemplate = template.Must(template.New("manifest").Parse(`# The HTCondor site agent, running jobs from {{.Server}} as pods
# in {{if .Namespace}}namespace {{.Namespace}}{{else}}the current namespace{{end}}. Apply with your own kubectl, then enroll:
#
#   kubectl apply -f this-file.yaml
#   kubectl exec -it deploy/{{.Name}} -- {{.Command}} enroll --server {{.Server}}
#
# Until it is enrolled the agent waits, and says so in its log.
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{.Name}}{{.NS}}
  labels:
    app.kubernetes.io/name: {{.Name}}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{.Name}}{{.NS}}
  labels:
    app.kubernetes.io/name: {{.Name}}
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["create", "get", "list", "patch", "delete"]
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["create", "get", "list", "update", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{.Name}}{{.NS}}
  labels:
    app.kubernetes.io/name: {{.Name}}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{.Name}}
subjects:
  - kind: ServiceAccount
    name: {{.Name}}{{if .Namespace}}
    namespace: {{.Namespace}}{{end}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: {{.Name}}-state{{.NS}}
  labels:
    app.kubernetes.io/name: {{.Name}}
spec:
  accessModes: ["ReadWriteOnce"]{{if .StorageClass}}
  storageClassName: {{.StorageClass}}{{end}}
  resources:
    requests:
      storage: {{.StorageSize}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.Name}}{{.NS}}
  labels:
    app.kubernetes.io/name: {{.Name}}
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: {{.Name}}
  template:
    metadata:
      labels:
        app.kubernetes.io/name: {{.Name}}
    spec:
      serviceAccountName: {{.Name}}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: agent
          image: {{.Image}}
          args:
            - run
            - --batch-system
            - kubernetes
            - --stager-image
            - {{.Image}}{{if .DefaultImage}}
            - --default-image
            - {{.DefaultImage}}{{end}}{{if .JobUser}}
            - --job-user
            - "{{.JobUser}}"{{end}}
          env:
            - name: HOME
              value: {{.StateDir}}
          volumeMounts:
            - name: state
              mountPath: {{.StateDir}}
          resources:
            requests:
              cpu: 50m
              memory: 64Mi
            limits:
              memory: 512Mi
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
      volumes:
        - name: state
          persistentVolumeClaim:
            claimName: {{.Name}}-state
`))

// writeManifest writes the manifests for v.
func writeManifest(out io.Writer, v manifestValues) error {
	data := struct {
		manifestValues
		NS, Command, StateDir string
	}{manifestValues: v, Command: "/htcondor-site-agent", StateDir: agentStateDir}
	if v.Namespace != "" {
		data.NS = "\n  namespace: " + v.Namespace
	}
	return manifestTemplate.Execute(out, data)
}

// kubernetesCommand runs `kubernetes manifest`.
func kubernetesCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "manifest" {
		_, _ = fmt.Fprintf(stderr, "Usage: %s kubernetes manifest --server URL [--namespace NS] [--default-image IMAGE]\n", commandName)
		return exitUsage
	}
	fs := flag.NewFlagSet(commandName+" kubernetes manifest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	v := manifestValues{Name: "htcondor-site-agent"}
	fs.StringVar(&v.Server, "server", "", "the HTCondor API server's URL")
	fs.StringVar(&v.Namespace, "namespace", "", "the namespace to run in (default: kubectl's current one)")
	fs.StringVar(&v.Image, "image", DefaultAgentImage(), "the agent's image, which also runs each job's stage-in and stage-out")
	fs.StringVar(&v.DefaultImage, "default-image", "", "the image to run jobs that name none (+remote_k8s_image)")
	fs.StringVar(&v.StorageSize, "storage-size", "1Gi", "the size of the agent's state claim")
	fs.StringVar(&v.StorageClass, "storage-class", "", "the storage class of the agent's state claim (default: the cluster's)")
	fs.StringVar(&v.JobUser, "job-user", "", "run each job, and its stage-in and stage-out, as this user: UID, UID:GID, "+
		"or stager (65532), with the pod's fsGroup the GID (default: the job's image's user)")
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s kubernetes manifest: unexpected argument %q\n", commandName, fs.Arg(0))
		return exitUsage
	}
	if err := v.check(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s kubernetes manifest: %v\n", commandName, err)
		return exitUsage
	}
	if err := writeManifest(stdout, v); err != nil {
		return fail(stderr, err)
	}
	return exitOK
}

func (v *manifestValues) check() error {
	if v.Server == "" {
		return fmt.Errorf("--server is required")
	}
	srv, err := NormalizeServer(v.Server)
	if err != nil {
		return err
	}
	v.Server = srv
	switch {
	case v.Namespace != "" && !dnsLabel.MatchString(v.Namespace):
		return fmt.Errorf("--namespace %q is not a namespace name", v.Namespace)
	case !imageRef.MatchString(v.Image):
		return fmt.Errorf("--image %q is not an image reference", v.Image)
	case v.DefaultImage != "" && !imageRef.MatchString(v.DefaultImage):
		return fmt.Errorf("--default-image %q is not an image reference", v.DefaultImage)
	case !quantityValue.MatchString(v.StorageSize):
		return fmt.Errorf("--storage-size %q is not a size (1Gi)", v.StorageSize)
	case v.StorageClass != "" && !dnsSubdomain.MatchString(v.StorageClass):
		return fmt.Errorf("--storage-class %q is not a storage class name", v.StorageClass)
	}
	if v.JobUser != "" {
		if _, _, err := ParseJobUser(v.JobUser); err != nil {
			return err
		}
	}
	return nil
}

var (
	imageRef     = regexp.MustCompile(`^[a-z0-9][A-Za-z0-9._/:@-]{0,511}$`)
	dnsSubdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)
