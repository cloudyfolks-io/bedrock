# Exact forward smoke contract

`release_smoke_forward.py --check` observes inputs. It cannot launch or
reserve a guest. The grouped coordinator owns authorization, host lifecycle,
and evidence signing. `e2e-upgrade-exact-guest.sh` runs only inside the
authorized disposable guest.

## Prepare read-only inputs

- Use the approved release binding JSON defined by `release_smoke_receipt.py`.
  Verify the staging signatures, immutable run and artifact, OCI graphs, and
  contents before invoking this adapter. Materialize the validated contiguous
  parts as `bedrock-$version-bundle-amd64.tar.zst`. The checked staged directory
  contains that file, its published-format `SHA256SUMS`, and the staged amd64
  binary. The forward and fresh install stages must consume that same bundle.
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

Extract harnesses using `GIT_NO_REPLACE_OBJECTS=1 git archive`, from the
pinned installer source and signed `4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a`,
respectively. Do not copy a mutable working tree. The guest rehashes both
archive and executable copies before running the harness. Do not expose
the host's home, source checkout, credentials, or approval files to the guest.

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
Geneve modules, and the prepared utilities. It does not provision missing
packages. Do not use package or registry network fallback.

With a clean host environment and the coordinator still holding its locks:

```bash
export LIMA_HOME="$forward_lima_home"
timeout --kill-after=30s 12m limactl start --name "$guest" --tty=false "$guest_config"
timeout --kill-after=45s 210m limactl shell --workdir / "$guest" \
  sudo /usr/bin/env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  /bin/bash "$inputs/e2e-upgrade-exact-guest.sh" "$inputs" "$(date -u +%s)" >"$evidence/upgrade.log" 2>&1
```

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
ready Pod UID, node, image ID and container ID. Match those four observations
to the two product identities in `forward-inputs.json`; save the JSON and hash
it separately from `upgrade.log`. Require the signed harness's authn, DNS,
pin and restore assertions, and the adapter's API-event and k0s-log checks
for pull failures.

Always run teardown after any start attempt, even after timeout or signal.
Bound `limactl delete --force` with `timeout --kill-after=15s 90s`. Require
exit 0, a successful `limactl list --json` with the private instance absent,
and no live owned QEMU, Lima host agent, SSH, or mount helper processes using
the unique Lima path or guest identifier. Record pre/post process and disk
inventory; use the exact command line and PID start time to disambiguate
processes. Do not erase the Lima home before the process and disk checks
pass. Then remove only the proven-owned private home and confirm it and any
owned mounts are absent. Require a fresh atomic cleanup receipt independent
of the upgrade exit file. Missing, inconsistent or failed cleanup blocks
the next guest. Retain a failed home and its evidence. Never retry on
disconnect without establishing the original process and teardown outcome.

A passing `teardown.json` has `schema: "bedrock-forward-teardown/v1"`, the
exact `guest` and `lima_home`, `delete_exit: 0`, `list_exit: 0`,
`guest_absent: true`, `owned_processes: []`, `owned_mounts: []`, and
`lima_home_absent: true`. Record disk absence in the post-delete inventory
before removing the home. The receipt supplements the inventory and command
logs; it cannot substitute for them.

Save the verified binding, base digest, input receipt, launch config, logs,
exit codes, runtime observations and teardown receipt in the private evidence
directory. The release maintainer signs the grouped receipt over the exact
forward and teardown evidence hashes only after all gates pass.
