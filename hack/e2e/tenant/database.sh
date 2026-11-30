database_class=e2e-small
database_namespace=bedrock-dbaas
database_probe_vm=database-probe
database_endpoint_uid=

database_setting() {
  kubectl patch setting "$1" --type merge -p "{\"spec\":{\"value\":\"$2\"}}"
  wait_jsonpath 60 "$2" get setting "$1" -o jsonpath='{.status.applied}'
}

database_uid() {
  kubectl -n "$NS" get database "$1" -o jsonpath='{.metadata.uid}'
}

database_primary_pod() {
  kubectl -n "$database_namespace" get pods -l "cnpg.io/cluster=db-$(database_uid "$1"),cnpg.io/instanceRole=primary" -o jsonpath='{.items[0].metadata.name}'
}

database_sql() {
  local name=$1 pod
  shift
  pod=$(database_primary_pod "$name") || return 1
  database_postgres_exec "$pod" "$@"
}

database_postgres_exec() {
  local pod=$1
  shift
  kubectl -n "$database_namespace" exec "$pod" -c postgres -- psql -X -q -A -t -h /controller/run -U postgres -d "${DATABASE_SQL_DB:-app}" -v ON_ERROR_STOP=1 "$@"
}

database_manifest() {
  local name=$1 extra=${2:-}
  cat <<DATABASE
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: Database
metadata:
  name: $name
spec:
  engine: postgresql
  version: "17"
  class: $database_class
  storageGi: 5
  subnetRef: default
$extra
DATABASE
}

database_class_manifest() {
  cat <<CLASS
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseClass
metadata:
  name: $database_class
spec:
  cpu: 500m
  memory: 1Gi
  minStorageGi: 1
  maxStorageGi: 20
  highAvailability: false
  enabled: true
CLASS
}

database_prepare() {
  local reserved_vips="$e2e_database_vip_prefix.0/24"
  if [ -z "${E2E_DATABASE_VIP_RANGE:-}" ]; then
    echo "E2E_DATABASE_VIP_RANGE is not set" >&2
    return 1
  fi
  if ! python3 - "$E2E_DATABASE_VIP_RANGE" "$reserved_vips" <<'PY'
from ipaddress import IPv4Network
import sys

requested, reserved = sys.argv[1:]
try:
    network = IPv4Network(requested)
except ValueError:
    sys.exit(1)
sys.exit(str(network) != requested or network.prefixlen > 29 or not network.subnet_of(IPv4Network(reserved)))
PY
  then
    echo "E2E_DATABASE_VIP_RANGE must be an IPv4 CIDR inside $reserved_vips with a prefix no longer than /29" >&2
    return 1
  fi
  if ! kubectl get subnets.fabric.cloudyfolks.io provider-services -o json |
    jq -e --arg hosts "$e2e_services_host_exclusion" --arg vips "$e2e_database_vip_exclusion" \
      '.spec.excludeIps | (index($hosts) != null) and (index($vips) != null)' >/dev/null; then
    echo "provider-services must exclude $e2e_services_host_exclusion and $e2e_database_vip_exclusion; initialize with the current E2E fixture" >&2
    return 1
  fi
  database_setting database.enabled true
  ip addr replace "$e2e_services_host_ip/22" dev br-services
  database_setting database.vip-range "$E2E_DATABASE_VIP_RANGE"
  database_setting database.vip-interface br-services
  kubectl patch addon cnpg --type merge -p '{"spec":{"enabled":true}}'
  wait_condition 900 addon cnpg Ready True
  wait_not_empty 120 get databaseversion postgresql-17 -o jsonpath='{.spec.image}'
  database_class_manifest | kubectl apply -f -
  wait_not_empty 120 get namespace "$database_namespace" -o jsonpath='{.metadata.name}'
  wait_not_empty 120 get resourcequota databases -n "$database_namespace" -o jsonpath='{.status.hard}'
}

database_secret_field() {
  kubectl -n "$NS" get secret "$1" -o jsonpath="{.data.$2}" | base64 -d
}

database_endpoint_diagnostics() {
  local name=$1 uid vip pod selector gate_pod= slices status
  local -a kube=(timeout -k 1s 6s kubectl --request-timeout=5s)
  echo "--- Managed database endpoint diagnostics"
  uid=$("${kube[@]}" -n "$NS" get database "$name" -o jsonpath='{.metadata.uid}') || return 1
  [[ "$uid" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || return 1
  vip=$("${kube[@]}" -n "$database_namespace" get service "db-$uid-vip" \
    -o jsonpath='{.metadata.annotations.kube-vip\.io/loadbalancerIPs}' 2>/dev/null) || vip=
  [[ "$vip" =~ ^[0-9]+(\.[0-9]+){3}$ ]] || vip=
  echo "gate_vip=${vip:-unavailable}"
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
    "${kube[@]}" -n "$NS" get database "$name" \
      -o jsonpath='{range .status.conditions[*]}{.type}{" "}{.status}{" "}{.reason}{"\n"}{end}' || true
    if slices=$("${kube[@]}" -n "$database_namespace" get endpointslices -l "kubernetes.io/service-name=db-$uid-vip" -o json); then
      jq -r '.items[].endpoints[] | "gate_endpoint=\(.addresses[0]) ready=\(.conditions.ready)"' <<<"$slices"
      gate_pod=$(jq -er '[.items[] | select(.addressType == "IPv4") | .endpoints[] |
        select(.conditions.ready == true and .targetRef.kind == "Pod") | .targetRef.name]
        | select(length == 1) | .[0]' <<<"$slices") || gate_pod=
    fi
  fi
  selector="app.kubernetes.io/instance=db-$uid,app.kubernetes.io/component=endpoint"
  pod=$("${kube[@]}" -n "$NS" get pods -l "$selector" --field-selector=status.phase=Running -o name) || pod=
  if [[ ! "$pod" =~ ^pod/[a-z0-9-]+$ ]]; then
    echo "Unique running database endpoint pod unavailable"
    if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
      echo "wire_observation=incomplete reason=unique running endpoint unavailable" >&2
    fi
    return 1
  fi
  echo "endpoint=$pod"
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
    [[ $("${kube[@]}" -n "$NS" get "$pod" -o jsonpath='{.spec.runtimeClassName}') == kata ]] || return 1
  fi
  "${kube[@]}" -n "$NS" logs "$pod" -c haproxy --tail=30 --timestamps 2>/dev/null |
    awk '$1 ~ /^[0-9-]+T[0-9:.]+Z$/ && match($0, /reason: Layer[4567] [a-z ]+/) {
      print $1, substr($0, RSTART, RLENGTH)
    }' || true
  local -a probe=(kubectl --request-timeout=40s -n "$NS" exec "$pod" -c haproxy -- sh -c '
    stats() {
      printf "show stat gate 4 -1\n" |
        timeout -k 1 3 socat -T 2 - UNIX-CONNECT:/tmp/bedrock-haproxy.sock 2>/dev/null |
        awk -F, -v phase="$1" "
          /^# pxname,/ { for (column = 1; column <= NF; column++) fields[\$column] = column }
          \$1 == \"gate\" && \$2 == \"gate\" && fields[\"status\"] && fields[\"check_status\"] && fields[\"check_duration\"] {
            status = \$(fields[\"status\"])
            check = \$(fields[\"check_status\"])
            duration = \$(fields[\"check_duration\"])
            if (status ~ /^(UP|DOWN|NOLB)( [0-9]+\\/[0-9]+)?$/ && check ~ /^(\\* )?[A-Z0-9]+$/ && duration ~ /^[0-9]+$/) {
              printf \"haproxy_%s status=%s check=%s duration_ms=%s\\n\", phase, status, check, duration
              found = 1
            }
          }
          END { if (!found) { printf \"haproxy_%s=unavailable\\n\", phase; exit 1 } }
        "
    }
    sslrequest() {
      response=$(printf "\000\000\000\010\004\322\026\057" |
        "$@" 2>/dev/null | head -c 1 | od -An -tx1 | tr -d "[:space:]")
      case "$response" in
        53) echo S ;;
        4e) echo N ;;
        "") echo no-response ;;
        *) echo unexpected-response ;;
      esac
    }
    tls_target="OPENSSL-CONNECT:$1:5432,cert=/certs/tenant.pem,key=/certs/tenant.pem,cafile=/certs/ca.crt,verify=1,openssl-commonname=$2,openssl-no-sni,openssl-min-proto-version=TLS1.2"
    missing=0
    phase=
    if [ "$3" = wire ]; then
      phase=wire_
    fi
    stats "${phase}before" || missing=1
    printf "show servers state gate\n" |
      timeout -k 1 3 socat -T 2 - UNIX-CONNECT:/tmp/bedrock-haproxy.sock 2>/dev/null |
      awk -v phase="$phase" -v vip="$1" "
        /^# be_id / { for (column = 2; column <= NF; column++) fields[\$column] = column - 1 }
        \$2 == \"gate\" && \$4 == \"gate\" && fields[\"srv_addr\"] && fields[\"srv_port\"] {
          address = \$(fields[\"srv_addr\"])
          port = \$(fields[\"srv_port\"])
          if (address ~ /^[0-9.]+$/ && port ~ /^[0-9]+$/) {
            printf \"haproxy_%starget=%s:%s\\n\", phase, address, port
            if (phase == \"wire_\" && (address != vip || port != 5432)) exit 1
            found = 1
          }
        }
        END { if (!found) { printf \"haproxy_%starget=unverified\\n\", phase; exit 1 } }
      " || missing=1
    if [ "$3" = wire ]; then
      if [ "$missing" -ne 0 ]; then
        echo "wire_observation=incomplete reason=active HAProxy check or target unavailable" >&2
        exit 1
      fi
      echo "gate_sslrequest_source_port=21080"
      printf "gate_sslrequest=%s\n" "$(sslrequest timeout -k 1 5 socat STDIO,ignoreeof "$tls_target,sourceport=21080")"
      # Leave room for multiple passive checks without opening other probe sockets.
      sleep 6
      stats wire_after
      exit $?
    fi
    for path in healthz readyz; do
      code=$(wget -S -T 2 -O /dev/null "http://127.0.0.1:8404/$path" 2>&1 |
        awk "/HTTP\/1[.][01] [1-5][0-9][0-9]/ {print \$2; exit}")
      printf "%s=%s\n" "$path" "${code:-no-status}"
    done
    printf "endpoint_sslrequest=%s\n" "$(sslrequest timeout -k 1 4 nc -w 3 127.0.0.1 5432)"
    if [ -z "$1" ]; then
      echo gate_tcp=no-vip
      exit "$missing"
    fi
    if timeout -k 1 5 socat -u OPEN:/dev/null "$tls_target" >/dev/null 2>&1; then
      echo gate_tls_server=verified
    else
      echo gate_tls_server=failed
    fi
    if [ "$3" != wire-ran ]; then
      printf "fallback_gate_sslrequest=%s\n" "$(sslrequest timeout -k 1 5 socat STDIO,ignoreeof "$tls_target")"
    fi
    if nc --help 2>&1 | grep -q -- "-z"; then
      set -- -z -w 3 "$1" 5432
    elif nc --help 2>&1 | grep -q -- "-e PROG"; then
      set -- -w 3 "$1" 5432 -e /bin/true
    else
      echo gate_tcp=unsupported
      exit "$missing"
    fi
    if timeout -k 1 4 nc "$@" </dev/null >/dev/null 2>&1; then
      echo gate_tcp=connected
    else
      echo gate_tcp=failed
    fi
    stats after || missing=1
    exit "$missing"
  ' -- "$vip" "$uid.dbaas.internal")
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
    if [[ -n "$gate_pod" && -n "$vip" ]]; then
      status=0
      database_endpoint_wire "$NS" "${pod#pod/}" "$database_namespace" "$gate_pod" "$uid" "$vip" 5432 -- \
        timeout -k 1s 23s "${probe[@]}" wire || status=$?
      if [ "$status" -eq 0 ]; then
        timeout -k 1s 42s "${probe[@]}" wire-ran
        return $?
      fi
      [ "$status" -lt 128 ] || return "$status"
    else
      echo "wire_observation=incomplete reason=VIP or unique ready gate unavailable" >&2
    fi
  fi
  timeout -k 1s 42s "${probe[@]}" fallback
}

database_create() {
  local uid ip timeout=1800
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
    timeout=600
    database_endpoint_uid=$(database_manifest orders | kubectl -n "$NS" create -f - -o jsonpath='{.metadata.uid}')
    test -n "$database_endpoint_uid"
  else
    database_manifest orders | kubectl -n "$NS" apply -f -
  fi
  if ! wait_jsonpath "$timeout" Ready -n "$NS" get database orders -o jsonpath='{.status.phase}'; then
    database_endpoint_diagnostics orders || echo "Managed database endpoint diagnostics incomplete"
    return 1
  fi
  wait_condition 60 database orders Ready True -n "$NS"
  uid=$(database_uid orders)
  ip=$(kubectl -n "$NS" get database orders -o jsonpath='{.status.addresses[0].ip}')
  test -n "$ip"
  expect_equal orders-admin "$(kubectl -n "$NS" get database orders -o jsonpath='{.status.credentialsSecret}')" "credentials secret of the database"
  expect_equal dbadmin "$(database_secret_field orders-admin username)" "admin user"
  expect_equal "$ip" "$(database_secret_field orders-admin host)" "admin secret host"
  expect_equal app "$(database_secret_field orders-admin database)" "admin secret database"
  test -n "$(database_secret_field orders-admin password)"
  if [[ "$(database_secret_field orders-admin uri)" != *"postgresql://dbadmin:"* ]]; then
    echo "Unexpected admin URI format" >&2
    return 1
  fi
  expect_equal "" "$(kubectl -n "$NS" get pods -l "cnpg.io/cluster=db-$uid" -o name)" "engine pods in the project namespace"
  expect_equal "" "$(kubectl -n "$NS" get clusters.postgresql.cnpg.io -o name 2>/dev/null || true)" "engine clusters in the project namespace"
  expect_equal "" "$(kubectl -n "$NS" get secrets -o name | grep -F "$uid" || true)" "platform secrets in the project namespace"
  test -n "$(kubectl -n "$database_namespace" get pods -l "cnpg.io/cluster=db-$uid" -o name)"
  expect_equal 1 "$(kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=db-$uid,app.kubernetes.io/component=endpoint" -o name | wc -l)" "proxy pods"
  expect_equal "$ip" "$(kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=db-$uid,app.kubernetes.io/component=endpoint" -o jsonpath='{.items[0].status.podIP}')" "proxy pod address"
  wait_condition 60 database orders EngineReady True -n "$NS"
  wait_condition 60 database orders GateReady True -n "$NS"
  wait_condition 60 database orders EndpointReady True -n "$NS"
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} == 1 ]]; then
    database_endpoint_diagnostics orders
  fi
}

database_endpoint_delete_tenancy_fixture() {
  local resource=$1 name=$2 expected_uid=$3 uid options
  local -a kube=(timeout -k 1s 6s kubectl --request-timeout=5s)
  local -a get_uid=(get "$resource.bedrock.cloudyfolks.io" "$name" --ignore-not-found -o jsonpath='{.metadata.uid}')
  uid=$("${kube[@]}" "${get_uid[@]}") || return 1
  [[ -n "$uid" ]] || return 0
  if [[ "$uid" != "$expected_uid" ]]; then
    printf 'Refusing to delete unowned %s/%s\n' "$resource" "$name" >&2
    return 1
  fi
  options=$(jq -nc --arg uid "$expected_uid" \
    '{apiVersion:"v1",kind:"DeleteOptions",propagationPolicy:"Background",preconditions:{uid:$uid}}') || return 1
  if "${kube[@]}" delete --raw "/apis/bedrock.cloudyfolks.io/v1alpha1/$resource/$name" -f - <<<"$options" >/dev/null; then
    return 0
  fi
  # A concurrent deletion is safe only if a fresh GET confirms absence.
  uid=$("${kube[@]}" "${get_uid[@]}") || return 1
  [[ -z "$uid" ]]
}

database_endpoint_namespace_evidence() {
  local namespace=$1 object fields
  if object=$(timeout -k 1s 6s kubectl --request-timeout=5s get namespace "$namespace" --ignore-not-found -o json 2>/dev/null); then
    if [[ -z "$object" ]]; then
      printf 'namespace/%s get=absent\n' "$namespace"
    elif fields=$(jq -ce '{
      uid: .metadata.uid,
      ownerUIDs: [.metadata.ownerReferences[]?.uid],
      deletionTimestamp: .metadata.deletionTimestamp,
      conditions: [.status.conditions[]? | {type, status, reason}]
    }' <<<"$object" 2>/dev/null); then
      printf 'namespace/%s get=present %s\n' "$namespace" "$fields"
    else
      printf 'namespace/%s get=invalid-response\n' "$namespace"
    fi
  else
    printf 'namespace/%s get=error exit=%s\n' "$namespace" "$?"
  fi
}

database_endpoint_cleanup_kube() {
  timeout -k 1s 6s kubectl --request-timeout=5s "$@"
}

database_endpoint_create_fence() {
  local name=$1
  database_endpoint_cleanup_kube create -f - >/dev/null <<FENCE
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: $name
spec:
  failurePolicy: Fail
  matchConstraints:
    matchPolicy: Exact
    resourceRules:
      - {apiGroups: [bedrock.cloudyfolks.io], apiVersions: [v1alpha1], operations: [CREATE], resources: [databases], scope: Namespaced}
      - {apiGroups: [bedrock.cloudyfolks.io], apiVersions: [v1alpha1], operations: [CREATE], resources: [projects, networks], scope: Cluster}
  validations:
    - expression: >-
        request.resource.resource == 'databases'
          ? !(request.namespace in ['acme-web', 'acme-data'])
          : dyn(object).spec.tenantRef != 'acme' &&
            (request.resource.resource != 'networks' || object.metadata.name != 'acme')
      message: Managed database diagnostic teardown fence
      reason: Forbidden
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: $name
spec:
  policyName: $name
  validationActions: [Deny]
FENCE
}

database_endpoint_fence_denies() {
  local fence=$1 kind=$2 manifest denial
  local -a scope=()
  case "$kind" in
    database)
      scope=(-n "$3")
      manifest=$(database_manifest endpoint-fence-proof) || return 1 ;;
    project)
      manifest=$(project_manifest endpoint-fence-proof '[]' '{}') || return 1 ;;
    network)
      manifest='apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: Network
metadata:
  name: acme-endpoint-fence-proof
spec:
  tenantRef: acme
  cidrs: ["10.103.0.0/16"]' ;;
    *) return 1 ;;
  esac
  if denial=$(database_endpoint_cleanup_kube "${scope[@]}" create --dry-run=server -f - <<<"$manifest" 2>&1); then
    return 1
  fi
  [[ "$denial" == *"(Forbidden)"* &&
    "$denial" == *"ValidatingAdmissionPolicy '$fence' with binding '$fence' denied request: Managed database diagnostic teardown fence"* ]]
}

database_endpoint_fixture_list() {
  local path=$1 kind=$2
  database_endpoint_cleanup_kube get --raw "/apis/bedrock.cloudyfolks.io/v1alpha1/$path" |
    jq -ce --arg kind "$kind" '
      select(.apiVersion == "bedrock.cloudyfolks.io/v1alpha1" and .kind == $kind and
        (.metadata.resourceVersion | type == "string" and length > 0) and
        (.metadata.continue // "") == "" and (.metadata.remainingItemCount // 0) == 0 and
        (.items | type == "array") and all(.items[]; (.metadata.uid | type == "string" and length > 0)))
      | .items'
}

database_endpoint_network_uid() {
  database_endpoint_fixture_list networks NetworkList |
    jq -er --arg tenant "$TENANT" --arg uid "${endpoint_tenant_uid:-}" '
      map(select(.spec.tenantRef == $tenant or .metadata.name == $tenant or
        any(.metadata.ownerReferences[]?; .uid == $uid))) |
      select(length == 1) | .[0] |
      select(.metadata.name == $tenant and .spec.tenantRef == $tenant and .metadata.deletionTimestamp == null and
        any(.metadata.ownerReferences[]?; .uid == $uid and .name == $tenant and .kind == "Tenant" and
          .apiVersion == "bedrock.cloudyfolks.io/v1alpha1" and .controller == true)) |
      .metadata.uid'
}

database_endpoint_teardown() {
  local fence="bedrock-e2e-endpoint-teardown-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
  local uid options namespace current_network_uid
  if ! current_network_uid=$(database_endpoint_network_uid) || [[ "$current_network_uid" != "$endpoint_network_uid" ]]; then
    echo 'Could not verify the pinned diagnostic Network' >&2
    return 1
  fi
  # Requires an exclusive hosted runner with no earlier non-fixture writes still in flight.
  # Admission can deny new requests, but cannot stop an already admitted write.
  database_endpoint_create_fence "$fence" || return 1
  retry_until 60 database_endpoint_fence_denies "$fence" network || {
    echo 'Could not prove the Network CREATE fence for tenant/acme' >&2
    return 1
  }
  for namespace in "$NS" acme-data; do
    retry_until 60 database_endpoint_fence_denies "$fence" database "$namespace" || {
      printf 'Could not prove the Database CREATE fence in namespace/%s\n' "$namespace" >&2
      return 1
    }
  done
  uid=$(database_endpoint_cleanup_kube -n "$NS" get database orders --ignore-not-found -o jsonpath='{.metadata.uid}') || return 1
  if [[ -n "$uid" ]]; then
    if [[ "$uid" != "$database_endpoint_uid" ]]; then
      printf 'Refusing to delete unowned database/%s/orders\n' "$NS" >&2
      return 1
    fi
    options=$(jq -nc --arg uid "$database_endpoint_uid" \
      '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}') || return 1
    database_endpoint_cleanup_kube delete --raw "/apis/bedrock.cloudyfolks.io/v1alpha1/namespaces/$NS/databases/orders" -f - \
      <<<"$options" >/dev/null || return 1
  fi
  database_wait_retired orders "$database_endpoint_uid" || return 1
  for namespace in "$NS" acme-data; do
    if ! database_endpoint_fixture_list "namespaces/$namespace/databases" DatabaseList |
      jq -e 'length == 0' >/dev/null; then
      printf 'Could not verify that namespace/%s has no Databases\n' "$namespace" >&2
      return 1
    fi
  done
  database_endpoint_delete_tenancy_fixture projects "$PROJECT" "${endpoint_web_project_uid:-}" || return 1
  database_endpoint_delete_tenancy_fixture projects data "${endpoint_data_project_uid:-}" || return 1
  wait_gone 180 projects.bedrock.cloudyfolks.io "$PROJECT" --request-timeout=5s || return 1
  wait_gone 180 projects.bedrock.cloudyfolks.io data --request-timeout=5s || return 1
  wait_gone 600 namespace "$NS" --request-timeout=5s || return 1
  wait_gone 300 namespace acme-data --request-timeout=5s || return 1
  # The Project quota can deny the probe until the Tenant status catches up.
  retry_until 60 database_endpoint_fence_denies "$fence" project || {
    echo 'Could not prove the Project CREATE fence for tenant/acme' >&2
    return 1
  }
  if ! database_endpoint_fixture_list projects ProjectList |
    jq -e --arg tenant "$TENANT" --arg uid "$endpoint_tenant_uid" '
      all(.[]; .spec.tenantRef != $tenant and all(.metadata.ownerReferences[]?; .uid != $uid))' >/dev/null; then
    printf 'Could not verify that tenant/%s has no projects\n' "$TENANT" >&2
    return 1
  fi
  if ! current_network_uid=$(database_endpoint_network_uid) || [[ "$current_network_uid" != "$endpoint_network_uid" ]]; then
    echo 'The owned diagnostic Network changed before Tenant deletion' >&2
    return 1
  fi
  database_endpoint_delete_tenancy_fixture tenants "$TENANT" "${endpoint_tenant_uid:-}" || return 1
  wait_gone 180 tenants.bedrock.cloudyfolks.io "$TENANT" --request-timeout=5s
}

database_endpoint_fixture_identity() {
  local expected_uid=${E2E_ENDPOINT_KUBE_SYSTEM_UID:-} current_uid
  if [[ ${E2E_DATABASE_ENDPOINT_DIAGNOSTIC:-} != 1 || ${GITHUB_ACTIONS:-} != true ||
    ${RUNNER_ENVIRONMENT:-} != github-hosted || ${RUNNER_OS:-} != Linux ||
    ${GITHUB_EVENT_NAME:-} != workflow_dispatch || ${GITHUB_JOB:-} != e2e-tenant ||
    ! ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ || ! ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ ||
    ${KUBECONFIG:-} != /var/lib/k0s/pki/admin.conf || ${TENANT:-} != acme ||
    ${PROJECT:-} != web || ${NS:-} != acme-web ]]; then
    echo 'Refusing database endpoint diagnostic outside the GitHub-hosted fixture job' >&2
    return 1
  fi
  if [[ ! "$expected_uid" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] ||
    ! current_uid=$(database_endpoint_cleanup_kube get namespace kube-system -o jsonpath='{.metadata.uid}') ||
    [[ "$current_uid" != "$expected_uid" ]]; then
    echo 'Could not verify the kube-system UID from hosted init' >&2
    return 1
  fi
}

database_endpoint_cleanup() {
  database_endpoint_fixture_identity || return 1
  if [[ -z ${endpoint_tenant_uid:-} || -z ${endpoint_network_uid:-} ||
    -z ${endpoint_web_project_uid:-} || -z ${endpoint_data_project_uid:-} || -z ${database_endpoint_uid:-} ]]; then
    echo 'Missing diagnostic fixture UID receipt; leaving all fixtures for runner disposal' >&2
  elif database_endpoint_teardown; then
    return 0
  fi
  database_endpoint_namespace_evidence "$NS" >&2
  database_endpoint_namespace_evidence acme-data >&2
  return 1
}

database_probe_script() {
  cat <<SCRIPT
#!/bin/sh
printf '\000\000\000\010\004\322\026\057' | nc -w 8 $1 5432 | od -An -c | sed 's/^/DBPROBE-REPLY /' > /dev/console
echo DBPROBE-DONE > /dev/console
SCRIPT
}

database_probe_vm() {
  cat <<VM
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: $database_probe_vm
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
$(database_probe_script "$1" | sed 's/^/      /')
  running: true
VM
}

database_probe_reported() {
  [[ "$(guest_console_log "$database_probe_vm")" == *DBPROBE-DONE* ]]
}

database_probe_reply() {
  guest_console_log "$database_probe_vm" | tr -d '\r' | sed -n 's/.*DBPROBE-REPLY //p' | tr -d ' ' | tail -1
}

database_sslrequest() {
  local ip
  ip=$(kubectl -n "$NS" get database orders -o jsonpath='{.status.addresses[0].ip}')
  database_probe_vm "$ip" | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine "$database_probe_vm" -o jsonpath='{.status.phase}'
  retry_until 300 database_probe_reported || {
    guest_console_log "$database_probe_vm" >&2 || true
    return 1
  }
  expect_equal S "$(database_probe_reply)" "answer of the engine to an SSLRequest"
  kubectl -n "$NS" delete virtualmachine "$database_probe_vm"
  wait_gone 180 virtualmachine "$database_probe_vm" -n "$NS"
  wait_gone 180 datavolume "$database_probe_vm-root" -n "$NS"
}

database_access() {
  kubectl -n "$NS" apply -f - <<ACCESS
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseSchema
metadata:
  name: shop
spec:
  databaseRef: orders
---
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseUser
metadata:
  name: alice
spec:
  databaseRef: orders
  grants:
    - database: app
      level: readwrite
    - database: shop
      level: readonly
ACCESS
  wait_condition 300 databaseschema shop Ready True -n "$NS"
  wait_condition 300 databaseuser alice Ready True -n "$NS"
  expect_equal shop "$(kubectl -n "$NS" get databaseschema shop -o jsonpath='{.status.name}')" "schema name"
  expect_equal alice "$(kubectl -n "$NS" get databaseuser alice -o jsonpath='{.status.username}')" "user name"
  expect_equal alice "$(database_secret_field alice-db username)" "credentials of the user"
  test -n "$(database_secret_field alice-db password)"
  local roles
  roles=$(database_sql orders -c "select rolname from pg_roles where rolname in ('alice','shop_ro','shop_rw','shop_all','app_rw') order by 1" | tr '\n' ' ')
  expect_equal "alice app_rw shop_all shop_ro shop_rw " "$roles" "roles in the engine"
  expect_equal "shop" "$(database_sql orders -c "select datname from pg_database where datname = 'shop'")" "database of the schema"
  expect_equal 2 "$(database_sql orders -c "select count(*) from pg_auth_members m join pg_roles r on r.oid = m.member where r.rolname = 'alice'")" "group roles of the user"
}

database_backup_manifest() {
  local name=$1 source=${2:-orders} uid
  uid=$(database_uid "$source")
  test -n "$uid"
  cat <<BACKUP
apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata:
  name: $name
  namespace: $database_namespace
  labels:
    app.kubernetes.io/instance: db-$uid
spec:
  method: plugin
  cluster:
    name: db-$uid
  pluginConfiguration:
    name: barman-cloud.cloudnative-pg.io
BACKUP
}

database_restore_manifest() {
  cat <<RESTORE
  restore:
    sourceUID: $1
    targetTime: "$2"
RESTORE
}

database_postgres_wal_archived() {
  local name=$1 wal=$2 archived
  archived=$(database_sql "$name" -c "select last_archived_wal = '$wal'
    or (pg_stat_file('pg_wal/archive_status/$wal.done', true)).modification is not null
    from pg_stat_archiver") || return 1
  [ "$archived" = t ]
}

database_postgres_switch_and_wait() {
  local name=$1 wal LC_ALL=C
  # PostgreSQL 17 returns an end+1 LSN. Map its last byte, not a following
  # segment when the LSN lands exactly on a boundary.
  wal=$(database_sql "$name" -c "select pg_walfile_name(pg_switch_wal() - 1::numeric)") || return 1
  if ! [[ "$wal" =~ ^[0-9A-F]{24}$ ]]; then
    echo "Expected one uppercase 24-hex WAL filename for $name" >&2
    return 1
  fi
  retry_until 300 database_postgres_wal_archived "$name" "$wal" || {
    echo "WAL $wal did not archive for $name" >&2
    return 1
  }
  printf '%s\n' "$wal"
}

database_postgres_seed_backup() {
  local source=$1
  # A separate psql invocation commits each insert before switching WAL.
  database_sql "$source" -c "create table if not exists proof (v text); insert into proof values ('before')" >/dev/null || return 1
  database_postgres_switch_and_wait "$source"
}

database_backup_restore() {
  local uid target wal
  uid=$(database_uid orders)
  wal=$(database_postgres_seed_backup orders) || return 1
  database_backup_checkpoint postgres-base-wal-archived "{\"wal\":\"$wal\"}"
  database_backup_manifest e2e-first | kubectl apply -f -
  wait_jsonpath 900 completed -n "$database_namespace" get backups.postgresql.cnpg.io e2e-first -o jsonpath='{.status.phase}'
  wait_not_empty 600 get database orders -n "$NS" -o jsonpath='{.status.backup.lastAt}'
  database_sql orders -c "insert into proof values ('kept')" >/dev/null || return 1
  wal=$(database_postgres_switch_and_wait orders) || return 1
  database_backup_checkpoint postgres-pitr-kept-wal-archived "{\"wal\":\"$wal\"}"
  sleep 15
  target=$(database_sql orders -c "select to_char(now() at time zone 'utc', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')")
  sleep 5
  database_sql orders -c "insert into proof values ('after')" >/dev/null || return 1
  wal=$(database_postgres_switch_and_wait orders) || return 1
  database_backup_checkpoint postgres-pitr-after-wal-archived "{\"wal\":\"$wal\"}"
  database_wait_backup_size
  {
    database_manifest orders-restored "$(database_restore_manifest "$uid" "$target")"
  } | kubectl -n "$NS" apply -f -
  wait_jsonpath 1800 Ready -n "$NS" get database orders-restored -o jsonpath='{.status.phase}'
  expect_equal "before kept" "$(database_sql orders-restored -c "select v from proof order by v" | tr '\n' ' ' | sed 's/ $//')" "rows of the restored database"
  expect_equal "kept" "$(database_sql orders-restored -c "select v from proof where v = 'kept'")" "row before the target time"
  expect_equal "" "$(database_sql orders-restored -c "select v from proof where v = 'after'")" "row after the target time"
  expect_equal dbadmin "$(database_secret_field orders-restored-admin username)" "admin secret of the restored database"
  [ "$(database_secret_field orders-admin password)" != "$(database_secret_field orders-restored-admin password)" ]
}

database_wait_backup_size() {
  wait_not_empty 900 get database orders -n "$NS" -o jsonpath='{.status.backup.sizeBytes}'
}

database_isolation() {
  local resource
  for resource in pods pods/exec pods/log secrets services configmaps deployments.apps clusters.postgresql.cnpg.io objectstores.barmancloud.cnpg.io; do
    expect_equal no "$(as_user alice auth can-i get "$resource" -n "$database_namespace" || true)" "alice reading $resource of $database_namespace"
  done
  expect_equal no "$(as_user alice auth can-i create certificates.cert-manager.io -n "$NS" || true)" "alice making a certificate"
  expect_equal no "$(as_user alice auth can-i create clusterissuers.cert-manager.io || true)" "alice making an issuer"
  expect_equal no "$(as_user alice auth can-i create databaseversions.bedrock.cloudyfolks.io || true)" "alice writing the catalog"
  expect_equal yes "$(as_user alice auth can-i list databaseversions.bedrock.cloudyfolks.io || true)" "alice reading the catalog"
  expect_equal yes "$(as_user alice auth can-i create databases.bedrock.cloudyfolks.io -n "$NS" || true)" "alice making a database"
  expect_refused "Forbidden" as_user alice -n "$database_namespace" get pods
  expect_refused "forbidden" as_user alice apply -f - <<VERSION
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseClass
metadata:
  name: alice-class
spec:
  cpu: 500m
  memory: 1Gi
  minStorageGi: 1
  maxStorageGi: 2
VERSION
}

database_engine_objects() {
  local uid=$1 kind remaining deadline=$((SECONDS + 15))
  for kind in clusters.postgresql.cnpg.io scheduledbackups.postgresql.cnpg.io objectstores.barmancloud.cnpg.io deployments services secrets networkpolicies certificates.cert-manager.io persistentvolumeclaims pods configmaps; do
    remaining=$((deadline - SECONDS))
    [ "$remaining" -gt 0 ] || return 1
    timeout -k 1s "${remaining}s" kubectl -n "$database_namespace" get "$kind" \
      -l "app.kubernetes.io/instance=db-$uid" -o name --request-timeout=5s || return 1
  done
}

database_engine_gone() {
  local objects
  objects=$(database_engine_objects "$1" 2>/dev/null) || return 1
  [ -z "$objects" ]
}

database_wait_retired() {
  local name=$1 uid=$2
  wait_gone 900 database "$name" -n "$NS" --request-timeout=5s || return 1
  retry_until 300 database_engine_gone "$uid" || {
    database_engine_objects "$uid" >&2
    return 1
  }
  wait_empty 300 -n "$NS" get pods -l "app.kubernetes.io/instance=db-$uid" --request-timeout=5s
}

database_retire() {
  kubectl -n "$NS" delete database "$1"
  database_wait_retired "$1" "$2"
}

database_cleanup() {
  local first second
  first=$(database_uid orders)
  second=$(database_uid orders-restored)
  kubectl -n "$NS" delete databaseuser alice --wait=true
  kubectl -n "$NS" delete databaseschema shop --wait=true
  kubectl -n "$NS" delete database orders orders-restored
  database_wait_retired orders "$first"
  database_wait_retired orders-restored "$second"
  expect_equal "" "$(kubectl -n "$NS" get secrets,deployments,configmaps,securitygroups.bedrock.cloudyfolks.io -o name | grep -E 'orders|database-' || true)" "objects of the databases in the project namespace"
  kubectl -n "$database_namespace" get configmap "tombstone-$first"
  kubectl -n "$database_namespace" get configmap "tombstone-$second"
  database_tombstone_has_a_time "tombstone-$first"
}

database_tombstone_has_a_time() {
  test -n "$(kubectl -n "$database_namespace" get configmap "$1" -o jsonpath='{.metadata.annotations.bedrock\.cloudyfolks\.io/delete-after}')"
}

database_medium_class_manifest() {
  cat <<CLASS
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseClass
metadata:
  name: e2e-medium
spec:
  cpu: "1"
  memory: 2Gi
  minStorageGi: 1
  maxStorageGi: 100
  highAvailability: false
  enabled: true
CLASS
}

database_apply() {
  local name=$1 engine=$2 version=$3 backup=$4 storage=$5 extra=${6:-}
  kubectl -n "$NS" apply -f - <<DATABASE
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: Database
metadata:
  name: $name
spec:
  engine: $engine
  version: "$version"
  class: $database_class
  storageGi: $storage
  backup:
    enabled: $backup
${extra:+$extra}
DATABASE
}

database_address() {
  kubectl -n "$NS" get database "$1" -o jsonpath='{.status.addresses[0].ip}'
}

database_wait_ready() {
  wait_jsonpath "${2:-900}" Ready -n "$NS" get database "$1" -o jsonpath='{.status.phase}'
}

database_engine_pod() {
  kubectl -n bedrock-dbaas get pods -l "$2" -o jsonpath='{.items[?(@.status.phase=="Running")].metadata.name}' | cut -d' ' -f1
}

database_mysql_query() {
  local uid=$1 pod
  pod=$(database_engine_pod "$uid" "app.kubernetes.io/instance=db-$uid,mysql.percona.com/primary=true") || return 1
  database_mysql_exec "$pod"
}

database_mysql_exec() {
  local pod=$1
  kubectl -n bedrock-dbaas exec -i "$pod" -c mysql -- sh -c 'MYSQL_PWD="$(cat /etc/mysql/mysql-users-secret/root)" exec mysql --no-defaults --socket=/var/lib/mysql/mysql.sock -uroot --batch --raw --skip-column-names'
}

database_valkey_cli() {
  local uid=$1 pod
  shift
  pod=$(database_engine_pod "$uid" "app.kubernetes.io/instance=db-$uid,app.kubernetes.io/component=engine")
  kubectl -n bedrock-dbaas exec "$pod" -c valkey -- valkey-cli -e --no-auth-warning "$@"
}

database_extras_prepare() {
  database_medium_class_manifest | kubectl apply -f -
  kubectl patch addon percona-ps --type merge -p '{"spec":{"enabled":true}}'
  wait_condition 300 addon percona-ps Ready True
}

database_mysql_create() {
  local uid
  database_apply sqldb mysql 8.4 true 5
  database_wait_ready sqldb
  uid=$(database_uid sqldb)
  wait_not_empty 60 -n "$NS" get secret sqldb-admin -o jsonpath='{.data.password}'
  expect_equal "db-$uid" "$(kubectl -n bedrock-dbaas get perconaservermysql "db-$uid" -o jsonpath='{.metadata.name}')" "engine object name"
  wait_not_empty 60 -n "$NS" get database sqldb -o jsonpath='{.status.addresses[0].ip}'
  wait_empty 30 -n "$NS" get pods -l app.kubernetes.io/name=percona-server
}

database_valkey_create() {
  database_apply cachedb valkey 9.1 false 2
  database_wait_ready cachedb
  wait_not_empty 60 -n "$NS" get secret cachedb-admin -o jsonpath='{.data.password}'
  wait_not_empty 60 -n "$NS" get database cachedb -o jsonpath='{.status.addresses[0].ip}'
  wait_empty 30 -n "$NS" get pods -l app.kubernetes.io/component=engine
}

database_proof_script() {
  cat <<SCRIPT
#!/bin/sh
{
  echo "DBPROOF-MYSQL \$(nc -w 5 $1 3306 </dev/null | head -c 5 | od -An -tx1 | tr -d ' \n' | tail -c 2)"
  echo "DBPROOF-VALKEY \$(printf 'PING\r\n' | nc -w 5 $2 6379 | head -1 | cut -c1-7)"
  echo "DBPROOF-DONE"
} > /dev/console
SCRIPT
}

database_proof_vm() {
  cat <<VM
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: VirtualMachine
metadata:
  name: dbproof-vm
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
$(database_proof_script "$1" "$2" | sed 's/^/      /')
  running: true
VM
}

database_proof_reported() {
  [[ "$(guest_console_log dbproof-vm)" == *DBPROOF-DONE* ]]
}

database_proof_value() {
  guest_console_log dbproof-vm | tr -d '\r' | sed -n "s/.*DBPROOF-$1 //p" | sed 's/ *$//' | tail -1
}

database_vm_greetings() {
  database_proof_vm "$(database_address sqldb)" "$(database_address cachedb)" | kubectl -n "$NS" apply -f -
  wait_jsonpath 600 Running -n "$NS" get virtualmachine dbproof-vm -o jsonpath='{.status.phase}'
  retry_until 300 database_proof_reported
  expect_equal 0a "$(database_proof_value MYSQL)" "MySQL protocol byte"
  expect_equal -NOAUTH "$(database_proof_value VALKEY)" "Valkey reply to PING"
  kubectl -n "$NS" delete virtualmachine dbproof-vm
  wait_empty 180 -n "$NS" get pods -l vm.kubevirt.io/name=dbproof-vm
}

database_mysql_access() {
  local uid
  uid=$(database_uid sqldb)
  kubectl -n "$NS" apply -f - <<ACCESS
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseUser
metadata:
  name: sqluser
spec:
  databaseRef: sqldb
  grants:
    - database: app
      level: readwrite
---
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseSchema
metadata:
  name: reports
spec:
  databaseRef: sqldb
ACCESS
  wait_not_empty 300 -n "$NS" get secret sqluser-db -o jsonpath='{.data.password}'
  retry_until 300 database_mysql_has_user_and_schema "$uid"
}

database_mysql_has_user_and_schema() {
  [ "$(database_mysql_query "$1" <<<"SELECT count(*) FROM mysql.user WHERE user='sqluser';")" = 1 ] &&
    [ "$(database_mysql_query "$1" <<<"SELECT count(*) FROM information_schema.schemata WHERE schema_name='reports';")" = 1 ]
}

database_valkey_access() {
  local uid password
  uid=$(database_uid cachedb)
  kubectl -n "$NS" apply -f - <<ACCESS
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: DatabaseUser
metadata:
  name: cacheuser
spec:
  databaseRef: cachedb
  keyPrefix: "orders:"
  grants:
    - database: app
      level: readwrite
ACCESS
  wait_not_empty 300 -n "$NS" get secret cacheuser-db -o jsonpath='{.data.password}'
  password=$(database_secret_field cacheuser-db password)
  retry_until 120 database_valkey_user_set "$uid" "$password"
  expect_contains "$(database_valkey_cli "$uid" --user cacheuser --pass "$password" SET other:1 x 2>&1)" NOPERM "key outside the prefix"
  expect_contains "$(database_valkey_cli "$uid" --user cacheuser --pass "$password" SET orders:1 x)" OK "key inside the prefix"
}

database_valkey_user_set() {
  [ "$(database_valkey_cli "$1" --user cacheuser --pass "$2" SET orders:probe x)" = OK ]
}

database_mysql_backup_job() {
  local uid=$1 backup=$2 backup_uid=$3
  kubectl -n "$database_namespace" get jobs -o json |
    jq -ec --arg backup "$backup" --arg backup_uid "$backup_uid" --arg cluster "db-$uid" '
      [.items[] | select([.metadata.ownerReferences[]? | select(.controller == true)]
        | length == 1 and (.[0] | .uid == $backup_uid and .name == $backup
          and .kind == "PerconaServerMySQLBackup" and .apiVersion == "ps.percona.com/v1"))]
      | select(length == 1) | .[0]
      | select(.metadata.labels["bedrock.cloudyfolks.io/backup-of"] == $cluster
          and .spec.template.metadata.labels["bedrock.cloudyfolks.io/backup-of"] == $cluster)
      | select(.status.succeeded == 1
          and any(.status.conditions[]?; .type == "Complete" and .status == "True"))
      | {backup_uid: $backup_uid, job_name: .metadata.name, job_uid: .metadata.uid}
    ' || {
    echo "Expected one completed backup Job owned by $backup with backup-of=db-$uid on the Job and Pod template" >&2
    return 1
  }
}

database_mysql_backup_and_restore() {
  local uid backup backup_uid job_evidence restored restored_uid
  uid=$(database_uid sqldb)
  backup="db-$uid-e2e"
  database_mysql_query "$uid" <<<"CREATE TABLE app.proof (v int PRIMARY KEY); INSERT INTO app.proof VALUES (42);"
  backup_uid=$(kubectl -n "$database_namespace" apply -f - -o jsonpath='{.metadata.uid}' <<BACKUP
apiVersion: ps.percona.com/v1
kind: PerconaServerMySQLBackup
metadata:
  name: $backup
spec:
  clusterName: db-$uid
  storageName: rgw
BACKUP
  ) || return 1
  test -n "$backup_uid" || return 1
  wait_jsonpath 900 Succeeded -n "$database_namespace" get perconaservermysqlbackup "$backup" -o jsonpath='{.status.state}' || return 1
  job_evidence=$(database_mysql_backup_job "$uid" "$backup" "$backup_uid") || return 1
  database_backup_checkpoint mysql-backup-job-succeeded "$job_evidence"
  database_apply sqlrestore mysql 8.4 true 5 "  restore:
    sourceUID: $uid"
  database_wait_ready sqlrestore
  restored_uid=$(database_uid sqlrestore)
  restored=$(database_mysql_query "$restored_uid" <<<"SELECT v FROM app.proof;")
  expect_equal 42 "$restored" "row of the restored database"
  state_write database-source-uid "$uid"
}

database_mysql_restore_from_deleted() {
  local uid online_restored_uid restored_uid
  uid=$(state_read database-source-uid)
  online_restored_uid=$(database_uid sqlrestore)
  kubectl -n "$NS" delete database sqldb sqlrestore
  database_wait_retired sqldb "$uid"
  database_wait_retired sqlrestore "$online_restored_uid"
  database_apply sqlimport mysql 8.4 true 5 "  restore:
    sourceUID: $uid"
  database_wait_ready sqlimport
  restored_uid=$(database_uid sqlimport)
  expect_equal 42 "$(database_mysql_query "$restored_uid" <<<"SELECT v FROM app.proof;")" "row restored from a UID without a live database"
  database_retire sqlimport "$restored_uid"
}

database_mysql_resize() {
  local uid before
  database_apply sqlresize mysql 8.4 false 5
  database_wait_ready sqlresize
  uid=$(database_uid sqlresize)
  before=$(database_address sqlresize)
  kubectl -n "$NS" patch database sqlresize --type merge -p '{"spec":{"class":"e2e-medium","storageGi":8}}'
  wait_jsonpath 900 8 -n "$NS" get database sqlresize -o jsonpath='{.status.applied.storageGi}'
  retry_until 600 database_volume_is "$uid" 8Gi
  database_wait_ready sqlresize
  expect_equal "$before" "$(database_address sqlresize)" "proxy address after the resize"
  database_retire sqlresize "$uid"
}

database_volume_is() {
  [ "$(kubectl -n bedrock-dbaas get pvc -l "app.kubernetes.io/instance=db-$1" -o jsonpath='{.items[0].status.capacity.storage}')" = "$2" ]
}

database_postgres_upgrade() {
  local uid stamp
  database_apply pgupgrade postgresql 16 true 5
  database_wait_ready pgupgrade
  uid=$(database_uid pgupgrade)
  kubectl -n "$NS" patch database pgupgrade --type merge -p '{"spec":{"version":"17"}}'
  wait_jsonpath 1200 17 -n "$NS" get database pgupgrade -o jsonpath='{.status.applied.version}'
  database_wait_ready pgupgrade
  expect_contains "$(kubectl -n "$NS" get database pgupgrade -o jsonpath='{.status.image}')" "postgresql:17." "image after the upgrade"
  expect_contains "$(kubectl -n bedrock-dbaas get backups.postgresql.cnpg.io -o name)" "$uid" "backup before the upgrade"
  stamp=$(date -u +%Y%m%dT%H%M%SZ)
  kubectl -n "$NS" annotate database pgupgrade --overwrite "bedrock.cloudyfolks.io/restart=$stamp" bedrock.cloudyfolks.io/refresh-image=true
  wait_jsonpath 600 "$stamp" -n "$NS" get database pgupgrade -o jsonpath='{.status.applied.restartToken}'
  database_wait_ready pgupgrade
  database_retire pgupgrade "$uid"
}

database_valkey_suspend_resume_logs() {
  local uid address password logs
  uid=$(database_uid cachedb)
  address=$(database_address cachedb)
  password=$(database_secret_field cachedb-admin password)
  kubectl -n "$NS" patch database cachedb --type merge -p '{"spec":{"suspended":true}}'
  wait_jsonpath 300 Suspended -n "$NS" get database cachedb -o jsonpath='{.status.phase}'
  wait_jsonpath 120 0 -n bedrock-dbaas get deployment "db-$uid" -o jsonpath='{.spec.replicas}'
  kubectl -n "$NS" patch database cachedb --type merge -p '{"spec":{"suspended":false}}'
  database_wait_ready cachedb 600
  expect_equal "$address" "$(database_address cachedb)" "address after the resume"
  expect_equal "$password" "$(database_secret_field cachedb-admin password)" "admin secret after the resume"
  logs=$(curl -sf --cacert "$BEDROCK_CA" -m 30 -H "Authorization: Bearer $(cat "$TOKEN_DIR/admin")" "https://api.$HOST/apis/bedrock.cloudyfolks.io/v1alpha1/namespaces/$NS/databases/cachedb/logs?tail=20")
  expect_contains "$logs" "Ready to accept connections" "engine log through the proxy"
  kubectl -n "$NS" delete databaseuser cacheuser
  database_retire cachedb "$uid"
}

database_security_groups_gone() {
  local groups
  groups=$(kubectl -n "$NS" get securitygroups.bedrock.cloudyfolks.io -o name) || return 1
  [ -z "$(grep -F '/database-' <<<"$groups" || true)" ]
}

database_extras_cleanup() {
  local name uid
  kubectl -n "$NS" delete databaseuser sqluser cacheuser --ignore-not-found
  kubectl -n "$NS" delete databaseschema reports --ignore-not-found
  for name in sqldb sqlrestore sqlimport sqlresize cachedb pgupgrade; do
    uid=$(kubectl -n "$NS" get database "$name" --ignore-not-found -o jsonpath='{.metadata.uid}') || return 1
    if [ -n "$uid" ]; then
      database_retire "$name" "$uid"
    fi
  done
  retry_until 300 database_security_groups_gone || {
    echo "Could not verify absence of project database security groups after extras" >&2
    kubectl -n "$NS" get securitygroups.bedrock.cloudyfolks.io -o name >&2 || true
    return 1
  }
  kubectl delete databaseclass e2e-medium "$database_class" --ignore-not-found
}
