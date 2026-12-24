import hashlib
import os
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SLOT = ROOT / "hack/slot.sh"

# The fake ssh runs the command on this machine, with the home, the system
# directory and the tools of one fake server.
FAKE_SSH = """
import os, subprocess, sys
from pathlib import Path

args = sys.argv[1:]
stdin = None
while args[0].startswith("-"):
    if args[0] == "-n":
        stdin, args = subprocess.DEVNULL, args[1:]
    else:
        args = args[2:]
host, command = args[0], " ".join(args[1:])
world = Path(os.environ["FAKE_WORLD"])
server = world / host
if not server.is_dir():
    sys.exit(255)
if ".rc 2>/dev/null" in command and (server / "drop-polls").exists():
    count = server / "polls"
    polls = int(count.read_text()) + 1 if count.exists() else 1
    count.write_text(str(polls))
    if 1 < polls <= 4:
        if polls == 4:
            (world / "gate").touch()
        sys.exit(255)
env = {**os.environ, "HOME": str(server / "home"), "BUILD_ROOT": str(server / "root"),
       "FAKE_SERVER": str(server), "PATH": f"{world / 'server-bin'}:{os.environ['PATH']}"}
code = subprocess.run(["bash", "-c", command], cwd=server / "home", env=env, stdin=stdin).returncode
if "systemd-run" in command and (server / "drop-start").exists():
    (server / "drop-start").unlink()
    sys.exit(255)
sys.exit(code)
"""

SERVER_TOOLS = {
    "nproc": 'cat "$FAKE_SERVER/cores"',
    "flock": "exit 0",
    "ps": "exit 0",
    "df": 'echo header; echo "disk 0 0 $(($(cat "$FAKE_SERVER/free-gb") * 1048576)) 0% /"',
    "systemctl": """
case $1 in
  cat) [ -e "$FAKE_SERVER/unit-$2" ] ;;
  list-units) i=0; while [ $i -lt "$(cat "$FAKE_SERVER/jobs")" ]; do echo "slot-$i.service"; i=$((i + 1)); done ;;
esac
""",
    "systemd-run": """
while [ "$1" != bash ]; do
  case $1 in --unit=*) touch "$FAKE_SERVER/unit-${1#--unit=}" ;; esac
  shift
done
echo start >> "$FAKE_SERVER/starts"
nohup "$@" </dev/null >/dev/null 2>&1 &
""",
}


def tool(directory, name, body, interpreter="/usr/bin/env bash"):
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / name
    path.write_text(f"#!{interpreter}\n{textwrap.dedent(body)}\n")
    path.chmod(0o755)


class SlotTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.world = Path(temporary.name).resolve()
        self.repo = self.world / "work/repo"
        (self.repo / "sub").mkdir(parents=True)
        subprocess.run(["git", "init", "-q", str(self.repo)], check=True)
        tool(self.world / "client-bin", "ssh", FAKE_SSH, sys.executable)
        tool(self.world / "client-bin", "rsync", 'echo "$@" >> "$FAKE_WORLD/rsync"')
        tool(self.world / "client-bin", "sleep", "exec /bin/sleep 0.05")
        for name, body in SERVER_TOOLS.items():
            tool(self.world / "server-bin", name, body)
        self.server("one")

    def server(self, name, cores=16, memory_gb=31, jobs=0, free_gb=50):
        server = self.world / name
        (server / "home").mkdir(parents=True, exist_ok=True)
        (server / "root/proc").mkdir(parents=True, exist_ok=True)
        (server / "root/proc/meminfo").write_text(f"MemTotal: {memory_gb * 1048576 + 500000} kB\n")
        for key, value in (("cores", cores), ("jobs", jobs), ("free-gb", free_gb)):
            (server / key).write_text(str(value))
        return server

    def slot(self, *command, hosts="one", cwd=None, **env):
        env = {**os.environ, "FAKE_WORLD": str(self.world), "BUILD_HOSTS": hosts, "BUILD_SSH": "ssh",
               "PATH": f"{self.world / 'client-bin'}:{os.environ['PATH']}", **env}
        return subprocess.run([str(SLOT), *command], cwd=cwd or self.repo, env=env,
                              capture_output=True, text=True, timeout=60)

    def starts(self, name="one"):
        path = self.world / name / "starts"
        return len(path.read_text().splitlines()) if path.exists() else 0

    def test_needs_build_hosts(self):
        result = self.slot("true", hosts="")
        self.assertEqual(result.returncode, 2)
        self.assertIn("BUILD_HOSTS", result.stderr)

    def test_returns_output_and_exit_code_from_the_same_directory(self):
        result = self.slot("bash", "-c", 'echo "$PWD $CI $1"; exit 3', "-", "a b", cwd=self.repo / "sub", CI="yes")
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual(result.stdout, f"{self.repo / 'sub'} yes a b\n")
        self.assertIn(f"{self.repo}/ one:{self.repo}/", (self.world / "rsync").read_text())
        self.assertEqual(list((self.world / "one/home/slots").glob("job-*")), [])

    def test_local_runs_here(self):
        result = self.slot("--local", "echo", "here", hosts="")
        self.assertEqual((result.returncode, result.stdout), (0, "here\n"), result.stderr)

    def test_picks_the_server_with_the_most_free_slots(self):
        self.server("one", jobs=2)
        self.server("two", cores=32, memory_gb=64, jobs=4)
        self.server("small", cores=4, memory_gb=8)
        result = self.slot("true", hosts="small one gone two")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([self.starts(n) for n in ("small", "one", "two")], [0, 0, 1])
        self.assertIn("server 4 of BUILD_HOSTS", result.stderr)
        self.assertNotIn("two", result.stderr)

    def test_slots_follow_cores_and_memory(self):
        for cores, memory_gb, slots in ((16, 31, 5), (32, 31, 5), (16, 128, 5), (64, 256, 21), (2, 4, 1)):
            with self.subTest(cores=cores, memory_gb=memory_gb):
                server = self.server("one", cores=cores, memory_gb=memory_gb)
                result = subprocess.run(
                    [str(self.world / "client-bin/ssh"), "one",
                     f"bash {ROOT}/hack/buildserver/run.sh probe {self.repo}"],
                    env={**os.environ, "FAKE_WORLD": str(self.world)}, capture_output=True, text=True, timeout=10)
                self.assertEqual(result.stdout, f"{slots} 50\n", result.stderr)
                self.assertTrue(server.is_dir())

    def test_picks_up_the_output_again_after_a_lost_connection(self):
        (self.world / "one/drop-polls").touch()
        result = self.slot("bash", "-c",
                           f"echo one; while [ ! -e {self.world}/gate ]; do /bin/sleep 0.05; done; echo two; exit 4")
        self.assertEqual(result.returncode, 4, result.stderr)
        self.assertEqual(result.stdout, "one\ntwo\n")

    def test_does_not_start_twice_when_the_connection_drops_after_the_start(self):
        (self.world / "one/drop-start").touch()
        result = self.slot("echo", "done")
        self.assertEqual((result.returncode, result.stdout), (0, "done\n"), result.stderr)
        self.assertEqual(self.starts(), 1)

    def test_full_disk_fails_with_a_message(self):
        self.server("one", free_gb=2)
        result = self.slot("true")
        self.assertEqual(result.returncode, 1)
        self.assertIn("disk of server 1 of BUILD_HOSTS is full", result.stderr)
        self.assertEqual(self.starts(), 0)
        self.assertFalse((self.world / "rsync").exists())

    def test_a_full_server_is_passed_over(self):
        self.server("one", free_gb=2)
        self.server("two", jobs=4)
        result = self.slot("true", hosts="one two")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.starts("two"), 1)

    def test_a_copy_that_fails_on_the_server_is_not_repeated(self):
        tool(self.world / "client-bin", "rsync", "exit 11")
        result = self.slot("true")
        self.assertEqual(result.returncode, 1)
        self.assertIn("disk may be full", result.stderr)

    def test_removes_only_its_own_abandoned_job_files(self):
        slots = self.world / "one/home/slots"
        slots.mkdir()
        then = time.time() - 3 * 86400
        for name in ("job-1-2.log", "1-2.log"):
            (slots / name).touch()
            os.utime(slots / name, (then, then))
        result = self.slot("true")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(sorted(p.name for p in slots.glob("*.log")), ["1-2.log"])

    def test_removes_copies_that_nobody_used_for_two_days(self):
        old, recent = self.world / "work/old", self.world / "work/recent"
        copies = self.world / "one/home/slots/copies"
        copies.mkdir(parents=True)
        for directory, age in ((old, 3), (recent, 1), (self.repo, 3)):
            directory.mkdir(exist_ok=True)
            entry = copies / directory.name
            entry.write_text(f"{directory}\n")
            then = time.time() - age * 86400
            os.utime(entry, (then, then))
        # The entry of the repository in use has the name that the probe gives it.
        (copies / "repo").rename(copies / hashlib.sha256(str(self.repo).encode()).hexdigest()[:16])
        result = self.slot("true")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([old.exists(), recent.exists(), self.repo.exists()], [False, True, True])


# What the fake curl serves, by the last part of the address.
FAKE_CURL = """
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2; shift ;; http*) url=$1 ;; esac
  shift
done
echo "curl $url" >> "$FAKE_LOG"
case $url in
  *go.dev/dl/?mode=json*) body='[{"version":"go1.28rc1","stable":false,"files":[]},{"version":"go1.27.5","stable":true,"files":[{"filename":"go1.27.5.linux-amd64.tar.gz","sha256":"aa"}]},{"version":"go1.27.4","stable":true,"files":[]}]' ;;
  *nodejs.org/dist/index.json) body='[{"version":"v26.1.0"},{"version":"v24.9.0"},{"version":"v24.8.0"}]' ;;
  *SHASUMS256.txt) body='bb  node-v24.9.0-linux-x64.tar.xz' ;;
  *.sha256sum) body='cc  helm.tar.gz' ;;
  *) body=archive ;;
esac
if [ -n "${out:-}" ]; then echo "$body" > "$out"; else echo "$body"; fi
"""

# The fake tar installs the program of the archive, which then knows its version.
FAKE_TAR = """
while [ $# -gt 0 ]; do
  case $1 in -C) to=$2; shift ;; *.tar.*) archive=$(basename "$1") ;; esac
  shift
done
program() { mkdir -p "$(dirname "$1")"; printf '#!/usr/bin/env bash\n%s\n' "$2" > "$1"; chmod +x "$1"; }
case $archive in
  go*) program "$to/go/bin/go" 'case "$1 $2" in "env GOVERSION") echo go1.27.5 ;; *) echo "go $*" >> "$FAKE_LOG" ;; esac
[ "$1" != install ] || { mkdir -p "$GOBIN"; printf "#!/bin/sh\\necho setup-envtest \\$* >> \\"$FAKE_LOG\\"\\n" > "$GOBIN/setup-envtest"; chmod +x "$GOBIN/setup-envtest"; }' ;;
  node*) program "$to/bin/node" 'echo v24.9.0'
    program "$to/bin/npm" 'echo "npm $*" >> "$FAKE_LOG"
printf "#!/bin/sh\\necho 12.6.0\\n" > "$(dirname "$0")/pnpm"; chmod +x "$(dirname "$0")/pnpm"' ;;
  helm*) program "$to/helm" 'echo v3.19.0' ;;
esac
"""


class SetupTest(unittest.TestCase):
    def test_installs_the_versions_of_the_repository_and_nothing_twice(self):
        with tempfile.TemporaryDirectory() as temporary:
            world = Path(temporary).resolve()
            root, tools, log = world / "root", world / "tools", world / "log"
            (root / "etc").mkdir(parents=True)
            (root / "etc/os-release").write_text('ID=ubuntu\nVERSION_ID="24.04"\n')
            tool(tools, "curl", FAKE_CURL)
            tool(tools, "tar", FAKE_TAR)
            tool(tools, "uname", "echo x86_64")
            tool(tools, "sha256sum", "cat >/dev/null")
            for name in ("apt-get", "systemctl", "sysctl"):
                tool(tools, name, f'echo "{name} $*" >> "$FAKE_LOG"')
            # The programs of this machine must not count as installed.
            for name in ("go", "node", "npm", "pnpm", "helm"):
                tool(tools, name, "exit 127")
            env = {**os.environ, "BUILD_ROOT": str(root), "FAKE_LOG": str(log),
                   "PATH": f"{tools}:{os.environ['PATH']}"}

            def setup():
                log.write_text("")
                result = subprocess.run([str(ROOT / "hack/buildserver/setup.sh")], cwd=world, env=env,
                                        capture_output=True, text=True, timeout=60)
                self.assertEqual(result.returncode, 0, result.stderr)
                return log.read_text()

            first = setup()
            for expected in (
                "docker.io", "qemu-system-x86", "nftables", "go1.27.5.linux-amd64.tar.gz",
                "node-v24.9.0-linux-x64.tar.xz", "helm-v3.19.0-linux-amd64.tar.gz",
                "npm install -g pnpm@12.6.0", "sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.24",
                "setup-envtest use 1.36.x", "systemctl restart docker",
            ):
                self.assertIn(expected, first)
            self.assertNotIn("k0s", first)
            self.assertTrue((root / "root/release-cache").is_dir())
            self.assertIn("/usr/local/go/bin", (root / "etc/profile.d/build.sh").read_text())

            second = setup()
            for again in (".tar.", "npm install", "restart docker"):
                self.assertNotIn(again, second)


if __name__ == "__main__":
    unittest.main()
