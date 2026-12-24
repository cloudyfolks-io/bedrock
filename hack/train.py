#!/usr/bin/env python3
"""Merge many branches, prove them with one CI run and land them. See docs/train.md."""
import argparse
import base64
import fcntl
import io
import json
import os
import re
import shlex
import subprocess
import sys
import tarfile
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path

HACK = Path(__file__).resolve().parent
MODULE = "github.com/cloudyfolks-io/bedrock"
GUARDS = ("internal/operator", "internal/cli", "internal/release")
# What hack/regen.sh writes, besides the deepcopy files and the pins in hack/*.py.
GENERATED = ("go.mod", "go.sum", "manifests/00-crds", "manifests/90-bedrock/operator-rbac.yaml")
GENERATED_GLOBS = (":(glob)api/**/zz_generated.deepcopy.go", ":(glob)hack/*.py")
# The merge drivers that .gitattributes names. git runs them at the top of the tree.
DRIVERS = {"regen": "true", "po": "python3 hack/po_merge.py %O %A %B",
           "union": "python3 hack/doc_merge.py %O %A %B", "pins": "python3 hack/regen_pins.py merge %O %A %B"}
FILES_BEGIN, FILES_END = "=== train-files-begin", "=== train-files-end"
WORKFLOW = "ci.yml"
# A job of the matrix runs one or several shards: "e2e-tenant (core, observe)".
SHARD_JOB = re.compile(r"e2e[\w-]* \(([\w-]+(?:, [\w-]+)*)\)")
FAILED = ("failure", "timed_out", "startup_failure")
# The GitHub Free plan runs 20 jobs at once. A search run has plan and ui side by side, then its shards.
MAX_SEARCH_RUNS, MAX_JOBS = 4, 20
# A read that fails does no harm: go on for some minutes when GitHub does not answer.
READ_TRIES = 10


class TrainError(Exception):
    pass


def say(text=""):
    print(text, flush=True)


def git(*args, cwd=None):
    result = subprocess.run(["git", *args], cwd=cwd, capture_output=True, text=True)
    if result.returncode:
        raise TrainError(f"git {' '.join(args)}: {result.stderr.strip() or result.stdout.strip()}")
    return result.stdout.strip()


def poll_seconds():
    return float(os.environ.get("TRAIN_POLL", "60"))


def gh(*args, tries=3):
    for attempt in range(tries):
        result = subprocess.run(["gh", *args], capture_output=True, text=True, errors="replace")
        if not result.returncode:
            return result.stdout
        if attempt < tries - 1:
            time.sleep(poll_seconds())
    raise TrainError(f"gh {' '.join(args)}: {result.stderr.strip()}")


def view(entry):
    return json.loads(gh("run", "view", str(entry["id"]), "--json", "status,conclusion,headSha,url,jobs",
                         tries=READ_TRIES))


def shard_jobs(run):
    return {shard: job for job in run["jobs"] if (match := SHARD_JOB.fullmatch(job["name"]))
            for shard in match.group(1).split(", ")}


def shard_result(entry, shard):
    """The result file of a shard, or None when the run has none."""
    with tempfile.TemporaryDirectory() as directory:
        try:
            gh("run", "download", str(entry["id"]), "-n", f"e2e-result-{shard}", "-D", directory, tries=1)
            return json.loads((Path(directory) / f"{shard}.json").read_text())
        except (TrainError, OSError, ValueError):
            return None


def verdict(entry, run, shard):
    """Whether the shard passed in this run. ok is None when the run did not answer that."""
    job = shard_jobs(run).get(shard, {})
    result = shard_result(entry, shard) or {}
    ok = result.get("ok")
    # Without a result file the job answers. A job of several shards fails when one of them does.
    if ok is None and job.get("conclusion") in (*FAILED, "success"):
        ok = job["conclusion"] == "success"
    return {"ok": ok, "failedStep": result.get("failedStep") or "", "url": run["url"]}


def neighbours(run, shard):
    """The other shards of the machine that ran this one."""
    jobs = shard_jobs(run)
    return [name for name, job in jobs.items() if name != shard and job["name"] == jobs[shard]["name"]]


def skipped_jobs(run):
    """The jobs that a run of all jobs has and this one left out. source-tree runs on pull requests only."""
    return [job["name"] for job in run["jobs"] if job["conclusion"] == "skipped" and job["name"] != "source-tree"]


def spread(low, high, count):
    """Up to count points between low and high that cut the range into equal parts."""
    if high - low - 1 <= count:
        return list(range(low + 1, high))
    return [low + round(index * (high - low) / (count + 1)) for index in range(1, count + 1)]


def is_ancestor(old, new):
    return subprocess.run(["git", "merge-base", "--is-ancestor", old, new]).returncode == 0


def resolve(name):
    for ref in (f"refs/heads/{name}", f"refs/remotes/origin/{name}"):
        if subprocess.run(["git", "rev-parse", "-q", "--verify", ref], capture_output=True).returncode == 0:
            return git("rev-parse", ref)
    raise TrainError(f"no branch {name}")


def remote_branches(pattern):
    lines = git("ls-remote", "--heads", "origin", pattern).splitlines()
    return {line.split("\t")[1].removeprefix("refs/heads/"): line.split("\t")[0] for line in lines}


class Train:
    def __init__(self, ident):
        if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", ident) or re.search(r"-p\d+$", ident):
            raise TrainError(f"bad train id {ident}")
        self.id = ident
        self.branch = f"integration/{ident}"
        self.directory = Path(git("rev-parse", "--path-format=absolute", "--git-common-dir")) / "train"
        self.directory.mkdir(exist_ok=True)
        self.path = self.directory / f"{ident}.json"
        self.state = json.loads(self.path.read_text()) if self.path.exists() else {}

    def save(self):
        temporary = self.path.with_suffix(".tmp")
        temporary.write_text(json.dumps(self.state, indent=1) + "\n")
        temporary.replace(self.path)

    def need(self):
        if not self.state.get("head"):
            raise TrainError(f"train {self.id} is not built")

    @contextmanager
    def tree(self, start):
        """A temporary worktree next to this one. The caller's checkout stays as it is."""
        top = Path(git("rev-parse", "--show-toplevel"))
        path = top.parent / f"train-{self.id}"
        if path.exists():
            git("worktree", "remove", "--force", str(path))
        git("worktree", "add", "-q", "--detach", str(path), start)
        try:
            yield path
        finally:
            git("worktree", "remove", "--force", str(path))

    def remote(self, script, tree):
        """Run a bash script on the build server, on a copy of the tree."""
        command = os.environ.get("TRAIN_REMOTE") or str(HACK / "slot.sh")
        argv = shlex.split(command)
        try:
            result = subprocess.run([*argv, "bash", "-c", script], cwd=tree, stdout=subprocess.PIPE,
                                    stderr=subprocess.STDOUT, text=True, errors="replace")
        except FileNotFoundError:
            raise TrainError(f"no command for the build server at {argv[0]}; set TRAIN_REMOTE")
        return result.returncode, result.stdout

    # build

    def members(self, names, base):
        """Resolve the branches. The base of a stacked branch comes before it."""
        found, left_out = {}, []
        for name in dict.fromkeys(names):
            sha = resolve(name)
            commits = set(git("rev-list", f"{base}..{sha}").split())
            if not commits:
                left_out.append({"name": name, "reason": "nothing to merge"})
                continue
            found[name] = {"name": name, "sha": sha, "commits": commits}
        for member in found.values():
            member["on"] = [other["name"] for other in found.values()
                            if other["sha"] != member["sha"] and is_ancestor(other["sha"], member["sha"])]
        ordered = []

        def add(member):
            if member not in ordered:
                for below in member["on"]:
                    add(found[below])
                ordered.append(member)

        for member in found.values():
            add(member)
        for index, member in enumerate(ordered):
            for other in ordered[:index]:
                shared = member["commits"] & other["commits"]
                if shared and other["name"] not in member["on"]:
                    say(f"note: {member['name']} and {other['name']} share {len(shared)} commits; "
                        "dropping one does not remove them from the other")
        return ordered, left_out

    def merge(self, tree, members):
        """Merge the members into the tree. Return the merged and the left out."""
        drivers = [part for name, command in DRIVERS.items() for part in ("-c", f"merge.{name}.driver={command}")]
        merged, left_out = [], []
        for member in members:
            below = [name for name in member["on"] if name in {item["name"] for item in left_out}]
            if below:
                left_out.append({"name": member["name"], "reason": f"stacked on {below[0]}"})
                continue
            result = subprocess.run(["git", *drivers, "merge", "-q", "--no-ff", "-m",
                                     f"chore(train): merge {member['name']}", member["sha"]],
                                    cwd=tree, capture_output=True, text=True)
            if result.returncode:
                files = git("diff", "--name-only", "--diff-filter=U", cwd=tree).split()
                if not files:
                    raise TrainError(f"merge of {member['name']}: {result.stderr.strip() or result.stdout.strip()}")
                git("merge", "--abort", cwd=tree)
                left_out.append({"name": member["name"], "reason": "conflict in " + " ".join(files)})
                continue
            merged.append(member)
        return merged, left_out

    def regenerate(self, tree):
        if not (tree / "hack/regen.sh").exists():
            raise TrainError("hack/regen.sh is missing in the merged tree")
        script = "\n".join((
            "set -eo pipefail",
            "hack/regen.sh",
            f"echo '{FILES_BEGIN}'",
            f"{{ for path in {' '.join(GENERATED)}; do if [ -e \"$path\" ]; then echo \"$path\"; fi; done",
            "  if [ -d api ]; then find api -name zz_generated.deepcopy.go; fi",
            "  find hack -maxdepth 1 -name '*.py'; } | COPYFILE_DISABLE=1 tar -czf - -T - | base64",
            f"echo '{FILES_END}'",
        ))
        code, output = self.remote(script, tree)
        if code or FILES_END not in output:
            raise TrainError(f"hack/regen.sh failed with {code}:\n{tail(output)}")
        packed = output.split(FILES_BEGIN + "\n", 1)[1].split(FILES_END)[0]
        with tarfile.open(fileobj=io.BytesIO(base64.b64decode(packed))) as archive:
            for entry in archive.getmembers():
                allowed = entry.name.startswith(("api/", "hack/")) or any(
                    entry.name == path or entry.name.startswith(path + "/") for path in GENERATED)
                if ".." in entry.name.split("/") or not allowed or not (entry.isfile() or entry.isdir()):
                    raise TrainError(f"unexpected file from the build server: {entry.name}")
                if entry.isfile():
                    target = tree / entry.name
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.write_bytes(archive.extractfile(entry).read())
        paths = [path for path in (*GENERATED, *GENERATED_GLOBS)
                 if git("ls-files", "--cached", "--others", "--", path, cwd=tree)]
        if paths:
            git("add", "-A", "--", *paths, cwd=tree)
        if git("diff", "--cached", "--name-only", cwd=tree):
            git("commit", "-q", "-m", "chore(train): regenerate", cwd=tree)
            say("regenerated: " + " ".join(git("diff", "--name-only", "HEAD~1", cwd=tree).split()))

    def abandon(self):
        """Cancel the runs of the last build and remove its prefix branches."""
        prefixes = self.prefix_branches()
        # By branch, not by the ids of the state: a lost session can leave a run that the state does not know.
        for branch in [self.branch, *prefixes] if self.state else ():
            for run in self.runs_of(branch):
                if run["status"] != "completed":
                    gh("run", "cancel", str(run["databaseId"]))
        if prefixes:
            git("push", "-q", "origin", "--delete", *prefixes)

    def prefix_branches(self):
        return [name for name in remote_branches(f"{self.branch}-p*")
                if re.fullmatch(rf"{re.escape(self.branch)}-p\d+", name)]

    def build(self, names):
        git("fetch", "-q", "--prune", "origin")
        if not self.state and self.branch in remote_branches(self.branch):
            raise TrainError(f"{self.branch} is on origin, but this train has no record of it: use another id")
        self.abandon()
        base = git("rev-parse", "origin/main")
        ordered, left_out = self.members(names, base)
        self.state = {"branches": list(dict.fromkeys(names)), "base": base, "head": None, "preflight": False}
        self.save()
        with self.tree(base) as tree:
            merged, conflicts = self.merge(tree, ordered)
            left_out += conflicts
            for item in left_out:
                say(f"left out {item['name']}: {item['reason']}")
            if not merged:
                raise TrainError("no branch is left to merge")
            self.regenerate(tree)
            head = git("rev-parse", "HEAD", cwd=tree)
            git("branch", "-f", self.branch, head)
            self.state.update(head=head, left_out=left_out, members=[
                {"name": m["name"], "sha": m["sha"], "on": m["on"], "files": own_files(m, merged, base)}
                for m in merged])
            self.save()
            say(f"{self.branch} {head[:12]}: " + " ".join(m["name"] for m in merged))
            self.preflight(tree)

    def preflight(self, tree):
        changed = git("diff", "--name-only", f"{self.state['base']}...{self.state['head']}").split("\n")
        steps = [("build", "go build ./..."), ("vet", "go vet ./...")]
        roots = [root for root in ("api", "cmd", "internal", "test") if (tree / root).is_dir()]
        steps.append(("gofmt", f"sh -c 'out=$(gofmt -l {' '.join(roots)}); "
                               "if [ -n \"$out\" ]; then echo \"$out\"; exit 1; fi'"))
        packages = changed_packages(tree, changed)
        if packages:
            steps.append(("envtest", "go test -p 2 " + " ".join(f"./{p}" for p in packages) + " -count=1"))
        if any(path.startswith("ui/") for path in changed):
            steps.append(("panel", "make ui-test"))
        script = [
            "for d in internal/authn/server/ui/dist internal/proxy/ui/dist; do",
            "  mkdir -p $d; [ -f $d/index.html ] || echo '<html></html>' > $d/index.html",
            "done",
            "step() { echo \"=== preflight-step $1\"; shift; \"$@\" 2>&1; echo \"=== preflight-rc $?\"; }",
        ] + [f"step {name} {command}" for name, command in steps]
        say("preflight on the build server: " + " ".join(name for name, _ in steps))
        code, output = self.remote("\n".join(script), tree)
        results = {name: (int(rc), text) for name, text, rc in
                   re.findall(r"^=== preflight-step (\S+)\n(.*?)^=== preflight-rc (\d+)$", output, re.M | re.S)}
        missing = [name for name, _ in steps if name not in results]
        if code or missing:
            raise TrainError(f"preflight did not finish (exit {code}, no result for {' '.join(missing)}):\n{tail(output)}")
        failed = [name for name, _ in steps if results[name][0]]
        for name in failed:
            text = results[name][1]
            say(f"preflight {name} failed:\n{tail(text)}")
            self.blame(text)
        if failed:
            raise TrainError(f"preflight failed: fix or drop a branch ({self.id})")
        self.state["preflight"] = True
        self.save()
        say("preflight passed")

    def blame(self, text):
        """Print the branches that changed a file or a package that the output names."""
        files = set(re.findall(r"[\w./@()\[\]-]*[\w-]\.(?:go|tsx?|jsx?|json|ya?ml|py|po|sh|md)\b", text))
        packages = set(re.findall(rf"(?:FAIL\s+|# ){re.escape(MODULE)}/([\w./-]+)", text))
        found = []
        for member in self.state["members"]:
            hits = [path for path in member["files"]
                    if os.path.dirname(path) in packages
                    or any(path == name or name.endswith("/" + path) or ("/" in name and path.endswith("/" + name))
                           for name in files)]
            if hits:
                found.append(f"  {member['name']} ({' '.join(hits[:5])})")
        say("branches that changed the named files:\n" + "\n".join(found) if found
            else "no branch of the train changed a named file")

    # run

    def runs_of(self, branch):
        return json.loads(gh("run", "list", "--workflow", WORKFLOW, "--branch", branch,
                             "--event", "workflow_dispatch", "--limit", "20", "--json", "databaseId,headSha,status",
                             tries=READ_TRIES))

    def ensure(self, entry):
        """Dispatch the run of the entry, or find it again after a lost session."""
        if entry["id"]:
            return
        if entry["known"] is not None and self.locate(entry, 3):
            return
        entry["known"] = [run["databaseId"] for run in self.runs_of(entry["branch"])]
        self.save()
        inputs = ["-f", "shards=" + ",".join(entry["shards"])] if entry["shards"] else []
        gh("workflow", "run", WORKFLOW, "--ref", entry["branch"], *inputs, tries=1)
        if not self.locate(entry, 30):
            raise TrainError(f"the run on {entry['branch']} did not appear; run again")

    def locate(self, entry, tries):
        for _ in range(tries):
            new = [run["databaseId"] for run in self.runs_of(entry["branch"])
                   if run["databaseId"] not in entry["known"] and run["headSha"] == entry["sha"]]
            if new:
                entry["id"] = min(new)
                self.save()
                say(f"run {entry['id']} on {entry['branch']}" +
                    (f": shards {' '.join(entry['shards'])}" if entry["shards"] else ""))
                return True
            time.sleep(min(poll_seconds(), 5))
        return False

    def run(self):
        self.need()
        if not self.state["preflight"]:
            raise TrainError("the preflight of this build has not passed; build again")
        head = self.state["head"]
        full = self.state.get("full")
        if not full:
            git("fetch", "-q", "origin")
            if git("rev-parse", "origin/main") != self.state["base"]:
                raise TrainError("origin/main has moved: build again")
            git("push", "-q", "-f", "origin", f"{head}:refs/heads/{self.branch}")
            full = self.state["full"] = {"branch": self.branch, "sha": head, "shards": [], "known": None, "id": None}
            self.save()
        self.ensure(full)
        run = view(full)
        while run["status"] != "completed":
            time.sleep(poll_seconds())
            run = view(full)
        if run["conclusion"] == "success":
            if skipped_jobs(run):
                # A run of named shards that was started by hand. The next run starts all jobs.
                self.state["full"] = None
                self.save()
                raise TrainError(f"{run['url']} did not run {', '.join(skipped_jobs(run))}; run again")
            say(f"green: {run['url']}")
            return True
        say(f"{run['conclusion']}: {run['url']}")
        shards = {shard: {**verdict(full, run, shard), "with": neighbours(run, shard)}
                  for shard, job in shard_jobs(run).items()
                  if job["conclusion"] not in ("success", "skipped")}
        # A shard job that failed although each of its shards passed is a failed job like any other.
        explained = {job["databaseId"] for shard, job in shard_jobs(run).items()
                     if shard in shards and shards[shard]["ok"] is not True}
        shards = {shard: found for shard, found in shards.items() if found["ok"] is not True}
        others = [job for job in run["jobs"] if job["conclusion"] in FAILED
                  and job["name"] != "test" and job["databaseId"] not in explained]
        if run["conclusion"] == "cancelled" and not others and all(v["ok"] is None for v in shards.values()):
            self.state["full"] = None
            self.save()
            raise TrainError("the run was cancelled; run again")
        for job in others:
            log = gh("run", "view", str(full["id"]), "--job", str(job["databaseId"]), "--log-failed")
            say(f"job {job['name']} failed:\n{tail(log)}")
            self.blame(log)
        if shards:
            self.search(shards)
        return False

    def search(self, shards):
        """Find for each failed shard the first branch of the merge list with which it fails."""
        count = len(self.state["members"])
        verdicts = self.state.setdefault("verdicts", {})
        for shard, failed in shards.items():
            verdicts.setdefault(str(count), {}).setdefault(shard, {**failed, "ok": False, "tries": 1})
            self.suspects(shard)
        self.state.setdefault("inflight", [])
        self.save()
        self.collect([])
        while True:
            wanted, results = {}, {}
            for shard in shards:
                keys, results[shard] = self.next_points(shard)
                for key in keys:
                    wanted.setdefault(key, []).append(shard)
            if not wanted:
                break
            self.collect([{"key": key, "shards": names, "known": None, "id": None} for key, names in wanted.items()])
        for result in results.values():
            say(result)

    def next_points(self, shard):
        """The runs that the search of this shard needs next, or its result."""
        members = [member["name"] for member in self.state["members"]]
        count = len(members)
        known = {key: by_shard[shard] for key, by_shard in self.state["verdicts"].items() if shard in by_shard}
        for key, found in known.items():
            if found["ok"] is None and found["tries"] >= 2:
                other = f" (it failed, but at {found['other'] or 'no step'})" if "other" in found else ""
                return [], f"shard {shard}: no verdict at point {key} after two runs{other}, look at {found['url']}"
        answers = {key: found["ok"] for key, found in known.items() if found["ok"] is not None}
        if answers.get("rerun") and known[str(count)].get("with"):
            step = known[str(count)]["failedStep"]
            return [], (f"shard {shard} failed{f' at {step}' if step else ''} on one machine with "
                        f"{' '.join(known[str(count)]['with'])} and passed alone "
                        f"({known[str(count)]['url']}, {known['rerun']['url']})"
                        "\n  it is flaky, or a shard before it left something behind")
        if answers.get("rerun"):
            return [], (f"shard {shard} is flaky: it failed and passed on the same tree "
                        f"({known[str(count)]['url']}, {known['rerun']['url']})")
        high = min(int(key) for key, ok in answers.items() if key != "rerun" and not ok)
        low = max((int(key) for key, ok in answers.items() if key != "rerun" and ok and int(key) < high), default=0)
        # The longest prefix below the failure that cannot run it: it neither passed nor failed there.
        absent = max((int(key) for key, found in known.items() if found.get("absent") and int(key) < high), default=-1)
        if "rerun" not in answers:
            # The same tree again tells a flake from a break. It takes one of the runs.
            return ["rerun", *map(str, spread(max(low, absent), high, MAX_SEARCH_RUNS - 1))], None
        points = spread(max(low, absent), high, MAX_SEARCH_RUNS)
        if not points and low == 0 and "0" not in known:
            points = [0]
        if points:
            return list(map(str, points)), None
        step = known[str(high)]["failedStep"]
        at = f" at {step}" if step else ""
        url = known[str(high)]["url"]
        if high == 0:
            return [], f"shard {shard} fails{at} on origin/main without any branch: {url}"
        if absent >= low:
            return [], (f"shard {shard} fails{at} with the first {high} branches ({url})"
                        f"\n  with fewer it cannot run: {members[high - 1]} adds it"
                        f"\n  the cause is in one of: {' '.join(members[:high])}")
        before = " ".join(members[:high - 1])
        once = (f"\n  this rests on one run of the first {high} branches: a flake there names the wrong one"
                if high < count else "")
        return [], (f"shard {shard} fails{at}: {members[high - 1]} breaks it ({url})"
                    + (f"\n  it passes with {before} alone; it can be an interaction with one of them" if before else "")
                    + once + f"\n  next: train.py drop {self.id} {members[high - 1]}")

    def collect(self, queue):
        """Run the queue and the runs in flight, within the limits, and keep their verdicts."""
        inflight = self.state["inflight"]
        full = self.state["verdicts"].get(str(len(self.state["members"])), {})

        def jobs(entry):
            return max(2, len(entry["shards"]))

        for entry in list(queue):
            entry["branch"], entry["sha"] = self.point(entry["key"])
            # A later branch adds the shard or its failed step: a run here would answer nothing,
            # and ci.yml refuses the name of a shard without steps.
            for shard in [shard for shard in entry["shards"]
                          if not self.has_shard(entry["sha"], shard, full[shard]["failedStep"])]:
                known = self.state["verdicts"].setdefault(entry["key"], {})
                known[shard] = {"ok": None, "absent": True, "failedStep": "", "url": "", "tries": 0}
                entry["shards"].remove(shard)
            if not entry["shards"]:
                queue.remove(entry)
        self.save()
        while queue or inflight:
            while queue and len(inflight) < MAX_SEARCH_RUNS and sum(map(jobs, inflight)) + jobs(queue[0]) <= MAX_JOBS:
                entry = queue.pop(0)
                inflight.append(entry)
                self.save()
                self.ensure(entry)
            for entry in list(inflight):
                self.ensure(entry)
                run = view(entry)
                if run["status"] != "completed":
                    continue
                for shard in entry["shards"]:
                    known = self.state["verdicts"].setdefault(entry["key"], {})
                    tries = known.get(shard, {}).get("tries", 0) + 1
                    found = verdict(entry, run, shard)
                    step = full[shard]["failedStep"]
                    # A failure elsewhere, of the runner for one, does not show that this break is here.
                    if step and found["ok"] is False and found["failedStep"] != step:
                        found.update(ok=None, other=found["failedStep"])
                    known[shard] = {**found, "tries": tries}
                inflight.remove(entry)
                self.save()
            if inflight:
                time.sleep(poll_seconds())

    def point(self, key):
        """Push the tree of a point of the merge list. Return its branch and commit."""
        members = self.state["members"]
        if key == "rerun" or int(key) == len(members):
            return self.branch, self.state["head"]
        points = self.state.setdefault("points", {})
        if key not in points:
            if key == "0":
                points[key] = self.state["base"]
            else:
                with self.tree(self.state["base"]) as tree:
                    _, left_out = self.merge(tree, members[:int(key)])
                    if left_out:
                        raise TrainError(f"prefix {key} does not merge as the train did: {left_out}")
                    self.regenerate(tree)
                    points[key] = git("rev-parse", "HEAD", cwd=tree)
        branch = f"{self.branch}-p{key}"
        git("push", "-q", "-f", "origin", f"{points[key]}:refs/heads/{branch}")
        self.save()
        return branch, points[key]

    def shard_file(self, sha, shard):
        result = subprocess.run(["git", "show", f"{sha}:hack/e2e/shards/{shard}.sh"], capture_output=True, text=True)
        return None if result.returncode else result.stdout

    def has_shard(self, sha, shard, step):
        """Whether this commit can run the shard up to the step. A head without the file says nothing."""
        def steps(commit):
            text = self.shard_file(commit, shard)
            found = re.search(r"^shard_steps=\(([^)]*)\)", text or "", re.M)
            return None if text is None else found.group(1).split() if found else ["unlisted"]

        head, here = steps(self.state["head"]), steps(sha)
        if head is None:
            return True
        return bool(here) and (step not in head or step in here)

    def suspects(self, shard):
        """Print the branches that changed the area of the shard. The search proves or clears them."""
        listing = self.shard_file(self.state["head"], shard) or ""
        sources = re.search(r"^shard_sources=\(([^)]*)\)", listing, re.M)
        area = {f"hack/e2e/shards/{shard}.sh"} | {
            f"hack/e2e/tenant/{name}.sh" for name in (sources.group(1).split() if sources else ())}
        stem = shard.rstrip("s")
        names = [member["name"] for member in self.state["members"]
                 if any(path in area or any(part.startswith(stem) for part in path.split("/"))
                        for path in member["files"])]
        say(f"suspects of {shard}: " + (" ".join(names) or "none by its changed files"))

    # drop, land

    def drop(self, names):
        self.need()
        unknown = [name for name in names if name not in self.state["branches"]]
        if unknown:
            raise TrainError(f"not in train {self.id}: {' '.join(unknown)}")
        dropped = list(names)
        for member in self.state["members"]:
            below = [name for name in member["on"] if name in dropped]
            if below and member["name"] not in dropped:
                say(f"drop {member['name']} too: it is stacked on {below[0]}")
                dropped.append(member["name"])
        self.build([name for name in self.state["branches"] if name not in dropped])

    def land(self):
        self.need()
        head, full = self.state["head"], self.state.get("full")
        if not full or not full["id"] or full["sha"] != head:
            raise TrainError(f"no run of all jobs for {head[:12]}: train.py run {self.id}")
        run = view(full)
        if (run["status"], run["conclusion"], run["headSha"]) != ("completed", "success", head):
            raise TrainError(f"the run of all jobs is not green: {run['url']}")
        if skipped_jobs(run):
            raise TrainError(f"{run['url']} did not run {', '.join(skipped_jobs(run))}: train.py run {self.id}")
        git("fetch", "-q", "--prune", "origin")
        members = [member["name"].removeprefix("origin/") for member in self.state["members"]]
        fields = "number,headRefName,headRefOid,url"
        pulls = json.loads(gh("pr", "list", "--state", "open", "--limit", "200", "--json", fields))
        # After a lost session the merge can be there already.
        if not is_ancestor(head, "origin/main"):
            if git("rev-parse", "origin/main") != self.state["base"]:
                raise TrainError("origin/main has moved: build again and run again")
            if remote_branches(self.branch).get(self.branch) != head:
                raise TrainError(f"{self.branch} on origin is not {head[:12]}")
            self.merge_pull_request(head, run["url"])
        git("fetch", "-q", "origin")
        if not is_ancestor(head, "origin/main"):
            raise TrainError("the pull request is not merged into origin/main")
        if git("rev-parse", "origin/main^{tree}") != git("rev-parse", f"{head}^{{tree}}"):
            say("warning: origin/main is not the tree that the run proved; it moved during the merge")
        say(f"landed {self.branch}: {' '.join(members)}")
        branches = list(remote_branches(self.branch)) + self.prefix_branches()
        if branches:
            git("push", "-q", "origin", "--delete", *branches)
        git("update-ref", "-d", f"refs/heads/{self.branch}")
        for pull in pulls:
            name = pull["headRefName"]
            if name not in members:
                continue
            late = unlanded(name, pull["headRefOid"])
            say(f"{name} has {late} commits that did not land: keep it open ({pull['url']})" if late
                else f"close: {pull['url']} ({name})")

    def merge_pull_request(self, head, proof):
        found = json.loads(gh("pr", "list", "--head", self.branch, "--state", "open", "--json", "number"))
        if not found:
            body = "\n".join([f"- {member['name']}" for member in self.state["members"]] + ["", f"Run: {proof}"])
            gh("pr", "create", "--base", "main", "--head", self.branch,
               "--title", f"chore(train): {self.id}", "--body", body, tries=1)
            found = json.loads(gh("pr", "list", "--head", self.branch, "--state", "open", "--json", "number"))
        gh("pr", "merge", str(found[0]["number"]), "--merge", "--match-head-commit", head,
           "--subject", f"chore(train): {self.id}", "--body", "", tries=1)


def unlanded(name, pushed):
    """How many commits of the branch, here or on origin, are not in origin/main."""
    tips = [pushed]
    for ref in (f"refs/heads/{name}", f"refs/remotes/origin/{name}"):
        if subprocess.run(["git", "rev-parse", "-q", "--verify", ref], capture_output=True).returncode == 0:
            tips.append(ref)
    return int(git("rev-list", "--count", *tips, "^origin/main"))


def tail(text, lines=60):
    return "\n".join(text.rstrip().splitlines()[-lines:])


def own_files(member, members, base):
    """The files that the branch itself changes: not those of the member below it."""
    below = [other for other in members if other["name"] in member["on"]]
    start = max(below, key=lambda other: len(other["commits"]))["sha"] if below else base
    return git("diff", "--name-only", f"{start}...{member['sha']}").split("\n")


def changed_packages(tree, changed):
    packages = {path for path in GUARDS if (tree / path).is_dir()}
    for path in changed:
        parts = path.split("/")
        if parts[0] not in ("api", "cmd", "internal") or "testdata" in parts[:1]:
            continue
        if "testdata" in parts:
            parts = parts[:parts.index("testdata") + 1]
        directory = tree.joinpath(*parts[:-1])
        while directory != tree and not (directory.is_dir() and any(directory.glob("*.go"))):
            directory = directory.parent
        if directory != tree:
            packages.add(directory.relative_to(tree).as_posix())
    return sorted(packages)


def main(argv):
    parser = argparse.ArgumentParser(prog="train.py", description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    build = commands.add_parser("build", help="merge the branches into integration/<id> and run the preflight")
    build.add_argument("id")
    build.add_argument("branches", nargs="+")
    run = commands.add_parser("run", help="run all of ci.yml on the train and search what broke it")
    run.add_argument("id")
    drop = commands.add_parser("drop", help="build again without branches and what is stacked on them")
    drop.add_argument("id")
    drop.add_argument("branches", nargs="+")
    land = commands.add_parser("land", help="merge the train into main after a green run of all jobs")
    land.add_argument("id")
    args = parser.parse_args(argv)
    try:
        train = Train(args.id)
        with open(train.directory / "lock", "w") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError:
                raise TrainError("another train.py is running: only one train at a time")
            if args.command == "build":
                train.build(args.branches)
            elif args.command == "drop":
                train.drop(args.branches)
            elif args.command == "land":
                train.land()
            elif not train.run():
                return 1
    except TrainError as error:
        print(f"train.py: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
