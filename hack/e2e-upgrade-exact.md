# Exact smoke guest script and teardown

The lean release is a fresh install only. The fresh-only core smoke
(`release_fresh_smoke.py`, checked by `release_core_evidence.py`) qualifies it.
`test_ci_release_lean_gate.py` keeps the grouped forward stage out of it.
There is no forward upgrade smoke: the Bedrock operator applies a newer
release over an older one without a host upgrade, and no harness upgrades a
published release in place.

`e2e-upgrade-exact-guest.sh` stays only as the pinned runtime sampler of the
core and SQLite smokes. Its single entry, `--fresh-runtime <inputs> <phase>
<sha256>`, reads a checked runtime input frame and prints the observed Bedrock
and Fabric runtime graph. `release_smoke_support.py` holds the shared input and
bundle checks and the digest pin of the script. Update that pin only with a
reviewed change of the script bytes.

## Teardown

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
