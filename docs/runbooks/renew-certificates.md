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
| OVN certificate (`fabric-tls`) | Secret `kube-system/fabric-tls` (`cert`, `key`) | 2 years | By the operator, 14 months before, from the kept OVN CA. See [fabric-tls](#fabric-tls). |
| OVN CA | Secret `bedrock-pki/fabric-tls-ca`, copied into `fabric-tls` (`cacert`) | 10 years | By the operator, with its key, 2 years before. A cluster made before Bedrock kept the key moves to a new CA in three steps. |
| Platform certificates (authn, proxy, database CAs and others) | cert-manager `Certificate` objects | Set per Certificate | cert-manager renews them. The alerts `CertManagerCertificate*` watch them. |
| Child cluster etcd certificates (server, peer, API server client) | Secrets `<cluster>-etcd-server`, `<cluster>-etcd-peer`, `<cluster>-apiserver-etcd-client` in the project namespace, three replicas only | 1 year (cfssl default of k0smotron) | k0smotron signs them once. Bedrock deletes them 60 days before, k0smotron signs them again, and Bedrock replaces the etcd and control plane pods one at a time. See [Child clusters](#child-clusters). |
| Child cluster k0s certificates (API server, kubelet client, front proxy, konnectivity) | `/var/lib/k0s/pki` in each control plane pod `kmc-<cluster>-<n>` | 1 year from the start of k0s in the pod | k0s signs them again when the pod starts. Bedrock replaces the pods 60 days before. See [Child clusters](#child-clusters). |
| Child cluster CAs (cluster, front proxy, etcd) | Secrets `<cluster>-ca`, `<cluster>-proxy`, `<cluster>-etcd` | 10 years (cluster-api) | Not renewed. Reported in `status.certificates`. |
| Child cluster admin kubeconfig | Secret `<cluster>-kubeconfig` | 1 year | k0smotron makes it again when its client certificate passed half of its life, at its next reconcile of the cluster. |

The Host series is the earliest expiry among the files of the k0s and
kubelet rows on that host, as the agent reports it in
`Host.status.checks.certificatesNotAfter`.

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

With such a grant the operator also changes
[the webhook bearer](../authn.md#the-webhook-bearer) of the API servers,
at most once in 30 days. That change needs no restart.

The operator grants one controller at a time, and only when:

- the Setting `certificates.auto-renew` is `true` (the default),
- no Host holds an authn restart or encryption apply grant,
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
apiVersion: platform.cloudyfolks.io/v1alpha1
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
   `bedrock.cloudyfolks.io/etcd-certificates-requested` on the etcd
   StatefulSet `kmc-<cluster>-etcd`, so k0smotron reconciles and signs them
   again from the same etcd CA (the CA does not change, so nothing else has
   to trust anything new). It waits until the three Secrets exist again,
   and asks again once a minute. It starts only while the k0smotron
   controller is available. No pod restarts in this phase.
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

So each pod restarts once: the etcd members in `RollEtcd`, then the control
plane pods in `RollControlPlane`. Both roll phases also wait while the
StatefulSet controller rolls out a new revision of either StatefulSet
(`currentRevision` differs from `updateRevision`), since it deletes pods
without the disruption budget; the message then says "rolls out a new
revision".

Do not annotate or label the k0smotron `Cluster` to make k0smotron
reconcile: k0smotron v2.1.0 copies every annotation of the `Cluster` into
the pod template of the control plane, so the change rolls the control
plane through the StatefulSet controller, around the disruption budget and
the phases above. It copies the labels into the selector of the
StatefulSet as well, which cannot change. Bedrock before round 3 did
this with the annotation `bedrock.cloudyfolks.io/certificate-renew`; a
cluster renewed by that version keeps the annotation on its `Cluster` and
in its pod template. Leave it there: it changes nothing anymore, and
removing it rolls the control plane once.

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

1. Delete the etcd Secrets and ask k0smotron to sign them again through the
   etcd StatefulSet (not the k0smotron `Cluster`, see above). Wait until all
   three exist again:

   ```
   kubectl -n $ns delete secret $c-etcd-server $c-etcd-peer $c-apiserver-etcd-client
   kubectl -n $ns annotate statefulset kmc-$c-etcd bedrock.cloudyfolks.io/etcd-certificates-requested=$(date -u +%Y-%m-%dT%H:%M:%SZ) --overwrite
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

1. Check that etcd is healthy on the other controllers:

   ```
   kubectl get hosts -o custom-columns=NAME:.metadata.name,ETCD:.status.checks.etcdHealthy
   kubectl get cluster.platform.cloudyfolks.io -o jsonpath='{.items[0].status.phase}{"\n"}'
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
kubelet. Every controller has the same cluster and etcd CA keys: a joining
controller gets them from the first one. The front proxy CA is not shared:
each controller makes its own (same subject, another key). Every host has
the cluster CA in the kubelet kubeconfig `/var/lib/k0s/kubelet.conf`.

1. Check the dates, and the etcd health. Turn the
   automatic restarts off for the change, and take a backup:

   ```
   sudo openssl x509 -noout -enddate -in /var/lib/k0s/pki/ca.crt
   kubectl get hosts -o custom-columns=NAME:.metadata.name,ETCD:.status.checks.etcdHealthy
   kubectl get cluster.platform.cloudyfolks.io -o jsonpath='{.items[0].status.phase}{"\n"}'
   kubectl apply -f - <<YAML
   apiVersion: platform.cloudyfolks.io/v1alpha1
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
   CA. On another controller it renews the controller's own front proxy CA
   with its own key, until the same date, and says so. A second run
   changes nothing.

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
database clients) before the old one expires. In the `SelfSigned` mode, each
kubeconfig for `api.<host>` carries this CA too: users download their
kubeconfig again, and tools with an API token get the renewed CA.

## fabric-tls

`fabric-tls` (namespace `kube-system`) holds the CA (`cacert`), the
certificate (`cert`) and the key (`key`) that OVN uses between `ovn-central`,
`ovs-ovn` and the Fabric controller. Bedrock keeps the key of the OVN CA in
the Secret `bedrock-pki/fabric-tls-ca`. No Bedrock role grants access to the
namespace `bedrock-pki`; the operator and the cluster-wide Secret readers
(cluster admins, Fabric, k0smotron, KubeVirt, CDI) can read it.

The members reload changed files without a restart of the pod (Fabric
`fabric-tls-reload.sh`, every 5 seconds once the kubelet updated the files):
`ovn-central` sets the new files on its two database servers, which drop
and reopen their connections, and restarts northd; `ovs-ovn` restarts
ovn-controller inside the pod, which brings back its flows. The Fabric
controller reads the files at each connection. After a reload, each pod
writes the hash of the three files to `/tmp/fabric-central-tls.hash`
(ovn-central) or `/tmp/fabric-tls.hash` (ovs-ovn).

Lifetimes: the CA lives 10 years and the operator signs it again for the
same key 2 years before it ends. The certificate lives 2 years and the
operator renews it 14 months before, so about once a year. The certificate
and its key are on every node: a 2-year certificate limits a leak, and a
yearly renewal restarts each ovn-controller once a year. Bedrock turns off
the rotation of the Fabric controller (`networking.kubeOvnTlsRotationInterval:
"0"`), which would replace the whole Secret with a new CA at half of the life
of the certificate.

The Setting `network.ovn-tls-auto-renew` (default `true`) turns the renewal
off. The metrics `bedrock_ovn_tls_ca_key_kept` and
`bedrock_ovn_tls_certificate_not_after_timestamp_seconds{certificate="leaf|ca"}`
and the alerts BedrockOVNTLSCAKeyMissing, BedrockOVNTLSRotationStalled and
BedrockOVNTLSRenewalStalled watch it.

```
kubectl -n kube-system get secret fabric-tls -o jsonpath='{.data.cert}' | base64 -d | openssl x509 -noout -issuer -enddate
kubectl -n bedrock-pki get secret fabric-tls-ca -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -subject -enddate
kubectl -n bedrock-pki get secret fabric-tls-ca -o jsonpath='{.metadata.annotations}{"\n"}'
```

### CA rotation of an older cluster

A cluster made before Bedrock kept the key has a CA without a kept key. The
operator moves it to a new CA, whose key it keeps, in three steps, once
every OVN pod is ready. The annotation
`bedrock.cloudyfolks.io/ovn-ca-rotation` of `bedrock-pki/fabric-tls-ca` holds
the step, so a restarted operator goes on where it was:

1. `TrustBoth`: `cacert` holds the old and the new CA. `cert` and `key` stay.
2. `NewLeaf`: `cert` and `key` come from the new CA. Every member trusts
   both CAs, so a member with the old files and one with the new files
   still connect.
3. `NewCAOnly`: `cacert` holds only the new CA.

Before each next step, the operator reads the hash of the files in every
pod of `ovn-central`, `ovs-ovn`, `ovs-ovn-dpdk` and `fabric-controller` and
waits until all of them loaded the files of the step. A pod that does not
reload holds the rotation (BedrockOVNTLSRotationStalled); delete it, it
starts with the current files.

### By hand

With the Setting `network.ovn-tls-auto-renew` `false`, the same three steps
by hand. Wait after each step until every pod loaded the files: compare the
hash of the Secret with the hash in each pod.

```
dir=$(mktemp -d) && cd "$dir"
kubectl -n kube-system get secret fabric-tls -o jsonpath='{.data.cacert}' | base64 -d > old-cacert
openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj /CN=ovn-ca \
  -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign,cRLSign \
  -keyout ca.key -out ca.crt
kubectl create namespace bedrock-pki --dry-run=client -o yaml | kubectl apply -f -
kubectl -n bedrock-pki create secret tls fabric-tls-ca --cert=ca.crt --key=ca.key --dry-run=client -o yaml | kubectl apply -f -

# The hash every pod writes once it loaded the files.
want() { for f in cacert cert key; do kubectl -n kube-system get secret fabric-tls -o jsonpath="{.data.$f}" | base64 -d > "s-$f"; \
  printf '%s  /var/run/tls/%s\n' "$(sha256sum < "s-$f" | cut -d' ' -f1)" "$f"; done | sha256sum | cut -d' ' -f1; }
check() { echo "want $(want)"; \
  for p in $(kubectl -n kube-system get pod -l app=ovn-central -o name); do echo "$p $(kubectl -n kube-system exec "$p" -c ovn-central -- cat /tmp/fabric-central-tls.hash)"; done; \
  for p in $(kubectl -n kube-system get pod -l 'app in (ovs,ovs-dpdk)' -o name); do echo "$p $(kubectl -n kube-system exec "$p" -c openvswitch -- cat /tmp/fabric-tls.hash)"; done; \
  for p in $(kubectl -n kube-system get pod -l app=fabric-controller -o name); do echo "$p $(kubectl -n kube-system exec "$p" -c fabric-controller -- sh -c 'sha256sum /var/run/tls/cacert /var/run/tls/cert /var/run/tls/key | sha256sum')"; done; }

# Step 1: trust both CAs.
cat old-cacert ca.crt > both
kubectl -n kube-system patch secret fabric-tls --type merge -p "{\"data\":{\"cacert\":\"$(base64 -w0 both)\"}}"
check   # repeat until every pod shows the wanted hash

# Step 2: a new certificate from the new CA.
openssl req -newkey rsa:2048 -nodes -subj /CN=ovn -keyout key -out cert.csr
printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth,clientAuth\n' > ext
openssl x509 -req -in cert.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 730 -extfile ext -out cert
kubectl -n kube-system patch secret fabric-tls --type merge -p "{\"data\":{\"cert\":\"$(base64 -w0 cert)\",\"key\":\"$(base64 -w0 key)\"}}"
check

# Step 3: trust only the new CA.
kubectl -n kube-system patch secret fabric-tls --type merge -p "{\"data\":{\"cacert\":\"$(base64 -w0 ca.crt)\"}}"
check
cd / && rm -rf "$dir"
```

Then check the raft status of `ovn-central` (see
[Restore the OVN databases](restore-ovn.md), step 7) and that every chassis
is connected (`ovn-sbctl --no-leader-only show`). Set the Setting back to
`true`: with the kept key, the operator renews the certificate from now on.
