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
if [ "$legacy_services" = 1 ]; then
  owned_kinds+=(clusters.postgresql.cnpg.io objectstores.barmancloud.cnpg.io)
fi

owned_objects_gone() {
  local joined
  joined=$(IFS=,; echo "${owned_kinds[*]}")
  list_empty get "$joined" -A -l "bedrock.cloudyfolks.io/project=$PROJECT"
}

project_is_suspended() {
  test "$(kubectl get namespace "$NS" -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/suspended}')" = true
}

# The deletion below then also shows that the controllers, the garbage
# collector and the end of the namespace pass the policy of a suspended project.
suspend_project() {
  bucket_manifest suspended | as_user alice -n "$NS" create --dry-run=server -f -
  kubectl patch project.iam.cloudyfolks.io "$PROJECT" --type merge -p '{"spec":{"suspended":true}}'
  retry_until 60 project_is_suspended
  bucket_manifest suspended | expect_refused "the project is suspended" as_user alice -n "$NS" create --dry-run=server -f -
  as_user alice -n "$NS" get buckets.storage.cloudyfolks.io
}

cascade_project() {
  kubectl delete project data
  wait_gone 300 namespace acme-data
  suspend_project
  kubectl delete project "$PROJECT"
  wait_gone 600 namespace "$NS"
  retry_until 300 owned_objects_gone || {
    kubectl get "$(IFS=,; echo "${owned_kinds[*]}")" -A -l "bedrock.cloudyfolks.io/project=$PROJECT" >&2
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
