import hashlib
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

HACK = Path(__file__).resolve().parent
ROOT = HACK.parent
SHA = re.compile(r"(?<![0-9a-f])[0-9a-f]{64}(?![0-9a-f])")
DEEPCOPY = "api/compute/v1alpha1/zz_generated.deepcopy.go"
CRD = "manifests/00-crds/compute.cloudyfolks.io_images.yaml"
ROLE = "manifests/90-bedrock/operator-rbac.yaml"
STUBS = ("internal/authn/server/ui/dist/index.html", "internal/proxy/ui/dist/index.html")
PINS = "hack/pins.py"


def sha256(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def git_env():
    return {
        **os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1",
        **{f"GIT_{role}_{field}": "test" for role in ("AUTHOR", "COMMITTER") for field in ("NAME", "EMAIL")},
    }


def hack_files():
    return [path for path in HACK.rglob("*") if path.is_file() and "__pycache__" not in path.parts]


def pinned_files():
    """Find the pins by value, not by the form that regen_pins.py reads: {file with pins: its pins}."""
    digests = {sha256(path) for path in hack_files()}
    found = {}
    for path in sorted(HACK.glob("*.py")):
        if not path.name.startswith("test_"):
            pins = digests.intersection(SHA.findall(path.read_text(encoding="utf-8")))
            if pins:
                found[path] = pins
    return found


class Tree(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()

    def write(self, name, text, mode=None):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")
        if mode:
            path.chmod(mode)
        return path

    def read(self, name):
        return (self.root / name).read_text(encoding="utf-8")

    def rewrite(self):
        return subprocess.run(
            [sys.executable, str(HACK / "regen_pins.py"), "rewrite", str(self.root)], capture_output=True, text=True,
        )


class PinTest(Tree):
    def test_restores_every_pin_of_a_file_of_the_tree(self):
        pins = pinned_files()
        self.assertGreaterEqual(len(pins), 4)
        shutil.copytree(HACK, self.root / "hack", ignore=shutil.ignore_patterns("__pycache__"))
        for path, digests in pins.items():
            text = path.read_text(encoding="utf-8")
            for digest in digests:
                text = text.replace(digest, "0" * 64)
            self.write(f"hack/{path.name}", text)
        done = self.rewrite()
        self.assertEqual(done.returncode, 0, done.stderr)
        for path in pins:
            self.assertEqual(self.read(f"hack/{path.name}"), path.read_text(encoding="utf-8"), path.name)

    def test_every_file_with_pins_merges_them_as_pins(self):
        subprocess.run(["git", "init", "--quiet", str(self.root)], check=True, env=git_env())
        shutil.copy(ROOT / ".gitattributes", self.root)
        names = [f"hack/{path.name}" for path in pinned_files()]
        out = subprocess.run(
            ["git", "-C", str(self.root), "check-attr", "merge", "--", *names],
            check=True, capture_output=True, text=True, env=git_env(),
        ).stdout
        self.assertEqual(out.splitlines(), [f"{name}: merge: pins" for name in names])

    def test_a_pin_of_a_missing_file_fails(self):
        self.write(PINS, f'HARNESS = {{"hack/gone.sh": ("100755", "{"0" * 64}")}}\n')
        done = self.rewrite()
        self.assertNotEqual(done.returncode, 0)
        self.assertIn("hack/gone.sh", done.stderr)

    def test_leaves_a_digest_that_names_no_file(self):
        text = f'OBSERVER = {{"boot.py": "{"1" * 64}"}}\nREF = "sha256:{"2" * 64}"\n'
        self.write(PINS, text)
        self.assertEqual(self.rewrite().returncode, 0)
        self.assertEqual(self.read(PINS), text)


class PinMergeTest(Tree):
    """Two branches change two pinned files whose pins stand on neighbouring lines."""

    def setUp(self):
        super().setUp()
        self.git("init", "--quiet", "--initial-branch=main")
        self.write(".gitattributes", "hack/pins.py merge=pins\n")
        for name in ("a", "b"):
            self.write(f"hack/{name}.sh", f"echo {name}\n")
        self.write(PINS, self.pins("# pins"))
        self.commit()

    def git(self, *args, check=True):
        return subprocess.run(
            ["git", "-C", str(self.root), *args], check=check, capture_output=True, text=True, env=git_env(),
        )

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "--quiet", "-m", "test")

    def pins(self, comment):
        lines = "".join(
            f'    "hack/{name}.sh": ("100644", "{sha256(self.root / "hack" / f"{name}.sh")}"),\n' for name in ("a", "b")
        )
        return f"{comment}\n\n\n\n\nHARNESS = {{\n{lines}}}\n"

    def change(self, script, comment="# pins"):
        self.write(f"hack/{script}.sh", f"echo {script} changed\n")
        self.write(PINS, self.pins(comment))
        self.commit()

    def merge(self, theirs_comment="# pins", ours_comment="# pins"):
        self.git("switch", "--quiet", "-c", "theirs")
        self.change("b", theirs_comment)
        self.git("switch", "--quiet", "main")
        self.change("a", ours_comment)
        driver = f"{sys.executable} {HACK / 'regen_pins.py'} merge %O %A %B"
        return self.git("-c", f"merge.pins.driver={driver}", "merge", "--no-ff", "--no-edit", "theirs", check=False)

    def test_the_pins_do_not_conflict_and_the_rest_of_both_sides_stays(self):
        done = self.merge(theirs_comment="# pins of theirs")
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        self.assertEqual(self.rewrite().returncode, 0)
        self.assertEqual(self.read(PINS), self.pins("# pins of theirs"))

    def test_other_lines_still_conflict(self):
        done = self.merge(theirs_comment="# theirs", ours_comment="# ours")
        self.assertNotEqual(done.returncode, 0)
        self.assertIn("# theirs", self.read(PINS))
        self.assertIn("# ours", self.read(PINS))


class RunTest(Tree):
    """regen.sh with fake go, make and controller-gen."""

    def setUp(self):
        super().setUp()
        for name in ("regen.sh", "regen_pins.py"):
            self.write(f"hack/{name}", (HACK / name).read_text(encoding="utf-8"))
        self.write("Makefile", "CONTROLLER_GEN_VERSION ?= v0.20.0\n")
        for name in (DEEPCOPY, CRD, ROLE, "go.mod", "go.sum"):
            self.write(name, "current\n")
        self.write("hack/a.sh", "echo a\n")
        self.write(PINS, f'HARNESS = {{"hack/a.sh": ("100644", "{sha256(self.root / "hack/a.sh")}")}}\n')
        self.write("bin/go", '#!/bin/sh\necho "go $*" >>calls\n', 0o755)
        self.write("bin/make", (
            '#!/bin/sh\necho "make $*" >>calls\n'
            '[ -f new-crd ] && [ "$1" = generate ] && cp new-crd ' + CRD + '\n'
            f'[ "$1" = release ] && for f in {" ".join(STUBS)}; do test -f $f || exit 9; done\nexit 0\n'
        ), 0o755)
        self.version("v0.20.0")

    def version(self, version):
        self.write("bin/controller-gen", f'#!/bin/sh\necho "Version: {version}"\n', 0o755)

    def regen(self):
        env = {
            **os.environ, "PATH": f"{self.root / 'bin'}{os.pathsep}{os.environ['PATH']}",
            "CONTROLLER_GEN": str(self.root / "bin/controller-gen"), "RELEASE_CACHE": str(self.root / "cache"),
        }
        return subprocess.run(["bash", str(self.root / "hack/regen.sh")], capture_output=True, text=True, env=env)

    def report(self):
        done = self.regen()
        self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
        return [line for line in done.stdout.splitlines() if line.startswith("regen:")]

    def test_a_clean_tree_stays_as_it_is(self):
        self.assertEqual(self.report(), ["regen: nothing changed"])
        self.assertEqual(self.read("calls").splitlines(), [
            "go mod tidy", "make generate crds", "make release UI_PREBUILT=1", "make rbac UI_PREBUILT=1",
        ])
        for stub in STUBS:
            self.assertFalse((self.root / stub).exists(), stub)

    def test_prints_the_files_that_it_changed(self):
        self.write("new-crd", "new\n")
        old = sha256(self.root / "hack/a.sh")
        self.write("hack/a.sh", "echo changed\n")
        new = sha256(self.root / "hack/a.sh")
        self.assertEqual(self.report(), [
            f"regen: pin hack/a.sh in {PINS} {old[:8]} -> {new[:8]}",
            f"regen: changed {PINS}", f"regen: changed {CRD}",
        ])
        self.assertIn(sha256(self.root / "hack/a.sh"), self.read(PINS))

    def test_keeps_a_built_panel(self):
        for stub in STUBS:
            self.write(stub, "built\n")
        self.report()
        for stub in STUBS:
            self.assertEqual(self.read(stub), "built\n")

    def test_copies_the_release_cache_of_the_machine(self):
        self.write("cache/charts/one", "chart\n")
        self.report()
        self.assertEqual(self.read("dist/cache/charts/one"), "chart\n")

    def test_refuses_another_controller_gen(self):
        self.version("v0.19.0")
        done = self.regen()
        self.assertNotEqual(done.returncode, 0)
        self.assertIn("v0.20.0", done.stderr)
        self.assertFalse((self.root / "calls").exists())

    def test_a_failed_generator_fails_the_run(self):
        self.write("bin/make", "#!/bin/sh\nexit 2\n", 0o755)
        self.assertNotEqual(self.regen().returncode, 0)


if __name__ == "__main__":
    unittest.main()
