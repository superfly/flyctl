#!/usr/bin/env bash

set -euo pipefail

echo "Forced releases are not supported. Run scripts/bump_version.sh to request a trusted patch release." >&2
exit 1
