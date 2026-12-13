#!/bin/sh
# Starts k3s in Docker for the site agent's Kubernetes end-to-end test
# (TestSiteAgentKubernetesOnK3s in webapi/httpserver), with the agent's
# image built and imported, a namespace, the agent's ServiceAccount and
# Role from `kubernetes manifest`, and a token for it. Prints the
# variables the test reads. Needs docker and kubectl.
#
#   eval "$(hack/site-agent-k3s.sh)"
#   (cd webapi && GOWORK=off go test ./httpserver -run TestSiteAgentKubernetesOnK3s -v)
#   docker rm -f site-agent-k3s
set -eu
NAME=${NAME:-site-agent-k3s}
K3S_IMAGE=${K3S_IMAGE:-rancher/k3s:v1.37.2-k3s1}
JOB_IMAGE=${JOB_IMAGE:-docker.io/library/busybox:1.37}
AGENT_IMAGE=docker.io/library/htcondor-site-agent:test
NS=jobs
ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIR=$(mktemp -d)

docker build -q --build-arg GO_VERSION="$(tr -d '[:space:]' < "$ROOT/.go-version")" \
	-f "$ROOT/Dockerfile.site-agent" -t "$AGENT_IMAGE" "$ROOT" >&2
docker image inspect "$JOB_IMAGE" >/dev/null 2>&1 || docker pull "$JOB_IMAGE" >&2
docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --name "$NAME" --privileged -p 127.0.0.1::6443 "$K3S_IMAGE" server \
	--disable=traefik --disable=metrics-server --disable=servicelb --disable-cloud-controller >/dev/null
PORT=$(docker port "$NAME" 6443/tcp | head -1 | cut -d: -f2)
i=0
until docker exec "$NAME" cat /etc/rancher/k3s/k3s.yaml > "$DIR/kubeconfig" 2>/dev/null && grep -q server: "$DIR/kubeconfig"; do
	i=$((i + 1)); [ $i -lt 120 ] || { echo "k3s wrote no kubeconfig" >&2; exit 1; }; sleep 1
done
sed "s#https://127.0.0.1:6443#https://127.0.0.1:$PORT#" "$DIR/kubeconfig" > "$DIR/kubeconfig.local"
KUBECONFIG=$DIR/kubeconfig.local
export KUBECONFIG
i=0
until kubectl get sa default -n default >/dev/null 2>&1 && kubectl get nodes 2>/dev/null | grep -q ' Ready'; do
	i=$((i + 1)); [ $i -lt 120 ] || { echo "k3s never became ready" >&2; exit 1; }; sleep 1
done
for img in "$AGENT_IMAGE" "$JOB_IMAGE"; do
	docker save "$img" | docker exec -i "$NAME" ctr -n k8s.io images import - >/dev/null
done
kubectl create namespace "$NS" >/dev/null
# The whole manifest goes in. The test runs its own agent outside the
# cluster with the ServiceAccount's token; the Deployment's agent, never
# enrolled, waits.
(cd "$ROOT/siteagent" && GOWORK=off go run ./cmd/htcondor-site-agent kubernetes manifest \
	--server https://ap.example.org --namespace "$NS" --image "$AGENT_IMAGE") | kubectl apply -f - >&2
kubectl -n "$NS" create token htcondor-site-agent --duration=4h > "$DIR/token"
kubectl config view --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$DIR/ca.crt"
cat <<VARS
export SITE_AGENT_K3S_API=https://127.0.0.1:$PORT
export SITE_AGENT_K3S_TOKEN_FILE=$DIR/token
export SITE_AGENT_K3S_CA_FILE=$DIR/ca.crt
export SITE_AGENT_K3S_NAMESPACE=$NS
export SITE_AGENT_K3S_STAGER_IMAGE=$AGENT_IMAGE
export SITE_AGENT_K3S_JOB_IMAGE=$JOB_IMAGE
export SITE_AGENT_K3S_POD_HOST=host.docker.internal
export SITE_AGENT_K3S_KUBECONFIG=$KUBECONFIG
VARS
