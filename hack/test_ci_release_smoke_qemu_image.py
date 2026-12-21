import hashlib
import os
import struct
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import release_smoke_qemu_image as image


def qcow2(version=3, header_length=112):
    cluster = 512
    data = bytearray(4 * cluster)
    struct.pack_into(">4sIQIIQIIQQIIQ", data, 0, b"QFI\xfb", version, 0, 0, 9, 4096, 0,
                     1, 3 * cluster, cluster, 1, 0, 0)
    if version == 2:
        header_length = 72
    else:
        struct.pack_into(">QQQII", data, 72, 0, 0, 0, 4, header_length)
    # The retained image lists this feature even though its incompatible bit is unset.
    struct.pack_into(">IIBB46s", data, header_length, 0x6803F857, 48, 0, 2, b"external data file")
    return data


class QCowHeaderTest(unittest.TestCase):
    def test_standalone_headers(self):
        for data in (qcow2(2), qcow2(), qcow2(header_length=104)):
            with self.subTest(header=bytes(data[:112])):
                image._check_qcow_header(data, len(data))

    def test_non_linux_fails_before_open(self):
        with patch.object(image.sys, "platform", "darwin"), patch.object(image.os, "open") as open_mock:
            with self.assertRaisesRegex(ValueError, "requires Linux O_PATH"):
                image.check_image(Path("/base"), "raw", "0" * 64)
            open_mock.assert_not_called()

    def test_reject_qcow2_dependencies(self):
        end = 112 + 8 + 48
        for offset, encoding, value in (
            (8, ">Q", 400), (16, ">I", 4), (72, ">Q", 1 << 2), (88, ">Q", 1 << 1),
            (end, ">II4s", (0x44415441, 4, b"data")),
            (end, ">II3s", (0xE2792ACA, 3, b"raw")),
        ):
            with self.subTest(offset=offset, value=value):
                data = qcow2()
                values = value if isinstance(value, tuple) else (value,)
                struct.pack_into(encoding, data, offset, *values)
                with self.assertRaises(ValueError):
                    image._check_qcow_header(data, len(data))

    def test_reject_unsupported_or_malformed_qcow2(self):
        for offset, encoding, value in (
            (4, ">I", 4), (20, ">I", 22), (24, ">Q", 0), (24, ">Q", 513),
            (24, ">Q", image.MAX_VIRTUAL_BYTES + 512), (32, ">I", 2),
            (36, ">I", 0), (40, ">Q", 513), (48, ">Q", 1536), (56, ">I", 10),
            (60, ">I", 1), (72, ">Q", 1), (72, ">Q", 2), (72, ">Q", 1 << 3),
            (72, ">Q", 1 << 4), (72, ">Q", 1 << 63),
            (80, ">Q", 2), (96, ">I", 7), (100, ">I", 103), (100, ">I", 512),
            (104, ">Q", 1), (112, ">I", 0xDEADBEEF), (116, ">I", 47),
            (116, ">I", 0xFFFFFFFF), (120, ">B", 3), (121, ">B", 64),
            (168, ">I", 0x6803F857), (172, ">I", 1), (176, ">I", 0x44415441),
        ):
            with self.subTest(offset=offset, value=value):
                data = qcow2()
                struct.pack_into(encoding, data, offset, value)
                with self.assertRaises(ValueError):
                    image._check_qcow_header(data, len(data))
        for length in (71, 103, 511):
            with self.subTest(length=length), self.assertRaisesRegex(ValueError, "truncated"):
                image._check_qcow_header(qcow2()[:length], length)


@unittest.skipUnless(sys.platform == "linux" and hasattr(os, "O_PATH"), "requires Linux O_PATH and procfs")
class CheckImageTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.directory = self.root / "images"
        self.directory.mkdir()
        self.path = self.directory / "base"
        for target in ("subprocess.Popen", "os.system"):
            forbidden = patch(target, side_effect=AssertionError("image inspection started a helper"))
            forbidden.start()
            self.addCleanup(forbidden.stop)

    def check_bytes(self, data, image_format="qcow2"):
        self.path.write_bytes(data)
        return image.check_image(self.path, image_format, hashlib.sha256(data).hexdigest())

    def test_exact_v2_result_for_raw_and_standalone_qcow2(self):
        for image_format, data in (("raw", b"raw disk"), ("qcow2", qcow2())):
            with self.subTest(image_format=image_format):
                self.assertEqual(self.check_bytes(data, image_format), {
                    "format": image_format, "sha256": hashlib.sha256(data).hexdigest(),
                    "backing": None, "external_data": None,
                })

    def test_reject_wrong_digest_or_format(self):
        self.path.write_bytes(b"raw disk")
        for image_format, digest in (("raw", "0" * 64), ("raw", "A" * 64), ("auto", "0" * 64)):
            with self.subTest(image_format=image_format, digest=digest), self.assertRaises(ValueError):
                image.check_image(self.path, image_format, digest)
        with self.assertRaisesRegex(ValueError, "cannot be checked as raw"):
            self.check_bytes(qcow2(), "raw")
        with self.assertRaisesRegex(ValueError, "truncated QCOW2 header"):
            self.check_bytes(b"raw disk")

    def test_reject_qcow2_backing_even_with_matching_pin(self):
        data = qcow2()
        struct.pack_into(">Q", data, 8, 400)
        with self.assertRaisesRegex(ValueError, "backing files are forbidden"):
            self.check_bytes(data)

    def test_reject_symlinks_hard_links_and_special_files(self):
        data = b"raw disk"
        self.path.write_bytes(data)
        digest = hashlib.sha256(data).hexdigest()
        name_link = self.root / "file-link"
        name_link.symlink_to(self.path)
        directory_link = self.root / "directory-link"
        directory_link.symlink_to(self.directory, target_is_directory=True)
        fifo = self.root / "fifo"
        os.mkfifo(fifo)
        for path in (name_link, directory_link / self.path.name, fifo, self.directory,
                     self.directory / ".." / "images" / self.path.name):
            with self.subTest(path=path), self.assertRaises((OSError, ValueError)):
                image.check_image(path, "raw", digest)
        os.link(self.path, self.root / "hard-link")
        with self.assertRaisesRegex(ValueError, "one link"):
            image.check_image(self.path, "raw", digest)

    def test_reject_same_bytes_replacement_between_stat_and_open(self):
        digest = hashlib.sha256(b"raw disk").hexdigest()
        self.path.write_bytes(b"raw disk")
        replacement = self.root / "replacement"
        replacement.write_bytes(b"raw disk")
        real_open = os.open

        def replace_before_open(name, *args, **kwargs):
            if name == self.path.name:
                replacement.replace(self.path)
            return real_open(name, *args, **kwargs)

        with patch.object(image.os, "open", side_effect=replace_before_open):
            with self.assertRaisesRegex(ValueError, "changed before inspection"):
                image.check_image(self.path, "raw", digest)

    def test_symlink_or_fifo_swap_never_opens_for_read(self):
        data = b"raw disk"
        digest = hashlib.sha256(data).hexdigest()
        real_open = os.open
        target = self.root / "target"
        target.write_bytes(data)

        def swap_on_pin(name, flags, *args, **kwargs):
            if name == self.path.name:
                self.assertEqual(flags, os.O_PATH | os.O_NOFOLLOW)
                replacement.replace(self.path)
            self.assertFalse(name.startswith("/proc/self/fd/"), "opened a rejected image for reading")
            return real_open(name, flags, *args, **kwargs)

        for kind in ("symlink", "fifo"):
            with self.subTest(kind=kind):
                self.path.write_bytes(data)
                replacement = self.root / kind
                if kind == "symlink":
                    replacement.symlink_to(target)
                else:
                    os.mkfifo(replacement)
                with patch.object(image.os, "open", side_effect=swap_on_pin):
                    with self.assertRaisesRegex(ValueError, "changed before inspection"):
                        image.check_image(self.path, "raw", digest)
                self.path.unlink()

    def test_ownership_checked_before_read_open(self):
        data = b"raw disk"
        self.path.write_bytes(data)
        with patch.object(image.os, "getuid", return_value=os.getuid() + 1):
            with patch.object(image.os, "open", wraps=os.open) as open_mock:
                with self.assertRaisesRegex(ValueError, "must be an owned"):
                    image.check_image(self.path, "raw", hashlib.sha256(data).hexdigest())
                self.assertFalse(any(call.args[0].startswith("/proc/self/fd/") for call in open_mock.call_args_list))

    def test_reject_namespace_or_file_changes_during_inspection(self):
        data = qcow2()
        digest = hashlib.sha256(data).hexdigest()

        def change_parent():
            self.directory.rename(self.root / "moved")
            self.directory.mkdir()
            self.path.write_bytes(data)

        def add_link():
            os.link(self.path, self.root / "new-link")

        def change_mtime():
            info = self.path.stat()
            os.utime(self.path, ns=(info.st_atime_ns, info.st_mtime_ns + 1_000_000_000))

        for change, message in ((add_link, "path changed"), (change_mtime, "path changed"),
                                (change_parent, "directory changed")):
            with self.subTest(change=change.__name__):
                self.path.write_bytes(data)
                real_check = image._check_qcow_header

                def change_after_read(*args):
                    change()
                    real_check(*args)

                with patch.object(image, "_check_qcow_header", side_effect=change_after_read):
                    with self.assertRaisesRegex(ValueError, message):
                        image.check_image(self.path, "qcow2", digest)
                (self.root / "new-link").unlink(missing_ok=True)
