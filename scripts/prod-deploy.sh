#!/bin/bash
# Production VPS first install. Refuses an Arkfile host.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BRIDGE_DEPLOY_PROFILE=prod
exec bash "$SCRIPT_DIR/deploy.sh" install --profile prod "$@"
