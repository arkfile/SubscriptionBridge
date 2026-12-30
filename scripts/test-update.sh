#!/bin/bash
# Test VPS update. Refuses an Arkfile host. Preserves rqlite data and credentials.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BRIDGE_DEPLOY_PROFILE=test
exec bash "$SCRIPT_DIR/deploy.sh" update --profile test "$@"
