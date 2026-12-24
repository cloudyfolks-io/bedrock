shard_fixture=tenancy
shard_sources=(encryption addons tenancy images storage network)
shard_images=()
shard_steps=(
  encryption_join_fetch
  addons_seeded
  addons_kata
  addons_no_legacy_runtime
  tenancy_workloads
  tenancy_quota_edges
  images_upload
  storage_parallel_delete
)
shard_dump() { network_dump; }
