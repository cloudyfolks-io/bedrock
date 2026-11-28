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
   mapping as `guests`. Bind that mapping into admission. Under the approved
   locks, use the authorized `run.guest`:

   ```python
   runner = GuestRunner(
       identity=run.guest,
       evidence=run.directory,
       inputs=verified_guest_inputs,
       input_files=approved_relative_file_names,
       base=approved_base_image,
       base_sha256=approved_base_sha256,
       fixture=FixturePin(approved_contract, approved_contract_sha256, approved_executable),
       not_after=run.not_after,
       osd=False,
   )
   ```

2. Call `runner.start()`. It exclusively creates `/var/tmp/brup.<token>` and
   starts `br-<token>` through the pinned fixture. `osd=True` adds one
   unformatted 60 GiB raw disk named `osd-<token>`, with a 175 GiB root disk.
   The forward profile uses 24 CPUs, 32 GiB RAM, and a 160 GiB root disk.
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
4. Keep the runner available to the teardown path, including after a failed
   or interrupted `start()`. Call `runner.cleanup()` in that path regardless
   of the stage result. For a forward start attempt, call
   `runner.forward_teardown(nonce=run.nonce, binding_sha256=run.binding_sha256)`
   instead. It also publishes `forward-native-teardown.json` and returns the
   existing coordinator's typed observations. Split-stage launchers must keep
   the coordinator's cleanup callbacks and signals armed for this work.
   Cleanup returns `None` when no start was attempted; that is not a passing
   teardown proof. A cleanup exception requires reconciliation before reuse.

The forward launcher prepares the exact files in [the approved forward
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

## Required reviewed fixture

There is no approved live fixture in this tree. Stock Lima QEMU supplies a
default network backend; empty `networks` or a private socket on an additional
NIC do not remove it. The runner never falls back to stock Lima.

The launcher supplies the **independently approved** SHA-256 of this exact
contract file, along with the contract and executable paths. The executable
hash inside the contract binds the reviewed implementation. The runner checks
both files before creating a guest home or invoking a command. An operator
hashing arbitrary local files is not independent approval.

```json
{
  "schema": "bedrock-offline-single-lima-guest/v2",
  "host": "linux-amd64",
  "guest_limit": 1,
  "network": "isolated-control-only",
  "host_mounts": "one-read-only-input",
  "process_scope": "same-uid-private-home-token",
  "image_policy": "pinned-format-no-backing-or-external-data",
  "image_format": "qcow2",
  "fixture_log_limit_bytes": 67108864,
  "executable_sha256": "<reviewed executable SHA-256>"
}
```

Review the fixture, exact Lima/QEMU build and supporting files as a unit.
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
- `list` and `disk-list`: independently query Lima's current instance and
  disk inventories in this home. Print one JSON array of names on stdout;
  diagnostics go to stderr.
- `shell <guest> -- <argv...>`: execute the exact guest argv from `/`, with
  no TTY, agent forwarding or implicit host environment. The argv starts
  with `sudo /usr/bin/env -i PATH=… /bin/bash ...`.
- `delete <guest>` and `disk-delete <name>`: noninteractive forced deletion
  of the exact owned item. An independently confirmed already-absent item
  may return success. Leave other resources alone.

Put the Lima instance at `$LIMA_HOME/<guest>` and keep metadata within
`.runner`, `_config`, and `_disks`. All host helpers run unprivileged under
the runner UID. Any durable helper must carry the unique home token in its
observable argv until it exits. Durable helpers may outlive the start command
as separate, tracked processes; only the reviewed lifecycle may create them.
Durable helpers must close the command's stdout and stderr and enforce the
64 MiB aggregate on-disk diagnostic limit across fixture-owned logs, including
guest serial output. Transient commands must remain in the owned process
group. No detached mount namespace, privileged helper, unbounded diagnostics
or external state may escape these inventories.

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
