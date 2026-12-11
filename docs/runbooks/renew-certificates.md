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
| k0s CAs (cluster, etcd, front proxy) | `/var/lib/k0s/pki/ca.crt`, `etcd/ca.crt`, `front-proxy-ca.crt` | 10 years | By hand. Not covered here. |
| k0s control-plane certificates (API server, etcd peer and server, kubelet client of the API server, front proxy client, konnectivity, scheduler, controller manager, admin) | `/var/lib/k0s/pki/*.crt`, `/var/lib/k0s/pki/etcd/*.crt` | 1 year (`spec.api.ca.certificatesExpireAfter`) | k0s signs them again at every start of the controller. Bedrock restarts k0s 60 days before they expire, one controller at a time. |
| Kubelet client and serving certificates | `/var/lib/kubelet/pki/kubelet-client-current.pem`, `kubelet-server-current.pem` | 1 year | The kubelet renews them through CSRs at 70 to 90 % of their life (k0s sets `rotateCertificates` and `serverTLSBootstrap`; k0s approves the serving CSRs, the controller manager the client CSRs). A restart of k0s does not renew them. |
| `bedrock-ca` | Secret `cert-manager/bedrock-ca` | 10 years | By hand. See below. |
| OVN TLS (`fabric-tls`) | Secret `kube-system/fabric-tls` | 10 years | By hand. See below. |
| Platform certificates (authn, proxy, database CAs and others) | cert-manager `Certificate` objects | Set per Certificate | cert-manager renews them. The alerts `CertManagerCertificate*` watch them. |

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

## bedrock-ca

`bedrock-ca` signs the platform certificates through cert-manager. Bedrock
creates it once with a 10-year lifetime and does not renew it. A new CA
makes every client that pinned the old one fail, so plan the change:

1. Create a new CA key pair (`openssl req -x509 -newkey rsa:4096 -days 3650
   -nodes -subj "/CN=Bedrock CA"`).
2. Replace `tls.crt` and `tls.key` of the Secret `cert-manager/bedrock-ca`.
3. Renew all Certificates of the issuer: `cmctl renew --all -A`.
4. Restart the components that read the CA bundle (authn proxy, panel,
   database clients) and give the new CA to external clients.

## fabric-tls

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
