#!/usr/bin/env bash
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/e2e/lib.sh"

version=${VERSION:-dev}
image=${IMAGE:-ghcr.io/cloudyfolks-io/bedrock:$version}
bin=${BIN:-bin/bedrock}
release_dir=${RELEASE_DIR:-dist/release}
arch=${ARCH:-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')}
emulation=${EMULATION:-true}
ovn_tls=${E2E_OVN_TLS:-false}
platform_host=${PLATFORM_HOST:-e2e.bedrock.test}
admin_password_file=${ADMIN_PASSWORD_FILE:-/var/lib/bedrock/e2e-admin-password}
export KUBECONFIG=/var/lib/k0s/pki/admin.conf

dump() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    dump_scheduling_failure || true
    if [ -n "${E2E_SCHEDULING_DIAGNOSTICS_MARKER:-}" ]; then
      mkdir -- "$E2E_SCHEDULING_DIAGNOSTICS_MARKER" 2>/dev/null || true
    fi
    kubectl() { timeout --kill-after=1s 8s kubectl --request-timeout=5s "$@"; }
    echo "--- k0s status"
    /usr/local/bin/k0s status || true
    echo "--- k0scontroller journal"
    journalctl -u k0scontroller --no-pager -n 150 2>/dev/null || true
    echo "--- authn files"
    ls -la /etc/bedrock/authn /var/lib/bedrock/authn 2>&1 || true
    grep -n authentication /etc/k0s/k0s.yaml || true
    echo "--- nodes"
    kubectl get nodes -o wide || true
    echo "--- pods"
    kubectl get pods -A -o wide || true
    echo "--- api reachability"
    grep server: /var/lib/k0s/pki/admin.conf || true
    ip -4 addr show || true
    ss -ltnp | grep 6443 || true
    if [ -n "${vip:-}" ]; then
      curl -sk -m 5 "https://$vip:6443/healthz" || echo "vip healthz failed"
    fi
    service_ip=$(kubectl -n default get service kubernetes -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)
    service_ip=${service_ip:-10.96.0.1}
    curl -sk -m 5 "https://$service_ip/healthz" || echo "service ip healthz failed"
    kubectl get endpoints,endpointslices kubernetes -o yaml || true
    kubectl -n kube-system get configmap kube-proxy -o yaml || true
    echo "--- nat rules"
    iptables-save -t nat 2>/dev/null | grep -E "KUBE-SERVICES|$service_ip" | head -20 || true
    nft list ruleset 2>/dev/null | grep -E "$service_ip" | head -20 || true
    echo "--- kube-proxy log"
    kubectl -n kube-system logs daemonset/kube-proxy --tail=100 || true
    echo "--- kube-vip log"
    kubectl -n kube-system logs daemonset/kube-vip --tail=100 || true
    echo "--- cluster"
    kubectl get cluster,release,host,setting -o yaml || true
    echo "--- agent log"
    journalctl -u bedrock-agent.service --no-pager -n 100 || true
    echo "--- operator log"
    kubectl -n bedrock-system logs deploy/bedrock-operator --tail=300 || true
    echo "--- addons"
    kubectl -n rook-ceph get pods -o wide || true
    kubectl -n rook-ceph get cephcluster -o yaml || true
    lsblk || true
    ip -br addr show bdrpub0 || true
    ip -n bdrext -br addr show || true
    kubectl -n kubevirt get pods -o wide || true
    kubectl -n cdi get pods -o wide || true
    kubectl -n traefik get pods,svc -o wide || true
    dump_nmstate
    kubectl -n kube-system get ds kube-multus-ds -o wide || true
    kubectl -n kubevirt get kubevirt kubevirt -o yaml || true
    kubectl get cdi cdi -o yaml || true
    kubectl -n traefik get certificate platform-tls -o yaml || true
    kubectl -n traefik get secret platform-tls -o 'custom-columns=NAME:.metadata.name,TYPE:.type' || true
    echo "--- fabric logs"
    for pod in $(kubectl -n kube-system get pods -o name 2>/dev/null | grep -E 'fabric|ovn|ovs' || true); do
      echo "--- $pod"; kubectl -n kube-system logs "$pod" --tail=100 --all-containers || true
    done
    echo "--- fabric-controller errors"
    kubectl -n kube-system logs deployment/fabric-controller --all-containers 2>/dev/null | grep -E '^[EW][0-9]' | head -80 || true
    echo "--- ovn NB_Global options"
    kubectl -n kube-system exec deployment/ovn-central -- ovn-nbctl get NB_Global . options 2>&1 || true
    echo "--- restarted containers"
    kubectl get pods -A --no-headers 2>/dev/null | awk '$5 != "0" {print $1, $2}' | while read -r ns pod; do
      echo "--- $ns/$pod"
      kubectl -n "$ns" get pod "$pod" -o jsonpath='{range .status.containerStatuses[*]}{.name} restarts={.restartCount} reason={.lastState.terminated.reason} exit={.lastState.terminated.exitCode}{"\n"}{end}' || true
      for container in $(kubectl -n "$ns" get pod "$pod" -o jsonpath='{.spec.containers[*].name}' 2>/dev/null); do
        kubectl -n "$ns" logs "$pod" -c "$container" --previous --tail=80 || true
      done
    done || true
    echo "--- events"
    kubectl get events -A --sort-by=.lastTimestamp 2>/dev/null | tail -80 || true
    echo "--- kernel oom"
    dmesg 2>/dev/null | grep -iE 'oom|killed process' | tail -20 || true
    journalctl -u k0scontroller --no-pager -n 200 || true
    if [ -n "${E2E_OSD_DEVICE:-}${E2E_PROVIDER_NETWORK:-}" ]; then
      e2e_cleanup || true
    fi
  fi
  if [ -n "${workdir:-}" ]; then
    rm -rf -- "$workdir" || { [ "$status" -ne 0 ] || status=1; }
  fi
  exit "$status"
}
trap dump EXIT

workdir=$(mktemp -d)
test "$(id -u)" -eq 0

# A fresh host has no kubectl: use the one that k0s embeds. The wrapper calls
# k0s at run time, so it works once bedrock init has installed k0s.
if ! command -v kubectl >/dev/null 2>&1; then
  printf '#!/bin/sh\nexec /usr/local/bin/k0s kubectl "$@"\n' >/usr/local/bin/kubectl
  chmod 0755 /usr/local/bin/kubectl
fi

if ! modinfo openvswitch >/dev/null 2>&1; then
  apt-get update -qq
  apt-get install -y -qq "linux-modules-extra-$(uname -r)"
fi
modprobe openvswitch
modprobe geneve

iface=$(ip -json route show default | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["dev"])')
nodeip=$(ip -json -4 addr show dev "$iface" | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["addr_info"][0]["local"])')
vip=$(echo "$nodeip" | awk -F. '{printf "%s.%s.%s.250", $1, $2, $3}')
if [ "$vip" = "$nodeip" ]; then vip=$(echo "$nodeip" | awk -F. '{printf "%s.%s.%s.251", $1, $2, $3}'); fi
pin_hosts "$vip" "$platform_host"
expect_equal "$vip" "$(getent ahostsv4 "sso.$platform_host" | awk 'NR == 1 {print $1}')" "control-plane issuer address"

osd_device=$(resolve_osd_device)
if [ -n "${E2E_OSD_DEVICE:-}" ]; then
  test -b "$osd_device"
fi

provider_entry=""
eip_mode=${E2E_EIP_MODE:-l2}
if [ -n "${E2E_PROVIDER_NETWORK:-}" ]; then
  provider_underlay_up "$iface" "$eip_mode"
  provider_entry="$(provider_network_entry "$E2E_PROVIDER_NETWORK"), $(services_network_entry "$eip_mode")"
  if [ "$eip_mode" = bgp ]; then
    provider_entry="$provider_entry, $(transit_network_entry "$E2E_PROVIDER_NETWORK")"
  fi
fi

case "$ovn_tls" in
true|false) ;;
*) printf 'E2E_OVN_TLS must be true or false\n' >&2; exit 1 ;;
esac
VERSION=$version VIP=$vip IFACE=$iface EMULATION=$emulation OVN_TLS=$ovn_tls EIP_MODE=$eip_mode PLATFORM_HOST=$platform_host OSD_DEVICES=$(flow_list "$osd_device") PROVIDER_NETWORKS=$(flow_list "$provider_entry") envsubst < hack/e2e/cluster.yaml.tmpl > "$workdir/cluster.yaml"
cat "$workdir/cluster.yaml"

archive_dir=/var/lib/bedrock/images

assert_airgap_archived() {
  retry_until 120 compgen -G "$archive_dir/$version/*/k0s-airgap.tar" && return 0
  echo "expected k0s-airgap.tar under $archive_dir/$version/*/, found:" >&2
  ls -laR "$archive_dir" >&2 || true
  return 1
}

archived_tarball_count() {
  find "$archive_dir/$version" -name '*.tar' | wc -l
}

bundle_archive_settled() {
  [ -z "$(find /var/lib/k0s/images -name '*.tar')" ] && [ "$(archived_tarball_count)" -eq "$1" ]
}

assert_bundle_images_present() {
  local expected
  expected=$(sed -n 's/^\([0-9][0-9]*\) image archives copied$/\1/p' "$workdir/init.log")
  retry_until 300 bundle_archive_settled "$expected" && return 0
  echo "expected no tarball in /var/lib/k0s/images and $expected in $archive_dir/$version, found $(archived_tarball_count) archived:" >&2
  ls -laR /var/lib/k0s/images "$archive_dir" >&2 || true
  return 1
}

assert_k0s_binary_matches_release() {
  local actual expected
  actual=$(sha256sum /usr/local/bin/k0s | awk '{print "sha256:"$1}')
  expected=$(awk -v arch="$arch:" '/^k0sChecksums:/ {inside = 1; next} /^[^ ]/ {inside = 0} inside && $1 == arch {print $2}' "$release_dir/release.yaml")
  [ "$actual" = "$expected" ] && return 0
  echo "k0s binary checksum mismatch: installed $actual, $release_dir/release.yaml has '$expected' for $arch" >&2
  return 1
}

if [ -n "${BUNDLE:-}" ]; then
  mkdir -p /etc/k0s/containerd.d/certs.d/_default
  printf '[plugins."io.containerd.cri.v1.images".registry]\nconfig_path = "/etc/k0s/containerd.d/certs.d"\n' > /etc/k0s/containerd.d/cri-registry.toml
  printf 'server = "https://127.0.0.1:1"\n' > /etc/k0s/containerd.d/certs.d/_default/hosts.toml
  run_init "$bin" init -f "$workdir/cluster.yaml" --bundle "$BUNDLE" --timeout 45m
  assert_airgap_archived
  assert_bundle_images_present
  assert_k0s_binary_matches_release
else
  mkdir -p "$workdir/preload"
  docker save "$image" -o "$workdir/preload/bedrock.tar"
  run_init "$bin" init -f "$workdir/cluster.yaml" --release-dir "$release_dir" --images-dir "$workdir/preload" --timeout 45m
fi

apply_settings "${single_vm_sizing_settings[@]}"

egress_vrf_id() {
  kubectl get networks.bedrock.cloudyfolks.io,vpcs.fabric.cloudyfolks.io,settings.bedrock.cloudyfolks.io -o json |
    jq -er '
      [.items[] |
        if .kind == "Network" then .spec.vrfId // .metadata.annotations["network.bedrock.cloudyfolks.io/vrf-id"]
        elif .kind == "Vpc" then .spec.dynamicRouting.vrfId
        elif .metadata.name == "network.bgp.redistribute-tables" then (.spec.value // "" | split(",")[])
        else empty end | tonumber?] as $used |
      first(range(900; 65536) | select(. as $id | $used | index($id) == null))'
}

if [ -n "${E2E_PROVIDER_NETWORK:-}" ] && [ "$eip_mode" = bgp ]; then
  apply_settings network.bgp.local-asn=64512 network.bgp.peers=198.18.0.1@64513 network.bgp.transit-network=transit
  vrf_id=$(egress_vrf_id)
  apply_settings network.services.provider-network=services network.services.identity-range=203.0.115.240/29 network.services.resolver=203.0.112.10
  apply_settings "network.egress.provider-network=$E2E_PROVIDER_NETWORK" "network.egress.router-address=$shared_egress_router" \
    "network.egress.vrf-id=$vrf_id" network.egress.block-prefix=29 network.egress.blocked-ports=25 "network.egress.addresses=$shared_egress_address"
fi

install -m 0600 /dev/null "$admin_password_file"
grep '^admin password: ' "$workdir/init.log" | sed 's/^admin password: //' >"$admin_password_file"
if [ "${GITHUB_ACTIONS:-}" = true ]; then
  echo "::add-mask::$(cat "$admin_password_file")"
fi
export ADMIN_PASSWORD_FILE="$admin_password_file"

kubectl get nodes -o wide
kubectl wait --for=condition=Ready node --all --timeout=300s
assert_hosted_cpu
ip -4 addr show dev "$iface" | grep -q "$vip"
kubectl -n kube-system rollout status daemonset/kube-vip --timeout=120s
kubectl get cluster cluster -o jsonpath='{.status.version}' | grep -qx "$version"
kubectl wait --for=condition=Available cluster/cluster --timeout=120s
fabric_jobs=$(kubectl -n kube-system get jobs -o name)
if grep -Eq '^job\.batch/fabric-(pre-upgrade|post-upgrade|post-delete)-hook$' <<<"$fabric_jobs"; then
  printf '%s\n' 'initial install started a Fabric upgrade or delete hook' >&2
  exit 1
fi
ovn_tls_ready() {
  local -a exec_ovn=(timeout 30 kubectl -n kube-system exec deployment/ovn-central -c ovn-central -- timeout 20)
  local -a credentials=(-p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert)
  "${exec_ovn[@]}" ovsdb-client "${credentials[@]}" list-dbs "ssl:$nodeip:6641" | grep -Fx OVN_Northbound || return 1
  "${exec_ovn[@]}" ovsdb-client "${credentials[@]}" list-dbs "ssl:$nodeip:6642" | grep -Fx OVN_Southbound || return 1
  "${exec_ovn[@]}" ovn-nbctl --db="ssl:$nodeip:6641" "${credentials[@]}" get NB_Global . options:version_compatibility
}
if [ "$ovn_tls" = true ]; then
  expect_equal true "$(kubectl get setting network.ovn-tls -o jsonpath='{.spec.value}')" "OVN TLS setting"
  # bedrock init has returned 0 here. The check goes through the API (kubectl exec), which a
  # nested 3-host lab answered slowly for more than 120 s while Ceph came up.
  if ! retry_until 600 ovn_tls_ready; then
    echo "ovn_tls_ready: ovn-central did not answer list-dbs on ssl:$nodeip:6641 and :6642 within 600 s; last try:" >&2
    ovn_tls_ready >&2 || true
    exit 1
  fi
fi
expect_equal '600 kube-apiserver' "$(stat -c '%a %U' /etc/bedrock/encryption/encryption.yaml)" "encryption file mode and owner"
expect_equal '700 kube-apiserver' "$(stat -c '%a %U' /etc/bedrock/encryption)" "encryption directory mode and owner"
assert_secret_encrypted kube-system bedrock-secrets-encryption
case "$image" in
localhost:*)
  for workload in bedrock-operator bedrock-authn bedrock-proxy; do
    actual_image=$(kubectl -n bedrock-system get "deployment/$workload" -o jsonpath='{.spec.template.spec.containers[0].image}')
    expect_equal "$image" "$actual_image" "image for deployment/$workload"
  done
  expect_equal "$image" "$(kubectl get "release/$version" -o jsonpath='{.spec.image}')" "image for release/$version"
  kubectl wait --for=condition=Ready "release/$version" --timeout=60s
  ;;
esac
waiting=$(kubectl get pods -A -o jsonpath='{range .items[*]}{.status.containerStatuses[*].state.waiting.reason}{"\n"}{end}')
if grep -qE 'ImagePullBackOff|ErrImagePull' <<<"$waiting"; then
  exit 1
fi
kubectl -n cert-manager rollout status deployment/cert-manager --timeout=300s
kubectl -n kube-system rollout status daemonset/kube-multus-ds --timeout=300s
kubectl -n nmstate rollout status deployment/nmstate-operator --timeout=300s
kubectl -n kube-system rollout status deployment/snapshot-controller --timeout=300s
kubectl -n rook-ceph rollout status deployment/rook-ceph-operator --timeout=300s
kubectl -n kubevirt rollout status deployment/virt-operator --timeout=300s
kubectl -n cdi rollout status deployment/cdi-operator --timeout=300s
kubectl -n traefik rollout status daemonset/traefik --timeout=300s
kubectl wait --for=jsonpath='{.status.phase}'=Deployed -n kubevirt kubevirt/kubevirt --timeout=900s
kubectl -n kubevirt get kubevirt kubevirt -o jsonpath='{.spec.configuration.developerConfiguration.useEmulation}' | grep -qx "$emulation"
kubectl wait --for=jsonpath='{.status.phase}'=Deployed cdi/cdi --timeout=600s
kubectl wait --for=condition=VirtualizationReady cluster/cluster --timeout=300s
kubectl wait --for=condition=PlatformReady cluster/cluster --timeout=300s
if [ -n "$osd_device" ]; then
  assert_storage_ready
else
  assert_no_storage
fi
kubectl get clusterissuer bedrock-selfsigned -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' | grep -qx True
kubectl -n traefik get secret platform-tls -o jsonpath='{.type}' | grep -qx kubernetes.io/tls
kubectl -n traefik get tlsstore default -o jsonpath='{.spec.defaultCertificate.secretName}' | grep -qx platform-tls
for _ in $(seq 1 60); do
  lb=$(kubectl -n traefik get svc traefik -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null || true)
  if [ "$lb" = "$vip" ]; then break; fi
  sleep 5
done
test "$lb" = "$vip"
code=$(curl -sk -o /dev/null -w '%{http_code}' -m 10 "https://$vip/")
test "$code" = "404"
test "$(kubectl -n nmstate get ds nmstate-handler -o jsonpath='{.status.desiredNumberScheduled}')" = "0"
systemctl is-active bedrock-agent.service
node=$(hostname | tr '[:upper:]' '[:lower:]')
for _ in $(seq 1 60); do
  cores=$(kubectl get host "$node" -o jsonpath='{.status.inventory.cpu.cores}' 2>/dev/null || true)
  if [ "${cores:-0}" -gt 0 ] 2>/dev/null; then break; fi
  sleep 5
done
if ! [ "${cores:-0}" -gt 0 ] 2>/dev/null; then
  echo "agent did not report cpu cores on host $node"
  exit 1
fi
test "$(kubectl get host "$node" -o jsonpath='{.status.inventory.memoryBytes}')" -gt 0
test "$(kubectl get host "$node" -o jsonpath='{.status.inventory.disks[0].path}')" != ""
kubectl get hostconfig "$node" -o jsonpath='{.spec.modules}' | grep -q br_netfilter
kubectl get node "$node" -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/managed}' | grep -qx false
if kubectl --as=system:node:other --as-group=system:nodes patch host "$node" --subresource=status --type=merge -p '{"status":{"kubernetesVersion":"x"}}' 2>"$workdir/impersonate.err"; then
  echo "impersonated status patch must be denied"
  exit 1
fi
grep -q 'a node may only update the status of its own Host' "$workdir/impersonate.err"
kubectl patch host "$node" --type=merge -p '{"spec":{"management":{"enabled":true}}}'
kubectl wait --for=condition=ManagementApplied host/"$node" --timeout=180s
# The nmstate handler runs only where NetworkManager is active; without it
# the Host says so in NMStateAvailable instead of a crash-looping handler.
if systemctl is-active --quiet NetworkManager.service; then
  want_handler=1
  want_nmstate=True
else
  want_handler=0
  want_nmstate=False
fi
for _ in $(seq 1 30); do
  nmstate=$(kubectl get host "$node" -o jsonpath='{.status.conditions[?(@.type=="NMStateAvailable")].status}' 2>/dev/null || true)
  if [ "$nmstate" = "$want_nmstate" ]; then break; fi
  sleep 5
done
test "$nmstate" = "$want_nmstate"
kubectl get node "$node" -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/network-manager}' | grep -qx "$(test "$want_handler" = 1 && echo true || echo false)"
for _ in $(seq 1 30); do
  desired=$(kubectl -n nmstate get ds nmstate-handler -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null || true)
  if [ "${desired:-0}" = "$want_handler" ]; then break; fi
  sleep 5
done
test "${desired:-0}" = "$want_handler"
test -f /etc/sysctl.d/90-bedrock.conf
grep -q 'net.ipv4.ip_forward = 1' /etc/sysctl.d/90-bedrock.conf
kubectl get node "$node" -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/managed}' | grep -qx true
kubectl -n kube-system rollout status daemonset/kured --timeout=180s
kubectl patch host "$node" --type=merge -p '{"spec":{"management":{"enabled":false}}}'
kubectl get host "$(hostname | tr '[:upper:]' '[:lower:]')" -o jsonpath='{.spec.roles}' | grep -q ceph-osd
kubectl get setting storage.replicas -o jsonpath='{.spec.value}' | grep -qx 1
kubectl get setting platform.host -o jsonpath='{.spec.value}' | grep -qxF "$platform_host"
token=$("$bin" token create --roles workload --expiry 10m)
test -n "$token"
echo "$token" | python3 -c 'import base64,json,sys; t=sys.stdin.read().strip(); t+="="*(-len(t)%4); json.loads(base64.urlsafe_b64decode(t))["k0sToken"]'
echo "e2e-init passed"
