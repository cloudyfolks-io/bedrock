# Grouped SQLite smoke adapter

The approved launcher calls
`release_smoke_sqlite.run_sqlite(run, inputs, guest=..., lima_home=..., guest_uid=..., images=..., assets=..., observer_dir=..., collect=...)`
inside its `fresh_install_sqlite` stage. Use the fresh `e2e-init.sh` install
with `E2E_OVN_TLS=true`, `E2E_OSD_DEVICE=blank`, and
`E2E_PROVIDER_NETWORK=public`. Pass the launched install guest's name,
the canonical Lima home as a string, and the `kube-system` namespace UID
measured through its private transport. The adapter requires exact equality
to the coordinator's approved `run.guest.name` and `str(run.guest.lima_home)`.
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

## Sealed input layout

Paths are relative to the single, read-only `GuestRunner.inputs` mount, at
the same absolute path on the host and in the guest. The directory modes
on the host are `0700`. Seal data files and Bash-sourced scripts at `0400`;
seal executables at `0500`.

| Path | Approved bytes |
| --- | --- |
| `e2e-upgrade-exact-guest.sh` | Existing pinned runtime sampler |
| `core-runtime-inputs-deployed.json`, `core-runtime-inputs-restored.json` | Both frames from `prepare_core_release_identity` |
| `source-harness/hack/e2e-grouped-sqlite-fixture.sh` | Signed phase adapter |
| `source-harness/hack/e2e-managed-sqlite-{source,worker,worker-confirm,recovery,copy}.sh` | Signed fixture commands |
| `source-harness/hack/e2e/{grouped-sqlite-boot,grouped-sqlite-custody,lib}.sh`, `source-harness/hack/e2e/tenant/clusters.sh` | Signed helper scripts; share the existing `source-harness/hack/e2e/lib.sh` |
| `sqlite/observer/{boot_checkpoint,coldboot_evidence,sqlite_boot_observe}.py` | Exact retained files pinned in `OBSERVER` |
| `sqlite/assets/k0s`, `sqlite/assets/k0s-airgap.tar` | Exact `k0s/k0s` and `images/k0s-airgap.tar` from the approved offline bundle |
| `sqlite/assets/busybox.tar` | Independently approved import archive for `docker.io/library/busybox:1.37.0` |
| `sqlite/assets/assets.json` | Exact six-field asset pin object from the protected service |
| `sqlite/bin/bedrock-migrate` | Independently pinned Linux amd64 migration executable |

`release_smoke_sqlite_collector.sqlite_mount_files(repo, source_sha, observer_dir)`
supplies the small fixture bytes and executable flags. The assembler verifies
the bound source commit and its signature first. Supply the dynamic asset
files and frames from the protected service. Obtain `ubuntu_digest` from the
approved Ubuntu 24.04 amd64 container disk; enrollment verifies the live CDI
source against it. Include that disk's image and the fixture images in the
verified offline install inventory. The mounting check binds archive bytes
to the approved hashes; the signed worker checks the BusyBox import alias
against `busybox_digest`.

The mutating collector needs a guest-local
`/var/tmp/bedrock-grouped-sqlite.<guest>.<nonce>` directory, owned by root
with mode `0700`. Within it use `request.json` (`0600`), `proof/` (empty
before enrollment), `assets/`, `observer/` and `bin/`, all directories at
`0700`. Copy the pinned files from `sqlite/` into those directories. In
`assets/`, use `0600` for `assets.json` and `0444` for `k0s`,
`k0s-airgap.tar` and `busybox.tar` so the enrolled HTTP Pod can read its
three file mounts. Recheck the copied digests before use. Point the fixture
at `observer/boot_checkpoint.py`; use guest-local `bin/bedrock-migrate`
at `0500` with `BEDROCK_MIGRATE` and its independent `BEDROCK_MIGRATE_SHA256`.

### Owned deployment and custody transport

`release_smoke_sqlite_collector.deployed_collector(run, inputs, *,
prepare_frames, guest_uid, assets, migrate_sha256)` returns a callback for
the `deployed` phase. Bind it using the independently captured install UID
and the same approved frame preparer and assets passed to `run_fresh_sqlite`.
It verifies the owned runner, sealed inputs and frame. The approved QEMU
fixture must include its `sqlite-runtime` operation and packaged
`release_smoke_sqlite_runtime_guest.py` bootstrap. The fixture sends the
bootstrap over the owned SSH channel without loading code from the mount.
The bootstrap rejects nested mounts, bind aliases and mount replacements.
It checks the sampler and frame hashes on descriptors from the approved
9p mount, executes the sampler from a sealed memory file, and supplies
the verified frame from a private guest directory.

Both host pipes are bounded at 64 KiB. A guest-local systemd service waits
for its command cgroup and applies a runtime limit. SSH disconnect,
timeout, output overflow or other capture failure fences the attempt and
requires exact owned guest teardown before returning failure. If teardown
cannot confirm absence, leave the attempt fenced. The enclosing stage
reuses the verified absence only after an independent recheck.

The two records consumed by this projection are
`work-fresh-sqlite-deployed.log` and `work-fresh-sqlite-deployed-exit.json`.
The runner also retains `work-fresh-sqlite-deployed.stderr`. The collector
verifies the captured hashes and clean exit before projecting the existing
`deployed` envelope. `run_fresh_sqlite` saves it as `sqlite-deployed.json`
and still makes its separate post-save `work-release-identity-deployed`
capture for runtime replay. Both post-save samples use the same guarded
`sqlite-runtime` operation.

Use `release_smoke_sqlite_collector.custody_collector` as the protected
`collect_sqlite` callback. Bind it to the same run, inputs, frame preparer,
install UID, observer directory and asset pins before calling
`run_fresh_sqlite`. Supply the independent migration binary checksum
and a trusted callback for `enrolled` and `restored`. The combined
collector owns `deployed`, `frozen` and `copied`. It accepts a phase
only once, on the same runner. It requires the saved enrollment from
that capture and rechecks it against the retained observer and trusted
capture times before freezing. Copy requires the exact saved, validated
freeze. The standard adapter still validates all five replies.

The approved QEMU executable also needs the `sqlite-custody` operation.
It sends only the canonical non-secret request (at most 4 KiB), script
pins and migration pin over the same bounded guest transport. The
bootstrap writes an owner-only per-command request under `/run` and verifies
the signed fixture scripts and migration binary on the read-only mount.
The verified migration binary runs from a private temporary directory
under `/var/lib`. The bootstrap rejects a `noexec` filesystem for that copy.
The original guest `proof/` directory
stays in place. The bootstrap first matches its source and worker
receipt bytes and, for copy, `frozen.json` against the request pins.
It exports only the exact receipt text and the request digest. It does
not export fixture output, inventories, kubeconfigs or datastore and PKI
extracts. Host capture labels are `work-fresh-sqlite-frozen` and
`work-fresh-sqlite-copied`; the native records remain `sqlite-frozen.json`
and `sqlite-copied.json`. Failure uses the same owned teardown as the
runtime captures.

Enrollment and restore still need the trusted live collectors. These
include the original CRI log watcher and inner domain sampler feeding
`capture_boot`, the bracketed worker-local CRI and child API sampler,
and the owned fixture transport for those two phases.

## Private collector protocol

`collect(phase, request_bytes, *, max_bytes, deadline) -> bytes` is trusted
launcher code, bound to the admitted disposable Lima guest and proof
directory. It must cap stdout at `max_bytes` **while reading** and bound
stderr separately; post-read validation is only a backstop. Bound each
guest command, and use `deadline` as the latest end time. On a limit,
cancellation, or disconnect, stop and reap each owned local and guest
command. An unconfirmed stop or reap fails closed and blocks the next
phase and signing. Use signed adapter sources and isolated read-only
fixture inputs. Every response is one
UTF-8 JSON object with exactly `schema`, `stage`, `nonce`,
`binding_sha256`, `guest`, `lima_home`, `guest_uid`, `phase`, and `evidence`.
Bind the transport to the exact `guest` and `lima_home` from the request
before running a command. Return those exact strings only after checking
the admitted transport and active cluster. A same-name guest in another
Lima home does not qualify. The evidence comes from current measurements or signed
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
   Arm the serial watch **before the worker VMI is created**. Sample the
   verified VMI and link the watched container after
   `prejoin/worker-prejoin.json` appears. Return
   `service_uid`, the **exact text bytes** of `source.json`, `worker.json`,
   `prejoin/assets.json`, and `prejoin/worker-prejoin.json` as strings under
   `source`, `worker`, `assets`, and `prejoin`. Also return `boot` and `live`
   as described below.
3. `frozen`: run the same fixture command with phase `frozen`. Return
   `{"receipt": "<exact frozen.json text>"}`. The signed recovery script
    verifies the enrolled Service UID before mutation, checks the enrolled
    Lease UID, Node owner, holder, and CSI handles, then checks live logs
    and the checksum. It fences the controller, halts the original VMI,
    waits for detachment, and verifies the inventory. Immediately before
    the halt patch it lists the exact `kubevirt.io/v1` VMI and requires the
    enrolled running UID and owning VM. It watches from that list's
    `resourceVersion` through deletion, detachment, and final absence.
    Each new watch window resumes from the last observed event, never
    from an absence list. After detachment and again before the frozen
    receipt, an empty list must be covered by a watch bookmark at or past
    that list's revision. A replacement that appears and disappears
    between lists still fails. Lost history, excess output, or missing
    bookmark coverage also fail.
4. `copied`: run phase `copied`. Return `{"receipt": "<exact
   retained-copy.json text>"}`. The signed fixture verifies the frozen
    evidence and retained snapshot. It compares four distinct CSI handles
    before extraction, then verifies the extracted datastore and PKI.
    Keep the extracts and all private state in the guest.
5. `restored`: run phase `restored`. Return `receipt` from `restored.json`,
   `live` from the resumed VMI through the restored private API, and
   `deployed` from a fresh call to the initial deployment collector. The
    signed restore checks the same four CSI handles before starting the
    target controller and again before starting the worker. It reads the
    original Lease through the restored Service before resuming the worker.
    `live` must prove a new boot, new running agent and workload
    containers, the original Node and workload Pod, and a renewal after
    that pre-resume Lease read.

Use an owner-only request file, private proof and assets directories, and
the same paths throughout. Preserve native receipt UTF-8 text including
its trailing newline. Subsequent requests include the validated receipt
digests, Service UID, Lease identity, and hashed CSI handles. `handles`
has `source` (original controller disk) and `worker`; `retained_handles`
also has `reference` and `target`. Hash the exact
`PersistentVolume.spec.csi.volumeHandle` bytes without a trailing
newline after checking the bound PVC/PV and RBD driver. Never export the
raw handle. Do not rerun a partial phase in the same guest.

### Offline replay

After collection and before signing, the coordinator can call
`release_smoke_sqlite.validate_sqlite_evidence(run, inputs, guest=..., lima_home=..., guest_uid=..., images=..., assets=..., observer_dir=..., records=..., enrollment_bounds=...)`.
Pass the original independently trusted run, image and asset pins, and
host-measured enrollment bounds in UTC nanoseconds. `run_sqlite` records
these bounds as `cold_boot.enrollment_bounds_utc_ns`; the launcher retains
them from that trusted return. Do not recover the bounds or expected pins
from the guest evidence being verified. `records` maps the exact five
basenames in `SQLITE_NATIVE_RECORDS` to their retained file bytes. The
coordinator owns stable private reads and the comparison of all four
returned observations to its original stage leaves. Replay runs the same
payload and interphase validation, including `lima_home` in every native
wrapper and returned observation, and hashes the exact retained bytes. It
invokes only the pinned offline parser, with no collector or guest
commands. Record names, wrapper schema, and existing hash fields are the
same as for collection.

### Cold boot and continuity

For `boot`, use the retained reviewed pod-socket runtime sampling
(`runtime_target`, `live_domain_mode`, and `inner_domain_mode` in the
retained cold-boot fixture) via a reviewed collector rebind to
`bedrock-e2e-sqlite-source` and the signed worker VM and root claim. Prove
the VMI and VM ownership, firmware UUID and disk binding, stable launcher
pod and compute container, private libvirt socket identity, and one
running live domain with `type=kvm`. Explicit empty XML UID qualifies only
through the same private socket checks; conflicting UID never qualifies.
Bracket the complete serial capture with these identities. Use the
node-local original CRI log file for the `guest-console-log` container.
The CRI v1 `ContainerStatus.log_path` field supplies the path; bind it to
the exact Pod UID, running sidecar and its CRI container ID. Start
watching before VMI creation, open the original inode while empty, and
retain it from offset zero until the sample. Observe the original inode,
directory/path and rotation history without gaps, through the closing
read. Any rotation, truncation, change of file/container identity, lost
watch event, or unproven origin fails the sample. `kubectl logs`, even with
`--tail=-1`, can return just the latest file and cannot prove this
coverage. Do not substitute it.

The dedicated CRI log filesystem is a fixture prerequisite. The launcher
must own a fresh ext4 disk per outer QEMU smoke guest, separate from the
boot and Ceph disks. Attach it with virtio serial `bedrock-sqlite-cri`.
The opt-in QEMU contract tracks the OSD and the separately owned ext4 image.
The coordinator generates a UUIDv4 per guest and seals the guest name, disk
name, virtio serial and UUID in `sqlite-cri-disk.json`. After disk creation
and before boot, the protected service's `verify_signed_attachment(identity,
image)` must independently authenticate the signed attachment and bind it to
that exact backing image. It returns the signed fields for comparison with
the allocation. The sealed input is not a signature. No attachment signer
or verifier is provided here; dedicated-disk launches require this external
dependency. After verification the launcher passes the same UUID as
`sqlite_log_uuid` to its install callback. The OSD-only path keeps the
original callback and does not provide dedicated CRI disk custody.

The guest bootstrap must also provide an empty, unaliased private tmpfs
mount at `/var/log/pods` in systemd's mount namespace. Its mount source is
`bedrock-sqlite-cri-anchor`, and its root is `root:root` mode `0700`. Provide
it without a static `var-log-pods.mount` fragment that can replace the
guard. The bootstrap must establish the private boundary before it can copy
to unowned peers, and preserve the shared guest root and Multus source paths.
Creating a self-bind under an already-shared parent can propagate the bind
before it can be made private. Mounting a new tmpfs there and then making
it private also leaves the original tmpfs visible in an existing peer.
The guard's mount table cannot detect a copy in another namespace.

The current QEMU seed supplies NoCloud data, not an initramfs or pre-systemd
hook. Its `runcmd` verifies the 9p inputs before enabling SSH. Even
`bootcmd` runs under cloud-init after systemd starts. Neither proves
that `/var/log/pods` has a nonpropagating parent before the first mount,
or that the fixture owns all namespaces that could receive it. Running
earlier than the SSH-driven disk guard alone is insufficient. The seed
builder also receives no approved fresh-only request discriminator.
Do not enable the dedicated CRI disk until a separately approved fresh boot path
establishes and preserves the private boundary before peers can receive
the mount, and verifies it in PID 1's namespace before disk admission.

The sealed fresh install runs `release_smoke_sqlite_log_mount.py` before
`e2e-init.sh`. It admits the unique whole virtio device with the required
serial and exact ext4 UUID. It checks the clean, never-mounted superblock
and verifies the filesystem from a private `ro,noload` scratch mount inside
the anchor. The final private `rw,nosuid,nodev,noexec` mount covers the same
anchor at `/var/log/pods` in systemd's namespace. The guard checks the anchor
before touching the disk and does not change propagation on existing mounts.
Both attachments use the same retained device descriptor. On failure the
guard unmounts only a proven owned attachment and leaves the anchor in place.
Discard the guest if ownership or cleanup cannot be confirmed. Both k0s
services bind to the guard and systemd's observed `var-log-pods.mount`; the
anchor alone does not satisfy the guard.
There is no static mount fragment or unchecked remount after a failure.
Keep kubelet's effective `podLogsDir` at `/var/log/pods`. This is the node that runs
`virt-launcher`, not the nested SQLite worker. The fixture owner must
reserve the block device and mount topology from admission onward and keep
them unexposed to other writers before arming. Provision the broker and its
k0s service dependencies before invoking the fresh install.

The guest-root broker needs `CAP_SYS_ADMIN` and `CAP_LINUX_IMMUTABLE`
inside the guest. It must retain the block and mount descriptors, run
`validate_fresh_log_mount` against `/var/log/pods` with the bootstrap's
independently retained `anchor_id`, and arm
`FAN_MARK_FILESYSTEM` for `FAN_OPEN_PERM` on that mount descriptor.
Initialize the group with `FAN_REPORT_PIDFD` and require exactly one valid
`FAN_EVENT_INFO_TYPE_PIDFD` record for the held event. Retain the event's
pidfd through the permission decision and recheck liveness before allowing.
Pass the returned mount binding to `pin_first_log` and
`read_original_log`; keep its canonical root descriptor open through
the closing read. Both reject a log directory outside that mount,
even when the event descriptor matches the alias directory.
Use a `Type=notify` service with `RequiresMountsFor=/var/log/pods`
and signal `READY=1` after arming. Give the fixture's
`k0scontroller.service` (and `k0sworker.service` if it can host the
launcher) `BindsTo=`/`After=` the broker service. Install these dependencies
before k0s starts. Verify containerd uses the same canonical mount
before creating the worker VM. A bind alias or namespace clone still
gets permission events, but cannot supply the canonical event
descriptor accepted by `pin_first_log`.

The mount check does not prove first-writer history or permission queue
continuity. Before arming, prepare `pinned_crictl` from the approved read-only
input mount. While holding `FAN_OPEN_PERM`, call `verify_first_log_identity`
with the event pidfd and independent launcher Pod metadata. It checks root
`SO_PEERCRED` and matches `SO_PEERPIDFD` to the live event pidfd by pidfs
device and inode. It requires `PIDFD_GET_INFO` support and uses the same
pinned socket inode for CRI requests.
It requires the unique attempt-zero sandbox and `CREATED` sidecar, and
binds `ContainerStatus.log_path` to the canonical `0.log` and the event
inode. It does not use the numeric event PID or Kubernetes Pod status.

The helper's two-second budget limits acceptance; it cannot guarantee a
return within two seconds. The broker must retain exclusive permission
response custody and enforce its own deadline independently of the helper.
On expiry, discard late results and deny the event, or fence the owned guest
if denial cannot be confirmed. This must work even when helper subprocess
startup, cleanup, or kernel I/O stalls. There is no broker enforcing this
deadline in the current fixture.

In containerd v2.3.3, `container_create.go` stores `LogPath` before start.
Non-verbose `ContainerStatus` reads the store and OCI metadata, without
opening the serial log or waiting for the task. `container_start.go` sets the
internal starting flag without changing the CRI state, then calls
`createContainerLoggers`. On Linux, `helpers_linux.go` opens the path with
`O_CREATE|O_APPEND|O_WRONLY`. `ReopenContainerLog` requires `RUNNING`.
This relies on the owned guest using the approved k0s build and kubelet
assigning the serial log path to only this sidecar. The permission event
does not carry the writer's open flags; the broker still owns that check
and must deny competing pending opens before allowing the pinned first
writer. Any overflow, event gap, or broker loss invalidates the
attempt and requires owned guest teardown. For controlled teardown,
stop and reap blocked writers before closing the group; close permits
pending opens. The opt-in QEMU fixture provisions the dedicated CRI disk.
In addition to the seed's private anchor, live use requires a protected
service to sign and verify the disk attachment, and the guest-root broker.

Call `release_smoke_sqlite.capture_boot(observer_dir, console, runtime,
nonce=..., binding_sha256=..., serial=...)` in the trusted collector.
Pass the bounded original CRI bytes, including timestamps, stream and
record tags. The runtime object has `vmi_uid`, `domain_type`,
`launcher_pod_uid`, and `compute_container_id`. `serial` has
`source: "guest-console-log/cri-v1"`, `offset: 0`, `size_at_open: 0`,
`watch_before_vmi: true`, and `before`/`after` objects. Each object has
the same `container_id` (serial sidecar), file `device` and `inode`,
`restart_count: 0` and `rotations: 0`. The parser rejects a full 2 MiB,
partial or malformed CRI records, missing initial kernel banner, and
missing or repeated boot witness. Return only its typed `boot` object.
The host rechecks serial metadata and the retained boot frame, rejecting
reported device or target failures and mount recovery.

For `live`, bracket successful logs, exec `cat`, and exec `sha256sum`
with two equal identity/readiness projections. Use the signed
worker-confirm's DaemonSet ownership, exact host and port, image, Node
ownership, and UID checks. The input projections must identify the same
VM, VMI, boot, Ready Node, Service, child cluster, continuity ConfigMap,
bound disks, running workload and agent Pod/container IDs. Derive the
three independent digests from unmodified logs, exec bytes and the
checksum command. Use the fields in `check_live`: the first projection
is flattened into `live` with the three digests; the second projection
is `live.after` without those digests. Only `lease_renew_time` may
advance inside the bracket.

Read `runtime` independently in each projection. Use the current worker's
local CRI v1 endpoint, identified by the worker's real kernel boot ID.
Query `ListPodSandbox` and `ListContainers` for each exact Pod UID,
namespace and container name. Require one current running container and
confirm its ID and `CONTAINER_RUNNING` state with `ContainerStatus`.
Do not derive `runtime` from cached Pod status or use the parent Lima
runtime. Use `runtime: {source: "cri-v1", boot_id, agent, workload}`.
Each role has `namespace`, `container_name`, `pod_uid`, `container_id`
(`containerd://` plus the CRI ID), and `state: "CONTAINER_RUNNING"`.
The agent is `kube-system/konnectivity-agent`; the workload container
is `default/marker`. Those runtime identities must match the Pods and
remain equal across logs and exec. If current CRI access or its identity
cannot be proven, the sample fails.

Read `boot_id` from `status.nodeInfo.bootID`, `system_uuid` from
`systemUUID`, and `child_cluster_uid` from the child `kube-system`
namespace. Read the `coordination.k8s.io/v1` Lease
`kube-node-lease/sqlite-worker` as `lease: {uid, owner_uid,
holder_identity}`. The one owner reference is the `v1` Node
`sqlite-worker` with the original UID; the holder is `sqlite-worker`.
The API serializes `spec.renewTime` as UTC `MicroTime` (six fractional
digits). Take the final sample through the restored private Service and
original client configuration. Both running container IDs must be new
relative to enrollment.

The retained KVM sample had an incomplete boot and cannot satisfy this
adapter. The earliest qualifying serial evidence is the initial Linux
kernel banner in the original log. That does not prove that firmware
lines, the first kernel partition event, or early udev completed events
reached the sidecar. The structured checkpoint starts at cloud-init
`bootcmd`; its journal queries report bounded events and do not expose
actual systemd timer arm or retime deadlines. A missing event is not
evidence it did not occur. If the collector cannot prove unrotated
original-log coverage on the pinned stack, the stage stays blocked.
Layer delivery, boot and transport behavior remain unqualified offline.
