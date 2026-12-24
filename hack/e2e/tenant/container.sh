container_proof_image=docker.io/library/busybox:1.37.0
container_proof_address=10.100.0.200
container_proof_operator=system:serviceaccount:bedrock-system:bedrock-operator

as_operator() {
  kubectl --as="$container_proof_operator" --as-group=system:masters "$@"
}

container_proof_annotations() {
  local group
  group=$(fabric_by_label security-groups SecurityGroup web -o jsonpath='{.items[0].metadata.name}')
  cat <<ANNOTATIONS
v1.multus-cni.io/default-network: $NS/default
default.$NS.fabric.cloudyfolks.io/port_security: "true"
default.$NS.fabric.cloudyfolks.io/security_groups: $group
default.$NS.fabric.cloudyfolks.io/ip_address: $container_proof_address
ANNOTATIONS
}

container_proof_exec_probe() {
  cat <<'PROBE'
    readinessProbe:
      exec:
        command: ["wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/"]
      periodSeconds: 3
PROBE
}

container_proof_http_probe() {
  cat <<'PROBE'
    readinessProbe:
      httpGet:
        path: /
        port: 8080
      periodSeconds: 3
PROBE
}

container_proof_pod_spec() {
  if [ -n "${2:-}" ]; then
    printf 'runtimeClassName: %s\n' "$2"
  fi
  cat <<SPEC
enableServiceLinks: false
automountServiceAccountToken: false
dnsPolicy: None
dnsConfig:
  nameservers: ["198.51.100.53"]
containers:
  - name: app
    image: $container_proof_image
    imagePullPolicy: IfNotPresent
    command: ["sh", "-c", "mkdir -p /www && echo proof-reply >/www/index.html && exec httpd -f -p 8080 -h /www"]
    ports:
      - containerPort: 8080
$1
SPEC
}

container_proof_pod() {
  cat <<POD
apiVersion: v1
kind: Pod
metadata:
  name: $1
  labels:
    proof: $1
  annotations:
$(container_proof_annotations | sed 's/^/    /')
spec:
$(container_proof_pod_spec "$2" | sed 's/^/  /')
POD
}

container_proof_deployment() {
  cat <<DEPLOYMENT
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $1
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      proof: $1
  template:
    metadata:
      labels:
        proof: $1
      annotations:
$(container_proof_annotations | sed 's/^/        /')
    spec:
$(container_proof_pod_spec "$2" "${3:-}" | sed 's/^/      /')
DEPLOYMENT
}

container_proof_runtime_pod() {
  cat <<POD
apiVersion: v1
kind: Pod
metadata:
  name: proof-kata
spec:
  runtimeClassName: kata
  restartPolicy: Never
  containers:
    - name: app
      image: docker.io/amazon/aws-cli:2.37.10
      imagePullPolicy: IfNotPresent
      command:
        - python3
        - -c
        - "import os; open('/data/f', 'w').close(); os.setxattr('/data/f', 'user.proof', b'1'); print('xattr', os.getxattr('/data/f', 'user.proof').decode())"
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      emptyDir: {}
POD
}

container_proof_vm_script() {
  cat <<SCRIPT
#!/bin/sh
{
  echo "PROOF-POD \$(wget -q -O- -T 5 http://$1:8080/)"
  echo "PROOF-VIP \$(wget -q -O- -T 5 http://$2:8080/)"
  echo "PROOF-DONE"
} > /dev/console
SCRIPT
}

container_proof_vm() {
  cat <<VM
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: proof-vm
spec:
  instanceType: u1.nano
  preference: cirros
  image:
    name: cirros
    scope: cluster
  rootDisk:
    sizeGi: 2
  networks:
    - subnetRef: default
      securityGroups: [web]
  cloudInit:
    userData: |
$(container_proof_vm_script "$1" "$2" | sed 's/^/      /')
  running: true
VM
}

container_proof_vip() {
  local subnet=$1
  cat <<VIP
apiVersion: fabric.cloudyfolks.io/v1
kind: Vip
metadata:
  name: proof-vip
  labels:
    bedrock.cloudyfolks.io/project: $PROJECT
spec:
  namespace: $NS
  subnet: $subnet
  type: switch_lb_vip
VIP
}

container_proof_rule() {
  cat <<RULE
apiVersion: fabric.cloudyfolks.io/v1
kind: SwitchLBRule
metadata:
  name: proof-rule
  labels:
    bedrock.cloudyfolks.io/project: $PROJECT
spec:
  vip: $1
  namespace: $NS
  selector: []
  endpoints: ["$container_proof_address"]
  ports:
    - name: http
      port: 8080
      targetPort: 8080
      protocol: TCP
RULE
}

container_proof_fabric_ip() {
  kubectl get ips.fabric.cloudyfolks.io -o json |
    jq -r --arg ns "$NS" --arg pod "$1" '.items[] | select(.spec.namespace == $ns and .spec.podName == $pod) | .metadata.labels["fabric.cloudyfolks.io/subnet"]'
}

container_proof_ready() {
  [ "$(kubectl -n "$NS" get pod "$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}

container_proof_vm_reported() {
  [[ "$(guest_console_log proof-vm)" == *PROOF-DONE* ]]
}

container_proof_vm_value() {
  guest_console_log proof-vm | tr -d '\r' | sed -n "s/.*PROOF-$1 //p" | sed 's/ *$//' | tail -1
}

container_proof_pod_checks() {
  local subnet vip
  container_proof_pod proof-pod "$(container_proof_exec_probe)" | as_operator -n "$NS" apply -f -
  retry_until 180 container_proof_ready proof-pod
  expect_equal "1" "$(kubectl -n "$NS" exec proof-pod -- sh -c "ip -o link show | grep -vc ' lo:'")" "pod interfaces"
  expect_contains "$(kubectl -n "$NS" exec proof-pod -- ip -4 -o addr show)" "$container_proof_address/" "pinned pod address"
  expect_equal "$container_proof_address" "$(kubectl -n "$NS" get pod proof-pod -o jsonpath='{.status.podIP}')" "pod ip in the status"
  subnet=$(fabric_by_label subnets Subnet default -o jsonpath='{.items[0].metadata.name}')
  expect_equal "$subnet" "$(container_proof_fabric_ip proof-pod)" "fabric ip object of the pod"
  container_proof_vip "$subnet" | kubectl apply -f -
  wait_not_empty 120 get vips.fabric.cloudyfolks.io proof-vip -o jsonpath='{.status.v4ip}'
  vip=$(kubectl get vips.fabric.cloudyfolks.io proof-vip -o jsonpath='{.status.v4ip}')
  container_proof_rule "$vip" | kubectl apply -f -
  retry_until 120 container_proof_rule_programmed
  container_proof_vm "$container_proof_address" "$vip" | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine proof-vm -o jsonpath='{.status.phase}'
  retry_until 300 container_proof_vm_reported
  expect_equal proof-reply "$(container_proof_vm_value POD)" "vm reaches the pod"
  expect_equal proof-reply "$(container_proof_vm_value VIP)" "vm reaches the pod through the switch load balancer"
}

container_proof_rule_programmed() {
  [ -n "$(kubectl get switch-lb-rules.fabric.cloudyfolks.io proof-rule -o jsonpath='{.status.service}')" ]
}

container_proof_deployment_checks() {
  container_proof_deployment proof-deploy "$(container_proof_exec_probe)" | as_operator -n "$NS" apply -f -
  wait_jsonpath 180 1 -n "$NS" get deployment proof-deploy -o jsonpath='{.status.availableReplicas}'
  expect_equal "$container_proof_address" "$(kubectl -n "$NS" get pods -l proof=proof-deploy -o jsonpath='{.items[0].status.podIP}')" "deployment pod address"
}

container_proof_probe_limit() {
  container_proof_pod proof-http "$(container_proof_http_probe)" | as_operator -n "$NS" apply -f -
  wait_jsonpath 120 Running -n "$NS" get pod proof-http -o jsonpath='{.status.phase}'
  sleep 45
  if container_proof_ready proof-http; then
    echo "a pod with an httpGet probe became Ready: the node reaches the pod network" >&2
    return 1
  fi
}

container_proof_runtime_checks() {
  if [ ! -e /dev/kvm ] || ! kubectl get runtimeclass kata >/dev/null 2>&1; then
    echo "no KVM or no kata runtime class: skipping the kata checks"
    return 0
  fi
  container_proof_runtime_pod | kubectl -n "$NS" apply -f -
  wait_jsonpath 300 Succeeded -n "$NS" get pod proof-kata -o jsonpath='{.status.phase}'
  expect_equal "xattr 1" "$(kubectl -n "$NS" logs proof-kata)" "xattr in an emptyDir of a kata pod"
}

container_proof_tenant_refusal() {
  container_proof_deployment proof-denied "$(container_proof_exec_probe)" kata |
    expect_refused "only the platform may set network selection annotations" as_user e2e-user --as-group=system:masters -n "$NS" apply -f -
}

container_proof_cleanup() {
  if [ "$1" -ne 0 ]; then
    kubectl -n "$NS" describe pod proof-pod proof-http proof-kata >&2 || true
    guest_console_log proof-vm >&2 || true
  fi
  kubectl -n "$NS" delete pod proof-pod proof-http proof-kata --ignore-not-found --wait=false
  kubectl -n "$NS" delete deployment proof-deploy --ignore-not-found
  kubectl -n "$NS" delete virtualmachine proof-vm --ignore-not-found
  kubectl delete switch-lb-rules.fabric.cloudyfolks.io proof-rule --ignore-not-found
  kubectl delete vips.fabric.cloudyfolks.io proof-vip --ignore-not-found
  wait_empty 180 -n "$NS" get pods -l 'proof'
  wait_gone 180 virtualmachine proof-vm -n "$NS"
  wait_gone 180 datavolume proof-vm-root -n "$NS"
  wait_gone 180 switch-lb-rules.fabric.cloudyfolks.io proof-rule
  wait_gone 180 vips.fabric.cloudyfolks.io proof-vip
}

container_network_proof() {
  (
    trap 'container_proof_cleanup "$?"' EXIT
    container_proof_tenant_refusal
    container_proof_pod_checks
    kubectl -n "$NS" delete pod proof-pod --wait=true
    wait_empty 60 -n "$NS" get pods -l proof=proof-pod
    container_proof_deployment_checks
    kubectl -n "$NS" delete deployment proof-deploy
    wait_empty 180 -n "$NS" get pods -l proof=proof-deploy
    container_proof_probe_limit
    container_proof_runtime_checks
  )
}

container_web_spec() {
  cat <<SPEC
  image: $container_proof_image
  command: ["sh", "-c", "echo container-log-line; mkdir -p /www && echo proof-reply >/www/index.html && exec httpd -f -p 8080 -h /www"]
  ports:
    - port: 8080
  probes:
    readiness:
      exec:
        command: ["wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/"]
      periodSeconds: 3
SPEC
}

container_network_spec() {
  echo "  network:"
  echo "    securityGroups: [web]"
  if [ -n "${1:-}" ]; then
    echo "    address: $1"
  fi
}

container_manifest() {
  local name=$1 extra=$2 address=${3:-}
  cat <<CONTAINER
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: Container
metadata:
  name: $name
spec:
$(container_web_spec)
$(container_network_spec "$address")
$extra
CONTAINER
}

container_pod_addresses() {
  kubectl -n "$NS" get container "$1" -o jsonpath='{.status.addresses[*]}'
}

container_runtime_gate() {
  local value applied
  value=$(kubectl get setting container.runtime-class -o jsonpath='{.spec.value}')
  applied=$(kubectl get setting container.runtime-class -o jsonpath='{.status.applied}')
  kubectl patch setting container.runtime-class --type merge -p '{"spec":{"value":"absent-runtime"}}'
  wait_jsonpath 60 absent-runtime get setting container.runtime-class -o jsonpath='{.status.applied}'
  container_manifest gate "" | kubectl -n "$NS" apply -f -
  wait_reason 120 container gate Ready RuntimeUnavailable -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get deployment gate -o name 2>/dev/null || true)" "no deployment without the runtime class"
  kubectl -n "$NS" delete container gate
  wait_gone 60 container gate -n "$NS"
  container_runtime_restore "$value" "$applied"
}

container_runtime_restore() {
  local value=$1 applied=$2
  if [ "$applied" != none ] && ! kubectl get runtimeclass "$applied" >/dev/null 2>&1; then
    value=none
    applied=none
  fi
  kubectl patch setting container.runtime-class --type merge -p "{\"spec\":{\"value\":\"$value\"}}"
  wait_jsonpath 60 "$applied" get setting container.runtime-class -o jsonpath='{.status.applied}'
}

container_lifecycle() {
  container_manifest web "  replicas: 2" | kubectl -n "$NS" apply -f -
  wait_jsonpath 300 Running -n "$NS" get container web -o jsonpath='{.status.phase}'
  expect_equal 2 "$(kubectl -n "$NS" get container web -o jsonpath='{.status.readyReplicas}')" "ready replicas"
  expect_equal 2 "$(container_pod_addresses web | wc -w)" "addresses of the ready pods"
  expect_equal RollingUpdate "$(kubectl -n "$NS" get deployment web -o jsonpath='{.spec.strategy.type}')" "strategy of a plain container"
  kubectl -n "$NS" patch container web --type merge -p '{"spec":{"replicas":0}}'
  wait_jsonpath 180 Stopped -n "$NS" get container web -o jsonpath='{.status.phase}'
  wait_condition 60 container web Ready True -n "$NS"
  sleep 20
  expect_equal Stopped "$(kubectl -n "$NS" get container web -o jsonpath='{.status.phase}')" "a stopped container stays Stopped"
  kubectl -n "$NS" patch container web --type merge -p '{"spec":{"replicas":2}}'
  wait_jsonpath 300 Running -n "$NS" get container web -o jsonpath='{.status.phase}'
  container_manifest pinned "  replicas: 1" 10.100.0.210 | kubectl -n "$NS" apply -f -
  wait_jsonpath 300 Running -n "$NS" get container pinned -o jsonpath='{.status.phase}'
  expect_equal 10.100.0.210 "$(container_pod_addresses pinned)" "pinned container address"
  expect_equal Recreate "$(kubectl -n "$NS" get deployment pinned -o jsonpath='{.spec.strategy.type}')" "pinned strategy"
  container_manifest scaled "  autoscale:
    min: 1
    max: 3
    cpuPercent: 50" | kubectl -n "$NS" apply -f -
  wait_jsonpath 120 "1 3" -n "$NS" get horizontalpodautoscaler scaled -o jsonpath='{.spec.minReplicas} {.spec.maxReplicas}'
  kubectl -n "$NS" patch container scaled --type merge -p '{"spec":{"autoscale":null,"replicas":0}}'
  wait_jsonpath 180 Stopped -n "$NS" get container scaled -o jsonpath='{.status.phase}'
  wait_gone 60 horizontalpodautoscaler scaled -n "$NS"
}

container_share_manifest() {
  cat <<CONTAINER
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: Container
metadata:
  name: $1
spec:
  image: $container_proof_image
  command: ["sleep", "3600"]
  replicas: $3
  network:
    subnetRef: $2
    securityGroups: [web]
  shares:
    - shareRef: cdata
      mountPath: /data
CONTAINER
}

container_share_exec() {
  local name=$1
  shift
  kubectl -n "$NS" exec "deploy/$name" -- sh -c "$*"
}

# container_share_write writes 1200 MiB, more than 1 GiB, to the share.
container_share_write() {
  container_share_exec share-writer "dd if=/dev/zero of=/data/big bs=1M count=1200 conv=fsync"
}

container_share_quota_checks() {
  kubectl patch project "$PROJECT" --type merge -p '{"spec":{"quota":{"fileStorage":"1Gi"}}}'
  # cdata holds 2 GiB, so the quota has no room for another share.
  retry_until 60 container_share_quota_full
  kubectl -n "$NS" apply -f - <<SHARE
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: FileShare
metadata:
  name: over
spec:
  sizeGi: 1
SHARE
  wait_reason 120 fileshare over Ready QuotaExceeded -n "$NS"
  kubectl -n "$NS" delete fileshare over
  wait_gone 60 fileshare over -n "$NS"
}

container_share_quota_full() {
  kubectl -n "$NS" get resourcequota -o json |
    jq -e '[.items[].status.hard["filesystem.storageclass.storage.k8s.io/requests.storage"]] | index("1Gi") != null'
}

container_share_quota_refusal() {
  (
    trap 'kubectl patch project "$PROJECT" --type merge -p "{\"spec\":{\"quota\":{\"fileStorage\":null}}}"' EXIT
    container_share_quota_checks
  )
}

container_share_held_by_vm() {
  [[ $(kubectl -n "$NS" get fileshare cdata -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}') == 'these workloads use the file share: virtual machine "share-vm"' ]]
}

# The CirrOS of the run has a 5.3 kernel. virtiofs needs 5.4, so the VM of the
# share boots CirrOS 0.6.3.
container_share_image() {
  cat <<IMAGE
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: ClusterImage
metadata:
  name: cirros-virtiofs
spec:
  sizeGi: 1
  source:
    http:
      url: https://github.com/cirros-dev/cirros/releases/download/0.6.3/cirros-0.6.3-x86_64-disk.img
      checksum: sha256:7d6355852aeb6dbcd191bcda7cd74f1536cfe5cbf8a10495a7283a8396e4b75b
IMAGE
}

container_share_vm_manifest() {
  cat <<VM
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: share-vm
spec:
  compute:
    cores: 1
    memoryMiB: 256
  preference: cirros
  image:
    name: cirros-virtiofs
    scope: cluster
  rootDisk:
    sizeGi: 2
  networks:
    - subnetRef: default
  shares:
    - shareRef: cdata
  cloudInit:
    userData: |
      #!/bin/sh
      modprobe virtiofs
      mkdir -p /mnt/cdata
      mount -t virtiofs cdata /mnt/cdata
      echo "SHARE-READ \$(cat /mnt/cdata/state)" >/dev/console
      echo from-vm >/mnt/cdata/vm-state
      mkdir /mnt/cdata/web
      chown cirros /mnt/cdata/web
      su -s /bin/sh cirros -c 'echo from-user >/mnt/cdata/web/page && echo again >>/mnt/cdata/web/page'
      sync
      echo "SHARE-WRITTEN yes" >/dev/console
  running: true
VM
}

container_share_vm_said() {
  [[ $(guest_console_log share-vm | tr -d '\r') == *"SHARE-$1"* ]]
}

# container_share_vm mounts the share of the containers in a VM. It leaves the VM
# stopped, which frees its memory and keeps its hold on the share. The runner has
# no memory for a second VM next to the containers, so vm1 stops meanwhile.
container_share_vm() {
  kubectl -n "$NS" patch virtualmachine vm1 --type merge -p '{"spec":{"running":false}}'
  wait_jsonpath 180 Stopped -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
  container_share_image | kubectl apply -f -
  wait_jsonpath 900 Ready get clusterimage cirros-virtiofs -o jsonpath='{.status.phase}'
  container_share_vm_manifest | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine share-vm -o jsonpath='{.status.phase}'
  retry_until 600 container_share_vm_said "WRITTEN yes" || {
    guest_console_log share-vm | tail -80 >&2
    return 1
  }
  container_share_vm_said "READ from-writer"
  expect_equal from-vm "$(container_share_exec share-reader "cat /data/vm-state")" "a container reads the file of the VM"
  expect_equal "0 107" "$(container_share_exec share-reader "stat -c '%u %g' /data/vm-state")" "owner of the file of the VM"
  expect_equal $'from-user\nagain' "$(container_share_exec share-reader "cat /data/web/page")" "a user of the VM other than root writes a file"
  expect_equal "1000 107" "$(container_share_exec share-reader "stat -c '%u %g' /data/web/page")" "owner of the file of that user"
  expect_equal True "$(condition_status virtualmachine share-vm LiveMigratable -n "$NS")" "a VM with a share can live-migrate"
  kubectl -n "$NS" patch virtualmachine share-vm --type merge -p '{"spec":{"running":false}}'
  wait_jsonpath 180 Stopped -n "$NS" get virtualmachine share-vm -o jsonpath='{.status.phase}'
  kubectl -n "$NS" patch virtualmachine vm1 --type merge -p '{"spec":{"running":true}}'
  wait_jsonpath 300 Running -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
}

container_share() {
  if ! kubectl get storageclass filesystem >/dev/null 2>&1; then
    echo "no filesystem storage class: skipping the file share checks"
    return 0
  fi
  subnet_manifest shares 10.100.32.0/24 | kubectl -n "$NS" apply -f -
  wait_reason 120 subnet.network.cloudyfolks.io shares Ready Applied -n "$NS"
  kubectl -n "$NS" apply -f - <<SHARE
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: FileShare
metadata:
  name: cdata
spec:
  sizeGi: 1
SHARE
  wait_jsonpath 180 Available -n "$NS" get fileshare cdata -o jsonpath='{.status.phase}'
  expect_equal "filesystem ReadWriteMany" "$(kubectl -n "$NS" get pvc share-cdata -o jsonpath='{.spec.storageClassName} {.spec.accessModes[0]}')" "claim of the share"
  container_share_manifest share-writer default 1 | kubectl -n "$NS" apply -f -
  container_share_manifest share-reader shares 1 | kubectl -n "$NS" apply -f -
  wait_jsonpath 300 Running -n "$NS" get container share-writer -o jsonpath='{.status.phase}'
  wait_jsonpath 300 Running -n "$NS" get container share-reader -o jsonpath='{.status.phase}'
  container_share_exec share-writer "echo from-writer >/data/state"
  expect_equal from-writer "$(container_share_exec share-reader "cat /data/state")" "a container in another subnet reads the share"
  expect_equal 107 "$(container_share_exec share-reader "stat -c %g /data /data/state" | sort -u)" "group of the share and of a new file"
  container_share_vm
  if container_share_write; then
    echo "a write past the size of the share did not fail" >&2
    return 1
  fi
  container_share_exec share-writer "rm -f /data/big"
  kubectl -n "$NS" patch fileshare cdata --type merge -p '{"spec":{"sizeGi":2}}'
  wait_jsonpath 180 2 -n "$NS" get fileshare cdata -o jsonpath='{.status.actualSizeGi}'
  retry_until 120 container_share_write
  container_share_quota_refusal
  kubectl -n "$NS" delete fileshare cdata --wait=false
  wait_reason 120 fileshare cdata Ready InUse -n "$NS"
  kubectl -n "$NS" delete container share-writer share-reader
  retry_until 120 container_share_held_by_vm
  kubectl -n "$NS" delete virtualmachine share-vm
  wait_gone 180 virtualmachine share-vm -n "$NS"
  kubectl delete clusterimage cirros-virtiofs
  wait_gone 180 fileshare cdata -n "$NS"
  wait_gone 180 pvc share-cdata -n "$NS"
  wait_empty 120 -n "$NS" get pods -l bedrock.cloudyfolks.io/name=share-reader
  kubectl -n "$NS" delete subnet.network.cloudyfolks.io shares
  wait_gone 120 subnet.network.cloudyfolks.io shares -n "$NS"
}

container_lb_has_vip() {
  local balancers
  balancers=$(ovn_nbctl list Load_Balancer) || return 1
  [[ "$balancers" == *"\"$1:8080\""* ]]
}

# lb_default_health_check prints the health check of a TCP listener without
# healthCheck: the Setting network.load-balancer.default-health-check, which
# bedrock init sets to true on a new cluster, and false without the Setting.
lb_default_health_check() {
  local value
  value=$(kubectl get setting network.load-balancer.default-health-check -o jsonpath='{.spec.value}' 2>/dev/null) || value=""
  echo "${value:-false}"
}

container_load_balancer() {
  local address internal subnet
  subnet=$(fabric_by_label subnets Subnet default -o jsonpath='{.items[0].metadata.name}')
  test -n "$subnet"
  wait_gone 10 vips.fabric.cloudyfolks.io "$subnet"
  kubectl -n "$NS" apply -f - <<BALANCER
apiVersion: network.cloudyfolks.io/v1alpha1
kind: LoadBalancer
metadata:
  name: clb
spec:
  elasticIPRef: clbip
  listeners:
    - port: 8080
      protocol: TCP
      targets:
        - containerRef: web
          port: 8080
---
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: clbip
spec:
  providerNetwork: public
  target:
    kind: LoadBalancer
    name: clb
BALANCER
  wait_reason 180 loadbalancer.network.cloudyfolks.io clb Ready Programmed -n "$NS"
  address=$(elastic_ip_address clbip)
  expect_contains "$(ovn_nbctl list Load_Balancer)" "\"$address:8080\"" "container load balancer vip"
  for pod_address in $(container_pod_addresses web); do
    expect_contains "$(ovn_nbctl list Load_Balancer)" "$pod_address:8080" "container load balancer endpoint"
  done
  wait_not_empty 180 -n "$NS" get loadbalancer.network.cloudyfolks.io clb -o jsonpath='{.status.internalAddress}'
  internal=$(kubectl -n "$NS" get loadbalancer.network.cloudyfolks.io clb -o jsonpath='{.status.internalAddress}')
  retry_until 180 container_lb_has_vip "$internal"
  expect_equal "$(lb_default_health_check)" "$(fabric_by_label switch-lb-rules LoadBalancer clb -o jsonpath='{.items[*].metadata.annotations.fabric\.cloudyfolks\.io/service_health_check}')" "internal companion health checks"
  container_lb_probe_vip_check "$subnet"
}

# container_lb_probe_vip_check checks the Fabric probe VIP of the backend
# subnet. With health checks on, Fabric probes the endpoints from one VIP in
# the subnet that the public and the internal rule of the listener share.
# With health checks off there is no probe VIP.
container_lb_probe_vip_check() {
  local subnet=$1 users
  if [ "$(lb_default_health_check)" = true ]; then
    users=$(kubectl get vips.fabric.cloudyfolks.io "$subnet" -o jsonpath='{.metadata.annotations.fabric\.cloudyfolks\.io/probe-vip-users}')
    expect_contains "$users" "rlr-$NS-clb-" "probe vip of the public rule"
    expect_contains "$users" "slr-$NS-clb-" "probe vip of the internal rule"
  else
    wait_gone 10 vips.fabric.cloudyfolks.io "$subnet"
  fi
}

container_lb_has_endpoints() {
  local balancers pod_address
  balancers=$(ovn_nbctl list Load_Balancer)
  for pod_address in $(container_pod_addresses web); do
    [[ "$balancers" == *"$pod_address:8080"* ]] || return 1
  done
}

container_scale_to_zero() {
  kubectl -n "$NS" patch container web --type merge -p '{"spec":{"replicas":0}}'
  wait_jsonpath 180 Stopped -n "$NS" get container web -o jsonpath='{.status.phase}'
  wait_condition 120 loadbalancer.network.cloudyfolks.io clb Idle True -n "$NS"
  wait_reason 120 loadbalancer.network.cloudyfolks.io clb Idle NoReadyPods -n "$NS"
  wait_condition 120 loadbalancer.network.cloudyfolks.io clb Ready True -n "$NS"
  wait_empty 120 get router-lb-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=clb
  kubectl -n "$NS" patch container web --type merge -p '{"spec":{"replicas":2}}'
  wait_jsonpath 300 Running -n "$NS" get container web -o jsonpath='{.status.phase}'
  retry_until 180 container_lb_has_endpoints
  wait_reason 180 loadbalancer.network.cloudyfolks.io clb Ready Programmed -n "$NS"
  wait_jsonpath 60 "" -n "$NS" get loadbalancer.network.cloudyfolks.io clb -o jsonpath='{.status.conditions[?(@.type=="Idle")].status}'
  kubectl -n "$NS" delete loadbalancer.network.cloudyfolks.io clb
  wait_empty 180 get router-lb-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=clb
  kubectl -n "$NS" delete elasticip clbip
  wait_gone 120 vips.fabric.cloudyfolks.io "$(fabric_by_label subnets Subnet default -o jsonpath='{.items[0].metadata.name}')"
}

container_quota_cleanup() {
  kubectl patch project "$PROJECT" --type merge -p "{\"spec\":{\"quota\":$1}}"
  kubectl -n "$NS" delete container quota-second quota-scaled --ignore-not-found
}

container_quota_checks() {
  local count
  count=$(kubectl -n "$NS" get containers -o name | wc -l)
  kubectl patch project "$PROJECT" --type merge -p "{\"spec\":{\"quota\":{\"containers\":$count}}}"
  retry_until 120 container_create_refused quota-second
  kubectl patch project "$PROJECT" --type merge -p '{"spec":{"quota":{"containers":null}}}'
  # The quota object still holds the old limit for a moment.
  retry_until 60 container_quota_scaled_created
  wait_jsonpath 300 Running -n "$NS" get container quota-scaled -o jsonpath='{.status.phase}'
  kubectl patch project "$PROJECT" --type merge -p '{"spec":{"quota":{"cpu":"100m"}}}'
  kubectl -n "$NS" patch container quota-scaled --type merge -p '{"spec":{"replicas":4}}'
  wait_reason 180 container quota-scaled Ready QuotaExceeded -n "$NS"
}

container_quota_scaled_created() {
  container_manifest quota-scaled "  replicas: 1" | kubectl -n "$NS" apply -f -
}

container_create_refused() {
  local out
  if out=$(container_manifest quota-second "" | kubectl -n "$NS" apply -f - 2>&1); then
    kubectl -n "$NS" delete container quota-second --ignore-not-found >/dev/null 2>&1
    return 1
  fi
  [[ "$out" == *"exceeded quota"* ]]
}

container_quota_refusal() {
  local previous
  previous=$(kubectl get project "$PROJECT" -o jsonpath='{.spec.quota}')
  previous=${previous:-null}
  (
    trap 'container_quota_cleanup "$previous"' EXIT
    container_quota_checks
  )
}

container_proxy() {
  compute_token_env
  CONTAINER=web "$test_bin" -test.count=1 -test.v -test.timeout 15m -test.run '^TestContainerStreams$'
}

container_cleanup() {
  kubectl -n "$NS" delete container --all
  wait_empty 180 -n "$NS" get deployments.apps
  wait_empty 60 -n "$NS" get horizontalpodautoscalers.autoscaling
  wait_empty 120 -n "$NS" get pods -l bedrock.cloudyfolks.io/kind=Container
}
