#!/bin/bash
# Local/LAN first install. May colocate with Arkfile, but uses the bridge's own rqlite.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BRIDGE_DEPLOY_PROFILE=local
exec bash "$SCRIPT_DIR/deploy.sh" install --profile local "$@"
