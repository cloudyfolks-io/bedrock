#!/usr/bin/env python3
"""Verify the standalone Distribution configuration using disposable S3 storage."""

import base64
import hashlib
import http.client
import json
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

import bcrypt
import boto3
from moto.server import ThreadedMotoServer


BUCKET = "bedrock-native-registry-spike"
USER = "spike"
S3_KEY = "spike-key"
S3_SECRET = "spike-secret"
MANIFEST_TYPE = "application/vnd.oci.image.manifest.v1+json"
CONFIG = Path(__file__).with_name("distribution.yaml").resolve()


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=5)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(str(self.path))


def request(socket_path, status, method, path, headers=None, body=None):
    conn = UnixHTTPConnection(socket_path)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        response = conn.getresponse()
        data = response.read()
        assert response.status == status, (method, path, response.status, status, data)
        return response.headers, data
    finally:
        conn.close()


def check_registry(socket_path, auth):
    deadline = time.monotonic() + 10
    while True:
        try:
            headers, _ = request(socket_path, 401, "GET", "/v2/")
            break
        except (FileNotFoundError, ConnectionRefusedError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.1)
    assert headers["WWW-Authenticate"].startswith("Basic ")
    request(socket_path, 200, "GET", "/v2/", auth)

    repo = "/v2/spike-project/probe"
    config = b'{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}'
    config_hash = hashlib.sha256(config).hexdigest()
    digest = f"sha256:{config_hash}"
    request(socket_path, 401, "POST", f"{repo}/blobs/uploads/")
    headers, _ = request(socket_path, 202, "POST", f"{repo}/blobs/uploads/", auth)
    upload = headers["Location"]
    assert upload.startswith(f"{repo}/blobs/uploads/"), upload
    separator = "&" if "?" in upload else "?"
    upload += separator + urlencode({"digest": digest})
    request(socket_path, 201, "PUT", upload, {**auth, "Content-Type": "application/octet-stream"}, config)

    manifest = json.dumps({
        "schemaVersion": 2,
        "mediaType": MANIFEST_TYPE,
        "config": {
            "mediaType": "application/vnd.oci.image.config.v1+json",
            "digest": digest,
            "size": len(config),
        },
        "layers": [],
    }).encode()
    tag_path = f"{repo}/manifests/check"
    request(socket_path, 201, "PUT", tag_path, {**auth, "Content-Type": MANIFEST_TYPE}, manifest)
    request(socket_path, 401, "GET", tag_path, {"Accept": MANIFEST_TYPE})
    _, pulled = request(socket_path, 200, "GET", tag_path, {**auth, "Accept": MANIFEST_TYPE})
    assert pulled == manifest
    _, pulled = request(socket_path, 200, "GET", f"{repo}/blobs/{digest}", auth)
    assert pulled == config
    return config_hash, config


def check_storage(registry, endpoint, s3):
    with tempfile.TemporaryDirectory(prefix="oci-") as directory, tempfile.TemporaryFile() as logs:
        work = Path(directory)
        password = secrets.token_urlsafe(24)
        hashed = bcrypt.hashpw(password.encode(), bcrypt.gensalt()).decode()
        (work / "htpasswd").write_text(f"{USER}:{hashed}\n")
        credential = base64.b64encode(f"{USER}:{password}".encode()).decode()
        env = {
            "OTEL_TRACES_EXPORTER": "none",
            "REGISTRY_HTTP_SECRET": secrets.token_hex(32),
            "REGISTRY_STORAGE_S3_REGIONENDPOINT": endpoint,
            "REGISTRY_STORAGE_S3_ACCESSKEY": S3_KEY,
            "REGISTRY_STORAGE_S3_SECRETKEY": S3_SECRET,
        }
        process = subprocess.Popen([registry, "serve", CONFIG], cwd=work, env=env,
                                   stdout=logs, stderr=subprocess.STDOUT)
        try:
            config_hash, config = check_registry(work / "registry.sock", {"Authorization": f"Basic {credential}"})
            key = f"registry/docker/registry/v2/blobs/sha256/{config_hash[:2]}/{config_hash}/data"
            with s3.get_object(Bucket=BUCKET, Key=key)["Body"] as stored:
                assert stored.read() == config
        except Exception:
            logs.seek(0)
            print(logs.read().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


def main():
    if not __debug__:
        sys.exit("Run this check without -O or PYTHONOPTIMIZE; it requires assertions.")
    if len(sys.argv) != 2:
        sys.exit(f"Usage: {sys.argv[0]} /path/to/distribution-registry")
    registry = Path(sys.argv[1]).resolve(strict=True)
    with registry.open("rb") as executable:
        executable_sha256 = hashlib.file_digest(executable, "sha256").hexdigest()
    version = subprocess.check_output([registry, "--version"], text=True, timeout=5).strip()
    server = ThreadedMotoServer(ip_address="127.0.0.1", port=0, verbose=False)
    server.start()
    try:
        host, port = server.get_host_and_port()
        endpoint = f"http://{host}:{port}"
        s3 = boto3.client("s3", endpoint_url=endpoint, region_name="us-east-1",
                          aws_access_key_id=S3_KEY, aws_secret_access_key=S3_SECRET)
        s3.create_bucket(Bucket=BUCKET)
        check_storage(registry, endpoint, s3)
    finally:
        server.stop()
    print(f"Registry executable SHA-256: {executable_sha256}")
    print(f"Registry version: {version}")
    print("Distribution OCI push/pull, anonymous denial, and S3 object check passed")


if __name__ == "__main__":
    main()
