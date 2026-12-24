#!/usr/bin/env python3
"""Merge driver for docs: where both sides changed the same place, ours stays and theirs follows.

doc_merge.py BASE OURS THEIRS    writes the result to OURS.

git's own union driver also moves lines that both sides hold, such as a code fence or
the head of a table, out of the conflict. Two new sections then end up inside each other.
"""
import subprocess
import sys
from pathlib import Path

# Longer than any line of a doc, so no text is taken for a marker.
SIZE = 64


def merge(base, ours, theirs):
    # With --diff3 git keeps every side of a conflict whole.
    done = subprocess.run(
        ["git", "merge-file", "-p", "--diff3", f"--marker-size={SIZE}", ours, base, theirs], stdout=subprocess.PIPE,
    )
    # The exit code counts the conflicts, up to 127. Above that the merge failed.
    if not 0 <= done.returncode <= 127:
        return 1
    # Each marker and the part that it opens.
    step = {None: (b"<", "ours"), "ours": (b"|", "base"), "base": (b"=", "theirs"), "theirs": (b">", None)}
    part, kept = None, []
    for line in done.stdout.splitlines(keepends=True):
        marker, after = step[part]
        if line.startswith(marker * SIZE):
            part = after
        elif part != "base":
            kept.append(line)
    Path(ours).write_bytes(b"".join(kept))
    return 0


if __name__ == "__main__":
    sys.exit(merge(*sys.argv[1:]))
