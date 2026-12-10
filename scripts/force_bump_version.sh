#!/usr/bin/env bash

set -euo pipefail

bump=${1:-patch}

BRANCH="$(git rev-parse --abbrev-ref HEAD)"
if [[ "$BRANCH" != "master" ]]; then
  echo "Error: releases must be dispatched from master."
  exit 1
fi

git fetch
if [[ "$(git rev-parse HEAD 2>&1)" != "$(git rev-parse '@{u}' 2>&1)" ]]; then
  echo "Error: master is not up to date with its upstream branch."
  exit 1
fi

dir="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"

previous_version="$("$dir"/../scripts/version.sh -s)"

prerelversion=$("$dir"/../scripts/semver get prerel "$previous_version")
if [[ $prerelversion == "" ]]; then
  new_version=$("$dir"/../scripts/semver bump "$bump" "$previous_version")
else
  new_version=${previous_version//-$prerelversion/}
fi

new_version="v$new_version"

echo "Bumping version from v${previous_version} to ${new_version}"

release_sha=$(git rev-parse HEAD)
command -v gh >/dev/null || { echo "Error: gh is required to start the release workflow."; exit 1; }
gh auth status --active --hostname github.com >/dev/null
gh workflow run publish-release.yml --ref master \
  -f "release_tag=${new_version}" \
  -f "release_sha=${release_sha}"
