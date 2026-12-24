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
"""


class TrainCase(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        tools = self.root / "tools-bin"
        tools.mkdir()
        for name, text in (("go", TOOL), ("gofmt", TOOL), ("make", TOOL), ("remote", REMOTE)):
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

    def show(self, spec):
        return self.git("show", spec)


class BuildTest(TrainCase):
    def test_merges_in_order_and_commits_regenerated_files(self):
        self.branch("a", {"api/a.kind": "A\n", "manifests/00-crds/all.yaml": "A\n"})
        self.branch("b", {"api/b.kind": "B\n", "manifests/00-crds/all.yaml": "B\n"})

        self.train("build", "t1", "a", "b")

        self.assertEqual(self.show("integration/t1:manifests/00-crds/all.yaml"), "A\nB")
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
                         ["chore(train): merge high", "chore(train): merge low"])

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

    def test_unformatted_files_fail_the_preflight(self):
        self.branch("a", {"internal/dns/d.go": "package dns\n", "broken/gofmt": "internal/dns/d.go\n"})

        self.assertIn("preflight gofmt failed", self.train("build", "t1", "a", code=1))

    def test_a_branch_on_origin_that_this_train_does_not_know_is_kept(self):
        self.branch("a", {"a.txt": "1\n"})
        self.git("push", "-q", "origin", "main:refs/heads/integration/t1")

        self.assertIn("integration/t1", self.train("build", "t1", "a", code=1))


if __name__ == "__main__":
    unittest.main()
