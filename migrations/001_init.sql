-- Subscription Bridge schema v1 for rqlite/SQLite.
-- Protocol timestamps are UTC RFC3339 text with Z at second precision.

CREATE TABLE sb_checkouts (
    checkout_id TEXT PRIMARY KEY CHECK (
        checkout_id LIKE 'subchk_%'
        AND length(checkout_id) BETWEEN 8 AND 160
        AND substr(checkout_id, 8) NOT GLOB '*[^A-Za-z0-9_-]*'
    ),
    plan_id TEXT NOT NULL CHECK (length(CAST(plan_id AS BLOB)) BETWEEN 1 AND 128),
    normalized_return_url TEXT NOT NULL,
    processor_family TEXT NOT NULL CHECK (processor_family IN ('stripe', 'adyen')),
    request_fingerprint BLOB NOT NULL CHECK (length(request_fingerprint) = 32),
    provider_idempotency_key TEXT NOT NULL UNIQUE,
    processor_shopper_reference TEXT,
    status TEXT NOT NULL CHECK (status IN ('creating', 'pending', 'completed', 'expired', 'canceled')),
    subscription_ref TEXT UNIQUE CHECK (
        subscription_ref IS NULL OR (
            subscription_ref LIKE 'sub_%'
            AND length(subscription_ref) BETWEEN 5 AND 160
            AND substr(subscription_ref, 5) NOT GLOB '*[^A-Za-z0-9_-]*'
        )
    ),
    processor_checkout_id TEXT,
    expires_at TEXT NOT NULL CHECK (expires_at LIKE '____-__-__T__:__:__Z'),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK ((processor_family = 'adyen') = (processor_shopper_reference IS NOT NULL))
) STRICT;

CREATE TABLE sb_subscriptions (
    subscription_ref TEXT PRIMARY KEY CHECK (
        subscription_ref LIKE 'sub_%'
        AND length(subscription_ref) BETWEEN 5 AND 160
        AND substr(subscription_ref, 5) NOT GLOB '*[^A-Za-z0-9_-]*'
    ),
    checkout_id TEXT NOT NULL UNIQUE REFERENCES sb_checkouts(checkout_id),
    plan_id TEXT NOT NULL CHECK (length(CAST(plan_id AS BLOB)) BETWEEN 1 AND 128),
    status TEXT NOT NULL CHECK (status IN ('active', 'trialing', 'past_due', 'canceled', 'expired')),
    state_version INTEGER NOT NULL CHECK (state_version >= 1),
    processor_family TEXT NOT NULL CHECK (processor_family IN ('stripe', 'adyen')),
    processor_customer_id TEXT,
    processor_subscription_id TEXT,
    processor_initial_payment_id TEXT,
    processor_shopper_reference TEXT,
    payment_method_ciphertext BLOB,
    payment_method_nonce BLOB,
    payment_method_key_version TEXT,
    current_period_start TEXT NOT NULL CHECK (current_period_start LIKE '____-__-__T__:__:__Z'),
    current_period_end TEXT NOT NULL CHECK (current_period_end LIKE '____-__-__T__:__:__Z'),
    cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK (cancel_at_period_end IN (0, 1)),
    state_changed_at TEXT NOT NULL CHECK (state_changed_at LIKE '____-__-__T__:__:__Z'),
    past_due_since TEXT,
    canceled_at TEXT CHECK (canceled_at IS NULL OR canceled_at LIKE '____-__-__T__:__:__Z'),
    automatic_charging_blocked INTEGER NOT NULL DEFAULT 0 CHECK (automatic_charging_blocked IN (0, 1)),
    charging_block_reason TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK (current_period_end > current_period_start),
    CHECK ((status = 'canceled') = (cancel_at_period_end = 1)),
    CHECK ((processor_family = 'adyen') = (processor_shopper_reference IS NOT NULL)),
    CHECK (automatic_charging_blocked = 0 OR status = 'past_due'),
    CHECK ((automatic_charging_blocked = 1 AND charging_block_reason IS NOT NULL)
        OR (automatic_charging_blocked = 0 AND charging_block_reason IS NULL)),
    CHECK ((payment_method_ciphertext IS NULL AND payment_method_nonce IS NULL
            AND payment_method_key_version IS NULL)
        OR (payment_method_ciphertext IS NOT NULL AND payment_method_nonce IS NOT NULL
            AND payment_method_key_version IS NOT NULL))
) STRICT;
CREATE UNIQUE INDEX idx_sb_subscriptions_processor_sub
    ON sb_subscriptions(processor_family, processor_subscription_id)
    WHERE processor_subscription_id IS NOT NULL;
CREATE UNIQUE INDEX idx_sb_subscriptions_shopper_ref
    ON sb_subscriptions(processor_shopper_reference)
    WHERE processor_shopper_reference IS NOT NULL;
CREATE UNIQUE INDEX idx_sb_subscriptions_initial_payment
    ON sb_subscriptions(processor_family, processor_initial_payment_id)
    WHERE processor_initial_payment_id IS NOT NULL;

CREATE TABLE sb_outbound_events (
    event_id TEXT PRIMARY KEY CHECK (
        event_id LIKE 'evt_%'
        AND length(event_id) BETWEEN 5 AND 160
        AND substr(event_id, 5) NOT GLOB '*[^A-Za-z0-9_-]*'
    ),
    event_type TEXT NOT NULL,
    subscription_ref TEXT NOT NULL REFERENCES sb_subscriptions(subscription_ref),
    checkout_id TEXT NOT NULL REFERENCES sb_checkouts(checkout_id),
    state_version INTEGER NOT NULL,
    payload_body BLOB NOT NULL,
    delivery_state TEXT NOT NULL DEFAULT 'pending'
        CHECK (delivery_state IN ('pending', 'delivered', 'dead_lettered', 'abandoned')),
    attempt_count INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT,
    delivered_at TEXT,
    dead_lettered_at TEXT,
    abandoned_at TEXT,
    last_error_class TEXT,
    claim_token TEXT,
    fencing_token INTEGER NOT NULL DEFAULT 0,
    lease_until TEXT,
    created_at TEXT NOT NULL,
    CHECK (
      (delivery_state = 'pending' AND next_attempt_at IS NOT NULL
       AND delivered_at IS NULL AND dead_lettered_at IS NULL AND abandoned_at IS NULL)
      OR (delivery_state = 'delivered' AND next_attempt_at IS NULL
          AND delivered_at IS NOT NULL
          AND dead_lettered_at IS NULL AND abandoned_at IS NULL)
      OR (delivery_state = 'dead_lettered' AND next_attempt_at IS NULL
          AND delivered_at IS NULL AND dead_lettered_at IS NOT NULL
          AND abandoned_at IS NULL)
      OR (delivery_state = 'abandoned' AND next_attempt_at IS NULL
          AND delivered_at IS NULL AND dead_lettered_at IS NULL
          AND abandoned_at IS NOT NULL)
    ),
    CHECK ((claim_token IS NULL) = (lease_until IS NULL)),
    CHECK (delivery_state = 'pending' OR (claim_token IS NULL AND lease_until IS NULL))
) STRICT;
CREATE UNIQUE INDEX idx_sb_outbound_version
    ON sb_outbound_events(subscription_ref, state_version);
CREATE INDEX idx_sb_outbound_due
    ON sb_outbound_events(next_attempt_at)
    WHERE delivery_state = 'pending';

CREATE TABLE sb_processor_events (
    processor_family TEXT NOT NULL,
    processor_event_id TEXT NOT NULL,
    processing_action_id TEXT NOT NULL UNIQUE,
    provider_event_type TEXT NOT NULL,
    payload_hash BLOB NOT NULL CHECK (length(payload_hash) = 32),
    normalized_fields TEXT NOT NULL CHECK (json_valid(normalized_fields)),
    sensitive_ciphertext BLOB,
    sensitive_nonce BLOB,
    sensitive_key_version TEXT,
    processing_state TEXT NOT NULL DEFAULT 'pending'
        CHECK (processing_state IN ('pending', 'running', 'processed', 'quarantined', 'manual_review')),
    subscription_ref TEXT REFERENCES sb_subscriptions(subscription_ref),
    received_at TEXT NOT NULL,
    processed_at TEXT,
    claim_token TEXT,
    fencing_token INTEGER NOT NULL DEFAULT 0,
    lease_until TEXT,
    last_error_class TEXT,
    CHECK ((sensitive_ciphertext IS NULL AND sensitive_nonce IS NULL
            AND sensitive_key_version IS NULL)
        OR (sensitive_ciphertext IS NOT NULL AND sensitive_nonce IS NOT NULL
            AND sensitive_key_version IS NOT NULL)),
    CHECK ((processing_state = 'running' AND claim_token IS NOT NULL AND lease_until IS NOT NULL)
        OR (processing_state <> 'running' AND claim_token IS NULL AND lease_until IS NULL)),
    PRIMARY KEY (processor_family, processor_event_id)
) STRICT;

CREATE TABLE sb_processing_leases (
    processing_key TEXT PRIMARY KEY,
    status TEXT NOT NULL CHECK (status IN ('idle', 'running')),
    active_action_id TEXT UNIQUE REFERENCES sb_processor_events(processing_action_id),
    claim_token TEXT,
    fencing_token INTEGER NOT NULL DEFAULT 0,
    lease_until TEXT,
    updated_at TEXT NOT NULL,
    CHECK (
      (status = 'running' AND active_action_id IS NOT NULL
       AND claim_token IS NOT NULL AND lease_until IS NOT NULL)
      OR
      (status = 'idle' AND active_action_id IS NULL
       AND claim_token IS NULL AND lease_until IS NULL)
    )
) STRICT;

CREATE TABLE sb_provider_event_quarantine (
    processor_family TEXT NOT NULL,
    processor_event_id TEXT NOT NULL,
    ciphertext BLOB NOT NULL,
    nonce BLOB NOT NULL,
    key_version TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    CHECK (julianday(expires_at) <= julianday(created_at, '+7 days')),
    PRIMARY KEY (processor_family, processor_event_id),
    FOREIGN KEY (processor_family, processor_event_id)
        REFERENCES sb_processor_events(processor_family, processor_event_id)
        ON DELETE CASCADE
) STRICT;

CREATE TABLE sb_operator_audit (
    audit_id TEXT PRIMARY KEY,
    action TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    metadata TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(metadata)),
    created_at TEXT NOT NULL
) STRICT;

CREATE TABLE sb_scheduled_actions (
    action_id TEXT PRIMARY KEY,
    action_key TEXT NOT NULL UNIQUE,
    subscription_ref TEXT NOT NULL REFERENCES sb_subscriptions(subscription_ref),
    action_type TEXT NOT NULL CHECK (action_type IN ('renew', 'expire')),
    target_at TEXT NOT NULL CHECK (target_at LIKE '____-__-__T__:__:__Z'),
    due_at TEXT NOT NULL CHECK (due_at LIKE '____-__-__T__:__:__Z'),
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'uncertain', 'completed',
                          'canceled', 'manual_review')),
    claim_token TEXT,
    fencing_token INTEGER NOT NULL DEFAULT 0,
    lease_until TEXT,
    last_error_class TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK ((status = 'running' AND claim_token IS NOT NULL AND lease_until IS NOT NULL)
        OR (status <> 'running' AND claim_token IS NULL AND lease_until IS NULL))
) STRICT;
CREATE INDEX idx_sb_scheduled_actions_due
    ON sb_scheduled_actions(due_at)
    WHERE status = 'pending';
CREATE INDEX idx_sb_scheduled_actions_uncertain
    ON sb_scheduled_actions(due_at)
    WHERE status = 'uncertain';

CREATE TABLE sb_charge_attempts (
    attempt_id TEXT PRIMARY KEY,
    action_id TEXT NOT NULL REFERENCES sb_scheduled_actions(action_id),
    subscription_ref TEXT NOT NULL REFERENCES sb_subscriptions(subscription_ref),
    period_start TEXT NOT NULL CHECK (period_start LIKE '____-__-__T__:__:__Z'),
    period_end TEXT NOT NULL CHECK (period_end LIKE '____-__-__T__:__:__Z'),
    attempt_number INTEGER NOT NULL,
    provider_endpoint TEXT NOT NULL,
    provider_api_version TEXT NOT NULL,
    merchant_account TEXT NOT NULL,
    amount_minor INTEGER NOT NULL CHECK (amount_minor > 0),
    currency TEXT NOT NULL,
    attempt_reference TEXT NOT NULL UNIQUE,
    shopper_reference TEXT NOT NULL,
    shopper_interaction TEXT NOT NULL CHECK (shopper_interaction = 'ContAuth'),
    recurring_processing_model TEXT NOT NULL
        CHECK (recurring_processing_model = 'Subscription'),
    idempotency_key TEXT NOT NULL UNIQUE,
    request_fingerprint BLOB NOT NULL CHECK (length(request_fingerprint) = 32),
    request_ciphertext BLOB NOT NULL,
    request_nonce BLOB NOT NULL,
    request_key_version TEXT NOT NULL,
    processor_payment_id TEXT,
    status TEXT NOT NULL
        CHECK (status IN ('prepared', 'running', 'uncertain', 'authorized',
                          'refused', 'manual_review', 'canceled')),
    claim_token TEXT,
    fencing_token INTEGER NOT NULL DEFAULT 0,
    lease_until TEXT,
    first_submitted_at TEXT CHECK (first_submitted_at IS NULL OR first_submitted_at LIKE '____-__-__T__:__:__Z'),
    resolution_deadline TEXT CHECK (resolution_deadline IS NULL OR resolution_deadline LIKE '____-__-__T__:__:__Z'),
    refusal_reason_code TEXT,
    created_at TEXT NOT NULL,
    completed_at TEXT CHECK (completed_at IS NULL OR completed_at LIKE '____-__-__T__:__:__Z'),
    CHECK (period_end > period_start),
    CHECK (resolution_deadline IS NULL OR first_submitted_at IS NULL
           OR julianday(resolution_deadline) <= julianday(first_submitted_at, '+6 days')),
    CHECK ((status IN ('prepared', 'canceled')
            AND first_submitted_at IS NULL AND resolution_deadline IS NULL)
        OR (status NOT IN ('prepared', 'canceled')
            AND first_submitted_at IS NOT NULL AND resolution_deadline IS NOT NULL)),
    CHECK ((status = 'running' AND claim_token IS NOT NULL AND lease_until IS NOT NULL)
        OR (status <> 'running' AND claim_token IS NULL AND lease_until IS NULL)),
    UNIQUE (subscription_ref, period_start, attempt_number)
) STRICT;
CREATE UNIQUE INDEX idx_sb_charge_attempts_processor_payment
    ON sb_charge_attempts(processor_payment_id)
    WHERE processor_payment_id IS NOT NULL;
