package store

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/rqlite/gorqlite"
)

// InsertCheckout persists a new checkout; conflicting IDs fail.
func (t *rqTx) InsertCheckout(c Checkout) error {
	now := formatTime(t.Now())
	t.enqueue(`INSERT INTO sb_checkouts (
		checkout_id, plan_id, normalized_return_url, processor_family, request_fingerprint,
		provider_idempotency_key, processor_shopper_reference, status, expires_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		c.CheckoutID, c.PlanID, c.NormalizedReturnURL, c.ProcessorFamily, blobArg(c.RequestFingerprint),
		c.ProviderIdempotencyKey, c.ProcessorShopperReference, c.Status, formatTime(c.ExpiresAt), now, now)
	return nil
}

// GetCheckout loads a checkout by opaque ID.
func (t *rqTx) GetCheckout(id string) (Checkout, error) {
	var c Checkout
	err := t.queryRow(`SELECT `+checkoutCols+` FROM sb_checkouts WHERE checkout_id=?`, []any{id}, func(qr gorqlite.QueryResult) error {
		var err error
		c, err = scanCheckoutQR(qr)
		return err
	})
	return c, err
}

// UpdateCheckout writes checkout status and bound identifiers.
func (t *rqTx) UpdateCheckout(c Checkout) error {
	t.enqueue(`UPDATE sb_checkouts SET status=?, subscription_ref=?, processor_checkout_id=?, expires_at=?, updated_at=? WHERE checkout_id=?`,
		c.Status, c.SubscriptionRef, c.ProcessorCheckoutID, formatTime(c.ExpiresAt), formatTime(t.Now()), c.CheckoutID)
	return nil
}

// ExpectCheckoutStatus aborts the write request unless the checkout still has status.
func (t *rqTx) ExpectCheckoutStatus(id, status string) error {
	t.assertExists("status_mismatch", `SELECT 1 FROM sb_checkouts WHERE checkout_id=? AND status=?`, id, status)
	return nil
}

// ExpireDueCheckouts marks pending checkouts whose TTL has elapsed.
func (t *rqTx) ExpireDueCheckouts(now time.Time) (int, error) {
	t.enqueue(`UPDATE sb_checkouts SET status='expired', updated_at=? WHERE status IN ('creating','pending') AND expires_at <= ?`,
		formatTime(now), formatTime(now))
	return 0, nil
}

// InsertSubscription persists a new subscription at state version 1.
func (t *rqTx) InsertSubscription(s Subscription) error {
	now := formatTime(t.Now())
	t.enqueue(`INSERT INTO sb_subscriptions (
		subscription_ref, checkout_id, plan_id, status, state_version, processor_family,
		processor_customer_id, processor_subscription_id, processor_initial_payment_id, processor_shopper_reference,
		payment_method_ciphertext, payment_method_nonce, payment_method_key_version,
		current_period_start, current_period_end, cancel_at_period_end, state_changed_at,
		past_due_since, canceled_at, automatic_charging_blocked, charging_block_reason, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.SubscriptionRef, s.CheckoutID, s.PlanID, s.Status, s.StateVersion, s.ProcessorFamily,
		s.ProcessorCustomerID, s.ProcessorSubscriptionID, s.ProcessorInitialPaymentID, s.ProcessorShopperReference,
		blobArg(s.PaymentMethodCiphertext), blobArg(s.PaymentMethodNonce), s.PaymentMethodKeyVersion,
		formatTime(s.CurrentPeriodStart), formatTime(s.CurrentPeriodEnd), boolInt(s.CancelAtPeriodEnd), formatTime(s.StateChangedAt),
		formatNullTime(s.PastDueSince), formatNullTime(s.CanceledAt), boolInt(s.AutomaticChargingBlocked), s.ChargingBlockReason, now, now)
	return nil
}

// scanSub loads one subscription row.
func (t *rqTx) scanSub(sql string, args ...any) (Subscription, error) {
	var s Subscription
	err := t.queryRow(sql, args, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		s, err = subscriptionFromVals(vals)
		return err
	})
	return s, err
}

// GetSubscription loads a subscription by opaque ref.
func (t *rqTx) GetSubscription(ref string) (Subscription, error) {
	return t.scanSub(`SELECT `+subCols+` FROM sb_subscriptions WHERE subscription_ref=?`, ref)
}

// GetSubscriptionByCheckout finds the subscription bound to a checkout.
func (t *rqTx) GetSubscriptionByCheckout(id string) (Subscription, error) {
	return t.scanSub(`SELECT `+subCols+` FROM sb_subscriptions WHERE checkout_id=?`, id)
}

// GetSubscriptionByProcessor looks up a subscription by processor IDs.
func (t *rqTx) GetSubscriptionByProcessor(family, id string) (Subscription, error) {
	return t.scanSub(`SELECT `+subCols+` FROM sb_subscriptions WHERE processor_family=? AND processor_subscription_id=?`, family, id)
}

// GetSubscriptionByInitialPayment looks up a subscription by the initial payment ID.
func (t *rqTx) GetSubscriptionByInitialPayment(family, id string) (Subscription, error) {
	return t.scanSub(`SELECT `+subCols+` FROM sb_subscriptions WHERE processor_family=? AND processor_initial_payment_id=?`, family, id)
}

// GetSubscriptionByChargePayment looks up a subscription by a later charge payment ID.
func (t *rqTx) GetSubscriptionByChargePayment(id string) (Subscription, error) {
	return t.scanSub(`SELECT `+subCols+` FROM sb_subscriptions s JOIN sb_charge_attempts a ON a.subscription_ref=s.subscription_ref WHERE a.processor_payment_id=?`, id)
}

// ExpectSubscriptionVersion aborts the write unless the stored version still matches.
func (t *rqTx) ExpectSubscriptionVersion(ref string, version int64) error {
	t.assertExists("version_unchanged", `SELECT 1 FROM sb_subscriptions WHERE subscription_ref=? AND state_version=?`, ref, version)
	return nil
}

// UpdateSubscription writes canonical subscription state.
func (t *rqTx) UpdateSubscription(s Subscription) error {
	t.enqueue(`UPDATE sb_subscriptions SET
		plan_id=?, status=?, state_version=?, processor_customer_id=?, processor_subscription_id=?,
		processor_initial_payment_id=?, payment_method_ciphertext=?, payment_method_nonce=?, payment_method_key_version=?,
		current_period_start=?, current_period_end=?, cancel_at_period_end=?, state_changed_at=?,
		past_due_since=?, canceled_at=?, automatic_charging_blocked=?, charging_block_reason=?, updated_at=?
		WHERE subscription_ref=?`,
		s.PlanID, s.Status, s.StateVersion, s.ProcessorCustomerID, s.ProcessorSubscriptionID,
		s.ProcessorInitialPaymentID, blobArg(s.PaymentMethodCiphertext), blobArg(s.PaymentMethodNonce), s.PaymentMethodKeyVersion,
		formatTime(s.CurrentPeriodStart), formatTime(s.CurrentPeriodEnd), boolInt(s.CancelAtPeriodEnd), formatTime(s.StateChangedAt),
		formatNullTime(s.PastDueSince), formatNullTime(s.CanceledAt), boolInt(s.AutomaticChargingBlocked), s.ChargingBlockReason, formatTime(t.Now()),
		s.SubscriptionRef)
	return nil
}

// InsertOutbound appends an immutable outbound callback row.
func (t *rqTx) InsertOutbound(e OutboundEvent) error {
	t.enqueue(`INSERT INTO sb_outbound_events (
		event_id, event_type, subscription_ref, checkout_id, state_version, payload_body, delivery_state, next_attempt_at, created_at)
		VALUES (?,?,?,?,?,?, 'pending', ?, ?)`,
		e.EventID, e.EventType, e.SubscriptionRef, e.CheckoutID, e.StateVersion, blobArg(e.PayloadBody), formatNullTime(e.NextAttemptAt), formatTime(t.Now()))
	return nil
}

// scanOutbound loads one outbound event.
func (t *rqTx) scanOutbound(sql string, args ...any) (OutboundEvent, error) {
	var e OutboundEvent
	err := t.queryRow(sql, args, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		e, err = outboundFromVals(vals)
		return err
	})
	return e, err
}

// GetOutbound loads an outbound event by event_id.
func (t *rqTx) GetOutbound(eventID string) (OutboundEvent, error) {
	return t.scanOutbound(`SELECT `+outboundCols+` FROM sb_outbound_events WHERE event_id=?`, eventID)
}

// ListOutbound returns outbound events, optionally filtered by delivery state.
func (t *rqTx) ListOutbound(state string, limit int) ([]OutboundEvent, error) {
	qr, err := t.store.query(t.ctx, `SELECT `+outboundCols+` FROM sb_outbound_events WHERE (?='' OR delivery_state=?) ORDER BY created_at LIMIT ?`, state, state, limit)
	if err != nil {
		return nil, err
	}
	var out []OutboundEvent
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		e, err := outboundFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// ClaimDueOutbound leases one due outbound row with a new fence.
func (t *rqTx) ClaimDueOutbound(now time.Time, lease time.Duration) (OutboundEvent, error) {
	if err := t.flushWrites(); err != nil {
		return OutboundEvent{}, err
	}
	token, err := newToken()
	if err != nil {
		return OutboundEvent{}, err
	}
	until := now.Add(lease)
	results, err := t.store.request(t.ctx, []gorqlite.ParameterizedStatement{{
		Query: `UPDATE sb_outbound_events SET claim_token=?, fencing_token=fencing_token+1, lease_until=?
			WHERE event_id=(
				SELECT event_id FROM sb_outbound_events
				WHERE delivery_state='pending' AND next_attempt_at <= ? AND (lease_until IS NULL OR lease_until < ?)
				ORDER BY next_attempt_at LIMIT 1
			)
			RETURNING ` + outboundCols,
		Arguments: []any{token, formatTime(until), formatTime(now), formatTime(now)},
	}})
	if err != nil {
		return OutboundEvent{}, err
	}
	if len(results) == 0 || results[0].Query == nil || !results[0].Query.Next() {
		return OutboundEvent{}, ErrNotFound
	}
	vals, err := results[0].Query.Slice()
	if err != nil {
		return OutboundEvent{}, err
	}
	return outboundFromVals(vals)
}

// ExpectOutboundFence aborts the write unless the outbound fence still matches.
func (t *rqTx) ExpectOutboundFence(eventID, claimToken string, fence int64) error {
	t.assertExists("fence_mismatch", `SELECT 1 FROM sb_outbound_events WHERE event_id=? AND delivery_state='pending' AND claim_token=? AND fencing_token=?`, eventID, claimToken, fence)
	return nil
}

// CompleteOutbound marks a claimed outbound event delivered.
func (t *rqTx) CompleteOutbound(eventID, claimToken string, fence int64, now time.Time) error {
	if err := t.ExpectOutboundFence(eventID, claimToken, fence); err != nil {
		return err
	}
	t.enqueue(`UPDATE sb_outbound_events SET delivery_state='delivered', delivered_at=?, next_attempt_at=NULL, claim_token=NULL, lease_until=NULL, attempt_count=attempt_count+1
		WHERE event_id=? AND delivery_state='pending' AND claim_token=? AND fencing_token=?`, formatTime(now), eventID, claimToken, fence)
	return nil
}

// RetryOutbound schedules a claimed outbound event for another attempt.
func (t *rqTx) RetryOutbound(eventID, claimToken string, fence int64, next time.Time, errClass string) error {
	if err := t.ExpectOutboundFence(eventID, claimToken, fence); err != nil {
		return err
	}
	t.enqueue(`UPDATE sb_outbound_events SET next_attempt_at=?, last_error_class=?, claim_token=NULL, lease_until=NULL, attempt_count=attempt_count+1
		WHERE event_id=? AND delivery_state='pending' AND claim_token=? AND fencing_token=?`, formatTime(next), errClass, eventID, claimToken, fence)
	return nil
}

// DeadLetterOutbound terminals a claimed outbound event after a deterministic 4xx.
func (t *rqTx) DeadLetterOutbound(eventID, claimToken string, fence int64, now time.Time, errClass string) error {
	if err := t.ExpectOutboundFence(eventID, claimToken, fence); err != nil {
		return err
	}
	t.enqueue(`UPDATE sb_outbound_events SET delivery_state='dead_lettered', dead_lettered_at=?, next_attempt_at=NULL, claim_token=NULL, lease_until=NULL, last_error_class=?, attempt_count=attempt_count+1
		WHERE event_id=? AND delivery_state='pending' AND claim_token=? AND fencing_token=?`, formatTime(now), errClass, eventID, claimToken, fence)
	return nil
}

// AbandonOutbound operator-terminals an outbound event and records audit.
func (t *rqTx) AbandonOutbound(eventID, reason, actor string, now time.Time) error {
	t.assertExists("status_mismatch", `SELECT 1 FROM sb_outbound_events WHERE event_id=? AND delivery_state='pending'`, eventID)
	t.enqueue(`UPDATE sb_outbound_events SET delivery_state='abandoned', abandoned_at=?, next_attempt_at=NULL, claim_token=NULL, lease_until=NULL WHERE event_id=? AND delivery_state='pending'`, formatTime(now), eventID)
	return t.InsertAudit(Audit{AuditID: mustToken(), Action: "abandon-event", TargetType: "event", TargetID: eventID, Actor: actor, Reason: reason, Metadata: map[string]any{}})
}

// RequeueOutbound returns a terminal outbound event to pending for replay.
func (t *rqTx) RequeueOutbound(eventID, reason, actor string, now time.Time) error {
	t.assertExists("status_mismatch", `SELECT 1 FROM sb_outbound_events WHERE event_id=? AND delivery_state IN ('dead_lettered','abandoned')`, eventID)
	t.enqueue(`UPDATE sb_outbound_events SET delivery_state='pending', next_attempt_at=?, dead_lettered_at=NULL, abandoned_at=NULL, delivered_at=NULL, claim_token=NULL, lease_until=NULL WHERE event_id=? AND delivery_state IN ('dead_lettered','abandoned')`, formatTime(now), eventID)
	return t.InsertAudit(Audit{AuditID: mustToken(), Action: "requeue-event", TargetType: "event", TargetID: eventID, Actor: actor, Reason: reason, Metadata: map[string]any{}})
}

// InsertProcessorEvent records a provider event idempotently and reports whether it was new.
func (t *rqTx) InsertProcessorEvent(e ProcessorEvent) (bool, error) {
	if err := t.flushWrites(); err != nil {
		return false, err
	}
	fields, _ := json.Marshal(e.NormalizedFields)
	n, err := t.store.writeOne(t.ctx, `INSERT INTO sb_processor_events (
		processor_family, processor_event_id, processing_action_id, provider_event_type, payload_hash, normalized_fields,
		sensitive_ciphertext, sensitive_nonce, sensitive_key_version, processing_state, received_at)
		VALUES (?,?,?,?,?,?,?,?,?,'pending',?) ON CONFLICT DO NOTHING`,
		e.ProcessorFamily, e.ProcessorEventID, e.ProcessingActionID, e.ProviderEventType, blobArg(e.PayloadHash), string(fields),
		blobArg(e.SensitiveCiphertext), blobArg(e.SensitiveNonce), e.SensitiveKeyVersion, formatTime(t.Now()))
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetProcessorEvent loads a stored provider event.
func (t *rqTx) GetProcessorEvent(family, id string) (ProcessorEvent, error) {
	var e ProcessorEvent
	err := t.queryRow(`SELECT `+processorCols+` FROM sb_processor_events WHERE processor_family=? AND processor_event_id=?`, []any{family, id}, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		e, err = processorFromVals(vals)
		return err
	})
	return e, err
}

// ClaimProcessorEvent takes or reclaims a processing lease and increments the fence.
func (t *rqTx) ClaimProcessorEvent(family, id, processingKey string, now time.Time, lease time.Duration) (ProcessorEvent, ProcessingLease, error) {
	if err := t.flushWrites(); err != nil {
		return ProcessorEvent{}, ProcessingLease{}, err
	}
	e, err := t.GetProcessorEvent(family, id)
	if err != nil {
		return ProcessorEvent{}, ProcessingLease{}, err
	}
	if e.ProcessingState == "processed" || e.ProcessingState == "quarantined" || e.ProcessingState == "manual_review" {
		return ProcessorEvent{}, ProcessingLease{}, ErrConflict
	}
	token, err := newToken()
	if err != nil {
		return ProcessorEvent{}, ProcessingLease{}, err
	}
	until := formatTime(now.Add(lease))
	nowText := formatTime(now)
	stmts := []gorqlite.ParameterizedStatement{
		{Query: `CREATE TEMP TABLE sb_assert (ok INTEGER NOT NULL, CONSTRAINT status_mismatch CHECK (ok = 1))`},
		{Query: `INSERT INTO sb_assert(ok) SELECT EXISTS(SELECT 1 FROM sb_processor_events WHERE processor_family=? AND processor_event_id=? AND processing_state IN ('pending','running') AND (processing_state='pending' OR lease_until IS NULL OR lease_until < ?))`, Arguments: []any{family, id, nowText}},
		{Query: `DROP TABLE sb_assert`},
		{Query: `INSERT INTO sb_processing_leases (processing_key, status, active_action_id, claim_token, fencing_token, lease_until, updated_at)
			VALUES (?,'running',?,?,1,?,?)
			ON CONFLICT (processing_key) DO UPDATE SET status='running', active_action_id=excluded.active_action_id, claim_token=excluded.claim_token, fencing_token=sb_processing_leases.fencing_token+1, lease_until=excluded.lease_until, updated_at=excluded.updated_at
			WHERE sb_processing_leases.status='idle' OR sb_processing_leases.lease_until < ?`,
			Arguments: []any{processingKey, e.ProcessingActionID, token, until, nowText, nowText}},
		{Query: `UPDATE sb_processor_events SET processing_state='running', claim_token=?, fencing_token=(SELECT fencing_token FROM sb_processing_leases WHERE processing_key=?), lease_until=?
			WHERE processor_family=? AND processor_event_id=? AND processing_state IN ('pending','running')
			AND EXISTS (SELECT 1 FROM sb_processing_leases WHERE processing_key=? AND claim_token=?)`,
			Arguments: []any{token, processingKey, until, family, id, processingKey, token}},
	}
	if err := t.store.write(t.ctx, stmts); err != nil {
		if err == ErrAssertFailed {
			return ProcessorEvent{}, ProcessingLease{}, ErrConflict
		}
		return ProcessorEvent{}, ProcessingLease{}, err
	}
	leaseRow, err := t.GetProcessingLease(processingKey)
	if err != nil {
		return ProcessorEvent{}, ProcessingLease{}, err
	}
	if leaseRow.ClaimToken == nil || *leaseRow.ClaimToken != token {
		return ProcessorEvent{}, ProcessingLease{}, ErrConflict
	}
	e, err = t.GetProcessorEvent(family, id)
	return e, leaseRow, err
}

// ExpectProcessorFence aborts the write unless the event fence still matches.
func (t *rqTx) ExpectProcessorFence(family, id, claimToken string, fence int64) error {
	t.assertExists("fence_mismatch", `SELECT 1 FROM sb_processor_events WHERE processor_family=? AND processor_event_id=? AND processing_state='running' AND claim_token=? AND fencing_token=?`, family, id, claimToken, fence)
	return nil
}

// GetProcessingLease loads a processing lease by key.
func (t *rqTx) GetProcessingLease(key string) (ProcessingLease, error) {
	var leaseRow ProcessingLease
	err := t.queryRow(`SELECT processing_key, status, active_action_id, claim_token, fencing_token, lease_until FROM sb_processing_leases WHERE processing_key=?`, []any{key}, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		leaseRow.ProcessingKey, _ = scanString(vals[0])
		leaseRow.Status, _ = scanString(vals[1])
		leaseRow.ActiveActionID, _ = scanNullString(vals[2])
		leaseRow.ClaimToken, _ = scanNullString(vals[3])
		leaseRow.FencingToken, err = scanInt64(vals[4])
		if err != nil {
			return err
		}
		leaseRow.LeaseUntil, _ = scanNullTime(vals[5])
		return nil
	})
	return leaseRow, err
}

// ListDueProcessorEvents returns unfinished provider events whose lease is idle or expired.
func (t *rqTx) ListDueProcessorEvents(now time.Time, limit int) ([]ProcessorEvent, error) {
	if limit <= 0 {
		limit = 32
	}
	qr, err := t.store.query(t.ctx, `SELECT `+processorCols+` FROM sb_processor_events
		WHERE processing_state='pending' OR (processing_state='running' AND (lease_until IS NULL OR lease_until < ?))
		ORDER BY received_at LIMIT ?`, formatTime(now), limit)
	if err != nil {
		return nil, err
	}
	var out []ProcessorEvent
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		e, err := processorFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// FinishProcessorEvent commits processing outcome if this worker still owns the lease.
func (t *rqTx) FinishProcessorEvent(family, id, claimToken string, fence int64, state string, subRef *string, now time.Time) error {
	if err := t.ExpectProcessorFence(family, id, claimToken, fence); err != nil {
		return err
	}
	var processed any
	if state == "processed" {
		processed = formatTime(now)
	}
	t.enqueue(`UPDATE sb_processor_events SET processing_state=?, claim_token=NULL, lease_until=NULL, subscription_ref=?, processed_at=CASE WHEN ?='processed' THEN ? ELSE processed_at END
		WHERE processor_family=? AND processor_event_id=? AND processing_state='running' AND claim_token=? AND fencing_token=?`,
		state, subRef, state, processed, family, id, claimToken, fence)
	return nil
}

// ReleaseProcessorLease drops a lease when this worker still owns it.
func (t *rqTx) ReleaseProcessorLease(key, claimToken string, fence int64) error {
	t.assertExists("fence_mismatch", `SELECT 1 FROM sb_processing_leases WHERE processing_key=? AND claim_token=? AND fencing_token=?`, key, claimToken, fence)
	t.enqueue(`UPDATE sb_processing_leases SET status='idle', active_action_id=NULL, claim_token=NULL, lease_until=NULL, updated_at=? WHERE processing_key=? AND claim_token=? AND fencing_token=?`,
		formatTime(t.Now()), key, claimToken, fence)
	return nil
}

// InsertAction records a durable scheduled action by stable key.
func (t *rqTx) InsertAction(a ScheduledAction) error {
	now := formatTime(t.Now())
	status := a.Status
	if status == "" {
		status = "pending"
	}
	t.enqueue(`INSERT INTO sb_scheduled_actions (action_id, action_key, subscription_ref, action_type, target_at, due_at, status, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(action_key) DO NOTHING`,
		a.ActionID, a.ActionKey, a.SubscriptionRef, a.ActionType, formatTime(a.TargetAt), formatTime(a.DueAt), status, now, now)
	return nil
}

// scanAction loads one scheduled action.
func (t *rqTx) scanAction(sql string, args ...any) (ScheduledAction, error) {
	var a ScheduledAction
	err := t.queryRow(sql, args, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		a, err = actionFromVals(vals)
		return err
	})
	return a, err
}

// GetAction loads a scheduled action by ID.
func (t *rqTx) GetAction(id string) (ScheduledAction, error) {
	return t.scanAction(`SELECT `+actionCols+` FROM sb_scheduled_actions WHERE action_id=?`, id)
}

// GetActionByKey loads a scheduled action by its stable key.
func (t *rqTx) GetActionByKey(key string) (ScheduledAction, error) {
	return t.scanAction(`SELECT `+actionCols+` FROM sb_scheduled_actions WHERE action_key=?`, key)
}

// ClaimAction takes or reclaims ownership of a specific action and increments its fence.
func (t *rqTx) ClaimAction(actionID string, now time.Time, lease time.Duration) (ScheduledAction, error) {
	if err := t.flushWrites(); err != nil {
		return ScheduledAction{}, err
	}
	token, err := newToken()
	if err != nil {
		return ScheduledAction{}, err
	}
	results, err := t.store.request(t.ctx, []gorqlite.ParameterizedStatement{{
		Query: `UPDATE sb_scheduled_actions SET status='running', claim_token=?, fencing_token=fencing_token+1, lease_until=?, updated_at=?
			WHERE action_id=?
			AND (status IN ('pending','uncertain') OR (status='running' AND (lease_until IS NULL OR lease_until < ?)))
			AND (action_type <> 'renew' OR EXISTS (
				SELECT 1 FROM sb_subscriptions s WHERE s.subscription_ref = sb_scheduled_actions.subscription_ref AND s.automatic_charging_blocked=0
			))
			RETURNING ` + actionCols,
		Arguments: []any{token, formatTime(now.Add(lease)), formatTime(now), actionID, formatTime(now)},
	}})
	if err != nil {
		return ScheduledAction{}, err
	}
	if len(results) == 0 || results[0].Query == nil || !results[0].Query.Next() {
		return ScheduledAction{}, ErrNotOwned
	}
	vals, err := results[0].Query.Slice()
	if err != nil {
		return ScheduledAction{}, err
	}
	return actionFromVals(vals)
}

// ClaimDueAction claims one due scheduled action of the requested status and kinds.
func (t *rqTx) ClaimDueAction(now time.Time, lease time.Duration, status string, kinds ...string) (ScheduledAction, error) {
	if err := t.flushWrites(); err != nil {
		return ScheduledAction{}, err
	}
	kind := ""
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	token, err := newToken()
	if err != nil {
		return ScheduledAction{}, err
	}
	results, err := t.store.request(t.ctx, []gorqlite.ParameterizedStatement{{
		Query: `UPDATE sb_scheduled_actions SET status='running', claim_token=?, fencing_token=fencing_token+1, lease_until=?, updated_at=?
			WHERE action_id=(
				SELECT action_id FROM sb_scheduled_actions
				WHERE due_at <= ?
				AND (?='' OR action_type=?)
				AND (
					status=?
					OR (status='running' AND ? IN ('pending','uncertain') AND (lease_until IS NULL OR lease_until < ?))
				)
				AND (lease_until IS NULL OR lease_until < ? OR status='running')
				AND (action_type <> 'renew' OR EXISTS (
					SELECT 1 FROM sb_subscriptions s WHERE s.subscription_ref = sb_scheduled_actions.subscription_ref AND s.automatic_charging_blocked=0
				))
				ORDER BY due_at LIMIT 1
			)
			RETURNING ` + actionCols,
		Arguments: []any{token, formatTime(now.Add(lease)), formatTime(now), formatTime(now), kind, kind, status, status, formatTime(now), formatTime(now)},
	}})
	if err != nil {
		return ScheduledAction{}, err
	}
	if len(results) == 0 || results[0].Query == nil || !results[0].Query.Next() {
		return ScheduledAction{}, ErrNotFound
	}
	vals, err := results[0].Query.Slice()
	if err != nil {
		return ScheduledAction{}, err
	}
	return actionFromVals(vals)
}

// ExpectActionFence aborts the write unless the action fence still matches.
func (t *rqTx) ExpectActionFence(actionID, claimToken string, fence int64) error {
	t.assertExists("fence_mismatch", `SELECT 1 FROM sb_scheduled_actions WHERE action_id=? AND status='running' AND claim_token=? AND fencing_token=?`, actionID, claimToken, fence)
	return nil
}

// FinishAction completes or reschedules a claimed action if the fence still matches.
func (t *rqTx) FinishAction(actionID, claimToken string, fence int64, status string, dueAt *time.Time, errClass *string) error {
	if err := t.ExpectActionFence(actionID, claimToken, fence); err != nil {
		return err
	}
	t.enqueue(`UPDATE sb_scheduled_actions SET status=?, due_at=COALESCE(?, due_at), last_error_class=?, claim_token=NULL, lease_until=NULL, updated_at=?
		WHERE action_id=? AND status='running' AND claim_token=? AND fencing_token=?`,
		status, formatNullTime(dueAt), errClass, formatTime(t.Now()), actionID, claimToken, fence)
	return nil
}

// ForceFinishAction completes a non-terminal action without a fencing match, for webhook correlation.
func (t *rqTx) ForceFinishAction(actionID, status string, dueAt *time.Time, errClass *string) error {
	t.enqueue(`UPDATE sb_scheduled_actions SET status=?, due_at=COALESCE(?, due_at), last_error_class=?, claim_token=NULL, lease_until=NULL, updated_at=?
		WHERE action_id=? AND status IN ('pending','running','uncertain')`,
		status, formatNullTime(dueAt), errClass, formatTime(t.Now()), actionID)
	return nil
}

// CancelActionsForSubscription cancels pending actions except an optional keep-key.
func (t *rqTx) CancelActionsForSubscription(ref, exceptKey string) error {
	t.enqueue(`UPDATE sb_scheduled_actions SET status='canceled', claim_token=NULL, lease_until=NULL, updated_at=? WHERE subscription_ref=? AND action_key <> ? AND status IN ('pending','uncertain')`,
		formatTime(t.Now()), ref, exceptKey)
	return nil
}

// ListActions returns scheduled actions for operator status.
func (t *rqTx) ListActions(limit int) ([]ScheduledAction, error) {
	qr, err := t.store.query(t.ctx, `SELECT `+actionCols+` FROM sb_scheduled_actions ORDER BY due_at LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var out []ScheduledAction
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		a, err := actionFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// InsertAttempt records a charge attempt with its encrypted canonical request.
func (t *rqTx) InsertAttempt(a ChargeAttempt) error {
	t.enqueue(`INSERT INTO sb_charge_attempts (
		attempt_id, action_id, subscription_ref, period_start, period_end, attempt_number, provider_endpoint, provider_api_version,
		merchant_account, amount_minor, currency, attempt_reference, shopper_reference, shopper_interaction, recurring_processing_model,
		idempotency_key, request_fingerprint, request_ciphertext, request_nonce, request_key_version, status, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.AttemptID, a.ActionID, a.SubscriptionRef, formatTime(a.PeriodStart), formatTime(a.PeriodEnd), a.AttemptNumber, a.ProviderEndpoint, a.ProviderAPIVersion,
		a.MerchantAccount, a.AmountMinor, a.Currency, a.AttemptReference, a.ShopperReference, "ContAuth", "Subscription",
		a.IdempotencyKey, blobArg(a.RequestFingerprint), blobArg(a.RequestCiphertext), blobArg(a.RequestNonce), a.RequestKeyVersion, a.Status, formatTime(t.Now()))
	return nil
}

// scanAttempt loads one charge attempt.
func (t *rqTx) scanAttempt(sql string, args ...any) (ChargeAttempt, error) {
	var a ChargeAttempt
	err := t.queryRow(sql, args, func(qr gorqlite.QueryResult) error {
		vals, err := qr.Slice()
		if err != nil {
			return err
		}
		a, err = attemptFromVals(vals)
		return err
	})
	return a, err
}

// GetAttempt loads a charge attempt by ID.
func (t *rqTx) GetAttempt(id string) (ChargeAttempt, error) {
	return t.scanAttempt(`SELECT `+attemptCols+` FROM sb_charge_attempts WHERE attempt_id=?`, id)
}

// GetAttemptByReference loads a charge attempt by its stable Adyen reference.
func (t *rqTx) GetAttemptByReference(ref string) (ChargeAttempt, error) {
	return t.scanAttempt(`SELECT `+attemptCols+` FROM sb_charge_attempts WHERE attempt_reference=?`, ref)
}

// GetAttemptsForAction lists charge attempts for a scheduled action.
func (t *rqTx) GetAttemptsForAction(actionID string) ([]ChargeAttempt, error) {
	qr, err := t.store.query(t.ctx, `SELECT `+attemptCols+` FROM sb_charge_attempts WHERE action_id=? ORDER BY attempt_number`, actionID)
	if err != nil {
		return nil, err
	}
	var out []ChargeAttempt
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		a, err := attemptFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ListAttempts returns charge attempts matching the given statuses.
func (t *rqTx) ListAttempts(statuses []string, limit int) ([]ChargeAttempt, error) {
	if len(statuses) == 0 {
		statuses = []string{"uncertain", "manual_review", "running", "prepared"}
	}
	if limit <= 0 {
		limit = 200
	}
	placeholders := strings.Repeat("?,", len(statuses))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(statuses)+1)
	for _, status := range statuses {
		args = append(args, status)
	}
	args = append(args, limit)
	qr, err := t.store.query(t.ctx, `SELECT `+attemptCols+` FROM sb_charge_attempts WHERE status IN (`+placeholders+`) ORDER BY created_at DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	var out []ChargeAttempt
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		a, err := attemptFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ExpectAttemptFence aborts the write unless the attempt fence still matches.
func (t *rqTx) ExpectAttemptFence(attemptID, claimToken string, fence int64) error {
	t.assertExists("fence_mismatch", `SELECT 1 FROM sb_charge_attempts WHERE attempt_id=? AND status='running' AND claim_token=? AND fencing_token=?`, attemptID, claimToken, fence)
	return nil
}

// UpdateAttempt writes charge-attempt status and provider correlation.
func (t *rqTx) UpdateAttempt(a ChargeAttempt) error {
	t.enqueue(`UPDATE sb_charge_attempts SET status=?, processor_payment_id=?, claim_token=?, fencing_token=?, lease_until=?, first_submitted_at=?, resolution_deadline=?, refusal_reason_code=?, completed_at=? WHERE attempt_id=?`,
		a.Status, a.ProcessorPaymentID, a.ClaimToken, a.FencingToken, formatNullTime(a.LeaseUntil), formatNullTime(a.FirstSubmittedAt), formatNullTime(a.ResolutionDeadline), a.RefusalReasonCode, formatNullTime(a.CompletedAt), a.AttemptID)
	return nil
}

// ClaimAttemptWithAction re-validates action ownership before mutating an attempt.
func (t *rqTx) ClaimAttemptWithAction(actionID, attemptID, claimToken string, fence int64, now time.Time, lease time.Duration, resolutionDeadline time.Time) (ScheduledAction, ChargeAttempt, error) {
	if err := t.flushWrites(); err != nil {
		return ScheduledAction{}, ChargeAttempt{}, err
	}
	until := formatTime(now.Add(lease))
	if resolutionDeadline.IsZero() {
		resolutionDeadline = now.Add(6 * 24 * time.Hour)
	}
	stmts := []gorqlite.ParameterizedStatement{
		{Query: `CREATE TEMP TABLE sb_assert (ok INTEGER NOT NULL, CONSTRAINT fence_mismatch CHECK (ok = 1))`},
		{Query: `INSERT INTO sb_assert(ok) SELECT EXISTS(SELECT 1 FROM sb_scheduled_actions WHERE action_id=? AND status='running' AND claim_token=? AND fencing_token=?)`, Arguments: []any{actionID, claimToken, fence}},
		{Query: `DROP TABLE sb_assert`},
		{Query: `UPDATE sb_scheduled_actions SET lease_until=?, updated_at=? WHERE action_id=? AND status='running' AND claim_token=? AND fencing_token=?`, Arguments: []any{until, formatTime(now), actionID, claimToken, fence}},
		{Query: `UPDATE sb_charge_attempts SET status='running', claim_token=?, fencing_token=?, lease_until=?,
			first_submitted_at=COALESCE(first_submitted_at, ?), resolution_deadline=COALESCE(resolution_deadline, ?)
			WHERE attempt_id=?`, Arguments: []any{claimToken, fence, until, formatTime(protocol.TruncateUTC(now)), formatTime(protocol.TruncateUTC(resolutionDeadline)), attemptID}},
	}
	if err := t.store.write(t.ctx, stmts); err != nil {
		if err == ErrAssertFailed {
			return ScheduledAction{}, ChargeAttempt{}, ErrNotOwned
		}
		return ScheduledAction{}, ChargeAttempt{}, err
	}
	act, err := t.GetAction(actionID)
	if err != nil {
		return ScheduledAction{}, ChargeAttempt{}, err
	}
	att, err := t.GetAttempt(attemptID)
	return act, att, err
}

// ListSubscriptions returns subscriptions for operator reconcile.
func (t *rqTx) ListSubscriptions(limit int) ([]Subscription, error) {
	qr, err := t.store.query(t.ctx, `SELECT `+subCols+` FROM sb_subscriptions ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var out []Subscription
	for qr.Next() {
		vals, err := qr.Slice()
		if err != nil {
			return nil, err
		}
		s, err := subscriptionFromVals(vals)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// LatestOutbound returns the highest state_version outbound event for a subscription.
func (t *rqTx) LatestOutbound(subscriptionRef string) (OutboundEvent, error) {
	return t.scanOutbound(`SELECT `+outboundCols+` FROM sb_outbound_events WHERE subscription_ref=? ORDER BY state_version DESC LIMIT 1`, subscriptionRef)
}

// InsertAudit appends an operator audit row.
func (t *rqTx) InsertAudit(a Audit) error {
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	meta, _ := json.Marshal(a.Metadata)
	t.enqueue(`INSERT INTO sb_operator_audit (audit_id, action, target_type, target_id, actor, reason, metadata, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		a.AuditID, a.Action, a.TargetType, a.TargetID, a.Actor, a.Reason, string(meta), formatTime(t.Now()))
	return nil
}
