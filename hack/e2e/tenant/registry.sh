registry_project=acme-web
registry_repository=probe

registry_host() {
  echo "registry.$HOST"
}

registry_pin_hosts() {
  sed -i "/[[:space:]]registry\\.${HOST//./\\.}\\([[:space:]]\\|\$\\)/d" /etc/hosts
  printf '%s %s\n' "$VIP" "$(registry_host)" >>/etc/hosts
}

# crane with the CA of the platform and the login of a RegistryCredential.
registry_crane() {
  SSL_CERT_FILE=$BEDROCK_CA DOCKER_CONFIG=$workdir/registry-login "${CRANE:-crane}" "$@"
}

registry_login_refused() {
  ! registry_crane digest "$1"
}

registry_enable() {
  record_setting registry.host
  record_setting registry.replicas
  record_addon registry
  kubectl patch setting registry.host --type merge -p "{\"spec\":{\"value\":\"$(registry_host)\"}}"
  kubectl patch setting registry.replicas --type merge -p '{"spec":{"value":"1"}}'
  registry_pin_hosts
  kubectl patch addon registry --type merge -p '{"spec":{"enabled":true}}'
  wait_condition 120 addon registry Preflight True
  wait_condition 600 addon registry RuntimeReady True
  wait_condition 900 addon registry Ready True
  wait_condition 300 certificate registry-public Ready True -n bedrock-registry
}

registry_push_and_pull() {
  local path image
  kubectl -n "$NS" apply -f - <<REGISTRY
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: Registry
metadata:
  name: images
---
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: RegistryCredential
metadata:
  name: ci
spec:
  registryRef:
    name: images
  permission: pushPull
REGISTRY
  wait_condition 300 registry images Ready True -n "$NS"
  wait_condition 300 registrycredential ci Ready True -n "$NS"
  expect_equal "$(registry_host)" "$(kubectl -n "$NS" get registry images -o jsonpath='{.status.host}')" "registry host"
  path=$(kubectl -n "$NS" get registry images -o jsonpath='{.status.path}')
  test -n "$path"
  expect_equal no "$(as_user dana -n bedrock-registry auth can-i get secrets)" "owner reads registry secrets"
  image=$(registry_host)/$path/$registry_repository:latest
  mkdir -p "$workdir/registry-login"
  kubectl -n "$NS" get secret ci-docker -o jsonpath='{.data.\.dockerconfigjson}' | base64 -d >"$workdir/registry-login/config.json"
  retry_until 300 registry_crane push "$cache/busybox.tar" "$image"
  registry_crane pull "$image" "$workdir/registry-pulled.tar"
  test -s "$workdir/registry-pulled.tar"
  kubectl -n "$NS" delete registrycredential ci --wait=true
  wait_gone 300 secret ci-docker -n "$NS"
  retry_until 120 registry_login_refused "$image"
  expect_refused UNAUTHORIZED registry_crane digest "$image"
  kubectl -n "$NS" delete registry images --wait=true
}

# The addon goes off again: the next steps need its memory.
registry_disable() {
  restore_run addon/registry
  restore_run setting/registry.
  expect_refused NotFound kubectl -n bedrock-registry get deployment registry
}
