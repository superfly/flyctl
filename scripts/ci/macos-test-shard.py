"""Partition every Go package across runtime-balanced macOS test shards."""

import subprocess
import sys


PREFIX = "github.com/superfly/flyctl/"
DEPLOY_PACKAGE = PREFIX + "internal/command/deploy"


def partition(packages, count):
    if count != 2 or DEPLOY_PACKAGE not in packages:
        raise ValueError("macOS package partition requires two shards and the deploy package")

    # Go runs package tests concurrently. The deploy package is slower than
    # every other package combined on hosted macOS, so give it a runner and
    # let the second runner schedule all remaining packages concurrently.
    return [[DEPLOY_PACKAGE], sorted(package for package in packages if package != DEPLOY_PACKAGE)]


if __name__ == "__main__":
    index, count = map(int, sys.argv[1:])
    if count != 2 or not 1 <= index <= count:
        sys.exit("invalid macOS shard")
    packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
    selected = partition(packages, count)[index - 1]
    if not selected:
        sys.exit("empty macOS shard")
    sys.exit(subprocess.call(["go", "test", "-run=", *selected]))
