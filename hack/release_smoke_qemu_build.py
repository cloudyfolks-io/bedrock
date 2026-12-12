"""Package reviewed fixture sources and independent desktop tool pins."""

import argparse
import hashlib
import io
import json
import os
import re
import zipfile
from pathlib import Path

from release_smoke_qemu_fixture import (
    EXT4_CONFIG, EXT4_TOOL, IMAGE_POLICY, SCHEMA, SQLITE_CRI_SERIAL, SQLITE_RUNTIME_GUEST,
    TOOLS, json_object, private_dir,
)


SOURCES = {
    "__main__.py": "release_smoke_qemu_fixture.py",
    "release_smoke_qemu_image.py": "release_smoke_qemu_image.py",
    "release_smoke_qemu_seed.py": "release_smoke_qemu_seed.py",
    SQLITE_RUNTIME_GUEST: SQLITE_RUNTIME_GUEST,
}


def json_bytes(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode() + b"\n"


def package(pins, image_format):
    if image_format not in ("raw", "qcow2"):
        raise ValueError("independently approved base image format is required")
    profile = json_object(pins, ("tools", "runtime", "launcher_unit", "host_netns_inode"))
    tool_pins, runtime = profile["tools"], profile["runtime"]
    if (type(tool_pins) is not dict or tool_pins.keys() not in (set(TOOLS), {*TOOLS, EXT4_TOOL})
            or type(runtime) is not list or not runtime
            or type(profile["host_netns_inode"]) is not int or profile["host_netns_inode"] <= 0
            or not re.fullmatch(r"[a-zA-Z0-9_.-]+[.]service", profile["launcher_unit"])):
        raise ValueError("fixture requires the independently approved service, host namespace and runtime closure")
    paths = set()
    for pin in [*tool_pins.values(), *runtime]:
        if (type(pin) is not dict or pin.keys() != {"path", "sha256"}
                or not re.fullmatch(r"/[a-zA-Z0-9_./-]+", pin["path"])
                or any(part in (".", "..") for part in pin["path"].split("/"))
                or not re.fullmatch(r"[0-9a-f]{64}", pin["sha256"])
                or pin["path"] in paths):
            raise ValueError("fixture tools require an absolute path and independent SHA-256 pin")
        paths.add(pin["path"])
    if EXT4_TOOL in tool_pins and not any(pin["path"] == str(EXT4_CONFIG) for pin in runtime):
        raise ValueError("the SQLite CRI disk requires the approved ext4 configuration")
    source = Path(__file__).resolve().parent
    out = io.BytesIO()
    out.write(b"#!/usr/bin/python3 -IB\n")
    with zipfile.ZipFile(out, "w") as archive:
        for entry, name in SOURCES.items():
            archive.writestr(zipfile.ZipInfo(entry), (source / name).read_bytes())
        archive.writestr(zipfile.ZipInfo("tool-pins.json"), json_bytes(profile))
    fixture = out.getvalue()
    contract = {
        "schema": SCHEMA, "host": "linux-amd64", "guest_limit": 1,
        "network": "private-loopback-restricted-user", "host_mounts": "one-read-only-input",
        "process_scope": "same-uid-private-home-token", "image_policy": IMAGE_POLICY, "image_format": image_format,
        "fixture_log_limit_bytes": 64 * 1024**2, "executable_sha256": hashlib.sha256(fixture).hexdigest(),
    }
    if EXT4_TOOL in tool_pins:
        contract["sqlite_cri_disk"] = SQLITE_CRI_SERIAL
    return fixture, json_bytes(contract)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--tool-pins", required=True, type=Path)
    parser.add_argument("--image-format", required=True, choices=("raw", "qcow2"))
    parser.add_argument("--output", required=True, type=Path, help="existing empty owner-only directory")
    args = parser.parse_args()
    output = private_dir(args.output)
    if any(output.iterdir()):
        parser.error("output directory must be empty")
    fixture, contract = package(args.tool_pins.read_bytes(), args.image_format)
    for name, contents, mode in (("fixture", fixture, 0o500), ("contract.json", contract, 0o400)):
        fd = os.open(output / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, mode)
        with os.fdopen(fd, "wb") as stream:
            stream.write(contents)
    print(hashlib.sha256(contract).hexdigest())


if __name__ == "__main__":
    main()
