import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from textwrap import dedent


WORKFLOW = (Path(__file__).resolve().parents[1] / ".github/workflows/release.yml").read_text()
PREPARE = WORKFLOW.split("  prepare:\n", 1)[1].split("  qualification:\n", 1)[0]
BUILD, PUBLISH = WORKFLOW.split("  release:\n", 1)[1].split("  publish:\n", 1)
SUMMARY = BUILD.split("      - name: Record staged artifact identity\n", 1)[1]


def run_step(step, output_var, env):
    script = dedent(step.split("        run: |\n", 1)[1])
    with tempfile.TemporaryDirectory() as temp:
        output = Path(temp) / "output"
        output.touch()
        result = subprocess.run(
            ["bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script],
            env={"PATH": os.defpath, output_var: str(output), **env},
            capture_output=True, text=True, timeout=5,
        )
        return result, output.read_text()


class ReleaseStageTest(unittest.TestCase):
    def setUp(self):
        self.dispatch = {
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock",
            "GITHUB_REF": "refs/heads/main",
            "GITHUB_REF_NAME": "main",
            "GITHUB_REF_PROTECTED": "true",
            "REQUESTED_VERSION": "v1.0.0-rc.5",
        }

    def test_dispatch_uses_validated_version_instead_of_branch(self):
        for version in ("v1.0.0", "v1.0.0-rc.5", "v1" + "a" * 126):
            with self.subTest(version=version):
                result, output = run_step(PREPARE, "GITHUB_OUTPUT", dict(self.dispatch, REQUESTED_VERSION=version))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(output, f"version={version}\n")

    def test_dispatch_rejects_wrong_ref_repo_or_protection(self):
        cases = (
            {"GITHUB_REF": "refs/heads/release", "GITHUB_REF_NAME": "release"},
            {"GITHUB_REF": "refs/tags/v1.0.0", "GITHUB_REF_NAME": "v1.0.0"},
            {"GITHUB_REF": "refs/heads/Main", "GITHUB_REF_NAME": "Main"},
            {"GITHUB_REPOSITORY": "fork/bedrock"},
            {"GITHUB_REF_PROTECTED": "false"},
            {"GITHUB_REF_PROTECTED": ""},
        )
        for values in cases:
            with self.subTest(values=values):
                result, output = run_step(PREPARE, "GITHUB_OUTPUT", dict(self.dispatch, **values))
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires protected main", result.stderr)
                self.assertEqual(output, "")

    def test_dispatch_rejects_missing_or_invalid_version(self):
        values = ("", "main", "v", "v1..0", "v1.lock", "v1.", "v1/rc", "v1 ", "v1\nx=y", "v1" + "a" * 127)
        for version in values:
            with self.subTest(version=version):
                env = dict(self.dispatch, REQUESTED_VERSION=version)
                result, output = run_step(PREPARE, "GITHUB_OUTPUT", env)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("requires a valid Bedrock version", result.stderr)
                self.assertEqual(output, "")
        del self.dispatch["REQUESTED_VERSION"]
        result, output = run_step(PREPARE, "GITHUB_OUTPUT", self.dispatch)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(output, "")

    def test_legacy_push_still_uses_only_a_non_deleted_tag(self):
        push = dict(
            self.dispatch, GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v0.5.0",
            GITHUB_REF_NAME="v0.5.0", GITHUB_REF_PROTECTED="false", TAG_DELETED="false",
        )
        result, output = run_step(PREPARE, "GITHUB_OUTPUT", push)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "version=v0.5.0\n")
        for values in ({"TAG_DELETED": "true"}, {"GITHUB_REF": "refs/heads/main"}, {"GITHUB_EVENT_NAME": "schedule"}):
            with self.subTest(values=values):
                result, output = run_step(PREPARE, "GITHUB_OUTPUT", dict(push, **values))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")

    def test_qualification_and_publish_gates(self):
        self.assertIn("  qualification:\n    needs: prepare\n    uses: ./.github/workflows/ci.yml", WORKFLOW)
        self.assertNotIn("GITHUB_REF_NAME", BUILD)
        self.assertNotIn("github.ref_name", BUILD)
        self.assertIn("RELEASE_VERSION: ${{ needs.prepare.outputs.version }}", BUILD)
        self.assertIn("push=true,push-by-digest=true,name-canonical=true", BUILD)
        self.assertNotIn("contents: write", BUILD)
        self.assertTrue(PUBLISH.startswith("    if: github.event_name == 'push' && startsWith(github.ref, 'refs/tags/v')\n"))

    def test_summary_binds_artifact_to_exact_attempt(self):
        env = {
            "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock",
            "GITHUB_SHA": "15195304d4a8f8f9a296efaba8d38a5c628ccfe9",
            "GITHUB_RUN_ID": "30152953733",
            "GITHUB_RUN_ATTEMPT": "2",
            "RELEASE_VERSION": "v1.0.0-rc.5",
            "RELEASE_DIGEST": "sha256:" + "a" * 64,
            "ARTIFACT_ID": "6793428410",
            "ARTIFACT_DIGEST": "b" * 64,
            "STAGING_RETENTION_DAYS": "14",
        }
        result, output = run_step(SUMMARY, "GITHUB_STEP_SUMMARY", env)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("version=v1.0.0-rc.5\n", output)
        self.assertIn(f"source_sha={env['GITHUB_SHA']}\n", output)
        self.assertIn(f"bedrock_index={env['RELEASE_DIGEST']}\n", output)
        self.assertIn("run_id=30152953733\nrun_attempt=2\nartifact_id=6793428410\n", output)
        self.assertIn("artifact_digest=sha256:" + "b" * 64 + "\n", output)
        self.assertIn("requested_retention_days=14\n", output)
        for values in ({"ARTIFACT_ID": ""}, {"ARTIFACT_DIGEST": ""}, {"RELEASE_DIGEST": "latest"}):
            with self.subTest(values=values):
                result, output = run_step(SUMMARY, "GITHUB_STEP_SUMMARY", dict(env, **values))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")


if __name__ == "__main__":
    unittest.main()
