import json
import os
import re
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path
from unittest import mock

from ci_packages import partition
from ci_plan import ALL, MINUTES, SHARD_JOBS, SHARDS_PER_JOB, group, select

ROOT = Path(__file__).resolve().parents[1]
FAST = ("ui-tests", "fast-checks", "tooling-tests", "release-check", "envtest")
TIERS = {"registry-integration": "kind", "e2e-kind": "kind", "e2e-authn": "authn", "e2e-tenant": "tenant"}
SHARDS = ("core", "compute", "network", "container", "clusters",
          "objectstorage", "registry", "backup", "observe", "storage", "cascade")
EMPTY = ("database", "identity", "gateway", "apps")


def workflow_text():
    return (ROOT / ".github/workflows/ci.yml").read_text()


def job(name):
    section = workflow_text().split(f"\n  {name}:\n", 1)[1]
    return re.split(r"\n  [\w-]+:\n", section, maxsplit=1)[0]


def run_block(section, step):
    body = section.split(step, 1)[1].split("run: |\n", 1)[1]
    indent = len(body) - len(body.lstrip(" "))
    lines = []
    for line in body.splitlines():
        if line.strip() and len(line) - len(line.lstrip(" ")) < indent:
            break
        lines.append(line[indent:])
    return "\n".join(lines) + "\n"


def write_shards(directory, steps=SHARDS, empty=EMPTY, setup=()):
    directory.mkdir(parents=True, exist_ok=True)
    for name in (*steps, *empty):
        listed = "" if name in empty else f"{name}_one {name}_two"
        text = f"shard_fixture=vm\nshard_sources=({name})\nshard_images=()\nshard_steps=({listed})\nshard_dump() {{ :; }}\n"
        if name in setup:
            text += "shard_setup() { echo setup; }\n"
        (directory / f"{name}.sh").write_text(text)


def run_plan(event="workflow_dispatch", shards="", paths=(), **files):
    """Run the shell block of the plan job in a checkout with the given shard files."""
    with tempfile.TemporaryDirectory() as scratch:
        hack = Path(scratch) / "hack"
        write_shards(hack / "e2e/shards", **files)
        (hack / "ci_plan.py").symlink_to(ROOT / "hack/ci_plan.py")
        fake_git = Path(scratch) / "git"
        fake_git.write_text("#!/bin/sh\nprintf '%s\\0' $CHANGED\n")
        fake_git.chmod(0o755)
        output = Path(scratch) / "output"
        output.write_text("")
        result = subprocess.run(
            ["bash", "-e", "-c", run_block(job("plan"), "id: plan")], cwd=scratch, capture_output=True, text=True,
            env={**os.environ, "PATH": f"{scratch}:{os.environ['PATH']}", "EVENT": event, "SHARDS": shards,
                 "BASE": "a", "HEAD": "b", "CHANGED": " ".join(paths), "GITHUB_OUTPUT": str(output)},
        )
        pwned = (Path(scratch) / "pwned").exists()
        outputs = dict(line.split("=", 1) for line in output.read_text().splitlines())
    return result, outputs, pwned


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

    def test_non_pr_qualification_selects_every_suite_and_shard(self):
        self.assertIn("  workflow_call:\npermissions:", workflow_text())
        for event, shards in (("workflow_dispatch", ""), ("workflow_dispatch", "all"), ("schedule", ""), ("push", "")):
            with self.subTest(event=event, shards=shards):
                result, outputs, _ = run_plan(event, shards)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(outputs["jobs"]), sorted(ALL))
                self.assertEqual(outputs["partial"], "false")
                groups = json.loads(outputs["shards"])
                self.assertEqual(sorted(sum(groups, [])), sorted(SHARDS))
                self.assertEqual(len(groups), 7)
                self.assertLessEqual(max(map(len, groups)), 3)

    def test_the_longest_shards_start_first(self):
        _, outputs, _ = run_plan()
        groups = json.loads(outputs["shards"])
        self.assertIn(["container"], groups)
        loads = [sum(MINUTES[name] for name in group) for group in groups]
        self.assertEqual(loads, sorted(loads, reverse=True))
        self.assertLess(max(loads), 2 * MINUTES["container"])

    def test_the_cascade_is_the_last_shard_of_its_job(self):
        for jobs in (group(dict.fromkeys(SHARDS, False), SHARDS), group({"cascade": False, "storage": False}, ["cascade", "storage"])):
            shared = [job for job in jobs if "cascade" in job]
            self.assertEqual([job[-1] for job in shared], ["cascade"])
        with mock.patch("ci_plan.SHARD_JOBS", 1):
            self.assertEqual(group({"cascade": False, "storage": False}, ["cascade", "storage"]), [["storage", "cascade"]])

    def test_the_network_runs_after_the_shards_that_need_its_external_connection(self):
        names = ["network", "clusters", "cascade"]
        with mock.patch("ci_plan.SHARD_JOBS", 1):
            self.assertEqual(group(dict.fromkeys(names, False), names), [["clusters", "network", "cascade"]])

    def test_a_new_shard_needs_no_workflow_edit_and_counts_as_long(self):
        result, outputs, _ = run_plan(steps=(*SHARDS, "database", "identity", "gateway", "apps"), empty=())
        self.assertEqual(result.returncode, 0, result.stderr)
        groups = json.loads(outputs["shards"])
        self.assertEqual(len(groups), 7)
        self.assertEqual(sorted(sum(groups, [])), sorted([*SHARDS, *EMPTY]))
        self.assertLessEqual(max(map(len, groups)), 3)
        _, outputs, _ = run_plan(steps=("clusters", "migration"), empty=())
        self.assertEqual(json.loads(outputs["shards"]), [["migration"], ["clusters"]])

    def test_a_shard_with_its_own_install_gets_its_own_job(self):
        result, outputs, _ = run_plan(steps=(*SHARDS, "migration"), setup=("migration",))
        self.assertEqual(result.returncode, 0, result.stderr)
        groups = json.loads(outputs["shards"])
        self.assertIn(["migration"], groups)
        self.assertEqual(len(groups), 7)

    def test_a_named_list_runs_only_these_shards(self):
        for shards, groups in (("registry", [["registry"]]),
                               ("network, registry,network,", [["registry"], ["network"]])):
            with self.subTest(shards=shards):
                result, outputs, _ = run_plan(shards=shards)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(outputs["shards"]), groups)
                self.assertEqual(json.loads(outputs["jobs"]), ["tenant"])
                self.assertEqual(outputs["partial"], "true")

    def test_unknown_names_and_injected_text_are_rejected(self):
        for shards in ("nothing", "registry,nothing", "database", ",", " all", "ALL", "../registry",
                       '"; touch pwned; "', "$(touch pwned)", "`touch pwned`", "--full",
                       "registry\n::set-output name=x::y"):
            with self.subTest(shards=shards):
                result, outputs, pwned = run_plan(shards=shards)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(outputs, {})
                self.assertFalse(pwned)
                self.assertNotIn("\n::", result.stdout + result.stderr)
                self.assertIn("shard", result.stderr)
        plan = job("plan")
        self.assertIn("SHARDS: ${{ inputs.shards }}", plan)
        uses = [line.split()[0] for line in workflow_text().splitlines() if "${{ inputs.shards }}" in line]
        self.assertEqual(uses, ["SHARDS:"])

    def test_full_runs_of_a_branch_share_one_concurrency_group(self):
        suffix = re.search(r"(?m)^  group: ci-\$\{\{ [^}]+ \}\}-\$\{\{ ([^}]+) \}\}$", workflow_text()).group(1)
        # && and || of GitHub return an operand, as and and or of Python do.
        python = suffix.replace("&&", "and").replace("||", "or").replace("inputs.shards", "shards")

        def group(shards):
            return eval(python, {"shards": shards}) or ""

        # A schedule has no inputs.
        for shards in (None, "", "all"):
            with self.subTest(shards=shards):
                self.assertEqual(group(shards), "")
        self.assertEqual(group("registry,network"), "registry,network")

    def test_a_full_run_without_shards_fails_but_a_pull_request_does_not(self):
        result, _, _ = run_plan(steps=())
        self.assertNotEqual(result.returncode, 0)
        result, outputs, _ = run_plan("pull_request", paths=["go.mod"], steps=())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(outputs, {"jobs": '["kind"]', "shards": "[]", "partial": "false"})

    def test_a_named_run_skips_every_other_job(self):
        condition = "    if: github.event_name != 'workflow_dispatch' || inputs.shards == '' || inputs.shards == 'all'\n"
        for name in ("ui-tests", "fast-checks", "tooling-tests", "envtest"):
            with self.subTest(job=name):
                self.assertIn(condition, job(name) + "\n")
                self.assertNotIn("needs:", job(name))
        self.assertIn(condition, job("release-check") + "\n")
        for name in ("plan", "ui"):
            self.assertNotRegex(job(name), r"(?m)^    if:")
        for name, tier in TIERS.items():
            self.assertIn(f"    if: contains(fromJSON(needs.plan.outputs.jobs), '{tier}')\n", job(name))

    def test_a_full_run_has_at_most_20_jobs(self):
        names = re.findall(r"(?m)^  ([\w-]+):$", workflow_text().split("\njobs:\n", 1)[1])
        # source-tree is for pull requests, which start no shard.
        others = [name for name in names if name not in ("source-tree", "e2e-tenant")]
        count = len(others) + len(job("envtest").split("shard: [", 1)[1].split("]")[0].split(",")) - 1
        self.assertLessEqual(count + SHARD_JOBS, 20)

    def test_tenant_jobs_run_their_shards_and_upload_each_result(self):
        tenant = job("e2e-tenant")
        self.assertIn("    timeout-minutes: 90\n", tenant)
        self.assertIn("      fail-fast: false\n", tenant)
        self.assertIn("        shards: ${{ fromJSON(needs.plan.outputs.shards) }}\n", tenant)
        self.assertEqual(tenant.count("SHARDS: ${{ join(matrix.shards, ' ') }}\n"), 2)
        self.assertIn("E2E_SPIKES: ${{ github.event_name == 'schedule' && '1' || '' }}\n", tenant)
        for index in range(SHARDS_PER_JOB):
            self.assertIn(
                f"        if: always() && matrix.shards[{index}]\n"
                "        with:\n"
                f"          name: e2e-result-${{{{ matrix.shards[{index}] }}}}\n"
                f"          path: dist/e2e-result/${{{{ matrix.shards[{index}] }}}}.json\n"
                # A re-run of the job uploads the same name again.
                "          overwrite: true\n", tenant + "\n")
        self.assertNotIn(f"matrix.shards[{SHARDS_PER_JOB}]", tenant)

    def run_tenant_step(self, step, shards, **files):
        with tempfile.TemporaryDirectory() as scratch:
            hack = Path(scratch) / "hack"
            write_shards(hack / "e2e/shards", **files)
            for name, body in (("e2e-init.sh", 'echo init >>calls\n'),
                               ("e2e-tenant.sh", 'echo "$E2E_SHARD" >>calls\n[ "$E2E_SHARD" != "$FAIL" ]\n')):
                (hack / name).write_text("#!/usr/bin/env bash\n" + body)
                (hack / name).chmod(0o755)
            for name, body in (("sudo", 'shift\nexec "$@"\n'), ("go", "echo /go\n")):
                (Path(scratch) / name).write_text("#!/bin/sh\n" + body)
                (Path(scratch) / name).chmod(0o755)
            result = subprocess.run(
                ["bash", "-e", "-c", run_block(job("e2e-tenant"), step)], cwd=scratch,
                env={**os.environ, "PATH": f"{scratch}:{os.environ['PATH']}", "SHARDS": shards, "FAIL": "core"},
                capture_output=True, text=True,
            )
            calls = Path(scratch) / "calls"
            return result, calls.read_text().splitlines() if calls.exists() else []

    def test_every_shard_of_a_job_runs_even_after_a_failed_one(self):
        result, calls = self.run_tenant_step("name: Run the shards", "core storage")
        self.assertEqual(calls, ["core", "storage"])
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Failed shards: core\n", result.stderr)
        result, calls = self.run_tenant_step("name: Run the shards", "network storage")
        self.assertEqual((result.returncode, calls), (0, ["network", "storage"]), result.stderr)

    def test_a_shard_setup_replaces_the_default_install(self):
        result, calls = self.run_tenant_step("name: Install Bedrock", "network storage")
        self.assertEqual((result.returncode, calls), (0, ["init"]), result.stderr)
        result, calls = self.run_tenant_step("name: Install Bedrock", "migration", steps=("migration",), setup=("migration",))
        self.assertEqual((result.returncode, calls, result.stdout), (0, [], "setup\n"), result.stderr)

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
                self.assertEqual(text.count("actions/setup-go@"), text.count("cache: false"))
        writer = (root / ".github/workflows/go-cache.yml").read_text()
        self.assertIn("on:\n  push:\n    branches: [main]\n  workflow_dispatch:\n", writer)

    def test_registry_integration_runs_the_shipped_registry_when_code_changes(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml").read_text()
        job = workflow.split("\n  registry-integration:\n", 1)[1]
        job = re.split(r"\n  [a-z0-9-]+:\n", job, maxsplit=1)[0]
        self.assertIn("    needs: plan\n", job)
        self.assertIn("    if: contains(fromJSON(needs.plan.outputs.jobs), 'kind')\n", job)
        self.assertIn("go test -tags registryintegration -run Integration -count=1 -v ./internal/registry\n", job)
        self.assertRegex(job, r"REGTEST_S3_IMAGE: docker\.io/chrislusf/seaweedfs:[0-9.]+@sha256:[0-9a-f]{64}\n")

    def aggregate(self, jobs, event):
        script = textwrap.dedent(job("test").split("        run: |\n", 1)[1])
        return subprocess.run(
            ["bash", "-e", "-c", script], capture_output=True, text=True,
            env={**os.environ, "GITHUB_EVENT_NAME": event, "JOB_RESULTS": json.dumps(jobs)},
        )

    def results(self, tiers, event, partial=False):
        jobs = {name: {"result": "success"} for name in ("plan", "ui")}
        jobs.update({name: {"result": "skipped" if partial else "success"} for name in FAST})
        jobs.update({name: {"result": "success" if tier in tiers and not (partial and name != "e2e-tenant") else "skipped"}
                     for name, tier in TIERS.items()})
        jobs["source-tree"] = {"result": "success" if event == "pull_request" else "skipped"}
        jobs["plan"]["outputs"] = {"jobs": json.dumps(tiers), "partial": json.dumps(partial)}
        return jobs

    def test_aggregate_requires_exact_selected_jobs(self):
        self.assertIn("if: always()", job("test"))
        self.assertIn("JOB_RESULTS: ${{ toJSON(needs) }}", job("test"))
        cases = (([], "pull_request", False), (["kind"], "pull_request", False),
                 (sorted(ALL), "workflow_dispatch", False), (["tenant"], "workflow_dispatch", True))
        for tiers, event, partial in cases:
            with self.subTest(tiers=tiers, partial=partial):
                jobs = self.results(tiers, event, partial)
                result = self.aggregate(jobs, event)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual("PARTIAL: not a qualification" in result.stdout, partial)
                for name, state in jobs.items():
                    for unexpected in {"success", "skipped", "failure"} - {state["result"]}:
                        self.assertNotEqual(self.aggregate(jobs | {name: state | {"result": unexpected}}, event).returncode, 0)
                self.assertNotEqual(
                    self.aggregate(jobs | {"plan": {"result": "success", "outputs": {}}}, event).returncode, 0)
        for tiers, partial in ((["kind"], False), (["tenant"], True)):
            with self.subTest(refused=tiers):
                jobs = self.results(tiers, "pull_request", partial) if partial else self.results(tiers, "workflow_dispatch")
                result = self.aggregate(jobs, "pull_request" if partial else "workflow_dispatch")
                self.assertIn("Unexpected qualification plan", result.stderr)

