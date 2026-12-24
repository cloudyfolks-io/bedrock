owned_kinds=(
  virtualmachines.kubevirt.io
  deployments.apps
  horizontalpodautoscalers.autoscaling
  jobs.batch
  datavolumes.cdi.kubevirt.io
  persistentvolumeclaims
  volumesnapshots.snapshot.storage.k8s.io
  subnets.fabric.cloudyfolks.io
  ovn-eips.fabric.cloudyfolks.io
  ovn-fips.fabric.cloudyfolks.io
  router-lb-rules.fabric.cloudyfolks.io
  dns-zones.fabric.cloudyfolks.io
  security-groups.fabric.cloudyfolks.io
  backups.velero.io
  schedules.velero.io
  restores.velero.io
  cephobjectstoreaccounts.ceph.rook.io
  cephobjectstoreusers.ceph.rook.io
  kubernetesclusters.compute.cloudyfolks.io
  clusters.k0smotron.io
  jointokenrequests.k0smotron.io
  certificates.cert-manager.io
)

# owned_kinds_list: the kinds with commas. The addon clusters brings those of
# k0smotron, and a list that names an unknown kind fails.
owned_kinds_list() {
  local kind kinds=()
  for kind in "${owned_kinds[@]}"; do
    [[ $kind == *.k0smotron.io ]] && ! kubectl get crd clusters.k0smotron.io >/dev/null 2>&1 && continue
    kinds+=("$kind")
  done
  (IFS=,; echo "${kinds[*]}")
}

owned_objects_gone() {
  list_empty get "$(owned_kinds_list)" -A -l "bedrock.cloudyfolks.io/project=$PROJECT"
}

project_is_suspended() {
  test "$(kubectl get namespace "$NS" -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/suspended}')" = true
}

set_suspended() {
  kubectl patch project.iam.cloudyfolks.io "$PROJECT" --type merge -p "{\"spec\":{\"suspended\":$1}}"
}

suspend_get_object() {
  s3_aws writer s3api get-object --bucket "$NS-data" --key hello.txt /dev/stdout
}

# cascade_fixture: the bucket and the keys that the cascade deletes, besides vm1
# of the fixture. Both may be there from the steps of the object storage.
cascade_fixture() {
  wait_jsonpath 600 Ready -n rook-ceph get cephobjectstore bedrock-rgw -o jsonpath='{.status.phase}'
  record_namespace objectstorage-e2e
  kubectl create namespace objectstorage-e2e --dry-run=client -o yaml | kubectl apply -f -
  object_user writer readWrite '[data]'
  object_bucket "$NS" data $'  versioning: true'
  bucket_ready "$NS" data
  retry_until 120 s3_put writer "s3://$NS-data/hello.txt"
}

# vm1, the bucket data and the keys of writer exist from the steps before. The
# Container is the one workload that this step adds. The deletion below then
# also shows that the controllers, the garbage collector and the end of the
# namespace pass the policy of a suspended project.
suspend_project() {
  local address disk
  container_manifest suspended "" | kubectl -n "$NS" apply -f -
  wait_jsonpath 300 Running -n "$NS" get container suspended -o jsonpath='{.status.phase}'
  kubectl -n "$NS" apply -f - <<ELASTICIP
apiVersion: network.cloudyfolks.io/v1alpha1
kind: ElasticIP
metadata:
  name: suspended
spec:
  providerNetwork: public
  target:
    kind: VirtualMachine
    name: vm1
ELASTICIP
  wait_reason 180 elasticip suspended Ready Attached -n "$NS"
  address=$(elastic_ip_address suspended)
  wait_jsonpath 600 Running -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
  disk=$(kubectl -n "$NS" get pvc vm1-root -o jsonpath='{.metadata.uid}')
  retry_until 120 suspend_get_object
  bucket_manifest suspended | as_user alice -n "$NS" create --dry-run=server -f -

  set_suspended true
  retry_until 60 project_is_suspended
  bucket_manifest suspended | expect_refused "the project is suspended" as_user alice -n "$NS" create --dry-run=server -f -
  as_user alice -n "$NS" get buckets.storage.cloudyfolks.io
  wait_gone 600 -n "$NS" virtualmachineinstances.kubevirt.io vm1
  wait_jsonpath 120 Stopped -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
  wait_reason 60 virtualmachine vm1 Ready ProjectSuspended -n "$NS"
  expect_equal true "$(kubectl -n "$NS" get virtualmachine vm1 -o jsonpath='{.spec.running}')" "spec.running of a suspended vm1"
  wait_jsonpath 120 0 -n "$NS" get deployment suspended -o jsonpath='{.spec.replicas}'
  wait_empty 180 -n "$NS" get pods -l bedrock.cloudyfolks.io/kind=Container,bedrock.cloudyfolks.io/name=suspended
  retry_until 180 objectstorage_scope_blocked writer
  S3_DEBUG=1 expect_refused AccessDenied suspend_get_object
  S3_DEBUG=1 expect_refused AccessDenied s3_put writer "s3://$NS-data/suspended.txt"
  expect_equal "$address" "$(elastic_ip_address suspended)" "elastic IP of a suspended project"

  set_suspended false
  wait_jsonpath 600 Running -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
  wait_jsonpath 300 Running -n "$NS" get container suspended -o jsonpath='{.status.phase}'
  expect_equal "$disk" "$(kubectl -n "$NS" get pvc vm1-root -o jsonpath='{.metadata.uid}')" "root disk of vm1 after a resume"
  retry_until 180 suspend_get_object
  expect_equal "$address" "$(elastic_ip_address suspended)" "elastic IP after a resume"

  set_suspended true
  retry_until 60 project_is_suspended
}

cascade_project() {
  kubectl delete project data
  wait_gone 300 namespace acme-data
  suspend_project
  kubectl delete project "$PROJECT"
  wait_gone 600 namespace "$NS"
  retry_until 300 owned_objects_gone || {
    kubectl get "$(owned_kinds_list)" -A -l "bedrock.cloudyfolks.io/project=$PROJECT" >&2
    return 1
  }
  wait_empty 120 get subnets.fabric.cloudyfolks.io -l "bedrock.cloudyfolks.io/project=$PROJECT"
}

cascade_tenant() {
  kubectl delete tenant "$TENANT"
  wait_gone 300 network "$TENANT"
  wait_gone 300 clusterrole "tenant:$TENANT:owner"
  wait_gone 300 clusterrolebinding "tenant:$TENANT:owner"
  wait_gone 300 vpcs.fabric.cloudyfolks.io "$TENANT"
}
