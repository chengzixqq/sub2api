#!/usr/bin/env python3
"""Report files changed both in the current fork and between upstream revisions."""

import argparse
import subprocess
import sys


def changed_files(old, new):
    result = subprocess.run(
        ["git", "diff", "--numstat", "-z", "--no-renames", old, new, "--"],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
    )
    changes = {}
    for entry in result.stdout.split(b"\0"):
        if not entry:
            continue
        added, deleted, path = entry.split(b"\t", 2)
        name = path.decode("utf-8", errors="surrogateescape")
        if added == b"-" or deleted == b"-":
            changes[name] = None
        else:
            changes[name] = (int(added), int(deleted))
    return changes


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("old_upstream")
    parser.add_argument("new_upstream")
    args = parser.parse_args()
    try:
        fork = changed_files(args.old_upstream, "HEAD")
        upstream = changed_files(args.old_upstream, args.new_upstream)
    except subprocess.CalledProcessError as exc:
        print("git diff failed: " + exc.stderr.decode(errors="replace").strip(), file=sys.stderr)
        return 2

    def risk(path):
        left, right = fork[path], upstream[path]
        if left is None or right is None:
            return (1, 0, path)
        return (0, -(sum(left) + sum(right)), path)

    def count(value):
        if value is None:
            return "binary"
        return f"{value[0]}/{value[1]}"

    print("Fork +/-\tUpstream +/-\tFile")
    for path in sorted(fork.keys() & upstream.keys(), key=risk):
        print(f"{count(fork[path])}\t{count(upstream[path])}\t{path!r}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
