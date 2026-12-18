# The suite imports its test images (hack/e2e-tenant-images.sh) into the
# containerd of the host it runs on. On a cluster of more hosts the pods of
# the steps also start on the other hosts (the replicas of a Container, the
# pods of storage_parallel_delete, the object storage jobs), and an offline
# host cannot pull them: ImagePullBackOff. node_images_import imports the
# archives on every other Ready Node through a privileged pod that runs the
# image of the Fabric DaemonSet fabric-cni (present on every Node) and enters
# the host; k0s ctr reads each archive from the exec stream.

node_images_pod() {
  echo "e2e-images-$1"
}

# node_images_targets SELF: the Ready Nodes other than SELF.
node_images_targets() {
  kubectl get nodes -o json | jq -r --arg self "$1" '.items[]
    | select(.metadata.name != $self)
    | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
    | .metadata.name'
}

node_images_pod_spec() {
  local pod=$1 node=$2 image=$3
  cat <<POD
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  namespace: kube-system
  labels:
    app.kubernetes.io/name: e2e-node-images
spec:
  nodeName: $node
  hostPID: true
  restartPolicy: Never
  terminationGracePeriodSeconds: 0
  tolerations:
    - operator: Exists
  containers:
    - name: import
      image: $image
      imagePullPolicy: IfNotPresent
      command: ["sleep", "1800"]
      securityContext:
        privileged: true
POD
}

node_images_delete() {
  kubectl -n kube-system delete pod "$1" --ignore-not-found --wait=true --timeout=120s
}

# node_images_import ARCHIVE...: import the image archives into the
# containerd of every other Ready Node.
node_images_import() {
  local self targets image node pod archive
  self=$(hostname | tr '[:upper:]' '[:lower:]')
  targets=$(node_images_targets "$self") || return 1
  [ -n "$targets" ] || return 0
  image=$(kubectl -n kube-system get daemonset fabric-cni -o jsonpath='{.spec.template.spec.containers[0].image}') || return 1
  if [ -z "$image" ]; then
    echo "node_images_import: daemonset/fabric-cni has no image" >&2
    return 1
  fi
  for node in $targets; do
    pod=$(node_images_pod "$node")
    node_images_pod_spec "$pod" "$node" "$image" | kubectl apply -f - || return 1
    if ! kubectl -n kube-system wait --for=condition=Ready "pod/$pod" --timeout=180s; then
      node_images_delete "$pod" || true
      return 1
    fi
    for archive in "$@"; do
      echo "--- import $(basename "$archive") on $node"
      if ! kubectl -n kube-system exec -i "$pod" -- nsenter -t 1 -m -u -i -n -- \
        /usr/local/bin/k0s ctr --namespace k8s.io images import - <"$archive"; then
        echo "node_images_import: could not import $archive on $node" >&2
        node_images_delete "$pod" || true
        return 1
      fi
    done
    node_images_delete "$pod" || return 1
  done
}
