#!/usr/bin/env python3
import argparse
import json
import re
import subprocess
from pathlib import Path

ALL = {"kind", "authn", "tenant"}
SHARD_DIRECTORY = Path("hack/e2e/shards")
# GitHub runs 20 jobs of the organisation at once, and a full run has 13 jobs beside the shards.
SHARD_JOBS = 7
# ci.yml has one step for the result file of each.
SHARDS_PER_JOB = 3
# Minutes of the steps of each shard, from run 51509812078. They only order and group the shards.
MINUTES = {"container": 9, "compute": 7, "core": 7, "registry": 7, "backup": 6, "network": 6,
           "objectstorage": 6, "cascade": 14, "clusters": 5, "observe": 5, "storage": 3}
# A shard that is not listed counts as long.
DEFAULT_MINUTES = 10


def select(paths, full=False):
    paths = set(paths)
    if full:
        return sorted(ALL)
    if paths and all(path.startswith("docs/") or path.endswith(".md") for path in paths):
        return []
    return ["kind"]


def shard_files(directory=SHARD_DIRECTORY):
    """Return the shards that have steps, and whether each one installs the platform itself."""
    shards = {}
    for path in sorted(directory.glob("*.sh")):
        if not re.fullmatch(r"[a-z][a-z0-9-]*", path.stem):
            raise SystemExit(f"invalid shard name: {path.name!r}")
        script = 'source "$1"; echo "${#shard_steps[@]}"; declare -F shard_setup || true'
        lines = subprocess.check_output(["bash", "-euo", "pipefail", "-c", script, "bash", path], text=True).split()
        if int(lines[0]):
            shards[path.stem] = len(lines) > 1
    return shards


def named(shards, requested):
    names = sorted({name.strip() for name in requested.split(",")} - {""})
    unknown = [name for name in names if name not in shards]
    if unknown or not names:
        raise SystemExit(f"unknown shard or shard without steps: {unknown or requested!r}")
    return names


def group(shards, names):
    """Put the shards into at most SHARD_JOBS jobs, the longest job first."""
    def minutes(name):
        return MINUTES.get(name, DEFAULT_MINUTES)

    ordered = sorted(names, key=lambda name: (-minutes(name), name))
    alone = [[name] for name in ordered if shards[name]]
    rest = [name for name in ordered if not shards[name]]
    jobs = [[] for _ in range(max(0, min(SHARD_JOBS - len(alone), len(rest))))]
    if len(alone) > SHARD_JOBS or len(rest) > len(jobs) * SHARDS_PER_JOB:
        raise SystemExit(f"too many shards for {SHARD_JOBS} jobs: {ordered}")
    for name in rest:
        min((job for job in jobs if len(job) < SHARDS_PER_JOB), key=lambda job: sum(map(minutes, job))).append(name)
    # The network shard leaves a services identity on the Network of the fixture. Without the services
    # settings, which it puts back, that Network has no external connection. The cascade deletes the fixture.
    last = ("network", "cascade")
    for job in jobs:
        job.sort(key=lambda name: last.index(name) + 1 if name in last else 0)
    return sorted(alone + jobs, key=lambda job: -sum(map(minutes, job)))


def plan(paths, full=False, requested=""):
    partial = requested not in ("", "all")
    jobs = ["tenant"] if partial else select(paths, full)
    groups = []
    if "tenant" in jobs:
        shards = shard_files()
        if not shards:
            raise SystemExit(f"no shard in {SHARD_DIRECTORY} has steps")
        groups = group(shards, named(shards, requested) if partial else shards)
    return {"jobs": jobs, "shards": groups, "partial": partial}


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--paths-file", required=True)
    parser.add_argument("--full", action="store_true")
    parser.add_argument("--shards", default="")
    args = parser.parse_args()
    paths = Path(args.paths_file).read_bytes().decode().split("\0")
    for key, value in plan([path for path in paths if path], args.full, args.shards).items():
        print(f"{key}=" + json.dumps(value, separators=(",", ":")))
