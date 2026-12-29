"""Partition every Go package across runtime-balanced macOS test shards."""

import subprocess
import sys


PREFIX = "github.com/superfly/flyctl/"
DEPLOY_PACKAGE = PREFIX + "internal/command/deploy"
SECONDS = {
    "internal/build/imgsrc": 57,
    "wg": 26,
    "internal/command/sprites": 12,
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


def partition(packages, count):
    if count != 4 or DEPLOY_PACKAGE not in packages:
        raise ValueError("macOS package partition requires four shards and the deploy package")

    # Go runs package tests concurrently. Give the dominant deploy package a
    # runner and balance the remaining packages across three more runners.
    shards = [[], [], []]
    totals = [0, 0, 0]
    remaining = [package for package in packages if package != DEPLOY_PACKAGE]
    for package in sorted(
        remaining,
        key=lambda item: (-SECONDS.get(item.removeprefix(PREFIX), 1), item),
    ):
        index = min(range(3), key=totals.__getitem__)
        shards[index].append(package)
        totals[index] += SECONDS.get(package.removeprefix(PREFIX), 1)
    return [[DEPLOY_PACKAGE], *shards]


if __name__ == "__main__":
    index, count = map(int, sys.argv[1:])
    if count != 4 or not 1 <= index <= count:
        sys.exit("invalid macOS shard")
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    selected = partition(packages, count)[index - 1]
    if not selected:
        sys.exit("empty macOS shard")
    sys.exit(subprocess.call(["go", "test", "-run=", *selected]))
