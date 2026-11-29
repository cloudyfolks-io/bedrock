import json
import os
import subprocess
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
                     "internal/cli/upgrade.go", "internal/operator/upgrade.go",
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
        self.assertIn("name: e2e-upgrade-abort", workflow)
        self.assertNotIn("  e2e-bundle:", workflow)
        authn = workflow.split("  e2e-authn:\n")[1].split("  e2e-tenant:")[0]
        self.assertIn("hack/e2e-init.sh", authn)
        self.assertIn("hack/e2e-authn.sh", authn)
        envtest = workflow.split("  envtest:\n")[1].split("  test:")[0]
        self.assertNotIn("needs:", envtest)
        self.assertIn("make test-envtest", envtest)
        self.assertIn("fail-fast: false", envtest)
        self.assertIn("shard: [packages, operator]", envtest)
        self.assertIn("ENVTEST_SHARD: ${{ matrix.shard }}", envtest)
        self.assertIn("schedule:", workflow)
        self.assertIn("workflow_dispatch:", workflow)
        self.assertIn(
            "needs: [plan, fast-checks, envtest, e2e-kind, e2e-authn, e2e-tenant, upgrade-build, e2e-upgrade]",
            workflow,
        )
        release = (Path(__file__).resolve().parents[1] / ".github/workflows/release.yml").read_text()
        self.assertIn("uses: ./.github/workflows/ci.yml", release)
        self.assertIn("needs: qualification", release)
        self.assertEqual(workflow.count("hack/e2e-upgrade-build.sh"), 1)
        self.assertIn("needs: [upgrade-build]", workflow)
        self.assertIn('test "$(cat dist/upgrade-source)" = "$(git rev-parse HEAD)"', workflow)

    def test_hosted_e2e_jobs_start_with_bounded_swap_setup(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        for job in sorted(ALL):
            with self.subTest(job=job):
                section = workflow.split(f"\n  e2e-{job}:\n", 1)[1]
                first_step = section.split("\n    steps:\n", 1)[1].splitlines()[0]
                self.assertRegex(first_step, r"^      - [*&]disable-swap$")
        step = workflow.split("      - &disable-swap\n", 1)[1].split("      - ", 1)[0]
        self.assertIn("        timeout-minutes: 2\n", step)

    def test_aggregate_requires_exact_selected_jobs(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        aggregate = workflow.split("  test:\n", 1)[1].split("  e2e-kind:\n", 1)[0]
        script = textwrap.dedent(aggregate.split("        run: |\n", 1)[1])
        self.assertIn("if: always()", aggregate)
        self.assertIn("JOB_RESULTS: ${{ toJSON(needs) }}", aggregate)

        for tier in ([], ["kind"], sorted(ALL)):
            with self.subTest(tier=tier):
                jobs = {name: {"result": "success"} for name in ("plan", "fast-checks", "envtest")}
                jobs["plan"]["outputs"] = {"jobs": json.dumps(tier)}
                jobs.update({
                    name: {"result": "success" if key in tier else "skipped"}
                    for name, key in (
                        ("e2e-kind", "kind"), ("e2e-authn", "authn"), ("e2e-tenant", "tenant"),
                        ("upgrade-build", "upgrade"), ("e2e-upgrade", "upgrade"),
                    )
                })

                def run(payload):
                    return subprocess.run(
                        ["bash", "-e", "-c", script], env={**os.environ, "JOB_RESULTS": json.dumps(payload)},
                        capture_output=True, text=True,
                    )

                result = run(jobs)
                self.assertEqual(result.returncode, 0, result.stderr)
                for name, state in jobs.items():
                    unexpected = "skipped" if state["result"] == "success" else "success"
                    self.assertNotEqual(run(jobs | {name: state | {"result": unexpected}}).returncode, 0)
                if tier:
                    self.assertNotEqual(run(jobs | {"e2e-kind": {"result": "failure"}}).returncode, 0)
                self.assertNotEqual(run(jobs | {"plan": {"result": "success", "outputs": {}}}).returncode, 0)
