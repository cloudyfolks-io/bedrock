import json
import os
import re
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path

from ci_packages import partition
from ci_plan import ALL, select


class PlanTest(unittest.TestCase):
    def test_full_qualification(self):
        self.assertEqual(set(select(["ui/login/index.ts"], full=True)), ALL)
        self.assertEqual(set(select([], full=True)), ALL)

    def test_fail_closed(self):
        for path in ["go.mod", ".github/workflows/ci.yml", "internal/new/file.go",
                     "internal/cli/init.go", "internal/operator/cluster_controller.go",
                     "hack/e2e-init.sh", "release/components.yaml", "Makefile"]:
            with self.subTest(path=path):
                self.assertEqual(select([path]), ["kind"])

    def test_tiers(self):
        self.assertEqual(select(["docs/design.md"]), [])
        self.assertEqual(select([]), ["kind"])
        self.assertEqual(select(["internal/authn/server/server.go"]), ["kind"])
        self.assertEqual(select(["internal/compute/container.go"]), ["kind"])
        self.assertEqual(select(["internal/database/endpoint.go"]), ["kind"])
        self.assertEqual(select(["internal/authn/a.go", "internal/network/b.go"]), ["kind"])

    def test_packages_cover_each_original_once(self):
        main = {"Main": True}
        objects = [
            {"ImportPath": "local/unit", "Module": main},
            {"ImportPath": "local/env", "Module": main},
            {"ImportPath": "local/env [local/env.test]", "ForTest": "local/env",
             "Module": main, "Deps": ["sigs.k8s.io/controller-runtime/pkg/envtest"]},
            {"ImportPath": "local/env.test", "Module": main},
            {"ImportPath": "external"},
        ]
        fast, slow = partition("".join(json.dumps(obj) for obj in objects))
        self.assertEqual(fast, ["local/unit"])
        self.assertEqual(slow, ["local/env"])
        self.assertFalse(set(fast) & set(slow))

    def test_workflow_retains_release_e2e_and_parallel_envtest(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        for job in ALL:
            self.assertIn(f"  e2e-{job}:", workflow)
        self.assertNotIn("  e2e-bundle:", workflow)
        authn = workflow.split("  e2e-authn:\n")[1].split("  e2e-tenant:")[0]
        self.assertIn("hack/e2e-init.sh", authn)
        self.assertIn("hack/e2e-authn.sh", authn)
        envtest = workflow.split("  envtest:\n")[1].split("  test:")[0]
        self.assertNotIn("needs:", envtest)
        self.assertIn("make test-envtest", envtest)
        self.assertIn("fail-fast: false", envtest)
        self.assertIn("shard: [packages-1, packages-2, operator]", envtest)
        self.assertIn("ENVTEST_SHARD: ${{ matrix.shard }}", envtest)
        self.assertIn("schedule:", workflow)
        self.assertIn("workflow_dispatch:", workflow)
        self.assertIn(
            "needs: [source-tree, plan, ui, ui-tests, fast-checks, tooling-tests, release-check, envtest, registry-integration, e2e-kind, e2e-authn, e2e-tenant]",
            workflow,
        )
        release = (Path(__file__).resolve().parents[1] / ".github/workflows/release.yml").read_text()
        self.assertIn("uses: ./.github/workflows/ci.yml", release)
        self.assertIn("needs: [prepare, qualification]", release)

    def test_hosted_e2e_jobs_start_with_bounded_swap_setup(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        for job in sorted(ALL):
            with self.subTest(job=job):
                section = workflow.split(f"\n  e2e-{job}:\n", 1)[1]
                first_step = section.split("\n    steps:\n", 1)[1].splitlines()[0]
                self.assertRegex(first_step, r"^      - [*&]disable-swap$")
        step = workflow.split("      - &disable-swap\n", 1)[1].split("      - ", 1)[0]
        self.assertIn("        timeout-minutes: 2\n", step)

    def test_non_pr_qualification_selects_every_suite(self):
        root = Path(__file__).resolve().parents[1]
        workflow = (root / ".github/workflows/ci.yml").read_text()
        self.assertIn("  workflow_dispatch:\n  workflow_call:\npermissions:", workflow)
        plan = workflow.split("  plan:\n", 1)[1].split("  ui:\n", 1)[0]
        script = textwrap.dedent(plan.split("        run: |\n", 1)[1])
        with tempfile.TemporaryDirectory() as scratch:
            (Path(scratch) / "hack").symlink_to(root / "hack")
            for event in ("workflow_dispatch", "schedule", "push"):
                with self.subTest(event=event):
                    result = subprocess.run(
                        ["bash", "-e", "-c", script], cwd=scratch,
                        env={**os.environ, "EVENT": event, "GITHUB_OUTPUT": "/dev/stdout"},
                        capture_output=True, text=True,
                    )
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(json.loads(result.stdout.removeprefix("jobs=")), sorted(ALL))

    def test_fast_checks_run_every_offline_tooling_test(self):
        root = Path(__file__).resolve().parents[1]
        workflow = (root / ".github/workflows/ci.yml").read_text()
        fast = workflow.split("\n  tooling-tests:\n", 1)[1].split("\n  release-check:\n", 1)[0]
        self.assertIn("/usr/bin/python3 hack/ci_unittest.py\n", fast)
        for path in sorted({*root.glob("hack/test_*.py"), *root.glob("hack/*/test_*.py")}):
            name = path.relative_to(root).as_posix()
            if path.name.startswith("test_ci_") and path.parent.name == "hack":
                continue
            with self.subTest(test=name):
                self.assertRegex(fast, rf"cd {re.escape(path.parent.relative_to(root).as_posix())} "
                                       rf"&& /usr/bin/python3 -m unittest[^)]*\b{path.stem}\b")
        for module in sorted(root.glob("hack/*/go.mod")):
            directory = module.parent.relative_to(root).as_posix()
            with self.subTest(module=directory):
                self.assertIn(f"(cd {directory} && go vet ./... && go test -count=1 ./...)", fast)

    def test_ui_is_built_once_from_the_exact_source(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        producer, tests = workflow.split("\n  ui:\n", 1)[1].split("\n  fast-checks:\n", 1)[0].split("\n  ui-tests:\n", 1)
        self.assertIn("      - run: make ui-build\n", producer)
        self.assertRegex(tests, r"      - run: make ui-test$")
        self.assertIn("uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2\n        with:\n          name: ui-${{ github.sha }}", producer)
        for job, needs in (("release-check", "ui"), ("e2e-kind", "[ui, plan]"), ("e2e-authn", "[ui, plan]"), ("e2e-tenant", "[ui, plan]")):
            with self.subTest(job=job):
                consumer = re.split(r"\n  [\w-]+:\n", workflow.split(f"\n  {job}:\n", 1)[1], maxsplit=1)[0]
                self.assertIn(f"    needs: {needs}\n", consumer)
                self.assertIn('      UI_PREBUILT: "1"\n', consumer)
                self.assertIn("uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2\n        with:\n          name: ui-${{ github.sha }}", consumer)

    def test_the_containerfile_is_built_as_released(self):
        # e2e-kind replaces the build stage with the files that it has built already.
        root = Path(__file__).resolve().parents[1]
        workflow = (root / ".github/workflows/ci.yml").read_text()
        release = workflow.split("\n  release-check:\n", 1)[1].split("\n  envtest:\n", 1)[0]
        self.assertIn("      - run: docker build --build-arg VERSION=ci -f Containerfile .", release)
        self.assertRegex((root / "Containerfile").read_text(), r"(?m)^FROM .* AS build$")
        self.assertIn('--build-context "build=$tmpdir/build" -f Containerfile .', (root / "hack/e2e-kind.sh").read_text())

    def test_only_main_saves_go_caches(self):
        root = Path(__file__).resolve().parents[1]
        for path in sorted([*root.glob(".github/workflows/*.yml"), *root.glob(".github/actions/*/action.yml")]):
            if path.name == "go-cache.yml":
                continue
            with self.subTest(path=path.name):
                text = path.read_text()
                self.assertNotRegex(text, r"actions/cache(/save)?@")
                if path.name != "release.yml":
                    self.assertEqual(text.count("actions/setup-go@"), text.count("cache: false"))
        writer = (root / ".github/workflows/go-cache.yml").read_text()
        self.assertIn("on:\n  push:\n    branches: [main]\n  workflow_dispatch:\n", writer)

    def test_registry_integration_runs_the_shipped_registry_when_code_changes(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        job = workflow.split("\n  registry-integration:\n", 1)[1]
        job = re.split(r"\n  [a-z0-9-]+:\n", job, maxsplit=1)[0]
        self.assertIn("    needs: plan\n", job)
        self.assertIn("    if: contains(fromJSON(needs.plan.outputs.jobs), 'kind')\n", job)
        self.assertIn("go test -tags registryintegration -run Integration -count=1 -v ./internal/registry/native", job)
        self.assertRegex(job, r"REGTEST_S3_IMAGE: docker\.io/chrislusf/seaweedfs:[0-9.]+@sha256:[0-9a-f]{64}\n")

    def test_aggregate_requires_exact_selected_jobs(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        aggregate = workflow.split("  test:\n", 1)[1].split("  e2e-kind:\n", 1)[0]
        script = textwrap.dedent(aggregate.split("        run: |\n", 1)[1])
        self.assertIn("if: always()", aggregate)
        self.assertIn("JOB_RESULTS: ${{ toJSON(needs) }}", aggregate)

        for tier in ([], ["kind"], sorted(ALL)):
            with self.subTest(tier=tier):
                jobs = {name: {"result": "success"} for name in ("plan", "ui", "ui-tests", "fast-checks", "tooling-tests", "release-check", "envtest")}
                event = "workflow_dispatch" if tier == sorted(ALL) else "pull_request"
                jobs["source-tree"] = {"result": "success" if event == "pull_request" else "skipped"}
                jobs["plan"]["outputs"] = {"jobs": json.dumps(tier)}
                jobs.update({
                    name: {"result": "success" if key in tier else "skipped"}
                    for name, key in (
                        ("registry-integration", "kind"),
                        ("e2e-kind", "kind"), ("e2e-authn", "authn"), ("e2e-tenant", "tenant"),
                    )
                })

                def run(payload, event_name=event):
                    return subprocess.run(
                        ["bash", "-e", "-c", script], capture_output=True, text=True,
                        env={**os.environ, "GITHUB_EVENT_NAME": event_name, "JOB_RESULTS": json.dumps(payload)},
                    )

                result = run(jobs)
                self.assertEqual(result.returncode, 0, result.stderr)
                for name, state in jobs.items():
                    unexpected = "skipped" if state["result"] == "success" else "success"
                    self.assertNotEqual(run(jobs | {name: state | {"result": unexpected}}).returncode, 0)
                if tier:
                    self.assertNotEqual(run(jobs | {"e2e-kind": {"result": "failure"}}).returncode, 0)
                    self.assertNotEqual(run(jobs | {"registry-integration": {"result": "failure"}}).returncode, 0)
                self.assertNotEqual(run(jobs | {"plan": {"result": "success", "outputs": {}}}).returncode, 0)
                if event == "pull_request":
                    result = run(jobs | {"source-tree": {"result": "skipped"}}, "workflow_dispatch")
                    self.assertIn("Unexpected qualification plan", result.stderr)
                    self.assertNotEqual(result.returncode, 0)
