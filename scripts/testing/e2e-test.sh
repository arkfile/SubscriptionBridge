#!/bin/bash
# Local process e2e for Subscription Bridge.
# Runs only as the developer, refuses root, and writes solely under /tmp.

set -euo pipefail

SCRIPT_NAME="e2e-test.sh"
if [ "$(id -u)" -eq 0 ]; then
    echo "[X] ${SCRIPT_NAME} must run as your regular user, not root." >&2
    echo "    Run: bash scripts/testing/${SCRIPT_NAME}" >&2
    exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
WORK_DIR="${SUBSCRIPTION_BRIDGE_E2E_DIR:-/tmp/subscription-bridge-e2e}"

if [ -d "$WORK_DIR" ]; then
    owner_uid="$(stat -c '%u' "$WORK_DIR" 2>/dev/null || stat -f '%u' "$WORK_DIR")"
    if [ "$owner_uid" != "$(id -u)" ]; then
        echo "[X] $WORK_DIR is owned by uid $owner_uid, not by you." >&2
        echo "    Remove it and re-run as your regular user." >&2
        exit 1
    fi
fi

umask 077
rm -rf "$WORK_DIR"
mkdir -p "$WORK_DIR"/{bin,rqlite,logs}
chmod 700 "$WORK_DIR"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
NC='\033[0m'

PASS_COUNT=0
FAIL_COUNT=0
declare -a TEST_ORDER=()
declare -A TEST_RESULTS=()

RQLITE_PID=""
BRIDGE_PID=""
CONSUMER_PID=""

# Record one named assertion.
record() {
    local name="$1"
    local result="$2"
    TEST_ORDER+=("$name")
    TEST_RESULTS["$name"]="$result"
    if [ "$result" = PASS ]; then
        PASS_COUNT=$((PASS_COUNT + 1))
        echo -e "${GREEN}[OK]${NC} $name"
    else
        FAIL_COUNT=$((FAIL_COUNT + 1))
        echo -e "${RED}[X]${NC} $name"
    fi
}

# Fail the current assertion with a message.
fail_test() {
    local name="$1"
    local detail="$2"
    echo -e "${YELLOW}    ${detail}${NC}"
    record "$name" FAIL
}

# Stop background processes started by this script.
cleanup() {
    for pid in "$BRIDGE_PID" "$CONSUMER_PID" "$RQLITE_PID"; do
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
        fi
    done
}
trap cleanup EXIT

# Return success if a TCP port is free on loopback.
port_free() {
    local port="$1"
    if command -v ss >/dev/null 2>&1; then
        ! ss -ltn | grep -q "127.0.0.1:${port} "
        return
    fi
    ! curl -s --connect-timeout 0.2 "http://127.0.0.1:${port}/" >/dev/null 2>&1
}

# Pick an unused loopback port starting at the preferred value.
pick_port() {
    local port="$1"
    while ! port_free "$port"; do
        port=$((port + 1))
    done
    printf '%s\n' "$port"
}

# Find a Go toolchain.
find_go() {
    local candidate
    for candidate in "$(command -v go 2>/dev/null || true)" /usr/local/go/bin/go /usr/local/bin/go; do
        if [ -n "$candidate" ] && [ -x "$candidate" ]; then
            printf '%s\n' "$candidate"
            return 0
        fi
    done
    return 1
}

# Wait until an HTTP URL responds.
wait_http() {
    local url="$1"
    local i
    for i in $(seq 1 50); do
        if curl -sf --connect-timeout 0.3 "$url" >/dev/null 2>&1; then
            return 0
        fi
        sleep 0.2
    done
    return 1
}

# Wait until authenticated rqlite reports ready, without putting the password on argv.
wait_rqlite() {
    local cfg="$WORK_DIR/rqlite-curl.cfg"
    local i
    for i in $(seq 1 50); do
        if curl --config "$cfg" 2>/dev/null | grep -q '"ready":true'; then
            return 0
        fi
        sleep 0.2
    done
    return 1
}

# Start the production bridge process with the current environment.
start_bridge() {
    "$WORK_DIR/bin/bridge" >>"$WORK_DIR/logs/bridge.log" 2>&1 &
    BRIDGE_PID=$!
    wait_http "$BRIDGE_URL/health"
}

# Stop the production bridge process.
stop_bridge() {
    if [ -n "$BRIDGE_PID" ] && kill -0 "$BRIDGE_PID" 2>/dev/null; then
        kill "$BRIDGE_PID" 2>/dev/null || true
        wait "$BRIDGE_PID" 2>/dev/null || true
    fi
    BRIDGE_PID=""
}

# Count recorded consumer callbacks.
callback_count() {
    curl -sf "$CONSUMER_URL/callbacks" | jq 'length'
}

# Return the latest recorded callback JSON object.
latest_callback() {
    curl -sf "$CONSUMER_URL/callbacks" | jq '.[-1]'
}

echo -e "${CYAN}Subscription Bridge local e2e${NC}"
echo "Work directory: $WORK_DIR"

GO_BIN="$(find_go)" || {
    echo "[X] Go compiler not found" >&2
    exit 1
}
if ! command -v rqlited >/dev/null 2>&1; then
    echo "[X] rqlited not found on PATH" >&2
    exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
    echo "[X] jq is required" >&2
    exit 1
fi

RQLITE_HTTP_PORT="$(pick_port 14101)"
RQLITE_RAFT_PORT="$(pick_port $((RQLITE_HTTP_PORT + 1)))"
BRIDGE_PORT="$(pick_port 18787)"
CONSUMER_PORT="$(pick_port 18788)"

BRIDGE_URL="http://127.0.0.1:${BRIDGE_PORT}"
CONSUMER_URL="http://127.0.0.1:${CONSUMER_PORT}"
PAIRING_ROOT="$(openssl rand -hex 32)"
RQLITE_PASSWORD="$(openssl rand -hex 32)"
ADYEN_KEY="$(openssl rand -hex 32)"

export BRIDGE_PUBLIC_URL="$BRIDGE_URL"
export CONSUMER_WEBHOOK_URL="${CONSUMER_URL}/webhook"
export BRIDGE_CONSUMER_PAIRING_ROOT="$PAIRING_ROOT"
export BRIDGE_LISTEN="127.0.0.1:${BRIDGE_PORT}"
export BRIDGE_PLANS_PATH="$WORK_DIR/plans.yaml"
export BRIDGE_RQLITE_URL="http://127.0.0.1:${RQLITE_HTTP_PORT}"
export BRIDGE_RQLITE_USERNAME="bridge-e2e"
export BRIDGE_RQLITE_PASSWORD="$RQLITE_PASSWORD"
export BRIDGE_RQLITE_CONSISTENCY="linearizable"
export BRIDGE_FAKE_PROCESSORS=true
export BRIDGE_SCHEDULER_ENABLED=true
export BRIDGE_DEFAULT_PROCESSOR=stripe
export ADYEN_DATA_ENCRYPTION_KEY="$ADYEN_KEY"
export ADYEN_ENVIRONMENT=test
export E2E_BRIDGE_URL="$BRIDGE_URL"
export E2E_CONSUMER_LISTEN="127.0.0.1:${CONSUMER_PORT}"
export E2E_RETURN_URL="http://127.0.0.1/return"

cat > "$WORK_DIR/plans.yaml" <<'EOF'
default_processor: stripe
plans:
  plan_e2e_stripe:
    processor: stripe
    currency: USD
    amount_minor: 500
    interval: month
    stripe:
      price_id: price_e2e_stripe
    adyen:
      merchant_account: E2EMerchant
      country_code: CH
  plan_e2e_adyen:
    processor: adyen
    currency: EUR
    amount_minor: 900
    interval: month
    stripe:
      price_id: price_e2e_adyen
    adyen:
      merchant_account: E2EMerchant
      country_code: CH
EOF

cat > "$WORK_DIR/rqlite-auth.json" <<EOF
[{"username":"bridge-e2e","password":"${RQLITE_PASSWORD}","perms":["all"]}]
EOF
chmod 600 "$WORK_DIR/rqlite-auth.json"

cat > "$WORK_DIR/rqlite-curl.cfg" <<EOF
user = "bridge-e2e:${RQLITE_PASSWORD}"
url = "http://127.0.0.1:${RQLITE_HTTP_PORT}/status"
silent
show-error
fail
EOF
chmod 600 "$WORK_DIR/rqlite-curl.cfg"

echo "Building bridge, bridge-cli, and e2e-helper..."
(
    cd "$REPO_ROOT"
    "$GO_BIN" build -o "$WORK_DIR/bin/bridge" ./cmd/bridge
    "$GO_BIN" build -o "$WORK_DIR/bin/bridge-cli" ./cmd/bridge-cli
    "$GO_BIN" build -o "$WORK_DIR/bin/e2e-helper" ./cmd/e2e-helper
)

rqlited -fk \
    -auth "$WORK_DIR/rqlite-auth.json" \
    -http-addr "127.0.0.1:${RQLITE_HTTP_PORT}" \
    -raft-addr "127.0.0.1:${RQLITE_RAFT_PORT}" \
    -http-adv-addr "127.0.0.1:${RQLITE_HTTP_PORT}" \
    -raft-adv-addr "127.0.0.1:${RQLITE_RAFT_PORT}" \
    "$WORK_DIR/rqlite" >>"$WORK_DIR/logs/rqlite.log" 2>&1 &
RQLITE_PID=$!

if wait_rqlite; then
    record "rqlite starts with auth and -fk" PASS
else
    fail_test "rqlite starts with auth and -fk" "rqlite did not become ready"
    cat "$WORK_DIR/logs/rqlite.log" >&2 || true
    exit 1
fi

if "$WORK_DIR/bin/bridge-cli" migrate | grep -qx ok; then
    record "bridge-cli migrate" PASS
else
    fail_test "bridge-cli migrate" "migrate failed"
fi

if "$WORK_DIR/bin/bridge-cli" check-config | grep -qx ok; then
    record "bridge-cli check-config" PASS
else
    fail_test "bridge-cli check-config" "check-config failed"
fi

if "$WORK_DIR/bin/bridge-cli" health | grep -qx ok; then
    record "bridge-cli health" PASS
else
    fail_test "bridge-cli health" "health failed"
fi

"$WORK_DIR/bin/e2e-helper" consumer >>"$WORK_DIR/logs/consumer.log" 2>&1 &
CONSUMER_PID=$!
if wait_http "$CONSUMER_URL/health"; then
    record "mock consumer starts" PASS
else
    fail_test "mock consumer starts" "consumer did not become ready"
    exit 1
fi

if start_bridge; then
    record "bridge starts and /health returns ok" PASS
else
    fail_test "bridge starts and /health returns ok" "bridge did not become ready"
    cat "$WORK_DIR/logs/bridge.log" >&2 || true
    exit 1
fi

health_body="$(curl -sf "$BRIDGE_URL/health" || true)"
if [ "$health_body" = "ok" ]; then
    record "health body is exactly ok" PASS
else
    fail_test "health body is exactly ok" "got: $health_body"
fi

code="$(curl -s -o /dev/null -w '%{http_code}' "$BRIDGE_URL/v1/start")"
if [ "$code" = "400" ]; then
    record "start without token is rejected" PASS
else
    fail_test "start without token is rejected" "status $code"
fi

code="$(curl -s -o /dev/null -w '%{http_code}' "$BRIDGE_URL/v1/start?token=not-a-token")"
if [ "$code" = "400" ]; then
    record "start with malformed token is rejected" PASS
else
    fail_test "start with malformed token is rejected" "status $code"
fi

code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/mock/activate")"
if [ "$code" = "404" ] || [ "$code" = "405" ]; then
    record "production server does not expose mock activate" PASS
else
    fail_test "production server does not expose mock activate" "status $code"
fi

code="$(curl -s -o /dev/null -w '%{http_code}' "$BRIDGE_URL/v1/subscriptions/sub_missing_1")"
if [ "$code" = "401" ]; then
    record "unsigned snapshot is unauthorized" PASS
else
    fail_test "unsigned snapshot is unauthorized" "status $code"
fi

code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/webhooks/stripe" -d '{}')"
if [ "$code" = "500" ] || [ "$code" = "400" ]; then
    record "stripe webhook without a valid fake event fails closed" PASS
else
    fail_test "stripe webhook without a valid fake event fails closed" "status $code"
fi

CHECKOUT_ID="subchk_e2e_stripe_$(openssl rand -hex 4)"
export E2E_CHECKOUT_ID="$CHECKOUT_ID"
export E2E_PLAN_ID="plan_e2e_stripe"
START_TOKEN="$("$WORK_DIR/bin/e2e-helper" start-token)"
redirect="$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$BRIDGE_URL/v1/start?token=${START_TOKEN}")"
if echo "$redirect" | grep -q '^302 ' && echo "$redirect" | grep -q "processor.example/checkout/${CHECKOUT_ID}"; then
    record "signed start token redirects to fake Stripe checkout" PASS
else
    fail_test "signed start token redirects to fake Stripe checkout" "$redirect"
fi

redirect2="$(curl -s -o /dev/null -w '%{redirect_url}' "$BRIDGE_URL/v1/start?token=${START_TOKEN}")"
if [ "$redirect2" = "https://processor.example/checkout/${CHECKOUT_ID}" ]; then
    record "exact start-token replay resumes the same checkout" PASS
else
    fail_test "exact start-token replay resumes the same checkout" "$redirect2"
fi

export E2E_RETURN_URL="http://127.0.0.1/other"
CONFLICT_TOKEN="$("$WORK_DIR/bin/e2e-helper" start-token)"
code="$(curl -s -o /dev/null -w '%{http_code}' "$BRIDGE_URL/v1/start?token=${CONFLICT_TOKEN}")"
if [ "$code" = "409" ]; then
    record "checkout reuse with a different return URL conflicts" PASS
else
    fail_test "checkout reuse with a different return URL conflicts" "status $code"
fi
export E2E_RETURN_URL="http://127.0.0.1/return"

before_callbacks="$(callback_count)"
stripe_event="evt_e2e_stripe_$(openssl rand -hex 4)"
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/webhooks/stripe" \
    -H 'Content-Type: application/json' \
    -d "{\"kind\":\"stripe.checkout_changed\",\"event_id\":\"${stripe_event}\",\"checkout_id\":\"${CHECKOUT_ID}\",\"processor_subscription_id\":\"sub_e2e_stripe_1\",\"processor_customer_id\":\"cus_e2e_stripe_1\",\"success\":true}")"
if [ "$code" = "200" ]; then
    record "fake Stripe checkout webhook is accepted" PASS
else
    fail_test "fake Stripe checkout webhook is accepted" "status $code"
fi

stripe_ref=""
for _ in $(seq 1 40); do
    if [ "$(callback_count)" -gt "$before_callbacks" ]; then
        cb="$(latest_callback)"
        if echo "$cb" | jq -e '.valid == true' >/dev/null; then
            stripe_ref="$(echo "$cb" | jq -r '.body' | jq -r '.subscription_ref')"
            event_type="$(echo "$cb" | jq -r '.body' | jq -r '.event_type')"
            status="$(echo "$cb" | jq -r '.body' | jq -r '.status')"
            if [ "$event_type" = "subscription.activated" ] && [ "$status" = "active" ] && [ -n "$stripe_ref" ]; then
                record "consumer receives a signed activation callback" PASS
            else
                fail_test "consumer receives a signed activation callback" "$cb"
            fi
            break
        fi
    fi
    sleep 0.25
done
if [ -z "$stripe_ref" ]; then
    fail_test "consumer receives a signed activation callback" "no callback arrived"
fi

if [ -n "$stripe_ref" ]; then
    export E2E_SUBSCRIPTION_REF="$stripe_ref"
    snap="$("$WORK_DIR/bin/e2e-helper" reconcile-get || true)"
    if echo "$snap" | jq -e --arg ref "$stripe_ref" '.subscription_ref == $ref and .status == "active" and .state_version == 1' >/dev/null; then
        record "authenticated snapshot returns active version 1" PASS
    else
        fail_test "authenticated snapshot returns active version 1" "$snap"
    fi
fi

code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/webhooks/stripe" \
    -H 'Content-Type: application/json' \
    -d "{\"kind\":\"stripe.checkout_changed\",\"event_id\":\"${stripe_event}\",\"checkout_id\":\"${CHECKOUT_ID}\",\"processor_subscription_id\":\"sub_e2e_stripe_1\",\"processor_customer_id\":\"cus_e2e_stripe_1\",\"success\":true}")"
sleep 1
if [ -n "$stripe_ref" ]; then
    snap="$("$WORK_DIR/bin/e2e-helper" reconcile-get || true)"
    version="$(echo "$snap" | jq -r '.state_version')"
    if [ "$code" = "200" ] && [ "$version" = "1" ]; then
        record "duplicate Stripe webhook does not advance state_version" PASS
    else
        fail_test "duplicate Stripe webhook does not advance state_version" "status $code version $version"
    fi
fi

if [ -n "$stripe_ref" ]; then
    checkout_json="$("$WORK_DIR/bin/bridge-cli" show-checkout "$CHECKOUT_ID")"
    sub_json="$("$WORK_DIR/bin/bridge-cli" show-subscription "$stripe_ref")"
    if echo "$checkout_json" | jq -e --arg ref "$stripe_ref" '.status == "completed" and .subscription_ref == $ref' >/dev/null \
        && echo "$sub_json" | jq -e '.status == "active" and .processor_family == "stripe"' >/dev/null; then
        record "CLI show-checkout and show-subscription" PASS
    else
        fail_test "CLI show-checkout and show-subscription" "$checkout_json $sub_json"
    fi
fi

if [ -n "$stripe_ref" ]; then
    export E2E_SUBSCRIPTION_REF="$stripe_ref"
    PORTAL_TOKEN="$("$WORK_DIR/bin/e2e-helper" portal-token)"
    portal="$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$BRIDGE_URL/v1/portal?token=${PORTAL_TOKEN}")"
    if echo "$portal" | grep -q '^302 ' && echo "$portal" | grep -q '/portal'; then
        record "Stripe portal token redirects to the fake billing portal" PASS
    else
        fail_test "Stripe portal token redirects to the fake billing portal" "$portal"
    fi

    curl -sf -X POST "$CONSUMER_URL/fail-next?n=1" >/dev/null
    before_callbacks="$(callback_count)"
    csrf="$(python3 - <<PY
import hashlib
print(hashlib.sha256(("csrf:" + """$PORTAL_TOKEN""").encode()).hexdigest()[:32])
PY
)"
    code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/portal/cancel" \
        --data-urlencode "token=${PORTAL_TOKEN}" \
        --data-urlencode "csrf=${csrf}")"
    delivered=false
    bodies=""
    # First retry delay is up to one minute of full jitter.
    for _ in $(seq 1 80); do
        cbs="$(curl -sf "$CONSUMER_URL/callbacks")"
        bodies="$(echo "$cbs" | jq -r --arg ref "$stripe_ref" '[.[] | select(.body | fromjson | .subscription_ref == $ref and .event_type == "subscription.canceled")] | length')"
        ok_bodies="$(echo "$cbs" | jq -r --arg ref "$stripe_ref" '[.[] | select(.status == 200 and (.body | fromjson | .subscription_ref == $ref and .event_type == "subscription.canceled"))] | length')"
        if [ "$bodies" -ge 2 ] && [ "$ok_bodies" -ge 1 ]; then
            delivered=true
            break
        fi
        sleep 1
    done
    snap="$("$WORK_DIR/bin/e2e-helper" reconcile-get || true)"
    if [ "$code" = "302" ] && echo "$snap" | jq -e '.status == "canceled" and .cancel_at_period_end == true' >/dev/null; then
        record "portal cancel-at-period-end moves the subscription to canceled" PASS
    else
        fail_test "portal cancel-at-period-end moves the subscription to canceled" "status $code snap $snap"
    fi
    if [ "$delivered" = true ]; then
        uniq_bodies="$(curl -sf "$CONSUMER_URL/callbacks" | jq -r --arg ref "$stripe_ref" '[.[] | select(.body | fromjson | .subscription_ref == $ref and .event_type == "subscription.canceled") | .body] | unique | length')"
        if [ "$uniq_bodies" = "1" ]; then
            record "notifier retries the identical cancel callback after consumer 500s" PASS
        else
            fail_test "notifier retries the identical cancel callback after consumer 500s" "unique bodies $uniq_bodies"
        fi
    else
        fail_test "notifier retries the identical cancel callback after consumer 500s" "cancel callback was not retried to success"
    fi
fi

ADYEN_CHECKOUT="subchk_e2e_adyen_$(openssl rand -hex 4)"
export E2E_CHECKOUT_ID="$ADYEN_CHECKOUT"
export E2E_PLAN_ID="plan_e2e_adyen"
ADYEN_TOKEN="$("$WORK_DIR/bin/e2e-helper" start-token)"
redirect="$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$BRIDGE_URL/v1/start?token=${ADYEN_TOKEN}")"
if echo "$redirect" | grep -q '^302 ' && echo "$redirect" | grep -q "processor.example/checkout/${ADYEN_CHECKOUT}"; then
    record "signed start token redirects to fake Adyen checkout" PASS
else
    fail_test "signed start token redirects to fake Adyen checkout" "$redirect"
fi

before_callbacks="$(callback_count)"
adyen_event="psp_e2e_$(openssl rand -hex 4)"
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BRIDGE_URL/v1/webhooks/adyen" \
    -H 'Content-Type: application/json' \
    -d "{\"kind\":\"adyen.initial_authorisation\",\"event_id\":\"${adyen_event}\",\"checkout_id\":\"${ADYEN_CHECKOUT}\",\"processor_payment_id\":\"pay_e2e_adyen_1\",\"success\":true,\"status\":\"AUTHORISATION\",\"token\":\"tok_e2e_adyen\"}")"
adyen_ref=""
if [ "$code" = "200" ]; then
    record "fake Adyen authorisation webhook is accepted" PASS
else
    fail_test "fake Adyen authorisation webhook is accepted" "status $code"
fi
for _ in $(seq 1 40); do
    if [ "$(callback_count)" -gt "$before_callbacks" ]; then
        cb="$(latest_callback)"
        adyen_ref="$(echo "$cb" | jq -r '.body' | jq -r '.subscription_ref')"
        status="$(echo "$cb" | jq -r '.body' | jq -r '.status')"
        if [ -n "$adyen_ref" ] && [ "$status" = "active" ]; then
            record "Adyen activation callback is delivered" PASS
            break
        fi
    fi
    sleep 0.25
done
if [ -z "$adyen_ref" ]; then
    fail_test "Adyen activation callback is delivered" "no Adyen callback arrived"
fi

if [ -n "$adyen_ref" ]; then
    export E2E_SUBSCRIPTION_REF="$adyen_ref"
    snap="$("$WORK_DIR/bin/e2e-helper" reconcile-get || true)"
    if echo "$snap" | jq -e '.status == "active" and .plan_id == "plan_e2e_adyen"' >/dev/null; then
        record "Adyen snapshot is active" PASS
    else
        fail_test "Adyen snapshot is active" "$snap"
    fi
    PORTAL_TOKEN="$("$WORK_DIR/bin/e2e-helper" portal-token)"
    portal_html="$(curl -sf "$BRIDGE_URL/v1/portal?token=${PORTAL_TOKEN}" || true)"
    if echo "$portal_html" | grep -qi 'portal'; then
        record "Adyen portal token serves the hosted portal page" PASS
    else
        fail_test "Adyen portal token serves the hosted portal page" "portal page missing"
    fi
    sched="$("$WORK_DIR/bin/bridge-cli" scheduler-status)"
    if echo "$sched" | jq -e --arg ref "$adyen_ref" '.actions[] | select(.subscription_ref == $ref and .action_type == "renew")' >/dev/null; then
        record "Adyen activation schedules a renew action" PASS
    else
        fail_test "Adyen activation schedules a renew action" "$sched"
    fi
fi

events="$("$WORK_DIR/bin/bridge-cli" list-events delivered || true)"
if echo "$events" | jq -e 'length >= 1' >/dev/null; then
    record "CLI list-events shows delivered callbacks" PASS
else
    fail_test "CLI list-events shows delivered callbacks" "$events"
fi

if [ -n "$stripe_ref" ]; then
    stop_bridge
    if start_bridge; then
        export E2E_SUBSCRIPTION_REF="$stripe_ref"
        snap="$("$WORK_DIR/bin/e2e-helper" reconcile-get || true)"
        if echo "$snap" | jq -e '.status == "canceled"' >/dev/null; then
            record "subscription state survives a bridge restart" PASS
        else
            fail_test "subscription state survives a bridge restart" "$snap"
        fi
    else
        fail_test "subscription state survives a bridge restart" "bridge did not restart"
    fi
fi

echo
echo "Passed: $PASS_COUNT"
echo "Failed: $FAIL_COUNT"
if [ "$FAIL_COUNT" -ne 0 ]; then
    echo "Bridge log: $WORK_DIR/logs/bridge.log"
    exit 1
fi
echo -e "${GREEN}e2e complete${NC}"
