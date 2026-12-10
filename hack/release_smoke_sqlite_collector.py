"""Collect owned SQLite deployment and retained-disk custody phases."""

import os
import stat
from datetime import datetime, timezone
from pathlib import Path
from time import time_ns

from release_core_fresh_install import HARNESS_ROOT
from release_core_runtime import FRAME_SCHEMA, SCHEMA as RUNTIME_SCHEMA
from release_grouped_smoke import evidence_bytes, pinned_evidence
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, MAX_ARCHIVE_SIZE, RUNTIME_LIMIT, check_runtime_images, checked_file,
    clean_guest_command_exit, private_bytes,
)
from release_smoke_forward_stage import GUEST_SCRIPT_SHA256, harness_files
from release_smoke_receipt import MAX_JSON_BYTES, SHA256, _matches, _require_fields
from release_smoke_sqlite import (
    ENROLLMENT_FIELDS, LIMIT, OBSERVER, RUNTIME_CAPTURE_SECONDS, RUNTIME_SCRIPT, check_copy,
    check_deployed, check_enrolled, check_fresh_runner, check_frozen, digest, facts, json_bytes,
    lease_time, phase_record, read_json, read_observer, receipt, require, sqlite_request,
)
from release_smoke_sqlite_runtime_guest import CUSTODY_RECEIPTS, CUSTODY_SCRIPTS, REQUEST_LIMIT

ASSETS = Path("sqlite/assets")
ASSET_HASHES = {"k0s": "k0s_sha256", "k0s-airgap.tar": "airgap_sha256", "busybox.tar": "busybox_tar_sha256"}
OBSERVER_DIR = Path("sqlite/observer")
MIGRATE = Path("sqlite/bin/bedrock-migrate")
DEPLOY_LOG = "work-fresh-sqlite-deployed.log"
DEPLOY_EXIT = "work-fresh-sqlite-deployed-exit.json"
DEPLOY_FRAME = Path("core-runtime-inputs-deployed.json")
DEPLOY_LIMITS = {DEPLOY_LOG: RUNTIME_LIMIT, DEPLOY_EXIT: FORWARD_EXIT_LIMIT}
COMMON = ("schema", "stage", "nonce", "binding_sha256", "guest", "lima_home", "guest_uid")

# Git modes and SHA-256 from the reviewed signed c6685466 source.
SQLITE_HARNESS = {
    "hack/e2e-grouped-sqlite-fixture.sh": ("100644", "0497955be51cc9f1870e118458281c4fe635e05eafe726ebb5c6a46537e7cbd1"),
    "hack/e2e-managed-sqlite-source.sh": ("100644", "b16b20fefa93cc7ee1385dee6020d126235167f90598399b836faf4255b55d19"),
    "hack/e2e-managed-sqlite-worker.sh": ("100644", "47ed4f9d044211256df493e518ab65284ffef3976e96dc7eb008ef9495768e5a"),
    "hack/e2e-managed-sqlite-worker-confirm.sh": ("100644", "8c1348ccc2abfab49aad89bf498445f03388c24f748734e3bb8583a451f5c879"),
    "hack/e2e-managed-sqlite-recovery.sh": ("100644", "287df001e8991e41e03e43c1ec6648f4974aeac4726900d38e417001505f049d"),
    "hack/e2e-managed-sqlite-copy.sh": ("100644", "a6d14355f71704d76ac1c06e18bea4087252cc5d9803e104ae6f19cdce0642e7"),
    "hack/e2e/grouped-sqlite-boot.sh": ("100644", "01517cee519e3c907f8c4b1b502234fdd58da2a47c37355c89ebfe19ca8e02e1"),
    "hack/e2e/grouped-sqlite-custody.sh": ("100644", "b5e88bab75e9caf2ebc7538b8f12878b1fa0cbb0b9643aed4e0d80f9932ea91a"),
    "hack/e2e/lib.sh": ("100644", "1f3ef09530b50a995c5a9eb28104dd16f462121ab7d9c9e26bb6ec1a3ee708b9"),
    "hack/e2e/tenant/clusters.sh": ("100644", "bd1215aeaf749427e823567d4adc14e3b457662bd5a41662dfabea5b14f63371"),
}
STATIC_PINS = {
    **{HARNESS_ROOT / path: sha for path, (_, sha) in SQLITE_HARNESS.items()},
    **{OBSERVER_DIR / name: sha for name, sha in OBSERVER.items()},
    Path(RUNTIME_SCRIPT): GUEST_SCRIPT_SHA256,
}
SQLITE_FILES = frozenset({
    *STATIC_PINS, *(ASSETS / name for name in ASSET_HASHES), ASSETS / "assets.json", MIGRATE,
})


def sqlite_mount_files(repo, source_sha, observer_dir):
    """Return small fixture bytes and executable flags for the protected assembler.

    The caller has verified its binding and the signature of source_sha. Merge
    identical shared files (notably source-harness/hack/e2e/lib.sh) once.
    """
    files = harness_files(repo, source_sha, HARNESS_ROOT, SQLITE_HARNESS, SQLITE_HARNESS)
    raw = Path(__file__).with_name(RUNTIME_SCRIPT).read_bytes()
    require(digest(raw) == GUEST_SCRIPT_SHA256, "installed SQLite runtime sampler pin mismatch")
    files[Path(RUNTIME_SCRIPT)] = (raw, True)
    files.update({OBSERVER_DIR / name: (raw, False) for name, raw in read_observer(observer_dir).items()})
    return files


def check_sqlite_mount(runner, assets, migrate_sha256):
    """Verify the exact SQLite paths within the runner's sealed input tree."""
    require(_matches(SHA256, migrate_sha256), "SQLite requires an independent migration binary pin")
    require(SQLITE_FILES <= runner.input_files and os.statvfs(runner.inputs).f_flag & os.ST_RDONLY,
            "SQLite requires all pinned inputs on the read-only handoff")
    root = runner.inputs
    for path, pin in STATIC_PINS.items():
        checked_file(root / path, pin, 64 * 1024)
    require(read_json(private_bytes(root / ASSETS / "assets.json", MAX_JSON_BYTES)) == assets,
            "mounted SQLite assets receipt differs from the independent pins")
    checked_file(root / MIGRATE, migrate_sha256, 128 * 1024**2)
    require(stat.S_IMODE((root / MIGRATE).lstat().st_mode) == 0o500,
            "mounted SQLite migration binary must be owner-executable")
    for name, field in ASSET_HASHES.items():
        checked_file(root / ASSETS / name, assets[field], MAX_ARCHIVE_SIZE)


def owned_output(run, limits, pins):
    pins = dict(pins)
    _require_fields(pins, limits, "owned SQLite capture pins")
    with pinned_evidence(run) as directory:
        records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in limits.items()}
    require(all(digest(raw) == pins[name] for name, raw in records.items()),
            "SQLite evidence differs from the owned capture")
    return records


def deployed_collector(run, inputs, *, prepare_frames, guest_uid, assets, migrate_sha256):
    """Return the single-use deployed member of run_fresh_sqlite's collector.

    guest_uid is from the independently pinned install capture. Use the same
    frame preparer and approval pins as run_fresh_sqlite. The collector supplies
    no receipt for the unimplemented phases.
    """
    frame_raw, frame_pin = prepare_frames(run)[DEPLOY_FRAME.name]
    frame = read_json(frame_raw)
    target = frame["target"]
    images = {role: {key: pin[key] for key in ("ref", "manifest", "config")} for role, pin in target.items()}
    request = sqlite_request(run, inputs, run.guest.name, str(run.guest.lima_home), guest_uid, images, dict(assets))
    expected_runtime = {key: request[key] for key in COMMON if key != "guest_uid"}
    expected_runtime.update(schema=FRAME_SCHEMA, phase="deployed")
    _require_fields(frame, (*expected_runtime, "target"), "SQLite deployment runtime frame")
    facts(frame, expected_runtime, "deployment runtime frame")
    expected_runtime["schema"] = RUNTIME_SCHEMA
    wrapper = {key: request[key] for key in COMMON}
    attempted = False

    def collect(runner, phase, payload, *, max_bytes, deadline):
        nonlocal attempted
        require(phase == "deployed", "SQLite collector only supports deployed")
        require(not attempted, "SQLite deployment collector already attempted")
        attempted = True
        require(type(payload) is bytes and payload == json_bytes(request),
                "SQLite deployment collector received a different request")
        # The runner caps both streams at 64 KiB before the native projection.
        require(type(max_bytes) is int and RUNTIME_LIMIT <= max_bytes <= LIMIT and deadline == run.not_after,
                "SQLite deployment collector received different bounds")
        require(datetime.now(timezone.utc) < deadline, "SQLite deployment approval expired")
        check_fresh_runner(run, runner)
        check_sqlite_mount(runner, request["assets"], migrate_sha256)
        require(DEPLOY_FRAME in runner.input_files and digest(frame_raw) == frame_pin,
                "SQLite requires the independently pinned deployment frame")
        checked_file(runner.inputs / DEPLOY_FRAME, frame_pin, MAX_JSON_BYTES, size=len(frame_raw))
        pins = runner.capture_sqlite_runtime(
            phase, frame_pin, GUEST_SCRIPT_SHA256, seconds=RUNTIME_CAPTURE_SECONDS, deployment=True,
        )
        records = owned_output(run, DEPLOY_LIMITS, pins)
        clean_guest_command_exit(records[DEPLOY_EXIT])
        runtime = read_json(records[DEPLOY_LOG])
        _require_fields(runtime, (*expected_runtime, "observations"), "SQLite deployment runtime")
        facts(runtime, expected_runtime, "deployment runtime")
        observations = runtime["observations"]
        observed_uid = check_runtime_images(observations, {"deployed": target})
        require(observed_uid == guest_uid, "SQLite deployment runtime differs from the installed cluster")
        deployed = {"guest_uid": observed_uid}
        for item in observations:
            deployed[item["role"]] = {
                **{key: item[key] for key in ("ref", "manifest", "config")},
                **{key: item["pod"][key] for key in ("deployment_uid", "pod_uid", "container_id")},
                "runtime_config": item["task"]["image_config_digest"],
            }
        check_deployed(deployed, request)
        raw = json_bytes({**wrapper, "phase": phase, "evidence": deployed})
        require(len(raw) <= max_bytes and datetime.now(timezone.utc) < deadline,
                "SQLite deployment response exceeded its bounds")
        return raw

    return collect


def custody_collector(run, inputs, *, prepare_frames, guest_uid, assets, observer_dir, migrate_sha256, collect):
    """Return a run_fresh_sqlite collector; collect supplies only live enrolled/restored.

    The deployed member authenticates the immutable request and mounted pins.
    Before mutation, this member matches the saved predecessor to the capture
    from this invocation and checks it with the original stage validators.
    """
    deployed = deployed_collector(run, inputs, prepare_frames=prepare_frames, guest_uid=guest_uid,
                                  assets=assets, migrate_sha256=migrate_sha256)
    observer = read_observer(observer_dir)
    manifest = json_bytes({name: STATIC_PINS[HARNESS_ROOT / "hack" / name] for name in CUSTODY_SCRIPTS})
    phases = iter(("deployed", "enrolled", "frozen", "copied", "restored"))
    next_phase = next(phases)
    owned_runner = expected_request = enrolled_raw = enrollment_bounds = enrolled = live = frozen_raw = None

    def require_saved(phase, raw):
        with pinned_evidence(run) as directory:
            retained = evidence_bytes(f"sqlite-{phase}.json", directory, limit=LIMIT)
        require(retained == json_bytes(read_json(raw)) + b"\n",
                f"SQLite {phase} predecessor was not saved from this capture")

    def capture(runner, phase, payload, *, max_bytes, deadline):
        nonlocal next_phase, owned_runner, expected_request, enrolled_raw, enrollment_bounds, enrolled, live, frozen_raw
        require(next_phase is not None and phase == next_phase, "SQLite custody phase is out of order or already attempted")
        next_phase = None
        check_fresh_runner(run, runner)
        require(owned_runner is None or runner is owned_runner, "SQLite custody runner changed")
        require(type(max_bytes) is int and RUNTIME_LIMIT <= max_bytes <= LIMIT and deadline == run.not_after
                and datetime.now(timezone.utc) < deadline, "invalid SQLite custody capture bounds")
        options = {"max_bytes": max_bytes, "deadline": deadline}
        if phase == "deployed":
            native = deployed(runner, phase, payload, **options)
            owned_runner = runner
            expected_request = read_json(payload)
        elif phase == "enrolled":
            require(payload == json_bytes(expected_request), "SQLite custody enrollment request changed")
            before = time_ns()
            native = enrolled_raw = collect(runner, phase, payload, **options)
            enrollment_bounds = (before, time_ns())
        else:
            if phase == "frozen":
                require_saved("enrolled", enrolled_raw)
                _, enrollment = phase_record("enrolled", ENROLLMENT_FIELDS, enrolled_raw, expected_request)
                enrolled = check_enrolled(enrollment, expected_request, observer, *enrollment_bounds)
                _, source_sha, _, worker_sha, _ = enrolled
                live = enrollment["live"]
                expected_request.update(service_uid=enrollment["service_uid"], source_receipt_sha256=source_sha,
                                        worker_receipt_sha256=worker_sha, lease=live["lease"], handles=live["handles"])
            elif phase == "copied":
                require_saved("frozen", frozen_raw)
            require(payload == json_bytes(expected_request), "SQLite custody request differs from validated predecessor")
            if phase in CUSTODY_RECEIPTS:
                require(len(payload) <= REQUEST_LIMIT, "SQLite custody request exceeds its byte cap")
                label = f"work-fresh-sqlite-{phase}"
                log, exit_record = f"{label}.log", f"{label}-exit.json"
                pins = runner.capture_sqlite_custody(phase, payload, manifest, migrate_sha256)
                records = owned_output(run, {log: RUNTIME_LIMIT, exit_record: FORWARD_EXIT_LIMIT}, pins)
                clean_guest_command_exit(records[exit_record])
                response = read_json(records[log])
                _require_fields(response, ("phase", "request_sha256", "receipt"), "owned SQLite custody response")
                facts(response, {"phase": phase, "request_sha256": digest(payload)}, "custody response")
                doc, receipt_sha = receipt(response["receipt"])
                native = json_bytes({**{key: expected_request[key] for key in COMMON},
                                     "phase": phase, "evidence": {"receipt": response["receipt"]}})
                if phase == "frozen":
                    frozen_lease = check_frozen(doc, expected_request, enrolled)
                    require(frozen_lease >= lease_time(live["after"]["lease_renew_time"]),
                            "SQLite freeze Lease predates live enrollment")
                    expected_request["frozen_receipt_sha256"] = receipt_sha
                    frozen_raw = native
                else:
                    source, _, worker, _, _ = enrolled
                    expected_request["retained_handles"] = check_copy(
                        doc, expected_request["frozen_receipt_sha256"], source, worker, live["handles"],
                    )
                    expected_request["retained_copy_sha256"] = receipt_sha
            else:
                native = collect(runner, phase, payload, **options)
        require(type(native) is bytes and 0 < len(native) <= max_bytes and datetime.now(timezone.utc) < deadline,
                "SQLite custody response exceeded its bounds")
        next_phase = next(phases, None)
        return native

    return capture
