"""Verify the local artifacts emitted by the disabled offline staging workflow."""

import base64
import hashlib
import os
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile
from contextlib import contextmanager
from pathlib import Path

from release_bundle_contents import METADATA_LIMIT, json_mapping, tar_entries, verify_bundle
from release_smoke_receipt import INDEX, RELEASE_WORKFLOW, REPOSITORY, _check_binding, _match_github, _require_fields
from release_stage_assets import (
    CHUNK_SIZE, DISK_RESERVE, SIGNATURE, SUMS, _assets, _file_state, private_scratch, verify_checksums, verify_zip_digest,
)
from release_stage_oci import verify_layout

ATTESTATION = "staging-attestation.json"
ATTESTATION_SIGNATURE = "staging-attestation.sigstore.json"
BUILD_METADATA = "bedrock-oci.build-metadata.json"
TRUSTED_ROOT = Path("/opt/bedrock-release-tools/sigstore-trusted-root.json")
SCHEMA = "bedrock-offline-staging/v1"
GITHUB_REPOSITORY = f"https://github.com/{REPOSITORY}"
ISSUER = "https://token.actions.githubusercontent.com"
MAIN_REF = "refs/heads/main"
IDENTITY = f"{GITHUB_REPOSITORY}/{RELEASE_WORKFLOW}@{MAIN_REF}"
MAX_ZIP_SIZE = 16 * 1024**3
MAX_OCI_TAR_SIZE = 3 * 1024**3
MAX_OCI_MEMBERS = 4096


class BoundedZipReader:
    """Limit central-directory reads before ZipFile parses any members."""

    def __init__(self, stream):
        self.stream = stream

    def __getattr__(self, name):
        return getattr(self.stream, name)

    def read(self, size=-1):
        if size > CHUNK_SIZE:
            raise ValueError("staging ZIP metadata exceeds the read limit")
        if size < 0:
            size = CHUNK_SIZE + 1
        data = self.stream.read(size)
        if len(data) > CHUNK_SIZE:
            raise ValueError("staging ZIP metadata exceeds the read limit")
        return data


class RawOCIMember(tarfile.TarInfo):
    def _proc_member(self, archive):
        # GNU tar writes this layout with plain directory and regular headers.
        if self.type not in (tarfile.REGTYPE, tarfile.DIRTYPE):
            raise ValueError("invalid raw OCI archive entry type")
        return super()._proc_member(archive)


class HashingReader:
    def __init__(self, source):
        self.source = source
        self.digest = hashlib.sha256()

    def read(self, size):
        data = self.source.read(size)
        self.digest.update(data)
        return data


def verify_blob(directory, name, signature, binding, trusted_root):
    try:
        from cryptography import x509
    except ImportError as exc:
        raise ValueError("Python cryptography is required to verify Fulcio certificate extensions") from exc

    bundle = json_mapping((directory / signature).read_bytes())
    _require_fields(bundle, ("mediaType", "verificationMaterial", "messageSignature"), "Sigstore blob bundle")
    if bundle["mediaType"] != "application/vnd.dev.sigstore.bundle.v0.3+json":
        raise ValueError("expected a Sigstore v0.3 blob signature")
    material = bundle["verificationMaterial"]
    if set(material) - {"certificate", "tlogEntries", "timestampVerificationData"}:
        raise ValueError("expected one leaf certificate in the Sigstore bundle")
    _require_fields(material["certificate"], ("rawBytes",), "Sigstore leaf certificate")
    raw = base64.b64decode(material["certificate"]["rawBytes"], validate=True)
    subprocess.run(
        ("cosign", "verify-blob", "--trusted-root", str(trusted_root),
         "--certificate-identity", IDENTITY, "--certificate-oidc-issuer", ISSUER,
         "--bundle", signature, name),
        cwd=directory, check=True, stdout=subprocess.DEVNULL, timeout=60,
        env={"PATH": os.environ.get("PATH", os.defpath)},
    )
    cert = x509.load_der_x509_certificate(raw)
    source = binding["source_sha"]
    invocation = f"{GITHUB_REPOSITORY}/actions/runs/{binding['run_id']}/attempts/{binding['run_attempt']}"
    # Cosign authenticates this leaf. Fulcio encodes these GitHub claims as DER UTF8String.
    for oid, claim, expected in (
        (9, "build signer URI", IDENTITY), (10, "build signer digest", source),
        (12, "source repository", GITHUB_REPOSITORY), (13, "source digest", source), (14, "source ref", MAIN_REF),
        (18, "build config URI", IDENTITY), (19, "build config digest", source),
        (20, "build trigger", "workflow_dispatch"), (21, "run invocation URI", invocation),
    ):
        try:
            actual = cert.extensions.get_extension_for_oid(x509.ObjectIdentifier(f"1.3.6.1.4.1.57264.1.{oid}"))
        except x509.ExtensionNotFound as exc:
            raise ValueError(f"missing Fulcio {claim}") from exc
        encoded = expected.encode("ascii")
        if actual.value.value != bytes((0x0C, len(encoded))) + encoded:
            raise ValueError(f"Fulcio {claim} mismatch")


def verify_attestation(directory, binding, raw_oci, entries):
    doc = json_mapping((directory / ATTESTATION).read_bytes())
    _require_fields(doc, (
        "schema", "repository", "version", "source_sha", "run_id", "run_attempt", "artifact_name",
        "bedrock_image", "fabric_ref", "bundle_digest", "oci", "files",
    ), "offline staging attestation")
    index = binding["bedrock_index"]
    _match_github(doc, {
        "schema": SCHEMA, "repository": REPOSITORY, "version": binding["tag"], "source_sha": binding["source_sha"],
        "run_id": binding["run_id"], "run_attempt": binding["run_attempt"],
        "artifact_name": f"offline-assets-{binding['run_attempt']}",
        "bedrock_image": f"ghcr.io/{REPOSITORY}:{binding['tag']}@{index}",
        "fabric_ref": binding["fabric_ref"], "bundle_digest": f"sha256:{binding['bundle_sha256']}",
    }, "staging attestation")
    oci = doc["oci"]
    _require_fields(oci, ("archive", "build_metadata", "index", "platforms"), "attested OCI")
    _match_github(oci, {"archive": raw_oci, "build_metadata": BUILD_METADATA, "index": index}, "attested OCI")
    platforms = oci["platforms"]
    _require_fields(platforms, ("linux/amd64", "linux/arm64"), "attested OCI platforms")
    files = doc["files"]
    if not isinstance(files, list) or len(files) != len(entries):
        raise ValueError("wrong offline attestation inventory length")
    for record, (name, entry) in zip(files, sorted(entries.items()), strict=True):
        _require_fields(record, ("name", "size", "digest"), "attested member")
        _match_github(record, {"name": name, "size": entry.file_size}, "attested member")
    if any(not isinstance(value, str) or not re.fullmatch(INDEX, value)
           for value in (*platforms.values(), *(record["digest"] for record in files))):
        raise ValueError("invalid offline attestation digest")
    return {record["name"]: record["digest"] for record in files}, {"index": index, "platforms": platforms}


def extract_entry(archive, entry, target):
    digest = hashlib.sha256()
    size = 0
    with archive.open(entry) as source, target.open("xb") as output:
        while chunk := source.read(CHUNK_SIZE):
            size += len(chunk)
            if size > entry.file_size:
                raise ValueError(f"staging member exceeds its declared size: {entry.filename}")
            output.write(chunk)
            digest.update(chunk)
    if size != entry.file_size:
        raise ValueError(f"staging member differs from its declared size: {entry.filename}")
    return f"sha256:{digest.hexdigest()}"


@contextmanager
def verified_raw_oci(path, build_metadata, expected_digest=None, *, for_import=False):
    if shutil.disk_usage(path.parent).free < DISK_RESERVE + path.stat().st_size:
        raise ValueError("insufficient disk space to verify the raw OCI layout")
    with tempfile.TemporaryDirectory(prefix="raw-layout.", dir=path.parent) as temp:
        layout = Path(temp)
        (layout / "blobs/sha256").mkdir(parents=True)
        dirs = {"blobs", "blobs/sha256"}
        digests = {}
        with path.open("rb") as source:
            reader = HashingReader(source) if expected_digest else source
            with tarfile.open(fileobj=reader, mode="r|", tarinfo=RawOCIMember, bufsize=CHUNK_SIZE) as archive:
                extract_raw_layout(archive, layout, dirs, digests)
            if expected_digest and f"sha256:{reader.digest.hexdigest()}" != expected_digest:
                raise ValueError("retained raw OCI differs from its signed digest")
        if dirs:
            raise ValueError("raw OCI archive is missing blob store directories")
        yield layout, verify_layout(layout, build_metadata, for_import=for_import), digests


def extract_raw_layout(archive, layout, dirs, digests):
    for member in tar_entries(archive, limit=MAX_OCI_MEMBERS):
        if member.isdir() and member.name in dirs and member.size == 0:
            dirs.remove(member.name)
            continue
        metadata = member.name in ("oci-layout", "index.json")
        if (
            not member.isreg() or not 0 < member.size <= (METADATA_LIMIT if metadata else MAX_OCI_TAR_SIZE)
            or (not metadata and not re.fullmatch(r"blobs/sha256/[0-9a-f]{64}", member.name))
        ):
            raise ValueError(f"invalid raw OCI archive entry: {member.name}")
        name = Path(member.name)
        with archive.extractfile(member) as source, (layout / name).open("xb") as output:
            if metadata:
                data = source.read()
                output.write(data)
                digests[name] = hashlib.sha256(data).hexdigest()
            else:
                shutil.copyfileobj(source, output, CHUNK_SIZE)
                digests[name] = name.name  # verify_layout checks the content address.


def verify_offline_staging(zip_path, *, out_parent, binding, approved, trusted_root,
                           retain_layout=False, retain_oci=False):
    """Consume locally available bytes bound to a pre-authenticated release receipt."""
    _check_binding(binding)
    scratch = private_scratch(out_parent)
    trusted_root = trusted_root.resolve(strict=True)
    raw_oci = f"bedrock-oci-{binding['bedrock_index'].removeprefix('sha256:')}.tar"
    extra = {ATTESTATION: 64 * 1024, ATTESTATION_SIGNATURE: 64 * 1024,
             raw_oci: MAX_OCI_TAR_SIZE, BUILD_METADATA: METADATA_LIMIT}

    directory = Path(tempfile.mkdtemp(prefix="bedrock-assets.", dir=scratch))
    retained = None
    try:
        with (
            tempfile.TemporaryDirectory(prefix="bedrock-staging.", dir=scratch) as staging,
            os.fdopen(os.open(zip_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream,
        ):
            staging = Path(staging)
            if not 0 < os.fstat(stream.fileno()).st_size <= MAX_ZIP_SIZE:
                raise ValueError("staging ZIP exceeds the archive size limit")
            original = verify_zip_digest(stream, binding["artifact_digest"])
            with zipfile.ZipFile(BoundedZipReader(stream)) as archive:
                binary, bundle, parts = _assets(archive, binding["tag"], extra)
                entries = {entry.filename: entry for entry in archive.infolist()}
                if any(entry.compress_type != zipfile.ZIP_STORED or entry.compress_size != entry.file_size
                       for entry in entries.values()):
                    raise ValueError("offline staging ZIP must store uncompressed entries")
                total = sum(entry.file_size for entry in entries.values())
                if total > MAX_ZIP_SIZE or shutil.disk_usage(scratch).free < DISK_RESERVE + total:
                    raise ValueError("offline staging assets exceed the extraction budget")
                for name in (ATTESTATION, ATTESTATION_SIGNATURE):
                    extract_entry(archive, entries.pop(name), staging / name)
                verify_blob(staging, ATTESTATION, ATTESTATION_SIGNATURE, binding, trusted_root)
                hashes, expected_oci = verify_attestation(staging, binding, raw_oci, entries)
                for name, entry in entries.items():
                    target = staging if name in extra else directory
                    if extract_entry(archive, entry, target / name) != hashes[name]:
                        raise ValueError(f"offline attestation digest mismatch for {name}")
            if _file_state(original) != _file_state(os.fstat(stream.fileno())):
                raise ValueError("staged ZIP changed during verification")
            verify_blob(directory, SUMS, SIGNATURE, binding, trusted_root)
            checksums = verify_checksums(directory, binary, bundle, parts)
            _match_github(binding, checksums, "staged checksums")
            result = {"asset_directory": directory, "binding": {"bedrock_index": expected_oci["index"], **checksums}}
            raw_digest = hashes[raw_oci] if retain_layout or retain_oci else None
            with verified_raw_oci(
                staging / raw_oci, staging / BUILD_METADATA, raw_digest, for_import=retain_layout,
            ) as (layout, observed, digests):
                if observed != expected_oci:
                    raise ValueError("raw OCI graph differs from attested index or platform digests")
                verify_bundle(directory, binding, binding["fabric_ref"], approved)
                if retain_layout or retain_oci:
                    retained = layout.rename(scratch / f"{directory.name}.oci")
                    result["oci_layout"] = retained
                if retain_oci:
                    result["raw_oci"] = (staging / raw_oci).rename(directory / raw_oci)
                    result["file_digests"] = {
                         **{directory / name: hashes[name].removeprefix("sha256:") for name in (*binary, SUMS, raw_oci)},
                        **{retained / name: digest for name, digest in digests.items()},
                    }
        return result
    except BaseException:
        shutil.rmtree(directory)
        if retained is not None:
            shutil.rmtree(retained)
        raise
