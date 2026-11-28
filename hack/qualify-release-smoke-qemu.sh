#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export BEDROCK_REQUIRE_REAL_ISO=1 PYTHONDONTWRITEBYTECODE=1

python3 -m unittest discover -s hack -p 'test_ci_release_smoke_qemu*.py' -q
python3 -m unittest discover -s hack -p 'test_ci_release_smoke_guest.py' -q
python3 -m unittest discover -s hack -p 'test_ci_release_grouped_smoke.py' -q
