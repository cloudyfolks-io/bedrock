#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export BEDROCK_REQUIRE_REAL_ISO=1 PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=hack

python3 -m unittest -q \
  test_ci_release_smoke_qemu_fixture test_ci_release_smoke_qemu_image \
  test_ci_release_smoke_qemu_seed.QemuSeedTest.test_real_iso \
  test_ci_release_smoke_qemu_seed.QemuSeedTest.test_cloud_init_schema \
  test_ci_release_smoke_guest test_ci_release_grouped_smoke
