# Shared deploy helpers for Subscription Bridge.
# shellcheck shell=bash

detect_arkfile_host() {
    local markers=()
    [ -d /opt/arkfile ] && markers+=("/opt/arkfile")
    [ -f /opt/arkfile/etc/secrets.env ] && markers+=("/opt/arkfile/etc/secrets.env")
    if systemctl list-unit-files arkfile.service >/dev/null 2>&1 && systemctl cat arkfile.service >/dev/null 2>&1; then
        markers+=("arkfile.service")
    fi
    if systemctl cat rqlite.service >/dev/null 2>&1; then
        if systemctl cat rqlite.service | grep -q /opt/arkfile; then
            markers+=("rqlite.service pointing at /opt/arkfile")
        fi
    fi
    getent passwd arkfile >/dev/null 2>&1 && markers+=("arkfile user")
    getent group arkfile >/dev/null 2>&1 && markers+=("arkfile group")
    if command -v ss >/dev/null 2>&1; then
        ss -ltn 2>/dev/null | grep -q '127.0.0.1:8443' && markers+=("127.0.0.1:8443")
        ss -ltn 2>/dev/null | grep -q '127.0.0.1:8080' && markers+=("127.0.0.1:8080")
        if ss -ltn 2>/dev/null | grep -Eq '127.0.0.1:4001|127.0.0.1:4002'; then
            if [ "${#markers[@]}" -gt 0 ]; then
                markers+=("Arkfile rqlite loopback ports")
            fi
        fi
    fi
    if [ "${#markers[@]}" -gt 0 ]; then
        printf '%s\n' "${markers[@]}"
        return 0
    fi
    return 1
}

# Refuse production or test VPS installs on a host that looks like Arkfile.
guard_against_arkfile_host() {
    local profile="${1:-prod}"
    if [ "$profile" = local ]; then
        return 0
    fi
    local found
    if found=$(detect_arkfile_host); then
        echo "Refusing ${profile} deploy: this host appears to run Arkfile:" >&2
        printf '  %s\n' "$found" >&2
        echo "Subscription Bridge and Arkfile must not share a production or test VPS." >&2
        exit 1
    fi
}

# Wait until authenticated rqlite /status reports ready.
wait_for_rqlite_ready() {
    local url="$1"
    local user="$2"
    local password="$3"
    local cfg
    cfg=$(mktemp)
    chmod 600 "$cfg"
    cat > "$cfg" <<EOF
user = "${user}:${password}"
url = "${url}/status"
silent
show-error
fail
EOF
    local i
    for i in $(seq 1 40); do
        if curl --config "$cfg" | grep -q '"ready":true'; then
            rm -f "$cfg"
            return 0
        fi
        sleep 0.5
    done
    rm -f "$cfg"
    return 1
}
