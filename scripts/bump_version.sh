#!/usr/bin/env bash

set -euo pipefail

case $# in
  0) ;;
  1)
    if [[ $1 != "patch" ]]; then
      echo "Only patch releases are supported by the trusted release workflow." >&2
      exit 1
    fi
    ;;
  *)
    echo "Prereleases are not supported by the trusted release workflow." >&2
    exit 1
    ;;
esac

read -p "Request a patch release from master? " -n 1 -r
echo
if [[ $REPLY =~ ^[Yy]$ ]]; then
  gh workflow run auto-release.yml --repo superfly/flyctl --ref master
  echo "Requested a flyctl release from master."
fi
