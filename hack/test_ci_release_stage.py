import hashlib
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from textwrap import dedent


WORKFLOW = (Path(__file__).resolve().parents[1] / ".github/workflows/release.yml").read_text()
CI = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
PREPARE = WORKFLOW.split("  prepare:\n", 1)[1].split("  qualification:\n", 1)[0]
BUILD, PUBLISH = WORKFLOW.split("  release:\n", 1)[1].split("  publish:\n", 1)
SUMMARY = BUILD.split("      - name: Record staged artifact identity\n", 1)[1]


def publish_step(name):
    return PUBLISH.split(f"      - name: {name}\n", 1)[1].split("\n      - name:", 1)[0]


def stage_step(name):
    return BUILD.split(f"      - name: {name}\n", 1)[1].split("\n      - ", 1)[0]


def stub_tool(root, name, script):
    tool = root / name
    tool.write_text(f"#!/usr/bin/env bash\nset -euo pipefail\n{script}\n")
    tool.chmod(0o700)


def run_step(step, output_var, env, *, cwd=None):
    script = dedent(step.split("        run: |\n", 1)[1])
    with tempfile.TemporaryDirectory() as temp:
        output = Path(temp) / "output"
        output.touch()
        result = subprocess.run(
            ["bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script],
            env={"PATH": os.defpath, output_var: str(output), **env},
            cwd=cwd, capture_output=True, text=True, timeout=5,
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

    def test_promotion_requires_creation_of_a_protected_version_tag(self):
        push = dict(
            self.dispatch, GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v0.5.0",
            GITHUB_REF_NAME="v0.5.0", TAG_CREATED="true", TAG_DELETED="false",
        )
        result, output = run_step(PREPARE, "GITHUB_OUTPUT", push)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "version=v0.5.0\n")
        for values in (
            {"GITHUB_REF_PROTECTED": "false"}, {"TAG_CREATED": "false"}, {"TAG_DELETED": "true"},
            {"GITHUB_REF": "refs/heads/main"}, {"GITHUB_EVENT_NAME": "schedule"},
            {"GITHUB_REPOSITORY": "fork/bedrock"}, {"GITHUB_REF": "refs/tags/vbad", "GITHUB_REF_NAME": "vbad"},
        ):
            with self.subTest(values=values):
                result, output = run_step(PREPARE, "GITHUB_OUTPUT", dict(push, **values))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")

    def test_qualification_and_publish_gates(self):
        self.assertNotIn("  push:\n", WORKFLOW.split("concurrency:\n", 1)[0])
        self.assertIn("    if: ${{ false &&", PREPARE)
        self.assertIn(
            "  qualification:\n    if: github.event_name == 'workflow_dispatch'\n"
            "    needs: prepare\n    uses: ./.github/workflows/ci.yml", WORKFLOW,
        )
        self.assertTrue(BUILD.startswith("    if: github.event_name == 'workflow_dispatch'\n"))
        self.assertNotIn("GITHUB_REF_NAME", BUILD)
        self.assertNotIn("github.ref_name", BUILD)
        self.assertIn("RELEASE_VERSION: ${{ needs.prepare.outputs.version }}", BUILD)
        self.assertIn("type=oci,tar=false", BUILD)
        self.assertIn('--bedrock-layout "$RUNNER_TEMP/bedrock-oci"', BUILD)
        self.assertIn("persist-credentials: false", BUILD)
        for write in ("contents: write", "packages:", "GITHUB_TOKEN", "docker/login-action",
                      "docker pull", "push=true", "push-by-digest", "cosign sign --", "git tag"):
            self.assertNotIn(write, BUILD)
        self.assertIn("    if: ${{ false && github.event_name == 'push' && github.ref_protected"
                      " && startsWith(github.ref, 'refs/tags/v') }}\n", PUBLISH)
        self.assertIn("    needs: prepare\n", PUBLISH)
        self.assertNotIn("download-artifact", PUBLISH)
        verify = PUBLISH.index("run: /usr/bin/python3 hack/release_promotion.py")
        for write in ("cosign sign-blob", "cosign sign --yes", "uses: softprops/action-gh-release",
                      "--request PUT", "--method PATCH"):
            self.assertGreater(PUBLISH.index(write), verify)
        for signing in ("cosign sign-blob --yes", "cosign sign --yes"):
            self.assertIn("--recheck-tag", PUBLISH[:PUBLISH.index(signing)].rstrip().splitlines()[-1])
        undraft = publish_step("Publish the verified GitHub release")
        self.assertLess(undraft.index("release_verify_uploaded_assets.sh"), undraft.index("date -u +%s"))
        self.assertLess(undraft.index("date -u +%s"), undraft.index("gh api --method PATCH"))

    def test_release_build_ships_the_native_registry(self):
        # Release 1 bundles the optional registry-native addon; it stays off until enabled.
        optional = "release/optional/registry-native.yaml"
        builds = re.findall(r"^      - run: (make release .*)$", BUILD, re.MULTILINE)
        self.assertEqual(len(builds), 1, builds)
        self.assertIn(f" RELEASE_OPTIONAL={optional}", builds[0])
        root = Path(__file__).resolve().parents[1]
        self.assertTrue((root / optional).is_file())
        self.assertNotIn("registry-native", (root / "release/components.yaml").read_text())

    def test_stage_actions_and_builder_images_are_immutable(self):
        for action in re.findall(r"\buses: (\S+)", BUILD):
            self.assertRegex(action, r"^[^@]+@[a-f0-9]{40}$")
        for image in ("image: docker.io/tonistiigi/binfmt", "driver-opts: image=docker.io/moby/buildkit"):
            self.assertRegex(BUILD, re.escape(image) + r"@sha256:[a-f0-9]{64}\b")

    def test_summary_binds_artifact_to_exact_attempt(self):
        env = {
            "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock",
            "GITHUB_SHA": "15195304d4a8f8f9a296efaba8d38a5c628ccfe9",
            "GITHUB_RUN_ID": "30152953733",
            "GITHUB_RUN_ATTEMPT": "2",
            "RELEASE_VERSION": "v1.0.0-rc.5",
            "RELEASE_DIGEST": "sha256:" + "a" * 64,
            "OCI_ARCHIVE": "bedrock-oci-" + "a" * 64 + ".tar",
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
        self.assertIn(f"oci_archive={env['OCI_ARCHIVE']}\nstaging_attestation=staging-attestation.json\n", output)
        for values in ({"ARTIFACT_ID": ""}, {"ARTIFACT_DIGEST": ""}, {"RELEASE_DIGEST": "latest"}, {"OCI_ARCHIVE": ""}):
            with self.subTest(values=values):
                result, output = run_step(SUMMARY, "GITHUB_STEP_SUMMARY", dict(env, **values))
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(output, "")

    def test_retry_verifies_existing_tag_sidecar_without_resigning(self):
        step = publish_step("Sign or reuse the tag checksum sidecar")
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            assets = root / "assets"
            assets.mkdir()
            signature = "SHA256SUMS.sigstore.json"
            (assets / signature).write_text("stage signature")
            (assets / "SHA256SUMS").write_text("verified checksums")
            (root / "bedrock-existing-assets.json").write_text(json.dumps([
                {"name": signature, "state": "uploaded", "size": 13, "id": 99},
            ]))
            tools = {
                "gh": '[[ $4 == repos/cloudyfolks-io/bedrock/releases/assets/99 ]] && printf "tag signature"',
                "cosign": (
                    '[[ $1 == verify-blob && $3 == "https://github.com/$GITHUB_WORKFLOW_REF"'
                    ' && $7 == "$GITHUB_WORKFLOW_SHA" && $(<"$9") == "tag signature" && $(<"${10}") == "verified checksums" ]]'
                ),
            }
            for name, command in tools.items():
                stub_tool(root, name, command)
            jq_dir = Path(shutil.which("jq")).parent
            env = {
                "PATH": f"{root}:{jq_dir}:{os.defpath}", "RUNNER_TEMP": temp, "ALREADY_PUBLISHED": "false",
                "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock", "GITHUB_WORKFLOW_SHA": "a" * 40,
                "GITHUB_WORKFLOW_REF": "cloudyfolks-io/bedrock/.github/workflows/release.yml@refs/tags/v1.0.0",
            }
            result, _ = run_step(step, "GITHUB_OUTPUT", env, cwd=assets)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((assets / signature).read_text(), "tag signature")
            self.assertEqual((assets / "SHA256SUMS").read_text(), "verified checksums")
            self.assertEqual((root / "SHA256SUMS.stage.sigstore.json").read_text(), "stage signature")

    def test_final_asset_comparison_refuses_changed_digest(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            tool = root / "gh"
            tool.write_text('#!/usr/bin/env bash\nprintf "%s\\n" "$ASSETS_RESPONSE"\n')
            tool.chmod(0o700)
            asset = {"name": "SHA256SUMS", "size": 17, "digest": "sha256:" + "a" * 64}
            (root / "bedrock-release-assets.json").write_text(json.dumps([asset]))
            jq_dir = Path(shutil.which("jq")).parent
            env = {"PATH": f"{root}:{jq_dir}:{os.defpath}", "RUNNER_TEMP": temp, "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock"}
            checker = Path(__file__).with_name("release_verify_uploaded_assets.sh")
            for digest, status in ((asset["digest"], 0), ("sha256:" + "b" * 64, 1)):
                with self.subTest(digest=digest):
                    response = json.dumps([dict(asset, state="uploaded", digest=digest)])
                    result = subprocess.run(("bash", str(checker), "42"), env=dict(env, ASSETS_RESPONSE=response), timeout=5)
                    self.assertEqual(result.returncode, status)

    def test_conflicting_draft_payload_is_rejected_before_rekor(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            stub_tool(root, "gh", '''
              case "$3" in
                */releases\\?*) printf '%s\\n' '[{"id":42,"tag_name":"v1.0.0","draft":true}]' ;;
                */releases/42/assets\\?*) printf '%s\\n' "$ASSETS_RESPONSE" ;;
                *) exit 1 ;;
              esac
            ''')
            asset = {"name": "SHA256SUMS", "size": 17, "digest": "sha256:" + "a" * 64}
            (root / "bedrock-payload-assets.json").write_text(json.dumps([asset]))
            env = {
                "PATH": f"{root}:{Path(shutil.which('jq')).parent}:{os.defpath}", "RUNNER_TEMP": temp,
                "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock", "GITHUB_REF_NAME": "v1.0.0",
            }
            step = publish_step("Check for an existing GitHub release")
            for digest, matches in ((asset["digest"], True), ("sha256:" + "b" * 64, False)):
                with self.subTest(digest=digest):
                    response = json.dumps([dict(asset, state="uploaded", digest=digest)])
                    result, _ = run_step(step, "GITHUB_OUTPUT", dict(env, ASSETS_RESPONSE=response))
                    self.assertEqual(result.returncode == 0, matches, result.stderr)
            self.assertLess(PUBLISH.index("Check for an existing GitHub release"), PUBLISH.index("cosign sign-blob"))

    def test_actual_index_put_branches_recheck_and_preserve_digest(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            source = b'{"mediaType":"application/vnd.oci.image.index.v1+json"}'
            (root / "index.json").write_bytes(source)
            if not shutil.which("sha256sum", path=os.defpath):
                stub_tool(root, "sha256sum", 'exec /usr/bin/shasum -a 256 "$@"')
            stub_tool(root, "python3", '''
              [[ $1 == hack/release_promotion.py && $2 == --recheck-tag ]]
              printf 'recheck\\n' >> "$RUNNER_TEMP/calls"
              [[ $CASE != expired ]] || exit 1
              printf '2000\\n'
            ''')
            stub_tool(root, "date", '''
              [[ $1 == -u && $2 == +%s ]]
              if [[ $CASE == late ]]; then printf '2000\\n'; else printf '1000\\n'; fi
            ''')
            stub_tool(root, "gh", '''
              [[ $1 == api && $2 == --paginate && $3 == */releases/42/assets\\?* ]]
              printf '%s\\n' "$ASSETS_RESPONSE"
            ''')
            stub_tool(root, "curl", '''
              method=GET output= data= url=
              while [[ $# -gt 0 ]]; do
                case "$1" in
                  --output) output=$2; shift ;;
                  --request) method=$2; shift ;;
                  --data-binary) data=$2; shift ;;
                  https://ghcr.io/*) url=$1 ;;
                esac
                shift
              done
              case "$url" in
                https://ghcr.io/token) printf '%s\\n' '{"token":"offline"}' ;;
                */"$RELEASE_DIGEST") cp "$RUNNER_TEMP/index.json" "$output"; printf 200 ;;
                */v1.0.0)
                  if [[ $method == PUT ]]; then
                    cmp "${data#@}" "$RUNNER_TEMP/index.json"
                    printf 'put\\n' >> "$RUNNER_TEMP/calls"
                    touch "$RUNNER_TEMP/tag"
                  elif [[ $CASE == retry || -e "$RUNNER_TEMP/tag" || ( $CASE == same && -s "$RUNNER_TEMP/calls" ) ]]; then
                    cp "$RUNNER_TEMP/index.json" "$output"; printf 200
                  elif [[ $CASE == conflict && -s "$RUNNER_TEMP/calls" ]]; then
                    printf 'other index' > "$output"; printf 200
                  else
                    printf '%s' '{"errors":[{"code":"MANIFEST_UNKNOWN"}]}' > "$output"; printf 404
                  fi ;;
                *) exit 1 ;;
              esac
            ''')
            asset = {"name": "SHA256SUMS", "size": 17, "digest": "sha256:" + "a" * 64}
            (root / "bedrock-release-assets.json").write_text(json.dumps([asset]))
            env = {
                "PATH": f"{root}:{Path(shutil.which('jq')).parent}:{os.defpath}", "RUNNER_TEMP": temp,
                "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock", "GITHUB_REF_NAME": "v1.0.0",
                "GITHUB_ACTOR": "fixture", "GH_TOKEN": "fixture", "ALREADY_PUBLISHED": "false",
                "BEDROCK_IMAGE_REPOSITORY": "ghcr.io/cloudyfolks-io/bedrock",
                "RELEASE_DIGEST": f"sha256:{hashlib.sha256(source).hexdigest()}", "RELEASE_ID": "42",
                "ASSETS_RESPONSE": json.dumps([dict(asset, state="uploaded")]),
            }
            for case, code, calls in (
                ("new", 0, "recheck\nput\n"), ("retry", 0, ""), ("expired", 1, "recheck\n"),
                ("late", 1, "recheck\n"), ("same", 0, "recheck\n"), ("conflict", 1, "recheck\n"),
            ):
                with self.subTest(case=case):
                    (root / "calls").write_text("")
                    (root / "tag").unlink(missing_ok=True)
                    result, _ = run_step(publish_step("Promote the signed image digest"), "GITHUB_OUTPUT",
                                         dict(env, CASE=case), cwd=Path(__file__).parents[1])
                    self.assertEqual(result.returncode, code, result.stderr)
                    self.assertEqual((root / "calls").read_text(), calls)
                    if case == "late":
                        self.assertIn("expired before registry tag PUT", result.stderr)

    def test_undraft_checks_expiry_after_the_final_asset_read(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            asset = {"name": "SHA256SUMS", "size": 17, "digest": "sha256:" + "a" * 64}
            (root / "bedrock-release-assets.json").write_text(json.dumps([asset]))
            stub_tool(root, "python3", '[[ $2 == --recheck-tag ]]; printf "2000\\n"')
            stub_tool(root, "date", '''
              test -f "$RUNNER_TEMP/asset-read"
              printf '%s\\n' "$FINAL_TIME"
            ''')
            stub_tool(root, "gh", '''
              case "$2" in
                --paginate)
                  touch "$RUNNER_TEMP/asset-read"
                  printf '%s\\n' "$ASSETS_RESPONSE" ;;
                --method)
                  [[ $3 == PATCH ]]
                  touch "$RUNNER_TEMP/patch"
                  printf '%s\\n' '{"tag_name":"v1.0.0","draft":false}' ;;
                */releases/42)
                  printf '%s\\n' '{"tag_name":"v1.0.0","draft":true}' ;;
                *) exit 1 ;;
              esac
            ''')
            env = {
                "PATH": f"{root}:{Path(shutil.which('jq')).parent}:{os.defpath}", "RUNNER_TEMP": temp,
                "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock", "GITHUB_REF_NAME": "v1.0.0", "RELEASE_ID": "42",
                "ASSETS_RESPONSE": json.dumps([dict(asset, state="uploaded")]),
            }
            for final_time, code in (("1999", 0), ("2000", 1)):
                with self.subTest(final_time=final_time):
                    (root / "asset-read").unlink(missing_ok=True)
                    (root / "patch").unlink(missing_ok=True)
                    result, _ = run_step(publish_step("Publish the verified GitHub release"), "GITHUB_OUTPUT",
                                         dict(env, FINAL_TIME=final_time), cwd=Path(__file__).parents[1])
                    self.assertEqual(result.returncode, code, result.stderr)
                    self.assertEqual((root / "patch").exists(), code == 0)
                    if code:
                        self.assertIn("expired before undraft", result.stderr)

    def test_actual_ci_evidence_step_binds_the_merge_checkout_and_workflow(self):
        step = CI.split("      - name: Record the qualified merge tree\n", 1)[1].split("\n  plan:", 1)[0]
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            git_env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
            git_env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)

            def git(*args, data=None):
                return subprocess.check_output(
                    ("git", "-c", "user.name=Offline CI", "-c", "user.email=ci@example.test",
                     "-c", "commit.gpgsign=false", *args),
                    cwd=root, env=git_env, input=data, timeout=5,
                ).decode().strip()

            git("init", "-q", "--object-format=sha1")
            ci_file = root / ".github/workflows/ci.yml"
            ci_file.parent.mkdir(parents=True)
            ci_file.write_bytes(CI.encode())
            git("add", ".github/workflows/ci.yml")
            tree = git("write-tree")
            base = git("commit-tree", tree, data=b"base")
            head = git("commit-tree", tree, data=b"head")
            merge = git("commit-tree", tree, "-p", base, "-p", head, data=b"merge")
            git("update-ref", "HEAD", merge)
            env = {
                "GITHUB_EVENT_NAME": "pull_request", "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock",
                "GITHUB_REF": "refs/pull/42/merge", "GITHUB_SHA": merge,
                "GITHUB_WORKFLOW_REF": "cloudyfolks-io/bedrock/.github/workflows/ci.yml@refs/pull/42/merge",
                "GITHUB_RUN_ID": "55", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_WORKFLOW_SHA": merge,
                "PR_NUMBER": "42", "PR_BASE": base, "PR_HEAD": head,
            }
            result, _ = run_step(step, "GITHUB_OUTPUT", env, cwd=root)
            self.assertEqual(result.returncode, 0, result.stderr)
            prefix = "BEDROCK_CI_SOURCE_TREE_V1 "
            self.assertTrue(result.stdout.startswith(prefix))
            receipt = json.loads(result.stdout.removeprefix(prefix))
            self.assertEqual((receipt["checkout_sha"], receipt["tree_sha"]), (merge, tree))
            self.assertEqual((receipt["base_sha"], receipt["head_sha"]), (base, head))
            self.assertEqual(receipt["workflow_digest"], f"sha256:{hashlib.sha256(CI.encode()).hexdigest()}")
            for overrides in ({"PR_BASE": head}, {"GITHUB_WORKFLOW_SHA": head}, {"GITHUB_SHA": head}):
                with self.subTest(overrides=overrides):
                    result, _ = run_step(step, "GITHUB_OUTPUT", dict(env, **overrides), cwd=root)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertEqual(result.stdout, "")


if __name__ == "__main__":
    unittest.main()
