shard_fixture=vm
shard_sources=(compute network)
shard_images=()
shard_steps=(
  compute_volume
  compute_hotplug
  compute_snapshot
  compute_size_and_hotplug
  compute_boot_volume
  compute_block_access
  compute_volume_type_quota
  compute_proxy_actions
  compute_console
  compute_ssh
)
shard_dump() { network_dump; }
