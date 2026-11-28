# Grouped SQLite smoke adapter

The approved launcher calls
`release_smoke_sqlite.run_sqlite(run, inputs, guest=..., guest_uid=..., images=..., assets=..., observer_dir=..., collect=...)`
inside its `fresh_install_sqlite` stage. Use the fresh `e2e-init.sh` install
with `E2E_OVN_TLS=true`, `E2E_OSD_DEVICE=blank`, and
`E2E_PROVIDER_NETWORK=public`. Pass the launched install guest's name and
the `kube-system` namespace UID measured through its private transport.
Pass the exact coordinator `inputs` object. The launcher still proves
`panel_login`, `streaming`, `ceph_osd`, `managed_etcd`, and owned teardown.
Merge the four returned check observations into its normal stage record.

The launcher supplies `images` from the verified amd64 manifest and image
config descriptors in the signed OCI layouts. Each `bedrock` and `fabric`
entry has `ref`, `manifest`, and `config`. The launcher supplies `assets`
from the verified bundle, reads the exact Ubuntu container disk pin, and
independently pins the BusyBox OCI archive and its workload digest. Pass
the six keys listed in `ASSET_FIELDS`. Never derive these expectations
from running pods or a historical candidate. Supply the trusted migration
binary and its independent checksum to the guest fixture.

`observer_dir` contains owner-only copies of the three parser and observer
files pinned in `OBSERVER`. Source: the retained reviewed
`sqlite-pod-socket.BS7avvzS/source/hack` scratch. Its source manifest SHA-256
is `342e0f989513ab99b5bcf7792f52aa6f2562fc6a7dcf56b3a430db24a4dcb6a2`.
The adapter and worker verify exact bytes. The grouped worker starts the
same read-only observer from cloud-init and emits a boot-ID witness with
the coordinator nonce and binding. It checks the mounts before worker
installation, with no mount repair. The older launcher and diagnostic
worker are not entry points for this stage.

## Private collector protocol

`collect(phase, request_bytes) -> bytes` is trusted launcher code, bound to
this disposable Lima guest and its run-owned proof directory. It performs
the five named phases below in order. It must stop and reap its commands
on cancellation and fail on any error or disconnect. Use signed adapter
sources and isolated, read-only fixture inputs. Every response is one
UTF-8 JSON object with exactly `schema`, `stage`, `nonce`,
`binding_sha256`, `guest`, `guest_uid`, `phase`, and `evidence`. Copy the
identity fields from the request only after checking the admitted transport
and active cluster. The evidence comes from current measurements or signed
fixture output. Keep logs, credentials, raw serial text and private guest
files inside the guest. Do not share the host stage evidence directory
writable with the guest.

1. `deployed`: measure `kube-system` UID, Deployment image, running Pod
   and container for the Bedrock operator and Fabric controller. Use the
   same ownership and live task/config checks as `exact_runtime` and
   `live_task` in `e2e-upgrade-exact-guest.sh`. Read the actual OCI index,
   amd64 manifest and config bytes and verify their digests. Return
   `guest_uid`, `bedrock`, and `fabric`. Each image includes `ref`,
   `manifest`, `config`, `deployment_uid`, `pod_uid`, `container_id`, and
   `runtime_config`. This phase must pass before fixture creation.
2. `enrolled`: call `bash hack/e2e-grouped-sqlite-fixture.sh enrolled
   "$request" "$proof_dir" "$assets_dir" "$observer"` inside the guest.
   The script runs the signed source, worker, and existing worker-confirm
   flow. Observe its initial VMI concurrently; the retained checkpoint
   observer has a 30-minute budget, and enrollment may take longer.
   Start sampling after `prejoin/worker-prejoin.json` appears. Return
   `service_uid`, the **exact text bytes** of `source.json`, `worker.json`,
   `prejoin/assets.json`, and `prejoin/worker-prejoin.json` as strings under
   `source`, `worker`, `assets`, and `prejoin`. Also return `boot` and `live`
   as described below.
3. `frozen`: run the same fixture command with phase `frozen`. Return
   `{"receipt": "<exact frozen.json text>"}`. The signed recovery script
   checks live logs and the checksum, fences the controller, halts the
   original VMI, waits for volume detachment, and verifies the inventory.
4. `copied`: run phase `copied`. Return `{"receipt": "<exact
   retained-copy.json text>"}`. The signed fixture verifies the frozen
   evidence and retained snapshot, then verifies the extracted datastore
   and PKI. Keep the extracts and all private state in the guest.
5. `restored`: run phase `restored`. Return `receipt` from `restored.json`,
   `live` from the resumed VMI through the restored private API, and
   `deployed` from a fresh call to the initial deployment collector. The
   signed restore uses the original kubeconfig, retained copy, Service
   and worker disk. `live` must prove a new boot with the original Node,
   worker and workload identities and a renewed Lease.

Use an owner-only request file, private proof and assets directories, and
the same paths throughout. Preserve native receipt UTF-8 text including
its trailing newline. Subsequent requests include the validated receipt
digests and Service UID. Do not rerun a partial phase in the same guest.

### Cold boot and continuity

For `boot`, use the retained reviewed pod-socket runtime sampling
(`runtime_target`, `live_domain_mode`, and `inner_domain_mode` in the
retained cold-boot fixture) via a reviewed collector rebind to
`bedrock-e2e-sqlite-source` and the signed worker VM and root claim. Prove
the VMI and VM ownership, firmware UUID and disk binding, stable launcher
pod and compute container, private libvirt socket identity, and one
running live domain with `type=kvm`. Explicit empty XML UID qualifies only
through the same private socket checks; conflicting UID never qualifies.
Bracket a full `guest-console-log` sample with these identities. Request
logs from the beginning with timestamps and a 2 MiB cap; fail on the cap
or detected truncation. Run `release_smoke_sqlite.capture_boot()` in the
trusted collector with the raw bytes, observer directory, nonce and
binding. The runtime object has `vmi_uid`, `domain_type`,
`launcher_pod_uid`, and `compute_container_id`. Return only the resulting
typed `boot` object. The host independently validates the bounded fresh
boot frame and rejects device or target failures and mount recovery.

For `live`, bracket successful logs, exec `cat`, and exec `sha256sum`
calls by re-reading the same ready Node and running workload and
Konnectivity agent. Use the signed worker-confirm's DaemonSet ownership,
exact host and port, image, Node ownership and UID checks. Derive the
three independent digests from unmodified logs, exec bytes and the
checksum command. Observe the exact VM, VMI, claim and bound volume
before and after the sample. Return the fields in `check_live`: `boot_id`
comes from the running Node's `status.nodeInfo.bootID`, `system_uuid`
from `systemUUID`, `child_cluster_uid` from the child API's `kube-system`
namespace, and `lease_owner_uid` from the Node-owned Lease. Re-read the
continuity ConfigMap UID through that API. Take the final sample through
the restored Service and original client configuration.

The retained KVM sample had an incomplete boot and cannot satisfy this
adapter. Offline validation does not prove a pinned image boots, that it
delivers assets on time, or that the current observer sees the original
udev event or systemd timer deadline. The trusted live collector rebind,
launcher wiring, and actual grouped smoke still require approval.
