#!/usr/bin/env python3
"""The SHA-256 pins that hack/*.py hold of other files of hack/.

regen_pins.py rewrite ROOT              writes the pins from the files of the tree.
regen_pins.py merge BASE OURS THEIRS    merge driver: two different pins are no conflict.
"""
import hashlib
import re
import subprocess
import sys
from pathlib import Path

# "hack/x.sh": ("100755", "<pin>")
HARNESS = re.compile(r'"(hack/[^"]+)": \("100(?:644|755)", "([0-9a-f]{64})"\)')
# Path("x.py"): "<pin>"
GUEST_FILE = re.compile(r'Path\("([^"]+)"\): "([0-9a-f]{64})"')
# X = "x.sh" or X = Path("x.sh"), with X_SHA256 = "<pin>"
NAMED = re.compile(r'^(\w+)_SHA256 = "([0-9a-f]{64})"$', re.MULTILINE)


def pins(text):
    """Return {file: the span of its pin}."""
    found = {}
    for pattern, prefix in ((HARNESS, ""), (GUEST_FILE, "hack/")):
        for match in pattern.finditer(text):
            found[prefix + match[1]] = match.span(2)
    for match in NAMED.finditer(text):
        name = re.search(rf'^{match[1]} = (?:Path\()?"([^"]+)"', text, re.MULTILINE)
        if name:
            found["hack/" + name[1]] = match.span(2)
    return found


def replace(text, values):
    """Put the pin of values[key] at every pin that text has under that key."""
    spans = sorted(((span, values[key]) for key, span in pins(text).items() if key in values), reverse=True)
    for (start, end), value in spans:
        text = text[:start] + value + text[end:]
    return text


def rewrite(root):
    root = Path(root)
    for path in sorted(root.glob("hack/*.py")):
        if path.name.startswith("test_"):
            continue
        text = path.read_text(encoding="utf-8")
        values = {}
        for key, (start, end) in pins(text).items():
            values[key] = hashlib.sha256((root / key).read_bytes()).hexdigest()
            if values[key] != text[start:end]:
                name = path.relative_to(root)
                print(f"regen: pin {key} in {name} {text[start:end][:8]} -> {values[key][:8]}")
        new = replace(text, values)
        if new != text:
            path.write_text(new, encoding="utf-8")
    return 0


def merge(base, ours, theirs):
    text = Path(ours).read_text(encoding="utf-8")
    values = {key: text[start:end] for key, (start, end) in pins(text).items()}
    for side in (base, theirs):
        Path(side).write_text(replace(Path(side).read_text(encoding="utf-8"), values), encoding="utf-8")
    done = subprocess.run(["git", "merge-file", "-L", "ours", "-L", "base", "-L", "theirs", ours, base, theirs])
    return min(done.returncode, 1)


if __name__ == "__main__":
    command, *args = sys.argv[1:]
    sys.exit({"rewrite": rewrite, "merge": merge}[command](*args))
