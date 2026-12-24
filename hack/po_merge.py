#!/usr/bin/env python3
"""Merge driver for .po catalogues: po_merge.py BASE OURS THEIRS writes the result to OURS.

The entries merge by msgctxt and msgid. The order of ours stays, and so does its header.
"""
import ast
import sys
from pathlib import Path


def entries(path):
    """Return {(msgctxt, msgid): block} in the order of the file."""
    result = {}
    for block in Path(path).read_text(encoding="utf-8").split("\n\n"):
        block = block.strip("\n")
        if not block:
            continue
        key, field = {"msgctxt": "", "msgid": ""}, None
        for line in block.splitlines():
            if line.startswith('"'):
                text = line
            else:
                field, _, text = line.partition(" ")
            if field in key:
                key[field] += ast.literal_eval(text)
        key = (key["msgctxt"], key["msgid"])
        if key in result:
            raise SystemExit(f"{path}: msgid {key[1]!r} is there twice")
        result[key] = block
    return result


def merge(base, ours, theirs):
    """Return the merged blocks and whether two sides changed one entry differently."""
    header = ("", "")
    merged, conflict = {}, False
    for key in ours.keys() | theirs.keys():
        old, mine, new = base.get(key), ours.get(key), theirs.get(key)
        if mine == new or new == old or key == header and mine is not None:
            merged[key] = mine
        elif mine == old:
            merged[key] = new
        else:
            conflict = True
            merged[key] = "\n".join(filter(None, ("<<<<<<< ours", mine, "=======", new, ">>>>>>> theirs")))
    order = list(ours)
    previous = None
    for key in theirs:
        if key not in ours:
            order.insert(order.index(previous) + 1 if previous is not None else 0, key)
        previous = key
    return [merged[key] for key in order if merged[key] is not None], conflict


def main(base, ours, theirs):
    blocks, conflict = merge(entries(base), entries(ours), entries(theirs))
    Path(ours).write_text("\n\n".join(blocks) + "\n", encoding="utf-8")
    return int(conflict)


if __name__ == "__main__":
    sys.exit(main(*sys.argv[1:]))
