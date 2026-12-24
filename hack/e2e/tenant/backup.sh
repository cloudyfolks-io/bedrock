backup_target_url='s3://seaweedfs.backup-e2e.svc:8333/bedrock-backups?insecure=true'

s3_listing() {
  kubectl -n "$S3_NS" run "s3ls-$RANDOM" --rm -i --restart=Never --image=docker.io/amazon/aws-cli:2.37.10 --image-pull-policy=IfNotPresent \
    --env=AWS_ACCESS_KEY_ID=e2e-access-key --env=AWS_SECRET_ACCESS_KEY=e2e-secret-key --env=AWS_DEFAULT_REGION=us-east-1 --env=AWS_EC2_METADATA_DISABLED=true -- \
    --endpoint-url http://seaweedfs.backup-e2e.svc:8333 s3 ls "s3://bedrock-backups/backups/"
}

listing_has() {
  local listing
  listing=$(s3_listing)
  grep -q "$1/" <<<"$listing"
}

listing_lacks() {
  local listing
  listing=$(s3_listing)
  ! grep -q "$1/" <<<"$listing"
}

# The suite points backup.target, and so the Velero location velero/default,
# at its own SeaweedFS fixture. backup_target saves the settings it replaces
# and backup_target_restore, run by the EXIT trap, puts them back and removes
# the fixture, so the cluster is never left with a location of a bucket that
# is gone.
backup_saved_settings() {
  echo "$workdir/backup-settings"
}

backup_target_save() {
  local saved key
  saved=$(backup_saved_settings)
  [ -e "$saved" ] && return 0
  : >"$saved.tmp"
  for key in backup.target backup.credentials-secret; do
    printf '%s\t%s\n' "$key" "$(kubectl get setting "$key" -o jsonpath='{.spec.value}')" >>"$saved.tmp"
  done
  if kubectl -n bedrock-system get secret backup-e2e >/dev/null 2>&1; then
    printf 'secret\tkeep\n' >>"$saved.tmp"
  fi
  mv "$saved.tmp" "$saved"
}

backup_target_restore() {
  local saved key value status=0 keep_secret=
  saved=$(backup_saved_settings)
  [ -e "$saved" ] || return 0
  while IFS=$'\t' read -r key value; do
    case "$key" in
      secret) keep_secret=1 ;;
      *) kubectl patch setting "$key" --type merge -p "$(jq -cn --arg v "$value" '{spec: {value: $v}}')" || status=1 ;;
    esac
  done <"$saved"
  if [ -z "$keep_secret" ]; then
    kubectl -n bedrock-system delete secret backup-e2e --ignore-not-found || status=1
  fi
  kubectl delete namespace "$S3_NS" --ignore-not-found --wait=false || status=1
  [ "$status" = 0 ] && rm -f "$saved"
  return "$status"
}

backup_target() {
  backup_target_save
  kubectl apply -f test/e2e/tenant/fixtures/seaweedfs.yaml -f test/e2e/tenant/fixtures/bucket-job.yaml
  kubectl -n "$S3_NS" rollout status deployment/seaweedfs --timeout=300s
  kubectl -n "$S3_NS" wait --for=condition=complete job/make-bucket --timeout=300s
  kubectl -n bedrock-system create secret generic backup-e2e --dry-run=client -o yaml \
    --from-literal=access-key-id=e2e-access-key --from-literal=secret-access-key=e2e-secret-key --from-literal=repository-password=e2e-repo-password | kubectl apply -f -
  kubectl patch setting backup.credentials-secret --type merge -p '{"spec":{"value":"backup-e2e"}}'
  kubectl patch setting backup.target --type merge -p "{\"spec\":{\"value\":\"$backup_target_url\"}}"
  wait_jsonpath 300 Available -n velero get backupstoragelocation default -o jsonpath='{.status.phase}'
  kubectl -n velero rollout status deployment/velero --timeout=300s
  kubectl -n velero rollout status daemonset/node-agent --timeout=300s
  kubectl get volumesnapshotclass velero-block
  wait_condition 60 setting backup.target Ready True
}

backup_once() {
  local id
  kubectl -n "$NS" apply -f - <<BACKUP
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineBackup
metadata:
  name: once
spec:
  vmRef: vm1
  target: default
BACKUP
  wait_jsonpath 900 Completed -n "$NS" get virtualmachinebackups.storage.cloudyfolks.io once -o jsonpath='{.status.phase}'
  id=$(kubectl -n "$NS" get virtualmachinebackups.storage.cloudyfolks.io once -o jsonpath='{.status.backups[0].id}')
  test -n "$id"
  expect_equal 1 "$(kubectl -n "$NS" get virtualmachinebackups.storage.cloudyfolks.io once -o json | jq '.status.backups | length')" "backup entries"
  wait_not_empty 60 -n "$NS" get virtualmachinebackups.storage.cloudyfolks.io once -o jsonpath='{.status.lastBackup}'
  expect_equal Completed "$(kubectl -n velero get backups.velero.io "$id" -o jsonpath='{.status.phase}')" "velero backup phase"
  expect_equal vm1 "$(kubectl -n "$NS" get virtualmachine vm1 -o jsonpath='{.metadata.labels.bedrock\.cloudyfolks\.io/backup-vm}')" "backup label on the VM"
  retry_until 120 listing_has "$id"
  sleep 60
  expect_equal 1 "$(kubectl -n velero get backups.velero.io -l bedrock.cloudyfolks.io/name=once -o name | wc -l)" "velero backups of once"
  echo "$id" >"${E2E_DATA_DIR:-$workdir}/backup-id"
}

restore_hold_count() {
  kubectl -n "$NS" get virtualmachines.compute.cloudyfolks.io,volumes.storage.cloudyfolks.io -o json |
    jq '[.items[] | select(.metadata.annotations["bedrock.cloudyfolks.io/restore-hold"] != null)] | length'
}

backup_restore_replace() {
  local id before after
  id=$(cat "${E2E_DATA_DIR:-$workdir}/backup-id")
  before=$(kubectl -n "$NS" get datavolume vm1-root -o jsonpath='{.metadata.uid}')
  kubectl -n "$NS" apply -f - <<RESTORE
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineRestore
metadata:
  name: again
spec:
  backupRef: once
  backupID: $id
  replace: true
RESTORE
  wait_jsonpath 1200 Completed -n "$NS" get virtualmachinerestore.storage.cloudyfolks.io again -o jsonpath='{.status.phase}'
  wait_jsonpath 600 Running -n "$NS" get virtualmachine vm1 -o jsonpath='{.status.phase}'
  after=$(kubectl -n "$NS" get datavolume vm1-root -o jsonpath='{.metadata.uid}')
  test "$before" != "$after"
  expect_equal 0 "$(restore_hold_count)" "restore holds"
  expect_equal Completed "$(kubectl -n velero get restores.velero.io -l bedrock.cloudyfolks.io/name=again -o jsonpath='{.items[0].status.phase}')" "velero restore phase"
  kubectl -n "$NS" apply -f - <<REFUSED
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineRestore
metadata:
  name: missing
spec:
  backupRef: once
  backupID: not-a-backup
  replace: true
REFUSED
  wait_reason 120 virtualmachinerestore.storage.cloudyfolks.io missing Ready BackupNotFound -n "$NS"
}

backup_restore_deleted() {
  local id spec restore
  spec=$(kubectl -n "$NS" get virtualmachines.compute.cloudyfolks.io vm1 -o json | jq -cS .spec)
  test -n "$spec"
  kubectl -n "$NS" delete virtualmachines.compute.cloudyfolks.io vm1
  wait_gone 300 -n "$NS" virtualmachines.compute.cloudyfolks.io vm1
  id=$(kubectl -n "$NS" get virtualmachinebackups.storage.cloudyfolks.io once -o jsonpath='{.status.backups[0].id}')
  test -n "$id"
  kubectl -n "$NS" apply -f - <<RESTORE
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineRestore
metadata:
  name: recover
spec:
  backupRef: once
  backupID: $id
  targetName: vm1
RESTORE
  wait_jsonpath 1200 Completed -n "$NS" get virtualmachinerestore.storage.cloudyfolks.io recover -o jsonpath='{.status.phase}'
  kubectl -n "$NS" get virtualmachines.compute.cloudyfolks.io vm1
  wait_jsonpath 600 Running -n "$NS" get virtualmachines.compute.cloudyfolks.io vm1 -o jsonpath='{.status.phase}'
  expect_equal "$spec" "$(kubectl -n "$NS" get virtualmachines.compute.cloudyfolks.io vm1 -o json | jq -cS .spec)" "spec of vm1"
  restore=$(kubectl -n velero get restores.velero.io -l bedrock.cloudyfolks.io/name=recover -o jsonpath='{.items[0].metadata.name}')
  test -n "$restore"
  expect_equal Completed "$(kubectl -n velero get restores.velero.io "$restore" -o jsonpath='{.status.phase}')" "velero restore phase"
  expect_equal "$restore" "$(kubectl -n "$NS" get pvc vm1-root -o jsonpath='{.metadata.labels.velero\.io/restore-name}')" "restore name on the root claim"
  expect_equal "" "$(kubectl -n "$NS" get virtualmachines.compute.cloudyfolks.io vm1 -o jsonpath='{.metadata.annotations.bedrock\.cloudyfolks\.io/restore-hold}')" "restore hold on vm1"
  expect_equal 0 "$(restore_hold_count)" "restore holds"
}

backup_dump() {
  echo "--- velero"
  kubectl -n velero get pods,backups,restores,schedules,backupstoragelocations -o wide || true
  kubectl -n velero logs deploy/velero --tail=300 || true
  kubectl -n velero logs daemonset/node-agent --tail=100 --all-containers || true
  echo "--- seaweedfs"
  kubectl -n "$S3_NS" get pods,jobs -o wide || true
  kubectl -n "$S3_NS" logs deploy/seaweedfs --tail=200 || true
  kubectl -n "$S3_NS" logs job/make-bucket --tail=50 || true
}
