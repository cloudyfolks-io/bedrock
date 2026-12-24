shard_fixture=vm
shard_sources=(addons metering panel container)
shard_images=()
shard_steps=(
  addons_loki_off
  addons_loki_on
  addons_invalid_values
  panel_served
  panel_login_and_stream
  metering_usage
  metering_series
  metering_network_totals
  metering_proxy_range
  metering_logs
  metering_reader_policy
  addons_grafana_and_alerts
)
shard_dump() { monitoring_dump; }
