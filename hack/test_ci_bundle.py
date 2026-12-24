import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
REPO = "cloudyfolks-io/bedrock"
SHA = "1" * 40
VERSION = "v1.0.0-rc.6"

# Answers by the first argument that a table entry is part of. An unknown call fails.
FAKE = f"""#!{sys.executable}
import json, os, sys
from pathlib import Path

state = Path(os.environ["FAKE_STATE"])
call = [Path(sys.argv[0]).name, *sys.argv[1:]]
with (state / "calls").open("a") as log:
    log.write(json.dumps(call) + "\\n")
line = " ".join(call)
for key, answer in json.loads((state / "answers").read_text()).items():
    if key in line:
        sys.stdout.write(answer.get("out", ""))
        sys.stderr.write(answer.get("err", ""))
        sys.exit(answer.get("code", 0))
sys.exit("unexpected call: " + line)
"""


def workflow():
    return (ROOT / ".github/workflows/bundle.yml").read_text()


def jobs():
    body = workflow().split("\njobs:\n", 1)[1]
    parts = re.split(r"^  ([a-z-]+):\n", body, flags=re.M)
    return dict(zip(parts[1::2], parts[2::2]))


def script(name):
    step = workflow().split(f"      - name: {name}\n", 1)[1]
    step = re.split(r"^ {0,6}\S", step, maxsplit=1, flags=re.M)[0]
    return textwrap.dedent(step.split("        run: |\n", 1)[1])


class ShellTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        (self.dir / "bin").mkdir()
        for tool in ("gh", "crane", "cosign"):
            fake = self.dir / "bin" / tool
            fake.write_text(FAKE)
            fake.chmod(0o755)

    def run_step(self, name, answers, **env):
        (self.dir / "answers").write_text(json.dumps(answers))
        (self.dir / "calls").write_text("")
        return subprocess.run(
            ["bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script(name)],
            cwd=self.dir, capture_output=True, text=True,
            env={
                "PATH": f"{self.dir}/bin:{os.environ['PATH']}", "FAKE_STATE": str(self.dir),
                "RUNNER_TEMP": str(self.dir), "GITHUB_REPOSITORY": REPO, "GITHUB_REF": "refs/heads/main",
                "GITHUB_SHA": SHA, "VERSION": VERSION, **env,
            },
        )

    def calls(self):
        return [json.loads(line) for line in (self.dir / "calls").read_text().splitlines()]


def job(name, conclusion="success"):
    return {"name": name, "conclusion": conclusion}


FULL = [job("source-tree", "skipped"), *[job(name) for name in (
    "plan", "ui", "ui-tests", "fast-checks", "tooling-tests", "release-check", "envtest (operator)",
    "registry-integration", "e2e-kind", "e2e-authn", "e2e-tenant (core)", "e2e-tenant (network)", "test")]]


class RequestTest(ShellTest):
    def answers(self, tags=(), event="workflow_dispatch", run_jobs=FULL):
        return {
            "git/matching-refs/tags/": {"out": json.dumps([{"ref": f"refs/tags/{tag}"} for tag in tags])},
            "workflows/ci.yml/runs": {"out": json.dumps({"workflow_runs": [{"id": 7, "event": event}]})},
            "actions/runs/7/jobs": {"out": json.dumps({"total_count": len(run_jobs), "jobs": run_jobs})},
        }

    def check(self, answers=None, **env):
        return self.run_step("Check the request", answers or self.answers(), **env)

    def test_accepts_a_commit_with_a_full_green_run(self):
        result = self.check()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(any(f"head_sha={SHA}" in " ".join(call) for call in self.calls()))

    def test_accepts_the_nightly_run(self):
        self.assertEqual(self.check(self.answers(event="schedule")).returncode, 0)

    def test_refuses_a_version_that_is_not_a_prerelease(self):
        for version in ["v1.0.0", "1.0.0-rc.1", "v1.0-rc.1", "v1.0.0-rc.1;id", "v1.0.0-rc..1", "v1.0.0-rc.1\nx", "v1.0.0-a.lock", ""]:
            with self.subTest(version=version):
                self.assertNotEqual(self.check(VERSION=version).returncode, 0)
                self.assertEqual(self.calls(), [])

    def test_refuses_another_branch_and_another_repository(self):
        self.assertNotEqual(self.check(GITHUB_REF="refs/heads/feature").returncode, 0)
        self.assertNotEqual(self.check(GITHUB_REPOSITORY="someone/bedrock").returncode, 0)

    def test_refuses_an_existing_tag(self):
        self.assertNotEqual(self.check(self.answers(tags=[VERSION])).returncode, 0)
        self.assertEqual(self.check(self.answers(tags=[VERSION + "0"])).returncode, 0)

    def test_an_error_of_github_is_not_an_absent_tag(self):
        answers = self.answers()
        answers["git/matching-refs/tags/"] = {"code": 1, "err": "HTTP 500"}
        self.assertNotEqual(self.check(answers).returncode, 0)

    def test_refuses_a_commit_without_a_full_green_run(self):
        partial = [job(j["name"], "skipped" if j["name"] in ("fast-checks", "envtest (operator)") else j["conclusion"]) for j in FULL]
        cases = {
            "pull request run": self.answers(event="pull_request"),
            "named shards only": self.answers(run_jobs=partial),
            "no tenant suite": self.answers(run_jobs=[j for j in FULL if not j["name"].startswith("e2e-tenant")]),
            "failed shard": self.answers(run_jobs=[*FULL, job("e2e-tenant (backup)", "failure")]),
        }
        none = self.answers()
        none["workflows/ci.yml/runs"] = {"out": '{"workflow_runs": []}'}
        cases["no run"] = none
        for name, answers in cases.items():
            with self.subTest(name):
                self.assertNotEqual(self.check(answers).returncode, 0)


class PublishTest(ShellTest):
    MANIFEST = '{"schemaVersion":2}'
    DIGEST = "sha256:" + hashlib.sha256(MANIFEST.encode()).hexdigest()

    def push(self, manifest):
        answers = {
            "crane auth login": {},
            "crane manifest": manifest,
            "crane push": {},
            "crane digest": {"out": self.DIGEST + "\n"},
            "cosign sign": {},
        }
        return self.run_step("Push and sign the image", answers, DIGEST=self.DIGEST,
                             BEDROCK_IMAGE_REPOSITORY="ghcr.io/" + REPO, GH_TOKEN="t", GITHUB_ACTOR="a")

    def pushed(self):
        return any(call[:2] == ["crane", "push"] for call in self.calls())

    def test_pushes_a_new_image_and_signs_the_digest(self):
        result = self.push({"code": 1, "err": "MANIFEST_UNKNOWN: manifest unknown"})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(self.pushed())
        self.assertIn(["cosign", "sign", "--yes", f"ghcr.io/{REPO}@{self.DIGEST}"], self.calls())

    def test_a_second_run_of_the_job_reuses_the_same_image(self):
        self.assertEqual(self.push({"out": self.MANIFEST}).returncode, 0)

    def test_never_moves_an_image_tag(self):
        for manifest in [{"out": '{"other":1}'}, {"code": 1, "err": "UNAUTHORIZED"}]:
            with self.subTest(manifest=manifest):
                self.assertNotEqual(self.push(manifest).returncode, 0)
                self.assertFalse(self.pushed())

    def publish(self, tags=(), tagged=SHA):
        dist = self.dir / "dist"
        dist.mkdir(exist_ok=True)
        answers = {
            "git/matching-refs/tags/": {"out": json.dumps([{"ref": f"refs/tags/{tag}"} for tag in tags])},
            "release create": {},
            "git/ref/tags/": {"out": json.dumps({"object": {"type": "commit", "sha": tagged}})},
        }
        return self.run_step("Publish the prerelease", answers, GH_TOKEN="t")

    def created(self):
        return [call for call in self.calls() if call[1:3] == ["release", "create"]]

    def test_publishes_a_prerelease_of_the_dispatched_commit(self):
        result = self.publish()
        self.assertEqual(result.returncode, 0, result.stderr)
        [call] = self.created()
        self.assertIn("--prerelease", call)
        self.assertIn("--latest=false", call)
        self.assertEqual(call[call.index("--target") + 1], SHA)

    def test_refuses_a_tag_that_appeared_during_the_build(self):
        self.assertNotEqual(self.publish(tags=[VERSION]).returncode, 0)
        self.assertEqual(self.created(), [])

    def test_fails_when_the_tag_names_another_commit(self):
        self.assertNotEqual(self.publish(tagged="2" * 40).returncode, 0)


class PackTest(ShellTest):
    def test_sums_cover_the_whole_bundle_and_the_parts_join_to_it(self):
        dist = self.dir / "dist"
        dist.mkdir()
        files = {f"bedrock-{VERSION}-{name}": name.encode() for name in ("linux-amd64", "linux-arm64", "bundle-amd64.tar.zst")}
        for name, content in files.items():
            (dist / name).write_bytes(content)
        result = self.run_step("Sum and split the assets", {})
        self.assertEqual(result.returncode, 0, result.stderr)
        sums = dict(line.split()[::-1] for line in (dist / "SHA256SUMS").read_text().splitlines())
        self.assertEqual(sums, {name: hashlib.sha256(content).hexdigest() for name, content in files.items()})
        bundle = f"bedrock-{VERSION}-bundle-amd64.tar.zst"
        self.assertFalse((dist / bundle).exists())
        self.assertEqual(b"".join(part.read_bytes() for part in sorted(dist.glob(bundle + ".part*"))), files[bundle])


class WorkflowTest(unittest.TestCase):
    def test_only_a_person_starts_it_and_publishing_is_opt_in(self):
        head = workflow().split("\njobs:\n")[0]
        self.assertEqual(re.findall(r"^  (\w+):", head.split("\non:\n")[1].split("\npermissions:")[0], re.M), ["workflow_dispatch"])
        publish = head.split("      publish:\n")[1]
        self.assertIn("default: false", publish)
        self.assertIn("type: boolean", publish)
        self.assertIn("    if: inputs.publish\n", jobs()["publish"])

    def test_only_the_publish_job_can_write(self):
        self.assertIn("\npermissions: {}\n", workflow())
        self.assertEqual(sorted(jobs()), ["build", "check", "publish"])
        for name, body in jobs().items():
            with self.subTest(job=name):
                writes = re.findall(r"^      ([\w-]+): write$", body, re.M)
                self.assertEqual(sorted(writes), ["contents", "id-token", "packages"] if name == "publish" else [])
                if name != "publish":
                    self.assertNotRegex(body, r"cosign sign|crane push|release create|--push")
        self.assertIn("    needs: check\n", jobs()["build"])
        self.assertIn("    needs: build\n", jobs()["publish"])

    def test_inputs_reach_scripts_only_as_environment(self):
        for line in workflow().splitlines():
            if "${{ inputs." in line:
                self.assertRegex(line, r"^  VERSION: \$\{\{ inputs\.version \}\}$")

    def test_actions_are_pinned_and_equal_to_the_release_workflow(self):
        known = set(re.findall(r"uses: (\S+)", (ROOT / ".github/workflows/release.yml").read_text()))
        known |= set(re.findall(r"uses: (\S+)", (ROOT / ".github/workflows/ci.yml").read_text()))
        for action in re.findall(r"uses: (\S+)", workflow()):
            self.assertIn(action, known)
            self.assertRegex(action, r"@[0-9a-f]{40}$")

    def test_the_documented_check_names_the_signing_workflow(self):
        identity = f"https://github.com/{REPO}/.github/workflows/bundle.yml@refs/heads/main"
        self.assertIn(identity, workflow())
        self.assertIn(identity, (ROOT / "docs/ci.md").read_text())


if __name__ == "__main__":
    unittest.main()
