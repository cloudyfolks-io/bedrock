shard_fixture=vm
shard_sources=(backup)
shard_images=()
shard_steps=(
  backup_target
  backup_once
  backup_restore_replace
  backup_restore_deleted
)
shard_dump() { backup_dump; }
