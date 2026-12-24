#!/usr/bin/env bash
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/e2e/lib.sh"

admin_password_file=${ADMIN_PASSWORD_FILE:-/var/lib/bedrock/e2e-admin-password}
bin=${BEDROCK_BIN:-bin/bedrock}
test_bin=${E2E_TEST:-dist/e2e-tenant.test}
cache=${E2E_TENANT_CACHE:-dist/cache/e2e-tenant}
steps_dir=$(dirname "${BASH_SOURCE[0]}")/e2e/tenant
export KUBECONFIG=/var/lib/k0s/pki/admin.conf

# This case reuses prepared fixtures. Do not pin hosts, install binaries, issue
# tokens, or run the generic dumps/cleanup against the fixture cluster.
if [[ ${E2E_ONLY:-} == database_backup_egress ]]; then
  exec python3 "$steps_dir/database-backup-egress-run.py" --run
fi

legacy_steps=()
case "${E2E_ONLY:-${E2E_FROM:-}}" in
  database_*) legacy_services=1 ;;
  *) legacy_services=${E2E_LEGACY_SERVICES:-0} ;;
esac
if [ "$legacy_services" = 1 ]; then
  source "$steps_dir/database-backup-evidence.sh"
  source "$steps_dir/database.sh"
  source "$steps_dir/database-import.sh"
  legacy_steps=(
    database_prepare
    database_import_frontend
    database_create
    database_sslrequest
    database_access
    database_backup_restore
    database_isolation
    database_cleanup
    database_extras_prepare
    database_mysql_create
    database_valkey_create
    database_vm_greetings
    database_mysql_access
    database_valkey_access
    database_valkey_suspend_resume_logs
    database_mysql_backup_and_restore
    database_mysql_restore_from_deleted
    database_mysql_resize
    database_postgres_upgrade
    database_extras_cleanup
  )
fi

workdir=$(mktemp -d)
export BEDROCK_CA=$workdir/platform-ca.crt
export TOKEN_DIR=$workdir/tokens
export TENANT=acme
export PROJECT=web
export NS=acme-web
export S3_NS=backup-e2e

dump_cluster() {
  echo "--- bedrock kinds"
  local group
  for group in platform iam compute network storage database registry; do
    dump_api_group "$group.cloudyfolks.io"
  done
  echo "--- fabric kinds"
  dump_api_group fabric.cloudyfolks.io
  echo "--- kubevirt kinds"
  dump_api_group kubevirt.io
  dump_api_group snapshot.kubevirt.io
  dump_api_group instancetype.kubevirt.io
  echo "--- cdi kinds"
  dump_api_group cdi.kubevirt.io
  echo "--- snapshot kinds"
  dump_api_group snapshot.storage.k8s.io
  echo "--- velero kinds"
  dump_api_group velero.io
  echo "--- rook kinds"
  dump_api_group ceph.rook.io
  dump_api_group objectbucket.io
  echo "--- aaq kinds"
  dump_api_group aaq.kubevirt.io
  echo "--- storage"
  kubectl get storageclass,volumesnapshotclass,pv -o wide || true
  kubectl get pvc -A -o wide || true
}

dump_workloads() {
  local workload
  echo "--- pods"
  kubectl get pods -A -o wide || true
  echo "--- project pods"
  kubectl -n "$NS" get pods,vmi,dv,pvc -o wide || true
  kubectl -n "$NS" describe pods || true
  echo "--- operator log"
  kubectl -n bedrock-system logs deploy/bedrock-operator --tail=500 || true
  echo "--- proxy log"
  kubectl -n bedrock-system logs deploy/bedrock-proxy --tail=300 --all-containers || true
  echo "--- authn log"
  kubectl -n bedrock-system logs deploy/bedrock-authn --tail=100 --all-containers || true
  echo "--- kubevirt logs"
  dump_logs kubevirt kubevirt.io=virt-controller
  dump_logs kubevirt kubevirt.io=virt-handler
  dump_logs kubevirt kubevirt.io=virt-api
  echo "--- launcher logs"
  kubectl -n "$NS" logs -l kubevirt.io=virt-launcher --tail=200 --all-containers || true
  echo "--- cdi logs"
  dump_logs cdi app=containerized-data-importer
  echo "--- aaq logs"
  kubectl -n aaq get pods -o wide || true
  for workload in aaq-controller aaq-server aaq-operator; do
    kubectl -n aaq logs "deploy/$workload" --tail=100 --all-containers --prefix || true
  done
  echo "--- fabric logs"
  kubectl -n kube-system logs deployment/fabric-controller --tail=300 --all-containers || true
  kubectl -n kube-system logs daemonset/fabric-cni --tail=100 --all-containers || true
  echo "--- ovn nat and load balancers"
  ovn_nbctl lr-nat-list "$TENANT" 2>&1 || true
  ovn_nbctl list Load_Balancer 2>&1 || true
  echo "--- underlay"
  ip -br addr show bdrpub0 2>&1 || true
  ip -n bdrext -br addr show 2>&1 || true
  ip -n bdrext neigh show 2>&1 || true
  echo "--- velero"
  kubectl -n velero get pods,backups,restores,schedules,backupstoragelocations -o wide || true
  kubectl -n velero logs deploy/velero --tail=300 || true
  kubectl -n velero logs daemonset/node-agent --tail=100 --all-containers || true
  echo "--- seaweedfs"
  kubectl -n "$S3_NS" get pods,jobs -o wide || true
  kubectl -n "$S3_NS" logs deploy/seaweedfs --tail=200 || true
  kubectl -n "$S3_NS" logs job/make-bucket --tail=50 || true
  if [ "$legacy_services" = 1 ]; then
    echo "--- databases"
    kubectl -n bedrock-dbaas get all,perconaservermysqls.ps.percona.com,perconaservermysqlbackups.ps.percona.com,clusters.postgresql.cnpg.io,scheduledbackups.postgresql.cnpg.io,backups.postgresql.cnpg.io,objectstores.barmancloud.cnpg.io,certificates.cert-manager.io,networkpolicies,configmaps -o wide || true
    kubectl -n ps-operator get pods -o wide || true
    kubectl -n ps-operator logs deploy/percona-ps-ps-operator --tail=150 || true
    kubectl -n cnpg get pods -o wide || true
    kubectl -n cnpg logs deploy/cnpg-cloudnative-pg --tail=150 || true
    kubectl -n cnpg logs deploy/barman-cloud --tail=100 || true
  fi
  echo "--- registry"
  kubectl -n bedrock-registry get pods,certificate,ingressroute -o wide || true
  kubectl -n bedrock-registry logs deploy/registry --tail=150 || true
  kubectl -n bedrock-registry logs deploy/registry-gate --tail=150 || true
  echo "--- object storage"
  kubectl -n rook-ceph get pods,cephobjectstore,cephobjectstoreaccount,cephobjectstoreuser -o wide || true
  kubectl -n rook-ceph logs deploy/rook-ceph-operator --tail=150 || true
  echo "--- osds"
  dump_logs rook-ceph app=rook-ceph-osd-prepare
  dump_logs rook-ceph app=rook-ceph-osd
  echo "--- processes that wait for a device"
  ps -eo pid,etimes,stat,wchan:24,args | awk 'NR == 1 || $3 ~ /^D/' || true
  kubectl -n objectstorage-e2e get jobs,pods -o wide || true
  kubectl -n objectstorage-e2e logs -l job-name --tail=50 --prefix || true
  echo "--- monitoring and logging"
  kubectl -n monitoring get pods,pvc,addons -o wide || true
  dump_logs monitoring app.kubernetes.io/name=loki
  dump_logs monitoring app.kubernetes.io/name=alloy
  dump_logs monitoring app.kubernetes.io/name=prometheus
  kubectl get addons -o yaml || true
  dump_scheduling_failure || true
  echo "--- events"
  kubectl get events -A --sort-by=.lastTimestamp | tail -150 || true
  kubectl -n default get events --field-selector involvedObject.kind=Setting || true
}

dump() {
  local status=$?
  trap - EXIT
  if [ "$status" -ne 0 ]; then
    if [ "$legacy_services" = 1 ]; then
      database_backup_failure "$status" || printf '%s\n' 'Could not write database backup failure evidence' >&2
    fi
    (dump_cluster) || true
    (dump_workloads) || true
    (backup_target_restore) || printf '%s\n' 'Could not restore backup.target; check the Settings backup.target and backup.credentials-secret' >&2
    (restore_run) || printf '%s\n' 'Could not restore all that the suite changed; the records that failed are above' >&2
    if [ -z "${E2E_FROM:-}${E2E_ONLY:-}" ]; then
      (e2e_cleanup) || true
    fi
    rm -rf "$workdir" || true
    exit "$status"
  fi
  if declare -F backup_target_restore >/dev/null; then
    backup_target_restore
  fi
  if declare -F restore_run >/dev/null; then
    restore_run
  fi
  if [ -z "${E2E_FROM:-}${E2E_ONLY:-}" ]; then
    e2e_cleanup
  fi
  rm -rf "$workdir"
}
trap dump EXIT

test -f "$admin_password_file"
test -x "$test_bin"
command -v jq >/dev/null
command -v "${CRANE:-crane}" >/dev/null || {
  echo "crane is required: set CRANE" >&2
  exit 1
}
mkdir -p "$TOKEN_DIR"

vip=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.api.vip}')
host=$(kubectl get setting platform.host -o jsonpath='{.spec.value}')
test -n "$host"
export VIP=$vip HOST=$host
pin_hosts "$vip" "$host"
kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.ca\.crt}' | base64 -d >"$BEDROCK_CA"
test -s "$BEDROCK_CA"
# init does not wait for monitoring, and the steps read Prometheus and Grafana.
kubectl wait --for=jsonpath='{.status.version}' addon.platform.cloudyfolks.io/monitoring --timeout=900s
install -m 0755 "$bin" /usr/local/bin/bedrock

k0s ctr --namespace k8s.io images import "$cache/seaweedfs.tar"
k0s ctr --namespace k8s.io images import "$cache/aws-cli.tar"
k0s ctr --namespace k8s.io images import "$cache/busybox.tar"
k0s ctr --namespace k8s.io images import "$cache/registry.tar"

for step_file in restore node-images encryption addons tenancy images compute network container build clusters objectstorage objectstorage-iam registry backup panel metering storage cascade; do
  source "$steps_dir/$step_file.sh"
done

# The pods of the steps start on every host, not only on this one.
if declare -F node_images_import >/dev/null; then
  node_images_import "$cache/seaweedfs.tar" "$cache/aws-cli.tar" "$cache/busybox.tar" "$cache/registry.tar"
  node_images_serve docker.io/library/busybox:1.37.0
fi

# e2e/tenant/clusters.sh is pinned by the release smoke harness, which sources
# it without restore.sh, so the suite records the clusters addon here, before
# clusters_proof turns it on.
if declare -F clusters_proof_enable_addon >/dev/null; then
  eval "unrecorded_$(declare -f clusters_proof_enable_addon)"
  clusters_proof_enable_addon() {
    record_addon clusters
    unrecorded_clusters_proof_enable_addon
  }
fi

run_step() {
  local started=$SECONDS
  if [ "$legacy_services" = 1 ]; then
    database_backup_begin "$1"
  fi
  echo "=== $1"
  "$1"
  if [ "$legacy_services" = 1 ]; then
    database_backup_begin ""
  fi
  echo "=== $1 passed in $((SECONDS - started))s"
}

select_steps() {
  local from=${E2E_FROM:-} only=${E2E_ONLY:-} step reached=0
  for step in "$@"; do
    if [ -n "$only" ]; then
      [ "$step" = "$only" ] && echo "$step"
      continue
    fi
    if [ -z "$from" ] || [ "$step" = "$from" ]; then
      reached=1
    fi
    if [ "$reached" -eq 1 ]; then
      echo "$step"
    fi
  done
}

steps=(
  encryption_join_fetch
  addons_seeded
  addons_kata
  addons_loki_off
  addons_loki_on
  addons_invalid_values
  storage_osd_restart
  tenancy_users
  tenancy_tenant
  tenancy_projects
  tenancy_workloads
  tenancy_quota_edges
  images_cluster_image
  images_upload
  compute_prepare
  compute_volume
  compute_vm
  compute_hotplug
  compute_snapshot
  compute_size_and_hotplug
  compute_boot_volume
  compute_block_access
  compute_volume_type_quota
  compute_proxy_actions
  compute_console
  compute_ssh
  network_underlay
  network_frr_agent
  network_subnet_rules
  network_security_group
  network_guest_parity
  network_elastic_ip
  network_elastic_ip_pool_choice
  network_elastic_ip_quota
  network_load_balancer_and_dns
  network_internet_gateway
  network_peering
  network_internal_load_balancer
  network_services_identity
  network_shared_egress
  network_isolation
  container_network_proof
  container_runtime_gate
  container_lifecycle
  container_share
  container_load_balancer
  container_scale_to_zero
  container_quota_refusal
  container_proxy
  container_cleanup
  build_roles
  build_missing_secret
  build_kata_gate
  build_managed_egress
  build_logs
  build_immutable
  build_cleanup
  clusters_addon_off
  clusters_proof
  clusters_provision
  clusters_duplicate_address
  clusters_suspend
  clusters_delete
  clusters_ha
  objectstorage_iam_spike
  objectstorage_user_and_bucket
  objectstorage_roundtrip
  objectstorage_permissions
  objectstorage_names
  objectstorage_quota
  objectstorage_suspend
  objectstorage_force_destroy
  objectstorage_public_host
  registry_enable
  registry_push_and_pull
  registry_mirror_pull
  registry_disable
  "${legacy_steps[@]}"
  backup_target
  backup_once
  backup_restore_replace
  backup_restore_deleted
  panel_served
  panel_login_and_stream
  metering_usage
  metering_series
  metering_network_totals
  metering_proxy_range
  metering_logs
  metering_reader_policy
  addons_grafana_and_alerts
  addons_no_legacy_runtime
  network_host_guard
  storage_parallel_delete
  cascade_project
  cascade_tenant
)

case "${E2E_ONLY:-}" in
  database_import_mysql|database_import_valkey)
    source "$steps_dir/${E2E_ONLY//_/-}.sh"
    steps+=("$E2E_ONLY")
    ;;
esac

selected=$(select_steps "${steps[@]}")
test -n "$selected"
if [ -n "${E2E_FROM:-}${E2E_ONLY:-}" ] && ! grep -qx tenancy_users <<<"$selected"; then
  issue_tokens
fi
for step in $selected; do
  run_step "$step"
done
echo "e2e-tenant passed"
