"""Fixtures for the release smoke tests: signed-bundle and OCI image layouts."""

import hashlib
import io
import json
import subprocess
import tarfile

import release_smoke_support as support




def sha(data):
    return hashlib.sha256(data).hexdigest()


def put(path, data):
    path.write_bytes(data)
    path.chmod(0o600)
    return sha(data)


BEDROCK = "ghcr.io/cloudyfolks-io/bedrock"
FABRIC = "ghcr.io/cloudyfolks-io/fabric"
FABRIC_INDEX = f"sha256:{'2' * 64}"
TARGET_VERSION = "v1.0.0"


def tar_bytes(files):
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w") as tar:
        for entry, body in files.items():
            member = tarfile.TarInfo(entry)
            member.size = len(body)
            tar.addfile(member, io.BytesIO(body))
    return raw.getvalue()


def image_layout(tagged, *, indexed=True, pinned=True, architecture="amd64"):
    files = {"oci-layout": b'{"imageLayoutVersion":"1.0.0"}'}

    def blob(media_type, value):
        raw = json.dumps(value).encode()
        digest = sha(raw)
        files[f"blobs/sha256/{digest}"] = raw
        return {"mediaType": media_type, "digest": f"sha256:{digest}", "size": len(raw)}

    platform = {"os": "linux", "architecture": "amd64"}
    config = blob("application/vnd.oci.image.config.v1+json", {**platform, "architecture": architecture, "tag": tagged})
    manifest = blob("application/vnd.oci.image.manifest.v1+json", {"schemaVersion": 2, "config": config})
    root = manifest
    if indexed:
        root = blob("application/vnd.oci.image.index.v1+json", {
            "schemaVersion": 2, "manifests": [{**manifest, "platform": platform}],
        })
    names = [tagged]
    if pinned:
        names.append(f"{tagged.rsplit(':', 1)[0]}@{root['digest']}")
    aliases = [{**root, "annotations": {support.IMAGE_REF: name, support.IMAGE_NAME: name}} for name in names]
    files["index.json"] = json.dumps({"schemaVersion": 2, "manifests": aliases}).encode()
    ref = f"{tagged}@{root['digest']}" if pinned else tagged
    return {"ref": ref, "digest": root["digest"], "manifest": manifest["digest"], "config": config["digest"]}, tar_bytes(files)


def make_bundle(directory, version, k0s, *, target):
    archive, binaries = support.names(version)
    binary_sha = put(directory / binaries[0], version.encode())
    bedrock, bedrock_tar = image_layout(f"{BEDROCK}:{version}", indexed=target, pinned=target)
    fabric, fabric_tar = image_layout(f"{FABRIC}:v1.2.7")
    image = bedrock["ref"]
    files = {support.image_file(product["ref"]): data for product, data in ((bedrock, bedrock_tar), (fabric, fabric_tar))}
    bundle = dict(version=version, k0sVersion=k0s, image=image, arch="amd64", imageDigest=bedrock["digest"],
                  images=[dict(ref=p["ref"], digest=p["digest"], file=support.image_file(p["ref"]))
                          for p in (bedrock, fabric)])
    release = dict(version=version, k0sVersion=k0s, image=image, images=[fabric["ref"]],
                   bedrockChecksums={"amd64": f"sha256:{binary_sha}"})
    raw = tar_bytes({
        "bundle.yaml": json.dumps(bundle).encode(),
        **{f"images/{name}": data for name, data in files.items()},
        "release/release.yaml": json.dumps(release).encode(),
    })
    result = subprocess.run(("zstd", "-zc"), input=raw, check=True, capture_output=True)
    archive_sha = put(directory / archive, result.stdout)
    sums = (f"{archive_sha}  {archive}\n{binary_sha}  {binaries[0]}\n{'7' * 64}  {binaries[1]}\n").encode()
    return archive, binary_sha, archive_sha, put(directory / support.SUMS, sums), {"bedrock": bedrock, "fabric": fabric}


def binding_for(products, bundle_hash, sums_hash):
    return dict(
        repository=support.REPOSITORY, tag=TARGET_VERSION, source_sha="8" * 40,
        bedrock_index=products["bedrock"]["digest"], fabric_ref=products["fabric"]["ref"], bundle_sha256=bundle_hash,
        sha256sums_sha256=sums_hash, artifact_digest=f"sha256:{'9' * 64}", run_id=1, run_attempt=1, artifact_id=2,
    )
