"""The shard files of the tenant suite and the runner that reads them."""

import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
E2E = ROOT / "hack/e2e"
SHARDS = E2E / "shards"
FIXTURES = {"none": [], "tenancy": ["tenancy"], "vm": ["tenancy", "images", "compute"]}


def bash(script, **env):
    return subprocess.run(["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, capture_output=True, text=True,
                          timeout=60, env={**os.environ, **env})


def checked(script):
    result = bash(script)
    if result.returncode:
        raise AssertionError(result.stderr)
    return result.stdout


def shard_order():
    return checked('source hack/e2e/fixtures.sh; printf "%s\\n" "${e2e_shards[@]}"').split()


def load(name, spikes="1"):
    out = checked(f'E2E_SPIKES={spikes}; source hack/e2e/fixtures.sh; load_shard {name}\n'
                  'echo "fixture $shard_fixture"; echo "sources ${shard_sources[*]}"\n'
                  'echo "images ${shard_images[*]}"; echo "steps ${shard_steps[*]}"; declare -f shard_dump')
    lines = out.split("\n")
    shard = {line.split(" ", 1)[0]: line.split(" ", 1)[1].split() for line in lines[:4]}
    shard["fixture"] = shard["fixture"][0]
    shard["dump"] = "\n".join(lines[4:])
    return shard


def definitions(file):
    """The functions and the variables that one step file defines."""
    out = checked(f"""
source hack/e2e/lib.sh
workdir=/nonexistent
before_functions=" $(compgen -A function | tr '\\n' ' ') "
before_variables=" $(compgen -v | tr '\\n' ' ') before_variables file_functions name "
source hack/e2e/tenant/{file}.sh
for name in $(compgen -A function); do
  [[ $before_functions == *" $name "* ]] || {{ printf '\\001F %s\\n' "$name"; declare -f "$name"; }}
done
for name in $(compgen -v); do
  [[ $before_variables == *" $name "* ]] || printf '\\001V %s\\n' "$name"
done
""")
    functions, variables = {}, set()
    for block in out.split("\x01")[1:]:
        head, _, body = block.partition("\n")
        kind, name = head.split()
        if kind == "F":
            functions[name] = body
        else:
            variables.add(name)
    return functions, variables


class ShardFilesTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.order = shard_order()
        cls.shards = {name: load(name) for name in cls.order}
        cls.files = {path.stem: definitions(path.stem) for path in (E2E / "tenant").glob("*.sh")
                     if path.stem != "panel-fixture"}

    def test_every_shard_file_has_a_place_in_the_table(self):
        self.assertEqual(sorted(self.order), sorted(path.stem for path in SHARDS.glob("*.sh")))

    def test_fixtures_sources_and_images_are_valid(self):
        for name, shard in self.shards.items():
            with self.subTest(shard=name):
                self.assertIn(shard["fixture"], FIXTURES)
                for source in shard["sources"]:
                    self.assertIn(source, self.files)
                for image in shard["images"]:
                    self.assertRegex(image, r"^docker\.io/[a-z0-9._/-]+:[A-Za-z0-9._-]+$")

    def test_a_shard_file_only_declares(self):
        for path in SHARDS.glob("*.sh"):
            with self.subTest(shard=path.stem):
                result = bash(f"kubectl() {{ echo ran >&2; }}; source {path}")
                self.assertEqual((result.returncode, result.stdout, result.stderr), (0, "", ""))

    def test_every_step_is_defined_in_a_source_of_its_shard(self):
        for name, shard in self.shards.items():
            for step in shard["steps"]:
                with self.subTest(shard=name, step=step):
                    self.assertTrue(any(step in self.files[source][0] for source in shard["sources"]))

    def test_every_step_is_in_one_shard_and_in_no_fixture(self):
        steps = [step for shard in self.shards.values() for step in shard["steps"]]
        steps += checked('source hack/e2e/fixtures.sh; fixture_steps tenancy; fixture_steps vm').split()
        self.assertEqual(sorted(steps), sorted(set(steps)))

    def test_a_shard_has_every_helper_that_its_steps_use(self):
        everywhere = {name: body for functions, _ in self.files.values() for name, body in functions.items()}
        variables = set().union(*(found for _, found in self.files.values()))
        for name, shard in self.shards.items():
            sources = {"restore", "node-images", *shard["sources"], *FIXTURES[shard["fixture"]]}
            functions = {f: body for source in sources for f, body in self.files[source][0].items()}
            defined = set().union(*(self.files[source][1] for source in sources))
            todo = list(shard["steps"])
            todo += [step for level in ("tenancy", "vm") if level in (shard["fixture"], "tenancy")
                     for step in checked(f'source hack/e2e/fixtures.sh; fixture_steps {level}').split()
                     if shard["fixture"] != "none"]
            bodies, seen = [shard["dump"]], set()
            while todo or bodies:
                if not bodies:
                    function = todo.pop()
                    if function in seen:
                        continue
                    seen.add(function)
                    with self.subTest(shard=name, function=function):
                        self.assertTrue(function in functions, "no source of the shard defines it")
                    bodies.append(functions.get(function, ""))
                body = bodies.pop()
                todo += [word for word in re.findall(r"\b[a-z][a-z0-9_]+\b", body)
                         if word in everywhere and word not in seen]
                for word in re.findall(r"\$\{?#?([a-z][a-z0-9_]+)", body):
                    if word in variables:
                        with self.subTest(shard=name, variable=word):
                            self.assertTrue(word in defined, "no source of the shard defines it")

    def test_the_cascade_builds_what_it_deletes(self):
        self.assertEqual(self.shards["cascade"]["fixture"], "vm")
        self.assertEqual(self.shards["cascade"]["steps"], ["cascade_fixture", "cascade_project", "cascade_tenant"])
        fixture = self.files["cascade"][0]["cascade_fixture"]
        for need in ("object_user writer", 'object_bucket "$NS" data', "hello.txt", "record_namespace objectstorage-e2e"):
            self.assertIn(need, fixture)

    def test_the_cascade_asks_only_for_kinds_that_exist(self):
        script = """
source hack/e2e/lib.sh; PROJECT=web
kubectl() {
  case "$*" in
    "get crd clusters.k0smotron.io") return "$ABSENT" ;;
    *) echo "$*" >&2 ;;
  esac
}
source hack/e2e/tenant/cascade.sh
owned_kinds_list
"""
        self.assertIn("clusters.k0smotron.io", bash(script, ABSENT="0").stdout)
        without = bash(script, ABSENT="1").stdout
        self.assertNotIn("k0smotron", without)
        self.assertIn("kubernetesclusters.compute.cloudyfolks.io", without)

    def test_the_spike_runs_only_on_request(self):
        self.assertNotIn("objectstorage_iam_spike", load("objectstorage", spikes="")["steps"])
        self.assertIn("objectstorage_iam_spike", self.shards["objectstorage"]["steps"])

    def test_flaky_steps_carry_two_runs(self):
        steps = {step for shard in self.shards.values() for step in shard["steps"]}
        for line in (E2E / "flaky.txt").read_text().splitlines():
            if not line or line.startswith("#"):
                continue
            with self.subTest(line=line):
                self.assertRegex(line, r"^[a-z0-9_]+ [0-9]+ [0-9]+$")
                self.assertIn(line.split()[0], steps)

    def test_the_images_of_every_shard_are_pulled(self):
        with tempfile.TemporaryDirectory() as directory:
            hack = Path(directory, "hack")
            shutil.copytree(SHARDS, hack / "e2e/shards")
            shutil.copy(E2E / "fixtures.sh", hack / "e2e/fixtures.sh")
            shutil.copy(ROOT / "hack/e2e-tenant-images.sh", hack)
            for name in ("apps", "gateway"):
                with (hack / f"e2e/shards/{name}.sh").open("a") as shard:
                    shard.write("shard_images=(docker.io/library/nginx:1.29)\n")
            crane = Path(directory, "crane")
            crane.write_text('#!/bin/sh\nif [ "$1" = digest ]; then echo sha256:0; else : >"$5"; fi\n')
            crane.chmod(0o755)
            subprocess.run(["bash", "hack/e2e-tenant-images.sh"], cwd=directory, check=True, capture_output=True,
                           env={**os.environ, "CRANE": str(crane)}, timeout=30)
            out = Path(directory, "dist/cache/e2e-tenant")
            self.assertTrue((out / "nginx.tar").exists())
            self.assertTrue((out / "busybox.tar").exists())
            self.assertEqual((out / "images.txt").read_text().count("nginx:1.29@"), 1)


FAKE_LIB = r"""
kubectl() {
  case "$*" in
    'get cluster.platform.cloudyfolks.io cluster '*) echo 203.0.113.4 ;;
    'get setting platform.host '*) echo example.test ;;
    '-n cert-manager get secret bedrock-ca '*) echo Y2E= ;;
    'get namespace kube-system '*) echo "$CLUSTER_UID" ;;
  esac
}
pin_hosts() { :; }
install() { :; }
k0s() { :; }
ip() { :; }
ps() { :; }
dump_logs() { :; }
dump_api_group() { :; }
dump_scheduling_failure() { :; }
issue_tokens() { echo tokens >>"$CALLS"; }
e2e_cleanup() { echo cleanup >>"$CALLS"; }
wait_condition() { echo "wait $3 $4" >&2; }
"""
FIXTURE_FILES = {
    "tenancy": "tenancy_users() { note; }\ntenancy_tenant() { note; }\ntenancy_projects() { note; }\n"
               'note() { echo "${FUNCNAME[1]}" >>"$CALLS"; }\n',
    "images": "images_cluster_image() { note; }\n",
    "compute": "compute_prepare() { note; }\ncompute_vm() { note; }\n",
}


class RunnerTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / "hack/e2e/tenant").mkdir(parents=True)
        (self.root / "hack/e2e/shards").mkdir()
        shutil.copy(ROOT / "hack/e2e-tenant.sh", self.root / "hack")
        for name in ("fixtures.sh", "tenant/restore.sh"):
            shutil.copy(E2E / name, self.root / "hack/e2e" / name)
        (self.root / "hack/e2e/lib.sh").write_text((E2E / "lib.sh").read_text() + FAKE_LIB)
        (self.root / "hack/e2e/flaky.txt").write_text("# none\n")
        for name, text in FIXTURE_FILES.items():
            (self.root / f"hack/e2e/tenant/{name}.sh").write_text(text)
        (self.root / "hack/e2e/tenant/node-images.sh").write_text(
            "node_images_import() { :; }\nnode_images_serve() { :; }\n")
        for name in shard_order():
            self.shard(name)
        (self.root / "password").write_text("x\n")

    def shard(self, name, steps="", body="", fixture="none"):
        (self.root / f"hack/e2e/shards/{name}.sh").write_text(
            f"shard_fixture={fixture}\nshard_sources=({name if steps else ''})\nshard_steps=({steps})\n"
            f"shard_dump() {{ echo shard_dump:{name} >>\"$CALLS\"; }}\n")
        if steps:
            default = "".join(f'{step}() {{ echo {step} >>"$CALLS"; }}\n' for step in steps.split())
            (self.root / f"hack/e2e/tenant/{name}.sh").write_text(default + body)

    def run_suite(self, code=0, **env):
        calls = self.root / "calls"
        calls.unlink(missing_ok=True)
        clean = {key: value for key, value in os.environ.items() if not key.startswith("E2E_")}
        result = subprocess.run(
            ["bash", "hack/e2e-tenant.sh"], cwd=self.root, capture_output=True, text=True, timeout=60,
            env={**clean, "ADMIN_PASSWORD_FILE": str(self.root / "password"), "E2E_TEST": "/bin/bash",
                 "CRANE": "/bin/bash", "CALLS": str(calls), "CLUSTER_UID": "uid-1",
                 "E2E_DATA_DIR": str(self.root / "data"), **env})
        if code is not None:
            self.assertEqual(result.returncode, code, result.stdout + result.stderr)
        self.calls = calls.read_text().split() if calls.exists() else []
        return result

    def result(self, name):
        value = json.loads((self.root / f"dist/e2e-result/{name}.json").read_text())
        for step in value["steps"]:
            self.assertIsInstance(step.pop("seconds"), int)
        return value

    def test_a_shard_that_passes(self):
        self.shard("network", "one two")
        self.run_suite(E2E_SHARD="network")
        self.assertEqual(self.calls, ["one", "two"])
        self.assertEqual(self.result("network"), {"shard": "network", "ok": True, "failedStep": "", "steps": [
            {"name": "one", "retried": False}, {"name": "two", "retried": False}]})

    def test_a_step_that_fails_stops_the_shard_and_is_not_retried(self):
        self.shard("network", "one two three", 'two() { echo two >>"$CALLS"; false; echo after >>"$CALLS"; }\n')
        result = self.run_suite(code=1, E2E_SHARD="network")
        self.assertEqual(self.calls, ["one", "two", "shard_dump:network"])
        self.assertNotIn("FLAKY-RETRY", result.stdout)
        self.assertEqual(self.result("network"), {"shard": "network", "ok": False, "failedStep": "two", "steps": [
            {"name": "one", "retried": False}, {"name": "two", "retried": False}]})

    FLAKY = ('two() { echo two >>"$CALLS"; if [ ! -e "$CALLS.seen" ] || [ -n "${ALWAYS:-}" ]; then\n'
             '  : >"$CALLS.seen"; false; echo after >>"$CALLS"; fi; }\n')

    def test_a_listed_step_is_retried_once(self):
        self.shard("network", "one two", self.FLAKY)
        (self.root / "hack/e2e/flaky.txt").write_text("two 1 2\n")
        result = self.run_suite(E2E_SHARD="network")
        self.assertEqual(self.calls, ["one", "two", "two"])
        self.assertIn("FLAKY-RETRY two", result.stdout)
        self.assertEqual(self.result("network")["steps"][1], {"name": "two", "retried": True})

    def test_a_listed_step_that_fails_twice_fails_the_shard(self):
        self.shard("network", "two", self.FLAKY)
        (self.root / "hack/e2e/flaky.txt").write_text("two 1 2\n")
        self.run_suite(code=1, E2E_SHARD="network", ALWAYS="1")
        self.assertEqual(self.calls, ["two", "two", "shard_dump:network"])
        self.assertEqual(self.result("network")["failedStep"], "two")

    def test_a_step_with_one_run_in_the_list_is_not_retried(self):
        self.shard("network", "two", self.FLAKY)
        (self.root / "hack/e2e/flaky.txt").write_text("two 1\n")
        self.run_suite(code=1, E2E_SHARD="network")

    def test_the_fixture_is_built_once_for_a_cluster(self):
        self.shard("network", "one", fixture="vm")
        fixture = ["tenancy_users", "tenancy_tenant", "tenancy_projects", "images_cluster_image",
                   "compute_prepare", "compute_vm"]
        self.run_suite(E2E_SHARD="network")
        self.assertEqual(self.calls, fixture + ["one"])
        self.assertEqual([step["name"] for step in self.result("network")["steps"]], fixture + ["one"])
        self.run_suite(E2E_SHARD="network")
        self.assertEqual(self.calls, ["tokens", "one"])
        self.run_suite(E2E_SHARD="network", E2E_ONLY="one")
        self.assertEqual(self.calls, ["tokens", "one"])
        self.run_suite(E2E_SHARD="network", CLUSTER_UID="uid-2")
        self.assertEqual(self.calls, fixture + ["one"])

    def test_a_cluster_keeps_its_underlay_after_one_shard(self):
        self.shard("network", "one")
        self.run_suite(E2E_SHARD="network")
        self.assertNotIn("cleanup", self.calls)
        self.run_suite()
        self.assertEqual(self.calls, ["one", "cleanup"])

    def test_all_shards_run_in_the_table_order_and_the_cascade_runs_last(self):
        self.shard("core", "early cascade_project cascade_tenant", fixture="tenancy")
        self.shard("network", "boot", fixture="vm")
        self.shard("storage", "restart", fixture="vm")
        self.run_suite()
        self.assertEqual(self.calls, [
            "tenancy_users", "tenancy_tenant", "tenancy_projects", "early",
            "images_cluster_image", "compute_prepare", "compute_vm", "boot", "restart",
            "cascade_project", "cascade_tenant", "cleanup"])
        self.assertEqual([self.result(name)["ok"] for name in ("core", "network", "storage")], [True] * 3)
        self.assertFalse((self.root / "dist/e2e-result/database.json").exists())
        self.run_suite(E2E_SHARD="network")
        self.assertEqual(self.calls[0], "tenancy_users", "the cascade removed the fixture")

    def test_a_shard_is_ok_only_after_its_last_step(self):
        self.shard("core", "early cascade_tenant")
        self.shard("network", "boot", 'boot() { false; }\n')
        self.run_suite(code=1)
        self.assertEqual(self.result("core"), {"shard": "core", "ok": False, "failedStep": "", "steps": [
            {"name": "early", "retried": False}]})
        self.assertEqual(self.result("network")["failedStep"], "boot")

    def test_a_run_that_fails_before_its_first_step_leaves_no_old_result(self):
        self.shard("network", "one")
        self.run_suite(E2E_SHARD="network")
        lib = self.root / "hack/e2e/lib.sh"
        lib.write_text(lib.read_text() + "issue_tokens() { return 1; }\n")
        self.shard("network", "one", fixture="tenancy")
        (self.root / "data").mkdir(exist_ok=True)
        (self.root / "data/fixture-tenancy").write_text("uid-1\n")
        self.run_suite(code=1, E2E_SHARD="network")
        self.assertEqual(self.calls, [])
        self.assertEqual(self.result("network"), {"shard": "network", "ok": False, "failedStep": "", "steps": []})
        (self.root / "password").unlink()
        self.run_suite(code=1, E2E_SHARD="network")
        self.assertFalse((self.root / "dist/e2e-result/network.json").exists())

    def test_from_runs_the_rest_of_a_shard(self):
        self.shard("network", "one two three")
        self.run_suite(E2E_SHARD="network", E2E_FROM="two")
        self.assertEqual(self.calls, ["two", "three"])

    def test_a_shard_is_not_ok_after_a_part_of_its_steps(self):
        self.shard("network", "one two")
        for part in ({"E2E_ONLY": "one"}, {"E2E_FROM": "two"}):
            with self.subTest(part=part):
                self.run_suite(E2E_SHARD="network", **part)
                result = self.result("network")
                self.assertEqual((result["ok"], result["failedStep"], len(result["steps"])), (False, "", 1))
        self.run_suite(E2E_SHARD="network", E2E_FROM="one")
        self.assertTrue(self.result("network")["ok"])

    def test_from_a_fixture_step_runs_the_whole_shard(self):
        self.shard("network", "one two", fixture="vm")
        fixture = ["tenancy_users", "tenancy_tenant", "tenancy_projects", "images_cluster_image",
                   "compute_prepare", "compute_vm"]
        self.run_suite(E2E_SHARD="network", E2E_FROM="compute_vm")
        self.assertEqual(self.calls, fixture + ["one", "two"])
        self.assertTrue(self.result("network")["ok"])
        result = self.run_suite(code=1, E2E_SHARD="network", E2E_ONLY="compute_vm")
        self.assertIn("without E2E_FROM and E2E_ONLY", result.stderr)
        self.assertEqual(self.calls, [])
        self.shard("core", "three", fixture="tenancy")
        self.run_suite(code=1, E2E_SHARD="core", E2E_FROM="compute_vm")
        self.assertEqual(self.calls, [])

    def test_a_shard_without_steps_is_not_run(self):
        result = self.run_suite(E2E_SHARD="database")
        self.assertEqual(self.calls, [])
        self.assertIn("no steps", result.stdout)

    def test_an_unknown_shard_or_step_fails(self):
        self.shard("network", "one")
        self.assertIn("unknown shard", self.run_suite(code=1, E2E_SHARD="nope").stderr)
        self.run_suite(code=1, E2E_ONLY="nope")
        self.assertEqual(self.calls, [])

    def test_local_ci_runs_each_shard_of_the_list(self):
        script = r"""
eval "$(sed -n '/^run_e2e_tenant() {$/,/^}$/p' hack/local-ci.sh)"
build_offline_release() { :; }
vm_up() { :; }
vm_down() { :; }
emulation_flag() { echo false; }
rm() { :; }
go() { :; }
in_vm() { case "$2" in hack/e2e-tenant.sh) printf '%s\n' $1 | grep -E '^E2E_(SHARD|SPIKES)=' ;; esac; }
arch=amd64 port=5001
run_e2e_tenant
"""
        with tempfile.TemporaryDirectory() as directory:
            stubs = Path(directory, "hack")
            stubs.mkdir()
            for name in ("e2e-release-config.sh", "e2e-tenant-images.sh"):
                (stubs / name).write_text("#!/bin/sh\n")
                (stubs / name).chmod(0o755)
            for shards, spikes, want in (
                    ("", "", ["E2E_SHARD=", "E2E_SPIKES="]),
                    ("network,registry", "1",
                     ["E2E_SHARD=network", "E2E_SPIKES=1", "E2E_SHARD=registry", "E2E_SPIKES=1"])):
                with self.subTest(shards=shards):
                    result = subprocess.run(
                        ["bash", "-euo", "pipefail", "-c",
                         script.replace("hack/local-ci.sh", str(ROOT / "hack/local-ci.sh"))],
                        cwd=directory, capture_output=True, text=True, timeout=30,
                        env={**os.environ, "E2E_SHARD": shards, "E2E_SPIKES": spikes})
                    self.assertEqual(result.stdout.split(), want, result.stderr)


if __name__ == "__main__":
    unittest.main()
