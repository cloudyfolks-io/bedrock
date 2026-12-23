panel_curl() {
  curl -s --cacert "$BEDROCK_CA" -m 20 "$@"
}

panel_served() {
  local body entry headers
  kubectl -n bedrock-system rollout status deployment/bedrock-proxy --timeout=180s
  expect_equal 2 "$(kubectl -n bedrock-system get deployment bedrock-proxy -o jsonpath='{.status.readyReplicas}')" "proxy replicas"
  wait_condition 120 cluster.platform.cloudyfolks.io cluster ProxyReady True
  expect_equal 32 "$(kubectl -n bedrock-system get secret bedrock-console-client -o jsonpath='{.data.clientSecret}' | base64 -d | wc -c | tr -d ' ')" "console client secret length"
  expect_equal "307 https://console.$HOST/x?y=1" "$(panel_curl -o /dev/null -w '%{http_code} %{redirect_url}' "https://$HOST/x?y=1")" "apex redirect"
  body=$(panel_curl -f "https://console.$HOST/")
  expect_contains "$body" '<title>sCloud Console</title>' "panel shell"
  expect_contains "$body" 'class="scloud-boot"' "panel loading state"
  entry=$(printf '%s\n' "$body" | grep -oE 'src="/_next/static/bedrock-bootstrap-[0-9a-f]{24}\.js"' | sed -n '1s/^src="\([^"]*\)"$/\1/p')
  test -n "$entry"
  headers=$(panel_curl -f -D - -o /dev/null -w '%{http_code}' "https://console.$HOST$entry")
  expect_equal 200 "${headers##*$'\n'}" "panel asset status"
  if ! grep -qiE '^Cache-Control: public, max-age=31536000, immutable$' <<<"${headers//$'\r'/}"; then
    echo "panel asset did not return the immutable Cache-Control header" >&2
    return 1
  fi
  expect_equal "$body" "$(panel_curl "https://console.$HOST/p/web/vms")" "client route fallback"
  expect_equal 404 "$(panel_curl -o /dev/null -w '%{http_code}' "https://console.$HOST/_next/static/missing.js")" "missing asset"
  expect_equal 401 "$(panel_curl -o /dev/null -w '%{http_code}' "https://console.$HOST/apis/x")" "anonymous API call"
  expect_equal 404 "$(panel_curl -o /dev/null -w '%{http_code}' "https://console.$HOST/healthz")" "health path stays off the public route"
  expect_contains "$(panel_curl -D - -o /dev/null "https://console.$HOST/")" "connect-src 'self' wss://console.$HOST https://upload.$HOST" "content security policy"
  expect_equal 200 "$(panel_curl -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$TOKEN_DIR/admin")" "https://api.$HOST/apis/platform.cloudyfolks.io/v1alpha1/hosts")" "api pass-through"
  expect_equal 401 "$(panel_curl -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer junk' "https://api.$HOST/apis/platform.cloudyfolks.io/v1alpha1/hosts")" "api with a bad token"
  expect_contains "$(panel_curl "https://api.$HOST/kubeconfig")" "server: https://api.$HOST"$'\n' "kubeconfig"
  expect_contains "$(panel_curl "https://api.$HOST/ca.crt")" "BEGIN CERTIFICATE" "platform CA download"
}

panel_login_and_stream() {
  BEDROCK_HOST=$HOST VM=vm1 ADMIN_PASSWORD=$(cat "$admin_password_file") TOKEN_ADMIN=$(cat "$TOKEN_DIR/admin") TOKEN_VIEWER=$(cat "$TOKEN_DIR/carol") \
    "$test_bin" -test.count=1 -test.v -test.timeout 10m -test.run '^TestPanelLoginAndStream$'
}

panel_fresh_evidence() (
  set +x
  set -euo pipefail
  umask 077
  # Test diagnostics can include login URLs or response bodies. Export only the proof file.
  exec 3>&1 >/dev/null 2>&1
  local admin_password_file=$1
  local -x TOKEN_DIR=$2
  shift 2
  [[ $# == 6 ]]
  local nonce=$1 binding=$2 guest=$3 guest_uid=$4 vm_uid=$5 test_sha256=$6
  local uid_pattern='^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
  [[ $nonce =~ ^[0-9a-f]{32}$ && $binding =~ ^[0-9a-f]{64}$ && $guest =~ ^br-[0-9a-f]{16}$ ]]
  [[ $guest_uid =~ $uid_pattern && $vm_uid =~ $uid_pattern && $test_sha256 =~ ^[0-9a-f]{64}$ ]]

  local input test_bin work HOST proof
  input=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd -P)
  test_bin=$input/dist/e2e-tenant.test
  [[ -f $test_bin && ! -L $test_bin && -x $test_bin ]]
  printf '%s  %s\n' "$test_sha256" "$test_bin" | sha256sum --check --status
  # Credentials are guest-local fixture state and must never live in the input mount.
  [[ $(realpath -e -- "$TOKEN_DIR") == "$TOKEN_DIR" && $TOKEN_DIR != "$input/"* ]]
  [[ -d $TOKEN_DIR && $(stat -c '%u:%a' -- "$TOKEN_DIR") == 0:700 ]]
  local file
  for file in "$admin_password_file" "$TOKEN_DIR/admin" "$TOKEN_DIR/carol"; do
    [[ -s $file && -f $file && $(realpath -e -- "$file") == "$file" && $file != "$input/"* ]]
    [[ $(stat -c '%u:%a:%h' -- "$file") == 0:600:1 ]]
  done

  work=$(mktemp -d)
  trap 'rm -rf -- "$work"' EXIT
  local -x KUBECONFIG=/var/lib/k0s/pki/admin.conf BEDROCK_CA=$work/platform-ca.crt NS=acme-web PROJECT=web
  local -x E2E_PANEL_PROOF=$work/observed.json E2E_PANEL_GUEST_UID=$guest_uid E2E_PANEL_VM_UID=$vm_uid
  HOST=$(kubectl --request-timeout=15s get setting platform.host -o 'jsonpath={.spec.value}')
  [[ $HOST =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]
  kubectl --request-timeout=15s -n cert-manager get secret bedrock-ca -o 'jsonpath={.data.ca\.crt}' |
    base64 -d >"$BEDROCK_CA"
  [[ -s $BEDROCK_CA ]]
  panel_login_and_stream 3>&-
  [[ -f $E2E_PANEL_PROOF && ! -L $E2E_PANEL_PROOF && $(stat -c '%s' -- "$E2E_PANEL_PROOF") -le 4096 ]]
  proof=$(jq -ces --arg nonce "$nonce" --arg binding "$binding" --arg guest "$guest" --arg test_sha256 "$test_sha256" \
    --arg guest_uid "$guest_uid" --arg vm_uid "$vm_uid" '
    select(length==1) | .[0]
    | select(keys==["guest_uid","panel_login","streaming","test"]
        and .test=="TestPanelLoginAndStream" and .guest_uid==$guest_uid
        and .panel_login=={user:"admin",admin:true,csrf_length:43,vm_uid:$vm_uid,without_csrf:403,with_csrf:200}
        and (.streaming.value=="5" or .streaming.value=="6")
        and .streaming=={protocol:"bedrock.stream.v1",event:"MODIFIED",setting:"loki.retention-days",
                         value:.streaming.value,refusal:"resource_not_allowed",foreign_origin:403})
    | . + {
      schema:"bedrock-core-panel/v1", stage:"fresh_install_sqlite", nonce:$nonce, binding_sha256:$binding,
      guest:$guest, lima_home:("/var/tmp/brup." + $guest[3:]), test_sha256:$test_sha256
    }' "$E2E_PANEL_PROOF")
  printf '%s\n' "$proof" >&3
)

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  [[ ${1-} == --fresh-evidence ]] || exit 1
  panel_fresh_evidence /var/lib/bedrock/e2e-admin-password /var/lib/bedrock/e2e-panel-tokens "${@:2}"
fi
