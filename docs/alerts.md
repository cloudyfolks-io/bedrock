# Alerts

Each alert of Bedrock has a `runbook_url` that points to a section of this page. The section name is the alert name.

## Alert receivers

Alertmanager sends nothing until you set a receiver. With no receiver every alert goes to the receiver `null`. `bedrock init` prints a warning, and the Cluster has the condition `AlertReceiverConfigured` with the status `False` and the reason `NoReceiver` until a receiver is set:

```
kubectl get cluster cluster -o jsonpath='{.status.conditions[?(@.type=="AlertReceiverConfigured")]}'
```

Bedrock has two kinds of receivers. You can use both together.

- Webhooks: `alertmanager.webhook-url`, and optionally `alertmanager.critical-webhook-url` and `alertmanager.warning-webhook-url`. See [Addons](addons.md).
- Mail: critical and warning alerts go to `alertmanager.email-to`. Set all of these Settings:

  | Setting | Value |
  |---|---|
  | `alertmanager.email-to` | Mail addresses, separated by commas. |
  | `alertmanager.smtp-smarthost` | The SMTP server as `host:port`, for example `smtp.example.com:587`. |
  | `alertmanager.smtp-from` | The sender address. |
  | `alertmanager.smtp-credentials-secret` | Optional. A Secret in `bedrock-system` with the keys `username` and `password`. |
  | `alertmanager.smtp-require-tls` | `true` (default) requires STARTTLS. |

  ```
  kubectl -n bedrock-system create secret generic smtp-login --from-literal=username=bedrock --from-literal=password='...'
  kubectl patch setting alertmanager.smtp-smarthost --type merge -p '{"spec":{"value":"smtp.example.com:587"}}'
  kubectl patch setting alertmanager.smtp-from --type merge -p '{"spec":{"value":"bedrock@example.com"}}'
  kubectl patch setting alertmanager.smtp-credentials-secret --type merge -p '{"spec":{"value":"smtp-login"}}'
  kubectl patch setting alertmanager.email-to --type merge -p '{"spec":{"value":"ops@example.com"}}'
  ```

  The Setting `alertmanager.email-to` has the condition `AlertmanagerEmail`. It is `False` with the reason `Incomplete` while a value is missing or invalid, and `False` with `CredentialsUnreadable` when the Secret cannot be read. The mail route runs before the webhook routes and lets them run too. The `legacy` routing profile ignores the mail Settings.

Test the route: `kubectl -n monitoring port-forward svc/kube-prometheus-stack-alertmanager 9093` and post a test alert with `amtool alert add BedrockTest severity=warning --alertmanager.url=http://127.0.0.1:9093`.

Alerts with the label `purpose="reboot-gate"` go to `null` on purpose: they only hold kured back (see [Maintenance](maintenance.md)).

## Ceph

The rules are in the PrometheusRule `bedrock-ceph`. Bedrock turns on the monitoring of the CephCluster, so Rook creates the ServiceMonitor for the mgr. The OSD usage limit of 40 percent keeps the loss of one OSD survivable with two OSDs on each host: the data of the lost OSD goes to the other OSD of the host, which then has about twice the usage.

### CephMetricsAbsent

Check that the pod rook-ceph-mgr runs and that the ServiceMonitor rook-ceph-mgr exists in the namespace rook-ceph. Check the target in the Prometheus targets page.

### CephHealthError

Run `ceph health detail` in the rook-ceph toolbox or with `kubectl -n rook-ceph exec` in the operator pod. Fix the first listed check. The other Ceph alerts name the most common causes.

### CephHealthWarning

Run `ceph health detail` and fix the listed checks. Muted checks do not show here.

The label `checks` is `host-down` when every active check is one that a host that is down explains: `OSD_DOWN`, `OSD_HOST_DOWN`, `PG_DEGRADED`, `MON_DOWN` and `OSD_FLAGS` (a `noout` flag of an OSD). Any other check makes it `other`. While a host is in maintenance, Alertmanager holds the alert with `checks="host-down"` (see [BedrockHostInMaintenance](#bedrockhostinmaintenance)). When the label changes, the 30 minutes start again.

### CephMonQuorumAtRisk

One alert for each monitor out of the quorum, with the labels `ceph_daemon` and `host`. The `host` is the Node of the Rook pod of the monitor (`kube_pod_info` of `rook-ceph-mon-<id>-*` in `rook-ceph`, recorded as `bedrock:ceph_mon_host:info`). While the pod is `Pending` without a Node (the monitor of a host in maintenance: Rook pins it to its host, which is cordoned), `host` stays the Node of its last scheduled pod. A monitor without any pod (Rook scaled its Deployment to 0 during a failover, or removed it) has no `host`, and its alert still fires. Find the monitor with `ceph quorum_status`. Check the pod rook-ceph-mon-* and its host. Do not restart other monitors until the first one is back. Alertmanager holds the alert of the host in maintenance.

**Known upstream issue.** The alert does not use the `hostname` of `ceph_mon_metadata`: after a monitor replacement (a Rook failover, a host removal) the active Ceph mgr can export the hostnames of the monitors in the old rank order until the mgr restarts (Ceph 20.2.4; seen on the lab: `mon.c` and `mon.d` swapped, so the alert of the monitor of a host in maintenance named another host and escaped the inhibition). `ceph mon metadata` is right. To make the mgr metadata right again, for dashboards that read it, run `ceph mgr fail` once.

### CephMonQuorumLost

Bring back the monitor hosts first. If the hosts are lost, use the Rook disaster recovery guide for the monitor quorum.

### CephOSDDown

The label `host` is the `hostname` of `ceph_osd_metadata` (the mgr reads the metadata of an OSD again each time the OSD starts, so it follows an OSD to another host, unlike the monitor metadata of [CephMonQuorumAtRisk](#cephmonquorumatrisk)); Alertmanager holds the alert of the host in maintenance. Check the pod rook-ceph-osd-* and the disk of the host. If the disk failed, replace it. Check the usage rule CephOSDUsageAboveOneLossLimit first: a full sibling OSD makes the recovery fail.

### CephOSDNearFull

Free space or add OSDs. Find the OSDs with `ceph osd df`. Do not wait for backfillfull.

### CephOSDBackfillFull

Free space at once or add OSDs. Find the OSDs with `ceph osd df`.

### CephOSDFull

Delete data or add OSDs. If you must write at once, raise the full ratio with `ceph osd set-full-ratio` by a small step and revert it after the cleanup.

### CephOSDUsageAboveOneLossLimit

Free space or add OSDs or hosts until all OSDs are below 40 percent. The limit assumes two OSDs for each host and the default ratios. With more OSDs for each host, the safe limit is higher.

### CephPoolNearQuota

Raise the quota with `ceph osd pool set-quota <pool> max_bytes <bytes>` or delete data. Find the owner of the pool in `ceph osd pool ls detail`.

### CephPGsNotClean

Run `ceph pg dump_stuck` and `ceph health detail`. Check for down OSDs, full OSDs and a recovery that is slow. Alertmanager holds the alert while a host is in maintenance.

### CephPGsNotActive

Run `ceph pg dump_stuck inactive` and `ceph health detail`. Bring back the OSDs that hold the PGs. Check the nearfull and full alerts.

### CephSlowOps

Run `ceph health detail` to find the OSDs. Check the disk and the network of those hosts. Restart the OSD only after you find the cause.

## Bedrock operator and upgrades

The operator exposes metrics on port 8080. The PodMonitor `bedrock-operator` scrapes them. The operator also exports the conditions of Cluster, Host and NodeUpgrade as the series `bedrock_condition_status`, `bedrock_cluster_phase` and `bedrock_nodeupgrade_step_failed`.

### BedrockOperatorDown

Check `kubectl -n bedrock-system get pods` and the logs of the deployment bedrock-operator. Check the PodMonitor bedrock-operator in the namespace monitoring.

### BedrockOperatorNoLeader

Read the lease with `kubectl -n bedrock-system get lease bedrock-operator -o yaml`. Check the logs of the operator for errors from the leader election. Restart the pod when the holder does not exist.

### BedrockReconcileErrors

Read the logs of the deployment bedrock-operator and filter for the controller name. Fix the cause that the log names.

### BedrockUpgradeFailed

Read `kubectl get cluster cluster -o yaml` for status.upgrade.message and status.upgrade.failedPhase. Fix the cause. Then set spec.upgrade.action to resume or abort. See the upgrade guide.

### BedrockUpgradeStuck

Read status.upgrade.message of the Cluster and the NodeUpgrade objects. Check the agent logs on the host that the message names.

### BedrockUpgradeBlocked

Read the message of the condition. Fix the preflight failure that it names. The upgrade starts again by itself.

### BedrockNodeUpgradeStepFailed

Read the message of the step in `kubectl get nodeupgrade -o yaml`. Read the journal of bedrock-agent on the node. Fix the cause. The upgrade retries or you resume it.

### BedrockNodeUpgradeStepRetrying

Read the message of the step and the journal of bedrock-agent on the node. A step that retries is not healthy even if it later passes.

## Bedrock conditions

The operator exports one series for each condition. The series `TenantLegsGuarded` exists only when `spec.tenantLegs` is set.

### BedrockClusterConditionFalse

Read the message of the condition in `kubectl get cluster cluster -o yaml`. Fix the part that the type names.

### BedrockTenantLegsUnguarded

Read the message of the condition. It lists the hosts without the guard. Check the condition ManagementApplied on those hosts.

### BedrockNodePortsUnscoped

Read the message of the condition. Check the k0s configuration and the agent logs on the hosts.

### BedrockEncryptionRotationStalled

Read status.encryption of the Cluster. Do not delete the old key. See the secrets at rest guide.

### BedrockClusterDegraded

Read the message of the condition and status.components of the Cluster. Fix the component that is Degraded.

### BedrockHostConditionFalse

Read the message in `kubectl get host <name> -o yaml`. Read the journal of bedrock-agent on the host.

## Certificates

cert-manager exposes the certificate series. The alerts do not cover the CA of k0s and the client certificates of the API server. The stock rule `KubeClientCertificateExpiration` covers the API server.

### CertManagerCertificateNotReady

Run `kubectl describe certificate` and read the events of the CertificateRequest and the Order. Check DNS and the egress of the issuer.

### CertManagerCertificateExpiringSoon

Find why cert-manager does not renew. Read the events of the Certificate. Renew by hand with `cmctl renew` when the cause is fixed.

### CertManagerCertificateExpiresInThreeDays

Renew it at once with `cmctl renew` or replace the Secret by hand. Then fix the renewal.

### BedrockCertificateExpiringSoon

A certificate that cert-manager does not renew expires in less than 30 days. `kind="Host"` is a k0s or kubelet certificate on that host. The k0s certificates of a controller renew on their own 60 days before (see BedrockCertificateRenewalStalled); when this alert fires for a Host, either that renewal is stuck, a kubelet certificate does not rotate, or a k0s CA expires. `kind="Secret"` is `bedrock-ca` or `fabric-tls`. See [Renew certificates](runbooks/renew-certificates.md).

### BedrockCertificateExpiresInSevenDays

The same as BedrockCertificateExpiringSoon, with less than 7 days left. Upgrades already refuse the host. Renew now: see [Renew certificates](runbooks/renew-certificates.md).

### BedrockCertificateRenewalStalled

The operator restarts k0s on a controller 60 days before its k0s certificates expire, one controller at a time, and k0s signs them again for a year. 15 days later they still expire in less than 45 days. Find what holds it:

- The Setting `certificates.auto-renew` is `false`.
- etcd is not healthy on every controller, a controller Node is not `Ready`, or a controller agent does not report (`kubectl get hosts`).
- An upgrade runs, or another restart grant (authn, encryption) holds.
- The host has a maintenance window that has not opened.
- The last try failed: the Host has the annotation `bedrock.cloudyfolks.io/certificate-renew-last`, and the operator tries again one day later. Read the agent log on the host (`journalctl -u bedrock-agent | grep certificates`).

To renew at once, restart k0s by hand: see [Renew certificates](runbooks/renew-certificates.md).

### BedrockClusterCertificateExpiringSoon

A control plane certificate of a KubernetesCluster expires in less than 30 days. `kind="Secret"` is an etcd Secret of k0smotron (`<cluster>-etcd-server`, `-etcd-peer`, `-apiserver-etcd-client`), `kind="Pod"` the k0s certificates of a control plane pod, `kind="CA"` a CA Secret of the cluster (10 years). Bedrock renews the first two 60 days before (see BedrockClusterCertificateRenewalStalled). A CA is not renewed. See [Renew certificates](runbooks/renew-certificates.md#child-clusters).

### BedrockClusterCertificateExpiresInSevenDays

The same as BedrockClusterCertificateExpiringSoon, with less than 7 days left. When an etcd certificate expires, the etcd members of the child cluster stop talking to each other and to the API server. Renew now by hand: see [Renew certificates](runbooks/renew-certificates.md#child-clusters).

### BedrockClusterCertificateRenewalStalled

Bedrock renews the control plane certificates of a KubernetesCluster 60 days before they expire, one cluster at a time, but a certificate still expires in less than 45 days, or a phase of the renewal runs for more than 2 hours. Read the condition and the renewal of the cluster:

```
kubectl -n <namespace> get kubernetescluster <cluster> -o jsonpath='{.status.conditions[?(@.type=="CertificatesRenewing")]}{"\n"}{.status.certificateRenewal}{"\n"}'
```

- The Setting `clusters.certificate-auto-renew` is `false`.
- The cluster is not ready, or another cluster renews (the message names it).
- The k0smotron controller does not run (`kubectl -n k0smotron get deploy k0smotron-controller-manager`), so the etcd Secrets are not signed again.
- A pod does not come back ready, so the next one waits: check the pods `kmc-<cluster>-etcd-<n>` and `kmc-<cluster>-<n>`.

### BedrockOVNTLSCAKeyMissing

The certificate in `kube-system/fabric-tls` is not signed by the CA whose key Bedrock keeps in `bedrock-pki/fabric-tls-ca`, so the certificate cannot be renewed. A cluster made before Bedrock kept the key moves to a new CA in three steps; see [Renew certificates](runbooks/renew-certificates.md#fabric-tls). The rotation waits until every pod of ovn-central, ovs-ovn and fabric-controller is ready and no upgrade runs:

```
kubectl -n bedrock-system logs deploy/bedrock-operator | grep ovn-tls
kubectl get setting network.ovn-tls-auto-renew -o jsonpath='{.spec.value}{"\n"}'
```

### BedrockOVNTLSRotationStalled

A step of the OVN CA rotation waits for more than 2 hours until every OVN member loaded the files of the step. The operator log (`ovn-tls`) names the pod. Check that the pod runs and that its reload worked:

```
kubectl -n bedrock-pki get secret fabric-tls-ca -o jsonpath='{.metadata.annotations}{"\n"}'
kubectl -n kube-system exec <ovs-ovn pod> -c openvswitch -- cat /tmp/fabric-tls.hash
kubectl -n kube-system exec <ovn-central pod> -c ovn-central -- cat /tmp/fabric-central-tls.hash
```

A pod that does not reload the files can be deleted: it starts with the current files.

### BedrockOVNTLSRenewalStalled

Bedrock renews the OVN certificate 14 months before it expires, but it expires in less than 13 months. Check the Setting `network.ovn-tls-auto-renew`, the alert BedrockOVNTLSCAKeyMissing and the operator log (`ovn-tls`).

## Backup

The agent on each controller host writes the file `/var/lib/node_exporter/textfile_collector/bedrock_etcd_snapshot.prom`. The node exporter reads it with the textfile collector.

### BedrockEtcdSnapshotFailing

Read the journal of bedrock-agent on the host for the line `agent: etcd snapshot`. Check the free disk space of /var/lib/bedrock/backups and the state of k0s.

### BedrockEtcdSnapshotStale

Read the journal of bedrock-agent. Check the Setting backup.etcd-schedule. Take a snapshot by hand when the cause is fixed.

### BedrockEtcdSnapshotMissing

Read the journal of bedrock-agent. Check the Setting backup.etcd-schedule and the directory /var/lib/bedrock/backups.

### BedrockEtcdOffClusterUploadStale

The newest etcd snapshot that reached the backup target is older than 26 hours. The series `bedrock_backup_last_upload_timestamp_seconds` exists only when the Setting `backup.target` is set. Read the journal of `bedrock-agent` for upload errors. Check the credentials and the network to the target.

### BedrockEtcdOffClusterCopyFailing

The condition `EtcdOffClusterCopy` of a Host is False for 15 minutes. Read the message of the condition and the journal of `bedrock-agent` on the host. Check the Setting `backup.target`.

### BedrockDatabaseOffClusterCopyStale

The CronJob `database-offsite` has no successful run for more than 3 hours. The operator makes the CronJob only when the Setting `backup.target` is set. Read the logs of the newest Job in the namespace `bedrock-dbaas`. Check the Secret `database-offsite-s3` and the network to the target.

### BedrockBackupTargetUnset

The Setting `backup.target` is empty, so no snapshot leaves the cluster. Set `backup.target`, `backup.credentials-secret` and `backup.archive-recipients`. See [Backup](backup.md). The Cluster condition `BackupTargetConfigured` shows the same state.

### BedrockBackupTargetUnavailable

`backup.target` is set, but the Velero BackupStorageLocation `velero/default` of it is not `Available` (or the target or its credentials Secret is invalid). The Cluster condition `BackupTargetAvailable` is `False`, and its message holds the reason that Velero gives, for example `NoSuchBucket`. Virtual machine backups and their schedules do not run. Check that the bucket exists, that the endpoint is reachable from the cluster, and that the Secret named by `backup.credentials-secret` holds valid keys. If `backup.target` points at a bucket that you no longer use, set it to the real target, or set it empty. See [Backup](backup.md#backup-target-health).

### BedrockOVNBackupFailing

The agent runs `ovsdb-client backup` in the local `ovn-central` pod with each etcd snapshot. Check that the pod runs on the host (`kubectl -n kube-system get pods -l app=ovn-central -o wide`). The archive of the failed run holds `ovn/ovn-backup-error.txt` with the error, and the agent log has a line `ovn backup:`. See [Restore the OVN databases](runbooks/restore-ovn.md).

### BedrockOVNBackupStale

No OVN backup succeeded for 2 days on the master. Check BedrockOVNBackupFailing and the etcd snapshot alerts: the OVN backup runs with the etcd snapshot. If you set a slower `backup.etcd-schedule`, raise the limit.

### BedrockEtcdSnapshotMetricsAbsent

Check that the file /var/lib/node_exporter/textfile_collector/bedrock_etcd_snapshot.prom exists on the controller hosts. The upload metric is in the file /var/lib/node_exporter/textfile_collector/bedrock_backup.prom. Check that the node exporter has the textfile collector and the mount.

## etcd and tenant network

k0s runs etcd on 127.0.0.1 with client certificates, so Prometheus does not scrape it. The agent on each controller reads the metrics of its local member every report interval and writes the etcd series that the alerts need, with `bedrock_etcd_metrics_up` and `bedrock_etcd_cluster_members`, to `/var/lib/node_exporter/textfile_collector/bedrock_etcd.prom`. The operator exports `bedrock_controller_hosts` and `bedrock_host_etcd_healthy` from the Hosts.

Check etcd from a controller:

```
sudo k0s etcd member-list
kubectl get host -o custom-columns=NAME:.metadata.name,MEMBERS:.status.checks.etcdMembers,HEALTHY:.status.checks.etcdHealthy
```

### EtcdNoLeader

The member has no leader. When all members alert, etcd lost its quorum: bring the controllers back. When one member alerts, check its network to the other controllers (TCP 2380) and the journal of `k0scontroller` on that host.

### EtcdInsufficientMembers

Fewer than a quorum of members see a leader. The API cannot write. Power on or repair the controllers. If a quorum is lost for good, follow [Restore the control plane](runbooks/restore-control-plane.md).

### EtcdMembersDown

A member cannot reach some of its peers. Find the host that is down with `sudo k0s etcd member-list` and `kubectl get nodes`. A host that is gone for good: remove it with [Remove a host](runbooks/remove-host.md) after a replacement joined. A broken member: [Replace an etcd member](runbooks/replace-etcd-member.md).

### EtcdHighNumberOfLeaderChanges

etcd elects a new leader often. Check the disk latency of `/var/lib/k0s/etcd` on the controllers (`etcd_disk_wal_fsync_duration_seconds` in the journal warnings `slow fdatasync`) and packet loss between the controllers.

### EtcdMemberCountMismatch

etcd lists another number of members than there are Hosts with the role `control-plane`. A stale member after a host was deleted by hand: remove it with `sudo k0s etcd leave --peer-address <address>` from a healthy controller, or run `bedrock node remove <name>`. A missing member: check the journal of `k0scontroller` on the new controller.

### BedrockEtcdUnreachable

The API server of the controller cannot reach etcd (`/readyz/etcd`). Check the journal of `k0scontroller` on the host. When the local member is broken, see [Replace an etcd member](runbooks/replace-etcd-member.md).

### BedrockEtcdMetricsUnavailable

The agent cannot read the metrics of the local member. Read the journal of `bedrock-agent` for the line `agent: etcd metrics`. Check that etcd runs (`sudo k0s status`) and that the certificate `/var/lib/k0s/pki/apiserver-etcd-client.crt` is valid.

### EtcdDatabaseNearQuota

The etcd database is larger than 70 percent of its quota. See [The alert EtcdDatabaseNearQuota](maintenance.md#the-alert-etcddatabasenearquota). Defragment the members by hand when the size stays high. Find the objects that fill etcd when a defragmentation does not help.

### TenantPodNetworkAudit

A tenant pod request breaks the pod network policy in audit mode. Check the pod templates and make representative canary requests. If API audit logging is enabled, find the pods through the annotation `validation.policy.admission.k8s.io/validation_failure` in the audit records. The metric does not identify the rejected fields or pods. Fix the pod builder and verify the affected paths before enabling `deny`.

### TenantPodNetworkDenied

The pod network policy rejects tenant pods. Customer workloads can fail to start. Find the service that builds the pod without the network annotations.

### TenantPodNetworkError

The pod network policy fails to evaluate. The metric label `compile_error` means a CEL expression does not compile. The label `out_of_budget` means evaluation exceeds its budget. The policy fails closed. The label `invalid_error` means an ordinary validation failure; the Audit and Denied alerts cover it.

## Fabric

The Fabric chart creates these rules. Bedrock turns on its ServiceMonitors and its PrometheusRule.

### KubeOvnControllerDown

A fabric-controller target fails to scrape for 5 minutes. Check the pod `fabric-controller` in `kube-system`. New pods and subnets are not wired while it is down.

### KubeOvnControllerAbsent

Prometheus has no fabric-controller target. Check that the pods and the Service exist and that the ServiceMonitor `fabric-controller` exists.

### KubeOvnSubnetIPExhaustion

A subnet has almost no free IP addresses. Free addresses or add a subnet. For the public pool, see [Network](network.md).

### KubeOvnOvsDown

The OVS daemon on a node is down. Check the pod `ovs-ovn` on the node. Workloads on the node lose the network.

### KubeOvnOvnControllerDown

The OVN controller on a node is down. Check the pod `ovs-ovn` on the node and its logs.

### KubeOvnApiserverUnhealthy

The CNI cannot reach the Kubernetes API server. Check the API server address and the network of the node.

### KubeOvnInternalDNSUnhealthy

The pinger cannot resolve an internal name. Check CoreDNS and the DNS Service address.

### KubeOvnOvsdbSlowRequest

OVSDB requests are slow. Check the load and the disk of the hosts that run ovn-central. Check the size of the database.

## Fabric BGP and uplinks

Bedrock creates these rules (PrometheusRule `monitoring/bedrock-fabric-bgp`) from the metric `fabric_frr_bgp_peer_up` of the FRR agent and from the provider uplink state of the gateway nodes.

### FabricBGPPeerDown

A BGP session of the FRR agent (`kube-system/fabric-frr`) on a gateway node to one of `network.bgp.peers` is not Established for 2 minutes (`fabric_frr_bgp_peer_up == 0`). The node still advertises its elastic IPs to the other peers, so traffic goes on through the other switch, but the redundancy is gone. The alert exists only in bgp mode: in l2 mode the agent has no peer and exports no series.

1. Read the state on the node: `kubectl -n kube-system exec <fabric-frr pod on the node> -- vtysh -c 'show bgp summary' -c 'show bfd peers'`. `Active` or `Connect` means no TCP session: check the transit leg, the VLAN on the switch port and the address of the peer. `OpenSent` that falls back, or a `NOTIFICATION` in `show bgp neighbor <peer>`, means a mismatch: the ASN (`network.bgp.local-asn` against the switch), the password (`network.bgp.password-secret`), or the router id (each gateway node needs its own; leave `network.bgp.router-id` empty).
2. A session that flaps with BFD on points at the link or the switch: check the bond and the switch port for errors, and the BFD timers (`network.bgp.bfd-*`) against the switch. See [the network reference design](network-reference.md#bgp-and-bfd).
3. Check the switch side: the neighbor state, its max-prefix limit (a peer that sent too many /32s is shut down by the switch), and the prefix filter.
4. A session that stays down after the fix comes back with `vtysh -c 'clear bgp <peer>'` on the node.

### FabricBGPNodeIsolated

Every BGP session of a gateway node is down for 1 minute. The elastic IPs and load balancer addresses whose gateway port is on this node are not advertised, so they cannot be reached from outside, until the sessions come back or the gateway moves to another node. This is the case of [FabricBGPPeerDown](#fabricbgppeerdown) for all peers at once: look first for what the peers share, the transit leg of the node (its bond, its VLAN, the tenant leg guard `allowSources`) or the `fabric-frr` pod itself (`kubectl -n kube-system get pods -l app.kubernetes.io/name=fabric-frr -o wide`, its log). When the node cannot be fixed quickly, take it out of service with host maintenance (`docs/maintenance.md`): the gateway ports move to another gateway node, which advertises them.

### FabricProviderUplinkDown

The interface of a provider network on a gateway node has no carrier for 1 minute. The Fabric daemon sets the Node label `<provider>.provider-network.cloudyfolks.io/uplink_down=true` at the first second without carrier and removes it after 10 s of carrier; the Bedrock operator exports it as `bedrock_fabric_provider_uplink_down`. Fabric moves the external gateways of that provider network to the other gateway nodes, so the elastic IPs keep working, but the node no longer backs them up. When every gateway node lost the uplink, the gateways stay where they are and the elastic IPs are down.

1. Find the interface: `kubectl get provider-networks <provider> -o jsonpath='{.spec.defaultInterface}'`, then on the node `ip link show <interface>` and, for a bond, `cat /proc/net/bonding/<bond>`.
2. A bond loses carrier only when all members are down. The label only follows carrier: a link that keeps carrier and drops traffic is not seen. Bonds need `miimon 100` (LACP with `lacp_rate fast` also takes out a member that keeps carrier but stops forwarding) so a failed member is taken out; see [Bonds](network-reference.md#bonds).
3. Check the switch ports, the cables and the VLAN trunk of the node. The gateways move back by themselves 10 s after the carrier returns.

## Reboot gate

Before kured locks a host for a reboot, its sentinel command `bedrock reboot-gate --check` asks the operator (`status.rebootPrecheck` of the Host), and kured asks Prometheus: it reboots no host while an alert whose name starts with `BedrockRebootBlocked` fires. These alerts have the label `purpose="reboot-gate"` and go to the receiver `null`. See [Maintenance](maintenance.md#reboots-with-kured).

### BedrockRebootBlockedByCeph

Ceph was not `HEALTH_OK` in the last 2 minutes, or the Ceph metrics are missing while monitors run. kured waits. The rule is evaluated every 10 seconds, but it still lags Ceph by a scrape; the pre-lock check of the operator and the reboot command `bedrock reboot-gate` read Ceph without Prometheus (see [Reboots with kured](maintenance.md#reboots-with-kured)). Fix the Ceph health (`ceph health detail`); the reboots continue by themselves. A reboot also waits for its own recovery: after a host comes back, the next host waits until its OSDs caught up. While one host is in maintenance (phase `InMaintenance`, the series `bedrock_host_maintenance_phase_start_timestamp_seconds`) and every Ceph check of the last 2 minutes is one that a host down explains (`OSD_DOWN`, `OSD_HOST_DOWN`, `PG_DEGRADED`, `MON_DOWN`, `OSD_FLAGS`, no `HEALTH_ERR`), the alert does not fire: the maintenance keeps Ceph `HEALTH_WARN` on purpose, and kured must be able to reboot that host. The checks of the operator still hold every other host while one is in maintenance, and allow the host in maintenance only when it alone degrades Ceph.

### BedrockHostRebootHeld

A managed host needs a reboot (`/var/run/reboot-required`, usually after a security update), but for 2 hours the operator's check before the kured lock has not allowed it (`bedrock_host_reboot_precheck_allowed` is 0 or missing). kured does not drain or reboot the host while it is held, so the update is not active. See why:

```
kubectl get host <host> -o jsonpath='{.status.rebootPrecheck}'
```

- `the Node <other> is cordoned` or `is not Ready`, `the host <other> is <phase>`, `the host <other> is in maintenance (<phase>)`: another host is in maintenance, down or fenced. Uncordon it or end its maintenance.
- `the host itself is cordoned and runs Ceph mon.<id>, osd.<id>, ...`: you cordoned this host, and it runs a Ceph monitor or OSD. After kured's drain and the reboot these pods would not start again on the cordoned Node, so Ceph would stay degraded until the uncordon. Uncordon the host (`kubectl uncordon <host>`) and it reboots like any other; or, if it must stay out of service, put it in maintenance (`kubectl patch host <host> --type merge -p '{"spec":{"maintenance":true}}'`): the operator moves its VMs and pods away and sets noout on its OSDs, and once the condition `MaintenanceMode` is `True` the host reboots and stays cordoned, with its monitor and OSDs down, until you end the maintenance (`spec.maintenance: false`). A cordoned host without a Ceph monitor or OSD reboots by itself. See [Reboots with kured](maintenance.md#reboots-with-kured) and [Host maintenance](maintenance.md#host-maintenance).
- `the host is entering maintenance` or `its maintenance is not complete`: the maintenance of this host is asked for but not complete, or refused. The reboot waits for it; read the condition `MaintenanceMode` of the Host.
- `the host itself is cordoned and its Ceph daemons cannot be listed: ...`: the operator cannot list the Rook Deployments and pods in `rook-ceph`; see its logs.
- `the host itself is <phase>`: the host is fenced or recovers from a fence. See [Fencing](#fencing).
- `ceph: ...`: Ceph is not `HEALTH_OK` with every PG `active+clean`. Fix it (`ceph health detail`).
- no `rebootPrecheck` at all: the operator makes no check. Check `status.rebootRequired` (the agent of the host reports the sentinel; an older agent does not, during an upgrade) and the operator logs.

The reboot continues by itself once the check allows it.

## Fencing

Bedrock adds the PrometheusRule `bedrock-fencing` on the operator series `bedrock_host_fencing_phase`, `bedrock_host_fencing_failures` and the Host condition `BMCVerified`. See [Fence a host](runbooks/fence-host.md) and [Maintenance](maintenance.md#host-fencing).

### BedrockHostFencingAwaitingConfirmation

A host is dead and Bedrock does not fence it by itself: it has no verified BMC, `fencing.automatic` is off, more hosts than `fencing.max-unhealthy-hosts` are down, or a quorum gate holds. The message of the condition `Fenced` of the Host says which. Its VMs stay down. Check that the host is really off (console, BMC, power), then run `bedrock node fence <host> --confirm-powered-off` on a controller. Never confirm a host that may still run.

### BedrockHostFencingFailed

The BMC power-off, the Ceph blocklist or the lifting of the blocklist fails, or the BMC did not stop the host (phase `Failed`, reason `BMCMismatch`). Read `kubectl get host <host> -o yaml`, `status.fencing.message`. Check the BMC address and the Secret, and that the operator pod reaches the BMC network. Check `ceph -s`. When you know that the host is off, confirm it by hand with `bedrock node fence <host> --confirm-powered-off`.

### BedrockHostFenced

The host is fenced: its workloads run on other hosts. Repair the host and start it. The fence ends by itself when the host is back with a new boot ID. A host that comes back without a restart stays fenced (reason `SameBoot`); restart it, or run `bedrock node unfence <host>` when you are sure that nothing of its old workloads runs.

### BedrockHostBMCUnverified

The operator cannot use the BMC of the host: it does not answer, the Secret is wrong, the protocol is not Redfish, or its system UUID and MAC addresses do not match the host. Read the message of the condition `BMCVerified`. Automatic fencing of this host is off until it is verified.

## Maintenance

The rules are in the PrometheusRule of the Bedrock alerts, on the operator series `bedrock_host_maintenance_phase_start_timestamp_seconds` and the Host condition `MaintenanceMode`. See [Host maintenance](maintenance.md#host-maintenance). During a maintenance the host's monitor and OSDs are down on purpose. Alertmanager holds the Ceph alerts that this explains, see BedrockHostInMaintenance.

### BedrockHostInMaintenance

Information, no action: the host `name` is entering, in or leaving maintenance (`bedrock_host_maintenance_phase_start_timestamp_seconds` exists for it). It fires at once and has the label `host`. It keeps firing for 5 minutes after the maintenance ended (`keep_firing_for`): the operator ends the maintenance as soon as `ceph status` says the host is back, and the Ceph metrics, the alerts on them and `StorageReady` follow up to a minute or two later; without the margin they would reach the receivers after every maintenance. Like other `info` alerts it goes to `alertmanager.webhook-url` (the `legacy` profile: the info webhook), never to mail.

While it fires, inhibit rules of Alertmanager hold these alerts, because the maintenance of this one host explains them:

| Alert | Held | Why |
|---|---|---|
| `CephOSDDown` | when its `host` is the host in maintenance | The drain stops the OSDs of the host; their `noout` flag keeps them `in`. |
| `CephMonQuorumAtRisk` | when its `host` (the Node of its Rook pod) is the host in maintenance | The drain stops the monitor of the host; the checks before the maintenance made sure the others hold the quorum. |
| `CephPGsNotClean` | always | Every PG with a copy on the host is undersized and degraded until the host is back and Ceph recovered (the phase `Leaving` waits for that). |
| `CephHealthWarning` | with `checks="host-down"` | Every check is one of `OSD_DOWN`, `OSD_HOST_DOWN`, `PG_DEGRADED`, `MON_DOWN`, `OSD_FLAGS`. |
| `BedrockClusterConditionFalse` | for `StorageReady` with the reason `OSDsNotUp` | The OSDs of the host are down. |
| `KubeDeploymentReplicasMismatch`, `KubeDeploymentRolloutStuck` | for the Deployments `rook-ceph-mon-*` and `rook-ceph-osd-*` in `rook-ceph` | Rook pins each monitor and OSD to its host: the new pod stays `Pending` on the cordoned Node. |
| `KubePodNotReady` | for the pods `rook-ceph-mon-*` and `rook-ceph-osd-*` in `rook-ceph` | The same `Pending` pods. |
| `KubePdbNotEnoughHealthyPods` | for the budgets `rook-ceph-mon*` and `rook-ceph-osd*` in `rook-ceph` | The monitor of the host is down; Rook moves the OSD budgets itself. |

The Kubernetes alerts and `StorageReady` have no host label, so they are held while any host is in maintenance (one at a time); a monitor or OSD of another host that is down still fires its Ceph alert. What the maintenance does not explain still fires: an OSD or a monitor of another host (`CephOSDDown`, `CephMonQuorumAtRisk` with another `host`), any other Ceph check (`CephHealthWarning` with `checks="other"`), `CephHealthError`, `CephMonQuorumLost`, `CephPGsNotActive` (data not available), `CephSlowOps`, the capacity alerts and `CephMetricsAbsent`. A second host down while one is in maintenance therefore shows as `CephOSDDown` of that host, and usually as `CephPGsNotActive`. A maintenance that does not finish entering or leaving fires [BedrockHostMaintenanceStuck](#bedrockhostmaintenancestuck) after 30 minutes. A host that stays in maintenance keeps the alerts held for as long as it does: end the maintenance when the work is done (`bedrock node maintenance off <host>`).

### BedrockHostMaintenanceStuck

A host has entered or left maintenance for more than 30 minutes. Read the progress:

```
sudo bedrock node maintenance status <host>
kubectl get host <host> -o jsonpath='{.status.conditions[?(@.type=="MaintenanceMode")].message}'
```

- `VMs left N: <ns>/<vm> migrating`: a live migration runs. Check it with `kubectl -n <ns> get vmim -l bedrock.cloudyfolks.io/maintenance-host=<host>` and `kubectl -n <ns> describe vmi <vm>`.
- `<ns>/<vm>: 3 migrations failed`: KubeVirt could not migrate the VM. Read the failed migrations, fix the cause (target capacity, network, a volume that cannot move), then delete them; the operator tries again.
- `<ns>/<vm> cannot live-migrate (...) and lacks bedrock.cloudyfolks.io/allow-shutdown=true`: the VM became unmigratable after the checks. Annotate its VirtualMachine to allow a shutdown, stop or move it yourself, or end the maintenance.
- `pods left N (evictions wait for PodDisruptionBudgets): ...`: a PodDisruptionBudget does not allow the eviction. Find it with `kubectl get pdb -A`; scale the workload up, or fix the unhealthy replicas elsewhere. The operator never deletes a pod that a budget protects.
- `waiting for osd.<id> of the host to be up before noout is cleared`: leaving waits for the OSDs of the host. Is the host up and its Node Ready? Are the OSD pods Running (`kubectl -n rook-ceph get pod -l app=rook-ceph-osd -o wide`)?
- `noout cleared; waiting for mon.<id> to join the quorum and Ceph to recover`: Ceph recovers the writes the host missed. Follow `ceph -s`; this takes longer the longer the maintenance lasted.

### BedrockHostMaintenanceRefused

The maintenance of a host is asked for (`spec.maintenance: true`) but refused for an hour. The message of the condition `MaintenanceMode` lists the reasons (see [the checks](maintenance.md#the-checks-before-a-maintenance)). The operator checks again every 30 seconds and starts the maintenance by itself once they pass; set `spec.maintenance: false` if you no longer want it.

## OVN raft

Bedrock adds the PrometheusRule `bedrock-ovn-raft` on the series of the fabric-monitor. The monitor reads the databases of the master it runs on, so the alerts show the view of that master. See the raft notes in [Network](network.md) and [Remove a host](runbooks/remove-host.md) for stale members.

### OVNDatabaseDown

The NB or SB database does not answer. Check the pod `ovn-central` on the host and its log. Check `ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound` in the pod.

### OVNRaftServerNotClusterMember

A raft server is joining, leaving or failed. Run `cluster/status` in each `ovn-central` pod and compare the server lists. A server of a removed host stays until it is kicked: `ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound <server id>` (and the same for `ovnsb_db.ctl` and `OVN_Southbound`).

### OVNRaftElectionsFrequent

The raft leader changes often. Check the CPU and disk load on the masters and the network between them. Bedrock sets the OVN election timer to 1 second (`central.electionTimer` in the Fabric values); a leader that stalls for longer loses its leadership.

## Addons

### LokiDiscardsLogs

Loki discards log lines. Read the label `reason` of `loki_discarded_samples_total`. Raise the limits or the volume size, or reduce the log rate.

### ManagedDatabaseReplicationLag

A PostgreSQL replica is more than 30 seconds behind. Check the load, the network and the disk of the replica pod. See [Database](database.md).

### ManagedDatabaseBackupStale

A PostgreSQL cluster has no backup newer than 36 hours. Check the backup object store and the Cluster backup status. See [Database](database.md).

### ManagedDatabaseWalArchiveFailing

WAL archiving to the object store fails. The disk can fill. Check the object store and the credentials. See [Database](database.md).

### ManagedDatabaseDiskNearlyFull

A database volume is nearly full. Grow the volume or delete data. See [Database](database.md).

### ManagedDatabaseDiskCritical

A database volume is almost full. Grow the volume now. See [Database](database.md).

### ManagedDatabasePodNotReady

A database pod is not ready. Run `kubectl describe pod` in the project namespace and read the events. See [Database](database.md).

### ManagedDatabasePodRestarting

A database pod restarts again and again. Read the previous container log. See [Database](database.md).

### ManagedDatabaseValkeyMemoryHigh

A Valkey instance uses most of its memory. Raise the memory or reduce the data. See [Database](database.md).
