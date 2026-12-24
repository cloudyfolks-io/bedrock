shard_fixture=vm
shard_sources=(cascade container network objectstorage)
shard_images=()
shard_steps=(
  cascade_fixture
  cascade_project
  cascade_tenant
)
shard_dump() {
  network_dump
  objectstorage_dump
}
