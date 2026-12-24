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
  wait_jsonpath 600 Ready -n rook-ceph get cephobjectstore bedrock-rgw -o jsonpath='{.status.phase}'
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

# A blob delete is a write, and only the gate answers it with 405: the registry
# asks for a login first.
registry_writes_pass_the_gate() {
  local digest
  digest=sha256:$(printf 'bedrock' | sha256sum | cut -d' ' -f1)
  expect_equal 405 "$(curl -s -o /dev/null -w '%{http_code}' --cacert "$BEDROCK_CA" -X DELETE \
    "https://$(registry_host)/v2/$1/blobs/$digest")" "status of a blob delete"
}

# A pod outside the namespace reaches the gate but not the registry port: a
# write that goes around the gate is one that Bedrock does not see.
registry_port_is_closed() {
  local pod=registry-reach
  kubectl -n default run "$pod" --restart=Never --image="$container_proof_image" --image-pull-policy=IfNotPresent --command -- sh -c '
    wget -q -T 10 -O /dev/null http://registry-gate.bedrock-registry.svc:8080/healthz || exit 1
    out=$(wget -T 10 -O /dev/null http://registry.bedrock-registry.svc:5000/v2/ 2>&1) && exit 1
    echo "$out"
    case $out in *HTTP/*) exit 1 ;; esac'
  if ! kubectl -n default wait pod "$pod" --for=jsonpath='{.status.phase}'=Succeeded --timeout=180s; then
    kubectl -n default logs "$pod" >&2 || true
    kubectl -n default delete pod "$pod" --wait=false
    return 1
  fi
  kubectl -n default delete pod "$pod" --wait=false
}

registry_collected() {
  [[ $(kubectl get addon registry -o jsonpath='{.status.conditions[?(@.type=="GarbageCollection")].message}') == "run $1 freed "[1-9]* ]]
}

# Nothing names the blobs of a deleted Registry, so a collection frees them.
registry_collects_garbage() {
  local run
  run=e2e-$(date +%s)
  kubectl annotate addon registry bedrock.cloudyfolks.io/run-garbage-collection="$run" --overwrite
  retry_until 900 registry_collected "$run"
}

# The login of the RegistryCredential ci of the Registry $1, for crane.
registry_login() {
  kubectl -n "$NS" apply -f - <<CREDENTIAL
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: RegistryCredential
metadata:
  name: ci
spec:
  registryRef:
    name: $1
  permission: pushPull
CREDENTIAL
  wait_condition 300 registrycredential ci Ready True -n "$NS"
  mkdir -p "$workdir/registry-login"
  kubectl -n "$NS" get secret ci-docker -o jsonpath='{.data.\.dockerconfigjson}' | base64 -d >"$workdir/registry-login/config.json"
}

# Retention shows what it would remove, and removes it on request: the older of
# two tags. The pushed image stays under the other one.
registry_retention() {
  local name=$1 image=$2
  local repository=${image%:latest}
  retry_until 120 registry_crane push "$cache/busybox.tar" "$repository:newer"
  kubectl -n "$NS" patch registry "$name" --type merge -p '{"spec":{"retention":{"keepLastN":1,"schedule":"off"}}}'
  wait_jsonpath 300 "$registry_repository:latest" -n "$NS" get registry "$name" -o jsonpath='{.status.nextRetention.remove[0]}'
  kubectl -n "$NS" annotate registry "$name" bedrock.cloudyfolks.io/run-retention=e2e
  wait_jsonpath 300 "$registry_repository:latest" -n "$NS" get registry "$name" -o jsonpath='{.status.lastRetention.removed[0]}'
  expect_equal newer "$(registry_crane ls "$repository")" "tags after the cleanup"
  registry_crane pull "$repository:newer" "$workdir/registry-pulled.tar"
}

# A webhook whose host resolves into the service network is never called: the
# deletions of the cleanup that follows end in a Warning Event.
registry_webhook_stays_outside() {
  wait_jsonpath 300 Warning -n "$NS" get events --field-selector "reason=WebhookFailed,involvedObject.name=$1" -o jsonpath='{.items[0].type}'
}

registry_push_and_pull() {
  # A run that fails leaves its images in the bucket, so each run needs a name of its own.
  local name path image
  name=images-$(date +%s)
  kubectl -n "$NS" apply -f - <<REGISTRY
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: Registry
metadata:
  name: $name
spec: {}
REGISTRY
  wait_condition 300 registry "$name" Ready True -n "$NS"
  expect_equal "$(registry_host)" "$(kubectl -n "$NS" get registry "$name" -o jsonpath='{.status.host}')" "registry host"
  path=$(kubectl -n "$NS" get registry "$name" -o jsonpath='{.status.path}')
  expect_equal "$NS/$name" "$path" "registry path"
  expect_equal no "$(as_user dana -n bedrock-registry auth can-i get secrets)" "owner reads registry secrets"
  image=$(registry_host)/$path/$registry_repository:latest
  registry_login "$name"
  retry_until 300 registry_crane push "$cache/busybox.tar" "$image"
  registry_crane pull "$image" "$workdir/registry-pulled.tar"
  test -s "$workdir/registry-pulled.tar"
  # Over a lowered limit a project keeps its images and pulls them, and takes no push.
  kubectl patch project "$PROJECT" --type merge -p '{"spec":{"quota":{"registryStorage":"1Ki"}}}'
  wait_reason 180 registry "$name" QuotaExceeded ProjectLimit -n "$NS"
  registry_crane pull "$image" "$workdir/registry-pulled.tar"
  expect_refused DENIED registry_crane push "$cache/busybox.tar" "${image%:latest}:over"
  kubectl patch project "$PROJECT" --type merge -p '{"spec":{"quota":{"registryStorage":null}}}'
  registry_writes_pass_the_gate "$path/$registry_repository"
  registry_port_is_closed
  kubectl -n "$NS" patch registry "$name" --type merge -p '{"spec":{"webhook":{"url":"https://kubernetes.default.svc/hooks"}}}'
  wait_condition 300 registry "$name" WebhookReady True -n "$NS"
  registry_retention "$name" "$image"
  registry_webhook_stays_outside "$name"
  kubectl -n "$NS" delete registrycredential ci --wait=true
  wait_gone 300 secret ci-docker -n "$NS"
  # The cleanup removed the tag latest, so only a tag that is there shows a refused login.
  retry_until 120 registry_login_refused "${image%:latest}:newer"
  expect_refused UNAUTHORIZED registry_crane digest "${image%:latest}:newer"
  wait_jsonpath 120 1 -n "$NS" get registry "$name" -o jsonpath='{.status.tagCount}'
  expect_equal "$registry_repository" "$(kubectl -n "$NS" get registry "$name" -o jsonpath='{.status.repositories[0].name}')" "repository in the status"
  # A Registry with images stays until forceDestroy. The name stays taken
  # until the images are gone.
  kubectl -n "$NS" delete registry "$name" --wait=false
  wait_reason 120 registry "$name" Ready NotEmpty -n "$NS"
  kubectl -n "$NS" patch registry "$name" --type merge -p '{"spec":{"forceDestroy":true}}'
  wait_gone 420 registry "$name" -n "$NS"
  kubectl -n "$NS" apply -f - <<REGISTRY
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: Registry
metadata:
  name: $name
spec: {}
REGISTRY
  wait_condition 300 registry "$name" Ready True -n "$NS"
  wait_jsonpath 120 0 -n "$NS" get registry "$name" -o jsonpath='{.status.repositoryCount}'
  registry_collects_garbage
  registry_login "$name"
  retry_until 120 registry_crane push "$cache/busybox.tar" "$image"
  kubectl -n "$NS" delete registrycredential ci --wait=true
  wait_gone 300 secret ci-docker -n "$NS"
  kubectl -n "$NS" patch registry "$name" --type merge -p '{"spec":{"forceDestroy":true}}'
  kubectl -n "$NS" delete registry "$name" --wait=false
  wait_gone 420 registry "$name" -n "$NS"
}

# The offline install of the suite has a _default of its own that refuses every
# pull (hack/e2e-init.sh). Bedrock writes no RegistryMirror beside a _default
# that it did not write, and says so on the Host.
registry_default_block=/etc/k0s/containerd.d/certs.d/_default

registry_default_block_restore() {
  [ ! -d "$E2E_DATA_DIR/certs-default" ] || mv -T "$E2E_DATA_DIR/certs-default" "$registry_default_block"
}

registry_mirror_is_held() {
  kubectl get hosts.platform.cloudyfolks.io \
    -o jsonpath='{.items[*].status.conditions[?(@.type=="ManagementApplied")].message}' |
    grep -q 'no registry mirror for upstream.e2e'
}

# A RegistryMirror of an upstream inside the cluster, so no public registry is
# asked. The name upstream.e2e does not resolve: a pull of it that works went
# through the mirror.
registry_mirror_pull() {
  local name=mirror-upstream push_host=mirror-upstream.test forward image
  local hosts_file=/etc/k0s/containerd.d/certs.d/upstream.e2e/hosts.toml
  image=$(kubectl -n bedrock-registry get deployment registry -o jsonpath='{.spec.template.spec.containers[0].image}')
  kubectl -n default apply -f - <<UPSTREAM
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: $name
spec:
  secretName: $name-tls
  dnsNames: [$name.default.svc, $push_host]
  issuerRef:
    kind: ClusterIssuer
    name: bedrock-ca
---
apiVersion: v1
kind: Pod
metadata:
  name: $name
  labels:
    app: $name
spec:
  containers:
    - name: registry
      image: $image
      env:
        - {name: REGISTRY_HTTP_TLS_CERTIFICATE, value: /tls/tls.crt}
        - {name: REGISTRY_HTTP_TLS_KEY, value: /tls/tls.key}
        - {name: OTEL_TRACES_EXPORTER, value: none}
      readinessProbe:
        tcpSocket: {port: 5000}
      volumeMounts:
        - {name: tls, mountPath: /tls, readOnly: true}
  volumes:
    - name: tls
      secret:
        secretName: $name-tls
---
apiVersion: v1
kind: Service
metadata:
  name: $name
spec:
  selector:
    app: $name
  ports:
    - port: 5000
UPSTREAM
  kubectl -n default wait pod "$name" --for=condition=Ready --timeout=300s
  # crane speaks plain HTTP to a loopback name, so the forward needs one of its own.
  printf '127.0.0.1 %s\n' "$push_host" >>/etc/hosts
  kubectl -n default port-forward "pod/$name" 15000:5000 >/dev/null &
  forward=$!
  retry_until 120 registry_crane push "$cache/busybox.tar" "$push_host:15000/library/busybox:latest"
  kill "$forward"
  sed -i "/[[:space:]]${push_host//./\\.}\$/d" /etc/hosts
  kubectl apply -f - <<MIRROR
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: RegistryMirror
metadata:
  name: e2e
spec:
  upstream: upstream.e2e
  url: https://$name.default.svc:5000
  caBundle: |
$(sed 's/^/    /' "$BEDROCK_CA")
MIRROR
  wait_condition 600 registrymirror e2e Ready True
  if [ -d "$registry_default_block" ]; then
    retry_until 300 registry_mirror_is_held
    test ! -e "$hosts_file"
    restore_record registry/default-block registry_default_block_restore
    mkdir -p "$E2E_DATA_DIR"
    mv -T "$registry_default_block" "$E2E_DATA_DIR/certs-default"
  fi
  retry_until 300 test -f "$hosts_file"
  expect_equal 600 "$(stat -c %a "$hosts_file")" "mode of the file with the password of the hosts"
  kubectl -n default run registry-mirrored --restart=Never --image=upstream.e2e/library/busybox:latest --command -- true
  if ! kubectl -n default wait pod registry-mirrored --for=jsonpath='{.status.phase}'=Succeeded --timeout=600s; then
    kubectl -n default describe pod registry-mirrored >&2 || true
    return 1
  fi
  kubectl delete registrymirror e2e --wait=true --timeout=300s
  retry_until 300 test ! -e "$hosts_file"
  restore_run registry/default-block
  kubectl -n default delete pod registry-mirrored "$name" --wait=false
  kubectl -n default delete service "$name"
  kubectl -n default delete certificate "$name"
  kubectl -n default delete secret "$name-tls" --ignore-not-found
}

# The addon goes off again: the next steps need its memory.
registry_disable() {
  restore_run addon/registry
  restore_run setting/registry.
  wait_gone 300 deployment registry -n bedrock-registry
  wait_gone 300 deployment registry-gate -n bedrock-registry
}

registry_dump() {
  echo "--- registry"
  kubectl -n bedrock-registry get pods,certificate,ingressroute -o wide || true
  kubectl -n bedrock-registry logs deploy/registry --tail=150 || true
  kubectl -n bedrock-registry logs deploy/registry-gate --tail=150 || true
}
