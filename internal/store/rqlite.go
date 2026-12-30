package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/rqlite/gorqlite"
)

// RQLite is the production rqlite store. It uses native gorqlite reads and writes.
type RQLite struct {
	conn  *gorqlite.Connection
	clock func() time.Time
}

// OpenRQLite connects to rqlite with linearizable reads and transactions enabled.
func OpenRQLite(rawURL, username, password string, now func() time.Time) (*RQLite, error) {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	dsn, err := rqliteDSN(rawURL, username, password)
	if err != nil {
		return nil, err
	}
	conn, err := gorqlite.Open(dsn)
	if err != nil {
		return nil, err
	}
	if err := conn.SetConsistencyLevel(gorqlite.ConsistencyLevelLinearizable); err != nil {
		conn.Close()
		return nil, err
	}
	return &RQLite{conn: conn, clock: now}, nil
}

// rqliteDSN builds a gorqlite URL that forces linearizable consistency.
func rqliteDSN(rawURL, username, password string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("rqlite URL must use http or https")
	}
	if username != "" {
		u.User = url.UserPassword(username, password)
	}
	q := u.Query()
	q.Set("level", "linearizable")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Close releases the rqlite connection.
func (r *RQLite) Close() {
	if r != nil && r.conn != nil {
		r.conn.Close()
	}
}

// Ping checks rqlite connectivity with a linearizable read.
func (r *RQLite) Ping(ctx context.Context) error {
	qr, err := r.conn.QueryOneParameterizedContext(ctx, gorqlite.ParameterizedStatement{Query: "SELECT 1"})
	if err != nil {
		return err
	}
	if qr.Err != nil {
		return qr.Err
	}
	return nil
}

// SchemaVersion reads the highest applied migration version.
func (r *RQLite) SchemaVersion(ctx context.Context) (int, error) {
	qr, err := r.conn.QueryOneParameterizedContext(ctx, gorqlite.ParameterizedStatement{
		Query: `SELECT COALESCE(MAX(version),0) FROM sb_schema_migrations`,
	})
	if err != nil {
		return 0, err
	}
	if qr.Err != nil {
		return 0, qr.Err
	}
	if !qr.Next() {
		return 0, nil
	}
	vals, err := qr.Slice()
	if err != nil {
		return 0, err
	}
	n, err := scanInt64(vals[0])
	return int(n), err
}

// ForeignKeysEnabled reports whether the rqlite node enforces foreign keys.
func (r *RQLite) ForeignKeysEnabled(ctx context.Context) (bool, error) {
	qr, err := r.conn.QueryOneParameterizedContext(ctx, gorqlite.ParameterizedStatement{Query: "PRAGMA foreign_keys"})
	if err != nil {
		return false, err
	}
	if qr.Err != nil {
		return false, qr.Err
	}
	if !qr.Next() {
		return false, fmt.Errorf("foreign_keys pragma returned no rows")
	}
	vals, err := qr.Slice()
	if err != nil {
		return false, err
	}
	n, err := scanInt64(vals[0])
	return n == 1, err
}

// Now returns the store clock truncated to UTC seconds.
func (r *RQLite) Now() time.Time { return protocol.TruncateUTC(r.clock()) }

// Apply runs fn with linearizable reads and submits recorded writes as one request.
func (r *RQLite) Apply(ctx context.Context, fn func(Tx) error) error {
	tx := &rqTx{store: r, ctx: ctx}
	if err := fn(tx); err != nil {
		return err
	}
	if len(tx.writes) == 0 {
		return nil
	}
	return r.write(ctx, tx.writes)
}

// query runs one linearizable parameterized read.
func (r *RQLite) query(ctx context.Context, sql string, args ...any) (gorqlite.QueryResult, error) {
	qr, err := r.conn.QueryOneParameterizedContext(ctx, gorqlite.ParameterizedStatement{Query: sql, Arguments: args})
	if err != nil {
		return gorqlite.QueryResult{}, err
	}
	return qr, qr.Err
}

// write submits one transactional rqlite write request.
func (r *RQLite) write(ctx context.Context, stmts []gorqlite.ParameterizedStatement) error {
	results, err := r.conn.WriteParameterizedContext(ctx, stmts)
	if err != nil {
		return mapWriteErr(err)
	}
	for _, res := range results {
		if res.Err != nil {
			return mapWriteErr(res.Err)
		}
	}
	return nil
}

// writeOne submits one write statement and returns rows affected.
func (r *RQLite) writeOne(ctx context.Context, sql string, args ...any) (int64, error) {
	results, err := r.conn.WriteParameterizedContext(ctx, []gorqlite.ParameterizedStatement{{Query: sql, Arguments: args}})
	if err != nil {
		return 0, mapWriteErr(err)
	}
	if len(results) == 0 {
		return 0, fmt.Errorf("empty write result")
	}
	if results[0].Err != nil {
		return 0, mapWriteErr(results[0].Err)
	}
	return results[0].RowsAffected, nil
}

// request submits a mixed read/write request used for RETURNING claims.
func (r *RQLite) request(ctx context.Context, stmts []gorqlite.ParameterizedStatement) ([]gorqlite.RequestResult, error) {
	results, err := r.conn.RequestParameterizedContext(ctx, stmts)
	if err != nil {
		return nil, mapWriteErr(err)
	}
	for _, res := range results {
		if res.Err != nil {
			return results, mapWriteErr(res.Err)
		}
	}
	return results, nil
}

// mapWriteErr classifies uniqueness and assertion failures.
func mapWriteErr(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unique constraint failed"):
		return ErrConflict
	case strings.Contains(msg, "check constraint failed: fence_mismatch"):
		return ErrNotOwned
	case strings.Contains(msg, "check constraint failed: version_unchanged"),
		strings.Contains(msg, "check constraint failed: status_mismatch"):
		return ErrAssertFailed
	default:
		return err
	}
}

type rqTx struct {
	store  *RQLite
	ctx    context.Context
	writes []gorqlite.ParameterizedStatement
}

// Now returns the transaction clock truncated to UTC seconds.
func (t *rqTx) Now() time.Time { return t.store.Now() }

// enqueue records a write statement for the Apply request.
func (t *rqTx) enqueue(sql string, args ...any) {
	t.writes = append(t.writes, gorqlite.ParameterizedStatement{Query: sql, Arguments: args})
}

// flushWrites submits buffered writes immediately for claim operations.
func (t *rqTx) flushWrites() error {
	if len(t.writes) == 0 {
		return nil
	}
	err := t.store.write(t.ctx, t.writes)
	t.writes = nil
	return err
}

// assertExists appends a named CHECK assertion that aborts the write request.
func (t *rqTx) assertExists(name, sql string, args ...any) {
	t.enqueue(`CREATE TEMP TABLE sb_assert (ok INTEGER NOT NULL, CONSTRAINT ` + name + ` CHECK (ok = 1))`)
	t.enqueue(`INSERT INTO sb_assert(ok) SELECT EXISTS(`+sql+`)`, args...)
	t.enqueue(`DROP TABLE sb_assert`)
}

// queryRow scans one row or returns ErrNotFound.
func (t *rqTx) queryRow(sql string, args []any, scan func(gorqlite.QueryResult) error) error {
	qr, err := t.store.query(t.ctx, sql, args...)
	if err != nil {
		return err
	}
	if !qr.Next() {
		return ErrNotFound
	}
	return scan(qr)
}

func scanCheckoutQR(qr gorqlite.QueryResult) (Checkout, error) {
	vals, err := qr.Slice()
	if err != nil {
		return Checkout{}, err
	}
	return checkoutFromVals(vals)
}

func checkoutFromVals(vals []any) (Checkout, error) {
	var c Checkout
	var err error
	c.CheckoutID, err = scanString(vals[0])
	if err != nil {
		return c, err
	}
	c.PlanID, _ = scanString(vals[1])
	c.NormalizedReturnURL, _ = scanString(vals[2])
	c.ProcessorFamily, _ = scanString(vals[3])
	c.RequestFingerprint, err = scanBytes(vals[4])
	if err != nil {
		return c, err
	}
	c.ProviderIdempotencyKey, _ = scanString(vals[5])
	c.ProcessorShopperReference, _ = scanNullString(vals[6])
	c.Status, _ = scanString(vals[7])
	c.SubscriptionRef, _ = scanNullString(vals[8])
	c.ProcessorCheckoutID, _ = scanNullString(vals[9])
	c.ExpiresAt, err = scanTime(vals[10])
	if err != nil {
		return c, err
	}
	c.CreatedAt, _ = scanTime(vals[11])
	c.UpdatedAt, _ = scanTime(vals[12])
	return c, nil
}

const checkoutCols = `checkout_id, plan_id, normalized_return_url, processor_family, request_fingerprint,
		provider_idempotency_key, processor_shopper_reference, status, subscription_ref, processor_checkout_id, expires_at, created_at, updated_at`

const subCols = `subscription_ref, checkout_id, plan_id, status, state_version, processor_family,
		processor_customer_id, processor_subscription_id, processor_initial_payment_id, processor_shopper_reference,
		payment_method_ciphertext, payment_method_nonce, payment_method_key_version,
		current_period_start, current_period_end, cancel_at_period_end, state_changed_at,
		past_due_since, canceled_at, automatic_charging_blocked, charging_block_reason, created_at, updated_at`

func subscriptionFromVals(vals []any) (Subscription, error) {
	var s Subscription
	var err error
	s.SubscriptionRef, _ = scanString(vals[0])
	s.CheckoutID, _ = scanString(vals[1])
	s.PlanID, _ = scanString(vals[2])
	s.Status, _ = scanString(vals[3])
	s.StateVersion, err = scanInt64(vals[4])
	if err != nil {
		return s, err
	}
	s.ProcessorFamily, _ = scanString(vals[5])
	s.ProcessorCustomerID, _ = scanNullString(vals[6])
	s.ProcessorSubscriptionID, _ = scanNullString(vals[7])
	s.ProcessorInitialPaymentID, _ = scanNullString(vals[8])
	s.ProcessorShopperReference, _ = scanNullString(vals[9])
	s.PaymentMethodCiphertext, _ = scanBytes(vals[10])
	s.PaymentMethodNonce, _ = scanBytes(vals[11])
	s.PaymentMethodKeyVersion, _ = scanNullString(vals[12])
	s.CurrentPeriodStart, err = scanTime(vals[13])
	if err != nil {
		return s, err
	}
	s.CurrentPeriodEnd, err = scanTime(vals[14])
	if err != nil {
		return s, err
	}
	s.CancelAtPeriodEnd, err = scanBool(vals[15])
	if err != nil {
		return s, err
	}
	s.StateChangedAt, err = scanTime(vals[16])
	if err != nil {
		return s, err
	}
	s.PastDueSince, _ = scanNullTime(vals[17])
	s.CanceledAt, _ = scanNullTime(vals[18])
	s.AutomaticChargingBlocked, err = scanBool(vals[19])
	if err != nil {
		return s, err
	}
	s.ChargingBlockReason, _ = scanNullString(vals[20])
	s.CreatedAt, _ = scanTime(vals[21])
	s.UpdatedAt, _ = scanTime(vals[22])
	return s, nil
}

func outboundFromVals(vals []any) (OutboundEvent, error) {
	var e OutboundEvent
	var err error
	e.EventID, _ = scanString(vals[0])
	e.EventType, _ = scanString(vals[1])
	e.SubscriptionRef, _ = scanString(vals[2])
	e.CheckoutID, _ = scanString(vals[3])
	e.StateVersion, err = scanInt64(vals[4])
	if err != nil {
		return e, err
	}
	e.PayloadBody, err = scanBytes(vals[5])
	if err != nil {
		return e, err
	}
	e.DeliveryState, _ = scanString(vals[6])
	n, err := scanInt64(vals[7])
	if err != nil {
		return e, err
	}
	e.AttemptCount = int(n)
	e.NextAttemptAt, _ = scanNullTime(vals[8])
	e.DeliveredAt, _ = scanNullTime(vals[9])
	e.DeadLetteredAt, _ = scanNullTime(vals[10])
	e.AbandonedAt, _ = scanNullTime(vals[11])
	e.LastErrorClass, _ = scanNullString(vals[12])
	e.ClaimToken, _ = scanNullString(vals[13])
	e.FencingToken, err = scanInt64(vals[14])
	if err != nil {
		return e, err
	}
	e.LeaseUntil, _ = scanNullTime(vals[15])
	e.CreatedAt, _ = scanTime(vals[16])
	return e, nil
}

const outboundCols = `event_id, event_type, subscription_ref, checkout_id, state_version, payload_body, delivery_state, attempt_count, next_attempt_at, delivered_at, dead_lettered_at, abandoned_at, last_error_class, claim_token, fencing_token, lease_until, created_at`

func processorFromVals(vals []any) (ProcessorEvent, error) {
	var e ProcessorEvent
	var err error
	e.ProcessorFamily, _ = scanString(vals[0])
	e.ProcessorEventID, _ = scanString(vals[1])
	e.ProcessingActionID, _ = scanString(vals[2])
	e.ProviderEventType, _ = scanString(vals[3])
	e.PayloadHash, err = scanBytes(vals[4])
	if err != nil {
		return e, err
	}
	raw, _ := scanString(vals[5])
	_ = json.Unmarshal([]byte(raw), &e.NormalizedFields)
	e.SensitiveCiphertext, _ = scanBytes(vals[6])
	e.SensitiveNonce, _ = scanBytes(vals[7])
	e.SensitiveKeyVersion, _ = scanNullString(vals[8])
	e.ProcessingState, _ = scanString(vals[9])
	e.SubscriptionRef, _ = scanNullString(vals[10])
	e.ReceivedAt, _ = scanTime(vals[11])
	e.ProcessedAt, _ = scanNullTime(vals[12])
	e.ClaimToken, _ = scanNullString(vals[13])
	e.FencingToken, err = scanInt64(vals[14])
	if err != nil {
		return e, err
	}
	e.LeaseUntil, _ = scanNullTime(vals[15])
	e.LastErrorClass, _ = scanNullString(vals[16])
	return e, nil
}

const processorCols = `processor_family, processor_event_id, processing_action_id, provider_event_type, payload_hash, normalized_fields, sensitive_ciphertext, sensitive_nonce, sensitive_key_version, processing_state, subscription_ref, received_at, processed_at, claim_token, fencing_token, lease_until, last_error_class`

func actionFromVals(vals []any) (ScheduledAction, error) {
	var a ScheduledAction
	var err error
	a.ActionID, _ = scanString(vals[0])
	a.ActionKey, _ = scanString(vals[1])
	a.SubscriptionRef, _ = scanString(vals[2])
	a.ActionType, _ = scanString(vals[3])
	a.TargetAt, err = scanTime(vals[4])
	if err != nil {
		return a, err
	}
	a.DueAt, err = scanTime(vals[5])
	if err != nil {
		return a, err
	}
	a.Status, _ = scanString(vals[6])
	a.ClaimToken, _ = scanNullString(vals[7])
	a.FencingToken, err = scanInt64(vals[8])
	if err != nil {
		return a, err
	}
	a.LeaseUntil, _ = scanNullTime(vals[9])
	a.LastErrorClass, _ = scanNullString(vals[10])
	return a, nil
}

const actionCols = `action_id, action_key, subscription_ref, action_type, target_at, due_at, status, claim_token, fencing_token, lease_until, last_error_class`

func attemptFromVals(vals []any) (ChargeAttempt, error) {
	var a ChargeAttempt
	var err error
	a.AttemptID, _ = scanString(vals[0])
	a.ActionID, _ = scanString(vals[1])
	a.SubscriptionRef, _ = scanString(vals[2])
	a.PeriodStart, err = scanTime(vals[3])
	if err != nil {
		return a, err
	}
	a.PeriodEnd, err = scanTime(vals[4])
	if err != nil {
		return a, err
	}
	n, err := scanInt64(vals[5])
	if err != nil {
		return a, err
	}
	a.AttemptNumber = int(n)
	a.ProviderEndpoint, _ = scanString(vals[6])
	a.ProviderAPIVersion, _ = scanString(vals[7])
	a.MerchantAccount, _ = scanString(vals[8])
	a.AmountMinor, err = scanInt64(vals[9])
	if err != nil {
		return a, err
	}
	a.Currency, _ = scanString(vals[10])
	a.AttemptReference, _ = scanString(vals[11])
	a.ShopperReference, _ = scanString(vals[12])
	a.ShopperInteraction, _ = scanString(vals[13])
	a.RecurringProcessingModel, _ = scanString(vals[14])
	a.IdempotencyKey, _ = scanString(vals[15])
	a.RequestFingerprint, _ = scanBytes(vals[16])
	a.RequestCiphertext, _ = scanBytes(vals[17])
	a.RequestNonce, _ = scanBytes(vals[18])
	a.RequestKeyVersion, _ = scanString(vals[19])
	a.ProcessorPaymentID, _ = scanNullString(vals[20])
	a.Status, _ = scanString(vals[21])
	a.ClaimToken, _ = scanNullString(vals[22])
	a.FencingToken, err = scanInt64(vals[23])
	if err != nil {
		return a, err
	}
	a.LeaseUntil, _ = scanNullTime(vals[24])
	a.FirstSubmittedAt, _ = scanNullTime(vals[25])
	a.ResolutionDeadline, _ = scanNullTime(vals[26])
	a.RefusalReasonCode, _ = scanNullString(vals[27])
	a.CompletedAt, _ = scanNullTime(vals[28])
	return a, nil
}

const attemptCols = `attempt_id, action_id, subscription_ref, period_start, period_end, attempt_number, provider_endpoint, provider_api_version, merchant_account, amount_minor, currency, attempt_reference, shopper_reference, shopper_interaction, recurring_processing_model, idempotency_key, request_fingerprint, request_ciphertext, request_nonce, request_key_version, processor_payment_id, status, claim_token, fencing_token, lease_until, first_submitted_at, resolution_deadline, refusal_reason_code, completed_at`
