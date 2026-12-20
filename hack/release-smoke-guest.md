# Grouped smoke desktop guest runner

`release_smoke_guest.py` is a Python interface for the trusted, single-threaded
Linux amd64 desktop launcher. It has no launch CLI. The launcher owns slot
admission, resource floors, locks, approval expiry, artifact preparation, and
stage evidence. A runner owns a single guest and at most one blank OSD.

## Launcher interface

1. Before admission, call `new_guest_identity()` for each of `forward`,
   `fresh_install_sqlite` and `databases`. It returns `GuestIdentity(name,
   lima_home)` without creating the home. Convert each identity to the
   coordinator's `StageGuest(name, lima_home)` and pass the stage-name
   mapping as `guests`. Bind that mapping into admission. The protected
   launcher admits the independently pinned executable before taking locks.
   It gives each stage adapter `(run, inputs, start_guest)`. After checking
   the stage's exact private input tree, use the launcher's factory:

   ```python
   runner = start_guest(
       inputs=verified_guest_inputs,
       input_files=approved_relative_file_names,
       base=approved_base_image,
       base_sha256=approved_base_sha256,
   )
   ```

2. The factory creates `/var/tmp/brup.<token>` and starts the authorized guest
   through the pinned fixture. For SQLite and databases it attaches one
   unformatted 60 GiB raw OSD and uses a 175 GiB root disk. The forward
profile uses 24 CPUs, 32 GiB RAM, and a 160 GiB root disk.
   For OSD stages, keep `run.directory` on the batch filesystem. The runner
   checks it and `/var/tmp` before allocation and once per second during
   commands. Below 25 GiB free on either filesystem, it stops the active
   command and fails the stage. The floor does not block teardown.
3. Run `runner.forward()` for the exact forward stage. It invokes the approved
   guest script with the mounted input path and the host UTC epoch. It returns
   `upgrade.log`. Other adapters use
   `runner.shell(relative_script, args, seconds=deadline, label=unique_label)`,
   which returns `work-<label>.log`. Verify native results before writing stage
   evidence. Command completion alone is not a passing smoke result.
4. Stages are trusted service code. The workload facade keeps lifecycle
   calls out of their API; it does not isolate arbitrary Python code.
   The launcher retains the runner through teardown, including after failed
   or interrupted startup. It derives teardown evidence from the owned
   cleanup, including `forward-native-teardown.json` for forward. An absent
   runner or failed cleanup cannot produce a passing receipt.

The forward stage belongs to the schema-1 grouped receipt only. It upgrades
the published v0.5.0, and the lean release, with `upgradeFrom: []`, is not
such a target: see [the forward contract](e2e-upgrade-exact.md). The forward
launcher prepares the exact files in [the approved forward
contract](e2e-upgrade-exact.md). Reuse the authenticated published v0.5.0 and
verified staged archives and binaries. Run the existing input checker with the
held forward lock descriptor, and populate `source-harness` and `target-harness`
from the pinned Git archives. Supply the relative file list from that approved
assembly, including the exact adapter and `forward-inputs.json`. Keep the
base and these inputs immutable with no writable aliases until teardown. The
runner checks the local base SHA-256, file identity and input layout. It does
not replace release authentication or the forward runtime verifier.

Paths must be absolute, canonical and use ASCII letters, digits, `/`, `.`,
`_`, or `-`. The evidence and input trees are separate owner-only `0700`
directories. The input tree contains exactly the reviewed file list, with
`0400` data and `0500` executables. Directory or file symlinks, extra files
and hard-linked input files are rejected. The only guest mount is this input
tree at the same absolute path, read-only. The runner mounts no evidence path.

## Pinned direct QEMU fixture

The fixture uses direct QEMU with `-nodefaults` and `-no-user-config`, one
explicit restricted user-mode NIC, and one owner-only Unix socket for SSH.
It starts inside the approved launcher's delegated cgroup and loopback-only
network namespace. The namespace must differ from the pinned desktop host
namespace. Never use the normal desktop namespace, a TCP listener, stock
Lima defaults, or an extra NIC. The guest's DHCP default route terminates
inside the restricted backend, so the unchanged install harness can find its
interface.

The launcher supplies the **independently approved** SHA-256 of this exact
contract file, along with the contract and executable paths. The executable
hash inside the contract binds the reviewed implementation. The runner checks
both files before creating a guest home or invoking a command. An operator
hashing arbitrary local files is not independent approval.

```json
{
  "schema": "bedrock-offline-single-qemu-guest/v3",
  "host": "linux-amd64",
  "guest_limit": 1,
  "network": "private-loopback-restricted-user",
  "host_mounts": "one-read-only-input",
  "process_scope": "same-uid-private-home-token",
  "image_policy": "pinned-format-no-backing-or-external-data",
  "image_format": "qcow2",
  "fixture_log_limit_bytes": 67108864,
  "executable_sha256": "<reviewed executable SHA-256>"
}
```

Review the fixture, exact QEMU build and supporting files as a unit.
Before any start, the fixture must enforce the described topology from the
first VM instruction: no uplink, outbound connection, extra NIC, default
slirp, automatic forward, host agent credentials, host QEMU or SSH config, or
download fallback. Only the independently reviewed isolated control transport
may be active; its exact interface and runtime checks belong to that review.
The independently approved `image_format` is `raw` or `qcow2`. The fixture
must use the exact local image, digest and explicit format in the request.
Reject any backing layer or external data file, including references that
would resolve locally. Image inspection must not open those dependencies.
Verify the effective guest config and sole read-only mount before starting
QEMU. A check after a potentially connected guest starts is too late.

Build the fixture from the independently reviewed signed source:

```sh
python3 -B hack/release_smoke_qemu_build.py \
  --tool-pins "$approved_desktop_profile" \
  --image-format qcow2 \
  --output "$empty_private_output"
```

The profile has exactly `tools`, `runtime`, `launcher_unit`, and
`host_netns_inode`. `tools` maps `qemu`, `qemu-img`, `ssh`, `ssh-keygen`, `nc`,
`xorriso`, `loader`, `firmware-code`, `firmware-vars`, and `libslirp` to independently
approved `{ "path": "...", "sha256": "..." }` entries. Use canonical paths
under root-owned parents. `runtime` lists the other approved loader and
package dependencies in the same entry shape. The pinned loader checks
that the actual resolved libraries are in that closure before QEMU runs.
For the optional fresh SQLite CRI disk, also pin `mkfs.ext4` (the canonical
`mke2fs` executable), its resolved libraries, and `/etc/mke2fs.conf` in
`runtime`. The emitted contract advertises this capability with
`"sqlite_cri_disk":"bedrock-sqlite-cri"`. A profile without the formatter keeps
the original disk contract.
Include the real Python interpreter, `/bin/sh` target and loader cache
(when present) in the approved runtime list. Provision these files in
the service's independently attested immutable runtime snapshot, including
`/`, `/etc`, Python, and the library search directories. The provisioner
must attest that snapshot before the protected service starts. Keep
that snapshot and its bytes fixed through teardown, with no writable alias.
The fixture refuses writable runtime views and verifies the closure again
before SSH commands. Pin the active desktop
network namespace inode measured outside the service. `launcher_unit`
names the actual approved non-root systemd service. Approve the emitted
contract digest independently of the checkout and installer. Pass the
contract and executable as `FixturePin` to `launch_grouped_smoke`.

`preflight` runs the verified executable bytes before any slot lock. It
checks the private network, delegated cgroup, and root-controlled tool
and runtime hashes. Its only success response is
`{"profile":"bedrock-offline-single-qemu-guest/v3","network":"private-loopback-restricted-user"}`.

`hack/release-smoke-desktop-network.yml` stages policy for that existing
inactive service. It requires a root-authorized desktop provisioning step
and does not start the service. Supply a protected read-only base image
and a protected read-only input mount for each guest. Guest input mount
paths are reproduced inside the guest with a single 9p export. The NoCloud
seed authorizes one per-run SSH key after proving this mount. It installs
no packages. The approved base and fixture must supply the signed offline
guest prerequisites, including compatible `crictl` for the forward proof.

Run `bash hack/qualify-release-smoke-qemu.sh` on desktop before approving
the executable. This offline qualification requires a real `xorriso`
CIDATA build and extraction. Normal CI may skip the ISO case.

The runner copies the pinned executable into `.runner` in the exclusive
`LIMA_HOME`. The fixture is called there with private HOME, XDG and temporary
directories, a fixed system PATH, closed inherited descriptors and null
stdin. Do not look up credentials or contexts through system user or SSH
defaults. The backend accepts only:

- `check-image <request.json>`: inspect the exact pinned local file and report
  one JSON object `{"format":"qcow2","sha256":"<digest>","backing":null,"external_data":null}`
  on stdout. Use the checked format in the object. Exit nonzero if safety
  cannot be verified. This command cannot open external dependencies or
  create a disk or guest; it runs before either allocation.
- `start <request.json>`: recheck the image and dependency policy against
  the exact file used for boot, validate the recorded request, build the reviewed
  isolated configuration and start exactly its guest noninteractively.
  `guest-config.json` is a fixture request, with no stock Lima fallback.
- `disk-create <name> 60GiB`: create the single requested raw OSD in
  `$LIMA_HOME/_disks/<name>` with no format or mount.
- `disk-create <name> 8GiB`: available only for the fresh SQLite CRI disk
  named `sqlite-cri-<guest token>` in a request that also includes the OSD.
  The fixture formats a newly allocated owner-only regular image as ext4.
  Before QEMU attaches the image, the fixture verifies its fresh filesystem
  metadata and UUID. It never mounts a disk on the host.
- `list` and `disk-list`: query the owned QEMU cgroup and disk inventory.
  Print one JSON array of names on stdout;
  diagnostics go to stderr.
- `shell <guest> -- <argv...>`: execute the exact guest argv from `/`, with
  no TTY, agent forwarding or implicit host environment. The argv starts
  with `sudo /usr/bin/env -i PATH=… /bin/bash ...`.
- `delete <guest>` and `disk-delete <name>`: noninteractive forced deletion
  of the exact owned item. An independently confirmed already-absent item
  may return success. Leave other resources alone.

The runner retains `LIMA_HOME` as the variable for its private run directory.
Put the QEMU instance at `$LIMA_HOME/<guest>` and keep metadata within
`.runner`, `_config`, and `_disks`. All host helpers run unprivileged under
the runner UID. Any durable helper must carry the unique home token in its
observable argv until it exits. Durable helpers may outlive the start command
as separate, tracked processes; only the reviewed lifecycle may create them.
QEMU daemonizes inside its owned cgroup. The fixture has no outer guest
serial console, monitor, or graphical output. Transient commands stay in
the runner's owned process group. Cleanup drains the exact scoped cgroup
before it removes the instance and attached disks. The runner independently
checks host process and mount inventory before deleting its disks.

The trusted `launch_fresh_install_stage` caller can enable `sqlite_cri_disk`
only with the approved guest mount admission. The coordinator generates the
per-guest UUID and adds `sqlite-cri-disk.json` to the sealed inputs, containing
`guest`, `disk`, `serial` and `filesystem_uuid`. The runner checks this allocation
against the protected service's verified signed attachment for the prepared image
before boot. QEMU attaches the preformatted disk with virtio serial
`bedrock-sqlite-cri`, separate from the boot disk and Ceph OSD. The guest
must admit the exact serial and filesystem UUID before mounting it writable.

## Fresh panel and streaming evidence

The protected fresh SQLite adapter calls `release_core_panel.capture_core_panel`
with its owned `GuestRunner`. Put the approved `hack/e2e/tenant/panel.sh` and
Linux/amd64 `dist/e2e-tenant.test` in the sealed guest input tree. Build the
test binary from the same signed harness with `CGO_ENABLED=0 go test -c -tags
e2e -o dist/e2e-tenant.test ./test/e2e/tenant`. Pass independently approved
digests as `script_sha256` and `test_sha256`. The host verifies the mounted
`panel.sh` against its pin before invocation. The runner must have the same
approval deadline as the stage and provide the structured
`capture_fresh_check(..., check="panel")` API.

After deployment, call `release_core_panel_fixture.prepare_panel_fixture`
with the same owned runner and the independently established `kube-system`
UID. Include every file in `release_core_panel_fixture.INPUTS` in the
sealed input tree and pass its independently approved SHA-256 using the
relative `Path` as the key. Source `release/images.txt` from the exact
release bundle. The fixture uses a separate `panel-fixture` structured
capture; the adapter must allowlist it alongside `panel`.

The fixture checks the guest UID before mutation and requires the pinned
Cirros image to be present in local containerd. It prepares the
`acme-web` / `web` / `vm1` inventory and the `carol` project viewer. It
retains the `admin` and `carol` tokens at
`/var/lib/bedrock/e2e-panel-tokens/{admin,carol}` in a root-owned `0700`
directory, with root-owned `0600` files. It strips inherited POSIX ACLs
from the working directory before issuing credentials. Keep the fixture's
returned VM UID and capture digests outside the evidence directory. Pass
that UID to `capture_core_panel` as `expected_vm_uid`.

The install must provide `/var/lib/bedrock/e2e-admin-password` as a
root-owned `0600` file, the local IPv4 API VIP, k0s admin kubeconfig,
platform CA, and the console/API/SSO host mappings. Never put credential
files in the input mount. Use a new disposable guest after a failed fixture
attempt.

Keep the returned log and exit digests plus the original cluster, VM and
binary pins outside the evidence directory. `replay_core_panel` checks
`work-fresh-panel.log` and `work-fresh-panel-exit.json` against those pins
and derives the separate `panel_login` and `streaming` observations. Require
both observations to match their stage leaves on replay. The guest suppresses
all raw test and fixture diagnostics; the native JSON contains only the
selected test, attempt, fixture identity, and allowlisted assertions. The
hosted tenant suite continues using the same test in verbose mode.

## Cleanup evidence

Commands get monotonic deadlines, capped by approval expiry except for
cleanup. Start is bounded to 12 minutes, forward to 210 minutes, and each
cleanup command to 90 seconds. The runner stops the owned process group,
reaps the command leader, and checks that the whole group is empty before
advancing. TERM and KILL waits are bounded. A missing process-group proof
blocks cleanup evidence and retains the private home.

The runner captures pipes in memory before writing evidence. The limit is
16 MiB for regular commands and 64 KiB per stream for structured collection.
During cleanup, deletion diagnostics and inventory stderr are truncated
at 64 KiB. Inventory stdout must be complete within 64 KiB; excess stdout
blocks the cleanup proof. Deletion and its follow-up inventory run
even if evidence writes fail; proof still requires successful evidence writes.
The runner records output and exit status, pre/post deletion process and disk
inventories, and matching mounts from `/proc`. It verifies the
instance and OSD paths independently of the fixture's lists. Only after the
deletion commands, lists and host checks pass does it remove the proven-owned
home and check absence again. `guest-cleanup.json` is written atomically
after this final check. The coordinator requires the separate native forward
record and its own per-check evidence, bound to the run nonce and release.

Focused coverage runs without Lima, KVM, slot locks or network operations
on unprivileged Linux amd64:

```sh
python3 -B -m unittest discover -s hack -p test_ci_release_smoke_guest.py
```
