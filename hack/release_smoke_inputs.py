"""Prepare the verified offline bytes for a grouped Bedrock smoke run."""

import os
import shutil
import tempfile
from datetime import datetime, timezone
from pathlib import Path

from release_offline_staging import verify_offline_staging
from release_smoke_receipt import INDEX, _check_binding, _matches, _require_fields
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, _digest, private_scratch

# Matches release/values/fabric.yaml and the confirmed signed Fabric v1.2.7 receipt.
FABRIC_REF = (
    "ghcr.io/cloudyfolks-io/fabric:v1.2.7@"
    "sha256:d7bcafc2d5418c5961e83ec14a75ce7d35c251688dff7e40d2bfeee68f8fe382"
)
BUNDLE_PINS = ("k0s_version", "k0s_airgap_digest", "fabric_verifier_digest")


def require_unexpired(expires_at):
    """Recheck the verified artifact expiry before using prepared inputs."""
    if not isinstance(expires_at, datetime) or expires_at.utcoffset() is None:
        raise ValueError("verified stage expiration must be timezone-aware")
    if datetime.now(timezone.utc) >= expires_at:
        raise ValueError("approved smoke staging artifact is expired")


def _assemble_bundle(bundle, expected):
    parts = sorted(bundle.parent.glob(f"{bundle.name}.part[0-9][0-9]"))
    if shutil.disk_usage(bundle.parent).free < DISK_RESERVE + sum(part.stat().st_size for part in parts):
        raise ValueError("insufficient disk space to assemble the verified smoke bundle")
    with bundle.open("x+b") as output:
        for part in parts:
            with part.open("rb") as source:
                shutil.copyfileobj(source, output, CHUNK_SIZE)
        output.seek(0)
        if _digest(output) != expected:
            raise ValueError("assembled smoke bundle checksum mismatch")
        os.fchmod(output.fileno(), 0o400)


def prepare_smoke_inputs(zip_path, *, out_parent, approval, trusted_root):
    """Return private paths to exact staged payloads; caller owns the returned directory.

    Supply approval from independent protected configuration, including the exact
    smoke receipt binding and expiry from verified stage provenance. `trusted_root`
    must also come from trusted configuration. The ZIP cannot supply any of these.
    """
    _require_fields(approval, ("binding", "expires_at", *BUNDLE_PINS), "smoke approval")
    _check_binding(approval["binding"])
    binding = approval["binding"].copy()
    if binding["fabric_ref"] != FABRIC_REF:
        raise ValueError("smoke binding must use the confirmed Fabric v1.2.7 index")
    approved = {field: approval[field] for field in BUNDLE_PINS}
    if not isinstance(approved["k0s_version"], str) or not approved["k0s_version"]:
        raise ValueError("an approved k0s version is required")
    if not all(_matches(INDEX, approved[field]) for field in BUNDLE_PINS[1:]):
        raise ValueError("approved k0s airgap and Fabric verifier digests are required")
    expires_at = approval["expires_at"]
    require_unexpired(expires_at)

    directory = Path(tempfile.mkdtemp(prefix="bedrock-smoke.", dir=private_scratch(out_parent)))
    try:
        verified = verify_offline_staging(
            zip_path, out_parent=directory, binding=binding, approved=approved, trusted_root=trusted_root, retain_oci=True,
        )
        require_unexpired(expires_at)
        assets = verified["asset_directory"]
        prefix = f"bedrock-{binding['tag']}"
        bundle = assets / f"{prefix}-bundle-amd64.tar.zst"
        _assemble_bundle(bundle, binding["bundle_sha256"])
        binaries = {arch: assets / f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")}
        for path in directory.rglob("*"):
            path.chmod(0o700 if path.is_dir() else 0o400)
        for binary in binaries.values():
            binary.chmod(0o500)
        require_unexpired(expires_at)
        return {
            "directory": directory, "asset_directory": assets,
            "raw_oci": verified["raw_oci"], "oci_layout": verified["oci_layout"],
            "bundle": bundle, "linux_binaries": binaries, "binding": binding, "expires_at": expires_at,
        }
    except BaseException:
        shutil.rmtree(directory)
        raise
