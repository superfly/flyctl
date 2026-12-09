"""Partition every Go test across runtime-balanced macOS shards."""

import re
import subprocess
import sys


PREFIX = "github.com/superfly/flyctl/"
DEPLOY_PACKAGE = PREFIX + "internal/command/deploy"
PACKAGE_SECONDS = {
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
DEPLOY_SECONDS = {
    "TestRecoveryRetainsSuccessfulReplacement": 12,
    "TestCreateReleaseCommandMachine": 6,
    "TestRunReleaseCommandStartTimeout": 3,
    "TestUpdateMachineWChecksAcceptsPreservedStoppedUpdate": 2,
    "TestDeploy": 2,
    "TestUpdateMachineInPlaceRetriesTransientFailures": 2,
    "TestWarnAboutIncorrectListenAddress_WaitsForSlowBind": 2,
    "TestWarnAboutIncorrectListenAddress_HonorsGracePeriod": 2,
    "TestDeployWithStoppedBlueMachinesEnforcesHealthChecks": 2,
    "TestWarnAboutIncorrectListenAddress_StalledReadAfterSnapshot": 2,
    "TestWaitForReplacingMachinesToSettle": 2,
    "TestUpdateMachinesWithNewMachine": 2,
    "TestUpdateMachines": 2,
    "TestRollingSiblingCancellationDoesNotReplayLaunch": 2,
    "TestBlueGreenAbortsWhenGreenChecksFailAfterConfigChange": 2,
}


def balance(items, count, seconds):
    shards = [[] for _ in range(count)]
    totals = [0] * count
    for item in sorted(items, key=lambda value: (-seconds.get(value, 1), value)):
        index = min(range(count), key=totals.__getitem__)
        shards[index].append(item)
        totals[index] += seconds.get(item, 1)
    return shards


def package_partition(packages):
    remaining = [package for package in packages if package != DEPLOY_PACKAGE]
    weights = {
        package: PACKAGE_SECONDS.get(package.removeprefix(PREFIX), 1)
        for package in remaining
    }
    return balance(remaining, 4, weights)


def deploy_partition():
    output = subprocess.check_output(
        ["go", "test", "-list", ".", DEPLOY_PACKAGE], text=True
    ).splitlines()
    tests = [name for name in output if re.match(r"^(Test|Example|Fuzz)", name)]
    if not tests:
        raise ValueError("deploy package has no tests")
    return balance(tests, 2, DEPLOY_SECONDS)


if __name__ == "__main__":
    index, count = map(int, sys.argv[1:])
    if count != 6 or not 1 <= index <= count:
        sys.exit("invalid macOS shard")

    if index <= 2:
        selected = deploy_partition()[index - 1]
        pattern = "^(?:" + "|".join(map(re.escape, selected)) + ")$"
        command = ["go", "test", "-run", pattern, DEPLOY_PACKAGE]
    else:
        packages = subprocess.check_output(["go", "list", "./..."], text=True).splitlines()
        selected = package_partition(packages)[index - 3]
        command = ["go", "test", "-run=", *selected]

    if not selected:
        sys.exit("empty macOS shard")
    sys.exit(subprocess.call(command))
