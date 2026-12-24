import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

TRAIN = Path(__file__).resolve().parent / "train.py"

# The fake build server: it gets a copy of the tree without .git, as hack/slot.sh makes one.
REMOTE = """#!/usr/bin/env python3
import os, shutil, subprocess, sys, tempfile
top = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True).strip()
with tempfile.TemporaryDirectory() as server:
    shutil.copytree(top, server, dirs_exist_ok=True, ignore=shutil.ignore_patterns(".git"))
    sys.exit(subprocess.run(sys.argv[1:], cwd=server).returncode)
"""

# go, gofmt and make of the fake build server. A file broken/<name> makes one of them fail.
TOOL = """#!/bin/sh
name=$(basename "$0")
[ "$name" = go ] && name=$1
echo "$name $*" >> "$FAKE_ROOT/tools"
if [ -f "broken/$name" ]; then cat "broken/$name"; [ "$name" = gofmt ] || exit 1; fi
"""

REGEN = """#!/bin/sh
set -e
mkdir -p manifests/00-crds
cat api/*.kind > manifests/00-crds/all.yaml 2>/dev/null || true
for pin in hack/*.py; do if [ -s "$pin" ]; then echo "# pinned" >> "$pin"; fi; done
"""


# gh with the runs of a ci.yml that fails a job when the tree of the run has a file break-<job>.
GH = """#!/usr/bin/env python3
import json, os, subprocess, sys
from pathlib import Path

root = Path(os.environ["FAKE_ROOT"])
args = sys.argv[1:]

def load(name, default):
    path = root / name
    return json.loads(path.read_text()) if path.exists() else default

def store(name, value):
    (root / name).write_text(json.dumps(value))

def option(flag):
    return args[args.index(flag) + 1]

def git(*command):
    return subprocess.check_output(["git", "--git-dir", str(root / "origin.git"), *command], text=True).strip()

table = load("table.json", {})
runs = load("runs.json", [])

def find():
    return next(run for run in runs if str(run["databaseId"]) == args[2])

if args[:2] == ["run", "list"]:
    print(json.dumps([{"databaseId": r["databaseId"], "headSha": r["headSha"],
                       "status": "in_progress" if r["open"] else "completed"}
                      for r in runs if r["branch"] == option("--branch")]))
elif args[:2] == ["workflow", "run"]:
    if table.get("refuse_dispatch"):
        sys.exit("502")
    branch = option("--ref")
    sha = git("rev-parse", branch)
    files = git("ls-tree", "-r", "--name-only", sha).splitlines()
    named = option("-f").removeprefix("shards=").split(",") if "-f" in args else []

    def outcome(job):
        if table.get("flake", {}).get(job, 0):
            table["flake"][job] -= 1
            return "failure"
        return "failure" if f"break-{job}" in files else "success"

    def shard_outcome(shard):
        # The step at which the shard fails: None when it passes, empty without a result file.
        if table.get("infra", {}).get(branch, 0):
            table["infra"][branch] -= 1
            return ""
        if outcome(shard) != "success":
            return f"{shard}_step"
        # A file fails-<shard>-<step> breaks a later step of the shard.
        later = [name.removeprefix(f"fails-{shard}-") for name in files if name.startswith(f"fails-{shard}-")]
        return later[0] if later else None

    jobs = {name: outcome(name) for name in (["plan", "ui"] if named else ["plan", "ui", "fast-checks"])}
    jobs["source-tree"] = "skipped"
    if named:
        jobs["fast-checks"] = "skipped"
    shards = named or table.get("shards", ["core", "network", "registry"])
    results = {}
    # As in ci.yml, several shards can share one job.
    for group in [[shard] for shard in shards] if named else table.get("groups", [[shard] for shard in shards]):
        job = f"e2e-tenant ({', '.join(group)})"
        if jobs["ui"] != "success":
            jobs[job] = "skipped"
        elif named and table.get("cancel_searches"):
            jobs[job] = "cancelled"
        else:
            steps = {shard: shard_outcome(shard) for shard in group}
            results.update({shard: step for shard, step in steps.items() if step != ""})
            jobs[job] = "success" if set(steps.values()) == {None} else "failure"
    jobs["test"] = "success" if set(jobs.values()) <= {"success", "skipped"} else "failure"
    runs.append({"databaseId": len(runs) + 1, "branch": branch, "headSha": sha, "shards": named,
                 "jobs": jobs, "results": results, "views": 0, "open": True})
    table["most_open"] = max(table.get("most_open", 0), sum(r["open"] for r in runs))
    store("table.json", table)
    store("runs.json", runs)
    if table.get("die_at_dispatch"):
        os.kill(os.getppid(), 9)
elif args[:2] == ["run", "view"] and "--log-failed" in args:
    print("fast-checks\\tstep\\t2026-01-01T00:00:00Z FAIL\\tgithub.com/cloudyfolks-io/bedrock/internal/dns: this is the log")
elif args[:2] == ["run", "view"]:
    if "down" in table and int(args[2]) > table["down"]:
        sys.exit("gh is down")
    if table.get("outages", 0):
        table["outages"] -= 1
        store("table.json", table)
        sys.exit("net/http: TLS handshake timeout")
    run = find()
    run["views"] += 1
    done = run["views"] > 1
    run["open"] = run["open"] and not done
    store("runs.json", runs)
    conclusion = "success" if run["jobs"]["test"] == "success" else "failure"
    print(json.dumps({"status": "completed" if done else "in_progress", "conclusion": conclusion if done else "",
                      "headSha": run["headSha"], "url": f"https://example.invalid/runs/{run['databaseId']}",
                      "jobs": [{"name": name, "conclusion": result, "databaseId": index}
                               for index, (name, result) in enumerate(run["jobs"].items())]}))
elif args[:2] == ["run", "download"]:
    shard = option("-n").removeprefix("e2e-result-")
    results = find()["results"]
    if shard not in results:
        sys.exit("no artifact")
    Path(option("-D"), f"{shard}.json").write_text(json.dumps(
        {"shard": shard, "ok": results[shard] is None, "failedStep": results[shard] or "", "steps": []}))
elif args[:2] == ["pr", "list"]:
    pulls = load("pulls.json", [])
    if "--head" in args:
        pulls = [pull for pull in pulls if pull["headRefName"] == option("--head")]
    print(json.dumps([{**pull, "headRefOid": git("rev-parse", pull["headRefName"])}
                      for pull in pulls if pull["state"] == "open"]))
elif args[:2] == ["pr", "create"]:
    pulls = load("pulls.json", [])
    number = len(pulls) + 1
    pulls.append({"number": number, "state": "open", "headRefName": option("--head"), "title": option("--title"),
                  "url": f"https://example.invalid/pull/{number}"})
    store("pulls.json", pulls)
    print(pulls[-1]["url"])
elif args[:2] == ["pr", "merge"]:
    pulls = load("pulls.json", [])
    pull = next(pull for pull in pulls if str(pull["number"]) == args[2])
    head = git("rev-parse", pull["headRefName"])
    if head != option("--match-head-commit"):
        sys.exit("the head moved")
    merge = git("commit-tree", f"{head}^{{tree}}", "-p", "main", "-p", head, "-m", option("--subject"))
    git("update-ref", "refs/heads/main", merge)
    pull["state"] = "merged"
    store("pulls.json", pulls)
elif args[:2] == ["run", "cancel"]:
    find()["open"] = False
    store("runs.json", runs)
else:
    sys.exit(f"fake gh: {args}")
"""

class TrainCase(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        tools = self.root / "tools-bin"
        tools.mkdir()
        for name, text in (("go", TOOL), ("gofmt", TOOL), ("make", TOOL), ("remote", REMOTE), ("gh", GH)):
            (tools / name).write_text(text)
            (tools / name).chmod(0o755)
        self.env = dict(
            os.environ, PATH=f"{tools}:{os.environ['PATH']}", FAKE_ROOT=str(self.root),
            TRAIN_REMOTE=str(tools / "remote"), TRAIN_POLL="0",
            GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1",
            GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.invalid",
            GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.invalid",
        )
        self.origin = self.root / "origin.git"
        self.work = self.root / "work"
        self.git("init", "-q", "--bare", "-b", "main", str(self.origin), cwd=self.root)
        self.git("clone", "-q", str(self.origin), str(self.work), cwd=self.root)
        self.git("checkout", "-q", "-B", "main")
        self.write({
            "hack/regen.sh": REGEN,
            "go.mod": "module github.com/cloudyfolks-io/bedrock\n",
            ".gitattributes": "manifests/00-crds/* merge=regen\n",
            "manifests/00-crds/all.yaml": "",
            "internal/operator/o.go": "package operator\n",
            "shared.txt": "base\n",
            "hack/pins.py": "PIN = 1\n",
        })
        (self.work / "hack/regen.sh").chmod(0o755)
        self.commit("base")
        self.git("push", "-q", "origin", "main")

    def git(self, *args, cwd=None):
        return subprocess.run(["git", *args], cwd=cwd or self.work, env=self.env, check=True,
                              capture_output=True, text=True).stdout.strip()

    def write(self, files):
        for name, text in files.items():
            path = self.work / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def commit(self, message):
        self.git("add", "-A")
        self.git("commit", "-q", "-m", message)

    def branch(self, name, files, base="main"):
        self.git("checkout", "-q", "-b", name, base)
        self.write(files)
        self.commit(name)
        self.git("checkout", "-q", "main")

    def train(self, *args, code=0):
        result = subprocess.run([sys.executable, str(TRAIN), *args], cwd=self.work, env=self.env,
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, code, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def state(self, ident="t1"):
        return json.loads((self.work / ".git/train" / f"{ident}.json").read_text())

    def table(self, **values):
        (self.root / "table.json").write_text(json.dumps(values))

    def runs(self):
        return json.loads((self.root / "runs.json").read_text())

    def show(self, spec):
        return self.git("show", spec)


class BuildTest(TrainCase):
    def test_merges_in_order_and_commits_regenerated_files(self):
        self.branch("a", {"api/a.kind": "A\n", "manifests/00-crds/all.yaml": "A\n"})
        self.branch("b", {"api/b.kind": "B\n", "manifests/00-crds/all.yaml": "B\n"})

        self.train("build", "t1", "a", "b")

        self.assertEqual(self.show("integration/t1:manifests/00-crds/all.yaml"), "A\nB")
        self.assertIn("# pinned", self.show("integration/t1:hack/pins.py"))
        self.assertEqual(self.git("log", "--first-parent", "--format=%s", "main..integration/t1").splitlines(),
                         ["chore(train): regenerate", "chore(train): merge b", "chore(train): merge a"])
        self.assertTrue(self.state()["preflight"])
        self.assertEqual(self.git("symbolic-ref", "--short", "HEAD"), "main")
        self.assertEqual(len(self.git("worktree", "list").splitlines()), 1)

    def test_a_conflict_and_what_is_stacked_on_it_are_left_out(self):
        self.branch("a", {"shared.txt": "a\n"})
        self.branch("b", {"shared.txt": "b\n"})
        self.branch("on-b", {"on-b.txt": "x\n"}, base="b")
        self.branch("c", {"c.txt": "c\n"})

        out = self.train("build", "t1", "a", "b", "on-b", "c")

        self.assertEqual([m["name"] for m in self.state()["members"]], ["a", "c"])
        self.assertIn("left out b: conflict in shared.txt", out)
        self.assertIn("left out on-b: stacked on b", out)

    def test_the_base_of_a_stacked_branch_is_merged_first(self):
        self.branch("low", {"low.txt": "1\n"})
        self.branch("high", {"high.txt": "2\n"}, base="low")

        self.train("build", "t1", "high", "low")

        self.assertEqual([m["name"] for m in self.state()["members"]], ["low", "high"])
        self.assertEqual(self.git("log", "--first-parent", "--format=%s", "main..integration/t1").splitlines(),
                         ["chore(train): regenerate", "chore(train): merge high", "chore(train): merge low"])

    def test_the_merge_drivers_of_the_tree_solve_conflicts(self):
        # Each fake driver keeps our side, as the real ones do when they can solve the conflict.
        self.write({".gitattributes": "a.po merge=po\nb.md merge=union\nc.py merge=pins\n",
                    "hack/po_merge.py": "", "hack/doc_merge.py": "", "hack/regen_pins.py": "",
                    "a.po": "0\n", "b.md": "0\n", "c.py": "0\n"})
        self.commit("drivers")
        self.git("push", "-q", "origin", "main")
        for name in ("a", "b"):
            self.branch(name, {"a.po": f"{name}\n", "b.md": f"{name}\n", "c.py": f"{name}\n"})

        self.train("build", "t1", "a", "b")

        self.assertEqual([m["name"] for m in self.state()["members"]], ["a", "b"])

    def test_preflight_tests_the_changed_packages_and_the_guards(self):
        self.branch("a", {"internal/dns/d.go": "package dns\n", "internal/dns/testdata/x.yaml": "x\n"})

        self.train("build", "t1", "a")

        self.assertIn("test -p 2 ./internal/dns ./internal/operator -count=1", (self.root / "tools").read_text())
        self.assertNotIn("ui-test", (self.root / "tools").read_text())

    def test_preflight_runs_the_panel_tests_when_the_panel_changed(self):
        self.branch("a", {"ui/apps/panel/x.ts": "1\n"})

        self.train("build", "t1", "a")

        self.assertIn("make ui-test", (self.root / "tools").read_text())

    def test_a_preflight_failure_names_the_branch_and_stops_the_run(self):
        self.branch("a", {"internal/dns/d.go": "package dns\n"})
        self.branch("b", {"internal/lb/l.go": "package lb\n", "broken/vet": "internal/lb/l.go:1:1: wrong\n"})

        out = self.train("build", "t1", "a", "b", code=1)

        self.assertIn("preflight vet failed", out)
        self.assertIn("b (internal/lb/l.go)", out)
        self.assertNotIn("a (internal", out)
        self.assertFalse(self.state()["preflight"])
        self.assertIn("preflight", self.train("run", "t1", code=1))

    def test_unformatted_files_fail_the_preflight(self):
        self.branch("a", {"internal/dns/d.go": "package dns\n", "broken/gofmt": "internal/dns/d.go\n"})

        self.assertIn("preflight gofmt failed", self.train("build", "t1", "a", code=1))

    def test_a_branch_on_origin_that_this_train_does_not_know_is_kept(self):
        self.branch("a", {"a.txt": "1\n"})
        self.git("push", "-q", "origin", "main:refs/heads/integration/t1")

        self.assertIn("integration/t1", self.train("build", "t1", "a", code=1))


class RunTest(TrainCase):
    def train_of(self, count, bad={}):
        """Branches b1 to b<count>. bad maps a branch number to the jobs that it breaks."""
        names = [f"b{number}" for number in range(1, count + 1)]
        for number, name in enumerate(names, 1):
            self.branch(name, {f"api/{name}.kind": f"{name}\n", **{f"break-{job}": "x\n" for job in bad.get(number, ())}})
        self.train("build", "t1", *names)

    def test_a_green_run_of_all_jobs(self):
        self.train_of(2)

        out = self.train("run", "t1")

        self.assertIn("green", out)
        self.assertEqual([(run["branch"], run["shards"], run["headSha"]) for run in self.runs()],
                         [("integration/t1", [], self.state()["head"])])

    def test_one_bad_branch_is_found_in_two_rounds(self):
        self.train_of(20, {13: ["network"]})

        out = self.train("run", "t1", code=1)

        self.assertIn("shard network fails at network_step: b13 breaks it", out)
        self.assertIn("integration/t1-p13", self.git("ls-remote", "--heads", "origin"))
        searches = self.runs()[1:]
        self.assertLessEqual(len(searches), 8)
        self.assertEqual({tuple(run["shards"]) for run in searches}, {("network",)})
        self.assertLessEqual(json.loads((self.root / "table.json").read_text())["most_open"], 4)
        self.assertEqual(self.git("--git-dir", str(self.origin), "show", "integration/t1-p5:manifests/00-crds/all.yaml"),
                         "\n".join(sorted(f"b{number}" for number in range(1, 6))))

    def test_two_shards_are_searched_together(self):
        self.train_of(9, {2: ["network"], 8: ["registry"]})

        out = self.train("run", "t1", code=1)

        self.assertIn("shard network fails at network_step: b2 breaks it", out)
        self.assertIn("shard registry fails at registry_step: b8 breaks it", out)
        self.assertEqual(self.runs()[1]["shards"], ["network", "registry"])
        self.assertLessEqual(json.loads((self.root / "table.json").read_text())["most_open"], 4)

    def test_the_first_branch_is_blamed_only_after_main_passed(self):
        self.train_of(3, {1: ["network"]})

        out = self.train("run", "t1", code=1)

        self.assertIn("b1 breaks it", out)
        self.assertIn("integration/t1-p0", [run["branch"] for run in self.runs()])

    def test_a_shard_that_main_fails_is_not_blamed_on_a_branch(self):
        self.write({"break-network": "x\n"})
        self.commit("broken main")
        self.git("push", "-q", "origin", "main")
        self.train_of(3)

        out = self.train("run", "t1", code=1)

        self.assertIn("shard network fails at network_step on origin/main without any branch", out)

    def test_a_flake_is_told_from_a_break(self):
        self.train_of(4)
        self.table(flake={"network": 1})

        out = self.train("run", "t1", code=1)

        self.assertIn("shard network is flaky", out)
        self.assertNotIn("breaks it", out)
        self.assertEqual(len(self.runs()), 5)

    def test_a_shard_that_passes_alone_after_a_shared_job_is_not_called_flaky(self):
        self.table(groups=[["core", "network"], ["registry"]], flake={"network": 1})
        self.train_of(2)

        out = self.train("run", "t1", code=1)

        self.assertNotIn("shard network is flaky", out)
        self.assertIn("shard network failed at network_step on one machine with core and passed alone", out)

    def test_a_short_outage_of_github_does_not_end_the_run(self):
        self.train_of(1)
        self.table(outages=5)

        self.assertIn("green", self.train("run", "t1"))

    def test_a_search_run_without_a_verdict_is_tried_twice(self):
        self.train_of(2, {2: ["network"]})
        self.table(cancel_searches=True)

        out = self.train("run", "t1", code=1)

        self.assertIn("shard network: no verdict", out)
        self.assertNotIn("breaks it", out)

    def test_only_the_failed_shard_of_a_shared_job_is_searched(self):
        self.table(groups=[["core", "network"], ["registry"]])
        self.train_of(2, {2: ["network"]})

        out = self.train("run", "t1", code=1)

        self.assertIn("b2 breaks it", out)
        self.assertNotIn("shard core", out)
        self.assertEqual({tuple(run["shards"]) for run in self.runs()[1:]}, {("network",)})

    def test_a_shard_that_a_prefix_does_not_have_yet_is_not_run_there(self):
        self.branch("a", {"a.txt": "x\n"})
        self.branch("b", {"hack/e2e/shards/network.sh": "shard_steps=(one)\n", "break-network": "x\n"})
        self.train("build", "t1", "a", "b")

        out = self.train("run", "t1", code=1)

        self.assertIn("with fewer it cannot run: b adds it", out)
        self.assertEqual({run["branch"] for run in self.runs()}, {"integration/t1"})

    def test_a_branch_below_the_one_that_adds_the_shard_is_not_cleared(self):
        self.write({"hack/e2e/shards/network.sh": "shard_steps=()\n"})
        self.commit("empty shard")
        self.git("push", "-q", "origin", "main")
        self.branch("a", {"break-network": "x\n"})
        self.branch("b", {"hack/e2e/shards/network.sh": "shard_steps=(one)\n"})
        self.branch("c", {"c.txt": "x\n"})
        self.train("build", "t1", "a", "b", "c")

        out = self.train("run", "t1", code=1)

        self.assertIn("the cause is in one of: a b\n", out)
        self.assertNotIn("breaks it", out)
        self.assertNotIn("it passes with", out)
        self.assertNotIn("train.py drop", out)

    def test_a_branch_below_the_one_that_adds_the_failed_step_is_not_cleared(self):
        self.write({"hack/e2e/shards/network.sh": "shard_steps=(one)\n"})
        self.commit("shard")
        self.git("push", "-q", "origin", "main")
        self.branch("a", {"break-network": "x\n"})
        self.branch("b", {"hack/e2e/shards/network.sh": "shard_steps=(one\n  network_step)\n"})
        self.train("build", "t1", "a", "b")

        out = self.train("run", "t1", code=1)

        self.assertIn("the cause is in one of: a b\n", out)
        self.assertEqual({run["branch"] for run in self.runs()}, {"integration/t1"})

    def test_a_failure_before_the_steps_of_a_prefix_blames_nobody(self):
        self.train_of(8, {7: ["network"]})
        self.table(infra={"integration/t1-p2": 1})

        out = self.train("run", "t1", code=1)

        self.assertIn("b7 breaks it", out)
        self.assertNotIn("b2 breaks it", out)
        self.assertIn("this rests on one run of the first 7 branches", out)

    def test_a_prefix_that_fails_at_another_step_twice_has_no_verdict(self):
        self.branch("a", {"fails-network-other_step": "x\n"})
        self.branch("b", {"break-network": "x\n"})
        self.train("build", "t1", "a", "b")

        out = self.train("run", "t1", code=1)

        self.assertIn("no verdict at point 1 after two runs (it failed, but at other_step)", out)
        self.assertNotIn("breaks it", out)

    def test_a_run_of_named_shards_is_not_the_run_of_all_jobs(self):
        self.train_of(1)
        self.table(refuse_dispatch=True)
        self.train("run", "t1", code=1)
        self.table()
        subprocess.run(["gh", "workflow", "run", "ci.yml", "--ref", "integration/t1", "-f", "shards=core"],
                       env=self.env, check=True)

        self.assertIn("did not run fast-checks", self.train("run", "t1", code=1))
        self.assertIn("no run of all jobs", self.train("land", "t1", code=1))
        self.assertIn("green", self.train("run", "t1"))
        self.assertEqual([run["shards"] for run in self.runs()], [["core"], []])

    def test_drop_cancels_a_run_that_the_state_does_not_know(self):
        self.train_of(2)
        self.table(die_at_dispatch=True)
        self.train("run", "t1", code=-9)
        self.assertIsNone(self.state()["full"]["id"])
        self.assertTrue(self.runs()[0]["open"])
        self.table()

        self.train("drop", "t1", "b2")

        self.assertFalse(self.runs()[0]["open"])

    def test_suspects_of_a_shard_are_named_first(self):
        self.branch("a", {"a.txt": "x\n", "break-network": "x\n"})
        self.branch("b", {"internal/network/n.go": "package network\n"})
        self.train("build", "t1", "a", "b")

        out = self.train("run", "t1", code=1)

        self.assertIn("suspects of network: b\n", out)

    def test_a_failed_job_outside_the_shards_names_the_branch(self):
        self.branch("a", {"a.txt": "x\n"})
        self.branch("b", {"internal/dns/d.go": "package dns\n", "break-fast-checks": "x\n"})
        self.train("build", "t1", "a", "b")

        out = self.train("run", "t1", code=1)

        self.assertIn("job fast-checks failed", out)
        self.assertIn("this is the log", out)
        self.assertIn("b (internal/dns/d.go)", out)
        self.assertEqual(len(self.runs()), 1)

    def test_a_lost_session_goes_on_without_new_runs(self):
        self.train_of(3, {2: ["network"]})
        # gh stops to answer after the run of all jobs, while the search runs are in flight.
        self.table(down=1)
        self.train("run", "t1", code=1)
        in_flight = len(self.runs())
        self.assertGreater(in_flight, 1)
        self.table()

        out = self.train("run", "t1", code=1)

        self.assertIn("b2 breaks it", out)
        branches = [run["branch"] for run in self.runs()]
        self.assertEqual(sorted(branches), ["integration/t1", "integration/t1", "integration/t1-p1", "integration/t1-p2"])
        self.assertIn("b2 breaks it", self.train("run", "t1", code=1))
        self.assertEqual(len(self.runs()), len(branches))

    def test_no_run_when_main_has_moved(self):
        self.train_of(1)
        self.write({"other.txt": "x\n"})
        self.commit("other")
        self.git("push", "-q", "origin", "main")

        self.assertIn("build again", self.train("run", "t1", code=1))
        self.assertFalse((self.root / "runs.json").exists())


class LandTest(TrainCase):
    def heads(self):
        return [line.split("\t")[1] for line in self.git("ls-remote", "--heads", "origin").splitlines()]

    def test_land_merges_the_proven_tree_and_cleans_up(self):
        self.branch("a", {"a.txt": "a\n"})
        self.branch("b", {"b.txt": "b\n"})
        self.git("push", "-q", "origin", "a")
        (self.root / "pulls.json").write_text(json.dumps([
            {"number": 1, "state": "open", "headRefName": "a", "url": "https://example.invalid/pull/1"}]))
        self.train("build", "t1", "a", "b")
        self.train("run", "t1")
        head = self.state()["head"]

        out = self.train("land", "t1")

        self.git("fetch", "-q", "origin")
        self.assertEqual(self.git("rev-parse", "origin/main^{tree}"), self.git("rev-parse", f"{head}^{{tree}}"))
        self.assertEqual(self.heads(), ["refs/heads/a", "refs/heads/main"])
        self.assertEqual(self.git("branch", "--list", "integration/*"), "")
        self.assertIn("close: https://example.invalid/pull/1 (a)", out)
        self.assertEqual(json.loads((self.root / "pulls.json").read_text())[1]["title"], "chore(train): t1")

    def test_land_keeps_open_a_branch_that_got_a_commit_after_the_build(self):
        for name in ("a", "b"):
            self.branch(name, {f"{name}.txt": "x\n"})
            self.git("push", "-q", "origin", name)
        (self.root / "pulls.json").write_text(json.dumps([
            {"number": number, "state": "open", "headRefName": name, "url": f"https://example.invalid/pull/{number}"}
            for number, name in enumerate(("a", "b"), 1)]))
        self.train("build", "t1", "a", "b")
        self.train("run", "t1")
        self.git("checkout", "-q", "a")
        self.write({"late.txt": "x\n"})
        self.commit("late")
        self.git("push", "-q", "origin", "a")
        self.git("checkout", "-q", "main")

        out = self.train("land", "t1")

        self.assertIn("a has 1 commits that did not land: keep it open", out)
        self.assertNotIn("close: https://example.invalid/pull/1", out)
        self.assertIn("close: https://example.invalid/pull/2 (b)", out)

    def test_land_needs_every_job_of_the_run(self):
        self.branch("a", {"a.txt": "a\n"})
        self.train("build", "t1", "a")
        self.train("run", "t1")
        runs = self.runs()
        runs[0]["jobs"]["fast-checks"] = "skipped"
        (self.root / "runs.json").write_text(json.dumps(runs))

        self.assertIn("did not run fast-checks", self.train("land", "t1", code=1))
        self.assertFalse((self.root / "pulls.json").exists())

    def test_land_needs_a_green_run(self):
        self.branch("a", {"a.txt": "a\n", "break-network": "x\n"})
        self.train("build", "t1", "a")

        self.assertIn("no run of all jobs", self.train("land", "t1", code=1))
        self.train("run", "t1", code=1)
        self.assertIn("not green", self.train("land", "t1", code=1))
        self.assertFalse((self.root / "pulls.json").exists())

    def test_land_refuses_when_main_has_moved(self):
        self.branch("a", {"a.txt": "a\n"})
        self.train("build", "t1", "a")
        self.train("run", "t1")
        self.write({"other.txt": "x\n"})
        self.commit("other")
        self.git("push", "-q", "origin", "main")

        self.assertIn("origin/main has moved", self.train("land", "t1", code=1))
        self.assertFalse((self.root / "pulls.json").exists())

    def test_drop_builds_again_without_the_branch_and_what_is_stacked_on_it(self):
        self.branch("a", {"a.txt": "a\n"})
        self.branch("bad", {"break-network": "x\n"})
        self.branch("on-bad", {"on.txt": "x\n"}, base="bad")
        self.train("build", "t1", "a", "bad", "on-bad")
        self.train("run", "t1", code=1)
        self.assertIn("refs/heads/integration/t1-p1", self.heads())

        out = self.train("drop", "t1", "bad")

        self.assertIn("drop on-bad too: it is stacked on bad", out)
        self.assertEqual([m["name"] for m in self.state()["members"]], ["a"])
        self.assertEqual([h for h in self.heads() if "-p" in h], [])
        self.assertIn("green", self.train("run", "t1"))
        self.train("land", "t1")


if __name__ == "__main__":
    unittest.main()
