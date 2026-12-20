# Exact forward smoke contract

This smoke upgrades the published v0.5.0 in place. Its checker accepts only a
target whose `upgradeFrom` lists v0.5.0. The lean release has `upgradeFrom: []`
(`release/components.yaml`), so this smoke is not part of its release gate.
The fresh-only core smoke (`release_fresh_smoke.py`, checked by
`release_core_evidence.py`) qualifies the lean release.
`test_ci_release_lean_gate.py` keeps the two in line.
`e2e-upgrade-exact-guest.sh` stays: the core smoke uses it as its pinned
runtime sampler.

`release_smoke_forward.py` handles offline input and result checks. It cannot
launch or reserve a guest. The grouped coordinator owns authorization, host
lifecycle, and evidence signing. `e2e-upgrade-exact-guest.sh` runs only inside
the authorized disposable guest.

## Prepare read-only inputs

- Use the approved release binding JSON defined by `release_smoke_receipt.py`.
  Verify the staging signatures, immutable run and artifact, OCI graphs, and
  contents before invoking this adapter. Materialize the validated contiguous
  parts as `bedrock-$version-bundle-amd64.tar.zst`. The checked staged directory
  contains that file, its published-format `SHA256SUMS`, and the staged amd64
  binary. The forward and fresh install stages must consume that same bundle.
  Each `SHA256SUMS` is parsed from the bytes hashed through a single private,
  no-follow file descriptor. The checker rejects a changed file or path.
  The input frame includes the exact Bedrock and Fabric Linux/amd64 manifest
  and config digests for each phase, read from the authenticated bundle OCI
  graphs through the archive descriptors the checker hashed.
- Prepare private copies of the authenticated published v0.5.0 bundle, amd64
  binary, `SHA256SUMS`, and `SHA256SUMS.sigstore.json`. The adapter verifies
  the exact historically authenticated checksum and signature bytes and the
  published Git tag, `575d4c4572f8c6404c90d2882180a7196e0fbdf7`. The tag
  authenticates installer source `2a2a3cee0d3b64172c1bfae4905782e3d88c9b1c`.
- Use absolute canonical owner-only paths with no symlinks or hard-linked
  input files. Use `0700` directories, `0500` executable files, and `0400`
  read-only data files. Use private copies or reflinks. The source artifacts
  do not need to be re-downloaded or modified. Pin the local prepared amd64
  Lima image to the hash in the independently approved desktop inputs.

Run the following check before preparing a guest. Use the desktop's approved
Git/GnuPG, Zstandard and Mike Farah `yq` v4. Git signature checks use a
temporary public keyring and the independently pinned maintainer fingerprint.

```bash
timeout --kill-after=15s 20m python3 -B hack/release_smoke_forward.py --check \
  --repo "$repo" --published "$published" --staged "$staged" \
  --base-image "$base_image" --base-sha256 "$approved_base_sha256" \
  --binding "$approved_binding"
```

For launch preparation, require `--forward-lock "$forward_lock" --forward-lock-fd "$forward_fd"`.
Pass the coordinator's already-held Linux exclusive flock descriptor through
to the checker. It validates the same inode and open file description via
`/proc/self/fdinfo`, without opening, taking, or unlocking the lock.
The coordinator holds all batch locks until the last verified teardown.
Do not pass lock descriptors to any Lima or guest process.

Build a fresh private `inputs` directory containing only:

```text
forward-inputs.json                     # stdout of the checked invocation
bedrock-v0.5.0-bundle-amd64.tar.zst
bedrock-v0.5.0-linux-amd64
bedrock-<approved-tag>-bundle-amd64.tar.zst
bedrock-<approved-tag>-linux-amd64
e2e-upgrade-exact-guest.sh               # from approved signed adapter source
source-harness/hack/e2e-init.sh
source-harness/hack/e2e/
target-harness/hack/e2e-upgrade.sh
target-harness/hack/e2e/lib.sh
target-harness/docs/backup.md
```

Use the exact Git tree entries from the pinned installer source and signed
`4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a`, respectively. The protected adapter
checks the complete selected path list, Git modes, and each blob's SHA-256
against pins installed with the launcher. Git supplies bytes but does not
supply their approval. Update the pins only after checking the signatures
and rehashing the named Git objects through each selected tree to its blobs.
Do not copy a mutable working tree. The guest rehashes both
archive and executable copies before running the harness. Do not expose
the host's home, source checkout, credentials, or approval files to the guest.

The grouped smoke CI test uses synthetic Git responses and works in a shallow
checkout or source archive. To check the exact harness bytes offline, use a
checkout containing the published `v0.5.0` tag and the pinned harness commit
from a trusted local Git bundle. Run this from the adapter source at that
checkout, with the approved Git and GnuPG tools:

```sh
PYTHONPATH=hack python3 -B -m unittest \
  test_release_smoke_forward.ForwardContractTest.test_actual_signed_harness_and_published_tag
```

The protected service passes `forward=ProtectedForward(...)` to
`launch_grouped_smoke`, with no separate forward entry in `stages` or
`replays`. The adapter uses the coordinator's held forward lock and verified
artifact paths. It assembles the file list above, checks the installed guest
script against its reviewed digest, and retains the checked frame for replay.
The service's `approve_base(binding)` supplies the independently approved
read-only base path and digest. Do not take that approval from a launch request.

The service's trusted provisioner must establish a separate private read-only
bind of the assembled tree, prove that consumers cannot reach writable aliases
to the tree or base, and confirm owned teardown. The host checks the effective
mount and the exact assembled tree before starting the guest. It retains the
handoff through guest teardown and requires confirmed handoff removal before
returning receipt bytes. The Python adapter does not acquire mount privileges.

## Authorized host invocation

Use a new, short, private `/var/tmp/brup.XXXXXXXX` `LIMA_HOME`, and a fresh
private forward evidence directory. Use a unique guest name derived from that
directory's random suffix. Recheck the host guards under the shared lock:
writable KVM; at least 28 CPUs, 36 GiB available RAM, 110 GiB free in the
qualification directory and 190 GiB free in `/var/tmp`.

Use QEMU amd64, 24 CPUs, 32 GiB memory and a 160 GiB disk, with the pinned
local base image and no Lima-provisioned containerd. Configure only the
`inputs` mount at the same absolute path, `writable: false`. Use the approved
read-only mount and offline guest network isolation. The guest requires nested
KVM, a clock within 60 seconds of the host at invocation, Open vSwitch and
Geneve modules, and the prepared utilities including a compatible `crictl`.
It uses only k0s's Unix CRI socket. It does not provision missing packages.
Do not use package or registry network fallback.

Under the coordinator's locks, use the approved [native guest runner](release-smoke-guest.md)
with `osd=False`. `runner.start()` starts the approved guest. `runner.forward()`
invokes `e2e-upgrade-exact-guest.sh` with the mounted input path and host UTC
epoch. The runner caps merged stdout and stderr at 16 MiB and fails on
overflow. Use bounded capture for every invocation.

The adapter runs the unmodified signed harness with `VERSION_A_ARCHIVES=0`,
`ASSERT_AUTHN=1`, `ARCH=amd64`, and k0s `v1.36.3+k0s.0` → `v1.36.3+k0s.1`.
It uses guest-local symlinks because the signed harness unlinks both archives.
It supplies an explicit source init bundle and target upgrade bundle.
`bedrock upgrade` only pulls if the bundle list is empty. There is no build,
registry push, repin, or substitute bundle.

## Evidence and teardown

Require guest exit 0, exactly one whole line `e2e-upgrade passed`, and exactly
one final JSON line `bedrock-forward-runtime/v1`. The record identifies the
same cluster UID at source initialization and after the target's encrypted
etcd restore. For Bedrock and Fabric it records the deployed reference, the
actual containerd index, its Linux amd64 manifest and config, and the owned
ready Pod UID, node, image ID and container ID. Each target observation also
requires the matching CRI container ID, name, Pod UID, and running state
from `crictl inspect --output json`, and a `RUNNING` containerd task with a
nonzero PID. Kubernetes 1.36.3 exposes CRI `ImageRef` as Pod `imageID`.
Accept only the approved repository with its exact index or Linux/amd64
manifest digest, or the exact config digest in its bare or `containerd://`
form. The task must separately prove the exact config via CRI `status.imageId`.
Legacy `status.imageRef` qualifies as task config proof only if `imageId` is
absent or empty and it reports that bare config digest.
The task records `image_config_digest` and `cri_digest_field`. Source
observations carry `task: null`.

The runtime record's `journal` is scoped to the monotonic replay window and
one kernel boot ID. It requires entries from three distinct, ordered k0s
controller invocations: published init, upgraded before restore, and restored.
The adapter samples the upgraded controller immediately before the signed
harness runs `bash -x "$restore_script"`. Only entries up to that boundary
count for the upgraded invocation. It samples the restored controller at
the signed harness's restore timestamp check and verifies it stays active
through runtime observation. An empty journal, `-- No entries --`, a stale
invocation, a missing epoch, or an image pull failure fails the forward check.

Keep the runner's complete merged `upgrade.log` and atomic `upgrade-exit.json`
in the private `StageRun.directory`. Sync and close the log before collecting
stage evidence. The runner's raw exit file must report integer `exit: 0`,
`interrupted: false`, `group_empty: true`, and a positive integer `process_group`.
An output truncation field blocks proof. The verifier also applies its own
hard limits of 64 MiB for the log and 64 KiB for the exit record.

Pass the checked frame and the exact two native records to
`replay_forward_evidence(run, frame, records)`. The file-backed
`forward_stage_observations(run, frame)` reads them from the pinned stage directory.
Return the six typed results to the host, which writes them with `write_observations`.
The signed harness's
terminal pass covers authn, DNS, pins, and the sealed snapshot restore. The
final runtime record covers the guest adapter's scoped journal and API event
checks for pull failures.

Each observation includes the SHA-256 of the complete `upgrade.log`, the
terminal JSON line including its newline, and the sorted JSON
`forward-inputs.json` bytes emitted by `--check`. Keep that exact frame with
the native runner records. The release identity observation also retains the
frame and the four checked runtime observations. The upgrade observation
retains the scoped journal, guest exit status, and `guest_exit_sha256` from
the exact `upgrade-exit.json` bytes.

Always call `runner.forward_teardown(nonce=run.nonce, binding_sha256=run.binding_sha256)`
after any start attempt, even after timeout or signal. The runner bounds
deletion and inventory commands to 90 seconds each. Require deletion exit 0,
a successful inventory with the private instance absent,
and no live owned QEMU, Lima host agent, SSH, or mount helper processes using
the unique Lima path or guest identifier. Record pre/post process and disk
inventory; use the exact command line and PID start time to disambiguate
processes. Do not erase the Lima home before the process and disk checks
pass. Then remove only the proven-owned private home and confirm it and any
owned mounts are absent. Require a fresh atomic cleanup receipt independent
of the upgrade exit file. Missing, inconsistent or failed cleanup blocks
the next guest. Retain a failed home and its evidence. Never retry on
disconnect without establishing the original process and teardown outcome.

Write the forward-native receipt atomically as `forward-native-teardown.json`
in the forward stage directory. A pass has
`schema: "bedrock-forward-native-teardown/v1"`, the coordinator `nonce` and
`binding_sha256`, the exact `guest` and `lima_home`, integer `delete_exit: 0`
and `list_exit: 0`, booleans `guest_absent: true` and `lima_home_absent: true`,
and empty `owned_disks`, `owned_mounts`, and `owned_processes` arrays. Record
disk absence in the post-delete inventory before removing the home. The
receipt supplements the inventory and command logs.

The coordinator owns both stage-level and batch-level `teardown.json`.
Read `FORWARD_NATIVE_TEARDOWN` with the coordinator's safe evidence reader
and pass the exact bytes to
`native_teardown_proof(raw, *, nonce, binding_sha256, guest, lima_home)`.
Use the returned typed values as `observed` for the forward stage's
`guest_absent`, `disks_absent`, `private_home_absent`, and `processes_absent`
leaves. Each has schema `bedrock-forward-native-teardown-proof/v1` and the
exact native `native_teardown_sha256`. Recompute and compare those values
when the coordinator checks the forward teardown, including its final
evidence reread. A generic passing leaf cannot replace the native receipt.

Save the verified binding, base digest, input receipt, launch config, logs,
exit codes, runtime observations and teardown receipt in the private evidence
directory. The release maintainer signs the grouped receipt over the exact
forward and teardown evidence hashes only after all gates pass.
