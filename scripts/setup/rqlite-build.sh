#!/bin/bash
# Build pinned rqlite from source and install rqlited/rqlite.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=build-config.sh
source "$SCRIPT_DIR/build-config.sh"

FORCE=false
if [ "${1:-}" = "--force-rebuild-rqlite" ]; then
    FORCE=true
fi

CACHE_DIR="${SUBSCRIPTION_BRIDGE_RQLITE_CACHE:-/var/cache/subscription-bridge-rqlite-build}"
SOURCE_DIR="$CACHE_DIR/rqlite-source"
BUILD_DIR="$CACHE_DIR/rqlite-build"

installed_ok() {
    if [ "$FORCE" = true ]; then
        return 1
    fi
    if [ -x /usr/local/bin/rqlited ] && /usr/local/bin/rqlited -version 2>/dev/null | grep -q "$RQLITE_EXPECTED_COMMIT"; then
        return 0
    fi
    return 1
}

if installed_ok; then
    echo "rqlited already matches pin $RQLITE_VERSION ($RQLITE_EXPECTED_COMMIT)"
    exit 0
fi

mkdir -p "$CACHE_DIR" "$BUILD_DIR"
if [ ! -d "$SOURCE_DIR/.git" ]; then
    rm -rf "$SOURCE_DIR"
    git clone --branch "v${RQLITE_VERSION}" --depth 1 https://github.com/rqlite/rqlite.git "$SOURCE_DIR"
fi
origin=$(git -C "$SOURCE_DIR" remote get-url origin)
case "$origin" in
    https://github.com/rqlite/rqlite|https://github.com/rqlite/rqlite.git|git@github.com:rqlite/rqlite.git) ;;
    *)
        echo "Unexpected rqlite origin: $origin" >&2
        exit 1
        ;;
esac
commit=$(git -C "$SOURCE_DIR" rev-parse HEAD)
if [ "$commit" != "$RQLITE_EXPECTED_COMMIT" ]; then
    echo "rqlite commit $commit does not match pin $RQLITE_EXPECTED_COMMIT" >&2
    exit 1
fi

export PATH="/usr/local/go/bin:$PATH"
(
    cd "$SOURCE_DIR"
    CGO_ENABLED=0 go build -trimpath -o "$BUILD_DIR/rqlited" ./cmd/rqlited
    CGO_ENABLED=0 go build -trimpath -o "$BUILD_DIR/rqlite" ./cmd/rqlite
)
install -m 755 "$BUILD_DIR/rqlited" /usr/local/bin/rqlited
install -m 755 "$BUILD_DIR/rqlite" /usr/local/bin/rqlite
echo "Installed rqlite $RQLITE_VERSION"
