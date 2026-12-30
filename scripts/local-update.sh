#!/bin/bash
# Local update. Preserves rqlite data and credentials.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export BRIDGE_DEPLOY_PROFILE=local
exec bash "$SCRIPT_DIR/deploy.sh" update --profile local "$@"
