shard_fixture=vm
shard_sources=(clusters network)
shard_images=()
shard_steps=(
  clusters_addon_off
  clusters_proof
  clusters_provision
  clusters_duplicate_address
  clusters_suspend
  clusters_delete
  clusters_ha
)
shard_dump() { network_dump; }
