shard_fixture=vm
shard_sources=(container build network compute)
shard_images=()
shard_steps=(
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
)
shard_dump() { network_dump; }
