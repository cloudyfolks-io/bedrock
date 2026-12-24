#!/usr/bin/env bash
set -euo pipefail

cluster=bedrock-e2e
image=ghcr.io/cloudyfolks-io/bedrock:dev
tmpdir=$(mktemp -d)
crane=${CRANE:-crane}

retry() {
  local attempts=$1 i code=1
  shift
  for i in $(seq 1 "$attempts"); do
    "$@" && return 0
    code=$?
    sleep "$((i * 2))"
  done
  return "$code"
}

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    kubectl -n bedrock-system logs deploy/bedrock-operator --tail=200 || true
    kubectl get setting,host -o yaml || true
    kubectl get cluster.platform.cloudyfolks.io -o yaml || true
  fi
  rm -rf "$tmpdir"
  kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
}
trap cleanup EXIT

kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
# The minor version of Kubernetes that Bedrock installs. The digest is from the release notes of kind v0.33.0.
node_image=kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
kind create cluster --name "$cluster" --image "$node_image" --wait 120s
make release VERSION=dev RELEASE_CONFIG=hack/e2e/components-kind.yaml
arch=$(docker version --format '{{.Server.Arch}}')
# The files that the build stage would make are here already: give them in its place.
mkdir -p "$tmpdir/build/src/dist"
cp "dist/bedrock-dev-linux-$arch" "$tmpdir/build/bedrock"
cp -R dist/release "$tmpdir/build/src/dist/release"
chmod -R a+rX "$tmpdir/build"
docker build -t "$image" --build-context "build=$tmpdir/build" -f Containerfile .
kind load docker-image "$image" --name "$cluster"
while read -r ref || [ -n "$ref" ]; do
  [ -z "$ref" ] && continue
  [ "$ref" = "$image" ] && continue
  retry 3 "$crane" pull --platform "linux/$arch" "$ref" "$tmpdir/image.tar"
  kind load image-archive "$tmpdir/image.tar" --name "$cluster"
done < dist/release/images.txt

kubectl apply --server-side -f charts/kube-prometheus-stack/charts/crds/crds/crd-servicemonitors.yaml
kubectl apply -f manifests/00-crds
kubectl apply -f manifests/85-authn/00-namespace.yaml
kubectl apply -f manifests/90-bedrock
kubectl -n bedrock-system rollout status deployment/bedrock-operator --timeout=120s

wait_for_resource() {
  local resource=$1
  local timeout=$2
  local waited=0
  until kubectl get "$resource" >/dev/null 2>&1; do
    waited=$((waited + 1))
    if [ "$waited" -ge "$timeout" ]; then
      return 1
    fi
    sleep 1
  done
}

wait_for_resource setting/platform.tls-mode 60
kubectl wait --for=jsonpath='{.status.default}'=SelfSigned setting/platform.tls-mode --timeout=60s

kubectl apply -f - <<EOF2
apiVersion: platform.cloudyfolks.io/v1alpha1
kind: Cluster
metadata:
  name: cluster
spec:
  api:
    vip: 10.0.0.10
    vipMode: arp
EOF2
wait_for_resource cluster.platform.cloudyfolks.io/cluster 60
kubectl wait --for=jsonpath='{.status.version}'=dev cluster.platform.cloudyfolks.io/cluster --timeout=900s
kubectl wait --for=condition=Available cluster.platform.cloudyfolks.io/cluster --timeout=60s
kubectl -n cert-manager rollout status deployment/cert-manager --timeout=120s
kubectl -n cert-manager rollout status deployment/cert-manager-webhook --timeout=120s
kubectl wait --for=jsonpath='{.status.version}' addon.platform.cloudyfolks.io/monitoring --timeout=300s
kubectl -n kube-system rollout status deployment/monitoring-metrics-server --timeout=120s
inventory=$(kubectl -n bedrock-system get configmap bedrock-release-inventory -o jsonpath='{.data.objects}')
grep -q cert-manager <<<"$inventory"
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.release.version}' | grep -qx dev

node=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
kubectl apply -f - <<EOF2
apiVersion: platform.cloudyfolks.io/v1alpha1
kind: Host
metadata:
  name: ${node}
spec:
  roles: [control-plane, ceph-osd, workload]
EOF2
kubectl wait --for=condition=Ready "host/${node}" --timeout=60s
kubectl get node "$node" -o jsonpath='{.metadata.labels}' | grep -q 'role-ceph-osd'

echo "e2e-kind passed"
