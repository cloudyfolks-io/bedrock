#!/usr/bin/env bash
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/e2e/lib.sh"

admin_password_file=${ADMIN_PASSWORD_FILE:-/var/lib/bedrock/e2e-admin-password}
plugin=${KUBECTL_BEDROCK_BIN:-dist/e2e-kubectl-bedrock}
test_bin=${E2E_TEST:-dist/e2e-authn.test}
ldap_user=ldap-e2e-operator
workdir=$(mktemp -d)
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
export BEDROCK_CA=/var/lib/bedrock/authn/ca.crt

dump() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    echo "--- authn deployment"
    kubectl -n bedrock-system get deploy/bedrock-authn -o wide || true
    kubectl -n bedrock-system get networkpolicy bedrock-authn -o yaml || true
    echo "--- authn log"
    kubectl -n bedrock-system logs deploy/bedrock-authn --tail=300 --all-containers || true
    echo "--- operator log"
    kubectl -n bedrock-system logs deploy/bedrock-operator --tail=300 || true
    echo "--- openldap and dex"
    kubectl -n authn-e2e get pods -o wide || true
    kubectl -n authn-e2e logs deploy/openldap --tail=100 || true
    kubectl -n authn-e2e logs deploy/dex --tail=100 || true
    echo "--- sAxess add-on"
    kubectl get addon saxess -o yaml || true
    kubectl -n saxess get all,certificate,networkpolicy,ingressroute -o wide || true
    kubectl -n saxess logs -l app=saxess --tail=100 --prefix || true
    kubectl -n traefik logs daemonset/traefik --tail=100 || true
    kubectl get tenant,project || true
    echo "--- auth requests"
    kubectl -n bedrock-system get authrequests -o 'custom-columns=CLIENT:.spec.clientID,STEP:.status.login.step,DONE:.status.done,EXPIRES:.spec.expiresAt' || true
    echo "--- device requests"
    kubectl -n bedrock-system get devicerequests -o 'custom-columns=CLIENT:.spec.clientID,STATE:.status.state,EXPIRES:.spec.expiresAt' || true
    echo "--- kube-apiserver authentication lines"
    journalctl -u k0scontroller --no-pager | grep -i authentication | tail -100 || true
  fi
  rm -rf "$workdir"
}
trap dump EXIT

test -f "$admin_password_file"
test -x "$test_bin"
vip=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.api.vip}')
host=$(kubectl get setting platform.host -o jsonpath='{.spec.value}')
test -n "$host"

k0s ctr --namespace k8s.io images import dist/cache/e2e-authn/openldap.tar
k0s ctr --namespace k8s.io images import dist/cache/e2e-authn/dex.tar

kubectl apply -f test/e2e/authn/fixtures/openldap.yaml
BEDROCK_HOST=$host envsubst '${BEDROCK_HOST}' <test/e2e/authn/fixtures/dex.yaml | kubectl apply -f -
dex_ip=$(kubectl -n authn-e2e get svc dex -o jsonpath='{.spec.clusterIP}')
pin_hosts "$vip" "$host"
printf '%s saxess.%s\n' "$vip" "$host" >>/etc/hosts
printf '%s dex.authn-e2e.svc\n' "$dex_ip" >>/etc/hosts

for _ in $(seq 1 30); do
  ca_bundle_b64=$(kubectl get secret -n cert-manager bedrock-ca -o jsonpath='{.data.ca\.crt}' 2>/dev/null || true)
  if [ -n "$ca_bundle_b64" ]; then
    break
  fi
  sleep 5
done
test -n "$ca_bundle_b64"
ca_bundle=$(echo "$ca_bundle_b64" | base64 -d | awk '{printf "%s\\n", $0}')
BEDROCK_HOST=$host LDAP_CA_BUNDLE=$ca_bundle DEX_CA_BUNDLE=$ca_bundle \
  envsubst '${BEDROCK_HOST} ${LDAP_CA_BUNDLE} ${DEX_CA_BUNDLE}' <test/e2e/authn/fixtures/providers.yaml.tmpl | kubectl apply -f -

kubectl -n authn-e2e rollout status deployment/openldap --timeout=180s
kubectl -n authn-e2e rollout status deployment/dex --timeout=180s
for _ in $(seq 1 30); do
  if kubectl -n bedrock-system get networkpolicy bedrock-authn >/dev/null 2>&1; then
    break
  fi
  sleep 5
done
kubectl -n bedrock-system get networkpolicy bedrock-authn -o jsonpath='{.spec.policyTypes[*]}' | grep -qx Ingress
kubectl -n bedrock-system rollout status deployment/bedrock-authn --timeout=180s

for _ in $(seq 1 30); do
  if kubectl -n authn-e2e exec deploy/openldap -- env LDAPTLS_CACERT=/container/service/slapd/assets/certs/ca.crt \
    ldapsearch -x -H ldaps://openldap.authn-e2e.svc:636 -D cn=reader,dc=bedrock,dc=test -w reader-e2e-pw \
    -b ou=people,dc=bedrock,dc=test "(uid=$ldap_user)" -o ldif-wrap=no >"$workdir/ldapsearch.out" 2>"$workdir/ldapsearch.err"; then
    break
  fi
  sleep 5
done
grep -Fxq "dn: uid=$ldap_user,ou=people,dc=bedrock,dc=test" "$workdir/ldapsearch.out" || {
  cat "$workdir/ldapsearch.err" "$workdir/ldapsearch.out"
  false
}

for _ in $(seq 1 30); do
  if curl -sk -m 10 https://dex.authn-e2e.svc:5556/.well-known/openid-configuration >"$workdir/dex.out" 2>"$workdir/dex.err"; then
    break
  fi
  sleep 5
done
grep -q '"issuer"' "$workdir/dex.out" || {
  cat "$workdir/dex.err" "$workdir/dex.out"
  false
}

install -m 0755 "$plugin" /usr/local/bin/kubectl-bedrock

BEDROCK_HOST=$host KUBECTL_BEDROCK_BIN=/usr/local/bin/kubectl-bedrock ADMIN_PASSWORD=$(cat "$admin_password_file") \
  "$test_bin" -test.count=1 -test.v -test.timeout 35m

# A service account signs in with its secret, and no longer once it is disabled.
account_secret=brs_$(openssl rand -hex 24)
account_hash=$(printf '%s' "$account_secret" | sha256sum | cut -d' ' -f1)
kubectl apply -f - <<EOF
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: ServiceAccount
metadata:
  name: e2e
  namespace: bedrock-system
spec:
  secrets:
    - sha256: $account_hash
EOF
account_token() {
  printf 'client_secret=%s' "$account_secret" |
    curl -sS -m 30 --cacert "$BEDROCK_CA" -d grant_type=client_credentials -d client_id=bedrock-system/e2e -d @- "https://sso.$host/oauth/v2/token"
}
account_access=$(account_token | sed -n 's/.*"access_token":"\([^"]*\)".*/\1/p')
test -n "$account_access"
# admin.conf would sign in with its certificate instead of the token.
account_name=$(kubectl --kubeconfig=/dev/null --server="https://api.$host:6443" --certificate-authority=/var/lib/k0s/pki/ca.crt \
  --token="$account_access" auth whoami -o jsonpath='{.status.userInfo.username}')
test "$account_name" = bedrock:sa:bedrock-system:e2e
kubectl -n bedrock-system patch bsa e2e --type merge -p '{"spec":{"disabled":true}}'
account_token | grep -q '"invalid_client"'
kubectl -n bedrock-system delete bsa e2e
echo "e2e-authn passed"
