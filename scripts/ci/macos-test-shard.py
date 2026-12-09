"""Partition every Go package across runtime-balanced macOS test shards."""

import subprocess
import sys


# Approximate seconds from the macOS benchmark on PR 5897.
SECONDS = {
    "internal/command/deploy": 47,
    "internal/command/sprites": 12,
    "internal/build/imgsrc": 11,
    "internal/command/launch": 6,
    "internal/command/root": 5,
    "internal/command/auth": 4,
    "internal/config": 4,
    "internal/wireguard": 3,
    "internal/command/auth/webauth": 2,
    "internal/command/setup": 2,
    "internal/command/ssh": 2,
    "agent": 2,
}
PREFIX = "github.com/superfly/flyctl/"


def partition(packages, count):
    shards = [[] for _ in range(count)]
    totals = [0] * count

    def weight(package):
        return SECONDS.get(package.removeprefix(PREFIX), 1)

    for package in sorted(packages, key=lambda item: (-weight(item), item)):
        index = min(range(count), key=totals.__getitem__)
        shards[index].append(package)
        totals[index] += weight(package)
    return shards


if __name__ == "__main__":
    index, count = map(int, sys.argv[1:])
    if not 1 <= index <= count:
        sys.exit("invalid macOS shard")
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    selected = partition(packages, count)[index - 1]
    if not selected:
        sys.exit("empty macOS shard")
    sys.exit(subprocess.call(["go", "test", "-run=", *selected]))
