"""Verify the synthetic forward upgrade from Cluster watch events."""

import json
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

API_VERSION = "bedrock.cloudyfolks.io/v1alpha1"
WATCH_PATH = f"/apis/{API_VERSION}/clusters"
SELECT_CLUSTER = {"fieldSelector": "metadata.name=cluster"}
PHASES = ("Preflight", "Backup", "Preload", "ControlPlane", "Components", "Workers", "Verify")


def require(valid, message):
    if not valid:
        raise ValueError(message)


def revision(metadata):
    # k0s uses decimal etcd revisions; preserve their full precision.
    value = metadata["resourceVersion"]
    require(value.isascii() and value.isdecimal() and int(value) > 0, "invalid resourceVersion")
    return int(value)


def cluster_metadata(cluster):
    metadata = cluster["metadata"]
    require(cluster["apiVersion"] == API_VERSION and cluster["kind"] == "Cluster"
            and metadata["name"] == "cluster" and metadata["uid"]
            and not metadata.get("deletionTimestamp"), "invalid Cluster identity")
    return metadata


def condition(status, kind, value, reason, generation):
    matches = [item for item in status["conditions"] if item["type"] == kind]
    if len(matches) != 1:
        return False
    match, = matches
    return (match["status"], match["reason"], match["observedGeneration"]) == (value, reason, generation)


def check_complete(cluster, target, generation):
    status = cluster["status"]
    require(status["phase"] == "Idle" and status["version"] == target
            and cluster["spec"]["desiredVersion"] == target and not status.get("upgrade")
            and status["observedGeneration"] == generation
            and condition(status, "Available", "True", "Upgraded", generation)
            and condition(status, "Progressing", "False", "Upgraded", generation)
            and condition(status, "UpgradeBlocked", "False", "Passed", generation),
            "Cluster does not record a successful upgrade for the current generation")


def current_cluster():
    # A consistent LIST supplies a fresh cursor even when the Cluster itself has not changed.
    url = f"{WATCH_PATH}?{urlencode(SELECT_CLUSTER)}"
    for attempt in range(3):
        try:
            response = subprocess.check_output(
                ["kubectl", "--request-timeout=10s", "get", "--raw", url], timeout=12)
            break
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            if attempt == 2:
                raise
            time.sleep(1)
    snapshot = json.loads(response)
    require(snapshot["apiVersion"] == API_VERSION and snapshot["kind"] == "ClusterList"
            and len(snapshot["items"]) == 1, "expired watch did not find exactly one Cluster")
    return snapshot["items"][0], revision(snapshot["metadata"])


def watch(before, source, target):
    metadata = cluster_metadata(before)
    uid, generation = metadata["uid"], metadata["generation"] + 1
    cursor = revision(metadata)
    last_cluster_revision = cursor
    spec = before["spec"]
    status = before["status"]
    require(source != target and spec["desiredVersion"] == status["version"] == source
            and status["phase"] == "Idle" and not status.get("upgrade")
            and not spec.get("upgrade", {}).get("action"), "forward upgrade must start from the idle source")
    expected_spec = dict(spec, desiredVersion=target)
    started_at = None
    seen = []
    requested = False

    def observe(cluster, list_cursor=None):
        nonlocal cursor, last_cluster_revision, requested, started_at
        metadata = cluster_metadata(cluster)
        cluster_revision = revision(metadata)
        status = cluster["status"]
        phase = status["phase"]
        upgrade = status.get("upgrade")
        if list_cursor is not None:
            last_phase = seen[-1] if seen else "Idle"
            require(cluster_revision == last_cluster_revision and phase == last_phase,
                    f"expired watch missed Cluster history: last revision {last_cluster_revision} ({last_phase}), "
                    f"current revision {cluster_revision} ({phase})")
        next_cursor = cluster_revision if list_cursor is None else list_cursor
        require(metadata["uid"] == uid and next_cursor > cursor, "Cluster watch lost identity or order")
        if not requested and metadata["generation"] == generation - 1:
            require(cluster["spec"] == spec and status["version"] == source
                    and phase == "Idle" and not upgrade, "source changed before the upgrade request")
        else:
            require(metadata["generation"] == generation and cluster["spec"] == expected_spec,
                    "Cluster watch saw a different upgrade request")
            requested = True
            if phase == "Idle" and (started_at or status["version"] != source or upgrade):
                require(tuple(seen) == PHASES, f"upgrade phase evidence incomplete: {', '.join(seen)}")
                check_complete(cluster, target, generation)
                print("Cluster watch: Idle/Upgraded (UpgradeComplete)", file=sys.stderr)
                return cluster
            if phase != "Idle":
                require(upgrade and upgrade["from"] == source and upgrade["to"] == target
                        and upgrade["attempt"] == 1 and upgrade["startedAt"]
                        and (started_at is None or upgrade["startedAt"] == started_at)
                        and status["version"] == source and status["observedGeneration"] == generation
                        and condition(status, "Progressing", "True", "Upgrading", generation),
                        "Cluster watch saw a different or failed upgrade attempt")
                started_at = upgrade["startedAt"]
                if not seen or phase != seen[-1]:
                    expected_phase = PHASES[len(seen)] if len(seen) < len(PHASES) else "Idle"
                    require(phase == expected_phase, f"Cluster watch expected {expected_phase}, saw {phase}")
                    seen.append(phase)
                    print(f"Cluster watch: {phase}" + (" (HealthCheck)" if phase == "Verify" else ""),
                          file=sys.stderr)
        cursor, last_cluster_revision = next_cursor, cluster_revision

    while True:
        query = urlencode(dict(SELECT_CLUSTER, watch="true", resourceVersion=cursor,
                               timeoutSeconds=30, allowWatchBookmarks="true"))
        expired = False
        with tempfile.TemporaryFile() as diagnostics, subprocess.Popen(
            ["kubectl", "--request-timeout=40s", "get", "--raw", f"{WATCH_PATH}?{query}"],
            stdout=subprocess.PIPE, stderr=diagnostics,
        ) as stream:
            try:
                for line in stream.stdout:
                    if not line.endswith(b"\n"):
                        continue  # Transport closed mid-event; replay from the last complete event.
                    event = json.loads(line)
                    kind, cluster = event["type"], event["object"]
                    if kind == "ERROR":
                        if cluster.get("code") == 410:
                            expired = True
                            break
                        raise ValueError(f"Cluster watch error: {cluster.get('reason')}: {cluster.get('message')}")
                    if kind == "BOOKMARK":
                        next_cursor = revision(cluster["metadata"])
                        require(next_cursor >= cursor, "Cluster watch bookmark went backwards")
                        cursor = next_cursor
                        continue
                    require(kind == "MODIFIED", f"unexpected Cluster watch event: {kind}")
                    complete = observe(cluster)
                    if complete is not None:
                        return complete
                else:
                    stream.wait()
            finally:
                if stream.poll() is None:
                    stream.kill()
            diagnostics.seek(0)
            errors = diagnostics.read()
            if errors:
                print(errors.decode(errors="replace"), end="", file=sys.stderr)
            # kubectl prints HTTP 410 Status reasons to stderr when the watch never opened.
            if stream.returncode and any(line.startswith((b"Error from server (Expired):", b"Error from server (Gone):"))
                                         for line in errors.splitlines()):
                expired = True
        if expired:
            observe(*current_cluster())
            print(f"Cluster watch: resumed after 410 with unchanged Cluster revision {last_cluster_revision}",
                  file=sys.stderr)
            continue
        time.sleep(1)


def check_final(witness, current, target):
    observed = cluster_metadata(witness)
    metadata = cluster_metadata(current)
    generation = observed["generation"]
    require(metadata["uid"] == observed["uid"] and metadata["generation"] == generation
            and current["spec"] == witness["spec"] and revision(metadata) >= revision(observed),
            "final Cluster does not match the watched completion")
    check_complete(current, target, generation)


if __name__ == "__main__":
    mode, snapshot, *versions = sys.argv[1:]
    try:
        with open(snapshot) as stream:
            observed = json.load(stream)
        if mode == "watch":
            json.dump(watch(observed, *versions), sys.stdout)
        elif mode == "final":
            check_final(observed, json.load(sys.stdin), *versions)
        else:
            raise ValueError(f"unknown evidence mode: {mode}")
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError) as exc:
        sys.exit(f"Forward upgrade evidence: {exc}")
