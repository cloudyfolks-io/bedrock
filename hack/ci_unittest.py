#!/usr/bin/env python3
"""Run the hack/test_ci_*.py tests, as many at a time as there are CPUs.

A test runs alone in a worker process. A class with class or module fixtures stays together.
"""
import collections
import concurrent.futures
import io
import os
import sys
import time
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path

HACK = Path(__file__).resolve().parent


def leaves(suite):
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            yield from leaves(item)
        else:
            yield item


def plan(directory):
    """Return the names to run and the number of tests behind each name."""
    loader = unittest.TestLoader()
    tests = list(leaves(loader.discover(str(directory), "test_ci_*.py", str(directory))))
    if loader.errors:
        raise SystemExit("\n".join(loader.errors))
    if not tests:
        raise SystemExit(f"no tests in {directory}/test_ci_*.py")
    units = collections.Counter()
    for test in tests:
        cls = type(test)
        fixtures = (
            cls.setUpClass.__func__ is not unittest.TestCase.setUpClass.__func__
            or cls.tearDownClass.__func__ is not unittest.TestCase.tearDownClass.__func__
            or hasattr(sys.modules[cls.__module__], "setUpModule")
            or hasattr(sys.modules[cls.__module__], "tearDownModule")
        )
        units[f"{cls.__module__}.{cls.__qualname__}" if fixtures else test.id()] += 1
    return units


def run(name):
    started = time.monotonic()
    output = io.StringIO()
    with redirect_stdout(output), redirect_stderr(output):
        suite = unittest.defaultTestLoader.loadTestsFromName(name)
        result = unittest.TextTestRunner(output, verbosity=2).run(suite)
    return name, result.testsRun, len(result.skipped), result.wasSuccessful(), output.getvalue(), time.monotonic() - started


def main(directory=HACK):
    directory = Path(directory).resolve()
    sys.path.insert(0, str(directory))
    units = plan(directory)
    started, count, skipped, failed, times = time.monotonic(), 0, 0, [], []
    # Unlike multiprocessing.Pool, this one raises an error when a worker dies, and does not wait forever.
    with concurrent.futures.ProcessPoolExecutor(os.cpu_count(), initializer=sys.path.insert, initargs=(0, str(directory))) as pool:
        for done in concurrent.futures.as_completed([pool.submit(run, name) for name in units]):
            name, ran, skips, passed, output, seconds = done.result()
            count, skipped = count + ran, skipped + skips
            times.append((seconds, name))
            if not passed or ran != units[name]:
                failed.append(name)
                print(f"FAIL {name}: ran {ran} of {units[name]}\n{output}", flush=True)
    for seconds, name in sorted(times, reverse=True)[:10]:
        print(f"{seconds:6.1f}s {name}")
    print(f"Ran {count} of {sum(units.values())} tests in {time.monotonic() - started:.1f}s, {skipped} skipped")
    if failed or count != sum(units.values()):
        raise SystemExit("failed: " + " ".join(sorted(failed)))


if __name__ == "__main__":
    main(*sys.argv[1:])
