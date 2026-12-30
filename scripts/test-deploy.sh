#!/bin/bash
# Test VPS first install. Refuses an Arkfile host.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BRIDGE_DEPLOY_PROFILE=test
exec bash "$SCRIPT_DIR/deploy.sh" install --profile test "$@"
