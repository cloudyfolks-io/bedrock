# ovn_nbctl ARG...: ovn-nbctl in the ovn-central pod that leads the
# Northbound database. ovn-central runs a replica on each control-plane host
# and the database is a Raft cluster: ovn-nbctl refuses a follower
# ("database connection failed"), so an exec into deployment/ovn-central
# fails on two of three hosts. Fabric labels the leader ovn-nb-leader=true; a
# leader change between the lookup and the exec is tried again.
ovn_nbctl() {
  local pod attempt
  for attempt in 1 2 3 4 5; do
    pod=$(kubectl --request-timeout=8s -n kube-system get pods -l app=ovn-central,ovn-nb-leader=true -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || pod=
    if [ -n "$pod" ] && kubectl --request-timeout=8s -n kube-system exec "$pod" -c ovn-central -- ovn-nbctl "$@"; then
      return 0
    fi
    [ "$attempt" -lt 5 ] && sleep 2
  done
  echo "ovn-nbctl $*: no answer from the leader of the OVN Northbound database" >&2
  return 1
}

fabric_by_label() {
  local resource=$1 kind=$2 name=$3
  kubectl get "$resource.fabric.cloudyfolks.io" -l "bedrock.cloudyfolks.io/kind=$kind,bedrock.cloudyfolks.io/name=$name,bedrock.cloudyfolks.io/project=$PROJECT" "${@:4}"
}

transit_router_address() {
  local port=$1-provider-$2
  wait_not_empty 180 get ovn-eips.fabric.cloudyfolks.io "$port" -o jsonpath='{.status.v4Ip}' || return 1
  kubectl get ovn-eips.fabric.cloudyfolks.io "$port" -o jsonpath='{.status.v4Ip}'
}

flat_transit=$(state_read bgp-transit)

# E2E_EIP_MODE: the network.eip-mode of the cluster under test. l2 (default): the tenant provider network
# is a Vlan and the external peer bdrext reaches an elastic IP by ARP on it. bgp (the simulated switch
# fabric, hack/lab/simnet): the tenant provider network is an overlay subnet, the router ports of the
# Vpcs are on the transit network (Vlan E2E_TRANSIT_VLAN), and the ToRs learn each elastic IP as a /32
# by BGP, so bdrext reaches it through its gateway (the ToR) instead of by ARP.
eip_mode() {
  if [ -n "$flat_transit" ]; then echo bgp; else echo "${E2E_EIP_MODE:-l2}"; fi
}

network_underlay() {
  local transit_vlan=30
  underlay_is_ready
  wait_jsonpath 180 true get provider-networks.fabric.cloudyfolks.io public -o jsonpath='{.status.ready}'
  if [ "$(eip_mode)" = bgp ]; then
    if [ -n "$flat_transit" ]; then transit_vlan=0; fi
    expect_equal "${E2E_TRANSIT_VLAN:-$transit_vlan}" "$(kubectl get vlans.fabric.cloudyfolks.io transit -o jsonpath='{.spec.id}')" "transit vlan id"
    expect_equal "192.0.2.0/24 " "$(kubectl get subnets.fabric.cloudyfolks.io provider-public -o jsonpath='{.spec.cidrBlock} {.spec.vlan}')" "provider subnet"
    expect_equal bedrock "$(kubectl get bgp-confs.fabric.cloudyfolks.io bedrock -o jsonpath='{.metadata.name}')" "bgp conf"
  else
    # The flat lab's provider network is untagged; the simulated switch fabric (hack/lab/simnet) tags it.
    expect_equal "${E2E_PROVIDER_VLAN:-0}" "$(kubectl get vlans.fabric.cloudyfolks.io public -o jsonpath='{.spec.id}')" "vlan id"
    expect_equal "192.0.2.0/24 public" "$(kubectl get subnets.fabric.cloudyfolks.io provider-public -o jsonpath='{.spec.cidrBlock} {.spec.vlan}')" "provider subnet"
  fi
  expect_equal true "$(kubectl get network "$TENANT" -o jsonpath='{.spec.enableExternal}')" "default network is external"
  expect_equal public "$(kubectl get subnets.fabric.cloudyfolks.io provider-public -o jsonpath='{.metadata.labels.usability}')" "tenant pool usability"
  wait_reason 180 network "$TENANT" Ready VpcReady
  wait_reason 180 network "$TENANT" ExternalReady Connected
  expect_equal "$TENANT" "$(kubectl get network "$TENANT" -o jsonpath='{.status.vpc}')" "network vpc"
  expect_contains "$(kubectl get network "$TENANT" -o jsonpath='{range .status.subnets[*]}{.namespace}/{.name}{"\n"}{end}')" "$NS/default" "network subnets"
  if [ -n "$flat_transit" ]; then
    expect_equal "198.18.0.0/24 $flat_transit" "$(kubectl get subnets.fabric.cloudyfolks.io "provider-$flat_transit" -o jsonpath='{.spec.cidrBlock} {.spec.vlan}')" "transit subnet"
    expect_equal "true true provider-$flat_transit" "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.status.standby} {.spec.enableExternal} {.spec.dynamicRouting.externalSubnet}')" "vpc transit"
    expect_equal '["provider-transit","provider-services"]' "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.extraExternalSubnets}')" "vpc external"
  else
    expect_equal "true true [\"$(router_port_subnet)\"]" "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.status.standby} {.spec.enableExternal} {.spec.extraExternalSubnets}')" "vpc external"
  fi
  wait_reason 120 subnet.network.cloudyfolks.io default Ready Applied -n "$NS"
  expect_equal '{"cniVersion":"0.3.0","type":"fabric","server_socket":"/run/openvswitch/fabric-daemon.sock","provider":"default.'"$NS"'.fabric"}' "$(kubectl -n "$NS" get net-attach-def default -o jsonpath='{.spec.config}')" "network attachment"
  expect_equal "default.$NS.fabric $TENANT" "$(fabric_by_label subnets Subnet default -o jsonpath='{.items[0].spec.provider} {.items[0].spec.vpc}')" "fabric subnet"
}

# fabric-frr runs on every node with the fabric-gateway role, so the count
# follows the gateway nodes of the cluster, not a single host.
network_frr_agent() {
  local node gateways
  node=$(hostname | tr '[:upper:]' '[:lower:]')
  expect_equal true "$(kubectl get node "$node" -o jsonpath='{.metadata.labels.fabric\.cloudyfolks\.io/external-gw}')" "gateway node label"
  expect_equal true "$(kubectl -n kube-system get daemonset fabric-frr -o jsonpath='{.spec.template.spec.nodeSelector.fabric\.cloudyfolks\.io/external-gw}')" "fabric-frr node selector"
  gateways=$(gateway_nodes)
  wait_jsonpath 300 "$(wc -w <<<"$gateways" | tr -d ' ')" -n kube-system get daemonset fabric-frr -o jsonpath='{.status.numberReady}'
  for node in $gateways; do
    retry_until 120 frr_pod_running_on "$node"
  done
}

gateway_nodes() {
  kubectl get nodes -l fabric.cloudyfolks.io/external-gw=true -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}

frr_pod_running_on() {
  kubectl -n kube-system get pods -o json |
    jq -e --arg node "$1" '[.items[] | select(.metadata.name | startswith("fabric-frr-")) | select(.spec.nodeName == $node and .status.phase == "Running")] | length == 1'
}

network_subnet_rules() {
  subnet_manifest bad-outside 10.200.1.0/24 | expect_refused "inside one of the cidrs of its Network" kubectl -n "$NS" apply -f -
  subnet_manifest bad-overlap 10.100.0.0/20 | expect_refused "overlaps another Subnet" kubectl -n "$NS" apply -f -
  subnet_manifest bad-host-bits 10.100.1.5/24 | expect_refused "cidr" kubectl -n "$NS" apply -f -
}

subnet_manifest() {
  cat <<SUBNET
apiVersion: network.cloudyfolks.io/v1alpha1
kind: Subnet
metadata:
  name: $1
spec:
  networkRef: $TENANT
  cidr: $2
SUBNET
}

network_security_group() {
  wait_reason 120 securitygroup web Ready Programmed -n "$NS"
  expect_equal 8080 "$(fabric_by_label security-groups SecurityGroup web -o json | jq -r '[.items[0].spec.ingressRules[].portRangeMin] | map(select(. == 8080)) | .[0]')" "fabric ingress rule"
  retry_until 120 launcher_carries_group web
}

launcher_carries_group() {
  [ "$(kubectl -n "$NS" get pod -l kubevirt.io=virt-launcher -o jsonpath="{.items[0].metadata.labels.sg\\.bedrock\\.cloudyfolks\\.io/$1}")" = true ]
}

guest_report_script() {
  cat <<'SCRIPT'
#!/bin/sh
{
  echo "PARITY-LINK $(ip -o link show eth0)"
  echo "PARITY-ADDR $(ip -4 -o addr show eth0 | awk '{print $4}')"
  echo "PARITY-DNS $(grep '^nameserver' /etc/resolv.conf | cut -d' ' -f2 | tr '\n' ' ')"
  echo "PARITY-DONE"
} > /dev/console
SCRIPT
}

parity_subnet_manifest() {
  cat <<SUBNET
apiVersion: network.cloudyfolks.io/v1alpha1
kind: Subnet
metadata:
  name: parity
spec:
  networkRef: $TENANT
  cidr: 10.100.16.0/24
  mtu: 1350
  dnsServers: ["198.51.100.53", "198.51.100.54"]
SUBNET
}

parity_vm_manifest() {
  cat <<VM
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: $1
spec:
  instanceType: u1.nano
  preference: cirros
  image:
    name: cirros
    scope: cluster
  rootDisk:
    sizeGi: 2
  networks:
    - subnetRef: parity
      address: $2
  cloudInit:
    userData: |
$(guest_report_script | sed 's/^/      /')
  running: true
VM
}

launcher_annotation() {
  kubectl -n "$NS" get pods -l "vm.kubevirt.io/name=$1" -o json |
    jq -r --arg key "parity.$NS.fabric.cloudyfolks.io/$2" '.items[0].metadata.annotations[$key]'
}

guest_has_reported() {
  [[ "$(guest_console_log "$1")" == *PARITY-DONE* ]]
}

guest_value() {
  guest_console_log "$1" | tr -d '\r' | sed -n "s/.*PARITY-$2 //p" | sed 's/ *$//' | tail -1
}

expect_guest_dns() {
  local want=$1 got=$2
  if [ "$want" != "$got" ]; then
    echo "guest DNS is '$got', want '$want' from Subnet dnsServers: the guest does not take its DNS from Fabric DHCP, so the VM needs dnsPolicy None" >&2
    return 1
  fi
}

parity_cleanup() {
  if [ "$1" -ne 0 ]; then
    guest_console_log vm2 >&2 || true
    kubectl -n "$NS" get virtualmachine vm2 vm-bad -o yaml >&2 || true
    kubectl -n "$NS" describe pods -l 'vm.kubevirt.io/name in (vm2,vm-bad)' >&2 || true
  fi
  kubectl -n "$NS" delete virtualmachine vm2 vm-bad --ignore-not-found
  wait_gone 180 virtualmachine vm2 -n "$NS"
  wait_gone 180 virtualmachine vm-bad -n "$NS"
  wait_empty 180 -n "$NS" get pods -l 'vm.kubevirt.io/name in (vm2,vm-bad)'
  wait_gone 180 datavolume vm2-root -n "$NS"
  wait_gone 180 datavolume vm-bad-root -n "$NS"
  kubectl -n "$NS" delete subnet.network.cloudyfolks.io parity --ignore-not-found
  wait_gone 180 subnet.network.cloudyfolks.io parity -n "$NS"
}

parity_checks() {
  parity_subnet_manifest | kubectl -n "$NS" apply -f -
  wait_reason 120 subnet.network.cloudyfolks.io parity Ready Applied -n "$NS"
  expect_equal "1350" "$(fabric_by_label subnets Subnet parity -o jsonpath='{.items[0].spec.mtu}')" "fabric subnet mtu"
  expect_contains "$(fabric_by_label subnets Subnet parity -o jsonpath='{.items[0].spec.dhcpV4Options}')" "mtu=1350" "dhcp mtu option"
  expect_contains "$(fabric_by_label subnets Subnet parity -o jsonpath='{.items[0].spec.dhcpV4Options}')" "dns_server=198.51.100.53;198.51.100.54" "dhcp dns option"
  parity_vm_manifest vm-bad 10.100.16.1 | kubectl -n "$NS" apply -f -
  wait_reason 120 virtualmachine vm-bad NetworkReady AddressReserved -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get pods -l vm.kubevirt.io/name=vm-bad -o name)" "no pod for a reserved address"
  kubectl -n "$NS" delete virtualmachine vm-bad
  wait_gone 180 virtualmachine vm-bad -n "$NS"
  parity_vm_manifest vm2 10.100.16.50 | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine vm2 -o jsonpath='{.status.phase}'
  expect_equal 10.100.16.50 "$(kubectl -n "$NS" get virtualmachine vm2 -o jsonpath='{.status.addresses[0].ip}')" "pinned address in the VM status"
  expect_equal "10.100.16.50 true" "$(launcher_annotation vm2 ip_address) $(launcher_annotation vm2 allocated)" "pinned address on the launcher pod"
  retry_until 300 guest_has_reported vm2
  expect_contains "$(guest_value vm2 LINK)" "mtu 1350" "guest mtu from Subnet mtu"
  expect_equal "10.100.16.50/24" "$(guest_value vm2 ADDR)" "guest address"
  expect_guest_dns "198.51.100.53 198.51.100.54" "$(guest_value vm2 DNS)"
}

network_guest_parity() {
  (
    trap 'parity_cleanup "$?"' EXIT
    parity_checks
  )
}

fabric_equals() {
  local want=$1 resource=$2 kind=$3 name=$4 path=$5
  [ "$(fabric_by_label "$resource" "$kind" "$name" -o jsonpath="$path" 2>/dev/null)" = "$want" ]
}

provider_pool_address() {
  local transit
  case "$1" in
  192.0.2.1 | 192.0.2.249 | 192.0.2.250) return 1 ;;
  "$shared_egress_address")
    transit=$(shared_egress_transit) || return 1
    [ -z "$transit" ] || return 1
    kubectl get setting network.provider-networks -o jsonpath='{.spec.value}' |
      jq -e --arg address "$1" '
        def ip: split(".") | map(tonumber);
        ($address | ip) as $target |
        all(.[] | select(.name == "public") | .excludeIPs[]?;
          split("..") | map(ip) | $target < .[0] or $target > .[-1])' >/dev/null
    ;;
  192.0.2.[0-9]*) return 0 ;;
  *) return 1 ;;
  esac
}

provider_peer_resolves() {
  ip netns exec bdrext ping -c 1 -W 2 "$1" >/dev/null 2>&1
  ip -n bdrext neigh show "$1" | grep -q lladdr
}

# The Fabric subnet of the router ports of the Vpcs: the tenant provider network in l2 mode, the
# transit network in bgp mode.
router_port_subnet() {
  if [ "$(eip_mode)" = bgp ]; then echo provider-transit; else echo provider-public; fi
}

# provider_peer_route ADDRESS [del]: in bgp mode bdrext sends to an address of the tenant pool through
# the gateway of the provider network (the ToR, which learned the /32 by BGP), not by ARP on its own
# subnet. Nothing in l2 mode.
provider_peer_route() {
  [ "$(eip_mode)" = bgp ] || return 0
  if [ "${2:-}" = del ]; then
    ip -n bdrext route del "$1/32" 2>/dev/null || true
  elif [ -n "$flat_transit" ]; then
    local vpc=$TENANT router
    if [ "$1" = "$shared_egress_address" ]; then vpc=bedrock-egress; fi
    router=$(transit_router_address "$vpc" "$flat_transit") || return 1
    ip -n bdrext route replace "$1/32" via "$router" dev bdrpub0p src 192.0.2.250
  else
    ip -n bdrext route replace "$1/32" via 192.0.2.1 dev bdrpub0p
  fi
}

# provider_host_route ADDRESS INTERFACE [del]: the same for a host address on the tenant provider network
# (the guard address of network_host_guard): its replies to an address of the pool go to the ToR. In bgp
# mode Fabric routes the pool (an overlay subnet) to ovn0, so the kernel keeps that route, not the
# connected route of the guard address, and the gateway is on-link only by the onlink flag.
provider_host_route() {
  [ "$(eip_mode)" = bgp ] || return 0
  if [ "${3:-}" = del ]; then
    ip route del "$1/32" dev "$2" 2>/dev/null || true
  else
    local gateway=$guard_leg_gateway
    if [ -n "$flat_transit" ] && [ -z "${E2E_GUARD_LEG_GATEWAY:-}" ]; then
      gateway=$(transit_router_address "$TENANT" "$flat_transit") || return 1
    fi
    ip route replace "$1/32" via "$gateway" dev "$2" onlink
  fi
}

# provider_peer_reaches ADDRESS: the external peer reaches the address: in l2 mode it resolves it by ARP
# on the provider network first.
provider_peer_reaches() {
  if [ "$(eip_mode)" = bgp ]; then
    ip netns exec bdrext ping -c 1 -W 2 "$1" >/dev/null 2>&1
  else
    provider_peer_resolves "$1"
  fi
}

vm_address() {
  kubectl -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.addresses[0].ip}'
}

elastic_ip_address() {
  kubectl -n "$NS" get elasticip "$1" -o jsonpath='{.status.address}'
}

network_elastic_ip() {
  local address
  kubectl -n "$NS" apply -f - <<ELASTICIP
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: ip1
spec:
  providerNetwork: public
ELASTICIP
  wait_reason 120 elasticip ip1 Ready Reserved -n "$NS"
  address=$(elastic_ip_address ip1)
  provider_pool_address "$address"
  expect_equal "$address" "$(fabric_by_label ovn-eips ElasticIP ip1 -o jsonpath='{.items[0].status.v4Ip}')" "ovn eip address"
  kubectl -n "$NS" patch elasticip ip1 --type merge -p '{"spec":{"target":{"kind":"VirtualMachine","name":"vm1"}}}'
  wait_reason 180 elasticip ip1 Ready Attached -n "$NS"
  retry_until 120 fabric_equals true ovn-fips ElasticIP ip1 '{.items[0].status.ready}'
  expect_contains "$(ovn_nbctl lr-nat-list "$TENANT")" "$address" "nat row"
  expect_contains "$(ovn_nbctl lr-nat-list "$TENANT")" "$(vm_address)" "nat row"
  expect_equal "$address" "$(kubectl -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.elasticIP}')" "vm elastic ip"
  provider_peer_route "$address"
  retry_until 300 provider_peer_reaches "$address"
  retry_until 600 ip netns exec bdrext ping -c 3 -W 2 "$address"
  provider_peer_route "$address" del
  kubectl -n "$NS" patch elasticip ip1 --type merge -p '{"spec":{"target":null}}'
  wait_reason 180 elasticip ip1 Ready Reserved -n "$NS"
  expect_equal "$address" "$(elastic_ip_address ip1)" "address after detach"
  wait_empty 120 get ovn-fips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=ip1
  kubectl -n "$NS" delete elasticip ip1
  wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=ip1
}

network_elastic_ip_pool_choice() {
  local address
  elastic_ip_manifest ip-auto | kubectl -n "$NS" apply -f -
  wait_reason 120 elasticip ip-auto Ready Reserved -n "$NS"
  expect_equal public "$(kubectl -n "$NS" get elasticip ip-auto -o jsonpath='{.status.providerNetwork}')" "chosen pool in the status"
  address=$(elastic_ip_address ip-auto)
  provider_pool_address "$address"
  expect_equal "$address" "$(fabric_by_label ovn-eips ElasticIP ip-auto -o jsonpath='{.items[0].status.v4Ip}')" "ovn eip address of the chosen pool"
}

tenant_elastic_ip_count() {
  local namespaces namespace names count=0
  namespaces=$(kubectl get namespaces -l "bedrock.cloudyfolks.io/tenant=$TENANT" -o jsonpath='{.items[*].metadata.name}') || return 1
  for namespace in $namespaces; do
    names=$(kubectl -n "$namespace" get elasticips -o name) || return 1
    if [ -n "$names" ]; then
      count=$((count + $(wc -l <<<"$names")))
    fi
  done
  echo "$count"
}

set_elastic_ip_quota() {
  kubectl patch tenant "$TENANT" --type merge -p "{\"spec\":{\"quota\":{\"elasticIPs\":${1:-null}}}}"
}

quota_cleanup() {
  set_elastic_ip_quota "$1"
  kubectl -n "$NS" delete elasticip quota-first quota-second ip-auto --ignore-not-found
  wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=quota-first
  wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=quota-second
  wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=ip-auto
}

quota_checks() {
  local count
  count=$(tenant_elastic_ip_count)
  set_elastic_ip_quota "$((count + 1))"
  elastic_ip_manifest quota-first | kubectl -n "$NS" apply -f -
  wait_reason 120 elasticip quota-first Ready Reserved -n "$NS"
  elastic_ip_manifest quota-second | kubectl -n "$NS" apply -f -
  wait_reason 120 elasticip quota-second Ready QuotaExceeded -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get elasticip quota-second -o jsonpath='{.status.providerNetwork}')" "pool of an over-quota elastic ip"
  expect_equal "" "$(fabric_by_label ovn-eips ElasticIP quota-second -o name)" "ovn eip of an over-quota elastic ip"
  kubectl -n "$NS" delete elasticip quota-first
  wait_reason 120 elasticip quota-second Ready Reserved -n "$NS"
}

network_elastic_ip_quota() {
  local previous
  previous=$(kubectl get tenant "$TENANT" -o jsonpath='{.spec.quota.elasticIPs}')
  (
    trap 'quota_cleanup "$previous"' EXIT
    quota_checks
  )
}

elastic_ip_manifest() {
  cat <<ELASTICIP
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: $1
spec: {}
ELASTICIP
}

network_load_balancer_and_dns() {
  local address
  kubectl -n "$NS" apply -f - <<BALANCER
apiVersion: network.cloudyfolks.io/v1alpha1
kind: LoadBalancer
metadata:
  name: lb1
spec:
  elasticIPRef: lbip
  listeners:
    - port: 8080
      protocol: TCP
      targets:
        - vmRef: vm1
          port: 8080
---
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: lbip
spec:
  providerNetwork: public
  target:
    kind: LoadBalancer
    name: lb1
BALANCER
  wait_reason 180 loadbalancer.network.cloudyfolks.io lb1 Ready Programmed -n "$NS"
  address=$(elastic_ip_address lbip)
  expect_contains "$(ovn_nbctl list Load_Balancer)" "\"$address:8080\"" "load balancer vip"
  kubectl -n "$NS" delete loadbalancer.network.cloudyfolks.io lb1
  wait_empty 180 get router-lb-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=lb1
  kubectl -n "$NS" delete elasticip lbip
  kubectl -n "$NS" apply -f - <<ZONE
apiVersion: network.cloudyfolks.io/v1alpha1
kind: DNSZone
metadata:
  name: internal
spec:
  zone: internal.e2e
  records:
    - name: db
      ips: ["$(vm_address)"]
ZONE
  kubectl -n "$NS" patch subnet.network.cloudyfolks.io default --type merge -p '{"spec":{"dnsZoneRef":"internal"}}'
  wait_reason 120 dnszone internal Ready Programmed -n "$NS"
  expect_equal "$TENANT" "$(fabric_by_label dns-zones DNSZone internal -o jsonpath='{.items[0].spec.vpc}')" "fabric dns zone vpc"
  kubectl -n "$NS" patch subnet.network.cloudyfolks.io default --type merge -p '{"spec":{"dnsZoneRef":null}}'
  wait_reason 120 dnszone internal Ready NotAttached -n "$NS"
}

network_isolation() {
  local images pause
  images=$(k0s ctr --namespace k8s.io images ls -q)
  pause=$(grep -m1 '/pause:' <<<"$images")
  isolated_pod_manifest "$pause" k8s.v1.cni.cncf.io/networks other-ns/default |
    expect_refused "only the platform may set network selection annotations" kubectl --as=bedrock:e2e-user --as-group=system:masters -n "$NS" apply -f -
  isolated_pod_manifest "$pause" fabric.cloudyfolks.io/logical_switch default |
    expect_refused "only the platform may set network selection annotations" kubectl --as=bedrock:e2e-user --as-group=system:masters -n "$NS" apply -f -
  expect_equal Running "$(kubectl -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}')" "vm1 under the pod policy"
}

isolated_pod_manifest() {
  cat <<POD
apiVersion: v1
kind: Pod
metadata:
  name: isolation-probe
  annotations:
    $2: $3
spec:
  runtimeClassName: kata
  containers:
    - name: pause
      image: $1
      imagePullPolicy: Never
POD
}

probe_script() {
  local tag=$1 address=$2
  cat <<SCRIPT
#!/bin/sh
result=fail
attempt=0
while [ \$attempt -lt 60 ]; do
  if ping -c 1 -W 2 $address >/dev/null 2>&1; then
    result=ok
    break
  fi
  attempt=\$((attempt + 1))
  sleep 2
done
echo "PROBE-$tag \$result" > /dev/console
SCRIPT
}

probe_vm_manifest() {
  local name=$1 subnet=$2 script=$3
  shift 3
  cat <<VM
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: $name
spec:
  instanceType: u1.nano
  preference: cirros
  image:
    name: cirros
    scope: cluster
  rootDisk:
    sizeGi: 2
  networks:
    - subnetRef: $subnet
      securityGroups: [web]
  cloudInit:
    userData: |
$("$script" "$@" | sed 's/^/      /')
  running: true
VM
}

probe_value() {
  guest_console_log "$1" | tr -d '\r' | sed -n "s/.*PROBE-$2 //p" | sed 's/ *$//' | tail -1
}

probe_reported() {
  [ -n "$(probe_value "$1" "$2")" ]
}

probe_vm_succeeds() {
  local name=$1 subnet=$2 tag=$3 address=$4
  probe_vm_manifest "$name" "$subnet" probe_script "$tag" "$address" | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine "$name" -o jsonpath='{.status.phase}'
  retry_until 300 probe_reported "$name" "$tag"
  expect_equal ok "$(probe_value "$name" "$tag")" "guest ping $tag to $address"
}

probe_vm_cleanup() {
  local name=$1 status=$2
  if [ "$status" -ne 0 ]; then
    guest_console_log "$name" >&2 || true
    kubectl -n "$NS" get virtualmachine "$name" -o yaml >&2 || true
  fi
  kubectl -n "$NS" delete virtualmachine "$name" --ignore-not-found --wait=false || return 1
  wait_gone 180 virtualmachine "$name" -n "$NS" || return 1
  wait_empty 180 -n "$NS" get pods -l "vm.kubevirt.io/name=$name" || return 1
  wait_gone 180 datavolume "$name-root" -n "$NS"
}

internet_gateway_ip_manifest() {
  cat <<GATEWAY
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: igw-ip
spec:
  providerNetwork: public
  target:
    kind: InternetGateway
    name: igw1
GATEWAY
}

internet_gateway_route_manifest() {
  cat <<GATEWAY
apiVersion: network.cloudyfolks.io/v1alpha1
kind: InternetGateway
metadata:
  name: igw1
spec:
  networkRef: $TENANT
  elasticIPRef: igw-ip
GATEWAY
}

internet_gateway_manifest() {
  internet_gateway_ip_manifest
  echo '---'
  internet_gateway_route_manifest
}

delete_internet_gateway() {
  if [ -n "$gateway_address" ]; then
    provider_peer_route "$gateway_address" del
    gateway_address=
  fi
  kubectl -n "$NS" delete internetgateway igw1 --ignore-not-found
  wait_gone 180 internetgateway igw1 -n "$NS"
  kubectl -n "$NS" delete elasticip igw-ip --ignore-not-found
  wait_gone 180 elasticip igw-ip -n "$NS"
  wait_empty 180 get ovn-snat-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=igw1
  wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=igw-ip
}

internet_gateway_cleanup() {
  probe_vm_cleanup igw-probe "$1"
  delete_internet_gateway
}

create_internet_gateway() {
  internet_gateway_manifest | kubectl -n "$NS" apply -f -
  wait_reason 120 elasticip igw-ip Ready Attached -n "$NS"
  wait_reason 180 internetgateway igw1 Ready Programmed -n "$NS"
  gateway_address=$(elastic_ip_address igw-ip)
  provider_pool_address "$gateway_address"
  expect_equal 1 "$(fabric_by_label ovn-snat-rules InternetGateway igw1 -o json | jq '.items | length')" "one snat rule for the one range of the Network"
  expect_contains "$(ovn_nbctl lr-nat-list "$TENANT")" "$gateway_address" "snat row of the gateway address"
  provider_peer_route "$gateway_address"
}

network_internet_gateway() {
  local gateway_address=
  (
    trap 'internet_gateway_cleanup "$?"' EXIT
    create_internet_gateway
    probe_vm_succeeds igw-probe default igw 192.0.2.250
  )
}

peer_network_manifest() {
  cat <<NETWORK
apiVersion: network.cloudyfolks.io/v1alpha1
kind: Network
metadata:
  name: peer
spec:
  tenantRef: $TENANT
  cidrs: ["10.101.0.0/16"]
---
apiVersion: network.cloudyfolks.io/v1alpha1
kind: NetworkPeering
metadata:
  name: $TENANT-peer
spec:
  networkRefs: [$TENANT, peer]
NETWORK
}

peer_subnet_manifest() {
  cat <<SUBNET
apiVersion: network.cloudyfolks.io/v1alpha1
kind: Subnet
metadata:
  name: peer
spec:
  networkRef: peer
  cidr: 10.101.0.0/24
SUBNET
}

peering_cleanup() {
  probe_vm_cleanup peer-probe "$1"
  kubectl delete networkpeering "$TENANT-peer" --ignore-not-found
  wait_gone 180 networkpeering "$TENANT-peer"
  kubectl -n "$NS" delete subnet.network.cloudyfolks.io peer --ignore-not-found
  wait_gone 180 subnet.network.cloudyfolks.io peer -n "$NS"
  kubectl delete network peer --ignore-not-found
  wait_gone 180 network peer
}

vpc_has_no_route_to() {
  local routes
  routes=$(kubectl get vpcs.fabric.cloudyfolks.io "$1" -o jsonpath='{.spec.staticRoutes}') || return 1
  [[ "$routes" != *"\"$2\""* ]]
}

peering_checks() {
  peer_network_manifest | kubectl apply -f -
  wait_reason 180 network peer Ready VpcReady
  peer_subnet_manifest | kubectl -n "$NS" apply -f -
  wait_reason 120 subnet.network.cloudyfolks.io peer Ready Applied -n "$NS"
  wait_reason 180 networkpeering "$TENANT-peer" Ready Programmed
  expect_contains "$(kubectl get networkpeering "$TENANT-peer" -o jsonpath='{.status.connectCIDR}')" "169.254." "connect network from the peering range"
  expect_contains "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.vpcPeerings}')" peer "peering in the Vpc of the tenant Network"
  expect_contains "$(kubectl get vpcs.fabric.cloudyfolks.io peer -o jsonpath='{.spec.vpcPeerings}')" "$TENANT" "peering in the Vpc of the peer Network"
  expect_contains "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.staticRoutes}')" 10.101.0.0/16 "route to the peer Network"
  probe_vm_succeeds peer-probe peer peering "$(vm_address)"
  kubectl delete networkpeering "$TENANT-peer"
  wait_gone 180 networkpeering "$TENANT-peer"
  wait_jsonpath 180 "[]" get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.vpcPeerings}'
  wait_jsonpath 180 "[]" get vpcs.fabric.cloudyfolks.io peer -o jsonpath='{.spec.vpcPeerings}'
  retry_until 180 vpc_has_no_route_to "$TENANT" 10.101.0.0/16
}

network_peering() {
  (
    trap 'peering_cleanup "$?"' EXIT
    peering_checks
  )
}

internal_load_balancer_cleanup() {
  kubectl -n "$NS" delete loadbalancer.network.cloudyfolks.io ilb1 --ignore-not-found
  wait_gone 180 loadbalancer.network.cloudyfolks.io ilb1 -n "$NS"
  wait_empty 180 get vips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=ilb1
  wait_empty 180 get switch-lb-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=ilb1
}

internal_load_balancer_checks() {
  local address
  kubectl -n "$NS" apply -f - <<BALANCER
apiVersion: network.cloudyfolks.io/v1alpha1
kind: LoadBalancer
metadata:
  name: ilb1
spec:
  listeners:
    - port: 8080
      protocol: TCP
      targets:
        - vmRef: vm1
          port: 8080
BALANCER
  wait_reason 180 loadbalancer.network.cloudyfolks.io ilb1 Ready Programmed -n "$NS"
  address=$(kubectl -n "$NS" get loadbalancer.network.cloudyfolks.io ilb1 -o jsonpath='{.status.address}')
  expect_equal "100.69.0.0/24 100.69.0.1" "$(kubectl get subnets.fabric.cloudyfolks.io "$TENANT-lb" -o jsonpath='{.spec.cidrBlock} {.spec.gateway}')" "load balancer plane"
  expect_equal "$TENANT-lb" "$(fabric_by_label vips LoadBalancer ilb1 -o jsonpath='{.items[0].spec.subnet}')" "vip subnet"
  expect_equal "$address" "$(fabric_by_label vips LoadBalancer ilb1 -o jsonpath='{.items[0].status.v4ip}')" "vip address"
  case "$address" in
  100.69.0.[0-9]*) ;;
  *)
    echo "vip $address is not in the load balancer plane" >&2
    return 1
    ;;
  esac
  expect_equal "" "$(fabric_by_label vips LoadBalancer ilb1 -o jsonpath='{.items[0].spec.type}')" "vip type"
  expect_contains "$(ovn_nbctl list Load_Balancer)" "\"$address:8080\"" "load balancer vip in OVN"
}

network_internal_load_balancer() {
  (
    trap internal_load_balancer_cleanup EXIT
    internal_load_balancer_checks
  )
}

services_settings() {
  local provider=$1 range=$2 resolver=$3
  kubectl patch setting network.services.provider-network --type merge -p "{\"spec\":{\"value\":\"$provider\"}}"
  kubectl patch setting network.services.identity-range --type merge -p "{\"spec\":{\"value\":\"$range\"}}"
  kubectl patch setting network.services.resolver --type merge -p "{\"spec\":{\"value\":\"$resolver\"}}"
}

services_checks() {
  local identity setting
  # The later steps run with the services plane on; the EXIT trap of the
  # suite puts the Settings back, or the next run finds the plane in the Vpc.
  for setting in network.services.provider-network network.services.identity-range network.services.resolver; do
    record_setting "$setting"
  done
  services_settings services 203.0.115.240/29 203.0.112.10
  wait_not_empty 180 get network "$TENANT" -o jsonpath='{.status.servicesIdentity}'
  wait_reason 180 network "$TENANT" ExternalReady Connected
  identity=$(kubectl get network "$TENANT" -o jsonpath='{.status.servicesIdentity}')
  case "$identity" in
  203.0.115.24[1-6]) ;;
  *)
    echo "services identity $identity is not a usable address of 203.0.115.240/29" >&2
    return 1
    ;;
  esac
  expect_equal "$identity" "$(kubectl get ovn-eips.fabric.cloudyfolks.io "$TENANT-services-snat" -o jsonpath='{.spec.v4Ip}')" "identity address of the Fabric eip"
  expect_equal 3 "$(kubectl get ovn-snat-rules.fabric.cloudyfolks.io -o name | grep -c "/$TENANT-services-snat-")" "identity snat rules"
  expect_contains "$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.extraExternalSubnets}')" provider-services "services plane in the Vpc"
}

network_services_identity() {
  services_checks
}

egress_echo() {
  exec ip netns exec bdrext python3 - <<'PY'
import select
import socket

listeners = [socket.create_server(("192.0.2.250", port)) for port in (8080, 25)]
while True:
    for listener in select.select(listeners, [], [])[0]:
        conn, peer = listener.accept()
        with conn:
            conn.sendall((peer[0] + "\n").encode())
PY
}

egress_probe_script() {
  cat <<'SCRIPT'
#!/bin/sh
round=0
while [ $round -lt 600 ]; do
  round=$((round + 1))
  web=$(nc -w 3 192.0.2.250 8080 </dev/null 2>/dev/null)
  smtp=$(nc -w 3 192.0.2.250 25 </dev/null 2>/dev/null)
  echo "PROBE-egress $round ${web:-fail} ${smtp:-fail}" > /dev/console
  sleep 2
done
SCRIPT
}

egress_probe_is() {
  local line
  line=$(probe_value "$1" egress) || return 1
  [ "${line%% *}" -ge "$2" ] && [ "${line#* }" = "$3 $4" ]
}

wait_egress_probe() {
  local name=$1 web=$2 smtp=$3 before
  retry_until 300 probe_reported "$name" egress
  before=$(probe_value "$name" egress)
  before=${before%% *}
  [[ "$before" =~ ^[0-9]+$ ]]
  retry_until 300 egress_probe_is "$name" "$((before + 2))" "$web" "$smtp" || {
    echo "$name: want '$web $smtp' on ports 8080 and 25, got '$(probe_value "$name" egress)'" >&2
    return 1
  }
}

tenant_vpc_has_no_policy_routes() {
  local vpc
  vpc=$(kubectl get vpcs.fabric.cloudyfolks.io "$TENANT" -o json) || return 1
  jq -e '(.spec.policyRoutes // []) | length == 0' <<<"$vpc"
}

wait_network_egress() {
  local mode=$1
  wait_jsonpath 180 "$mode" get network "$TENANT" -o jsonpath='{.status.egress}'
  if [ "$mode" = Shared ]; then
    wait_jsonpath 180 "$shared_egress_address" get network "$TENANT" -o jsonpath='{.status.egressAddress}'
    wait_jsonpath 180 "$shared_egress_router" get vpcs.fabric.cloudyfolks.io "$TENANT" -o jsonpath='{.spec.policyRoutes[?(@.action=="reroute")].nextHopIP}'
  else
    expect_equal "" "$(kubectl get network "$TENANT" -o jsonpath='{.status.egressAddress}')" "shared address in $mode mode"
    retry_until 180 tenant_vpc_has_no_policy_routes
  fi
}

shared_egress_cleanup() {
  local status=$1 pid=$2
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  provider_peer_route "$shared_egress_address" del
  if [ -n "$fip_address" ]; then provider_peer_route "$fip_address" del; fi
  kubectl patch network "$TENANT" --type merge -p '{"spec":{"internetAccess":"Shared"}}'
  kubectl -n "$NS" delete elasticip egress-ip --ignore-not-found
  wait_empty 180 get ovn-fips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=egress-ip
  probe_vm_cleanup egress-fip "$status"
  probe_vm_cleanup egress-probe "$status"
  delete_internet_gateway
  wait_network_egress Shared
}

shared_egress_checks() {
  local name shared
  shared=$(kubectl get network "$TENANT" -o jsonpath='{.status.egressAddress}')
  provider_peer_route "$shared"
  wait_jsonpath 180 true get ovn-snat-rules.fabric.cloudyfolks.io "bedrock-egress-snat-203-0-115-240-29-${shared_egress_address//./-}" -o jsonpath='{.status.ready}'
  expect_contains "$(kubectl get vpcs.fabric.cloudyfolks.io bedrock-egress -o jsonpath='{.spec.policyRoutes[?(@.action=="drop")].match}')" "tcp.dst == {25}" "blocked port in the egress router policy"
  expect_contains "$(ovn_nbctl lr-nat-list bedrock-egress)" "$shared" "shared snat address"
  for name in egress-probe egress-fip; do
    probe_vm_manifest "$name" default egress_probe_script | kubectl -n "$NS" apply -f -
    wait_jsonpath 600 Running -n "$NS" get virtualmachine "$name" -o jsonpath='{.status.phase}'
  done
  elastic_ip_manifest egress-ip | kubectl -n "$NS" apply -f -
  kubectl -n "$NS" patch elasticip egress-ip --type merge -p '{"spec":{"target":{"kind":"VirtualMachine","name":"egress-fip"}}}'
  wait_reason 180 elasticip egress-ip Ready Attached -n "$NS"
  retry_until 120 fabric_equals true ovn-fips ElasticIP egress-ip '{.items[0].status.ready}'
  fip_address=$(elastic_ip_address egress-ip)
  provider_pool_address "$fip_address"
  provider_peer_route "$fip_address"
  wait_egress_probe egress-fip "$fip_address" "$fip_address"
  wait_egress_probe egress-probe "$shared" fail
  create_internet_gateway
  wait_network_egress Dedicated
  wait_egress_probe egress-probe "$gateway_address" "$gateway_address"
  delete_internet_gateway
  wait_network_egress Shared
  wait_egress_probe egress-probe "$shared" fail
  kubectl patch network "$TENANT" --type merge -p '{"spec":{"internetAccess":"Private"}}'
  wait_network_egress Private
  wait_egress_probe egress-probe fail fail
  wait_egress_probe egress-fip "$fip_address" "$fip_address"
}

network_shared_egress() {
  local transit pid fip_address= gateway_address=
  transit=$(shared_egress_transit)
  if [ -z "$transit" ]; then
    echo "shared egress needs BGP and a separate transit provider network: skipping the shared egress check"
    return 0
  fi
  wait_empty 120 -n "$NS" get internetgateways
  wait_network_egress Shared
  (
    egress_echo &
    pid=$!
    trap 'shared_egress_cleanup "$?" "$pid"' EXIT
    shared_egress_checks
  )
}

guard_namespace=guard-e2e
# In bgp mode the tenant VLAN of the flat lab does not reach the host: the guard leg is the transit leg
# (E2E_GUARD_LEG_INTERFACE, an address of the transit network in E2E_GUARD_LEG_ADDRESS, its gateway in
# E2E_GUARD_LEG_GATEWAY), and E2E_GUARD_LEG_ALLOW_SOURCES (a comma list) keeps the BGP peers allowed.
guard_leg_address=${E2E_GUARD_LEG_ADDRESS:-192.0.2.249}
if [ -n "$flat_transit" ]; then guard_leg_address=${E2E_GUARD_LEG_ADDRESS:-198.18.0.249}; fi
guard_leg_gateway=${E2E_GUARD_LEG_GATEWAY:-192.0.2.1}
# The legs are the provider bridges on the flat lab. With a tagged provider network (the simulated
# switch fabric) they are VLAN interfaces of the bridge, for example br-public.100 and br-public.200.
guard_leg_interface=${E2E_GUARD_LEG_INTERFACE:-br-public}
guard_services_leg_interface=${E2E_GUARD_SERVICES_LEG_INTERFACE:-br-services}
guard_input_port=18022
guard_node_port=30180
guard_legs=$(jq -cn --arg leg "$guard_leg_interface" --arg services "$guard_services_leg_interface" --arg allow "${E2E_GUARD_LEG_ALLOW_SOURCES:-}" '
  [{interface: $leg} + (if $allow == "" then {} else {allowSources: ($allow | split(","))} end), {interface: $services}]')
guard_run_annotation=bedrock.cloudyfolks.io/e2e-host-guard-run
guard_run_path=/metadata/annotations/${guard_run_annotation//\//~1}

# The management network is spec.managementCIDR of the Cluster. bedrock init
# sets it from spec.network.managementInterface, which need not carry the
# default route (multi-NIC hosts). Without it, the network of the interface
# that holds the API VIP is the management network, and the network of the
# default route is the last resort.
host_management_cidr() {
  local cidr
  cidr=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.managementCIDR}')
  if [ -n "$cidr" ]; then
    echo "$cidr"
    return
  fi
  host_management_pick network "$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.api.vip}')"
}

# The address of this host on the management network.
host_management_address() {
  host_management_pick address "$(host_management_cidr)"
}

host_management_pick() {
  python3 -c '
import ipaddress, json, sys
mode, value = sys.argv[1], sys.argv[2]
links, routes = json.loads(sys.argv[3] or "[]"), json.loads(sys.argv[4] or "[]")
interfaces = [(link.get("ifname", ""), ipaddress.ip_interface("%s/%s" % (a["local"], a["prefixlen"])))
              for link in links for a in link.get("addr_info", [])
              if a.get("family", "inet") == "inet" and a["prefixlen"] < 32]
if mode == "address":
    network = ipaddress.ip_network(value)
    found = [str(i.ip) for _, i in interfaces if i.ip in network]
else:
    vip = ipaddress.ip_address(value) if value else None
    found = [str(i.network) for _, i in interfaces if vip is not None and vip in i.network]
    default = routes[0].get("dev") if routes else None
    found += [str(i.network) for name, i in interfaces if name == default]
if not found:
    sys.exit("no IPv4 address of this host for %s %s" % (mode, value))
print(found[0])
' "$1" "$2" "$(ip -json -4 addr show)" "$(ip -json route show default)"
}

ensure_management_cidr() {
  local want=$1 current
  current=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.managementCIDR}')
  if [ -z "$current" ]; then
    kubectl patch cluster.platform.cloudyfolks.io cluster --type merge -p "{\"spec\":{\"managementCIDR\":\"$want\"}}"
    return
  fi
  expect_equal "$want" "$current" "management cidr of the cluster"
}

guard_backend_manifest() {
  cat <<BACKEND
apiVersion: v1
kind: Pod
metadata:
  name: backend
  namespace: $guard_namespace
  labels:
    app: backend
spec:
  containers:
    - name: httpd
      image: docker.io/library/busybox:1.37.0
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "mkdir -p /www && echo guard-e2e > /www/index.html && exec httpd -f -p 8080 -h /www"]
      readinessProbe:
        tcpSocket:
          port: 8080
        periodSeconds: 3
---
apiVersion: v1
kind: Service
metadata:
  name: backend
  namespace: $guard_namespace
spec:
  type: NodePort
  selector:
    app: backend
  ports:
    - port: 8080
      targetPort: 8080
      nodePort: $guard_node_port
BACKEND
}

start_guard_input_listener() {
  # Bind both the address and the interface: Linux can accept a local IP on other interfaces.
  exec {guard_input_fd}> >(
    exec python3 -c '
import socket
import sys
from http.server import BaseHTTPRequestHandler
from select import select
from socketserver import ThreadingTCPServer


class ProbeHandler(BaseHTTPRequestHandler):
    timeout = 3

    def do_GET(self):
        self.send_response(200, "guard-e2e-host")
        self.end_headers()
        self.wfile.write(b"guard-e2e-host\n")


interface, address, port = sys.argv[1:]
with ThreadingTCPServer((address, int(port)), ProbeHandler, bind_and_activate=False) as server:
    server.socket.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, interface.encode() + b"\0")
    server.allow_reuse_address = True
    server.daemon_threads = True
    server.timeout = 0
    server.server_bind()
    server.server_activate()
    while sys.stdin not in select([sys.stdin, server], [], [])[0]:
        server.handle_request()
' "$guard_leg_interface" "$guard_leg_address" "$guard_input_port"
  )
  guard_input_pid=$!
}

stop_guard_input_listener() {
  # Closing the control pipe stops the original child without signaling a PID.
  exec {guard_input_fd}>&- || return 1
  wait "$guard_input_pid"
}

guard_input_listening() {
  local listener
  listener=$(ss -Hltnp "sport = :$guard_input_port" |
    grep -F "$guard_leg_address%$guard_leg_interface:$guard_input_port ") || return 1
  [[ "$listener" == *"pid=$guard_input_pid,"* ]]
}

guard_probe_script() {
  cat <<SCRIPT
#!/bin/sh
reach() {
  if [ "\$#" -eq 1 ]; then
    if nc -z -w 3 $guard_leg_address "\$1" >/dev/null 2>&1; then echo connected; else echo fail; fi
    return
  fi
  # The pinned nc runs this shell only after connecting. Bound the first line read.
  nc -w 3 $guard_leg_address "\$1" -e /bin/sh -c '
    trap "" PIPE
    printf "GET / HTTP/1.0\r\n\r\n" || exit 10
    IFS= read -r -t 4 reply || exit 10
    [ "\$reply" = "HTTP/1.0 200 \$1\$(printf "\r")" ] || exit 11
  ' guard-reply "\$2" >/dev/null 2>&1
  case "\$?" in
    0) echo ok ;;
    10) echo no-banner ;;
    11) echo unexpected ;;
    *) echo fail ;;
  esac
}
round=0
while [ \$round -lt 300 ]; do
  round=\$((round + 1))
  input_result=\$(reach $guard_input_port guard-e2e-host)
  api_result=\$(reach 6443)
  port_result=\$(reach $guard_node_port)
  control=fail
  if ping -c 1 -W 2 192.0.2.250 >/dev/null 2>&1; then control=ok; fi
  echo "GUARD-ROUND \$round input=\$input_result p6443=\$api_result np=\$port_result ctl=\$control" > /dev/console
  sleep 2
done
SCRIPT
}

guard_probe_manifest() {
  cat <<VM
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: guard-probe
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
$(guard_probe_script | sed 's/^/      /')
  running: true
VM
}

guard_line() {
  guest_console_log guard-probe | tr -d '\r' | sed -n 's/.*GUARD-ROUND //p' | sed 's/ *$//' | tail -1
}

guard_round() {
  local line
  line=$(guard_line)
  echo "${line%% *}"
}

guard_line_has() {
  local minimum=$1 want=$2 line
  line=$(guard_line)
  [ "${line%% *}" -ge "$minimum" ] && [[ " $line " == *" $want "* ]]
}

legs_table_lists_interfaces() {
  local table
  table=$(nft list table inet bedrock_legs) || return 1
  [[ "$table" == *"\"$guard_leg_interface\""* && "$table" == *"\"$guard_services_leg_interface\""* ]]
}

legs_chain_counts_drops() {
  local chain
  chain=$(nft list chain inet bedrock_legs "$1") || return 1
  [[ "$chain" =~ counter\ packets\ [1-9][0-9]*\ bytes ]]
}

legs_table_absent() {
  nft -j list tables | jq -e \
    'all(.nftables[].table // empty; .family != "inet" or .name != "bedrock_legs")' >/dev/null
}

host_node_name() {
  hostname | tr '[:upper:]' '[:lower:]'
}

enable_host_management() {
  local node=$1
  kubectl patch host "$node" --type merge -p '{"spec":{"management":{"enabled":true}}}'
  wait_condition 300 host "$node" ManagementApplied True
}

# TenantLegsGuarded counts every Host, so the guard needs management on all
# of them, not only on the host that runs the suite.
cluster_hosts() {
  kubectl get hosts -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}

enable_management_on_every_host() {
  local hosts node
  hosts=$(cluster_hosts) || return 1
  if [ -z "$hosts" ]; then
    echo "No Host objects in the cluster" >&2
    return 1
  fi
  for node in $hosts; do
    enable_host_management "$node" || return 1
  done
}

host_serves_node_port() {
  [ "$(curl -sS --max-time 5 "http://$1:$guard_node_port/")" = guard-e2e ]
}

guard_unowned_cluster() {
  kubectl get cluster.platform.cloudyfolks.io cluster -o json | jq -ce --arg annotation "$guard_run_annotation" '
    select((.spec.tenantLegs // []) == [] and .metadata.annotations[$annotation] == null)'
}

guard_interface_up() {
  ip -json link show dev "$guard_leg_interface" | jq -e '.[0].flags | index("UP") != null'
}

host_guard_preflight() {
  underlay_is_ready || return 1
  retry_until 120 guard_interface_up || return 1
  if ! ip -json -4 addr show to "$guard_leg_address/32" |
    jq -e --arg address "$guard_leg_address" 'all(.[].addr_info[]; .local != $address)' >/dev/null; then
    echo "Cannot verify fixture address $guard_leg_address is unused" >&2
    return 1
  fi
  if ! guard_unowned_cluster >/dev/null || ! legs_table_absent; then
    echo "Cannot verify the tenant leg guard is unset" >&2
    return 1
  fi
}

apply_guard_legs() {
  local cluster patch run
  cluster=$(guard_unowned_cluster) || return 1
  guard_cluster_uid=$(jq -er '.metadata.uid | select(length > 0)' <<<"$cluster") || return 1
  guard_setup_version=$(jq -er '.metadata.resourceVersion | strings | select(length > 0)' <<<"$cluster") || return 1
  guard_previous_legs=$(jq -c '.spec.tenantLegs // null' <<<"$cluster") || return 1
  read -r run < /proc/sys/kernel/random/uuid || return 1
  patch=$(jq -ce --argjson legs "$guard_legs" --arg annotation "$guard_run_annotation" \
    --arg path "$guard_run_path" --arg run "$run" '[
      {op:"test", path:"/metadata/uid", value:.metadata.uid},
      {op:"test", path:"/metadata/resourceVersion", value:.metadata.resourceVersion},
      (if .metadata.annotations == null then
         {op:"add", path:"/metadata/annotations", value:{($annotation):$run}}
       else {op:"add", path:$path, value:$run} end),
      {op:"add", path:"/spec/tenantLegs", value:$legs}
    ]' <<<"$cluster") || return 1
  # The patch may commit even if kubectl never receives a response.
  guard_run_id=$run
  kubectl patch cluster.platform.cloudyfolks.io cluster --type json -p "$patch"
}

guard_legs_restored() {
  jq -e --arg uid "$guard_cluster_uid" --arg version "$guard_setup_version" --arg annotation "$guard_run_annotation" \
    --argjson previous "$guard_previous_legs" '
      .metadata.uid == $uid and .metadata.annotations[$annotation] == null
      and (.spec.tenantLegs // null) == $previous
      and (.metadata.resourceVersion | strings | length > 0) and .metadata.resourceVersion != $version' \
    >/dev/null <<<"$1"
}

reconcile_guard_legs() {
  local cluster patch
  cluster=$(kubectl get cluster.platform.cloudyfolks.io cluster -o json) || return 1
  if guard_legs_restored "$cluster"; then
    legs_table_absent || return 1
    return 0
  fi
  # With the setup version still current, claim only the marker to fence a late setup patch.
  patch=$(jq -ce --arg uid "$guard_cluster_uid" --arg version "$guard_setup_version" \
    --arg annotation "$guard_run_annotation" --arg path "$guard_run_path" --arg run "$guard_run_id" \
    --argjson legs "$guard_legs" --argjson previous "$guard_previous_legs" '
      select(.metadata.uid == $uid and (.metadata.resourceVersion | strings | length > 0)) |
      .metadata.annotations[$annotation] as $owner |
      (.spec.tenantLegs // null) as $current |
      [
        {op:"test", path:"/metadata/uid", value:$uid},
        {op:"test", path:"/metadata/resourceVersion", value:.metadata.resourceVersion}
      ] + (
        if $owner == null and $current == $previous and .metadata.resourceVersion == $version then
          [if .metadata.annotations == null then
             {op:"add", path:"/metadata/annotations", value:{($annotation):$run}}
           else {op:"add", path:$path, value:$run} end]
        elif $owner == $run and ($current == $previous or $current == $legs) then
          [{op:"test", path:$path, value:$run}] +
          (if $current == $legs then [
             {op:"test", path:"/spec/tenantLegs", value:$legs},
             (if $previous == null then {op:"remove", path:"/spec/tenantLegs"}
              else {op:"replace", path:"/spec/tenantLegs", value:$previous} end)
           ] else [] end) +
          [{op:"remove", path:$path}]
        else empty end
      )' <<<"$cluster") || {
    echo "Refusing to restore tenant legs: cluster identity, marker, or legs changed" >&2
    return 2
  }
  # A conflict or lost response requires another read; a success also needs verification.
  kubectl patch cluster.platform.cloudyfolks.io cluster --type json -p "$patch" >/dev/null || true
  return 1
}

restore_guard_legs() {
  local deadline=$((SECONDS + 120)) status
  while [ "$SECONDS" -lt "$deadline" ]; do
    status=0
    reconcile_guard_legs || status=$?
    case "$status" in
      0) return 0 ;;
      2) return 1 ;;
    esac
    sleep 1
  done
  echo "Timed out restoring tenant leg guard and verifying nft cleanup" >&2
  return 1
}

host_guard_diagnostics() {
  guard_line >&2 || true
  nft list table inet bedrock_legs >&2 || true
  ip -br addr show "$guard_leg_interface" >&2 || true
  kubectl -n "$guard_namespace" get pods,svc -o wide >&2 || true
}

guard_cleanup_step() {
  "$@" && return 0
  echo "Host guard cleanup failed: $*" >&2
  cleanup_failed=1
}

host_guard_cleanup() {
  local status=$1 cleanup_failed=0
  if [ -n "$guard_input_fd" ]; then
    guard_cleanup_step stop_guard_input_listener
  fi
  if [ "$status" -ne 0 ]; then
    host_guard_diagnostics
  fi
  if [ "$guard_owns_vm" = 1 ]; then
    guard_cleanup_step probe_vm_cleanup guard-probe "$status"
  fi
  if [ -n "$guard_run_id" ]; then
    guard_cleanup_step restore_guard_legs
  fi
  # The guard needs management on every Host, so management (and the
  # management network, if the step set it) go back only after the legs.
  # After a failed cleanup the EXIT trap of the suite tries again.
  if [ "$cleanup_failed" -eq 0 ]; then
    guard_cleanup_step restore_run host-guard/
  fi
  if [ "$guard_owns_route" = 1 ]; then
    guard_cleanup_step provider_host_route "$guard_gateway_address" "$guard_leg_interface" del
    guard_cleanup_step provider_peer_route "$guard_gateway_address" del
  fi
  if [ "$guard_owns_address" = 1 ]; then
    guard_cleanup_step ip addr del "$guard_leg_address/24" dev "$guard_leg_interface"
  fi
  if [ "$guard_owns_namespace" = 1 ]; then
    guard_cleanup_step kubectl delete namespace "$guard_namespace" --ignore-not-found --wait=false
    guard_cleanup_step wait_gone 180 namespace "$guard_namespace"
  fi
  if [ "$guard_owns_gateway" = 1 ]; then
    guard_cleanup_step kubectl -n "$NS" delete internetgateway igw1 --ignore-not-found --wait=false
    guard_cleanup_step wait_gone 180 internetgateway igw1 -n "$NS"
  fi
  if [ "$guard_owns_ip" = 1 ]; then
    guard_cleanup_step kubectl -n "$NS" delete elasticip igw-ip --ignore-not-found --wait=false
    guard_cleanup_step wait_gone 180 elasticip igw-ip -n "$NS"
  fi
  if [ "$guard_owns_gateway" = 1 ]; then
    guard_cleanup_step wait_empty 180 get ovn-snat-rules.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=igw1
  fi
  if [ "$guard_owns_ip" = 1 ]; then
    guard_cleanup_step wait_empty 180 get ovn-eips.fabric.cloudyfolks.io -l bedrock.cloudyfolks.io/name=igw-ip
  fi
  if [ "$cleanup_failed" -ne 0 ]; then
    host_guard_diagnostics
    if [ "$status" -eq 0 ]; then status=1; fi
  fi
  exit "$status"
}

host_guard_checks() {
  local management_address before later
  management_address=$(host_management_address)
  kubectl create namespace "$guard_namespace"
  guard_owns_namespace=1
  guard_backend_manifest | kubectl create -f -
  wait_condition 300 pod backend Ready True -n "$guard_namespace"
  ip addr add "$guard_leg_address/24" dev "$guard_leg_interface"
  guard_owns_address=1
  start_guard_input_listener
  retry_until 10 guard_input_listening
  internet_gateway_ip_manifest | kubectl -n "$NS" create -f -
  guard_owns_ip=1
  internet_gateway_route_manifest | kubectl -n "$NS" create -f -
  guard_owns_gateway=1
  wait_reason 120 elasticip igw-ip Ready Attached -n "$NS"
  wait_reason 180 internetgateway igw1 Ready Programmed -n "$NS"
  guard_gateway_address=$(elastic_ip_address igw-ip)
  provider_host_route "$guard_gateway_address" "$guard_leg_interface"
  guard_owns_route=1
  # The control ping of the probe goes to bdrext.
  provider_peer_route "$guard_gateway_address"
  guard_probe_manifest | kubectl -n "$NS" create -f -
  guard_owns_vm=1
  wait_jsonpath 600 Running -n "$NS" get virtualmachine guard-probe -o jsonpath='{.status.phase}'
  retry_until 600 guard_line_has 1 "input=ok"
  record_management_cidr host-guard
  ensure_management_cidr "$(host_management_cidr)"
  record_host_management host-guard
  enable_management_on_every_host
  apply_guard_legs
  wait_condition 300 cluster.platform.cloudyfolks.io cluster TenantLegsGuarded True
  wait_condition 300 cluster.platform.cloudyfolks.io cluster NodePortsScoped True
  retry_until 600 legs_table_lists_interfaces
  retry_until 120 host_serves_node_port "$management_address"
  before=$(guard_round)
  retry_until 300 guard_line_has "$((before + 2))" "input=fail p6443=fail np=fail ctl=ok"
  later=$(guard_round)
  retry_until 300 guard_line_has "$((later + 2))" "input=fail p6443=fail np=fail ctl=ok"
  guard_input_listening
  retry_until 60 legs_chain_counts_drops leg_input
  retry_until 60 legs_chain_counts_drops prerouting
  host_serves_node_port "$management_address"
}

network_host_guard() {
  (
    local guard_input_fd= guard_input_pid= guard_previous_legs= guard_run_id= guard_cluster_uid=
    local guard_setup_version=
    local guard_owns_namespace=0 guard_owns_address=0 guard_owns_vm=0
    local guard_owns_gateway=0 guard_owns_ip=0 guard_owns_route=0 guard_gateway_address=
    kubectl() { timeout --kill-after=1s 8s kubectl --request-timeout=5s "$@"; }
    host_guard_preflight || return 1
    trap 'host_guard_cleanup "$?"' EXIT
    host_guard_checks
  )
}

network_dump() {
  echo "--- ovn nat and load balancers"
  ovn_nbctl lr-nat-list "$TENANT" 2>&1 || true
  ovn_nbctl list Load_Balancer 2>&1 || true
}
