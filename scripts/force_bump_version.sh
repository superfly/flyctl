#!/usr/bin/env bash

set -euo pipefail

if [[ ${1:-patch} != "patch" ]]; then
  echo "Only patch releases are supported by the trusted release workflow." >&2
  exit 1
fi

gh workflow run auto-release.yml --repo superfly/flyctl --ref master
echo "Requested a flyctl release from master."
