"""Assemble the protected forward stage; the host retains guest ownership."""

import hashlib
import os
import shutil
from collections.abc import Callable
from contextlib import contextmanager
from dataclasses import dataclass
from pathlib import Path

import release_smoke_forward as forward
from release_smoke_inputs import _owned_directory, _snapshot
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, _file_state, private_scratch


GUEST_SCRIPT = "e2e-upgrade-exact-guest.sh"
GUEST_SCRIPT_SHA256 = "666d9d464287b763a6083d65c71dc14cc0bfc0004ea4e6c146edd09e7f74c3ed"
# Verify the tag and commit signatures, then rehash the tag, commits, selected
# trees and blobs before updating these independent Git mode and SHA-256 pins.
SOURCE_HARNESS = {  # 2a2a3cee0d3b64172c1bfae4905782e3d88c9b1c
    "hack/e2e-init.sh": ("100755", "4e2c337de2036a22a7b3ad5273a90f8b0474136c45408bdc2a72e3d0fcc90ba2"),
    "hack/e2e/cluster.yaml.tmpl": ("100644", "67ce59b10d8ceb761455eecb012ff2871fc9b8aef311d054e8d5b33b91a3ca20"),
    "hack/e2e/components-kind.yaml": ("100644", "653e761c0d7a813a375bae7efe49d9ca1d2b0a3e747f66442797cb3f5bfaa483"),
    "hack/e2e/lib.sh": ("100644", "83bfd7c5cea6afd1eae1a5e6b87125200539270d20af8db7f409fcf35b9a0395"),
    "hack/e2e/tenant/addons.sh": ("100644", "d9fe1e3bc4ff543a1d08121d27c646479df6e0de9d52c72c4a593358986fa085"),
    "hack/e2e/tenant/backup.sh": ("100644", "8c4cfdc99ff9197e129d093c9664c2d6c21ea81b146e905acb4e32b35217def3"),
    "hack/e2e/tenant/cascade.sh": ("100644", "c63f2d6783551e1ab3ba7d4b04714d164fa0ca8dcc4c526e14bbb715d8c27d3b"),
    "hack/e2e/tenant/compute.sh": ("100644", "9e6d682ec377943f84cbf5e7ad7519c40552704f312eb4394912343b4d99bfea"),
    "hack/e2e/tenant/encryption.sh": ("100644", "0e78adda36ae3043f92ad13584604562e0f189117c736ca49a93af91efc91cf6"),
    "hack/e2e/tenant/images.sh": ("100644", "7c1ab34c2e420d3cb2540c54e42f681289a67f5a96bcac9166a4316c4177e5ec"),
    "hack/e2e/tenant/metering.sh": ("100644", "e67b78e22bd175b7939d917be7a8e23bedf355a44a0ee3dd47a4794d7a2ccba2"),
    "hack/e2e/tenant/network.sh": ("100644", "80a29e39019104d475f6d9fb200b0862b69b9ff1964383c11aa6ac668d5d3c33"),
    "hack/e2e/tenant/objectstorage.sh": ("100644", "baf25aa956e0679cd3d2f7a74d739e96c5a9c9d671d01e53229842056b90f37c"),
    "hack/e2e/tenant/panel.sh": ("100644", "0858944089bf3012cdce11422bd246d52421ffea0eb39b511c3ab038375b8b98"),
    "hack/e2e/tenant/tenancy.sh": ("100644", "5e6b8d3ce86ec1425c8ef5e2a9fb32be87eb981250e7dfb12b0a4c8a7baed5e5"),
}
TARGET_HARNESS = {  # 4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a
    "docs/backup.md": ("100644", "20a3871f0fe1939d0ed8ed7b9ed4a6310829e87462947e573676759e464785c3"),
    "hack/e2e/lib.sh": ("100644", "6530475c7f02f2aa6fcf6c41ad1c818a91397066431afc7a1423a6b045ec0e5c"),
    "hack/e2e-upgrade.sh": ("100755", "e71f7ff067cefd10db48db87a5eb857dd7373f281d89679ce08c1849c21f5055"),
}


def harness_files(repo, commit, prefix, pins, paths):
    """Verify names, modes and bytes independently of Git object integrity."""
    listing = forward.git_forward(repo, "ls-tree", "-rz", commit, "--", *paths).stdout
    if not listing.endswith(b"\0"):
        raise ValueError("missing or malformed forward harness listing")
    entries = {}
    for entry in listing[:-1].split(b"\0"):
        metadata, name = entry.decode("ascii").split("\t", 1)
        mode, kind, oid = metadata.split()
        if name not in pins or name in entries or kind != "blob" or mode != pins[name][0]:
            raise ValueError(f"unexpected forward harness entry or mode: {name}")
        entries[name] = oid
    if entries.keys() != pins.keys():
        raise ValueError("missing entry in the pinned forward harness")
    files = {}
    for name, oid in entries.items():
        mode, digest = pins[name]
        raw = forward.git_forward(repo, "cat-file", "blob", oid).stdout
        if hashlib.sha256(raw).hexdigest() != digest:
            raise ValueError(f"forward harness digest mismatch: {name}")
        files[Path(prefix) / name] = (raw, mode == "100755")
    return files


def assemble(source, repo, published, staged, frame, frame_raw):
    script = Path(__file__).with_name(GUEST_SCRIPT).read_bytes()
    if hashlib.sha256(script).hexdigest() != GUEST_SCRIPT_SHA256:
        raise ValueError("installed forward guest script differs from the reviewed bytes")
    files = {
        Path(GUEST_SCRIPT): (script, True),
        Path("forward-inputs.json"): (frame_raw, False),
        **harness_files(repo, forward.SOURCE_COMMIT, "source-harness", SOURCE_HARNESS, ("hack/e2e-init.sh", "hack/e2e/")),
        **harness_files(repo, forward.HARNESS, "target-harness", TARGET_HARNESS, TARGET_HARNESS),
    }
    digests = {}
    executables = set()
    for relative, (raw, executable) in files.items():
        target = source / relative
        target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with target.open("xb") as output:
            output.write(raw)
        digests[relative] = hashlib.sha256(raw).hexdigest()
        if executable:
            executables.add(relative)
    for phase, directory in (("source", published), ("target", staged)):
        release = frame[phase]
        archive, binaries = forward.names(release["version"])
        for filename, kind in ((archive, "archive"), (binaries[0], "binary")):
            with forward.stable_file(directory / filename, forward.MAX_ARCHIVE_SIZE) as (stream, size):
                if shutil.disk_usage(source).free < size + DISK_RESERVE:
                    raise ValueError("insufficient disk space to assemble forward guest inputs")
                with (source / filename).open("xb") as output:
                    shutil.copyfileobj(stream, output, CHUNK_SIZE)
            relative = Path(filename)
            digests[relative] = release[f"{kind}_sha256"]
            if kind == "binary":
                executables.add(relative)
    return digests, _snapshot(source, digests, executables=executables)


@dataclass(frozen=True)
class ProtectedForward:
    """Configuration supplied by the independently trusted host service.

    approve_base(binding) returns the independently approved (path, digest).
    establish(source, handoff_root) installs a private read-only bind. Isolation
    proof covers both the input source and base: exclude writable aliases and
    mount privileges from consumers, including children and inherited FDs.
    teardown(source, handoff_root) must return True only after the owned mount
    and helpers are absent, including after partial setup. No callback is a
    candidate request parameter or supplied by the release checkout.
    """

    repo: Path
    published: Path
    handoff_root: Path
    approve_base: Callable
    establish: Callable
    prove_isolation: Callable
    teardown: Callable

    @contextmanager
    def adapters(self, *, scratch, reserved, check_handoff):
        root = self.handoff_root
        if not all(callable(callback) for callback in (self.approve_base, self.establish, self.prove_isolation, self.teardown)):
            raise ValueError("forward requires a trusted base approval and handoff provisioner")
        if (private_scratch(root) != root or any(root.iterdir())
                or any(root.is_relative_to(path) or path.is_relative_to(root)
                       for path in (*reserved, scratch, self.repo, self.published))):
            raise ValueError("forward handoff target must be fresh and separate")
        target = root.lstat()

        def remove(source):
            return self.teardown(source, root) is True and os.path.samestat(target, root.lstat())

        with _owned_directory(scratch, remove) as (source, arm_handoff):
            frame = None
            recheck = None

            def stage(run, inputs, start_guest):
                nonlocal frame, recheck
                if frame is not None or run.stage != "forward":
                    raise ValueError("protected forward stage is single-use")
                ((pin, fd),) = [(pin, fd) for pin, fd in run.lock_fds
                               if pin.path.name == ".bedrock-exact-upgrade.lock"]
                forward.require_forward_lock(pin.path, fd)
                binding = dict(inputs["binding"])
                base, base_sha256 = self.approve_base(dict(binding))
                base_state = _file_state(forward.private_path(base))
                if not os.statvfs(base).f_flag & os.ST_RDONLY:
                    raise ValueError("approved forward base must have a read-only host view")
                staged = inputs["asset_directory"]
                bundle, binaries = forward.names(binding["tag"])
                if (inputs["bundle"] != staged / bundle or inputs["linux_binaries"]["amd64"] != staged / binaries[0]):
                    raise ValueError("forward paths differ from the verified artifact handoff")
                frame = forward.check_inputs(self.repo, self.published, staged, base, base_sha256, binding)
                digests, snapshot = assemble(source, self.repo, self.published, staged, frame, forward._frame_bytes(frame, run))
                forward.require_forward_lock(pin.path, fd)
                arm_handoff()
                self.establish(source, root)

                def mounted():
                    return check_handoff(source, root, lambda src, dst: self.prove_isolation(src, dst, base))

                mount_identity = mounted()
                _snapshot(root, digests, expected=snapshot)

                def recheck():
                    if (mounted() != mount_identity or not os.statvfs(base).f_flag & os.ST_RDONLY
                            or _file_state(forward.private_path(base)) != base_state):
                        raise ValueError("forward handoff or approved base changed")

                recheck()
                forward.require_forward_lock(pin.path, fd)
                start_guest(inputs=root, input_files=tuple(sorted(digests)), base=base, base_sha256=base_sha256).forward()
                recheck()
                return forward.forward_stage_observations(run, frame)

            def replay(run, records):
                if frame is None:
                    raise ValueError("protected forward frame was not checked")
                return forward.replay_forward_evidence(run, frame, records)

            yield stage, replay
            if recheck is not None:
                recheck()
