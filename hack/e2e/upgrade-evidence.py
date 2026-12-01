"""Verify the synthetic forward upgrade from Cluster watch events."""

import json
import subprocess
import sys
import time
from urllib.parse import urlencode

API_VERSION = "bedrock.cloudyfolks.io/v1alpha1"
WATCH_PATH = f"/apis/{API_VERSION}/clusters"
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


def watch(before, source, target):
    metadata = cluster_metadata(before)
    uid, generation = metadata["uid"], metadata["generation"] + 1
    cursor = revision(metadata)
    spec = before["spec"]
    status = before["status"]
    require(source != target and spec["desiredVersion"] == status["version"] == source
            and status["phase"] == "Idle" and not status.get("upgrade")
            and not spec.get("upgrade", {}).get("action"), "forward upgrade must start from the idle source")
    expected_spec = dict(spec, desiredVersion=target)
    started_at = None
    seen = []
    requested = False
    while True:
        query = urlencode({"fieldSelector": "metadata.name=cluster", "watch": "true",
                           "resourceVersion": cursor, "timeoutSeconds": 30, "allowWatchBookmarks": "true"})
        # Reconnect after the k0s restart from the last event, never from a fresh GET.
        with subprocess.Popen(["kubectl", "--request-timeout=40s", "get", "--raw",
                               f"{WATCH_PATH}?{query}"], stdout=subprocess.PIPE) as stream:
            try:
                for line in stream.stdout:
                    if not line.endswith(b"\n"):
                        break  # Transport closed mid-event; replay from the last complete event.
                    event = json.loads(line)
                    kind, cluster = event["type"], event["object"]
                    if kind == "ERROR":
                        raise ValueError(f"Cluster watch error: {cluster.get('reason')}: {cluster.get('message')}")
                    if kind == "BOOKMARK":
                        next_cursor = revision(cluster["metadata"])
                        require(next_cursor >= cursor, "Cluster watch bookmark went backwards")
                        cursor = next_cursor
                        continue
                    require(kind == "MODIFIED", f"unexpected Cluster watch event: {kind}")
                    metadata = cluster_metadata(cluster)
                    next_cursor = revision(metadata)
                    require(metadata["uid"] == uid and next_cursor > cursor, "Cluster watch lost identity or order")
                    cursor = next_cursor
                    status = cluster["status"]
                    phase = status["phase"]
                    upgrade = status.get("upgrade")
                    if not requested and metadata["generation"] == generation - 1:
                        require(cluster["spec"] == spec and status["version"] == source
                                and phase == "Idle" and not upgrade, "source changed before the upgrade request")
                        continue
                    require(metadata["generation"] == generation and cluster["spec"] == expected_spec,
                            "Cluster watch saw a different upgrade request")
                    requested = True
                    if phase == "Idle" and not started_at and status["version"] == source and not upgrade:
                        continue  # Spec changed; the operator has not started the request.
                    if phase == "Idle":
                        require(tuple(seen) == PHASES, f"upgrade phase evidence incomplete: {', '.join(seen)}")
                        check_complete(cluster, target, generation)
                        print("Cluster watch: Idle/Upgraded (UpgradeComplete)", file=sys.stderr)
                        return cluster
                    require(upgrade and upgrade["from"] == source and upgrade["to"] == target
                            and upgrade["attempt"] == 1 and upgrade["startedAt"]
                            and (started_at is None or upgrade["startedAt"] == started_at)
                            and status["version"] == source and status["observedGeneration"] == generation
                            and condition(status, "Progressing", "True", "Upgrading", generation),
                            "Cluster watch saw a different or failed upgrade attempt")
                    started_at = upgrade["startedAt"]
                    if seen and phase == seen[-1]:
                        continue
                    expected_phase = PHASES[len(seen)] if len(seen) < len(PHASES) else "Idle"
                    require(phase == expected_phase, f"Cluster watch expected {expected_phase}, saw {phase}")
                    seen.append(phase)
                    print(f"Cluster watch: {phase}" + (" (HealthCheck)" if phase == "Verify" else ""),
                          file=sys.stderr)
            finally:
                if stream.poll() is None:
                    stream.kill()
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
    except (ValueError, KeyError, TypeError, OSError) as exc:
        sys.exit(f"Forward upgrade evidence: {exc}")
