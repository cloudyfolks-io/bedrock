build_push_secret=build-push
build_git_secret=build-git

build_manifest() {
  local name=$1 type=$2 push=$3 size=${4:-} subnet=${5-default}
  cat <<BUILD
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: Build
metadata:
  name: $name
spec:
  type: $type
${size:+  size: $size}
  source:
    git:
      url: https://git.example.test/acme/shop.git
      revision: 0123456789abcdef0123456789abcdef01234567
      secretRef: $build_git_secret
  output:
    image: registry.example.test/acme/shop:$name
    pushSecretRef: $push
BUILD
  if [ -n "$subnet" ]; then
    cat <<BUILD
  network:
    subnetRef: $subnet
BUILD
  fi
}

build_kata_ready() {
  [ "$(kubectl get addon kata -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" = True ]
}

build_dns_setting() {
  kubectl patch setting network.dns-servers --type merge -p "{\"spec\":{\"value\":\"$1\"}}"
}

build_enabled_setting() {
  kubectl patch setting build.enabled --type merge -p "{\"spec\":{\"value\":\"$1\"}}"
}

build_prepare_secrets() {
  build_enabled_setting true
  build_dns_setting 198.51.100.53
  kubectl -n "$NS" create secret docker-registry "$build_push_secret" --docker-server=registry.example.test --docker-username=robot --docker-password=pushword --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n "$NS" create secret generic "$build_git_secret" --from-literal=username=robot --from-literal=token=build-e2e-token --dry-run=client -o yaml | kubectl apply -f -
}

build_roles() {
  expect_equal yes "$(as_user carol -n "$NS" auth can-i get builds)" "viewer reads builds"
  expect_equal yes "$(as_user carol -n "$NS" auth can-i get builds --subresource=logs)" "viewer reads build logs"
  expect_equal no "$(as_user carol -n "$NS" auth can-i create builds || true)" "viewer creates builds"
  expect_equal yes "$(as_user dana -n "$NS" auth can-i create builds)" "owner creates builds"
  expect_equal yes "$(as_user dana -n "$NS" auth can-i get builds --subresource=logs)" "owner reads build logs"
  expect_equal no "$(as_user erin -n "$NS" auth can-i get builds --subresource=logs || true)" "stranger reads build logs"
}

build_missing_secret() {
  build_prepare_secrets
  build_manifest no-secret dockerfile absent-push | kubectl -n "$NS" apply -f -
  wait_reason 120 build no-secret Ready SecretNotFound -n "$NS"
  expect_equal Pending "$(kubectl -n "$NS" get build no-secret -o jsonpath='{.status.phase}')" "phase of a build with no push secret"
  expect_equal "" "$(kubectl -n "$NS" get job no-secret -o name 2>/dev/null || true)" "no job for a build with no push secret"
  kubectl -n "$NS" create secret generic build-wrong-type --from-literal=a=b --dry-run=client -o yaml | kubectl apply -f -
  build_manifest wrong-type dockerfile build-wrong-type | kubectl -n "$NS" apply -f -
  wait_reason 120 build wrong-type Ready SecretTypeInvalid -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get job wrong-type -o name 2>/dev/null || true)" "no job for a push secret of the wrong type"
}

build_kata_gate() {
  if build_kata_ready; then
    echo "the kata addon is ready: skipping the gate check"
    return 0
  fi
  build_manifest gated dockerfile "$build_push_secret" | kubectl -n "$NS" apply -f -
  wait_reason 120 build gated Ready KataUnavailable -n "$NS"
  expect_equal Pending "$(kubectl -n "$NS" get build gated -o jsonpath='{.status.phase}')" "phase of a gated build"
  expect_equal "" "$(kubectl -n "$NS" get job gated -o name 2>/dev/null || true)" "no job without kata"
  build_manifest gated-pack buildpacks "$build_push_secret" | kubectl -n "$NS" apply -f -
  wait_reason 120 build gated-pack Ready KataUnavailable -n "$NS"
  expect_equal "" "$(kubectl -n "$NS" get job gated-pack -o name 2>/dev/null || true)" "no job without kata for buildpacks"
}

build_managed_egress() {
  local transit selector metadata provider tenant_management
  transit=$(shared_egress_transit)
  if [ -z "$transit" ]; then
    echo "shared egress needs BGP and a separate transit provider network: skipping the managed Build check"
    return 0
  fi
  build_manifest managed-egress dockerfile "$build_push_secret" "" "" | kubectl -n "$NS" apply -f -
  if ! build_kata_ready; then
    wait_reason 180 build managed-egress Ready KataUnavailable -n "$NS"
    echo "the managed subnet resolved but Kata is unavailable: skipping the Build pod check"
    return 0
  fi
  selector=bedrock.cloudyfolks.io/kind=Build,bedrock.cloudyfolks.io/name=managed-egress
  wait_not_empty 600 -n "$NS" get pods -l "$selector" -o jsonpath='{.items[0].metadata.name}'
  metadata=$(kubectl -n "$NS" get pods -l "$selector" -o json | jq -e '.items[0].metadata')
  tenant_management=$(kubectl get setting network.tenant-management.enabled -o jsonpath='{.spec.value}')
  if [ "$tenant_management" = true ]; then
    provider=vpc.kube-system.fabric.cloudyfolks.io
    expect_equal workload "$(jq -r '.labels["network.cloudyfolks.com/class"]' <<<"$metadata")" "Build network class"
    expect_equal kube-system/vpc "$(jq -r '.annotations["k8s.v1.cni.cncf.io/networks"]' <<<"$metadata")" "Build net1 attachment"
    expect_equal tenant-workload "$(jq -r '.annotations["fabric.cloudyfolks.io/logical_switch"]' <<<"$metadata")" "Build eth0 subnet"
    expect_equal true "$(jq -r '.annotations["fabric.cloudyfolks.io/port_security"]' <<<"$metadata")" "Build eth0 port security"
  else
    provider=egress-managed.kube-system.fabric.cloudyfolks.io
    expect_equal kube-system/egress-managed "$(jq -r '.annotations["v1.multus-cni.io/default-network"]' <<<"$metadata")" "Build default attachment"
  fi
  expect_equal bedrock-egress-managed "$(jq -r --arg key "$provider/logical_switch" '.annotations[$key]' <<<"$metadata")" "managed subnet of the Build pod"
  expect_equal true "$(jq -r --arg key "$provider/port_security" '.annotations[$key]' <<<"$metadata")" "managed Build port security"
  expect_equal false "$(jq -r --arg key "$provider/security_groups" '.annotations | has($key)' <<<"$metadata")" "managed Build security groups"
}

build_logs_url() {
  echo "https://api.$HOST/apis/compute.cloudyfolks.io/v1alpha1/namespaces/$NS/builds/$1/logs"
}

build_logs_through_proxy() {
  curl -s --cacert "$BEDROCK_CA" -m 30 -H "Authorization: Bearer $(cat "$TOKEN_DIR/dana")" "$(build_logs_url "$1")"
}

build_logs_contain() {
  [[ "$(build_logs_through_proxy "$1")" == *"$2"* ]]
}

build_logs_scheduling_failure() {
  local pod uid
  local -a kube=(kubectl --request-timeout=5s -n "$NS")
  pod=$("${kube[@]}" get pods -l "$1" -o json | jq -c '
    first(.items[] | select(any(.metadata.ownerReferences[]?;
      .controller and .kind == "Job" and .name == "logs-probe"))) // null') || return 1
  if [[ "$pod" == null ]]; then
    echo "No Pod owned by Job/logs-probe found"
    return
  fi
  jq -c '{pod: .metadata.name, PodScheduled: (first(.status.conditions[]? |
    select(.type == "PodScheduled") | {status, reason, message: (.message // "" | .[:768])}) // null)}' <<<"$pod"
  uid=$(jq -er '.metadata.uid' <<<"$pod") || return 1
  "${kube[@]}" get events --field-selector "involvedObject.kind=Pod,involvedObject.uid=$uid,reason=FailedScheduling" -o json |
    jq -cr '.items | if length == 0 then "No FailedScheduling events for logs-probe Pod"
      else sort_by(.series.lastObservedTime // .lastTimestamp // .eventTime // .metadata.creationTimestamp) |
        reverse | .[:5][] | {reason, message: (.message // "" | .[:768])} end'
}

build_logs() {
  if build_kata_ready; then
    local selector=bedrock.cloudyfolks.io/kind=Build,bedrock.cloudyfolks.io/name=logs-probe
    # The hosted runner shares CPU with the platform and vm1; the probe only needs git-clone.
    build_manifest logs-probe dockerfile "$build_push_secret" s | kubectl -n "$NS" apply -f -
    if ! retry_until 120 jsonpath_equals True --request-timeout=5s -n "$NS" get pods -l "$selector" \
      -o jsonpath='{.items[0].status.conditions[?(@.type=="PodScheduled")].status}'; then
      echo "logs-probe Pod in $NS did not reach PodScheduled=True" >&2
      build_logs_scheduling_failure "$selector" >&2 || true
      return 1
    fi
    retry_until 900 build_logs_contain logs-probe "==> git-clone <=="
    return
  fi
  retry_until 60 build_logs_contain gated "the build has no pod yet"
}

build_immutable() {
  expect_refused "a build is immutable" kubectl -n "$NS" patch build no-secret --type merge -p '{"spec":{"source":{"git":{"revision":"main"}}}}'
}

build_cleanup() {
  kubectl -n "$NS" delete build --all
  wait_empty 120 -n "$NS" get builds.compute.cloudyfolks.io
  wait_empty 120 -n "$NS" get jobs,configmaps,pods -l bedrock.cloudyfolks.io/kind=Build
  expect_equal "" "$(kubectl -n "$NS" get secrets -l bedrock.cloudyfolks.io/kind=Build -o name)" "no secret made for a build"
  kubectl -n "$NS" get secret "$build_push_secret" "$build_git_secret" build-wrong-type
  kubectl -n "$NS" delete secret "$build_push_secret" "$build_git_secret" build-wrong-type
  build_dns_setting ""
  build_enabled_setting ""
}
