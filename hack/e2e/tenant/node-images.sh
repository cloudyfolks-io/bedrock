# The suite imports its test images (hack/e2e-tenant-images.sh) into the
# containerd of the host it runs on. On a cluster of more hosts the pods of
# the steps also start on the other hosts (the replicas of a Container, the
# pods of storage_parallel_delete, the object storage jobs), and an offline
# host cannot pull them: ImagePullBackOff. node_images_import imports the
# archives on every other Ready Node through a privileged pod that runs the
# image of the Fabric DaemonSet fabric-cni (present on every Node) and enters
# the host; k0s ctr reads each archive from the exec stream.
#
# A Container pulls its image at every start, also when the host has it: else
# a project could run a private image that another one left there. So
# node_images_serve gives every host a registry on localhost with the images
# of the Containers, and containerd asks it for docker.io. A host with a
# docker.io mirror of its own keeps it and pulls from there.

node_images_registry_image=docker.io/library/registry:3
node_images_registry=127.0.0.1:5099
node_images_hosts_dir=/etc/k0s/containerd.d/certs.d/docker.io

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

node_images_registry_spec() {
  cat <<REGISTRY
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: e2e-registry
  namespace: kube-system
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: e2e-registry
  template:
    metadata:
      labels:
        app.kubernetes.io/name: e2e-registry
    spec:
      hostNetwork: true
      # An evicted registry comes back empty.
      priorityClassName: system-node-critical
      terminationGracePeriodSeconds: 0
      tolerations:
        - operator: Exists
      containers:
        - name: registry
          image: $node_images_registry_image
          imagePullPolicy: IfNotPresent
          env:
            - name: REGISTRY_HTTP_ADDR
              value: $node_images_registry
            - name: REGISTRY_HTTP_DEBUG_ADDR
              value: 127.0.0.1:5098
          readinessProbe:
            httpGet:
              host: 127.0.0.1
              port: 5099
              path: /v2/
            periodSeconds: 2
          volumeMounts:
            - name: data
              mountPath: /var/lib/registry
      volumes:
        - name: data
          emptyDir: {}
REGISTRY
}

# node_images_serve_script IMAGE...: what each host runs to fill its registry
# and to ask it for docker.io.
node_images_serve_script() {
  local image
  echo "set -e"
  echo "if [ -e $node_images_hosts_dir ] && ! grep -qs $node_images_registry $node_images_hosts_dir/hosts.toml; then"
  echo "  echo 'docker.io has a mirror already, it stays: $node_images_hosts_dir' >&2; exit 0"
  echo "fi"
  for image in "$@"; do
    echo "/usr/local/bin/k0s ctr --namespace k8s.io images push --plain-http $node_images_registry/${image#docker.io/} $image >/dev/null"
  done
  echo "mkdir -p $node_images_hosts_dir"
  echo "echo 'server = \"http://$node_images_registry\"' >$node_images_hosts_dir/hosts.toml"
}

# node_images_serve IMAGE...: serve the images, which every host has already,
# from a registry on each host. All are images of docker.io.
node_images_serve() {
  local script
  restore_record node-images/registry node_images_unserve
  node_images_registry_spec | kubectl apply -f - || return 1
  kubectl -n kube-system rollout status daemonset/e2e-registry --timeout=180s || return 1
  script=$(node_images_serve_script "$@")
  bash -c "$script" || return 1
  node_images_each_other node_images_run "$script"
}

# node_images_unserve: the mirror entries go first. One that stays without its
# registry breaks every pull from docker.io on that host.
node_images_unserve() {
  local status=0 script="if grep -qs $node_images_registry $node_images_hosts_dir/hosts.toml; then rm -r $node_images_hosts_dir; fi"
  bash -c "$script" || status=1
  node_images_each_other node_images_run "$script" || status=1
  kubectl -n kube-system delete daemonset e2e-registry --ignore-not-found --wait=true --timeout=120s || status=1
  return "$status"
}

# node_images_enter POD COMMAND...: run a command on the host of the pod.
node_images_enter() {
  local pod=$1
  shift
  kubectl -n kube-system exec -i "$pod" -- nsenter -t 1 -m -u -i -n -- "$@"
}

node_images_run() {
  node_images_enter "$1" bash -c "$2" </dev/null
}

# node_images_import ARCHIVE...: import the image archives into the
# containerd of every other Ready Node.
node_images_import() {
  node_images_each_other node_images_import_archives "$@"
}

node_images_import_archives() {
  local pod=$1 archive
  shift
  for archive in "$@"; do
    echo "--- import $(basename "$archive") with $pod"
    if ! node_images_enter "$pod" /usr/local/bin/k0s ctr --namespace k8s.io images import - <"$archive"; then
      echo "node_images_import: could not import $archive with $pod" >&2
      return 1
    fi
  done
}

# node_images_each_other FUNCTION ARG...: call FUNCTION POD ARG... with a
# privileged pod on every other Ready Node, one after another.
node_images_each_other() {
  local self targets image node pod
  self=$(hostname | tr '[:upper:]' '[:lower:]')
  targets=$(node_images_targets "$self") || return 1
  [ -n "$targets" ] || return 0
  image=$(kubectl -n kube-system get daemonset fabric-cni -o jsonpath='{.spec.template.spec.containers[0].image}') || return 1
  if [ -z "$image" ]; then
    echo "node-images: daemonset/fabric-cni has no image" >&2
    return 1
  fi
  for node in $targets; do
    pod=$(node_images_pod "$node")
    node_images_pod_spec "$pod" "$node" "$image" | kubectl apply -f - || return 1
    if ! kubectl -n kube-system wait --for=condition=Ready "pod/$pod" --timeout=180s; then
      node_images_delete "$pod" || true
      return 1
    fi
    if ! "$1" "$pod" "${@:2}"; then
      node_images_delete "$pod" || true
      return 1
    fi
    node_images_delete "$pod" || return 1
  done
}
