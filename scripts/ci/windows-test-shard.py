"""Partition the packages selected by go test ./... on the current Windows runner."""
import subprocess
import sys

# Approximate seconds from the unsharded Windows benchmark on PR 5895.
SECONDS = {
    "internal/command/deploy": 47, "wg": 20, "internal/command/sprites": 14,
    "internal/build/imgsrc": 13, "internal/command/auth": 9,
    "internal/command/launch": 7, "internal/command/root": 7,
    "internal/machine": 6, "internal/command/setup": 5,
    "internal/command/mpg/v2": 5, "internal/command/auth/webauth": 5,
    "internal/config": 5, "internal/wireguard": 4,
}
PREFIX = "github.com/superfly/flyctl/"


def partition(packages, count):
    shards = [[] for _ in range(count)]
    totals = [0] * count
    def weight(package):
        return SECONDS.get(package.removeprefix(PREFIX), 1)

    for package in sorted(packages, key=lambda p: (-weight(p), p)):
        index = min(range(count), key=totals.__getitem__)
        shards[index].append(package)
        totals[index] += weight(package)
    return shards


if __name__ == "__main__":
    index, count = map(int, sys.argv[1:])
    if not 1 <= index <= count:
        sys.exit("invalid Windows shard")
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    selected = partition(packages, count)[index - 1]
    if not selected:
        sys.exit("empty Windows shard")
    sys.exit(subprocess.call(["go", "test", "-run=", *selected]))
