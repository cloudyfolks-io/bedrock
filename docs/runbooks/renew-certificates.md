# Renew certificates

The alerts `BedrockCertificateExpiringSoon` (less than 30 days) and
`BedrockCertificateExpiresInSevenDays` (less than 7 days) watch the
certificates that cert-manager does not renew. The metric
`bedrock_certificate_not_after_timestamp_seconds` has one series per Host
(`kind="Host"`) and per platform Secret (`kind="Secret"`).

The k0s certificates of the controllers renew on their own (see
[Automatic renewal](#automatic-renewal-of-the-k0s-certificates)). The alert
`BedrockCertificateRenewalStalled` fires when that renewal is stuck.

## What expires when

| Certificate | Where | Lifetime | Renewal |
|---|---|---|---|
| k0s CAs (cluster, etcd, front proxy) | `/var/lib/k0s/pki/ca.crt`, `etcd/ca.crt`, `front-proxy-ca.crt` | 10 years (`spec.api.ca.expiresAfter`) | By hand with `bedrock cert renew-ca`, see [k0s CAs](#k0s-cas). k0s never renews a CA: it keeps an existing CA key and certificate as they are. |
| k0s control-plane certificates (API server, etcd peer and server, kubelet client of the API server, front proxy client, konnectivity, scheduler, controller manager, admin) | `/var/lib/k0s/pki/*.crt`, `/var/lib/k0s/pki/etcd/*.crt` | 1 year (`spec.api.ca.certificatesExpireAfter`) | k0s signs them again at every start of the controller. Bedrock restarts k0s 60 days before they expire, one controller at a time. |
| Kubelet client and serving certificates | `/var/lib/kubelet/pki/kubelet-client-current.pem`, `kubelet-server-current.pem` | 1 year | The kubelet renews them through CSRs at 70 to 90 % of their life (k0s sets `rotateCertificates` and `serverTLSBootstrap`; k0s approves the serving CSRs, the controller manager the client CSRs). A restart of k0s does not renew them. |
| `bedrock-ca` | Secret `cert-manager/bedrock-ca` | 10 years | By hand with `bedrock cert renew-ca`, see [bedrock-ca](#bedrock-ca). |
| OVN TLS (`fabric-tls`) | Secret `kube-system/fabric-tls` | 10 years | By hand, with a new CA (the CA key is not kept). See [fabric-tls](#fabric-tls). |
| Platform certificates (authn, proxy, database CAs and others) | cert-manager `Certificate` objects | Set per Certificate | cert-manager renews them. The alerts `CertManagerCertificate*` watch them. |
| Child cluster etcd certificates (server, peer, API server client) | Secrets `<cluster>-etcd-server`, `<cluster>-etcd-peer`, `<cluster>-apiserver-etcd-client` in the project namespace, three replicas only | 1 year (cfssl default of k0smotron) | k0smotron signs them once. Bedrock deletes them 60 days before, k0smotron signs them again, and Bedrock replaces the etcd and control plane pods one at a time. See [Child clusters](#child-clusters). |
| Child cluster k0s certificates (API server, kubelet client, front proxy, konnectivity) | `/var/lib/k0s/pki` in each control plane pod `kmc-<cluster>-<n>` | 1 year from the start of k0s in the pod | k0s signs them again when the pod starts. Bedrock replaces the pods 60 days before. See [Child clusters](#child-clusters). |
| Child cluster CAs (cluster, front proxy, etcd) | Secrets `<cluster>-ca`, `<cluster>-proxy`, `<cluster>-etcd` | 10 years (cluster-api) | Not renewed. Reported in `status.certificates`. |
| Child cluster admin kubeconfig | Secret `<cluster>-kubeconfig` | 1 year | k0smotron makes it again when its client certificate passed half of its life, at its next reconcile of the cluster. |

The Host series is the earliest expiry among the files of the k0s and
kubelet rows on that host, as the agent reports it in
`Host.status.checks.certificatesNotAfter`. An upgrade refuses a host whose
certificates expire in less than 7 days.

A Bedrock upgrade restarts k0s on every host, which also renews the k0s
certificates of the controllers.

## Automatic renewal of the k0s certificates

k0s 1.36 creates a certificate again at every start of the controller when a
k0s CA signed it (`kubernetes-ca`, `kubernetes-front-proxy-ca`, `etcd-ca`;
`pkg/certificate/manager.go` in k0s). It does not check the date and does not
renew them while it runs. So a restart renews them for another year, and a
controller that runs for a year without a restart loses its API server and
etcd certificates.

The agent of each controller reports
`Host.status.checks.renewableCertificatesNotAfter`: the earliest of these
certificates, not the CAs and not the kubelet certificates. The operator
exports it as `bedrock_certificate_renewable_not_after_timestamp_seconds`.
60 days before it, the operator grants a restart to the controller with the
annotation `bedrock.cloudyfolks.io/certificate-renew`. The agent restarts
`k0scontroller`, waits until the new certificates are on disk and the local
API server and etcd answer `/readyz`, and the next report ends the grant.

The operator grants one controller at a time, and only when:

- the Setting `certificates.auto-renew` is `true` (the default),
- no upgrade runs and no Host holds an authn restart or encryption apply
  grant,
- every controller reports fresh, its Node is `Ready` and its node lease is
  fresh, and every controller reports all etcd members healthy,
- the host is not fenced and is inside its maintenance window, when it has
  one (`Host.spec.maintenanceWindow`),
- the host had no grant in the last 24 hours.

A grant that does not end in 20 minutes expires. The operator writes its time
to `bedrock.cloudyfolks.io/certificate-renew-last` and tries the same host
again one day later. A restart of k0s keeps the pods running (the k0s unit
uses `KillMode=process`). With one controller the API server is away for
the restart, about a minute; give that host a maintenance window.

Watch it:

```
kubectl get hosts -o custom-columns=NAME:.metadata.name,RENEWABLE:.status.checks.renewableCertificatesNotAfter,GRANT:.metadata.annotations.bedrock\.cloudyfolks\.io/certificate-renew,LAST:.metadata.annotations.bedrock\.cloudyfolks\.io/certificate-renew-last
sudo journalctl -u bedrock-agent | grep certificates
```

Turn it off (for example before a planned change):

```
kubectl apply -f - <<YAML
apiVersion: bedrock.cloudyfolks.io/v1alpha1
kind: Setting
metadata:
  name: certificates.auto-renew
spec:
  value: "false"
YAML
```

## Child clusters

The alerts `BedrockClusterCertificateExpiringSoon` (30 days),
`BedrockClusterCertificateExpiresInSevenDays` (7 days) and
`BedrockClusterCertificateRenewalStalled` watch the control plane of every
KubernetesCluster through
`bedrock_cluster_certificate_not_after_timestamp_seconds{namespace,cluster,kind,name}`.
The KubernetesCluster shows the same dates in `status.certificates`: one
entry per Secret and one per control plane pod (`kind: Pod`, the start of
k0s in the pod plus one year).

What k0smotron v2.1.0 does not renew:

- With three replicas, `ensureEtcdCertificates` signs the Secrets
  `<cluster>-etcd-server`, `<cluster>-etcd-peer` and
  `<cluster>-apiserver-etcd-client` once from the etcd CA, with the cfssl
  default of one year (8760h), and makes only a missing Secret again. The
  etcd pods mount them; each control plane pod copies the client certificate
  when it starts.
- k0s in a control plane pod signs its leaf certificates from the cluster
  CAs when it starts, for one year, and not again while it runs. This holds
  for one and for three replicas.

Bedrock renews them 60 days before they expire, one cluster at a time
(Setting `clusters.certificate-auto-renew`, default `true`). It writes each
phase into `status.certificateRenewal` before it acts, so a new operator
leader goes on where the last one stopped:

1. `RenewSecrets` (three replicas): Bedrock deletes the etcd Secrets that
   expire within 60 days, and sets the annotation
   `bedrock.cloudyfolks.io/certificate-renew` on the k0smotron `Cluster`, so
   k0smotron reconciles and signs them again from the same etcd CA (the CA
   does not change, so nothing else has to trust anything new). It waits
   until the three Secrets exist again, and asks again once a minute. It
   starts only while the k0smotron controller is available.
2. `RollEtcd` (three replicas): Bedrock evicts the etcd members that are older
   than the new Secrets, one at a time, and only while all three are ready,
   so two of three, a quorum, always stay. The disruption budget
   `kmc-<cluster>-etcd` (`minAvailable: 2`) refuses an eviction that would
   break it.
3. `RollControlPlane`: Bedrock evicts the control plane pods one at a time.
   With three replicas all three control plane pods and all three etcd
   members must be ready first, and two pods serve the API through the API
   address meanwhile. With one replica the API of the child cluster is away
   for the restart of the pod, about a minute; the workers and their pods
   keep running.

The condition `CertificatesRenewing` is `True` while it runs. When a renewal
is due but waits (the Setting, a cluster that is not ready, another cluster
that renews, k0smotron not available), the condition is `False` with the
reason `RenewalWaiting` and the message says why. Watch it:

```
kubectl get kubernetesclusters -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,PHASE:.status.certificateRenewal.phase,RENEWED:.status.certificatesRenewedAt
kubectl -n <namespace> get kubernetescluster <cluster> -o jsonpath='{range .status.certificates[*]}{.kind}{"\t"}{.name}{"\t"}{.notAfter}{"\n"}{end}'
```

### Renew a child cluster by hand

Use this when the automatic renewal is off or stuck. Set the names first:

```
ns=<namespace>; c=<cluster>
```

With three replicas:

1. Delete the etcd Secrets and ask k0smotron to sign them again. Wait until
   all three exist again:

   ```
   kubectl -n $ns delete secret $c-etcd-server $c-etcd-peer $c-apiserver-etcd-client
   kubectl -n $ns annotate clusters.k0smotron.io $c bedrock.cloudyfolks.io/certificate-renew=$(date -u +%Y-%m-%dT%H:%M:%SZ) --overwrite
   kubectl -n $ns get secret $c-etcd-server $c-etcd-peer $c-apiserver-etcd-client
   kubectl -n $ns get secret $c-etcd-server -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -enddate
   ```

2. Replace the etcd members one at a time. Before each one, all members must
   be healthy:

   ```
   for n in 0 1 2; do
     kubectl -n $ns exec kmc-$c-etcd-0 -c etcd -- etcdctl endpoint health --cluster || break
     kubectl -n $ns delete pod kmc-$c-etcd-$n
     sleep 10
     kubectl -n $ns wait --for=condition=Ready pod/kmc-$c-etcd-$n --timeout=10m || break
   done
   ```

   Run the health check on another member when `kmc-$c-etcd-0` is the one
   that is away.

3. Replace the control plane pods one at a time:

   ```
   for n in 0 1 2; do
     kubectl -n $ns delete pod kmc-$c-$n
     sleep 10
     kubectl -n $ns wait --for=condition=Ready pod/kmc-$c-$n --timeout=10m || break
   done
   ```

With one replica, only replace the control plane pod (the API is away for
about a minute): `kubectl -n $ns delete pod kmc-$c-0`.

## Find the certificate

On the host of the alert:

```
sudo sh -c 'for f in /var/lib/k0s/pki/*.crt /var/lib/k0s/pki/etcd/*.crt /var/lib/kubelet/pki/kubelet-client-current.pem /var/lib/kubelet/pki/kubelet-server-current.pem; do
  [ -f "$f" ] && printf "%s  %s\n" "$(openssl x509 -noout -enddate -in "$f" | cut -d= -f2)" "$f"
done' | sort -k4,4n -k1,1M -k2,2n
```

For a Secret:

```
kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -enddate
kubectl -n kube-system get secret fabric-tls -o jsonpath='{.data.cert}' | base64 -d | openssl x509 -noout -enddate
```

## k0s and kubelet certificates

Do one host at a time. Do not restart a second controller before the first
is back and etcd is healthy.

1. Check that etcd is healthy on the other controllers and that no upgrade
   runs:

   ```
   kubectl get hosts -o custom-columns=NAME:.metadata.name,ETCD:.status.checks.etcdHealthy
   kubectl get cluster -o jsonpath='{.items[0].status.phase}{"\n"}'
   ```

2. Restart k0s on the host. On a controller:

   ```
   sudo systemctl restart k0scontroller
   ```

   On a worker: `sudo systemctl restart k0sworker`.

3. Wait until the Node is `Ready` and, on a controller, the Host reports
   `etcdHealthy: true` again. Then list the dates again (see above).

4. k0s signs every certificate of its CAs again at start. If one still has
   the old date, a CA other than the k0s CAs signed it, and k0s keeps it.
   Find its issuer (`openssl x509 -noout -issuer -in <file>`).

   If the kubelet client certificate does not renew, check the kubelet log
   (`journalctl -u k0sworker -u k0scontroller | grep -i certificate`) and
   approve pending CSRs (`kubectl get csr`).

5. The alert resolves at the next agent report (at most one report interval).

## Renew a CA with its key

A new CA with a new key breaks every client that trusts the old one. So
Bedrock renews a CA with the key it already has: `bedrock cert renew-ca`
signs a new certificate with the same subject, key and subject key ID, a new
serial and a new end date. Then:

- every certificate the CA signed before verifies against the renewed CA
  certificate, also after the old one expired;
- every certificate signed after the renewal verifies against the old CA
  certificate while that one is valid.

Nothing breaks during the change. Clients only need the renewed CA
certificate before the old one expires. Plan it about a year ahead.

## k0s CAs

The three k0s CAs sign the API server, etcd, the front proxy and every
kubelet. Every controller has the same CA keys. Every host has the cluster
CA in the kubelet kubeconfig `/var/lib/k0s/kubelet.conf`.

1. Check the dates, the etcd health, and that no upgrade runs. Turn the
   automatic restarts off for the change, and take a backup:

   ```
   sudo openssl x509 -noout -enddate -in /var/lib/k0s/pki/ca.crt
   kubectl get hosts -o custom-columns=NAME:.metadata.name,ETCD:.status.checks.etcdHealthy
   kubectl get cluster -o jsonpath='{.items[0].status.phase}{"\n"}'
   kubectl apply -f - <<YAML
   apiVersion: bedrock.cloudyfolks.io/v1alpha1
   kind: Setting
   metadata:
     name: certificates.auto-renew
   spec:
     value: "false"
   YAML
   ```

   Take an etcd snapshot as in [Backup](../backup.md).

2. On one controller, renew the three CA certificates in place:

   ```
   sudo bedrock cert renew-ca
   ```

   It copies the old certificates to `/var/lib/bedrock/ca-backup/<time>/`,
   writes the new ones, keeps the keys, and puts the new cluster CA into
   `/var/lib/k0s/kubelet.conf` and `/var/lib/k0s/pki/admin.conf`. It refuses
   to run without the CA keys (on a worker).

3. Pack the new certificates and copy them to every other host:

   ```
   sudo tar -C /var/lib/k0s/pki -czf /root/k0s-ca.tgz ca.crt front-proxy-ca.crt etcd/ca.crt
   ```

   On each other host (controllers and workers):

   ```
   sudo mkdir -p /root/k0s-ca && sudo tar -C /root/k0s-ca -xzf /root/k0s-ca.tgz
   sudo bedrock cert install-ca --from /root/k0s-ca
   ```

   `install-ca` replaces the CA files that the host has and the CA data of
   `kubelet.conf` and `admin.conf`, after it checked that the new
   certificate has the key and subject of the old one. It refuses another
   CA. A second run changes nothing.

4. Restart k0s, one host at a time. First the controllers, the one of step
   2 first:

   ```
   sudo systemctl restart k0scontroller
   kubectl get hosts -o custom-columns=NAME:.metadata.name,ETCD:.status.checks.etcdHealthy
   ```

   Wait until the Node is `Ready` and every controller reports
   `etcdHealthy: true`, then do the next one. Then the workers
   (`sudo systemctl restart k0sworker`). The restarts also sign the k0s
   certificates again with the new CA certificate.

5. Check:

   ```
   sudo openssl x509 -noout -enddate -in /var/lib/k0s/pki/ca.crt
   kubectl -n default get configmap kube-root-ca.crt -o jsonpath='{.data.ca\.crt}' | openssl x509 -noout -enddate
   kubectl -n kube-system get configmap extension-apiserver-authentication -o jsonpath='{.data.requestheader-client-ca-file}' | openssl x509 -noout -enddate
   ```

   The controller manager publishes the new CA to `kube-root-ca.crt` in
   every namespace, so pods get it through their service account volume.

6. Give the new `/var/lib/k0s/pki/ca.crt` to every client outside the
   cluster that has the old one: copied admin kubeconfigs, CI systems.
   Create new join tokens (`bedrock token create`); old tokens carry the old
   CA. The old certificate keeps working until its end date.

7. Turn the automatic restarts on again (`value: "true"`) and remove
   `/root/k0s-ca*`.

To go back, copy the files from `/var/lib/bedrock/ca-backup/<time>/` back
and restart k0s the same way. The key is the same, so the old and the new
certificate are interchangeable.

## bedrock-ca

`bedrock-ca` signs the platform certificates through cert-manager. Renew it
with its key, on a host with `bedrock` and `kubectl`:

```
dir=$(mktemp -d) && cd "$dir"
kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.tls\.crt}' | base64 -d > ca.crt
kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.tls\.key}' | base64 -d > ca.key
bedrock cert renew-ca --cert ca.crt --key ca.key --out renewed.crt
cert=$(base64 -w0 renewed.crt)
kubectl -n cert-manager patch secret bedrock-ca --type merge -p "{\"data\":{\"tls.crt\":\"$cert\",\"ca.crt\":\"$cert\"}}"
cd / && rm -rf "$dir"
cmctl renew --all -A
```

`cmctl renew` makes cert-manager issue the platform certificates again, so
their Secrets carry the renewed CA in `ca.crt`. Give the renewed CA to the
external clients that trust the old one (browsers with the platform CA,
database clients) before the old one expires.

## fabric-tls

Bedrock does not keep the key of the OVN CA, so it cannot be renewed with
its key: the change needs a new CA and briefly stops OVN control traffic.
`fabric-tls` holds the CA, certificate and key that OVN uses between
`ovn-central`, `ovs-ovn` and the Fabric controller. The pods reload a
changed Secret by themselves. All members use the same CA, so replace the
whole Secret at once. While kubelets copy the new files (up to about a
minute), OVN connections between old and new files fail: the data plane
keeps its flows, but no network change applies. Do it in a maintenance
window.

```
dir=$(mktemp -d) && cd "$dir"
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj /CN=ovn-ca -keyout ca.key -out cacert
openssl req -newkey rsa:2048 -nodes -subj /CN=ovn -keyout key -out cert.csr
printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth,clientAuth\n' > ext
openssl x509 -req -in cert.csr -CA cacert -CAkey ca.key -CAcreateserial -days 3650 -extfile ext -out cert
kubectl -n kube-system create secret generic fabric-tls --from-file=cacert --from-file=cert --from-file=key \
  --dry-run=client -o yaml | kubectl apply -f -
cd / && rm -rf "$dir"
```

Then check the raft status of `ovn-central` (see
[Restore the OVN databases](restore-ovn.md), step 7) and that every chassis
is connected (`ovn-sbctl --no-leader-only show`).
