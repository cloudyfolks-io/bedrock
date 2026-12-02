import json
import unittest
from datetime import datetime, timezone

from release_smoke_receipt import parse_receipt, verify_stage_provenance
from test_ci_smoke_receipt import fixture, sha256

REPO_ID = 1367882489
REPO_NAME = "cloudyfolks-io/bedrock"
SOURCE = "1f285f5c00ab8813535a3c1de66f3d033dbcccc6"
DIGEST = "sha256:" + sha256(b"fixture: Actions artifact zip")
NOW = datetime(2026, 11, 30, tzinfo=timezone.utc)


def responses():
    # Relevant fields from Bedrock's repo, branch, attempt, jobs and artifact
    # GET schemas, with synthetic staging values. In the live attempt response
    # the nested repositories do not provide default_branch.
    repo = {"id": REPO_ID, "full_name": REPO_NAME}
    head = {"head_branch": "main", "head_sha": SOURCE}
    outcome = {"run_attempt": 2, "status": "completed", "conclusion": "success"}
    return {
        "repository": dict(repo, default_branch="main"),
        "main": {
            "name": "main",
            "protected": True,
            "commit": {"sha": sha256(b"fixture: newer main")[:40]},
        },
        "attempt": {
            "id": 30152953733,
            "path": ".github/workflows/release.yml",
            "workflow_id": 357916557,
            "event": "workflow_dispatch",
            "run_started_at": "2026-11-28T10:00:00Z",
            "updated_at": "2026-11-28T11:00:00Z",
            "repository": dict(repo),
            "head_repository": dict(repo),
            **head, **outcome,
        },
        # Unwrapped jobs array from GET /actions/runs/{id}/attempts/{n}/jobs.
        "jobs": [{
            "id": 132430824638,
            "name": "release",
            "run_id": 30152953733,
            "started_at": "2026-11-28T10:42:00Z",
            "completed_at": "2026-11-28T10:59:50Z",
            "steps": [
                {
                    "name": "Sign the offline staging attestation", "status": "completed", "conclusion": "success",
                    "started_at": "2026-11-28T10:53:00Z", "completed_at": "2026-11-28T10:54:00Z",
                },
                {
                    "name": "Run actions/upload-artifact@v7", "status": "completed", "conclusion": "success",
                    "started_at": "2026-11-28T10:54:00Z", "completed_at": "2026-11-28T10:59:00Z",
                },
                {
                    "name": "Record staged artifact identity", "status": "completed", "conclusion": "success",
                    "started_at": "2026-11-28T10:59:01Z", "completed_at": "2026-11-28T10:59:02Z",
                },
            ],
            **head, **outcome,
        }, {
            "id": 132430824639,
            "name": "qualification / test",
            "run_id": 30152953733,
            "started_at": "2026-11-28T10:40:00Z",
            "completed_at": "2026-11-28T10:42:00Z",
            **head, **outcome,
        }],
        "artifact": {
            "id": 6793428410,
            "name": "offline-assets-2",
            "size_in_bytes": 2304828442,
            "digest": DIGEST,
            "expired": False,
            "created_at": "2026-11-28T10:59:00Z",
            "expires_at": "2026-12-12T10:42:00Z",
            "workflow_run": {
                "id": 30152953733,
                "repository_id": REPO_ID,
                "head_repository_id": REPO_ID,
                **head,
            },
        },
    }


class StageProvenanceTest(unittest.TestCase):
    def setUp(self):
        receipt = fixture()
        receipt["binding"]["source_sha"] = SOURCE
        self.binding = parse_receipt(json.dumps(receipt).encode())["binding"]

    def verify(self, changes=()):
        evidence = responses()
        for path, value in changes:
            item = evidence
            for key in path[:-1]:
                item = item[key]
            item[path[-1]] = value
        return verify_stage_provenance(self.binding, **evidence, now=NOW)

    def test_returns_only_api_backed_binding_for_exact_historical_attempt(self):
        result = self.verify()
        self.assertEqual(result, {
            "repository": REPO_NAME, "source_sha": SOURCE, "run_id": 30152953733,
            "run_attempt": 2, "artifact_id": 6793428410, "artifact_digest": DIGEST,
        })

    def test_rejects_wrong_repo_or_unprotected_default_branch(self):
        for path, value in (
            (("repository", "full_name"), "fork/bedrock"),
            (("repository", "id"), str(REPO_ID)),
            (("repository", "default_branch"), "release"),
            (("main", "name"), "release"),
            (("main", "protected"), False),
            (("main", "protected"), 1),
            (("attempt", "repository", "id"), REPO_ID + 1),
            (("attempt", "head_repository", "full_name"), "fork/bedrock"),
            (("attempt", "head_repository"), None),
        ):
            with self.subTest(path=path, value=value), self.assertRaises(ValueError):
                self.verify(((path, value),))

    def test_rejects_wrong_workflow_dispatch_or_attempt(self):
        for field, value in (
            ("id", 30152953734),
            ("path", ".github/workflows/ci.yml"),
            ("event", "push"),
            ("run_attempt", 3),
            ("run_attempt", 2.0),
            ("head_branch", "release"),
            ("head_sha", "3dc39ba6fcebb32a34116fc86a8cd0ad4cf854c3"),
            ("status", "in_progress"),
            ("conclusion", "cancelled"),
        ):
            with self.subTest(field=field, value=value), self.assertRaisesRegex(ValueError, f"attempt.{field}"):
                self.verify(((("attempt", field), value),))

    def test_rejects_artifact_without_successful_exact_release_job(self):
        for path, value in (
            (("jobs",), []),
            (("jobs",), None),
            (("jobs",), responses()["jobs"] * 2),
            (("jobs", 0, "run_attempt"), 1),
            (("jobs", 0, "run_id"), 30152953734),
            (("jobs", 0, "conclusion"), "skipped"),
            (("jobs", 0, "steps"), []),
            (("jobs", 0, "steps", 0, "conclusion"), "failure"),
            (("jobs", 0, "steps", 0, "completed_at"), "2026-11-28T10:55:00Z"),
            (("jobs", 0, "steps", 1, "conclusion"), "skipped"),
            (("jobs", 0, "steps", 2, "conclusion"), "skipped"),
            (("jobs", 1, "conclusion"), "skipped"),
            (("jobs", 1, "completed_at"), "2026-11-28T10:42:01Z"),
            (("attempt",), None),
        ):
            with self.subTest(path=path, value=value), self.assertRaises(ValueError):
                self.verify(((path, value),))

    def test_rejects_wrong_or_expired_artifact(self):
        for tail, value in (
            (("id",), 6793428411),
            (("name",), "offline-assets-1"),
            (("name",), "assets-2"),
            (("digest",), None),
            (("digest",), "sha256:" + "1" * 64),
            (("workflow_run",), None),
            (("workflow_run", "id"), 30152953734),
            (("workflow_run", "repository_id"), REPO_ID + 1),
            (("workflow_run", "head_repository_id"), REPO_ID + 1),
            (("workflow_run", "head_sha"), "3dc39ba6fcebb32a34116fc86a8cd0ad4cf854c3"),
            (("workflow_run", "head_branch"), "release"),
            (("expired",), True),
            (("expired",), 0),
            (("expires_at",), "2026-11-29T00:00:00Z"),
            (("expires_at",), "2026-11-30T00:00:00Z"),
            (("expires_at",), "2026-12-12T10:42:00"),
            (("expires_at",), None),
            (("created_at",), "2026-11-28T09:59:59Z"),
            (("created_at",), "2026-11-28T10:53:59Z"),
            (("created_at",), "2026-11-28T10:59:01Z"),
            (("created_at",), "2026-11-28T10:59:03Z"),
        ):
            with self.subTest(tail=tail, value=value), self.assertRaises(ValueError):
                self.verify(((("artifact", *tail), value),))
