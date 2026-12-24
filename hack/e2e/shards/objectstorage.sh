shard_fixture=tenancy
shard_sources=(objectstorage objectstorage-iam)
shard_images=()
shard_steps=(
  objectstorage_user_and_bucket
  objectstorage_roundtrip
  objectstorage_permissions
  objectstorage_names
  objectstorage_quota
  objectstorage_suspend
  objectstorage_force_destroy
  objectstorage_public_host
)
# The spike proves how Ceph behaves, not Bedrock code.
if [ "${E2E_SPIKES:-}" = 1 ]; then
  shard_steps=(objectstorage_iam_spike "${shard_steps[@]}")
fi
shard_dump() { objectstorage_dump; }
