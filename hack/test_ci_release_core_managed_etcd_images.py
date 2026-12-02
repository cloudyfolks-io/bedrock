import json
import shutil
import subprocess
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import release_core_managed_etcd as managed
import release_smoke_forward as forward
from release_bundle_contents import IMAGE_NAME, IMAGE_REF
from test_release_smoke_forward import BEDROCK, FABRIC, TARGET_VERSION, image_layout, put, sha, tar_bytes


INDEX = "application/vnd.oci.image.index.v1+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LAYER = "application/vnd.oci.image.layer.v1.tar"


def encoded(value):
    return json.dumps(value).encode()


def fixture_image(tagged, *, bundled):
    files = {"oci-layout": b'{"imageLayoutVersion":"1.0.0"}'}

    def blob(media_type, raw):
        digest = sha(raw)
        files[f"blobs/sha256/{digest}"] = raw
        return {"mediaType": media_type, "digest": f"sha256:{digest}", "size": len(raw)}

    platform = {"architecture": "amd64", "os": "linux"}
    layer = blob(LAYER, tar_bytes({"fixture": tagged.encode()}))
    config = blob(CONFIG, encoded({**platform, "rootfs": {"type": "layers", "diff_ids": [layer["digest"]]}}))
    manifest = blob(MANIFEST, encoded({"schemaVersion": 2, "mediaType": MANIFEST, "config": config, "layers": [layer]}))
    upstream = {"schemaVersion": 2, "mediaType": INDEX, "manifests": [{**manifest, "platform": platform}]}
    root = blob(INDEX, encoded(upstream)) if bundled else manifest
    by_digest = f"{tagged.rsplit(':', 1)[0]}@{root['digest']}"
    if bundled:
        aliases = [{**root, "annotations": {IMAGE_REF: name, IMAGE_NAME: name}} for name in (tagged, by_digest)]
    else:
        aliases = [{**root, "annotations": {IMAGE_REF: by_digest}, "artifactType": CONFIG}]
    files["index.json"] = encoded({"schemaVersion": 2, "mediaType": INDEX, "manifests": aliases})
    return {
        "ref": f"{tagged}@{root['digest']}" if bundled else tagged,
        "digest": root["digest"], "manifest": manifest["digest"], "config": config["digest"],
    }, files, upstream


@unittest.skipUnless(shutil.which("zstd"), "requires zstd for a packed bundle fixture")
class ManagedEtcdImagePinsTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.enterContext(patch.object(forward, "yaml_mapping", forward.json_mapping))
        self.controller, self.controller_files, _ = fixture_image(managed.IMAGES["controller"], bundled=True)
        self.etcd, self.etcd_files, self.upstream = fixture_image(managed.IMAGES["etcd"], bundled=False)
        self.bundle = self.root / "bedrock.tar.zst"
        self.archive = self.root / "etcd.tar"
        self.index = self.root / "upstream-index.json"
        self.bundle_sha = self.write_bundle()
        self.archive_sha = put(self.archive, tar_bytes(self.etcd_files))
        self.index_sha = put(self.index, encoded(self.upstream))

    def write_bundle(self, *, declare_controller=True, include_controller=True, arch="amd64"):
        bedrock, bedrock_tar = image_layout(f"{BEDROCK}:{TARGET_VERSION}")
        fabric, fabric_tar = image_layout(f"{FABRIC}:v1.2.7")
        images = (bedrock, fabric, self.controller) if declare_controller else (bedrock, fabric)
        metadata = {"arch": arch, "images": [
            {"ref": image["ref"], "digest": image["digest"], "file": forward.image_file(image["ref"])}
            for image in images
        ]}
        members = {"bundle.yaml": encoded(metadata),
                   "release/release.yaml": encoded({"images": [image["ref"] for image in images]}),
                   "images/" + forward.image_file(bedrock["ref"]): bedrock_tar,
                   "images/" + forward.image_file(fabric["ref"]): fabric_tar}
        if include_controller:
            members["images/" + forward.image_file(self.controller["ref"])] = tar_bytes(self.controller_files)
        result = subprocess.run(("zstd", "-zc"), input=tar_bytes(members), check=True, capture_output=True)
        return put(self.bundle, result.stdout)

    def prepare(self, **overrides):
        args = {"bundle_sha256": self.bundle_sha, "etcd_archive": self.archive, "etcd_archive_sha256": self.archive_sha,
                "etcd_upstream_index": self.index, "etcd_upstream_index_sha256": self.index_sha}
        return managed.prepare_managed_etcd_image_pins(self.bundle, **(args | overrides))

    def test_derives_exact_bundle_and_manifest_only_supplemental_pins(self):
        self.assertEqual(self.prepare(), {
            "controller": self.controller | {"archive_sha256": self.bundle_sha},
            "etcd": self.etcd | {"archive_sha256": self.archive_sha},
        })
        self.assertNotEqual(self.controller["digest"], self.controller["manifest"])
        self.assertEqual(self.etcd["digest"], self.etcd["manifest"])
        _, legacy = forward.bundle_metadata(self.bundle, self.bundle_sha)
        self.assertEqual(set(legacy), {"bedrock", "fabric"})

    def test_refuses_wrong_hashes_for_each_source(self):
        for field in ("bundle_sha256", "etcd_archive_sha256", "etcd_upstream_index_sha256"):
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, "digest mismatch|approval pin"):
                self.prepare(**{field: "a" * 64})

    def test_refuses_missing_or_wrong_controller_in_rehashed_bundle(self):
        for options, message in (
            ({"declare_controller": False}, "does not identify an exact"),
            ({"include_controller": False}, "missing or unreadable"),
            ({"arch": "arm64"}, "exact Linux/amd64"),
        ):
            with self.subTest(options=options), self.assertRaisesRegex(ValueError, message):
                self.prepare(bundle_sha256=self.write_bundle(**options))
        # A digest-bound OCI archive may still omit a named layer.
        layer = next(name for name, raw in self.controller_files.items() if not raw.startswith(b"{"))
        del self.controller_files[layer]
        with self.assertRaisesRegex(ValueError, "missing or invalid OCI descriptor"):
            self.prepare(bundle_sha256=self.write_bundle())

    def test_refuses_wrong_platform_or_manifest_from_rehashed_upstream(self):
        child, = self.upstream["manifests"]
        for children, message in (
            ([child, child], "expected one Linux/amd64 manifest"),
            ([child | {"platform": {"os": "linux", "architecture": "arm64"}}], "expected one Linux/amd64 manifest"),
            ([child | {"digest": "sha256:" + "f" * 64}], "missing or invalid OCI descriptor"),
            ([child | {"size": child["size"] + 1}], "OCI descriptor size mismatch"),
        ):
            with self.subTest(children=children), self.assertRaisesRegex(ValueError, message):
                new_sha = put(self.index, encoded(self.upstream | {"manifests": children}))
                self.prepare(etcd_upstream_index_sha256=new_sha)

    def test_refuses_wrong_local_alias_and_corrupt_blob_even_with_matching_archive_hash(self):
        layout = json.loads(self.etcd_files["index.json"])
        layout["manifests"][0]["annotations"][IMAGE_REF] = "some.other/etcd@" + self.etcd["manifest"]
        tampered = self.etcd_files | {"index.json": encoded(layout)}
        with self.assertRaisesRegex(ValueError, "alias differs"):
            self.prepare(etcd_archive_sha256=put(self.archive, tar_bytes(tampered)))
        config_path = f"blobs/sha256/{self.etcd['config'].split(':')[1]}"
        tampered = self.etcd_files | {config_path: b"bad bytes"}
        with self.assertRaisesRegex(ValueError, "OCI blob hash mismatch"):
            self.prepare(etcd_archive_sha256=put(self.archive, tar_bytes(tampered)))
