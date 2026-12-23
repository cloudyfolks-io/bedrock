clusters_proof_name=cproof
clusters_proof_address=10.100.0.220
clusters_proof_version=v1.36.8+k0s.0
clusters_proof_pod_cidr=100.64.0.0/16
clusters_proof_service_cidr=100.65.0.0/16
# A worker joins the child cluster only with an image that can install k0s
# and with internet egress. The e2e cluster has neither, so clusters_provision
# checks the Node join only when E2E_CLUSTERS_WORKER_IMAGE names such an image.
clusters_worker_image=${E2E_CLUSTERS_WORKER_IMAGE:-cirros}

clusters_proof_enable_addon() {
  kubectl patch addon clusters --type merge -p '{"spec":{"enabled":true}}'
  wait_condition 300 addon clusters Ready True
  wait_jsonpath 120 1 -n k0smotron get deployment k0smotron-controller-manager -o jsonpath='{.status.availableReplicas}'
}

clusters_proof_annotations() {
  local group
  group=$(fabric_by_label security-groups SecurityGroup web -o jsonpath='{.items[0].metadata.name}')
  cat <<ANNOTATIONS
v1.multus-cni.io/default-network: $NS/default
default.$NS.fabric.cloudyfolks.io/port_security: "true"
default.$NS.fabric.cloudyfolks.io/security_groups: $group
default.$NS.fabric.cloudyfolks.io/ip_address: $clusters_proof_address
ANNOTATIONS
}

clusters_proof_patch() {
  cat <<PATCH
spec:
  template:
    metadata:
      annotations:
$(clusters_proof_annotations | sed 's/^/        /')
    spec:
      runtimeClassName: kata
PATCH
}

clusters_proof_cluster() {
  cat <<CLUSTER
apiVersion: k0smotron.io/v1beta2
kind: Cluster
metadata:
  name: $clusters_proof_name
spec:
  version: $clusters_proof_version
  replicas: 1
  externalAddress: $clusters_proof_address
  service:
    type: ClusterIP
    apiPort: 6443
    konnectivityPort: 8132
  storage:
    type: kine
    kine:
      dataSourceURL: sqlite:///var/lib/k0s/db/state.db
  persistence:
    type: pvc
    autoDeletePVCs: true
    persistentVolumeClaim:
      spec:
        accessModes: [ReadWriteOnce]
        storageClassName: block
        resources:
          requests:
            storage: 10Gi
  resources:
    requests:
      cpu: 500m
      memory: 1Gi
    limits:
      cpu: "2"
      memory: 4Gi
  k0sConfig:
    apiVersion: k0s.k0sproject.io/v1beta1
    kind: ClusterConfig
    spec:
      api:
        sans: ["$clusters_proof_address"]
      network:
        provider: kuberouter
        podCIDR: $clusters_proof_pod_cidr
        serviceCIDR: $clusters_proof_service_cidr
  patches:
    - target:
        kind: StatefulSet
        component: control-plane
      patch:
        type: strategic
        content: |
$(clusters_proof_patch | sed 's/^/          /')
CLUSTER
}

clusters_proof_token_request() {
  cat <<REQUEST
apiVersion: k0smotron.io/v1beta2
kind: JoinTokenRequest
metadata:
  name: $clusters_proof_name-w1
spec:
  clusterName: $clusters_proof_name
  expiry: 24h
  role: worker
REQUEST
}

clusters_proof_pod() {
  echo "kmc-$clusters_proof_name-0"
}

clusters_proof_pod_ready() {
  [ "$(kubectl -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" = True ]
}

clusters_proof_pod_uid() {
  kubectl -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.metadata.uid}'
}

clusters_proof_token_ids() {
  kubectl -n "$NS" exec "$(clusters_proof_pod)" -- k0s token list --role worker
}

clusters_proof_token_listed() {
  [[ "$(clusters_proof_token_ids)" == *"$1"* ]]
}

clusters_proof_first_pod() {
  clusters_proof_cluster | kubectl -n "$NS" apply -f -
  wait_not_empty 180 -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.metadata.uid}'
  first_uid=$(clusters_proof_pod_uid)
  wait_not_empty 120 -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.status.podIP}'
  expect_equal "$clusters_proof_address" "$(kubectl -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.status.podIP}')" "address of the first control plane pod"
  retry_until 600 clusters_proof_pod_ready
  expect_equal "$first_uid" "$(clusters_proof_pod_uid)" "the first pod never restarted"
  expect_equal 0 "$(kubectl -n "$NS" get pod "$(clusters_proof_pod)" -o jsonpath='{.status.containerStatuses[0].restartCount}')" "restarts of the control plane container"
  expect_equal "$(kubectl -n "$NS" get statefulset "kmc-$clusters_proof_name" -o jsonpath='{.status.currentRevision}')" \
    "$(kubectl -n "$NS" get statefulset "kmc-$clusters_proof_name" -o jsonpath='{.status.updateRevision}')" "no StatefulSet rollout after the create"
}

clusters_proof_shape() {
  local probes
  expect_equal control-plane "$(kubectl -n "$NS" get statefulset "kmc-$clusters_proof_name" -o jsonpath='{.metadata.labels.app\.kubernetes\.io/component}')" "component label of the StatefulSet"
  probes=$(kubectl -n "$NS" get statefulset "kmc-$clusters_proof_name" -o json | jq -c '.spec.template.spec.containers[0] | {readiness: .readinessProbe.exec.command, liveness: .livenessProbe.exec.command, httpGet: [.readinessProbe.httpGet, .livenessProbe.httpGet], tcp: [.readinessProbe.tcpSocket, .livenessProbe.tcpSocket]}')
  echo "PROOF-PROBES $probes"
  expect_equal '{"readiness":["k0s","status"],"liveness":["k0s","status"],"httpGet":[null,null],"tcp":[null,null]}' "$probes" "probes of the control plane container"
  expect_equal "6443 8132" "$(kubectl -n "$NS" get statefulset "kmc-$clusters_proof_name" -o jsonpath='{.spec.template.spec.containers[0].ports[*].containerPort}')" "container ports"
  expect_equal 1 "$(kubectl -n "$NS" get cluster.k0smotron.io "$clusters_proof_name" -o jsonpath='{.status.readyReplicas}')" "readyReplicas of the Cluster"
  expect_equal 1 "$(kubectl -n "$NS" get pod "$(clusters_proof_pod)" -o json | jq '[.status.podIPs[]] | length')" "one pod address"
  expect_equal 1 "$(kubectl -n "$NS" exec "$(clusters_proof_pod)" -- sh -c "ip -o link show | grep -vc ' lo:'")" "control plane pod interfaces"
  expect_contains "$(kubectl -n "$NS" exec "$(clusters_proof_pod)" -- cat /etc/k0s/k0s.yaml)" "agentPort: 8132" "konnectivity port in the k0s config"
  expect_contains "$(kubectl -n "$NS" exec "$(clusters_proof_pod)" -- cat /etc/k0s/k0s.yaml)" "externalAddress: $clusters_proof_address" "external address in the k0s config"
  expect_contains "$(kubectl -n "$NS" exec "$(clusters_proof_pod)" -- cat /etc/k0s/k0s.yaml)" "$clusters_proof_address" "address in the API sans"
}

clusters_proof_kubeconfig() {
  local config
  wait_not_empty 180 -n "$NS" get secret "$clusters_proof_name-kubeconfig" -o jsonpath='{.data.value}'
  config=$(kubectl -n "$NS" get secret "$clusters_proof_name-kubeconfig" -o jsonpath='{.data.value}' | base64 -d)
  echo "PROOF-KUBECONFIG server $(printf '%s' "$config" | sed -n 's/^ *server: //p')"
  expect_equal "https://$clusters_proof_address:6443" "$(printf '%s' "$config" | sed -n 's/^ *server: //p')" "server of the kubeconfig"
  expect_equal "$clusters_proof_name-kubeconfig" "$(kubectl -n "$NS" get secret "$clusters_proof_name-kubeconfig" -o jsonpath='{.metadata.name}')" "name of the kubeconfig Secret"
}

clusters_proof_join_token() {
  local token_id
  clusters_proof_token_request | kubectl -n "$NS" apply -f -
  wait_not_empty 180 -n "$NS" get jointokenrequest.k0smotron.io "$clusters_proof_name-w1" -o jsonpath='{.status.tokenID}'
  token_id=$(kubectl -n "$NS" get jointokenrequest.k0smotron.io "$clusters_proof_name-w1" -o jsonpath='{.status.tokenID}')
  wait_not_empty 60 -n "$NS" get secret "$clusters_proof_name-w1" -o jsonpath='{.data.token}'
  echo "PROOF-TOKEN secret $NS/$clusters_proof_name-w1 key token prefix $(kubectl -n "$NS" get secret "$clusters_proof_name-w1" -o jsonpath='{.data.token}' | base64 -d | head -c 12)"
  retry_until 60 clusters_proof_token_listed "$token_id"
  kubectl -n "$NS" delete joinTokenRequest.k0smotron.io "$clusters_proof_name-w1"
  wait_gone 120 -n "$NS" joinTokenRequest.k0smotron.io "$clusters_proof_name-w1"
  wait_gone 60 -n "$NS" secret "$clusters_proof_name-w1"
  if clusters_proof_token_listed "$token_id"; then
    echo "PROOF-TOKEN deleting the request keeps the token valid"
  else
    echo "PROOF-TOKEN deleting the request invalidates the token"
  fi
}

clusters_proof_cleanup() {
  if [ "$1" -ne 0 ]; then
    kubectl -n "$NS" get cluster.k0smotron.io,joinTokenRequest.k0smotron.io,statefulset,pod,pvc,secret -o wide >&2 || true
    kubectl -n "$NS" describe pod "$(clusters_proof_pod)" >&2 || true
    kubectl -n "$NS" logs "$(clusters_proof_pod)" --tail=100 >&2 || true
    kubectl -n k0smotron logs deploy/k0smotron-controller-manager --tail=200 >&2 || true
  fi
  kubectl -n "$NS" delete joinTokenRequest.k0smotron.io "$clusters_proof_name-w1" --ignore-not-found --wait=false
  kubectl -n "$NS" delete cluster.k0smotron.io "$clusters_proof_name" --ignore-not-found
  wait_gone 300 -n "$NS" statefulset "kmc-$clusters_proof_name"
  wait_gone 300 -n "$NS" pvc "kmc-$clusters_proof_name-kmc-$clusters_proof_name-0"
}

clusters_proof() {
  if ! kubectl get storageclass block >/dev/null 2>&1; then
    echo "no block storage class: skipping the cluster proof"
    return 0
  fi
  (
    local first_uid
    trap 'clusters_proof_cleanup "$?"' EXIT
    clusters_proof_enable_addon
    clusters_proof_first_pod
    clusters_proof_shape
    clusters_proof_kubeconfig
    clusters_proof_join_token
  )
}

clusters_cluster() {
  local name=$1 address=${2:-}
  cat <<CLUSTER
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: KubernetesCluster
metadata:
  name: $name
spec:
  version: $clusters_proof_version
  controlPlane:
    securityGroups: [web]
$([ -n "$address" ] && echo "    address: $address")
  workers:
    - name: a
      image:
        name: $clusters_worker_image
$(clusters_worker_compute)
      securityGroups: [web]
CLUSTER
}

# clusters_worker_compute: the default worker of 4 GiB does not fit on the one
# host of CI, and cirros needs no more than the minimum.
clusters_worker_compute() {
  [ "$clusters_worker_image" = cirros ] || return 0
  printf '      compute:\n        cores: 1\n        memoryMiB: 1024\n'
}

clusters_status_address() {
  kubectl -n "$NS" get kubernetescluster "$1" -o jsonpath='{.status.controlPlane.address}'
}

clusters_address_in_subnet() {
  python3 -c 'import ipaddress, sys; sys.exit(0 if ipaddress.ip_address(sys.argv[1]) in ipaddress.ip_network(sys.argv[2]) else 1)' "$1" "$(kubectl -n "$NS" get subnet.network.cloudyfolks.io default -o jsonpath='{.spec.cidr}')"
}

clusters_fabric_ips() {
  kubectl get ips.fabric.cloudyfolks.io -o json | jq -r --arg ns "$NS" --arg pod "kmc-$1-0" '.items[] | select(.spec.namespace == $ns and .spec.podName == $pod) | .metadata.name'
}

clusters_fabric_ips_gone() {
  [ -z "$(clusters_fabric_ips "$1")" ]
}

clusters_addon_off() {
  expect_equal false "$(kubectl get addon clusters -o jsonpath='{.spec.enabled}')" "clusters is off by default"
  clusters_cluster kc | kubectl -n "$NS" apply -f -
  wait_reason 120 kubernetescluster kc Ready AddonDisabled -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get clusters.k0smotron.io kc -o name 2>/dev/null || true)" "no control plane without the addon"
  expect_equal "" "$(kubectl -n "$NS" get virtualmachines -l bedrock.cloudyfolks.io/cluster=kc -o name)" "no worker VM without the addon"
  kubectl -n "$NS" delete kubernetescluster kc
  wait_gone 120 kubernetescluster kc -n "$NS"
}

clusters_dump_control_plane() {
  local name=$1 workload="kmc-$1" involved
  local claim="$workload-$workload-0"
  kubectl --request-timeout=8s -n "$NS" get kubernetescluster "$name" -o json |
    jq '{conditions: .status.conditions, controlPlane: .status.controlPlane}' || true
  kubectl --request-timeout=8s -n "$NS" get clusters.k0smotron.io "$name" -o json |
    jq '{status, runtimeClassPatch: [.spec.patches[]? | select(.target.kind == "StatefulSet") | .patch.content | split("\n")[] | select(test("^ *runtimeClassName: "))]}' || true
  kubectl --request-timeout=8s -n "$NS" get "statefulset/$workload" "pod/$workload-0" "pvc/$claim" -o wide || true
  for involved in "$name" "$workload" "$workload-0" "$claim"; do
    kubectl --request-timeout=8s -n "$NS" get events --field-selector "involvedObject.name=$involved" --sort-by=.lastTimestamp | tail -n 12 || true
  done
}

# clusters_dump_worker prints why a worker VM does not run: the VM phase and
# its Ready condition, and the Ready condition of the cluster that names it.
clusters_dump_worker() {
  local name=$1 vm=$2
  kubectl --request-timeout=8s -n "$NS" get virtualmachine "$vm" -o json |
    jq '{phase: .status.phase, ready: (.status.conditions // [] | map(select(.type == "Ready")))}' >&2 || true
  kubectl --request-timeout=8s -n "$NS" get kubernetescluster "$name" -o json |
    jq '{phase: .status.phase, ready: (.status.conditions // [] | map(select(.type == "Ready"))), workers: .status.workers}' >&2 || true
  kubectl --request-timeout=8s -n "$NS" get secret "$vm-join" "$vm-cloudinit" \
    -o custom-columns=NAME:.metadata.name,OWNER:.metadata.ownerReferences[0].kind >&2 || true
}

clusters_vm_reason() {
  kubectl -n "$NS" get virtualmachine "$1" -o jsonpath='{.status.phase} {.status.conditions[?(@.type=="Ready")].reason}: {.status.conditions[?(@.type=="Ready")].message}' 2>/dev/null
}

# clusters_wait_worker_running waits until the worker VM runs and fails with
# the reason of the VM otherwise.
clusters_wait_worker_running() {
  local name=$1 vm=$2 timeout=${3:-900}
  if ! wait_jsonpath "$timeout" Running -n "$NS" get virtualmachine "$vm" -o jsonpath='{.status.phase}'; then
    echo "the worker VM $vm does not run: $(clusters_vm_reason "$vm")" >&2
    clusters_dump_worker "$name" "$vm"
    return 1
  fi
}

clusters_child_node_ready() {
  [ "$(kubectl -n "$NS" exec "kmc-$1-0" -- k0s kubectl --kubeconfig /var/lib/k0s/pki/admin.conf \
    get node "$2" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" = True ]
}

# clusters_wait_worker_joined waits until the worker Node is Ready in the
# child cluster. It needs E2E_CLUSTERS_WORKER_IMAGE (see above).
clusters_wait_worker_joined() {
  local name=$1 vm=$2 timeout=${3:-1200}
  if [ -z "${E2E_CLUSTERS_WORKER_IMAGE:-}" ]; then
    echo "clusters: the worker VM $vm runs; the Node join needs E2E_CLUSTERS_WORKER_IMAGE (an image that installs k0s, with internet): not checked"
    return 0
  fi
  if ! retry_until "$timeout" clusters_child_node_ready "$name" "$vm"; then
    echo "the worker Node $vm did not join the child cluster $name; VM: $(clusters_vm_reason "$vm")" >&2
    kubectl -n "$NS" exec "kmc-$name-0" -- k0s kubectl --kubeconfig /var/lib/k0s/pki/admin.conf get nodes -o wide >&2 || true
    clusters_dump_worker "$name" "$vm"
    return 1
  fi
}

clusters_provision() {
  local address token
  clusters_cluster kc | kubectl -n "$NS" apply -f -
  if ! wait_not_empty 180 -n "$NS" get kubernetescluster kc -o jsonpath='{.status.controlPlane.address}'; then
    clusters_dump_control_plane kc
    return 1
  fi
  address=$(clusters_status_address kc)
  clusters_address_in_subnet "$address"
  if ! wait_jsonpath 900 true -n "$NS" get kubernetescluster kc -o jsonpath='{.status.controlPlane.ready}'; then
    clusters_dump_control_plane kc
    return 1
  fi
  expect_equal "$address" "$(kubectl -n "$NS" get pod kmc-kc-0 -o jsonpath='{.status.podIP}')" "the status address is the pod address"
  expect_equal "https://$address:6443" "$(kubectl -n "$NS" get kubernetescluster kc -o jsonpath='{.status.endpoint}')" "endpoint"
  expect_equal kc-kubeconfig "$(kubectl -n "$NS" get kubernetescluster kc -o jsonpath='{.status.kubeconfigSecret}')" "kubeconfig secret name"
  wait_not_empty 60 -n "$NS" get secret kc-kubeconfig -o jsonpath='{.data.value}'
  wait_not_empty 600 -n "$NS" get secret kc-a-join -o jsonpath='{.data.userdata}'
  wait_not_empty 600 -n "$NS" get virtualmachine kc-a -o jsonpath='{.spec.cloudInit.secretRef}'
  expect_equal kc-a-join "$(kubectl -n "$NS" get virtualmachine kc-a -o jsonpath='{.spec.cloudInit.secretRef}')" "the worker VM reads the join Secret"
  token=$(kubectl -n "$NS" get secret kc-a-join -o jsonpath='{.data.userdata}' | base64 -d | sed -n '/join.token/,/^runcmd/p' | sed -n 's/^      //p' | head -1)
  test -n "$token"
  if [[ $(kubectl -n "$NS" get virtualmachine kc-a -o json) == *"$token"* ]]; then
    echo "the VM spec holds the join token" >&2
    return 1
  fi
  expect_equal kc "$(kubectl -n "$NS" get virtualmachine kc-a -o jsonpath='{.metadata.ownerReferences[0].name}')" "worker VM owner"
  clusters_wait_worker_running kc kc-a
  expect_equal KubernetesCluster "$(kubectl -n "$NS" get secret kc-a-join -o jsonpath='{.metadata.ownerReferences[0].kind}')" "the cluster owns the join Secret"
  expect_equal VirtualMachine "$(kubectl -n "$NS" get secret kc-a-cloudinit -o jsonpath='{.metadata.ownerReferences[0].kind}')" "the VM owns its cloud-init Secret"
  clusters_wait_worker_joined kc kc-a
}

clusters_duplicate_address() {
  clusters_cluster dup "$(clusters_status_address kc)" | kubectl -n "$NS" apply -f -
  wait_reason 120 kubernetescluster dup Ready AddressInUse -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get clusters.k0smotron.io dup -o name 2>/dev/null || true)" "a refused address creates no control plane"
  expect_equal "" "$(clusters_status_address dup)" "a refused address is not recorded"
  kubectl -n "$NS" delete kubernetescluster dup
  wait_gone 120 kubernetescluster dup -n "$NS"
}

clusters_suspend() {
  kubectl -n "$NS" patch kubernetescluster kc --type merge -p '{"spec":{"suspended":true}}'
  wait_jsonpath 300 false -n "$NS" get virtualmachine kc-a -o jsonpath='{.spec.running}'
  wait_jsonpath 600 Stopped -n "$NS" get virtualmachine kc-a -o jsonpath='{.status.phase}'
  wait_jsonpath 300 Suspended -n "$NS" get kubernetescluster kc -o jsonpath='{.status.phase}'
  expect_equal true "$(kubectl -n "$NS" get kubernetescluster kc -o jsonpath='{.status.controlPlane.ready}')" "the control plane keeps running"
  kubectl -n "$NS" patch kubernetescluster kc --type merge -p '{"spec":{"suspended":false}}'
  wait_jsonpath 300 true -n "$NS" get virtualmachine kc-a -o jsonpath='{.spec.running}'
}

clusters_delete() {
  kubectl -n "$NS" delete kubernetescluster kc
  wait_gone 900 kubernetescluster kc -n "$NS"
  wait_empty 60 -n "$NS" get virtualmachines -l bedrock.cloudyfolks.io/cluster=kc
  wait_gone 60 clusters.k0smotron.io kc -n "$NS"
  wait_gone 60 statefulset kmc-kc -n "$NS"
  wait_gone 60 pvc kmc-kc-kmc-kc-0 -n "$NS"
  wait_empty 60 -n "$NS" get jointokenrequests.k0smotron.io -l bedrock.cloudyfolks.io/cluster=kc
  retry_until 120 clusters_fabric_ips_gone kc
}

clusters_ha_name=kha

clusters_ha_cluster() {
  cat <<CLUSTER
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: KubernetesCluster
metadata:
  name: $clusters_ha_name
spec:
  version: $clusters_proof_version
  controlPlane:
    replicas: 3
    securityGroups: [web]
  workerSpread: Required
  workers:
    - name: a
      image:
        name: $clusters_worker_image
      securityGroups: [web]
CLUSTER
}

clusters_ha_workload_hosts() {
  kubectl get hosts -o json | jq '[.items[] | select((.spec.roles // []) | index("workload"))] | length'
}

clusters_ha_tenant_management() {
  [ "$(kubectl get setting network.tenant-management.enabled -o jsonpath='{.spec.value}' 2>/dev/null)" = true ]
}

clusters_ha_vip_name() {
  echo "$NS-kmc-$clusters_ha_name-vip"
}

clusters_ha_rule_names() {
  local port
  for port in 6443 8132 9443; do
    echo "$NS-kmc-$clusters_ha_name-$port-tcp"
  done
}

clusters_ha_nodes() {
  kubectl -n "$NS" get pods -l "app=k0smotron,cluster=$clusters_ha_name,component=$1" -o json |
    jq -r '[.items[] | select(.status.phase == "Running") | .spec.nodeName] | unique | length'
}

clusters_ha_pod_address() {
  kubectl get ips.fabric.cloudyfolks.io -o json |
    jq -r --arg ns "$NS" --arg pod "$1" --arg subnet "$NS-default" \
      '.items[] | select(.spec.namespace == $ns and .spec.podName == $pod and .metadata.labels["fabric.cloudyfolks.io/subnet"] == $subnet) | .spec.v4IpAddress'
}

# clusters_ha_readyz asks the child API server for /readyz through the API
# address, from inside a control plane pod. The request leaves the pod on net1
# and comes back through the Fabric Vip, so it checks the Vip, its rules and
# the certificate name of the address.
clusters_ha_readyz() {
  local from=$1 vip=$2
  kubectl -n "$NS" exec "$from" -c controller -- \
    k0s kubectl --request-timeout=5s --server "https://$vip:6443" get --raw /readyz 2>/dev/null | grep -qx ok
}

clusters_ha_readyz_steady() {
  local from=$1 vip=$2
  clusters_ha_readyz "$from" "$vip" && clusters_ha_readyz "$from" "$vip" && clusters_ha_readyz "$from" "$vip" &&
    clusters_ha_readyz "$from" "$vip" && clusters_ha_readyz "$from" "$vip"
}

clusters_ha_join_server() {
  kubectl -n "$NS" get secret "$clusters_ha_name-a-join" -o jsonpath='{.data.userdata}' | base64 -d |
    sed -n '/join.token/,/^runcmd/p' | sed -n 's/^      //p' | head -1 | base64 -d | gunzip | sed -n 's/^ *server: //p' | head -1
}

clusters_ha_refused() {
  local reason=$1
  clusters_ha_cluster | kubectl -n "$NS" apply -f -
  wait_reason 120 kubernetescluster "$clusters_ha_name" Ready "$reason" -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get clusters.k0smotron.io "$clusters_ha_name" -o name 2>/dev/null || true)" "a refused HA cluster creates no control plane"
  expect_equal "" "$(kubectl get vips.fabric.cloudyfolks.io "$(clusters_ha_vip_name)" -o name 2>/dev/null || true)" "a refused HA cluster creates no Vip"
  kubectl -n "$NS" delete kubernetescluster "$clusters_ha_name"
  wait_gone 120 kubernetescluster "$clusters_ha_name" -n "$NS"
}

# clusters_ha runs a control plane with three replicas when the cluster has
# three workload hosts and tenant management networking, and otherwise checks
# that Bedrock refuses it.
clusters_ha() {
  local hosts vip pool pod address rule
  hosts=$(clusters_ha_workload_hosts)
  if ! clusters_ha_tenant_management; then
    clusters_ha_refused TenantManagementRequired
    return 0
  fi
  if [ "$hosts" -lt 3 ]; then
    clusters_ha_refused NotEnoughHosts
    return 0
  fi
  clusters_ha_cluster | kubectl -n "$NS" apply -f -
  expect_equal 3 "$(kubectl -n "$NS" get kubernetescluster "$clusters_ha_name" -o jsonpath='{.spec.controlPlane.replicas}')" "replicas"
  if ! wait_jsonpath 1200 true -n "$NS" get kubernetescluster "$clusters_ha_name" -o jsonpath='{.status.controlPlane.ready}'; then
    clusters_dump_control_plane "$clusters_ha_name"
    return 1
  fi
  vip=$(clusters_status_address "$clusters_ha_name")
  test -n "$vip"
  if clusters_address_in_subnet "$vip"; then
    echo "the API address $vip is on the Subnet, not in the load balancer plane" >&2
    return 1
  fi
  expect_equal "$vip" "$(kubectl get vips.fabric.cloudyfolks.io "$(clusters_ha_vip_name)" -o jsonpath='{.status.v4ip}')" "the API address is the Vip"
  expect_equal "https://$vip:6443" "$(kubectl -n "$NS" get kubernetescluster "$clusters_ha_name" -o jsonpath='{.status.endpoint}')" "endpoint"
  pool=$(kubectl -n "$NS" get kubernetescluster "$clusters_ha_name" -o json | jq -r '.status.controlPlane.podAddresses | sort | join(",")')
  expect_equal 3 "$(tr ',' '\n' <<<"$pool" | grep -c .)" "three pod addresses"
  for address in ${pool//,/ }; do
    clusters_address_in_subnet "$address"
  done
  for rule in $(clusters_ha_rule_names); do
    expect_equal "$vip" "$(kubectl get switch-lb-rules.fabric.cloudyfolks.io "$rule" -o jsonpath='{.spec.vip}')" "the vip of $rule"
    expect_equal "$pool" "$(kubectl get switch-lb-rules.fabric.cloudyfolks.io "$rule" -o json | jq -r '.spec.endpoints | sort | join(",")')" "the endpoints of $rule"
  done
  for pod in "kmc-$clusters_ha_name-0" "kmc-$clusters_ha_name-1" "kmc-$clusters_ha_name-2"; do
    address=$(clusters_ha_pod_address "$pod")
    expect_contains ",$pool," ",$address," "the Subnet address of $pod"
  done
  expect_equal 3 "$(clusters_ha_nodes cluster)" "the control plane pods run on three hosts"
  expect_equal 3 "$(clusters_ha_nodes etcd)" "the etcd members run on three hosts"
  expect_equal 2 "$(kubectl -n "$NS" get pdb "kmc-$clusters_ha_name" -o jsonpath='{.spec.minAvailable}')" "control plane budget"
  expect_equal 2 "$(kubectl -n "$NS" get pdb "kmc-$clusters_ha_name-etcd" -o jsonpath='{.spec.minAvailable}')" "etcd budget"
  retry_until 120 clusters_ha_readyz "kmc-$clusters_ha_name-1" "$vip"
  wait_not_empty 600 -n "$NS" get secret "$clusters_ha_name-a-join" -o jsonpath='{.data.userdata}'
  expect_equal "https://$vip:6443" "$(clusters_ha_join_server)" "the join token names the API address"
  clusters_wait_worker_running "$clusters_ha_name" "$clusters_ha_name-a"

  # Lose one control plane pod and one etcd member at once: the API stays
  # reachable through the same address and the cluster stays ready.
  kubectl -n "$NS" delete pod "kmc-$clusters_ha_name-0" "kmc-$clusters_ha_name-etcd-0" --wait=false
  retry_until 60 clusters_ha_readyz_steady "kmc-$clusters_ha_name-1" "$vip"
  expect_equal true "$(kubectl -n "$NS" get kubernetescluster "$clusters_ha_name" -o jsonpath='{.status.controlPlane.ready}')" "the control plane stays ready with a quorum"
  wait_jsonpath 600 3 -n "$NS" get kubernetescluster "$clusters_ha_name" -o jsonpath='{.status.controlPlane.readyReplicas}'

  kubectl -n "$NS" delete kubernetescluster "$clusters_ha_name"
  wait_gone 900 kubernetescluster "$clusters_ha_name" -n "$NS"
  wait_gone 60 statefulset "kmc-$clusters_ha_name" "kmc-$clusters_ha_name-etcd" -n "$NS"
  wait_empty 120 -n "$NS" get pvc -l "app=k0smotron,cluster=$clusters_ha_name"
  for pod in 0 1 2; do
    wait_gone 120 pvc "etcd-data-kmc-$clusters_ha_name-etcd-$pod" -n "$NS"
  done
  wait_gone 120 vips.fabric.cloudyfolks.io "$(clusters_ha_vip_name)"
  for rule in $(clusters_ha_rule_names); do
    wait_gone 120 switch-lb-rules.fabric.cloudyfolks.io "$rule"
  done
  wait_gone 60 pdb "kmc-$clusters_ha_name" "kmc-$clusters_ha_name-etcd" -n "$NS"
}
