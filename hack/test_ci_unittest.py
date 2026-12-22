import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

RUNNER = Path(__file__).resolve().parent / "ci_unittest.py"
PASS = """
import unittest
class Alone(unittest.TestCase):
    def test_a(self): pass
    def test_b(self): pass
    @unittest.skip("not here")
    def test_c(self): pass
class Together(unittest.TestCase):
    @classmethod
    def setUpClass(cls): cls.seen = []
    def test_1(self): self.seen.append(1)
    def test_2(self): self.assertEqual(self.seen, [1])
"""


class UnittestRunnerTest(unittest.TestCase):
    def run_with(self, **files):
        with tempfile.TemporaryDirectory() as tmp:
            for name, text in files.items():
                (Path(tmp) / f"{name}.py").write_text(text)
            return subprocess.run([sys.executable, str(RUNNER), tmp], capture_output=True, text=True, timeout=60)

    def test_runs_every_test_once_and_keeps_fixture_classes_together(self):
        result = self.run_with(test_ci_a=PASS, test_other="raise SystemExit(3)")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Ran 5 of 5 tests", result.stdout)
        self.assertIn("1 skipped", result.stdout)

    def test_fails_on_a_failed_test_a_broken_import_and_no_tests(self):
        bad = "import unittest\nclass Bad(unittest.TestCase):\n    def test_x(self): self.fail('broken promise')\n"
        result = self.run_with(test_ci_a=PASS, test_ci_b=bad)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("broken promise", result.stdout)
        self.assertIn("failed: test_ci_b.Bad.test_x", result.stderr)
        self.assertNotEqual(self.run_with(test_ci_a=PASS, test_ci_b="import missing_module").returncode, 0)
        self.assertNotEqual(self.run_with(test_other="").returncode, 0)

    def test_fails_when_a_worker_dies(self):
        dies = "import os, unittest\nclass Dies(unittest.TestCase):\n    def test_x(self): os._exit(3)\n"
        result = self.run_with(test_ci_a=PASS, test_ci_b=dies)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("BrokenProcessPool", result.stderr)


if __name__ == "__main__":
    unittest.main()
