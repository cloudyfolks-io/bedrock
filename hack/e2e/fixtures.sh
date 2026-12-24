# The shard files (e2e/shards) and the fixtures of hack/e2e-tenant.sh.

e2e_shards_dir=$(dirname "${BASH_SOURCE[0]}")/shards
e2e_shards=(core compute network container clusters objectstorage registry backup observe storage database identity gateway apps cascade)

# load_shard NAME: the declarations of one shard file in place of the last.
load_shard() {
  unset -f shard_setup
  shard_fixture=none
  shard_sources=()
  shard_images=()
  shard_steps=()
  shard_dump() { :; }
  source "$e2e_shards_dir/$1.sh"
}

image_file() {
  local name=${1%%:*}
  echo "${name##*/}.tar"
}

# A fixture has levels. Each level has its step files, its steps and a marker.
fixture_levels() {
  case "$1" in
  none) ;;
  tenancy) echo tenancy ;;
  vm) echo tenancy vm ;;
  *)
    echo "unknown fixture: $1" >&2
    return 1
    ;;
  esac
}

fixture_sources() {
  case "$1" in
  tenancy) echo tenancy ;;
  vm) echo tenancy images compute ;;
  esac
}

fixture_steps() {
  case "$1" in
  tenancy) echo tenancy_users tenancy_tenant tenancy_projects ;;
  vm) echo images_cluster_image compute_prepare compute_vm ;;
  esac
}

# The marker names the cluster, so a machine that is installed again builds its
# fixture again.
fixture_present() {
  [ "$(cat "$E2E_DATA_DIR/fixture-$1" 2>/dev/null)" = "$cluster_uid" ]
}

fixture_mark() {
  mkdir -p "$E2E_DATA_DIR"
  echo "$cluster_uid" >"$E2E_DATA_DIR/fixture-$1"
}

fixture_forget() {
  rm -f "$E2E_DATA_DIR/fixture-tenancy" "$E2E_DATA_DIR/fixture-vm"
}

# A vm shard starts Kata pods, and a Build of a Kata that is not ready yet ends
# in another reason.
fixture_wait_kata() {
  [ -c /dev/kvm ] || return 0
  wait_condition 300 addon kata Ready True
}
