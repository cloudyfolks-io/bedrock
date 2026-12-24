shard_fixture=tenancy
shard_sources=(registry container objectstorage)
shard_images=()
shard_steps=(
  registry_enable
  registry_push_and_pull
  registry_mirror_pull
  registry_disable
)
shard_dump() {
  registry_dump
  objectstorage_dump
}
