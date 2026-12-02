"""Protected, first-stage launcher for the fresh-only core smoke."""

import hashlib
import json
import os
from contextlib import ExitStack
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType
from uuid import uuid4

import release_core_ceph_osd as ceph
import release_core_etcd_preload as etcd_preload
import release_core_managed_etcd as etcd
import release_core_panel as panel
import release_smoke_sqlite as sqlite
from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity
from release_core_runtime import PHASES, prepare_core_release_identity
from release_grouped_smoke import (
    SLOT_COMPLETION, SLOT_MARKER, StageGuest, StageRun, check_held_slot, evidence_bytes, hold_slot,
    pinned_evidence, run_owned_stage, write_record, write_record_at,
)
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, MAX_ARCHIVE_SIZE, OBJECT_ID, RUNTIME_LIMIT, SUMS, checked_file, checked_sums, names,
)
from release_smoke_guest import GuestRunner, LIMA_ROOT, SQLITE_CRI_UUID_FILE, defer_signals, sqlite_cri_uuid_bytes
from release_smoke_host import (
    approved_slot_locks, check_core_guest_teardown, check_host_capacity, check_protected_host,
    check_readonly_handoff, pinned_slot, record_core_guest_teardown, record_exists, write_observations,
)
from release_smoke_inputs import check_smoke_inputs, require_single_threaded_launcher
from release_smoke_receipt import SHA256, _matches
from release_stage_assets import private_scratch


STAGE = "fresh_install_sqlite"
RUNTIME_RECORDS = {
    f"work-release-identity-{phase}{suffix}": limit
    for phase in PHASES[STAGE]
    for suffix, limit in ((".log", RUNTIME_LIMIT), ("-exit.json", FORWARD_EXIT_LIMIT))
}


@dataclass(frozen=True)
class FreshProofPins:
    runtime_script_sha256: str
    ceph_script_sha256: str
    panel_script_sha256: str
    panel_test_sha256: str
    managed_etcd_files: dict
    managed_etcd_images: dict
    etcd_preload_binary_sha256: str
    sqlite_assets: dict
    sqlite_observer: Path


@dataclass(frozen=True)
class FreshGuestHandoff:
    source: Path
    input_files: tuple[Path, ...]
    base: Path
    base_sha256: str


@dataclass(frozen=True)
class FreshInstallStageEvidence:
    directory: Path
    nonce: str
    stage_sha256: str
    teardown_sha256: str


def _overlap(first, second):
    return first.is_relative_to(second) or second.is_relative_to(first)


def launch_fresh_install_stage(*, prepared, artifact_root, prove_artifact_isolation,
                               batch, not_after, locks, slot_directory, guest, fixture, pins,
                               authorize, check_idle, guest_root, open_guest_handoff, prove_guest_isolation,
                               install, setup_panel, collect_sqlite, sqlite_cri_disk=False,
                               verify_signed_attachment=None):
    """Run only the canonical fresh install stage under the shared quarantine.

    The protected service owns `prepared` and its checked, isolated artifact
    mount for the call. `authorize` and `check_idle` use the grouped launcher
    contract, including effective legacy fencing. All callbacks and approval
    pins come from the trusted service, outside the candidate checkout.

    `open_guest_handoff(run, inputs, frames)` assembles the exact verified assets
    at their original relative paths, the approved supplemental etcd tar and
    preload script, and seals the runtime frames and optional SQLite CRI disk
    UUID on `guest_root`. It yields a FreshGuestHandoff, removes the mount and reaps
    helpers on exit, including on partial setup. Entry must enforce
    `run.not_after` independently: stage signals are deferred until cleanup
    is registered. Keep the launcher single-threaded and its handlers intact.
    The isolation proof covers writable aliases, mount privileges, and the
    approved base. Never pass controlling FDs to children.
    For the dedicated disk the service must supply GuestRunner.start's protected
    signed attachment verifier. Only then pass the coordinator's allocation
    to `install` as `sqlite_log_uuid`. Never source the pin from the guest.
    `install(run, runner, inputs)` installs the exact offline release on the
    owned runner using the rebased guest paths and returns its observed
    kube-system UID. Enable `sqlite_cri_disk` only with the approved install
    that mounts the dedicated disk before either k0s service can start.
    `setup_panel(run, runner, guest_uid)` prepares the panel
    fixture and returns its observed VM UID. `collect_sqlite` implements
    run_fresh_sqlite's owned collector contract.

    The return describes one verified stage and its guest teardown. Quarantine
    persists for independent reconciliation; the service still owns the
    artifact mount. This entry point has no batch completion or signing path.
    """
    require_single_threaded_launcher()
    if type(sqlite_cri_disk) is not bool:
        raise ValueError("fresh smoke requires an explicit SQLite CRI disk policy")
    if sqlite_cri_disk and not callable(verify_signed_attachment):
        raise ValueError("fresh SQLite CRI disk requires a signed attachment verifier")
    check_protected_host(fixture, sqlite_cri_disk=sqlite_cri_disk)
    locks = approved_slot_locks(locks, slot_directory)
    if (not isinstance(guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", guest.name)
            or guest.lima_home != LIMA_ROOT / f"brup.{guest.name[3:]}"):
        raise ValueError("the canonical fresh stage requires an approved disk guest")
    if not_after.utcoffset() is None:
        raise ValueError("a timezone-aware slot approval deadline is required")
    if any(os.environ.get(key) for key in ("LIMA_HOME", "LIMA_INSTANCE", "KUBECONFIG")):
        raise ValueError("fresh smoke requires a clean host lab environment")
    for path in (batch, slot_directory.path, guest_root, artifact_root):
        if private_scratch(path) != path:
            raise ValueError("fresh smoke directories must be canonical")
    if any(_overlap(left, right) for left, right in (
        (batch, slot_directory.path), (batch, artifact_root), (guest_root, batch),
        (guest_root, slot_directory.path), (guest_root, artifact_root), (guest_root, prepared.directory),
    )):
        raise ValueError("fresh smoke guest, artifact, evidence and slot directories must be separate")
    if not all(_matches(SHA256, digest) for digest in (
        pins.runtime_script_sha256, pins.ceph_script_sha256, pins.panel_script_sha256, pins.panel_test_sha256,
        pins.etcd_preload_binary_sha256,
    )):
        raise ValueError("approved fresh proof script and binary digests are required")
    sqlite_assets = dict(pins.sqlite_assets)
    etcd_files = dict(pins.managed_etcd_files)
    etcd_images = {role: dict(image) for role, image in pins.managed_etcd_images.items()}
    batch_info = batch.lstat()
    guest_target = guest_root.lstat()
    deadline = min(not_after, prepared.expires_at)

    def require_current():
        if datetime.now(timezone.utc) >= deadline:
            raise ValueError("fresh smoke approval or artifact expired")

    with pinned_slot(slot_directory) as slot, hold_slot(locks) as held:
        require_current()
        if any(record_exists(slot, name) for name in (SLOT_MARKER, SLOT_COMPLETION)):
            raise ValueError("desktop slot is quarantined pending reconciliation")
        if any(batch.iterdir()) or any(guest_root.iterdir()):
            raise ValueError("fresh stage evidence and guest handoff target must be empty")
        binding = dict(prepared.binding)
        if authorize(batch, dict(binding), MappingProxyType({STAGE: guest})) is not True or check_idle() is not True:
            raise ValueError("the exact fresh stage and idle desktop slot are not authorized")
        check_host_capacity(batch, slot_directory.path, STAGE)
        artifact_mount = check_readonly_handoff(prepared.directory, artifact_root, prove_artifact_isolation)
        checked = check_smoke_inputs(prepared, handoff_root=artifact_root)
        for key in ("binding", "linux_binaries"):
            checked[key] = MappingProxyType(checked[key])
        inputs = MappingProxyType(checked)
        prepare_frames, replay_runtime = prepare_core_release_identity(
            inputs["bundle"], expected_binding=binding, expected_k0s=sqlite_assets["k0s_version"],
        )
        archive, binaries = names(binding["tag"])
        signed_sums = checked_sums(
            inputs["asset_directory"] / SUMS, binding["sha256sums_sha256"], (archive, *binaries),
        )
        if signed_sums[archive] != binding["bundle_sha256"]:
            raise ValueError("signed checksums differ from the approved fresh bundle")
        guest_inputs = MappingProxyType({
            "binding": inputs["binding"],
            "asset_directory": guest_root / inputs["asset_directory"].relative_to(artifact_root),
            "bundle": guest_root / inputs["bundle"].relative_to(artifact_root),
            "linux_binaries": MappingProxyType({
                arch: guest_root / path.relative_to(artifact_root) for arch, path in inputs["linux_binaries"].items()
            }),
        })
        guest_bundle, guest_binary = guest_inputs["bundle"], guest_inputs["linux_binaries"]["amd64"]
        if (guest_bundle != guest_inputs["asset_directory"] / archive
                or guest_binary != guest_inputs["asset_directory"] / binaries[0]):
            raise ValueError("fresh guest asset paths differ from the verified artifact")
        identity = _attempt_identity(binding, uuid4().hex)
        require_current()
        check_held_slot(held)
        if (not os.path.samestat(batch_info, batch.lstat()) or any(batch.iterdir())
                or not os.path.samestat(guest_target, guest_root.lstat()) or any(guest_root.iterdir())
                or not os.path.samestat(os.fstat(slot), slot_directory.path.lstat())):
            raise ValueError("fresh smoke admission directories changed")
        marker_digest = write_record_at(slot, SLOT_MARKER, {**identity, "batch": str(batch)})
        marker_info = os.stat(SLOT_MARKER, dir_fd=slot, follow_symlinks=False)

        def check_quarantine(slot_fd):
            if (not os.path.samestat(os.fstat(slot_fd), slot_directory.path.lstat())
                    or not os.path.samestat(batch_info, batch.lstat())
                    or record_exists(slot_fd, SLOT_COMPLETION)
                    or not record_exists(slot_fd, SLOT_MARKER)
                    or hashlib.sha256(evidence_bytes(SLOT_MARKER, slot_fd)).hexdigest() != marker_digest
                    or not os.path.samestat(marker_info, os.stat(SLOT_MARKER, dir_fd=slot_fd, follow_symlinks=False))):
                raise ValueError("fresh stage quarantine or evidence directory changed")

        write_record(batch / "started.json", {"nonce": identity["nonce"], "binding": binding})
        directory = batch / "run" / STAGE
        directory.parent.mkdir(mode=0o700)
        directory.mkdir(mode=0o700)
        info = directory.lstat()
        run = StageRun(identity["nonce"], identity["binding_sha256"], STAGE, directory, (info.st_dev, info.st_ino),
                       CORE_STAGE_CHECKS[STAGE], held, deadline, guest, None)

        frames = prepare_frames(run)
        target = json.loads(frames["core-runtime-inputs-deployed.json"][0])["target"]
        sqlite_cri_uuid = str(uuid4()) if sqlite_cri_disk else None
        if sqlite_cri_uuid is not None:
            raw = sqlite_cri_uuid_bytes(guest.name, sqlite_cri_uuid)
            frames = MappingProxyType({**frames, SQLITE_CRI_UUID_FILE: (raw, hashlib.sha256(raw).hexdigest())})
        sqlite_images = {role: {key: image[key] for key in ("ref", "manifest", "config")} for role, image in target.items()}
        runner = None
        teardown_sha256 = None
        live_observations = None
        replay_stage = None
        check_inputs = None
        handoff_stack = ExitStack()

        def capture(_run):
            nonlocal runner, replay_stage, check_inputs
            # A signal after __enter__ yields must wait for ExitStack to own __exit__.
            with defer_signals():
                handoff = handoff_stack.enter_context(open_guest_handoff(run, inputs, frames))
            require_current()
            if not isinstance(handoff, FreshGuestHandoff) or _overlap(handoff.source, guest_root):
                raise ValueError("fresh guest requires an isolated, approved handoff")

            def mount():
                return check_readonly_handoff(
                    handoff.source, guest_root, lambda source, root: prove_guest_isolation(source, root, handoff.base),
                )

            guest_mount = mount()

            def check_inputs():
                if (mount() != guest_mount or not os.statvfs(handoff.base).f_flag & os.ST_RDONLY
                        or check_readonly_handoff(prepared.directory, artifact_root, prove_artifact_isolation)
                        != artifact_mount):
                    raise ValueError("fresh stage input mount or base changed")
                runner.check_inputs()

            check_held_slot(held)
            runner = GuestRunner(
                identity=guest, evidence=directory, inputs=guest_root, input_files=handoff.input_files,
                base=handoff.base, base_sha256=handoff.base_sha256, fixture=fixture, not_after=deadline, osd=True,
                sqlite_cri_uuid=sqlite_cri_uuid,
            )
            check_inputs()
            if not {path.relative_to(guest_root) for path in (guest_bundle, guest_binary)} <= runner.input_files:
                raise ValueError("fresh guest bundle and binary must be in the sealed input tree")
            if not etcd_preload.INPUTS <= runner.input_files:
                raise ValueError("fresh guest requires the sealed supplemental etcd inputs")
            checked_file(guest_root / etcd_preload.ARCHIVE, etcd_images["etcd"]["archive_sha256"], MAX_ARCHIVE_SIZE)
            checked_file(guest_root / etcd_preload.BINARY, pins.etcd_preload_binary_sha256, etcd_preload.BINARY_LIMIT)
            checked_file(guest_bundle, signed_sums[archive], MAX_ARCHIVE_SIZE)
            checked_file(guest_binary, signed_sums[binaries[0]], MAX_ARCHIVE_SIZE)
            checked_file(guest_root / sqlite.RUNTIME_SCRIPT, pins.runtime_script_sha256, 128 * 1024)
            check_inputs()
            require_current()
            check_quarantine(slot)
            check_held_slot(held)
            if sqlite_cri_disk:
                runner.start(verify_signed_attachment=verify_signed_attachment)
                guest_uid = install(run, runner, guest_inputs, sqlite_log_uuid=sqlite_cri_uuid)
            else:
                runner.start()
                guest_uid = install(run, runner, guest_inputs)
            if not _matches(OBJECT_ID, guest_uid) or guest_uid == "00000000-0000-0000-0000-000000000000":
                raise ValueError("fresh install did not identify the owned cluster")
            ceph_pins = ceph.capture_ceph_osd(
                run, runner=runner, expected_guest_uid=guest_uid, script_sha256=pins.ceph_script_sha256,
            )
            vm_uid = setup_panel(run, runner, guest_uid)
            _, panel_pins = panel.capture_core_panel(
                run, runner, expected_guest_uid=guest_uid, expected_vm_uid=vm_uid,
                script_sha256=pins.panel_script_sha256, test_sha256=pins.panel_test_sha256,
            )
            capture_etcd, replay_etcd = etcd.prepare_core_managed_etcd(
                expected_binding=binding, expected_guest_uid=guest_uid, expected_input_sha256=etcd_files,
                expected_images=etcd_images,
            )
            preload_pins = etcd_preload.capture_etcd_preload(
                run, runner, expected_guest_uid=guest_uid, expected_image=etcd_images["etcd"],
                binary_sha256=pins.etcd_preload_binary_sha256,
            )
            _, etcd_pins = capture_etcd(run, runner, seconds=3600)
            sqlite_live, runtime_pins = sqlite.run_fresh_sqlite(
                run, inputs, runner=runner, prepare_frames=prepare_frames, guest_uid=guest_uid,
                assets=sqlite_assets, observer_dir=pins.sqlite_observer, collect=collect_sqlite,
            )
            bounds = tuple(sqlite_live["cold_boot"]["enrollment_bounds_utc_ns"])

            def replay_stage():
                with pinned_evidence(run) as fd:
                    def read(limits):
                        return {name: evidence_bytes(name, fd, limit=limit) for name, limit in limits.items()}

                    sqlite_observed = sqlite.validate_sqlite_evidence(
                        run, inputs, guest=guest.name, lima_home=str(guest.lima_home), guest_uid=guest_uid,
                        images=sqlite_images, assets=sqlite_assets, observer_dir=pins.sqlite_observer,
                        records=read(dict.fromkeys(sqlite.SQLITE_NATIVE_RECORDS, sqlite.LIMIT)), enrollment_bounds=bounds,
                    )
                    if sqlite_observed != sqlite_live:
                        raise ValueError("SQLite replay differs from the original owned phase results")
                    runtime = replay_runtime(
                        run, expected_guest_uid=guest_uid, records=read(RUNTIME_RECORDS), capture_sha256=dict(runtime_pins),
                    )
                    return {
                        **sqlite_observed,
                        "release_identity": {**runtime, "sqlite": sqlite_observed["release_identity"]},
                        "ceph_osd": ceph.replay_ceph_osd(
                            run, expected_guest_uid=guest_uid, records=read(ceph.LIMITS), capture_sha256=ceph_pins,
                        ),
                        **panel.replay_core_panel(
                            run, expected_guest_uid=guest_uid, expected_vm_uid=vm_uid, test_sha256=pins.panel_test_sha256,
                            records=read(panel.LIMITS), capture_sha256=panel_pins,
                        ),
                        "managed_etcd": {
                            **replay_etcd(run, read(etcd.RECORDS), capture=etcd_pins),
                            "preload": etcd_preload.replay_etcd_preload(
                                run, expected_guest_uid=guest_uid, expected_image=etcd_images["etcd"],
                                binary_sha256=pins.etcd_preload_binary_sha256,
                                records=read(etcd_preload.LIMITS), capture_sha256=preload_pins,
                            ),
                        },
                    }

        def verify_stage():
            nonlocal live_observations
            check_inputs()
            live_observations = replay_stage()

        def teardown(_run):
            nonlocal teardown_sha256
            try:
                if runner is not None and runner.cleanup() is not None:
                    teardown_sha256 = record_core_guest_teardown(run, runner)
            finally:
                handoff_stack.close()
                if not os.path.samestat(guest_target, guest_root.lstat()) or any(guest_root.iterdir()):
                    raise ValueError("fresh guest handoff removal is unconfirmed")

        def verify_teardown():
            if teardown_sha256 is not None:
                check_core_guest_teardown(run, expected_summary_sha256=teardown_sha256)

        run_owned_stage(run, capture, teardown, verify_stage, verify_teardown)
        if teardown_sha256 is None:
            raise ValueError("owned fresh guest teardown did not confirm absence")
        check_held_slot(held)

    # Reacquisition proves that no child kept a controlling descriptor.
    with hold_slot(locks) as held, pinned_slot(slot_directory) as slot:
        check_quarantine(slot)
        verify_teardown()
        observations = replay_stage()
        if observations != live_observations:
            raise ValueError("retained fresh stage evidence changed during cleanup")
        check_held_slot(held)
        require_current()

        def before_link():
            check_quarantine(slot)
            check_held_slot(held)
            require_current()

        stage_sha256 = write_observations(run, "stage", run.checks, observations, before_link=before_link)
    return FreshInstallStageEvidence(directory, run.nonce, stage_sha256, teardown_sha256)
