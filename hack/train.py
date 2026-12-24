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
from contextlib import contextmanager
from pathlib import Path

HACK = Path(__file__).resolve().parent
MODULE = "github.com/cloudyfolks-io/bedrock"
GUARDS = ("internal/operator", "internal/cli", "internal/release")
# What hack/regen.sh writes, besides the deepcopy files.
GENERATED = ("go.mod", "go.sum", "manifests/00-crds", "manifests/90-bedrock/operator-rbac.yaml",
             "hack/release_smoke_sqlite_collector.py")
FILES_BEGIN, FILES_END = "=== train-files-begin", "=== train-files-end"


class TrainError(Exception):
    pass


def say(text=""):
    print(text, flush=True)


def git(*args, cwd=None):
    result = subprocess.run(["git", *args], cwd=cwd, capture_output=True, text=True)
    if result.returncode:
        raise TrainError(f"git {' '.join(args)}: {result.stderr.strip() or result.stdout.strip()}")
    return result.stdout.strip()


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
        drivers = ["-c", "merge.regen.driver=true"]
        if (HACK / "po_merge.py").exists():
            drivers += ["-c", f"merge.po.driver=python3 {shlex.quote(str(HACK / 'po_merge.py'))} %O %A %B"]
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
            "  if [ -d api ]; then find api -name zz_generated.deepcopy.go; fi; } | COPYFILE_DISABLE=1 tar -czf - -T - | base64",
            f"echo '{FILES_END}'",
        ))
        code, output = self.remote(script, tree)
        if code or FILES_END not in output:
            raise TrainError(f"hack/regen.sh failed with {code}:\n{tail(output)}")
        packed = output.split(FILES_BEGIN + "\n", 1)[1].split(FILES_END)[0]
        with tarfile.open(fileobj=io.BytesIO(base64.b64decode(packed))) as archive:
            for entry in archive.getmembers():
                allowed = entry.name.startswith("api/") or any(
                    entry.name == path or entry.name.startswith(path + "/") for path in GENERATED)
                if ".." in entry.name.split("/") or not allowed or not (entry.isfile() or entry.isdir()):
                    raise TrainError(f"unexpected file from the build server: {entry.name}")
                if entry.isfile():
                    target = tree / entry.name
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.write_bytes(archive.extractfile(entry).read())
        paths = [path for path in (*GENERATED, ":(glob)api/**/zz_generated.deepcopy.go")
                 if git("ls-files", "--cached", "--others", "--", path, cwd=tree)]
        if paths:
            git("add", "-A", "--", *paths, cwd=tree)
        if git("diff", "--cached", "--name-only", cwd=tree):
            git("commit", "-q", "-m", "chore(train): regenerate", cwd=tree)
            say("regenerated: " + " ".join(git("diff", "--name-only", "HEAD~1", cwd=tree).split()))

    def build(self, names):
        git("fetch", "-q", "--prune", "origin")
        if not self.state and self.branch in remote_branches(self.branch):
            raise TrainError(f"{self.branch} is on origin, but this train has no record of it: use another id")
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
        packages = set(re.findall(rf"^(?:FAIL\s+|# ){re.escape(MODULE)}/([\w./-]+)", text, re.M))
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
    except TrainError as error:
        print(f"train.py: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
